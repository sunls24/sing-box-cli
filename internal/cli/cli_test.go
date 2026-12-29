package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sunls24/sing-box-cli/internal/client"
	"github.com/sunls24/sing-box-cli/internal/config"
)

type fakeSession struct {
	events       chan client.Event
	mu           sync.Mutex
	selectedGrp  string
	selectedNode string
	setMode      string
	urlTests     []string
	onURLTest    func(tag string) error
	selectErr    error
	modeErr      error
	closed       bool
}

func newFakeSession() *fakeSession {
	return &fakeSession{events: make(chan client.Event, 32)}
}

func (f *fakeSession) Events() <-chan client.Event { return f.events }

func (f *fakeSession) SelectOutbound(groupTag, outboundTag string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.selectErr != nil {
		return f.selectErr
	}
	f.selectedGrp = groupTag
	f.selectedNode = outboundTag
	return nil
}

func (f *fakeSession) URLTest(tag string) error {
	f.mu.Lock()
	f.urlTests = append(f.urlTests, tag)
	fn := f.onURLTest
	f.mu.Unlock()
	if fn != nil {
		return fn(tag)
	}
	return nil
}

func (f *fakeSession) SetClashMode(mode string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.modeErr != nil {
		return f.modeErr
	}
	f.setMode = mode
	return nil
}

func (f *fakeSession) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

func sampleResolved() config.Resolved {
	return config.Resolved{
		ConfigPath: "/tmp/config.json",
		Initial:    0,
		Backends: []config.Backend{
			{Name: "alpha", URL: "http://127.0.0.1:9090", Secret: "top-secret-alpha"},
			{Name: "beta", URL: "http://127.0.0.1:9091", Secret: "top-secret-beta"},
		},
	}
}

func TestParseArgs(t *testing.T) {
	opts, err := ParseArgs([]string{"-b", "beta", "status", "-json"})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if opts.Backend != "beta" || !opts.JSON || len(opts.Args) != 1 || opts.Args[0] != "status" {
		t.Fatalf("unexpected opts: %+v", opts)
	}

	opts, err = ParseArgs([]string{"select", "-b=alpha", "--", "-weird"})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if opts.Backend != "alpha" || len(opts.Args) != 2 || opts.Args[1] != "-weird" {
		t.Fatalf("unexpected opts: %+v", opts)
	}

	for _, bad := range [][]string{
		{"-b"},
		{"-b", "-json"},
		{"-b="},
		{"-unknown"},
		{"-json=notbool"},
	} {
		_, err := ParseArgs(bad)
		var ee *ExitError
		if !errors.As(err, &ee) || ee.Code != 2 {
			t.Fatalf("ParseArgs(%v) expected ExitError(2), got %v", bad, err)
		}
	}
}

func TestBackendsCommandNoSecretLeak(t *testing.T) {
	var buf bytes.Buffer
	r := &Runner{Out: &buf}
	if err := r.Run(context.Background(), sampleResolved(), Options{JSON: true, Args: []string{"backends"}}); err != nil {
		t.Fatalf("run backends: %v", err)
	}
	raw := buf.String()
	if strings.Contains(raw, "top-secret") {
		t.Fatalf("secret leaked in output: %s", raw)
	}
	var out backendsOutput
	if err := json.Unmarshal(buf.Bytes(), &out); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if out.Default != "alpha" || len(out.Backends) != 2 || !out.Backends[0].Default || out.Backends[1].Default {
		t.Fatalf("unexpected output: %+v", out)
	}

	if err := r.Run(context.Background(), config.Resolved{ConfigPath: "/tmp/none.json"}, Options{Args: []string{"backends"}}); err == nil {
		t.Fatal("expected error when config is missing")
	}

	err := r.Run(context.Background(), sampleResolved(), Options{Backend: "alpha", Args: []string{"backends"}})
	var ee *ExitError
	if !errors.As(err, &ee) || ee.Code != 2 {
		t.Fatalf("expected ExitError(2) for -b on backends, got %v", err)
	}
}

func TestStatusCommandAndBackendOverride(t *testing.T) {
	sess := newFakeSession()
	sess.events <- client.Event{
		Kind: client.EventStatus,
		Status: client.Status{
			Memory: 42 * 1024 * 1024,
		},
	}
	sess.events <- client.Event{
		Kind: client.EventGroups,
		Groups: []client.Group{{
			Tag:        "PROXY",
			Type:       "selector",
			Selectable: true,
			Selected:   "node-a",
			Items: []client.Node{
				{Tag: "node-a", Type: "trojan", URLTestTime: 100, URLTestDelay: 120},
				{Tag: "direct", Type: "direct", URLTestTime: 100, URLTestDelay: 0},
				{Tag: "node-b", Type: "trojan", URLTestTime: 0, URLTestDelay: 0},
			},
		}},
	}

	var dialedURL string
	var buf bytes.Buffer
	r := &Runner{
		Out: &buf,
		Dial: func(ctx context.Context, rawURL, secret string) (client.ConnectResult, error) {
			dialedURL = rawURL
			return client.ConnectResult{
				Session: sess,
				Version: client.VersionInfo{Version: "1.14.10", APIVersion: 4},
				Mode:    client.ClashModeState{Available: true, Current: "Rule", Modes: []string{"Rule", "Global"}},
			}, nil
		},
	}

	err := r.Run(context.Background(), sampleResolved(), Options{Backend: "beta", JSON: true, Args: []string{"status"}})
	if err != nil {
		t.Fatalf("run status: %v", err)
	}
	if dialedURL != "http://127.0.0.1:9091" {
		t.Fatalf("expected beta url, got %s", dialedURL)
	}
	var out statusOutput
	if err := json.Unmarshal(buf.Bytes(), &out); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if out.Backend != "beta" || out.Version != "1.14.10" || out.Mode.Current != "Rule" || len(out.Groups) != 1 {
		t.Fatalf("unexpected status output: %+v", out)
	}
	if out.MemoryBytes == nil || *out.MemoryBytes != 42*1024*1024 {
		t.Fatalf("expected memory_bytes=%d, got %v", 42*1024*1024, out.MemoryBytes)
	}
	items := out.Groups[0].Items
	if items[0].DelayMs == nil || *items[0].DelayMs != 120 || items[1].DelayMs == nil || *items[1].DelayMs != 0 || items[2].DelayMs != nil {
		t.Fatalf("expected delay_ms=[120, 0, null], got %+v", items)
	}

	// Text mode distinguishes tested 0ms from untested -- and prints memory when available.
	sessText := newFakeSession()
	sessText.events <- client.Event{
		Kind: client.EventGroups,
		Groups: []client.Group{{
			Tag:        "PROXY",
			Type:       "selector",
			Selectable: true,
			Selected:   "direct",
			Items: []client.Node{
				{Tag: "direct", Type: "direct", URLTestTime: 100, URLTestDelay: 0},
				{Tag: "untested", Type: "trojan", URLTestTime: 0, URLTestDelay: 0},
			},
		}},
	}
	sessText.events <- client.Event{
		Kind:   client.EventStatus,
		Status: client.Status{Memory: 42 * 1024 * 1024},
	}
	r.Dial = func(ctx context.Context, rawURL, secret string) (client.ConnectResult, error) {
		return client.ConnectResult{Session: sessText, Version: client.VersionInfo{Version: "1.14.10"}}, nil
	}
	buf.Reset()
	if err := r.Run(context.Background(), sampleResolved(), Options{Args: []string{"status"}}); err != nil {
		t.Fatalf("text status failed: %v", err)
	}
	text := buf.String()
	if !strings.Contains(text, "0ms") || !strings.Contains(text, "--") || !strings.Contains(text, "memory:  42.0 MB") {
		t.Fatalf("expected 0ms, -- and memory in status text:\n%s", text)
	}

	// Missing status event degrades cleanly after grace timeout without memory line.
	sessNoStatus := newFakeSession()
	sessNoStatus.events <- client.Event{
		Kind:   client.EventGroups,
		Groups: []client.Group{{Tag: "PROXY", Type: "selector", Selected: "direct"}},
	}
	r.statusGrace = 10 * time.Millisecond
	r.Dial = func(ctx context.Context, rawURL, secret string) (client.ConnectResult, error) {
		return client.ConnectResult{Session: sessNoStatus, Version: client.VersionInfo{Version: "1.14.10"}}, nil
	}
	buf.Reset()
	if err := r.Run(context.Background(), sampleResolved(), Options{Args: []string{"status"}}); err != nil {
		t.Fatalf("status without EventStatus failed: %v", err)
	}
	if strings.Contains(buf.String(), "memory:") {
		t.Fatalf("unexpected memory line when status unavailable:\n%s", buf.String())
	}
}

func TestSelectCommand(t *testing.T) {
	// Shorthand with 1 selectable group + 1 non-selectable group.
	sess := newFakeSession()
	sess.events <- client.Event{
		Kind: client.EventGroups,
		Groups: []client.Group{
			{Tag: "AUTO", Type: "urltest", Selectable: false, Selected: "node-a"},
			{Tag: "PROXY", Type: "selector", Selectable: true, Selected: "node-a"},
		},
	}
	var buf bytes.Buffer
	r := &Runner{
		Out: &buf,
		Dial: func(ctx context.Context, rawURL, secret string) (client.ConnectResult, error) {
			return client.ConnectResult{Session: sess}, nil
		},
	}
	if err := r.Run(context.Background(), sampleResolved(), Options{JSON: true, Args: []string{"select", "node-b"}}); err != nil {
		t.Fatalf("shorthand select failed: %v", err)
	}
	if sess.selectedGrp != "PROXY" || sess.selectedNode != "node-b" {
		t.Fatalf("expected PROXY->node-b, got %s->%s", sess.selectedGrp, sess.selectedNode)
	}

	// Ambiguous shorthand when 2 selectable groups exist.
	sess2 := newFakeSession()
	sess2.events <- client.Event{
		Kind: client.EventGroups,
		Groups: []client.Group{
			{Tag: "G1", Type: "selector", Selectable: true},
			{Tag: "G2", Type: "selector", Selectable: true},
		},
	}
	r.Dial = func(ctx context.Context, rawURL, secret string) (client.ConnectResult, error) {
		return client.ConnectResult{Session: sess2}, nil
	}
	if err := r.Run(context.Background(), sampleResolved(), Options{Args: []string{"select", "node-b"}}); err == nil || !strings.Contains(err.Error(), "多个可选分组") {
		t.Fatalf("expected ambiguous group error, got %v", err)
	}

	// Explicit group + node does not require waiting on groups stream.
	sess3 := newFakeSession()
	r.Dial = func(ctx context.Context, rawURL, secret string) (client.ConnectResult, error) {
		return client.ConnectResult{Session: sess3}, nil
	}
	buf.Reset()
	if err := r.Run(context.Background(), sampleResolved(), Options{Args: []string{"select", "G2", "node-c"}}); err != nil {
		t.Fatalf("explicit select failed: %v", err)
	}
	if sess3.selectedGrp != "G2" || sess3.selectedNode != "node-c" {
		t.Fatalf("expected G2->node-c, got %s->%s", sess3.selectedGrp, sess3.selectedNode)
	}
}

func TestModeCommand(t *testing.T) {
	sess := newFakeSession()
	var buf bytes.Buffer
	r := &Runner{
		Out: &buf,
		Dial: func(ctx context.Context, rawURL, secret string) (client.ConnectResult, error) {
			return client.ConnectResult{
				Session: sess,
				Mode:    client.ClashModeState{Available: true, Current: "Rule", Modes: []string{"Rule", "Global", "Direct"}},
			}, nil
		},
	}

	// Case-insensitive match maps to canonical mode name.
	if err := r.Run(context.Background(), sampleResolved(), Options{JSON: true, Args: []string{"mode", "global"}}); err != nil {
		t.Fatalf("mode switch failed: %v", err)
	}
	if sess.setMode != "Global" {
		t.Fatalf("expected canonical Global, got %q", sess.setMode)
	}

	// Invalid mode rejected before calling RPC.
	sess.setMode = ""
	if err := r.Run(context.Background(), sampleResolved(), Options{Args: []string{"mode", "bogus"}}); err == nil || !strings.Contains(err.Error(), "不支持的模式") {
		t.Fatalf("expected invalid mode error, got %v", err)
	}
	if sess.setMode != "" {
		t.Fatalf("SetClashMode should not be called on invalid mode")
	}

	// Unavailable mode returns error.
	r.Dial = func(ctx context.Context, rawURL, secret string) (client.ConnectResult, error) {
		return client.ConnectResult{Session: sess, Mode: client.ClashModeState{Available: false}}, nil
	}
	if err := r.Run(context.Background(), sampleResolved(), Options{Args: []string{"mode"}}); err == nil {
		t.Fatal("expected error when mode unavailable")
	}
}

func TestTestCommandProgressiveQueueAndNonProgressiveAndTimeout(t *testing.T) {
	// 1) Progressive selector with 12 nodes: verify concurrency <= 10 and all settle.
	items := make([]client.Node, 12)
	for i := range items {
		items[i] = client.Node{Tag: fmt.Sprintf("n%02d", i+1), Type: "trojan", URLTestTime: 100, URLTestDelay: 200}
	}
	stateMu := sync.Mutex{}
	curItems := append([]client.Node(nil), items...)
	active := 0
	maxActive := 0

	sess := newFakeSession()
	sess.events <- client.Event{
		Kind: client.EventGroups,
		Groups: []client.Group{{
			Tag:        "PROXY",
			Type:       "selector",
			Selectable: true,
			Selected:   "n01",
			Items:      append([]client.Node(nil), curItems...),
		}},
	}
	sess.onURLTest = func(tag string) error {
		stateMu.Lock()
		active++
		if active > maxActive {
			maxActive = active
		}
		stateMu.Unlock()

		go func() {
			time.Sleep(15 * time.Millisecond)
			stateMu.Lock()
			active--
			for i := range curItems {
				if curItems[i].Tag == tag {
					curItems[i].URLTestTime = 200
					curItems[i].URLTestDelay = int32(100 + i*10)
				}
			}
			snap := append([]client.Node(nil), curItems...)
			stateMu.Unlock()
			sess.events <- client.Event{
				Kind: client.EventGroups,
				Groups: []client.Group{{
					Tag:        "PROXY",
					Type:       "selector",
					Selectable: true,
					Selected:   "n01",
					Items:      snap,
				}},
			}
		}()
		return nil
	}

	var buf bytes.Buffer
	r := &Runner{
		Out:              &buf,
		groupTestTimeout: 2 * time.Second,
		nodeTestTimeout:  80 * time.Millisecond,
		Dial: func(ctx context.Context, rawURL, secret string) (client.ConnectResult, error) {
			return client.ConnectResult{Session: sess}, nil
		},
	}

	if err := r.Run(context.Background(), sampleResolved(), Options{JSON: true, Args: []string{"test"}}); err != nil {
		t.Fatalf("progressive test failed: %v", err)
	}
	if maxActive > maxConcurrentTests {
		t.Fatalf("concurrency exceeded %d: got %d", maxConcurrentTests, maxActive)
	}
	var out testOutput
	if err := json.Unmarshal(buf.Bytes(), &out); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if out.Kind != "group" || len(out.Results) != 12 || out.Results[0].DelayMs == nil || *out.Results[0].DelayMs != 100 || out.Results[11].DelayMs == nil || *out.Results[11].DelayMs != 210 {
		t.Fatalf("unexpected group test output: %+v", out)
	}

	// 2) Nested/urltest group calls URLTest(groupTag) once instead of per-node.
	sess2 := newFakeSession()
	sess2.events <- client.Event{
		Kind: client.EventGroups,
		Groups: []client.Group{{
			Tag:        "AUTO",
			Type:       "urltest",
			Selectable: false,
			Selected:   "n01",
			Items:      []client.Node{{Tag: "n01", Type: "trojan", URLTestTime: 10, URLTestDelay: 50}},
		}},
	}
	sess2.onURLTest = func(tag string) error {
		go func() {
			sess2.events <- client.Event{
				Kind: client.EventGroups,
				Groups: []client.Group{{
					Tag:        "AUTO",
					Type:       "urltest",
					Selectable: false,
					Selected:   "n01",
					Items:      []client.Node{{Tag: "n01", Type: "trojan", URLTestTime: 20, URLTestDelay: 42}},
				}},
			}
		}()
		return nil
	}
	r.Dial = func(ctx context.Context, rawURL, secret string) (client.ConnectResult, error) {
		return client.ConnectResult{Session: sess2}, nil
	}
	buf.Reset()
	if err := r.Run(context.Background(), sampleResolved(), Options{JSON: true, Args: []string{"test", "AUTO"}}); err != nil {
		t.Fatalf("urltest group failed: %v", err)
	}
	if len(sess2.urlTests) != 1 || sess2.urlTests[0] != "AUTO" {
		t.Fatalf("expected single URLTest(AUTO), got %v", sess2.urlTests)
	}

	// 3) Single node timeout clears stale delay and marks timeout=true.
	sess3 := newFakeSession()
	sess3.events <- client.Event{
		Kind: client.EventGroups,
		Groups: []client.Group{{
			Tag:        "PROXY",
			Type:       "selector",
			Selectable: true,
			Items:      []client.Node{{Tag: "dead-node", Type: "trojan", URLTestTime: 10, URLTestDelay: 99}},
		}},
	}
	r.Dial = func(ctx context.Context, rawURL, secret string) (client.ConnectResult, error) {
		return client.ConnectResult{Session: sess3}, nil
	}
	buf.Reset()
	if err := r.Run(context.Background(), sampleResolved(), Options{JSON: true, Args: []string{"test", "dead-node"}}); err != nil {
		t.Fatalf("node timeout test failed: %v", err)
	}
	var nodeOut testOutput
	if err := json.Unmarshal(buf.Bytes(), &nodeOut); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if nodeOut.Kind != "node" || len(nodeOut.Results) != 1 || !nodeOut.Results[0].Timeout || nodeOut.Results[0].DelayMs != nil {
		t.Fatalf("expected timed out node result with nil delay, got %+v", nodeOut)
	}

	// 4) 10 dead nodes at front release slots on per-node timeout so queued healthy nodes still run
	//    and capture dispatch-time baseline (ignoring earlier background updates).
	deadItems := make([]client.Node, 12)
	for i := range 10 {
		deadItems[i] = client.Node{Tag: fmt.Sprintf("d%02d", i+1), Type: "trojan"}
	}
	deadItems[10] = client.Node{Tag: "h11", Type: "trojan", URLTestTime: 10, URLTestDelay: 300}
	deadItems[11] = client.Node{Tag: "h12", Type: "trojan", URLTestTime: 10, URLTestDelay: 310}

	var bgOnce sync.Once
	sess4 := newFakeSession()
	sess4.events <- client.Event{
		Kind: client.EventGroups,
		Groups: []client.Group{{
			Tag:        "PROXY",
			Type:       "selector",
			Selectable: true,
			Selected:   "h11",
			Items:      append([]client.Node(nil), deadItems...),
		}},
	}
	sess4.onURLTest = func(tag string) error {
		// While dead batch is still in flight, simulate a background update to queued h11.
		bgOnce.Do(func() {
			go func() {
				time.Sleep(15 * time.Millisecond)
				snap := append([]client.Node(nil), deadItems...)
				snap[10].URLTestTime = 15
				snap[10].URLTestDelay = 299
				sess4.events <- client.Event{
					Kind: client.EventGroups,
					Groups: []client.Group{{
						Tag:        "PROXY",
						Type:       "selector",
						Selectable: true,
						Selected:   "h11",
						Items:      snap,
					}},
				}
			}()
		})
		if tag == "h11" || tag == "h12" {
			go func() {
				time.Sleep(15 * time.Millisecond)
				snap := append([]client.Node(nil), deadItems...)
				snap[10].URLTestTime = 20
				snap[10].URLTestDelay = 88
				snap[11].URLTestTime = 20
				snap[11].URLTestDelay = 99
				sess4.events <- client.Event{
					Kind: client.EventGroups,
					Groups: []client.Group{{
						Tag:        "PROXY",
						Type:       "selector",
						Selectable: true,
						Selected:   "h11",
						Items:      snap,
					}},
				}
			}()
		}
		return nil
	}
	r4 := &Runner{
		Out:              &buf,
		groupTestTimeout: 2 * time.Second,
		nodeTestTimeout:  60 * time.Millisecond,
		Dial: func(ctx context.Context, rawURL, secret string) (client.ConnectResult, error) {
			return client.ConnectResult{Session: sess4}, nil
		},
	}
	buf.Reset()
	if err := r4.Run(context.Background(), sampleResolved(), Options{JSON: true, Args: []string{"test"}}); err != nil {
		t.Fatalf("slot-release group test failed: %v", err)
	}
	var out4 testOutput
	if err := json.Unmarshal(buf.Bytes(), &out4); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if len(out4.Results) != 12 {
		t.Fatalf("expected 12 results, got %d", len(out4.Results))
	}
	for i := range 10 {
		if !out4.Results[i].Timeout || out4.Results[i].DelayMs != nil {
			t.Fatalf("expected dead node %d timed out, got %+v", i, out4.Results[i])
		}
	}
	if out4.Results[10].Timeout || out4.Results[10].DelayMs == nil || *out4.Results[10].DelayMs != 88 || out4.Results[11].Timeout || out4.Results[11].DelayMs == nil || *out4.Results[11].DelayMs != 99 {
		t.Fatalf("expected queued healthy nodes h11=88 h12=99 after slot release, got %+v %+v", out4.Results[10], out4.Results[11])
	}

	// 5) Cached node that fails (server clears URLTestTime=0, URLTestDelay=0) must still report timeout=true.
	sess5 := newFakeSession()
	sess5.events <- client.Event{
		Kind: client.EventGroups,
		Groups: []client.Group{{
			Tag:        "PROXY",
			Type:       "selector",
			Selectable: true,
			Items:      []client.Node{{Tag: "flaky", Type: "trojan", URLTestTime: 100, URLTestDelay: 120}},
		}},
	}
	sess5.onURLTest = func(tag string) error {
		go func() {
			sess5.events <- client.Event{
				Kind: client.EventGroups,
				Groups: []client.Group{{
					Tag:        "PROXY",
					Type:       "selector",
					Selectable: true,
					Items:      []client.Node{{Tag: "flaky", Type: "trojan", URLTestTime: 0, URLTestDelay: 0}},
				}},
			}
		}()
		return nil
	}
	r5 := &Runner{
		Out:             &buf,
		nodeTestTimeout: 500 * time.Millisecond,
		Dial: func(ctx context.Context, rawURL, secret string) (client.ConnectResult, error) {
			return client.ConnectResult{Session: sess5}, nil
		},
	}
	buf.Reset()
	if err := r5.Run(context.Background(), sampleResolved(), Options{JSON: true, Args: []string{"test", "flaky"}}); err != nil {
		t.Fatalf("cached-node failure test failed: %v", err)
	}
	var out5 testOutput
	if err := json.Unmarshal(buf.Bytes(), &out5); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if len(out5.Results) != 1 || !out5.Results[0].Timeout || out5.Results[0].DelayMs != nil {
		t.Fatalf("expected timeout=true with nil delay for cleared history, got %+v", out5.Results)
	}

	// Dynamic group timeout scales with batch count and caps at maxGroupTestTimeout.
	defRunner := &Runner{}
	if got := defRunner.groupTimeout(5); got != 21*time.Second {
		t.Fatalf("groupTimeout(5) = %v, want 21s", got)
	}
	if got := defRunner.groupTimeout(25); got != 53*time.Second {
		t.Fatalf("groupTimeout(25) = %v, want 53s", got)
	}
	if got := defRunner.groupTimeout(200); got != maxGroupTestTimeout {
		t.Fatalf("groupTimeout(200) = %v, want %v", got, maxGroupTestTimeout)
	}
}
