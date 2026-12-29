package ui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/sunls24/sing-box-cli/internal/client"
	"github.com/sunls24/sing-box-cli/internal/config"
	"github.com/sunls24/sing-box-cli/internal/daemon"
)

func (m *Model) View() tea.View {
	var b strings.Builder
	w := max(24, m.width)

	b.WriteString(m.renderHeader(w))
	b.WriteByte('\n')
	if m.showStatusBar() {
		b.WriteString(m.renderStatusBar(w))
		b.WriteByte('\n')
	}
	b.WriteString(styleFaint.Render(strings.Repeat("─", w)))
	b.WriteByte('\n')
	switch m.uiMode {
	case modeForm:
		b.WriteString(m.renderForm(w))
	case modeHelp:
		b.WriteString(m.renderHelp(w))
	default:
		b.WriteString(m.renderBody(w))
	}
	b.WriteByte('\n')
	b.WriteString(m.renderFooter(w))

	v := tea.NewView(b.String())
	v.AltScreen = true
	return v
}

func (m *Model) renderHeader(w int) string {
	if len(m.backends) == 0 {
		return " " + styleAccentBold.Render("sb") + "  " + styleMuted.Render("初始配置")
	}

	var dot, suffix string
	switch m.connState {
	case stateConnecting:
		dot = styleYellow.Render("◌")
		suffix = "  " + styleMuted.Render("连接中")
	case stateConnected:
		dot = styleGreen.Render("●")
		if m.version.Version != "" {
			suffix += "  " + styleMuted.Render("v"+m.version.Version)
		}
		if m.mode.Available && m.mode.Current != "" {
			suffix += "  " + styleAccentBold.Render("["+m.mode.Current+"]")
		}
	case stateError:
		dot = styleRed.Render("✕")
		suffix = "  " + styleRed.Render("已断开")
	}

	if len(m.backends) == 1 {
		name := m.backends[0].Name
		prefix := dot + " "
		avail := max(4, w-1-lipgloss.Width(prefix)-lipgloss.Width(suffix))
		return " " + prefix + truncate(name, avail) + suffix
	}

	tabs := make([]string, len(m.backends))
	for i, b := range m.backends {
		if i == m.backendIdx {
			tabs[i] = dot + " " + styleAccentBold.Render("["+b.Name+"]")
		} else {
			tabs[i] = styleMuted.Render(b.Name)
		}
	}
	gap := ""
	if suffix != "" {
		gap = "  " + styleFaint.Render("│")
	}
	tabsMaxW := max(10, w-1-lipgloss.Width(gap)-lipgloss.Width(suffix))
	return " " + fitTabs(tabs, m.backendIdx, "  ", tabsMaxW) + gap + suffix
}

func (m *Model) renderStatusBar(w int) string {
	var parts []string
	var trafficPlain string
	if m.status.TrafficAvailable {
		up := client.FormatRate(m.status.Uplink)
		down := client.FormatRate(m.status.Downlink)
		parts = append(parts, styleAccent.Render("↑")+" "+up+"  "+styleGreen.Render("↓")+" "+down)
		trafficPlain = "↑ " + up + "  ↓ " + down
	}
	if m.status.Memory > 0 {
		parts = append(parts, styleMuted.Render(client.FormatBytes(m.status.Memory)))
	}
	parts = append(parts, styleMuted.Render(fmt.Sprintf("%d 连接", m.status.ActiveConnections())))

	maxW := max(10, w-1)
	joined := fitJoined(parts, "  "+styleFaint.Render("·")+"  ", maxW)
	if joined == "" && trafficPlain != "" {
		joined = styleMuted.Render(truncate(trafficPlain, maxW))
	}
	return " " + joined
}

func (m *Model) renderBody(w int) string {
	switch m.connState {
	case stateConnecting:
		return "\n " + styleMuted.Render(truncate("正在连接 "+m.backends[m.backendIdx].URL+" ...", max(12, w-1))) + "\n"
	case stateError:
		var b strings.Builder
		b.WriteString("\n " + styleRed.Render(truncate(m.connErr, max(12, w-1))))
		b.WriteString("\n " + styleMuted.Render(truncate("地址: "+m.backends[m.backendIdx].URL, max(12, w-1))))
		b.WriteByte('\n')
		return b.String()
	}

	if m.groups == nil {
		return "\n " + styleMuted.Render("正在加载分组...") + "\n"
	}
	if len(m.groups) == 0 {
		return "\n " + styleMuted.Render("暂无可用分组") + "\n"
	}

	lines := []string{""}
	g := m.groups[m.groupIdx]

	if len(m.groups) > 1 {
		gtabs := make([]string, len(m.groups))
		for i, grp := range m.groups {
			if i == m.groupIdx {
				gtabs[i] = styleAccentBold.Render(grp.Tag)
			} else {
				gtabs[i] = styleMuted.Render(grp.Tag)
			}
		}
		lines = append(lines, " "+fitTabs(gtabs, m.groupIdx, styleMuted.Render("  ·  "), max(10, w-1)))
	}

	meta := fmt.Sprintf(" %s · %s", g.Tag, g.Type)
	if g.Selected != "" {
		meta += " · " + g.Selected
	}
	if len(g.Items) > m.visibleRows() {
		meta += fmt.Sprintf("  [%d/%d]", m.nodeIdx+1, len(g.Items))
	}
	lines = append(lines, styleMuted.Render(truncate(meta, w)))

	vis := m.visibleRows()
	start := m.scrollOffset
	end := min(len(g.Items), start+vis)

	// Column layout: " ▸ ● <tag>  <type> <delay>"
	maxName, maxType := 0, 0
	for _, item := range g.Items {
		maxName = max(maxName, lipgloss.Width(item.Tag))
		maxType = max(maxType, lipgloss.Width(item.Type))
	}
	delayCol := 8
	typeCol := max(6, min(12, maxType))
	fixed := 6 + typeCol + delayCol + 3
	availName := max(12, min(36, w-fixed))
	nameCol := min(availName, max(14, maxName+2))

	for i := start; i < end; i++ {
		item := g.Items[i]
		isCursor := i == m.nodeIdx
		isSelected := item.Tag == g.Selected

		cursor := "  "
		if isCursor {
			cursor = styleAccentBold.Render("▸ ")
		}

		dot := styleFaint.Render("○")
		if isSelected {
			dot = styleGreen.Render("●")
		}

		nameText := padRight(truncate(item.Tag, nameCol), nameCol)
		if isCursor {
			nameText = styleAccentBold.Render(nameText)
		}

		typeText := styleMuted.Render(padRight(truncate(item.Type, typeCol), typeCol))
		delayText := m.formatDelay(g.Tag, item, delayCol)

		lines = append(lines, fmt.Sprintf(" %s%s %s  %s %s", cursor, dot, nameText, typeText, delayText))
	}
	lines = append(lines, "")

	return strings.Join(lines, "\n")
}

func (m *Model) renderForm(w int) string {
	f := m.form
	title := "新增后端"
	var subtitle string
	if f.isEdit {
		title = "编辑后端"
	} else if len(m.backends) == 0 {
		title = "首次配置后端"
		subtitle = "未找到配置文件，直接回车使用本地或修改为远程地址"
	}

	labels := [fieldCount]string{"名称", "地址", "密钥"}
	placeholders := [fieldCount]string{"如 router", "如 127.0.0.1:9090", "可选"}
	inputW := max(12, w-10)

	var lines []string
	lines = append(lines, "")
	lines = append(lines, " "+styleAccentBold.Render(title))
	if subtitle != "" {
		lines = append(lines, " "+styleMuted.Render(truncate(subtitle, max(12, w-1))))
	}
	lines = append(lines, "")

	for i := range fieldCount {
		focused := f.focus == i
		marker := "  "
		label := styleMuted.Render(padRight(labels[i], 5))
		if focused {
			marker = styleAccentBold.Render("▸ ")
			label = styleAccentBold.Render(padRight(labels[i], 5))
		}
		val := renderInputField(f.fields[i], f.cursors[i], i == fieldSecret, focused, placeholders[i], inputW)
		lines = append(lines, " "+marker+label+" "+val)
	}

	lines = append(lines, "")
	if m.cfgPath != "" {
		lines = append(lines, " "+styleFaint.Render(truncate("配置: "+config.ShortPath(m.cfgPath), max(12, w-1))))
		lines = append(lines, "")
	}
	return strings.Join(lines, "\n")
}

func (m *Model) renderHelp(w int) string {
	rows := [][2]string{
		{"j/k · ↑/↓", "移动节点"},
		{"h/l · ←/→", "切换分组"},
		{"enter / space", "切换选中节点"},
		{"t / T", "测速当前组 / 当前节点"},
		{"m", "切换运行模式"},
		{"tab / shift+tab", "切换后端"},
		{"a / e / d", "新增 / 编辑 / 删除后端"},
		{"r", "重新连接"},
		{"? / q", "帮助 / 退出"},
	}

	var lines []string
	lines = append(lines, "")
	lines = append(lines, " "+styleAccentBold.Render("快捷键"))
	lines = append(lines, "")
	descW := max(10, w-20)
	for _, r := range rows {
		key := styleHelpKey.Render(padRight(r[0], 17))
		desc := styleMuted.Render(truncate(r[1], descW))
		lines = append(lines, " "+key+"  "+desc)
	}
	if m.cfgPath != "" {
		lines = append(lines, "")
		lines = append(lines, " "+styleFaint.Render(truncate("配置: "+config.ShortPath(m.cfgPath), max(12, w-1))))
	}
	lines = append(lines, "")
	return strings.Join(lines, "\n")
}

func renderInputField(buf []rune, cursor int, mask, focused bool, placeholder string, maxW int) string {
	display := buf
	if mask {
		display = make([]rune, len(buf))
		for i := range display {
			display[i] = '•'
		}
	}

	if len(display) == 0 {
		if !focused {
			return styleMuted.Render(truncate(placeholder, maxW))
		}
		if maxW <= 1 {
			return styleCursorBlock.Render(" ")
		}
		return styleCursorBlock.Render(" ") + styleMuted.Render(truncate(placeholder, maxW-1))
	}
	if !focused {
		return truncate(string(display), maxW)
	}

	runeW := func(r rune) int {
		if w := lipgloss.Width(string(r)); w > 0 {
			return w
		}
		return 1
	}
	cursorW := 1
	if cursor < len(display) {
		cursorW = runeW(display[cursor])
	}

	start := 0
	prefixW := 0
	for i := 0; i < cursor; i++ {
		prefixW += runeW(display[i])
	}
	for start < cursor && prefixW+cursorW > maxW {
		prefixW -= runeW(display[start])
		start++
	}

	usedW := prefixW
	end := cursor
	if cursor < len(display) {
		usedW += cursorW
		end = cursor + 1
		for end < len(display) {
			w := runeW(display[end])
			if usedW+w > maxW {
				break
			}
			usedW += w
			end++
		}
	}

	rel := cursor - start
	visible := display[start:end]

	if rel >= len(visible) {
		return string(visible) + styleCursorBlock.Render(" ")
	}
	return string(visible[:rel]) + styleCursorBlock.Render(string(visible[rel])) + string(visible[rel+1:])
}

func (m *Model) renderFooter(w int) string {
	var lines []string

	switch {
	case m.uiMode == modeForm:
		if m.form.probing {
			lines = append(lines, " "+styleYellow.Render("◌ 正在验证连接..."))
		} else if m.form.errMsg != "" {
			lines = append(lines, " "+styleRed.Render(truncate(m.form.errMsg, w-1)))
		}
	case m.uiMode == modeConfirmDelete:
		prompt := fmt.Sprintf("确认删除后端 %q？(y/N)", m.backends[m.backendIdx].Name)
		lines = append(lines, " "+styleYellow.Render(truncate(prompt, w-1)))
	case m.toastText != "":
		if m.toastIsErr {
			lines = append(lines, " "+styleRed.Render(truncate(m.toastText, w-1)))
		} else {
			lines = append(lines, " "+styleGreen.Render(truncate(m.toastText, w-1)))
		}
	case m.connState == stateConnected && m.version.APIVersion != 0 && m.version.APIVersion != daemon.APIVersion:
		warn := fmt.Sprintf("API 版本不匹配: 服务端=%d 客户端=%d", m.version.APIVersion, daemon.APIVersion)
		lines = append(lines, " "+styleYellow.Render(truncate(warn, w-1)))
	}

	var parts []string
	switch m.uiMode {
	case modeForm:
		if m.form.probing {
			parts = []string{
				helpItem("esc", "取消验证"),
			}
		} else {
			escDesc := "取消"
			if len(m.backends) == 0 {
				escDesc = "退出"
			}
			parts = []string{
				helpItem("tab", "下一项"),
				helpItem("enter", "保存"),
				helpItem("ctrl+u", "清空"),
				helpItem("esc", escDesc),
			}
		}
	case modeConfirmDelete:
		parts = []string{
			helpItem("y", "确认删除"),
			helpItem("n/esc", "取消"),
		}
	case modeHelp:
		parts = []string{
			helpItem("?/esc", "返回"),
		}
	default:
		switch m.connState {
		case stateError:
			parts = []string{
				helpItem("r", "重连"),
				helpItem("e", "编辑"),
			}
		case stateConnected:
			parts = []string{
				helpItem("enter", "切换"),
				helpItem("t/T", "测速"),
			}
			if m.mode.Available && len(m.mode.Modes) > 1 {
				parts = append(parts, helpItem("m", "模式"))
			}
		}
		if len(m.backends) > 1 {
			parts = append(parts, helpItem("tab", "后端"))
		}
		parts = append(parts,
			helpItem("?", "帮助"),
			helpItem("q", "退出"),
		)
	}

	lines = append(lines, styleFaint.Render(strings.Repeat("─", w)))
	lines = append(lines, " "+fitJoined(parts, "  ", w-1))
	return strings.Join(lines, "\n")
}

func (m *Model) formatDelay(groupTag string, item client.Node, width int) string {
	if m.isNodeTesting(groupTag, item.Tag) {
		frame := spinnerFrames[m.spinnerIdx%len(spinnerFrames)]
		return styleAccent.Render(padLeft(frame+" ...", width))
	}
	if item.URLTestTime == 0 {
		return styleMuted.Render(padLeft("--", width))
	}
	txt := padLeft(fmt.Sprintf("%d ms", item.URLTestDelay), width)
	switch {
	case item.URLTestDelay < 300:
		return styleGreen.Render(txt)
	case item.URLTestDelay <= 600:
		return styleYellow.Render(txt)
	default:
		return styleRed.Render(txt)
	}
}

func helpItem(key, desc string) string {
	return styleHelpKey.Render(key) + " " + styleFaint.Render(desc)
}

func fitTabs(tabs []string, active int, sep string, maxW int) string {
	if len(tabs) == 0 || maxW <= 0 {
		return ""
	}
	if full := strings.Join(tabs, sep); lipgloss.Width(full) <= maxW {
		return full
	}
	active = max(0, min(active, len(tabs)-1))
	left, right := active, active
	format := func(l, r int) string {
		s := strings.Join(tabs[l:r+1], sep)
		if l > 0 {
			s = styleFaint.Render("‹ ") + s
		}
		if r+1 < len(tabs) {
			s += styleFaint.Render(" ›")
		}
		return s
	}
	for {
		grew := false
		if right+1 < len(tabs) && lipgloss.Width(format(left, right+1)) <= maxW {
			right++
			grew = true
		}
		if left > 0 && lipgloss.Width(format(left-1, right)) <= maxW {
			left--
			grew = true
		}
		if !grew {
			return format(left, right)
		}
	}
}

func fitJoined(parts []string, sep string, maxW int) string {
	if len(parts) == 0 || maxW <= 0 {
		return ""
	}
	sepW := lipgloss.Width(sep)
	var out strings.Builder
	used := 0
	for _, p := range parts {
		pw := lipgloss.Width(p)
		extra := pw
		if used > 0 {
			extra += sepW
		}
		if used+extra > maxW {
			break
		}
		if used > 0 {
			out.WriteString(sep)
		}
		out.WriteString(p)
		used += extra
	}
	return out.String()
}

func truncate(s string, maxW int) string {
	if maxW <= 0 {
		return ""
	}
	if lipgloss.Width(s) <= maxW {
		return s
	}
	runes := []rune(s)
	if maxW == 1 {
		return "…"
	}
	for len(runes) > 0 && lipgloss.Width(string(runes)) > maxW-1 {
		runes = runes[:len(runes)-1]
	}
	return string(runes) + "…"
}

func padRight(s string, w int) string {
	n := w - lipgloss.Width(s)
	if n <= 0 {
		return s
	}
	return s + strings.Repeat(" ", n)
}

func padLeft(s string, w int) string {
	n := w - lipgloss.Width(s)
	if n <= 0 {
		return s
	}
	return strings.Repeat(" ", n) + s
}
