package tui

import (
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

// runeKey is the key press of the printable rune r (as typed).
func runeKey(r rune) tea.KeyPressMsg {
	if r == ' ' {
		return tea.KeyPressMsg{Code: tea.KeySpace, Text: " "}
	}
	return tea.KeyPressMsg{Code: r, Text: string(r)}
}

// replayRunes replays a key press of several printable runes (fast-typed
// letters Bubble Tea delivered as one event, "jjj") one rune at a time
// through h, the mode possibly changing on the way ("/abc"); ok is false
// for any other key, which the caller handles itself.
func replayRunes(msg tea.KeyPressMsg, h func(tea.KeyPressMsg) tea.Cmd) (cmd tea.Cmd, ok bool) {
	rs := []rune(msg.Text)
	if len(rs) <= 1 || msg.Mod&(tea.ModAlt|tea.ModCtrl) != 0 {
		return nil, false
	}
	cmds := make([]tea.Cmd, 0, len(rs))
	for _, r := range rs {
		cmds = append(cmds, h(runeKey(r)))
	}
	return tea.Batch(cmds...), true
}

// navSet is which optional keys move a list's cursor (see navDelta).
type navSet uint8

const (
	// navLetters: k and j move up and down (not where letters type into a
	// filter).
	navLetters navSet = 1 << iota
	// navTab: shift+tab and tab move up and down (in dialogs, where tab
	// does not move between fields).
	navTab
)

// dialogPage is how many rows pgup/pgdown move in a dialog's list.
const dialogPage = 10

// navDelta is how far the list navigation key moves the cursor of a list
// of n rows: ↑/ctrl+p and ↓/ctrl+n one row, pgup/pgdown page() rows
// (called only for them), home/end n rows (to the first/last row once
// clamped), plus the keys of set. ok is false for any other key.
func navDelta(key string, n int, page func() int, set navSet) (delta int, ok bool) {
	switch key {
	case "up", "ctrl+p":
		return -1, true
	case "down", "ctrl+n":
		return 1, true
	case "pgup":
		return -page(), true
	case "pgdown":
		return page(), true
	case "home":
		return -n, true
	case "end":
		return n, true
	case "k":
		if set&navLetters != 0 {
			return -1, true
		}
	case "j":
		if set&navLetters != 0 {
			return 1, true
		}
	case "shift+tab":
		if set&navTab != 0 {
			return -1, true
		}
	case "tab":
		if set&navTab != 0 {
			return 1, true
		}
	}
	return 0, false
}

// navKey is where the list navigation key (see navDelta; pgup/pgdown move
// dialogPage rows) moves the cursor cur of a dialog's list of n rows,
// clamped to its rows (0 when it has none); ok is false, and cur
// unchanged, for any other key.
func navKey(key string, cur, n int, set navSet) (int, bool) {
	d, ok := navDelta(key, n, func() int { return dialogPage }, set)
	if !ok {
		return cur, false
	}
	return max(min(cur+d, n-1), 0), true
}

// styleInput styles ti in the theme and stops its cursor from blinking (a
// blinking cursor would redraw the whole screen twice a second).
func styleInput(ti *textinput.Model) {
	st := ti.Styles()
	for _, s := range []*textinput.StyleState{&st.Focused, &st.Blurred} {
		s.Prompt = keyStyle
		s.Placeholder = dimStyle
		s.Text = lipgloss.NewStyle()
	}
	st.Cursor.Color = primary
	st.Cursor.Blink = false
	ti.SetStyles(st)
}

// handlePaste routes a bracketed paste to the input that has the keyboard;
// normal mode and the dialogs ignore it (a paste never runs commands).
func (m *Model) handlePaste(msg tea.PasteMsg) tea.Cmd {
	switch m.mode {
	case modeForm:
		if m.form != nil {
			return tea.Batch(m.form.paste(msg), m.syncProject())
		}
	case modePicker:
		if m.picker != nil {
			m.picker.paste(msg.Content)
		}
	case modeFilter:
		var cmd tea.Cmd
		m.filterInput, cmd = m.filterInput.Update(msg)
		return tea.Batch(cmd, m.applyFilter(m.filterInput.Value()))
	case modeRename:
		if m.statusErr {
			m.setStatus("")
		}
		var cmd tea.Cmd
		m.renameInput, cmd = m.renameInput.Update(msg)
		return cmd
	case modeLearnEdit:
		return m.learnEditPaste(msg)
	case modeRepos:
		if m.reposAsk != nil {
			return m.reposAsk.paste(msg)
		}
	case modeHarnessConfig:
		if m.harnConfig != nil {
			return m.harnConfig.paste(msg)
		}
	case modeNotes:
		e := m.notes
		switch {
		case e == nil:
		case e.ask != askNone:
			// As in v1, where a paste was a key that is not y: the answer
			// is no, back to editing (the text is not inserted).
			e.ask = askNone
			if !m.statusErr {
				m.setStatus("back to editing the notes of " + e.slug)
			}
		default:
			return m.notesUpdate(msg)
		}
	}
	return nil
}

// paste inserts pasted text into the focused text field.
func (f *newForm) paste(msg tea.PasteMsg) tea.Cmd {
	switch f.focus {
	case fieldTitle, fieldProject, fieldDesc:
		f.err, f.cycling = "", false
		var cmd tea.Cmd
		f.inputs[f.focus], cmd = f.inputs[f.focus].Update(msg)
		return cmd
	}
	return nil
}

// paste appends pasted text to the filter, as typing it would (spaces and
// control characters are dropped).
func (p *picker) paste(s string) {
	var b strings.Builder
	for _, r := range s {
		if r > ' ' && r != 0x7f {
			b.WriteRune(r)
		}
	}
	if b.Len() > 0 {
		p.setFilter(p.filter + b.String())
		p.clamp()
	}
}

// paste routes a bracketed paste to the selector's input that has the
// keyboard, if any.
func (m *WorkspacePicker) paste(msg tea.PasteMsg) tea.Cmd {
	if m.creating || m.preparing != "" {
		return nil
	}
	var cmd tea.Cmd
	switch m.mode {
	case wsFilter:
		m.filterInput, cmd = m.filterInput.Update(msg)
		m.applyFilter(m.filterInput.Value())
	case wsNew:
		m.setStatus("", false)
		m.nameInput, cmd = m.nameInput.Update(msg)
	case wsRepos:
		m.setStatus("", false)
		m.reposInput, cmd = m.reposInput.Update(msg)
	}
	return cmd
}

// restyleInputs applies the theme again to the inputs (after it changed).
func (m *Model) restyleInputs() {
	styleInput(&m.filterInput)
	styleInput(&m.renameInput)
	if m.reposAsk != nil {
		styleInput(&m.reposAsk.input)
	}
	if m.harnConfig != nil {
		for i := range m.harnConfig.inputs {
			styleInput(&m.harnConfig.inputs[i])
		}
	}
	for _, f := range []*newForm{m.form, m.lastForm} {
		if f != nil {
			for i := range f.inputs {
				styleInput(&f.inputs[i])
			}
		}
	}
	if m.notes != nil {
		m.notes.restyle()
	}
	if m.learn != nil && m.learn.edit != nil {
		m.learn.edit.restyle()
	}
}

// View implements tea.Model.
func (m *Model) View() tea.View {
	v := tea.NewView(m.render())
	v.AltScreen = true
	return v
}

// View implements tea.Model.
func (m *WorkspacePicker) View() tea.View {
	v := tea.NewView(m.render())
	v.AltScreen = true
	return v
}
