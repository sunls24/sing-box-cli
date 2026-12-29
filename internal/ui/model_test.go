package ui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/sunls24/sing-box-cli/internal/client"
	"github.com/sunls24/sing-box-cli/internal/config"
	"github.com/sunls24/sing-box-cli/internal/daemon"
)

type mockSession struct {
	mu           sync.Mutex
	events       chan client.Event
	closed       bool
	selectedCall []string
	urlTestCall  []string
	modeCall     []string
}

func newMockSession() *mockSession {
	return &mockSession{events: make(chan client.Event, 8)}
}

func (s *mockSession) Events() <-chan client.Event { return s.events }
func (s *mockSession) SelectOutbound(g, o string) error {
	s.mu.Lock()
	s.selectedCall = append(s.selectedCall, g+":"+o)
	s.mu.Unlock()
	return nil
}
func (s *mockSession) URLTest(tag string) error {
	s.mu.Lock()
	s.urlTestCall = append(s.urlTestCall, tag)
	s.mu.Unlock()
	return nil
}
func (s *mockSession) SetClashMode(mode string) error {
	s.mu.Lock()
	s.modeCall = append(s.modeCall, mode)
	s.mu.Unlock()
	return nil
}
func (s *mockSession) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		close(s.events)
	}
	return nil
}

func keyRune(r rune) tea.KeyPressMsg {
	return tea.KeyPressMsg{Code: r, Text: string(r)}
}

func typeText(m *Model, s string) {
	for _, r := range s {
		m.Update(keyRune(r))
	}
}

func TestSessionIsolationAndBackendSwitchPersistence(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)
	cfgPath := filepath.Join(tmp, "sing-box-cli", "config.json")

	s1 := newMockSession()
	s2 := newMockSession()
	dialCalls := 0
	var dialCtxs []context.Context
	dial := func(ctx context.Context, rawURL, _ string) (client.ConnectResult, error) {
		dialCalls++
		dialCtxs = append(dialCtxs, ctx)
		if strings.Contains(rawURL, "127.0.0.1") {
			return client.ConnectResult{
				Session: s1,
				Version: client.VersionInfo{Version: "1.14.10", APIVersion: daemon.APIVersion},
				Mode:    client.ClashModeState{Available: true, Modes: []string{"Rule", "Global"}, Current: "Rule"},
			}, nil
		}
		return client.ConnectResult{
			Session: s2,
			Version: client.VersionInfo{Version: "1.14.10", APIVersion: daemon.APIVersion},
		}, nil
	}

	resolved := config.Resolved{
		Backends: []config.Backend{
			{Name: "local", URL: "http://127.0.0.1:9090"},
			{Name: "router", URL: "http://192.168.1.1:9090"},
		},
		Initial:    0,
		ConfigPath: cfgPath,
	}
	m := NewModel(context.Background(), resolved, dial)

	cmd := m.Init()
	m.Update(cmd())
	if m.connState != stateConnected || m.sessionID != 1 {
		t.Fatalf("expected connected session 1, got state=%v sid=%d", m.connState, m.sessionID)
	}

	// Switch to backend 1 via Tab -> s1 closed, dialCtx[0] canceled, sessionID increments, and last active backend is saved.
	_, cmd = m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	if !s1.closed || dialCtxs[0].Err() == nil {
		t.Fatal("expected old session s1 and its dial context to be canceled on backend switch")
	}
	if m.backendIdx != 1 || m.sessionID != 2 {
		t.Fatalf("expected backendIdx=1 sid=2, got %d %d", m.backendIdx, m.sessionID)
	}
	reloaded, err := config.Load()
	if err != nil || reloaded.Initial != 1 {
		t.Fatalf("expected switched backend persisted as default, got %+v err=%v", reloaded, err)
	}

	// Stale event from session 1 must be ignored.
	m.Update(sessionEventMsg{
		sessionID: 1,
		event: client.Event{
			Kind:   client.EventGroups,
			Groups: []client.Group{{Tag: "STALE"}},
		},
	})
	if len(m.groups) != 0 {
		t.Fatalf("stale session event leaked into model: %+v", m.groups)
	}

	m.Update(cmd())
	if m.connState != stateConnected || dialCalls != 2 {
		t.Fatalf("expected backend 1 connected, state=%v dialCalls=%d", m.connState, dialCalls)
	}
	m.Close()
	if !s2.closed || dialCtxs[1].Err() == nil {
		t.Fatal("expected s2 and its dial context closed on Model.Close")
	}
}

func TestSpinnerGenerationStateFooterLoadingAndCJKInput(t *testing.T) {
	sess := newMockSession()
	var failedCtx context.Context
	m := NewModel(context.Background(), config.Resolved{
		Backends: []config.Backend{
			{Name: "a", URL: "http://127.0.0.1:9090"},
			{Name: "b", URL: "http://127.0.0.1:9091"},
		},
	}, func(ctx context.Context, _, _ string) (client.ConnectResult, error) {
		failedCtx = ctx
		return client.ConnectResult{}, errors.New("refused")
	})

	// Failed connect cancels child context and shows reconnect/edit keys in footer.
	cmd := m.Init()
	m.Update(cmd())
	if failedCtx == nil || failedCtx.Err() == nil {
		t.Fatal("expected failed dial context to be canceled immediately")
	}
	errView := m.View().Content
	if !strings.Contains(errView, "重连") || !strings.Contains(errView, "编辑") || strings.Contains(errView, "测速") {
		t.Fatalf("unexpected disconnected footer:\n%s", errView)
	}

	// Connected before first groups push shows loading, empty slice shows empty state.
	m.connState = stateConnected
	m.session = sess
	m.sessionID = 1
	m.groups = nil
	if !strings.Contains(m.View().Content, "正在加载分组") {
		t.Fatalf("expected loading message when groups is nil:\n%s", m.View().Content)
	}
	m.applyGroups([]client.Group{})
	if !strings.Contains(m.View().Content, "暂无可用分组") {
		t.Fatalf("expected empty message when groups is empty:\n%s", m.View().Content)
	}

	// Case-insensitive mode cycling matches sing-box cached mode casing.
	m.mode = client.ClashModeState{Available: true, Modes: []string{"Rule", "Global", "Direct"}, Current: "rule"}
	if cmd := m.cycleClashMode(); cmd == nil {
		t.Fatal("expected mode cycle command")
	} else {
		cmd()
		if len(sess.modeCall) != 1 || sess.modeCall[0] != "Global" {
			t.Fatalf("expected Global after lowercase rule, got %v", sess.modeCall)
		}
	}

	// Stale spinnerTickMsg from previous test generation must be ignored.
	m.applyGroups([]client.Group{{
		Tag: "PROXY", Type: "selector", Selectable: true,
		Items: []client.Node{{Tag: "n1", Type: "trojan", URLTestTime: 10, URLTestDelay: 50}},
	}})
	m.triggerURLTest(false)
	oldGen := m.spinnerID
	m.applyGroups([]client.Group{{
		Tag: "PROXY", Type: "selector", Selectable: true,
		Items: []client.Node{{Tag: "n1", Type: "trojan", URLTestTime: 11, URLTestDelay: 40}},
	}})
	m.triggerURLTest(false)
	if m.spinnerID == oldGen {
		t.Fatal("expected spinnerID to advance on restart")
	}
	_, staleCmd := m.Update(spinnerTickMsg{sessionID: 1, spinnerID: oldGen})
	if staleCmd != nil || !m.spinnerLive {
		t.Fatalf("stale spinner tick should be ignored without stopping active spinner")
	}

	// Wide CJK input field stays within maxW display columns.
	rendered := renderInputField([]rune("家里的主路由器节点"), 9, false, true, "", 8)
	if w := lipgloss.Width(rendered); w > 8 {
		t.Fatalf("renderInputField width = %d, want <= 8 (%q)", w, rendered)
	}
}

func TestProgressiveURLTestQueueDedupAndZeroMs(t *testing.T) {
	sess := newMockSession()
	m := NewModel(context.Background(), config.Resolved{
		Backends: []config.Backend{{Name: "local", URL: "http://127.0.0.1:9090"}},
	}, nil)
	m.sessionID = 1
	m.session = sess
	m.connState = stateConnected

	items := make([]client.Node, 12)
	for i := range items {
		items[i] = client.Node{
			Tag:          fmt.Sprintf("n%02d", i),
			Type:         "trojan",
			URLTestTime:  1000,
			URLTestDelay: 100,
		}
	}
	items[11].URLTestTime = 0
	items[11].URLTestDelay = 0
	m.applyGroups([]client.Group{{
		Tag:        "PROXY",
		Type:       "selector",
		Selectable: true,
		Selected:   "n00",
		Items:      items,
	}})

	if cmd := m.selectCurrentNode(); cmd != nil {
		t.Fatal("selecting already active node should be a no-op")
	}

	m.triggerURLTest(true)
	if len(m.tests) != 1 || len(m.tests[0].inFlight) != maxConcurrentTests || len(m.tests[0].queue) != 2 {
		t.Fatalf("unexpected progressive queue state: tests=%d inFlight=%d queue=%d", len(m.tests), len(m.tests[0].inFlight), len(m.tests[0].queue))
	}

	if cmd := m.triggerURLTest(true); cmd != nil || len(m.tests) != 1 {
		t.Fatalf("duplicate t should be a no-op, tests=%d", len(m.tests))
	}

	m.applyGroups([]client.Group{{
		Tag:        "PROXY",
		Type:       "selector",
		Selectable: true,
		Selected:   "n01",
		Items:      items,
	}})
	if len(m.tests[0].inFlight) != maxConcurrentTests {
		t.Fatal("SelectOutbound update should not clear pending URL test")
	}

	items[0].URLTestTime = 999
	items[0].URLTestDelay = 0
	items[1].URLTestTime = 0
	items[1].URLTestDelay = 0
	m.applyGroups([]client.Group{{
		Tag:        "PROXY",
		Type:       "selector",
		Selectable: true,
		Selected:   "n01",
		Items:      items,
	}})
	if m.isNodeTesting("PROXY", "n00") || m.isNodeTesting("PROXY", "n01") {
		t.Fatal("n00 and n01 should have settled progressively")
	}
	if !m.isNodeTesting("PROXY", "n02") || len(m.tests[0].queue) != 0 || len(m.tests[0].inFlight) != maxConcurrentTests {
		t.Fatalf("expected queue drained into freed slots, inFlight=%d queue=%d", len(m.tests[0].inFlight), len(m.tests[0].queue))
	}

	view := m.View().Content
	if !strings.Contains(view, "0 ms") || !strings.Contains(view, "--") {
		t.Fatalf("expected both '0 ms' and '--' in rendered view:\n%s", view)
	}

	for i := 2; i <= 10; i++ {
		items[i].URLTestTime = 1001
		items[i].URLTestDelay = 80
	}
	m.applyGroups([]client.Group{{
		Tag:        "PROXY",
		Type:       "selector",
		Selectable: true,
		Selected:   "n01",
		Items:      items,
	}})
	if len(m.tests) != 1 || len(m.tests[0].inFlight) != 1 {
		t.Fatalf("expected only n11 remaining, tests=%d", len(m.tests))
	}

	tid := m.tests[0].id
	m.Update(testTimeoutMsg{sessionID: 1, testID: tid, nodeTag: "n11"})
	if len(m.tests) != 0 {
		t.Fatalf("expected all tests cleared, remaining=%d", len(m.tests))
	}
	if m.toastText != "" {
		t.Fatalf("expected silent timeout when other nodes updated, got toast %q", m.toastText)
	}
}

func TestNestedGroupUsesGroupURLTestWithoutPrematureClear(t *testing.T) {
	sess := newMockSession()
	m := NewModel(context.Background(), config.Resolved{
		Backends: []config.Backend{{Name: "local", URL: "http://127.0.0.1:9090"}},
	}, nil)
	m.sessionID = 1
	m.session = sess
	m.connState = stateConnected

	groups := []client.Group{
		{
			Tag:        "PROXY",
			Type:       "selector",
			Selectable: true,
			Selected:   "auto",
			Items: []client.Node{
				{Tag: "auto", Type: "urltest", URLTestTime: 1000, URLTestDelay: 100},
				{Tag: "node-a", Type: "trojan", URLTestTime: 1000, URLTestDelay: 200},
			},
		},
		{
			Tag:        "auto",
			Type:       "urltest",
			Selectable: false,
			Selected:   "node-a",
			Items: []client.Node{
				{Tag: "node-a", Type: "trojan", URLTestTime: 1000, URLTestDelay: 200},
			},
		},
	}
	m.applyGroups(groups)

	m.triggerURLTest(true)
	if len(m.tests) != 1 || m.tests[0].progressive {
		t.Fatalf("selector with nested urltest must use group-level test, got %+v", m.tests)
	}

	groups[0].Items[0].URLTestTime = 1002
	groups[0].Items[0].URLTestDelay = 95
	m.applyGroups(groups)
	if m.isNodeTesting("PROXY", "auto") || !m.isNodeTesting("PROXY", "node-a") {
		t.Fatal("nested group update must not prematurely clear sibling nodes")
	}
}

func TestBackendFormLifecycleAndInitialSetup(t *testing.T) {
	noopDial := func(_ context.Context, _, _ string) (client.ConnectResult, error) {
		return client.ConnectResult{Session: newMockSession()}, nil
	}

	t.Run("no config opens prefilled setup form, probes before saving, and reuses session", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", tmp)
		cfgPath := filepath.Join(tmp, "sing-box-cli", "config.json")
		probedSess := newMockSession()
		probeDial := func(_ context.Context, rawURL, _ string) (client.ConnectResult, error) {
			if strings.Contains(rawURL, "bad.invalid") {
				return client.ConnectResult{}, errors.New("unreachable")
			}
			return client.ConnectResult{
				Session: probedSess,
				Version: client.VersionInfo{Version: "1.14.10", APIVersion: daemon.APIVersion},
			}, nil
		}
		m := NewModel(context.Background(), config.Resolved{
			ConfigPath: cfgPath,
		}, probeDial)

		if m.uiMode != modeForm || m.Init() != nil {
			t.Fatalf("expected initial setup form without dialing, mode=%v", m.uiMode)
		}
		if view := m.View().Content; !strings.Contains(view, "首次配置后端") || !strings.Contains(view, "退出") {
			t.Fatalf("unexpected setup view:\n%s", view)
		}

		// Unreachable backend fails probe and must NOT write config.json.
		m.Update(tea.KeyPressMsg{Code: 'u', Mod: tea.ModCtrl})
		typeText(m, "router")
		m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
		m.Update(tea.KeyPressMsg{Code: 'u', Mod: tea.ModCtrl})
		typeText(m, "bad.invalid:9090")
		_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		if !m.form.probing || cmd == nil {
			t.Fatal("expected async probe command on submit")
		}
		m.Update(cmd())
		if m.uiMode != modeForm || m.form.probing || !strings.Contains(m.form.errMsg, "unreachable") {
			t.Fatalf("expected form error after failed probe, mode=%v err=%q", m.uiMode, m.form.errMsg)
		}
		if _, err := os.Stat(cfgPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("config.json must not be created when probe fails, stat err=%v", err)
		}

		// Fix URL -> probe succeeds, saves config.json, and reuses probed session directly.
		m.Update(tea.KeyPressMsg{Code: 'u', Mod: tea.ModCtrl})
		m.Update(tea.PasteMsg{Content: "192.168.1.1:9090\n"})
		m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
		typeText(m, "my-sec")
		_, cmd = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		m.Update(cmd())

		if m.uiMode != modeNormal || m.connState != stateConnected || m.session != probedSess {
			t.Fatalf("expected reused connected session, mode=%v state=%v", m.uiMode, m.connState)
		}
		loaded, err := config.Load()
		if err != nil {
			t.Fatalf("Load saved config failed: %v", err)
		}
		if loaded.Initial != 0 || len(loaded.Backends) != 1 || loaded.Backends[0].Secret != "my-sec" {
			t.Fatalf("unexpected saved config: %+v", loaded)
		}
		m.Close()
	})

	t.Run("esc on initial setup quits cleanly", func(t *testing.T) {
		m := NewModel(context.Background(), config.Resolved{
			ConfigPath: filepath.Join(t.TempDir(), "config.json"),
		}, noopDial)
		_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
		if cmd == nil {
			t.Fatal("expected tea.Quit on Esc during initial setup")
		}
		if _, isQuit := cmd().(tea.QuitMsg); !isQuit {
			t.Fatalf("expected tea.QuitMsg, got %T", cmd())
		}
	})

	t.Run("add edit delete updates active default and protects last backend", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", tmp)
		cfgPath := filepath.Join(tmp, "sing-box-cli", "config.json")
		m := NewModel(context.Background(), config.Resolved{
			ConfigPath: cfgPath,
		}, noopDial)

		// Press Enter immediately on prefilled local -> probe succeeds and saves local.
		_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		m.Update(cmd())
		if m.uiMode != modeNormal || len(m.backends) != 1 || m.backends[0].Name != "local" {
			t.Fatalf("expected prefilled local saved, mode=%v backends=%+v", m.uiMode, m.backends)
		}

		// Add router -> probe succeeds, switches to router and saves it as active default.
		m.Update(keyRune('a'))
		typeText(m, "router")
		m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		typeText(m, "192.168.1.1:9090")
		_, cmd = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		m.Update(cmd())

		if len(m.backends) != 2 || m.backends[1].Name != "router" || m.backendIdx != 1 {
			t.Fatalf("expected [local, router] with idx=1, got %+v idx=%d", m.backends, m.backendIdx)
		}

		// Cancelling a probing form closes any late session cleanly.
		m.Update(keyRune('a'))
		typeText(m, "temp")
		m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
		typeText(m, "192.168.1.2:9090")
		_, lateCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		m.Update(tea.KeyPressMsg{Code: tea.KeyEscape}) // cancel probe
		if m.form.probing {
			t.Fatal("expected Esc to cancel probing")
		}
		lateMsg := lateCmd().(formProbeMsg)
		m.Update(lateMsg)
		if !lateMsg.res.Session.(*mockSession).closed {
			t.Fatal("late session from cancelled probe must be closed")
		}
		m.Update(tea.KeyPressMsg{Code: tea.KeyEscape}) // close form

		// Edit router name -> duplicate "local" rejected.
		m.Update(keyRune('e'))
		m.Update(tea.KeyPressMsg{Code: 'u', Mod: tea.ModCtrl})
		typeText(m, "local")
		m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		if m.uiMode != modeForm || !strings.Contains(m.form.errMsg, "已存在") {
			t.Fatalf("expected duplicate name validation error, got mode=%v err=%q", m.uiMode, m.form.errMsg)
		}
		m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})

		// Delete local: Enter defaults to cancel (y/N), explicit y deletes.
		m.backendIdx = 0
		m.Update(keyRune('d'))
		if m.uiMode != modeConfirmDelete {
			t.Fatalf("expected modeConfirmDelete, got %v", m.uiMode)
		}
		m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		if m.uiMode != modeNormal || len(m.backends) != 2 {
			t.Fatalf("Enter on (y/N) should cancel delete, mode=%v len=%d", m.uiMode, len(m.backends))
		}
		m.Update(keyRune('d'))
		m.Update(keyRune('y'))
		if m.uiMode != modeNormal || len(m.backends) != 1 || m.backends[0].Name != "router" {
			t.Fatalf("unexpected state after delete: %+v", m.backends)
		}
		loaded, err := config.Load()
		if err != nil {
			t.Fatalf("Load after delete failed: %v", err)
		}
		if loaded.Initial != 0 || len(loaded.Backends) != 1 || loaded.Backends[0].Name != "router" {
			t.Fatalf("unexpected saved config after delete: %+v", loaded)
		}

		// Cannot delete the last remaining backend.
		m.Update(keyRune('d'))
		if m.uiMode != modeNormal || !strings.Contains(m.toastText, "无法删除") {
			t.Fatalf("expected block deleting last backend, mode=%v toast=%q", m.uiMode, m.toastText)
		}

		// Help overlay toggles via '?' and closes via 'esc'.
		m.Update(keyRune('?'))
		if m.uiMode != modeHelp || !strings.Contains(m.View().Content, "快捷键") {
			t.Fatalf("expected help view, mode=%v", m.uiMode)
		}
		m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
		if m.uiMode != modeNormal {
			t.Fatalf("expected modeNormal after closing help, got %v", m.uiMode)
		}
	})
}

func TestStatusBarRenderAndLifecycle(t *testing.T) {
	m := NewModel(context.Background(), config.Resolved{
		Backends: []config.Backend{
			{Name: "a", URL: "http://127.0.0.1:9090"},
			{Name: "b", URL: "http://127.0.0.1:9091"},
		},
	}, func(_ context.Context, _, _ string) (client.ConnectResult, error) {
		return client.ConnectResult{Session: newMockSession()}, nil
	})
	m.sessionID = 1
	m.session = newMockSession()
	m.connState = stateConnected
	m.width = 80
	m.height = 12

	items := make([]client.Node, 10)
	for i := range items {
		items[i] = client.Node{Tag: fmt.Sprintf("n%02d", i), Type: "trojan"}
	}
	m.applyGroups([]client.Group{{Tag: "PROXY", Type: "selector", Selectable: true, Selected: "n09", Items: items}})

	rowsBefore := m.visibleRows()
	st := client.Status{
		Memory:           42 * 1024 * 1024,
		ConnectionsIn:    18,
		ConnectionsOut:   25,
		TrafficAvailable: true,
		Uplink:           128 * 1024,
		Downlink:         3 * 1024 * 1024,
	}
	m.Update(sessionEventMsg{sessionID: 1, event: client.Event{Kind: client.EventStatus, Status: st}})
	if m.visibleRows() != rowsBefore-1 {
		t.Fatalf("visibleRows = %d, want %d", m.visibleRows(), rowsBefore-1)
	}
	view := m.View().Content
	for _, want := range []string{"↑", "128 KB/s", "↓", "3.0 MB/s", "42.0 MB", "18 连接"} {
		if !strings.Contains(view, want) {
			t.Fatalf("expected %q in status bar:\n%s", want, view)
		}
	}

	// Cursor at last row stays visible after help overlay receives status updates.
	m.Update(keyRune('?'))
	m.Update(sessionEventMsg{sessionID: 1, event: client.Event{Kind: client.EventStatus, Status: st}})
	m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if m.nodeIdx < m.scrollOffset || m.nodeIdx >= m.scrollOffset+m.visibleRows() {
		t.Fatalf("cursor out of view after closing help: nodeIdx=%d scroll=%d vis=%d", m.nodeIdx, m.scrollOffset, m.visibleRows())
	}

	// Traffic unavailable hides rates and falls back to ConnectionsOut; backend switch resets status.
	m.Update(sessionEventMsg{
		sessionID: 1,
		event: client.Event{
			Kind:   client.EventStatus,
			Status: client.Status{Memory: 32 * 1024 * 1024, ConnectionsOut: 7},
		},
	})
	view = m.View().Content
	if strings.Contains(view, "↑") || !strings.Contains(view, "32.0 MB") || !strings.Contains(view, "7 连接") {
		t.Fatalf("unexpected fallback status bar:\n%s", view)
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	if m.hasStatus || m.showStatusBar() {
		t.Fatal("status should be reset when switching backend")
	}
}
