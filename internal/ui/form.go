package ui

import (
	"context"
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/sunls24/sing-box-cli/internal/client"
	"github.com/sunls24/sing-box-cli/internal/config"
)

const (
	fieldName = iota
	fieldURL
	fieldSecret
	fieldCount
)

type backendForm struct {
	isEdit      bool
	editIdx     int
	focus       int
	fields      [fieldCount][]rune
	cursors     [fieldCount]int
	errMsg      string
	probing     bool
	probeID     uint64
	probeCancel context.CancelFunc
}

func (f *backendForm) cancelProbe() {
	if f.probeCancel != nil {
		f.probeCancel()
		f.probeCancel = nil
	}
	f.probing = false
}

func newInitialSetupForm() *backendForm {
	f := &backendForm{
		fields: [fieldCount][]rune{
			[]rune("local"),
			[]rune(config.DefaultURL),
			nil,
		},
	}
	for i := range f.fields {
		f.cursors[i] = len(f.fields[i])
	}
	return f
}

func (m *Model) openAddForm() tea.Cmd {
	m.uiMode = modeForm
	m.form = &backendForm{}
	return nil
}

func (m *Model) openEditForm() tea.Cmd {
	cur := m.backends[m.backendIdx]
	f := &backendForm{
		isEdit:  true,
		editIdx: m.backendIdx,
		fields: [fieldCount][]rune{
			[]rune(cur.Name),
			[]rune(cur.URL),
			[]rune(cur.Secret),
		},
	}
	for i := range f.fields {
		f.cursors[i] = len(f.fields[i])
	}
	m.uiMode = modeForm
	m.form = f
	return nil
}

func (m *Model) openDeleteConfirm() tea.Cmd {
	if len(m.backends) <= 1 {
		return m.setToast("仅剩最后一个后端，无法删除（按 e 编辑）", true)
	}
	m.uiMode = modeConfirmDelete
	m.ensureCursorVisible()
	return nil
}

func (m *Model) handleFormKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	f := m.form

	if f.probing {
		switch msg.String() {
		case "ctrl+c":
			m.Close()
			return m, tea.Quit
		case "esc":
			f.cancelProbe()
		}
		return m, nil
	}

	switch msg.String() {
	case "ctrl+c":
		m.Close()
		return m, tea.Quit

	case "esc":
		if len(m.backends) == 0 {
			m.Close()
			return m, tea.Quit
		}
		m.uiMode = modeNormal
		m.form = nil
		m.ensureCursorVisible()
		return m, nil

	case "tab", "down":
		f.focus = (f.focus + 1) % fieldCount
		return m, nil

	case "shift+tab", "up":
		f.focus = (f.focus + fieldCount - 1) % fieldCount
		return m, nil

	case "enter":
		if !f.isEdit && f.focus == fieldName && len(f.fields[fieldName]) > 0 && len(f.fields[fieldURL]) == 0 {
			f.focus = fieldURL
			return m, nil
		}
		return m, m.submitForm()

	case "left":
		if f.cursors[f.focus] > 0 {
			f.cursors[f.focus]--
		}
		return m, nil

	case "right":
		if f.cursors[f.focus] < len(f.fields[f.focus]) {
			f.cursors[f.focus]++
		}
		return m, nil

	case "home", "ctrl+a":
		f.cursors[f.focus] = 0
		return m, nil

	case "end", "ctrl+e":
		f.cursors[f.focus] = len(f.fields[f.focus])
		return m, nil

	case "backspace":
		c := f.cursors[f.focus]
		if c > 0 {
			buf := f.fields[f.focus]
			f.fields[f.focus] = append(buf[:c-1], buf[c:]...)
			f.cursors[f.focus] = c - 1
			f.errMsg = ""
		}
		return m, nil

	case "delete":
		c := f.cursors[f.focus]
		buf := f.fields[f.focus]
		if c < len(buf) {
			f.fields[f.focus] = append(buf[:c], buf[c+1:]...)
			f.errMsg = ""
		}
		return m, nil

	case "ctrl+u":
		f.fields[f.focus] = nil
		f.cursors[f.focus] = 0
		f.errMsg = ""
		return m, nil
	}

	if text := msg.Key().Text; text != "" {
		f.insertText(text)
	}
	return m, nil
}

func (m *Model) handleFormPaste(content string) {
	if m.form.probing {
		return
	}
	clean := strings.ReplaceAll(strings.ReplaceAll(content, "\r", ""), "\n", "")
	if clean != "" {
		m.form.insertText(clean)
	}
}

func (f *backendForm) insertText(text string) {
	var add []rune
	for _, r := range text {
		if r >= 0x20 && r != 0x7f {
			add = append(add, r)
		}
	}
	if len(add) == 0 {
		return
	}
	c := f.cursors[f.focus]
	buf := f.fields[f.focus]
	next := make([]rune, 0, len(buf)+len(add))
	next = append(next, buf[:c]...)
	next = append(next, add...)
	next = append(next, buf[c:]...)
	f.fields[f.focus] = next
	f.cursors[f.focus] = c + len(add)
	f.errMsg = ""
}

func (m *Model) validateFormEntry(f *backendForm) (config.Backend, bool) {
	name := strings.TrimSpace(string(f.fields[fieldName]))
	if name == "" {
		f.errMsg = "名称不能为空"
		f.focus = fieldName
		return config.Backend{}, false
	}
	normURL, err := config.NormalizeURL(string(f.fields[fieldURL]))
	if err != nil {
		f.errMsg = err.Error()
		f.focus = fieldURL
		return config.Backend{}, false
	}
	for i, b := range m.backends {
		if f.isEdit && i == f.editIdx {
			continue
		}
		if b.Name == name {
			f.errMsg = fmt.Sprintf("后端 %q 已存在", name)
			f.focus = fieldName
			return config.Backend{}, false
		}
	}
	return config.Backend{
		Name:   name,
		URL:    normURL,
		Secret: string(f.fields[fieldSecret]),
	}, true
}

func (m *Model) submitForm() tea.Cmd {
	f := m.form
	entry, ok := m.validateFormEntry(f)
	if !ok {
		return nil
	}

	// Renaming an already-connected backend without changing URL/Secret needs no re-probe.
	if f.isEdit && m.connState == stateConnected {
		old := m.backends[f.editIdx]
		if old.URL == entry.URL && old.Secret == entry.Secret {
			return m.commitFormSave(f, entry, nil, nil)
		}
	}

	m.nextProbeID++
	pid := m.nextProbeID
	probeCtx, cancel := context.WithCancel(m.rootCtx)
	f.probing = true
	f.probeID = pid
	f.probeCancel = cancel
	f.errMsg = ""

	dialFn := m.dial
	return func() tea.Msg {
		res, err := dialFn(probeCtx, entry.URL, entry.Secret)
		return formProbeMsg{
			probeID: pid,
			entry:   entry,
			res:     res,
			err:     err,
		}
	}
}

func (m *Model) handleFormProbe(msg formProbeMsg) tea.Cmd {
	f := m.form
	if m.uiMode != modeForm || f == nil || !f.probing || msg.probeID != f.probeID {
		if msg.res.Session != nil {
			_ = msg.res.Session.Close()
		}
		return nil
	}
	cancel := f.probeCancel
	f.probeCancel = nil
	f.probing = false

	if msg.err != nil {
		cancel()
		f.errMsg = client.FormatError(msg.err)
		return nil
	}
	return m.commitFormSave(f, msg.entry, &msg.res, cancel)
}

func (m *Model) commitFormSave(f *backendForm, entry config.Backend, probed *client.ConnectResult, probeCancel context.CancelFunc) tea.Cmd {
	next := slices.Clone(m.backends)
	var targetIdx int
	if f.isEdit {
		next[f.editIdx] = entry
		targetIdx = f.editIdx
	} else {
		next = append(next, entry)
		targetIdx = len(next) - 1
	}

	if err := config.Save(m.cfgPath, config.FileConfig{
		Default:  next[targetIdx].Name,
		Backends: next,
	}); err != nil {
		if probeCancel != nil {
			probeCancel()
		}
		if probed != nil && probed.Session != nil {
			_ = probed.Session.Close()
		}
		f.errMsg = err.Error()
		return nil
	}

	m.backends = next
	m.backendIdx = targetIdx
	m.uiMode = modeNormal
	m.form = nil

	var cmds []tea.Cmd
	if probed != nil {
		cmds = append(cmds, m.adoptConnectedSession(*probed, probeCancel))
	}
	cmds = append(cmds, m.setToast("已保存后端 "+entry.Name, false))
	return batchCmds(cmds)
}

func (m *Model) handleConfirmDeleteKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		m.Close()
		return m, tea.Quit
	case "y", "Y":
		return m, m.confirmDelete()
	case "n", "N", "enter", "esc", "q":
		m.uiMode = modeNormal
		m.ensureCursorVisible()
		return m, nil
	}
	return m, nil
}

func (m *Model) confirmDelete() tea.Cmd {
	if len(m.backends) <= 1 {
		m.uiMode = modeNormal
		m.ensureCursorVisible()
		return nil
	}
	delIdx := m.backendIdx
	delName := m.backends[delIdx].Name

	next := slices.Clone(m.backends)
	next = append(next[:delIdx], next[delIdx+1:]...)
	nextIdx := min(delIdx, len(next)-1)

	if err := config.Save(m.cfgPath, config.FileConfig{
		Default:  next[nextIdx].Name,
		Backends: next,
	}); err != nil {
		m.uiMode = modeNormal
		m.ensureCursorVisible()
		return m.setToast(err.Error(), true)
	}

	m.backends = next
	m.backendIdx = nextIdx
	m.uiMode = modeNormal
	m.ensureCursorVisible()

	return batchCmds([]tea.Cmd{
		m.connectCurrent(),
		m.setToast("已删除后端 "+delName, false),
	})
}
