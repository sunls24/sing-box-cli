package ui

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/sunls24/sing-box-cli/internal/client"
	"github.com/sunls24/sing-box-cli/internal/config"
	"github.com/sunls24/sing-box-cli/internal/daemon"
)

const (
	maxConcurrentTests   = 10
	nodeTestTimeout      = 35 * time.Second
	groupTestBatchBudget = 20 * time.Second
	maxGroupTestTimeout  = 90 * time.Second
	spinnerInterval      = 120 * time.Millisecond
	toastInfoTTL         = 3 * time.Second
	toastErrTTL          = 5 * time.Second
)

type connState uint8

const (
	stateConnecting connState = iota
	stateConnected
	stateError
)

type uiMode uint8

const (
	modeNormal uiMode = iota
	modeForm
	modeConfirmDelete
	modeHelp
)

type nodeSnapshot struct {
	testTime int64
	delay    int32
}

type pendingTest struct {
	id          uint64
	groupTag    string
	progressive bool
	inFlight    map[string]nodeSnapshot
	queue       []string
	updatedAny  bool
}

type connectedMsg struct {
	sessionID uint64
	res       client.ConnectResult
	err       error
}

type formProbeMsg struct {
	probeID uint64
	entry   config.Backend
	res     client.ConnectResult
	err     error
}

type sessionEventMsg struct {
	sessionID uint64
	event     client.Event
}

type actionDoneMsg struct {
	sessionID uint64
	testID    uint64
	nodeTag   string
	toast     string
	err       error
}

type testTimeoutMsg struct {
	sessionID uint64
	testID    uint64
	nodeTag   string
}

type spinnerTickMsg struct {
	sessionID uint64
	spinnerID uint64
}

type clearToastMsg struct {
	id uint64
}

type Model struct {
	rootCtx    context.Context
	dial       client.DialFunc
	backends   []config.Backend
	backendIdx int
	cfgPath    string

	uiMode      uiMode
	form        *backendForm
	nextProbeID uint64

	sessionID     uint64
	sessionCancel context.CancelFunc
	session       client.Session
	connState     connState
	connErr       string
	version       client.VersionInfo
	mode          client.ClashModeState
	status        client.Status
	hasStatus     bool
	groups        []client.Group

	groupIdx     int
	nodeIdx      int
	scrollOffset int

	nextTestID  uint64
	tests       []*pendingTest
	spinnerID   uint64
	spinnerIdx  int
	spinnerLive bool

	toastID    uint64
	toastText  string
	toastIsErr bool

	width  int
	height int
}

func NewModel(ctx context.Context, resolved config.Resolved, dial client.DialFunc) *Model {
	if dial == nil {
		dial = client.Dial
	}
	backends := slices.Clone(resolved.Backends)
	initial := resolved.Initial
	if initial < 0 || initial >= len(backends) {
		initial = 0
	}
	m := &Model{
		rootCtx:    ctx,
		dial:       dial,
		backends:   backends,
		backendIdx: initial,
		cfgPath:    resolved.ConfigPath,
		connState:  stateConnecting,
		width:      80,
		height:     24,
	}
	if len(m.backends) == 0 {
		m.uiMode = modeForm
		m.form = newInitialSetupForm()
	}
	return m
}

func (m *Model) Init() tea.Cmd {
	if len(m.backends) == 0 {
		return nil
	}
	return m.connectCurrent()
}

func (m *Model) closeSession() {
	if m.sessionCancel != nil {
		m.sessionCancel()
		m.sessionCancel = nil
	}
	if m.session != nil {
		_ = m.session.Close()
		m.session = nil
	}
}

func (m *Model) Close() {
	if m.form != nil {
		m.form.cancelProbe()
	}
	m.closeSession()
}

func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.ensureCursorVisible()
		return m, nil

	case tea.KeyPressMsg:
		switch m.uiMode {
		case modeForm:
			return m.handleFormKey(msg)
		case modeConfirmDelete:
			return m.handleConfirmDeleteKey(msg)
		case modeHelp:
			return m.handleHelpKey(msg)
		default:
			return m.handleKey(msg)
		}

	case tea.PasteMsg:
		if m.uiMode == modeForm {
			m.handleFormPaste(msg.Content)
		}
		return m, nil

	case connectedMsg:
		if msg.sessionID != m.sessionID {
			if msg.res.Session != nil {
				_ = msg.res.Session.Close()
			}
			return m, nil
		}
		if msg.err != nil {
			m.closeSession()
			m.connState = stateError
			m.connErr = client.FormatError(msg.err)
			return m, nil
		}
		m.session = msg.res.Session
		m.version = msg.res.Version
		m.mode = msg.res.Mode
		m.connState = stateConnected
		m.connErr = ""
		return m, waitSessionEvent(m.sessionID, m.session.Events())

	case formProbeMsg:
		return m, m.handleFormProbe(msg)

	case sessionEventMsg:
		if msg.sessionID != m.sessionID {
			return m, nil
		}
		var cmds []tea.Cmd
		switch msg.event.Kind {
		case client.EventGroups:
			if cmd := m.applyGroups(msg.event.Groups); cmd != nil {
				cmds = append(cmds, cmd)
			}
		case client.EventMode:
			m.mode.Current = msg.event.Mode
		case client.EventStatus:
			wasShown := m.showStatusBar()
			m.status = msg.event.Status
			m.hasStatus = true
			if !wasShown && m.showStatusBar() {
				m.ensureCursorVisible()
			}
		case client.EventError:
			m.connState = stateError
			m.connErr = client.FormatError(msg.event.Err)
			m.status = client.Status{}
			m.hasStatus = false
			m.clearTests()
			m.closeSession()
			return m, nil
		}
		if m.session != nil {
			cmds = append(cmds, waitSessionEvent(m.sessionID, m.session.Events()))
		}
		return m, batchCmds(cmds)

	case actionDoneMsg:
		if msg.sessionID != m.sessionID {
			return m, nil
		}
		var cmds []tea.Cmd
		if msg.err != nil {
			if msg.testID != 0 {
				if cmd := m.finishTestItem(msg.testID, msg.nodeTag, false); cmd != nil {
					cmds = append(cmds, cmd)
				}
			}
			cmds = append(cmds, m.setToast(client.FormatError(msg.err), true))
			return m, batchCmds(cmds)
		}
		if msg.toast != "" {
			return m, m.setToast(msg.toast, false)
		}
		return m, nil

	case testTimeoutMsg:
		if msg.sessionID != m.sessionID {
			return m, nil
		}
		return m, m.finishTestItem(msg.testID, msg.nodeTag, true)

	case spinnerTickMsg:
		if msg.sessionID != m.sessionID || msg.spinnerID != m.spinnerID {
			return m, nil
		}
		if len(m.tests) == 0 {
			m.spinnerLive = false
			return m, nil
		}
		m.spinnerIdx = (m.spinnerIdx + 1) % len(spinnerFrames)
		return m, spinnerTick(m.sessionID, m.spinnerID)

	case clearToastMsg:
		if msg.id == m.toastID {
			m.toastText = ""
			m.toastIsErr = false
			m.ensureCursorVisible()
		}
		return m, nil
	}
	return m, nil
}

func (m *Model) handleKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "q", "ctrl+c":
		m.Close()
		return m, tea.Quit

	case "j", "down":
		m.moveNode(1)
		return m, nil

	case "k", "up":
		m.moveNode(-1)
		return m, nil

	case "h", "left":
		m.moveGroup(-1)
		return m, nil

	case "l", "right":
		m.moveGroup(1)
		return m, nil

	case "tab":
		return m, m.switchBackend(1)

	case "shift+tab":
		return m, m.switchBackend(-1)

	case "r":
		return m, m.connectCurrent()

	case "enter", "space":
		return m, m.selectCurrentNode()

	case "t":
		return m, m.triggerURLTest(true)

	case "T":
		return m, m.triggerURLTest(false)

	case "m":
		return m, m.cycleClashMode()

	case "a":
		return m, m.openAddForm()

	case "e":
		return m, m.openEditForm()

	case "d":
		return m, m.openDeleteConfirm()

	case "?":
		m.uiMode = modeHelp
		return m, nil
	}
	return m, nil
}

func (m *Model) handleHelpKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		m.Close()
		return m, tea.Quit
	case "?", "esc", "q":
		m.uiMode = modeNormal
		m.ensureCursorVisible()
		return m, nil
	}
	return m, nil
}

func (m *Model) switchBackend(delta int) tea.Cmd {
	if len(m.backends) <= 1 {
		return nil
	}
	m.backendIdx = (m.backendIdx + delta + len(m.backends)) % len(m.backends)
	if m.cfgPath != "" {
		_ = config.Save(m.cfgPath, config.FileConfig{
			Default:  m.backends[m.backendIdx].Name,
			Backends: m.backends,
		})
	}
	return m.connectCurrent()
}

func (m *Model) resetSessionState() {
	m.closeSession()
	m.sessionID++
	m.connErr = ""
	m.version = client.VersionInfo{}
	m.mode = client.ClashModeState{}
	m.status = client.Status{}
	m.hasStatus = false
	m.groups = nil
	m.groupIdx = 0
	m.nodeIdx = 0
	m.scrollOffset = 0
	m.clearTests()
	m.toastText = ""
	m.toastIsErr = false
}

func (m *Model) adoptConnectedSession(res client.ConnectResult, cancel context.CancelFunc) tea.Cmd {
	m.resetSessionState()
	m.sessionCancel = cancel
	m.session = res.Session
	m.version = res.Version
	m.mode = res.Mode
	m.connState = stateConnected
	return waitSessionEvent(m.sessionID, m.session.Events())
}

func (m *Model) connectCurrent() tea.Cmd {
	m.resetSessionState()
	if len(m.backends) == 0 {
		return nil
	}

	sid := m.sessionID
	m.connState = stateConnecting

	b := m.backends[m.backendIdx]
	dialCtx, cancel := context.WithCancel(m.rootCtx)
	m.sessionCancel = cancel
	dialFn := m.dial

	return func() tea.Msg {
		res, err := dialFn(dialCtx, b.URL, b.Secret)
		return connectedMsg{sessionID: sid, res: res, err: err}
	}
}

func waitSessionEvent(sessionID uint64, ch <-chan client.Event) tea.Cmd {
	return func() tea.Msg {
		ev, ok := <-ch
		if !ok {
			return nil
		}
		return sessionEventMsg{sessionID: sessionID, event: ev}
	}
}

func (m *Model) applyGroups(groups []client.Group) tea.Cmd {
	var prevGroupTag, prevNodeTag string
	if g, ok := m.currentGroup(); ok {
		prevGroupTag = g.Tag
		if m.nodeIdx >= 0 && m.nodeIdx < len(g.Items) {
			prevNodeTag = g.Items[m.nodeIdx].Tag
		}
	}

	m.groups = groups
	if len(groups) == 0 {
		m.groupIdx = 0
		m.nodeIdx = 0
		m.scrollOffset = 0
		m.clearTests()
		return nil
	}

	gIdx := -1
	if prevGroupTag != "" {
		for i, g := range groups {
			if g.Tag == prevGroupTag {
				gIdx = i
				break
			}
		}
	}
	if gIdx < 0 {
		if m.groupIdx >= 0 && m.groupIdx < len(groups) {
			gIdx = m.groupIdx
		} else {
			gIdx = 0
		}
	}
	m.groupIdx = gIdx
	g := groups[gIdx]

	nIdx := -1
	if prevNodeTag != "" {
		for i, n := range g.Items {
			if n.Tag == prevNodeTag {
				nIdx = i
				break
			}
		}
	}
	if nIdx < 0 && g.Selected != "" {
		for i, n := range g.Items {
			if n.Tag == g.Selected {
				nIdx = i
				break
			}
		}
	}
	if nIdx < 0 {
		if m.nodeIdx >= 0 && m.nodeIdx < len(g.Items) {
			nIdx = m.nodeIdx
		} else {
			nIdx = 0
		}
	}
	m.nodeIdx = nIdx
	m.ensureCursorVisible()
	return m.reconcileTests(groups)
}

func (m *Model) clearTests() {
	m.tests = nil
	m.spinnerLive = false
}

func (m *Model) reconcileTests(groups []client.Group) tea.Cmd {
	if len(m.tests) == 0 {
		return nil
	}
	byGroup := make(map[string]client.Group, len(groups))
	for _, g := range groups {
		byGroup[g.Tag] = g
	}

	var cmds []tea.Cmd
	remaining := m.tests[:0]
	for _, pt := range m.tests {
		g, ok := byGroup[pt.groupTag]
		if !ok {
			continue
		}
		for _, item := range g.Items {
			snap, tracked := pt.inFlight[item.Tag]
			if !tracked {
				continue
			}
			if item.URLTestTime != snap.testTime || item.URLTestDelay != snap.delay {
				delete(pt.inFlight, item.Tag)
				pt.updatedAny = true
			}
		}
		if pt.progressive && len(pt.queue) > 0 {
			cmds = append(cmds, m.dispatchQueuedTests(pt)...)
		}
		if len(pt.inFlight) > 0 || len(pt.queue) > 0 {
			remaining = append(remaining, pt)
		}
	}
	m.tests = remaining
	if len(m.tests) == 0 {
		m.spinnerLive = false
	}
	return batchCmds(cmds)
}

func (m *Model) finishTestItem(testID uint64, nodeTag string, timedOut bool) tea.Cmd {
	for i, pt := range m.tests {
		if pt.id != testID {
			continue
		}
		if nodeTag == "" {
			updated := pt.updatedAny
			m.removeTestAt(i)
			if timedOut && !updated {
				return m.setToast("测速超时", true)
			}
			return nil
		}
		if _, ok := pt.inFlight[nodeTag]; !ok {
			return nil
		}
		delete(pt.inFlight, nodeTag)
		var cmds []tea.Cmd
		if pt.progressive && len(pt.queue) > 0 {
			cmds = append(cmds, m.dispatchQueuedTests(pt)...)
		}
		if len(pt.inFlight) == 0 && len(pt.queue) == 0 {
			updated := pt.updatedAny
			m.removeTestAt(i)
			if timedOut && !updated {
				cmds = append(cmds, m.setToast("测速超时", true))
			}
		}
		return batchCmds(cmds)
	}
	return nil
}

func (m *Model) removeTestAt(idx int) {
	m.tests = append(m.tests[:idx], m.tests[idx+1:]...)
	if len(m.tests) == 0 {
		m.spinnerLive = false
	}
}

func (m *Model) isNodeTesting(groupTag, nodeTag string) bool {
	for _, pt := range m.tests {
		if pt.groupTag != groupTag {
			continue
		}
		if _, ok := pt.inFlight[nodeTag]; ok {
			return true
		}
		if slices.Contains(pt.queue, nodeTag) {
			return true
		}
	}
	return false
}

func (m *Model) isGroupBatchPending(groupTag string) bool {
	for _, pt := range m.tests {
		if !pt.progressive && pt.groupTag == groupTag {
			return true
		}
	}
	return false
}

func (m *Model) currentGroup() (client.Group, bool) {
	if len(m.groups) == 0 || m.groupIdx < 0 || m.groupIdx >= len(m.groups) {
		return client.Group{}, false
	}
	return m.groups[m.groupIdx], true
}

func (m *Model) findGroup(tag string) (client.Group, bool) {
	for _, g := range m.groups {
		if g.Tag == tag {
			return g, true
		}
	}
	return client.Group{}, false
}

func (m *Model) moveNode(delta int) {
	g, ok := m.currentGroup()
	if !ok || len(g.Items) == 0 {
		return
	}
	next := max(0, min(len(g.Items)-1, m.nodeIdx+delta))
	m.nodeIdx = next
	m.ensureCursorVisible()
}

func (m *Model) moveGroup(delta int) {
	if len(m.groups) <= 1 {
		return
	}
	m.groupIdx = (m.groupIdx + delta + len(m.groups)) % len(m.groups)
	g := m.groups[m.groupIdx]
	m.nodeIdx = 0
	m.scrollOffset = 0
	for i, n := range g.Items {
		if n.Tag == g.Selected {
			m.nodeIdx = i
			break
		}
	}
	m.ensureCursorVisible()
}

func (m *Model) selectCurrentNode() tea.Cmd {
	if m.connState != stateConnected || m.session == nil {
		return nil
	}
	g, ok := m.currentGroup()
	if !ok || len(g.Items) == 0 {
		return nil
	}
	if !g.Selectable {
		return m.setToast(fmt.Sprintf("%s (%s) 不支持手动切换", g.Tag, g.Type), true)
	}
	node := g.Items[m.nodeIdx]
	if node.Tag == g.Selected {
		return nil
	}
	sess := m.session
	sid := m.sessionID
	groupTag := g.Tag
	nodeTag := node.Tag
	return func() tea.Msg {
		err := sess.SelectOutbound(groupTag, nodeTag)
		return actionDoneMsg{
			sessionID: sid,
			toast:     fmt.Sprintf("已切换 %s -> %s", groupTag, nodeTag),
			err:       err,
		}
	}
}

func (m *Model) triggerURLTest(wholeGroup bool) tea.Cmd {
	if m.connState != stateConnected || m.session == nil {
		return nil
	}
	g, ok := m.currentGroup()
	if !ok || len(g.Items) == 0 {
		return nil
	}

	if !wholeGroup || client.CanTestProgressive(g, m.groups) {
		var queue []string
		if wholeGroup {
			seen := make(map[string]struct{}, len(g.Items))
			for _, item := range g.Items {
				if _, dup := seen[item.Tag]; dup || m.isNodeTesting(g.Tag, item.Tag) {
					continue
				}
				seen[item.Tag] = struct{}{}
				queue = append(queue, item.Tag)
			}
		} else {
			tag := g.Items[m.nodeIdx].Tag
			if m.isNodeTesting(g.Tag, tag) {
				return nil
			}
			queue = []string{tag}
		}
		if len(queue) == 0 {
			return nil
		}

		m.nextTestID++
		pt := &pendingTest{
			id:          m.nextTestID,
			groupTag:    g.Tag,
			progressive: true,
			inFlight:    make(map[string]nodeSnapshot, min(len(queue), maxConcurrentTests)),
			queue:       queue,
		}
		m.tests = append(m.tests, pt)
		cmds := m.dispatchQueuedTests(pt)
		if cmd := m.ensureSpinner(); cmd != nil {
			cmds = append(cmds, cmd)
		}
		return batchCmds(cmds)
	}

	if m.isGroupBatchPending(g.Tag) {
		return nil
	}
	m.nextTestID++
	tid := m.nextTestID
	snaps := make(map[string]nodeSnapshot, len(g.Items))
	for _, item := range g.Items {
		snaps[item.Tag] = nodeSnapshot{testTime: item.URLTestTime, delay: item.URLTestDelay}
	}
	m.tests = append(m.tests, &pendingTest{
		id:       tid,
		groupTag: g.Tag,
		inFlight: snaps,
	})

	sess := m.session
	sid := m.sessionID
	targetTag := g.Tag
	cmds := []tea.Cmd{
		func() tea.Msg {
			err := sess.URLTest(targetTag)
			return actionDoneMsg{sessionID: sid, testID: tid, err: err}
		},
		tea.Tick(groupTestTimeoutFor(len(g.Items)), func(time.Time) tea.Msg {
			return testTimeoutMsg{sessionID: sid, testID: tid}
		}),
	}
	if cmd := m.ensureSpinner(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	return batchCmds(cmds)
}

func (m *Model) dispatchQueuedTests(pt *pendingTest) []tea.Cmd {
	if m.session == nil || len(pt.queue) == 0 {
		return nil
	}
	g, ok := m.findGroup(pt.groupTag)
	if !ok {
		pt.queue = nil
		return nil
	}
	items := make(map[string]client.Node, len(g.Items))
	for _, it := range g.Items {
		items[it.Tag] = it
	}

	sess := m.session
	sid := m.sessionID
	tid := pt.id
	var cmds []tea.Cmd

	for len(pt.inFlight) < maxConcurrentTests && len(pt.queue) > 0 {
		tag := pt.queue[0]
		pt.queue = pt.queue[1:]
		item, exists := items[tag]
		if !exists {
			continue
		}
		pt.inFlight[tag] = nodeSnapshot{testTime: item.URLTestTime, delay: item.URLTestDelay}
		nodeTag := tag
		cmds = append(cmds,
			func() tea.Msg {
				err := sess.URLTest(nodeTag)
				return actionDoneMsg{sessionID: sid, testID: tid, nodeTag: nodeTag, err: err}
			},
			tea.Tick(nodeTestTimeout, func(time.Time) tea.Msg {
				return testTimeoutMsg{sessionID: sid, testID: tid, nodeTag: nodeTag}
			}),
		)
	}
	return cmds
}

func groupTestTimeoutFor(itemCount int) time.Duration {
	batches := max(1, (itemCount+maxConcurrentTests-1)/maxConcurrentTests)
	d := max(nodeTestTimeout, time.Duration(batches)*groupTestBatchBudget)
	return min(maxGroupTestTimeout, d)
}

func (m *Model) ensureSpinner() tea.Cmd {
	if m.spinnerLive || len(m.tests) == 0 {
		return nil
	}
	m.spinnerID++
	m.spinnerLive = true
	return spinnerTick(m.sessionID, m.spinnerID)
}

func (m *Model) cycleClashMode() tea.Cmd {
	if m.connState != stateConnected || m.session == nil || !m.mode.Available || len(m.mode.Modes) <= 1 {
		return nil
	}
	nextIdx := 0
	for i, mode := range m.mode.Modes {
		if strings.EqualFold(mode, m.mode.Current) {
			nextIdx = (i + 1) % len(m.mode.Modes)
			break
		}
	}
	nextMode := m.mode.Modes[nextIdx]
	sess := m.session
	sid := m.sessionID
	return func() tea.Msg {
		err := sess.SetClashMode(nextMode)
		return actionDoneMsg{
			sessionID: sid,
			toast:     "模式 -> " + nextMode,
			err:       err,
		}
	}
}

func (m *Model) setToast(text string, isErr bool) tea.Cmd {
	m.toastID++
	id := m.toastID
	m.toastText = text
	m.toastIsErr = isErr
	m.ensureCursorVisible()
	ttl := toastInfoTTL
	if isErr {
		ttl = toastErrTTL
	}
	return tea.Tick(ttl, func(time.Time) tea.Msg {
		return clearToastMsg{id: id}
	})
}

func spinnerTick(sessionID, spinnerID uint64) tea.Cmd {
	return tea.Tick(spinnerInterval, func(time.Time) tea.Msg {
		return spinnerTickMsg{sessionID: sessionID, spinnerID: spinnerID}
	})
}

func batchCmds(cmds []tea.Cmd) tea.Cmd {
	switch len(cmds) {
	case 0:
		return nil
	case 1:
		return cmds[0]
	default:
		return tea.Batch(cmds...)
	}
}

func (m *Model) hasFooterNotice() bool {
	if m.uiMode == modeConfirmDelete || m.toastText != "" {
		return true
	}
	return m.connState == stateConnected && m.version.APIVersion != 0 && m.version.APIVersion != daemon.APIVersion
}

func (m *Model) showStatusBar() bool {
	return m.uiMode != modeForm && m.uiMode != modeHelp && m.connState == stateConnected && m.hasStatus
}

func (m *Model) visibleRows() int {
	// Header (1 + optional status + divider) + body padding (2) + group header (1-2) + footer (2-3).
	reserved := 7
	if m.showStatusBar() {
		reserved++
	}
	if len(m.groups) > 1 {
		reserved++
	}
	if m.hasFooterNotice() {
		reserved++
	}
	if m.height <= reserved+1 {
		return 1
	}
	return m.height - reserved
}

func (m *Model) ensureCursorVisible() {
	g, ok := m.currentGroup()
	if !ok || len(g.Items) == 0 {
		m.scrollOffset = 0
		return
	}
	vis := m.visibleRows()
	if m.nodeIdx < m.scrollOffset {
		m.scrollOffset = m.nodeIdx
	} else if m.nodeIdx >= m.scrollOffset+vis {
		m.scrollOffset = m.nodeIdx - vis + 1
	}
	maxOffset := max(0, len(g.Items)-vis)
	m.scrollOffset = max(0, min(m.scrollOffset, maxOffset))
}
