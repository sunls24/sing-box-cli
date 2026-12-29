package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"charm.land/lipgloss/v2"

	"github.com/sunls24/sing-box-cli/internal/client"
	"github.com/sunls24/sing-box-cli/internal/config"
)

const (
	maxConcurrentTests     = 10
	defaultInitialTimeout  = 5 * time.Second
	defaultStatusGrace     = 150 * time.Millisecond
	defaultNodeTestTimeout = 16 * time.Second
	maxGroupTestTimeout    = 90 * time.Second
)

// ExitError carries a process exit code for the CLI entrypoint.
type ExitError struct {
	Code int
	Err  error
}

func (e *ExitError) Error() string { return e.Err.Error() }
func (e *ExitError) Unwrap() error { return e.Err }

func usageError(format string, args ...any) error {
	return &ExitError{Code: 2, Err: fmt.Errorf(format, args...)}
}

// Options holds parsed global flags and remaining positional arguments.
type Options struct {
	Backend string
	JSON    bool
	Version bool
	Help    bool
	Args    []string
}

// ParseArgs parses global flags before or after the subcommand without third-party libraries.
func ParseArgs(args []string) (Options, error) {
	var opts Options
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			opts.Args = append(opts.Args, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			opts.Args = append(opts.Args, arg)
			continue
		}

		trimmed := strings.TrimPrefix(arg, "-")
		trimmed = strings.TrimPrefix(trimmed, "-")
		name, val, hasVal := strings.Cut(trimmed, "=")

		switch name {
		case "h", "help":
			b, err := parseBoolFlag(arg, val, hasVal)
			if err != nil {
				return Options{}, err
			}
			opts.Help = b
		case "version":
			b, err := parseBoolFlag(arg, val, hasVal)
			if err != nil {
				return Options{}, err
			}
			opts.Version = b
		case "json":
			b, err := parseBoolFlag(arg, val, hasVal)
			if err != nil {
				return Options{}, err
			}
			opts.JSON = b
		case "b":
			if hasVal {
				if strings.TrimSpace(val) == "" {
					return Options{}, usageError("参数 -b 缺少后端名称")
				}
				opts.Backend = val
			} else {
				if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" || strings.HasPrefix(args[i+1], "-") {
					return Options{}, usageError("参数 -b 缺少后端名称")
				}
				i++
				opts.Backend = args[i]
			}
		default:
			return Options{}, usageError("未知参数 %q", arg)
		}
	}
	return opts, nil
}

func parseBoolFlag(arg, val string, hasVal bool) (bool, error) {
	if !hasVal {
		return true, nil
	}
	b, err := strconv.ParseBool(val)
	if err != nil {
		return false, usageError("参数 %s 的布尔值无效: %q", arg, val)
	}
	return b, nil
}

// ResolveBackend returns the target backend and its index, without modifying config.
func ResolveBackend(resolved config.Resolved, name string) (config.Backend, int, error) {
	if len(resolved.Backends) == 0 {
		return config.Backend{}, -1, fmt.Errorf("未找到配置文件（%s），请先运行 sb 完成初始配置", config.ShortPath(resolved.ConfigPath))
	}
	if name == "" {
		idx := resolved.Initial
		if idx < 0 || idx >= len(resolved.Backends) {
			idx = 0
		}
		return resolved.Backends[idx], idx, nil
	}
	names := make([]string, len(resolved.Backends))
	for i, b := range resolved.Backends {
		names[i] = b.Name
		if b.Name == name {
			return b, i, nil
		}
	}
	return config.Backend{}, -1, fmt.Errorf("未找到后端 %q（可选: %s）", name, strings.Join(names, ", "))
}

// WriteUsage writes concise CLI help text.
func WriteUsage(w io.Writer, configPath string) {
	fmt.Fprint(w, `用法:
  sb [-b 后端]                           启动交互界面 (TUI)
  sb <命令> [参数] [-b 后端] [-json]     非交互命令行控制

命令:
  backends                  列出已配置的后端
  status                    查看版本、模式、分组与节点延迟
  select [分组] <节点>      切换节点（单可选分组时可省略分组）
  mode [模式]               查看或切换模式
  test [分组|节点]          测速并等待延迟结果（单分组时可省略目标）

全局参数:
  -b <名称>   指定后端（默认使用当前默认后端，不修改配置）
  -json       以 JSON 格式输出（仅适用于子命令）
  -version    显示版本号并退出
  -h          显示帮助
`)
	if p := config.ShortPath(configPath); p != "" {
		fmt.Fprintf(w, "\n配置: %s\n", p)
	}
}

// Runner executes non-interactive CLI subcommands.
type Runner struct {
	Out              io.Writer
	Dial             client.DialFunc
	groupTestTimeout time.Duration
	nodeTestTimeout  time.Duration
	statusGrace      time.Duration
}

func (r *Runner) out() io.Writer {
	if r.Out != nil {
		return r.Out
	}
	return os.Stdout
}

func (r *Runner) dialFn() client.DialFunc {
	if r.Dial != nil {
		return r.Dial
	}
	return client.Dial
}

func (r *Runner) groupTimeout(itemCount int) time.Duration {
	if r.groupTestTimeout > 0 {
		return r.groupTestTimeout
	}
	batches := max(1, (itemCount+maxConcurrentTests-1)/maxConcurrentTests)
	return min(maxGroupTestTimeout, time.Duration(batches)*r.nodeTimeout()+5*time.Second)
}

func (r *Runner) nodeTimeout() time.Duration {
	if r.nodeTestTimeout > 0 {
		return r.nodeTestTimeout
	}
	return defaultNodeTestTimeout
}

func (r *Runner) statusGraceTimeout() time.Duration {
	if r.statusGrace > 0 {
		return r.statusGrace
	}
	return defaultStatusGrace
}

// Run dispatches the subcommand in opts.Args.
func (r *Runner) Run(ctx context.Context, resolved config.Resolved, opts Options) error {
	if len(opts.Args) == 0 {
		return usageError("缺少子命令")
	}
	cmd := opts.Args[0]
	args := opts.Args[1:]

	switch cmd {
	case "backends":
		return r.runBackends(resolved, opts, args)
	case "status":
		return r.runStatus(ctx, resolved, opts, args)
	case "select":
		return r.runSelect(ctx, resolved, opts, args)
	case "mode":
		return r.runMode(ctx, resolved, opts, args)
	case "test":
		return r.runTest(ctx, resolved, opts, args)
	default:
		return usageError("不支持的命令 %q（可选: backends, status, select, mode, test）", cmd)
	}
}

// --- JSON output schemas ---

type backendItem struct {
	Name    string `json:"name"`
	URL     string `json:"url"`
	Default bool   `json:"default"`
}

type backendsOutput struct {
	Default  string        `json:"default"`
	Backends []backendItem `json:"backends"`
}

type modeInfo struct {
	Available bool     `json:"available"`
	Current   string   `json:"current,omitempty"`
	Modes     []string `json:"modes,omitempty"`
}

type nodeItem struct {
	Tag     string `json:"tag"`
	Type    string `json:"type"`
	DelayMs *int32 `json:"delay_ms"`
}

type groupItem struct {
	Tag        string     `json:"tag"`
	Type       string     `json:"type"`
	Selectable bool       `json:"selectable"`
	Selected   string     `json:"selected"`
	Items      []nodeItem `json:"items"`
}

type statusOutput struct {
	Backend     string      `json:"backend"`
	URL         string      `json:"url"`
	Version     string      `json:"version"`
	APIVersion  int32       `json:"api_version"`
	MemoryBytes *uint64     `json:"memory_bytes,omitempty"`
	Mode        modeInfo    `json:"mode"`
	Groups      []groupItem `json:"groups"`
}

type selectOutput struct {
	Backend  string `json:"backend"`
	Group    string `json:"group"`
	Selected string `json:"selected"`
}

type modeOutput struct {
	Backend string   `json:"backend"`
	Current string   `json:"current"`
	Modes   []string `json:"modes"`
}

type testResultItem struct {
	Tag     string `json:"tag"`
	Type    string `json:"type"`
	DelayMs *int32 `json:"delay_ms"`
	Timeout bool   `json:"timeout,omitempty"`
}

type testOutput struct {
	Backend  string           `json:"backend"`
	Target   string           `json:"target"`
	Kind     string           `json:"kind"`
	Selected string           `json:"selected,omitempty"`
	Results  []testResultItem `json:"results"`
}

// --- Subcommands ---

func (r *Runner) runBackends(resolved config.Resolved, opts Options, args []string) error {
	if len(args) > 0 {
		return usageError("用法: sb backends")
	}
	if opts.Backend != "" {
		return usageError("-b 不适用于 backends")
	}
	_, defIdx, err := ResolveBackend(resolved, "")
	if err != nil {
		return err
	}

	out := backendsOutput{
		Default:  resolved.Backends[defIdx].Name,
		Backends: make([]backendItem, len(resolved.Backends)),
	}
	for i, b := range resolved.Backends {
		out.Backends[i] = backendItem{
			Name:    b.Name,
			URL:     b.URL,
			Default: i == defIdx,
		}
	}

	if opts.JSON {
		return writeJSON(r.out(), out)
	}

	maxName := 0
	for _, b := range out.Backends {
		if w := lipgloss.Width(b.Name); w > maxName {
			maxName = w
		}
	}
	w := r.out()
	for _, b := range out.Backends {
		mark := " "
		if b.Default {
			mark = "*"
		}
		fmt.Fprintf(w, "%s %s  %s\n", mark, padRight(b.Name, maxName), b.URL)
	}
	return nil
}

func (r *Runner) runStatus(ctx context.Context, resolved config.Resolved, opts Options, args []string) error {
	if len(args) > 0 {
		return usageError("用法: sb status")
	}
	backend, _, err := ResolveBackend(resolved, opts.Backend)
	if err != nil {
		return err
	}
	res, err := r.dial(ctx, backend)
	if err != nil {
		return err
	}
	defer res.Session.Close()

	groups, st, err := r.waitInitialStatus(ctx, res.Session)
	if err != nil {
		return err
	}

	var memPtr *uint64
	if st != nil && st.Memory > 0 {
		m := st.Memory
		memPtr = &m
	}

	out := statusOutput{
		Backend:     backend.Name,
		URL:         backend.URL,
		Version:     res.Version.Version,
		APIVersion:  res.Version.APIVersion,
		MemoryBytes: memPtr,
		Mode: modeInfo{
			Available: res.Mode.Available,
			Current:   res.Mode.Current,
			Modes:     res.Mode.Modes,
		},
		Groups: convertGroups(groups),
	}

	if opts.JSON {
		return writeJSON(r.out(), out)
	}

	w := r.out()
	fmt.Fprintf(w, "backend: %s (%s)\n", out.Backend, out.URL)
	if out.Version != "" {
		fmt.Fprintf(w, "version: v%s\n", strings.TrimPrefix(out.Version, "v"))
	}
	if out.Mode.Available {
		fmt.Fprintf(w, "mode:    %s (%s)\n", out.Mode.Current, strings.Join(out.Mode.Modes, ", "))
	}
	if out.MemoryBytes != nil {
		fmt.Fprintf(w, "memory:  %s\n", client.FormatBytes(*out.MemoryBytes))
	}
	for _, g := range out.Groups {
		fmt.Fprintf(w, "\n[%s] %s -> %s\n", g.Tag, g.Type, g.Selected)
		writeNodeRows(w, g.Items, g.Selected)
	}
	return nil
}

func (r *Runner) runSelect(ctx context.Context, resolved config.Resolved, opts Options, args []string) error {
	if len(args) != 1 && len(args) != 2 {
		return usageError("用法: sb select [分组] <节点>")
	}
	backend, _, err := ResolveBackend(resolved, opts.Backend)
	if err != nil {
		return err
	}
	res, err := r.dial(ctx, backend)
	if err != nil {
		return err
	}
	defer res.Session.Close()

	var groupTag, nodeTag string
	if len(args) == 2 {
		groupTag, nodeTag = args[0], args[1]
	} else {
		nodeTag = args[0]
		groups, err := r.waitInitialGroups(ctx, res.Session)
		if err != nil {
			return err
		}
		var selectable []string
		for _, g := range groups {
			if g.Selectable {
				selectable = append(selectable, g.Tag)
			}
		}
		switch len(selectable) {
		case 0:
			return errors.New("当前后端没有可手动切换的分组")
		case 1:
			groupTag = selectable[0]
		default:
			return fmt.Errorf("存在多个可选分组（%s），请指定分组：sb select <分组> <节点>", strings.Join(selectable, ", "))
		}
	}

	if err := res.Session.SelectOutbound(groupTag, nodeTag); err != nil {
		return fmt.Errorf("切换节点失败: %s", client.FormatError(err))
	}

	out := selectOutput{
		Backend:  backend.Name,
		Group:    groupTag,
		Selected: nodeTag,
	}
	if opts.JSON {
		return writeJSON(r.out(), out)
	}
	fmt.Fprintf(r.out(), "已切换 %s -> %s\n", out.Group, out.Selected)
	return nil
}

func (r *Runner) runMode(ctx context.Context, resolved config.Resolved, opts Options, args []string) error {
	if len(args) > 1 {
		return usageError("用法: sb mode [模式]")
	}
	backend, _, err := ResolveBackend(resolved, opts.Backend)
	if err != nil {
		return err
	}
	res, err := r.dial(ctx, backend)
	if err != nil {
		return err
	}
	defer res.Session.Close()

	if !res.Mode.Available {
		return errors.New("当前后端未启用模式切换")
	}

	if len(args) == 0 {
		out := modeOutput{
			Backend: backend.Name,
			Current: res.Mode.Current,
			Modes:   res.Mode.Modes,
		}
		if opts.JSON {
			return writeJSON(r.out(), out)
		}
		fmt.Fprintf(r.out(), "%s (%s)\n", out.Current, strings.Join(out.Modes, ", "))
		return nil
	}

	target := args[0]
	matched := ""
	for _, m := range res.Mode.Modes {
		if strings.EqualFold(m, target) {
			matched = m
			break
		}
	}
	if matched == "" {
		return fmt.Errorf("不支持的模式 %q（可选: %s）", target, strings.Join(res.Mode.Modes, ", "))
	}

	if err := res.Session.SetClashMode(matched); err != nil {
		return fmt.Errorf("切换模式失败: %s", client.FormatError(err))
	}

	out := modeOutput{
		Backend: backend.Name,
		Current: matched,
		Modes:   res.Mode.Modes,
	}
	if opts.JSON {
		return writeJSON(r.out(), out)
	}
	fmt.Fprintf(r.out(), "已切换模式 -> %s\n", out.Current)
	return nil
}

type nodeSnapshot struct {
	testTime int64
	delay    int32
}

func (r *Runner) runTest(ctx context.Context, resolved config.Resolved, opts Options, args []string) error {
	if len(args) > 1 {
		return usageError("用法: sb test [分组|节点]")
	}
	backend, _, err := ResolveBackend(resolved, opts.Backend)
	if err != nil {
		return err
	}
	res, err := r.dial(ctx, backend)
	if err != nil {
		return err
	}
	defer res.Session.Close()

	groups, err := r.waitInitialGroups(ctx, res.Session)
	if err != nil {
		return err
	}

	var target string
	if len(args) == 1 {
		target = args[0]
	} else {
		switch len(groups) {
		case 0:
			return errors.New("当前后端没有分组")
		case 1:
			target = groups[0].Tag
		default:
			tags := make([]string, len(groups))
			for i, g := range groups {
				tags[i] = g.Tag
			}
			return fmt.Errorf("存在多个分组（%s），请指定目标：sb test <分组|节点>", strings.Join(tags, ", "))
		}
	}

	if g, ok := findGroup(groups, target); ok {
		return r.runGroupTest(ctx, backend, res.Session, groups, g, opts)
	}
	if n, ok := findNode(groups, target); ok {
		return r.runNodeTest(ctx, backend, res.Session, n, opts)
	}
	return fmt.Errorf("未找到分组或节点 %q", target)
}

func (r *Runner) runGroupTest(
	ctx context.Context,
	backend config.Backend,
	sess client.Session,
	groups []client.Group,
	target client.Group,
	opts Options,
) error {
	out := testOutput{
		Backend:  backend.Name,
		Target:   target.Tag,
		Kind:     "group",
		Selected: target.Selected,
		Results:  make([]testResultItem, 0, len(target.Items)),
	}
	if len(target.Items) == 0 {
		return r.writeTestOutput(opts, target.Type, out)
	}

	order := make([]string, 0, len(target.Items))
	latest := make(map[string]client.Node, len(target.Items))
	for _, it := range target.Items {
		if _, dup := latest[it.Tag]; dup {
			continue
		}
		order = append(order, it.Tag)
		latest[it.Tag] = it
	}

	type inFlightNode struct {
		snap     nodeSnapshot
		deadline time.Time
	}

	progressive := client.CanTestProgressive(target, groups)
	settled := make(map[string]bool, len(order))
	inFlight := make(map[string]inFlightNode, len(order))
	var queue []string

	errCh := make(chan error, len(order)+1)
	dispatch := func(tag string) {
		go func() {
			if err := sess.URLTest(tag); err != nil {
				errCh <- err
			}
		}()
	}

	dispatchQueued := func() {
		now := time.Now()
		for len(inFlight) < maxConcurrentTests && len(queue) > 0 {
			tag := queue[0]
			queue = queue[1:]
			n := latest[tag]
			inFlight[tag] = inFlightNode{
				snap:     nodeSnapshot{testTime: n.URLTestTime, delay: n.URLTestDelay},
				deadline: now.Add(r.nodeTimeout()),
			}
			dispatch(tag)
		}
	}

	if progressive {
		queue = append(queue, order...)
		dispatchQueued()
	} else {
		for _, tag := range order {
			n := latest[tag]
			inFlight[tag] = inFlightNode{
				snap: nodeSnapshot{testTime: n.URLTestTime, delay: n.URLTestDelay},
			}
		}
		dispatch(target.Tag)
	}

	groupTimer := time.NewTimer(r.groupTimeout(len(order)))
	defer groupTimer.Stop()

	var nodeTimer *time.Timer
	var nodeTimerCh <-chan time.Time
	armNodeTimer := func() {
		if !progressive || len(inFlight) == 0 {
			if nodeTimer != nil {
				nodeTimer.Stop()
				nodeTimerCh = nil
			}
			return
		}
		var earliest time.Time
		for _, entry := range inFlight {
			if earliest.IsZero() || entry.deadline.Before(earliest) {
				earliest = entry.deadline
			}
		}
		wait := max(time.Duration(0), time.Until(earliest))
		if nodeTimer == nil {
			nodeTimer = time.NewTimer(wait)
		} else {
			nodeTimer.Reset(wait)
		}
		nodeTimerCh = nodeTimer.C
	}
	defer func() {
		if nodeTimer != nil {
			nodeTimer.Stop()
		}
	}()
	armNodeTimer()

	selected := target.Selected
waitLoop:
	for len(inFlight) > 0 || len(queue) > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-errCh:
			return fmt.Errorf("测速失败: %s", client.FormatError(err))
		case <-groupTimer.C:
			break waitLoop
		case <-nodeTimerCh:
			now := time.Now()
			for tag, entry := range inFlight {
				if !now.Before(entry.deadline) {
					delete(inFlight, tag)
				}
			}
			dispatchQueued()
			armNodeTimer()
		case ev, ok := <-sess.Events():
			if !ok {
				return errors.New("连接已关闭")
			}
			switch ev.Kind {
			case client.EventError:
				return fmt.Errorf("测速中断: %s", client.FormatError(ev.Err))
			case client.EventGroups:
				g, found := findGroup(ev.Groups, target.Tag)
				if !found {
					continue
				}
				selected = g.Selected
				for _, it := range g.Items {
					if _, tracked := latest[it.Tag]; !tracked {
						continue
					}
					latest[it.Tag] = it
					entry, active := inFlight[it.Tag]
					if !active {
						continue
					}
					if it.URLTestTime != entry.snap.testTime || it.URLTestDelay != entry.snap.delay {
						settled[it.Tag] = true
						delete(inFlight, it.Tag)
					}
				}
				if progressive {
					dispatchQueued()
					armNodeTimer()
				}
			}
		}
	}

	out.Selected = selected
	for _, tag := range order {
		n := latest[tag]
		ok := settled[tag] && n.URLTestTime > 0
		out.Results = append(out.Results, testResultItem{
			Tag:     n.Tag,
			Type:    n.Type,
			DelayMs: delayPtr(n.URLTestDelay, ok),
			Timeout: !ok,
		})
	}
	return r.writeTestOutput(opts, target.Type, out)
}

func (r *Runner) runNodeTest(
	ctx context.Context,
	backend config.Backend,
	sess client.Session,
	target client.Node,
	opts Options,
) error {
	prev := nodeSnapshot{testTime: target.URLTestTime, delay: target.URLTestDelay}
	if err := sess.URLTest(target.Tag); err != nil {
		return fmt.Errorf("测速失败: %s", client.FormatError(err))
	}

	timer := time.NewTimer(r.nodeTimeout())
	defer timer.Stop()

	latest := target
	settled := false
waitLoop:
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			break waitLoop
		case ev, ok := <-sess.Events():
			if !ok {
				return errors.New("连接已关闭")
			}
			switch ev.Kind {
			case client.EventError:
				return fmt.Errorf("测速中断: %s", client.FormatError(ev.Err))
			case client.EventGroups:
				n, found := findNode(ev.Groups, target.Tag)
				if !found {
					continue
				}
				latest = n
				if n.URLTestTime != prev.testTime || n.URLTestDelay != prev.delay {
					settled = true
					break waitLoop
				}
			}
		}
	}

	ok := settled && latest.URLTestTime > 0
	item := testResultItem{
		Tag:     latest.Tag,
		Type:    latest.Type,
		DelayMs: delayPtr(latest.URLTestDelay, ok),
		Timeout: !ok,
	}
	out := testOutput{
		Backend: backend.Name,
		Target:  target.Tag,
		Kind:    "node",
		Results: []testResultItem{item},
	}
	return r.writeTestOutput(opts, "", out)
}

// --- Helpers ---

func (r *Runner) dial(ctx context.Context, backend config.Backend) (client.ConnectResult, error) {
	res, err := r.dialFn()(ctx, backend.URL, backend.Secret)
	if err != nil {
		return client.ConnectResult{}, fmt.Errorf("连接后端 %s 失败: %s", backend.Name, client.FormatError(err))
	}
	return res, nil
}

func (r *Runner) waitInitialStatus(ctx context.Context, sess client.Session) ([]client.Group, *client.Status, error) {
	timer := time.NewTimer(defaultInitialTimeout)
	defer timer.Stop()
	timerCh := timer.C

	var (
		groups    []client.Group
		hasGroups bool
		st        *client.Status
		grace     *time.Timer
		graceCh   <-chan time.Time
	)
	defer func() {
		if grace != nil {
			grace.Stop()
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-timerCh:
			return nil, nil, errors.New("获取分组列表超时")
		case <-graceCh:
			return groups, st, nil
		case ev, ok := <-sess.Events():
			if !ok {
				if hasGroups {
					return groups, st, nil
				}
				return nil, nil, errors.New("连接已关闭")
			}
			switch ev.Kind {
			case client.EventError:
				return nil, nil, fmt.Errorf("获取分组列表失败: %s", client.FormatError(ev.Err))
			case client.EventStatus:
				v := ev.Status
				st = &v
				if hasGroups {
					return groups, st, nil
				}
			case client.EventGroups:
				groups = ev.Groups
				hasGroups = true
				if st != nil {
					return groups, st, nil
				}
				if grace == nil {
					timer.Stop()
					timerCh = nil
					grace = time.NewTimer(r.statusGraceTimeout())
					graceCh = grace.C
				}
			}
		}
	}
}

func (r *Runner) waitInitialGroups(ctx context.Context, sess client.Session) ([]client.Group, error) {
	timer := time.NewTimer(defaultInitialTimeout)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			return nil, errors.New("获取分组列表超时")
		case ev, ok := <-sess.Events():
			if !ok {
				return nil, errors.New("连接已关闭")
			}
			switch ev.Kind {
			case client.EventError:
				return nil, fmt.Errorf("获取分组列表失败: %s", client.FormatError(ev.Err))
			case client.EventGroups:
				return ev.Groups, nil
			}
		}
	}
}

func findGroup(groups []client.Group, tag string) (client.Group, bool) {
	for _, g := range groups {
		if g.Tag == tag {
			return g, true
		}
	}
	return client.Group{}, false
}

func findNode(groups []client.Group, tag string) (client.Node, bool) {
	for _, g := range groups {
		for _, n := range g.Items {
			if n.Tag == tag {
				return n, true
			}
		}
	}
	return client.Node{}, false
}

func convertGroups(src []client.Group) []groupItem {
	out := make([]groupItem, len(src))
	for i, g := range src {
		items := make([]nodeItem, len(g.Items))
		for j, n := range g.Items {
			items[j] = nodeItem{
				Tag:     n.Tag,
				Type:    n.Type,
				DelayMs: delayPtr(n.URLTestDelay, n.URLTestTime > 0),
			}
		}
		out[i] = groupItem{
			Tag:        g.Tag,
			Type:       g.Type,
			Selectable: g.Selectable,
			Selected:   g.Selected,
			Items:      items,
		}
	}
	return out
}

func (r *Runner) writeTestOutput(opts Options, groupType string, out testOutput) error {
	if opts.JSON {
		return writeJSON(r.out(), out)
	}
	w := r.out()
	if out.Kind == "group" {
		fmt.Fprintf(w, "[%s] %s -> %s\n", out.Target, groupType, out.Selected)
		rows := make([]nodeItem, len(out.Results))
		for i, it := range out.Results {
			rows[i] = nodeItem{Tag: it.Tag, Type: it.Type, DelayMs: it.DelayMs}
		}
		writeNodeRows(w, rows, out.Selected)
		return nil
	}
	for _, it := range out.Results {
		fmt.Fprintf(w, "%s  %s  %s\n", it.Tag, it.Type, formatDelay(it.DelayMs))
	}
	return nil
}

func writeNodeRows(w io.Writer, items []nodeItem, selected string) {
	maxTag, maxType := 0, 0
	for _, it := range items {
		if tw := lipgloss.Width(it.Tag); tw > maxTag {
			maxTag = tw
		}
		if tw := lipgloss.Width(it.Type); tw > maxType {
			maxType = tw
		}
	}
	for _, it := range items {
		mark := " "
		if it.Tag == selected {
			mark = "*"
		}
		fmt.Fprintf(w, "  %s %s  %s  %s\n", mark, padRight(it.Tag, maxTag), padRight(it.Type, maxType), formatDelay(it.DelayMs))
	}
}

func padRight(s string, width int) string {
	w := lipgloss.Width(s)
	if w >= width {
		return s
	}
	return s + strings.Repeat(" ", width-w)
}

func delayPtr(ms int32, ok bool) *int32 {
	if !ok {
		return nil
	}
	v := ms
	return &v
}

func formatDelay(ms *int32) string {
	if ms == nil {
		return "--"
	}
	return fmt.Sprintf("%dms", *ms)
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
