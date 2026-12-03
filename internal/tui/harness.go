package tui

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/andreujuanc/atelier/internal/app"
	"github.com/andreujuanc/atelier/internal/harness"
)

// harnessAction is the backend call that starts a new session, retried
// with the harness the picker chose.
type harnessAction int

const (
	harnessNone    harnessAction = iota
	harnessOpen                  // enter: OpenOrChoose
	harnessOpenNew               // the session picker's "New session": OpenNew
	harnessSession               // s: NewSession
)

// harnessNote is what remembering a harness choice as the workspace's
// gave, added to the status line after the action's own outcome.
type harnessNote struct {
	text string
	warn bool
}

// harnessPicker is the modal list shown when a new session needs its agent
// harness chosen (a *harness.ChoiceError): enter retries the action with
// the highlighted harness, w (when a workspace's atelier.toml is active)
// also makes it the workspace's harness, esc cancels.
type harnessPicker struct {
	taskID   int64
	slug     string
	action   harnessAction
	names    []harness.Name
	cursor   int
	remember bool // w is offered
}

// update handles a key; remember reports a confirm by w.
func (p *harnessPicker) update(msg tea.KeyPressMsg) (res pickResult, remember bool) {
	switch msg.String() {
	case "esc":
		return pickCancel, false
	case "enter":
		return pickConfirm, false
	case "w":
		if p.remember {
			return pickConfirm, true
		}
	case "up", "ctrl+p", "k":
		p.cursor--
	case "down", "ctrl+n", "j", "tab":
		p.cursor++
	case "home":
		p.cursor = 0
	case "end":
		p.cursor = len(p.names) - 1
	}
	p.cursor = max(min(p.cursor, len(p.names)-1), 0)
	return pickContinue, false
}

func (p *harnessPicker) picked() harness.Name { return p.names[p.cursor] }

// dialog is the picker as a box over the screen (w×h above the status
// line). When it does not fit, the intro goes first, then the key hints
// (the last first); the harness rows stay, scrolled to the cursor only
// when even they do not fit.
func (p *harnessPicker) dialog(w, h int) *dialog {
	iw := dialogWidth(64, w)
	intro := []string{trunc(dimStyle.Render("Several agent harnesses are available for the new session."), iw), ""}
	rows := make([]string, len(p.names))
	for i, n := range p.names {
		rows[i] = rowText(i == p.cursor, iw, seg{harness.Label(n), keyStyle})
	}
	hints := []string{"", trunc(keyStyle.Render("enter")+descStyle.Render(" start"), iw)}
	if p.remember {
		hints = append(hints, trunc(keyStyle.Render("w")+descStyle.Render(" start, and make it the workspace's harness (atelier.toml)"), iw))
	}
	hints = append(hints, trunc(keyStyle.Render("esc")+descStyle.Render(" cancel"), iw))
	hh := max(h-2, 1)
	if len(intro)+len(rows)+len(hints) > hh {
		intro = nil
	}
	if len(rows)+len(hints) > hh {
		hints = hints[1:] // the blank line first
	}
	if keep := max(hh-len(rows), 0); len(hints) > keep {
		hints = hints[:keep]
	}
	if len(rows) > hh {
		first := min(max(p.cursor-hh+1, 0), len(rows)-hh)
		rows = rows[first : first+hh]
	}
	out := append(append(intro, rows...), hints...)
	return box("Agent harness for "+clean(p.slug), out, iw, primary)
}

// askHarness opens the harness picker for action on task id/slug when err
// is a *harness.ChoiceError, reporting whether it was one. When the picker
// cannot take the keyboard now the status line says how to choose instead.
func (m *Model) askHarness(id int64, slug string, action harnessAction, err error) bool {
	var ce *harness.ChoiceError
	if action == harnessNone || !errors.As(err, &ce) || len(ce.Available) == 0 {
		return false
	}
	if !m.canTakeOver() {
		m.setErr(harnessChoiceErr(err, action))
		return true
	}
	m.harnPick = &harnessPicker{taskID: id, slug: slug, action: action,
		names: append([]harness.Name(nil), ce.Available...), remember: m.saveHarness != nil}
	m.mode = modeHarness
	return true
}

// harnessKey handles a key in the harness picker.
func (m *Model) harnessKey(msg tea.KeyPressMsg) tea.Cmd {
	p := m.harnPick
	if p == nil || len(p.names) == 0 {
		m.harnPick, m.mode = nil, modeNormal
		return nil
	}
	res, remember := p.update(msg)
	if res == pickContinue {
		return nil
	}
	m.harnPick, m.mode = nil, modeNormal
	if res == pickCancel {
		m.setStatus("new session in " + p.slug + " cancelled: no agent harness chosen")
		return nil
	}
	if m.refuseBusy(p.taskID) {
		return nil
	}
	return m.retryWithHarness(p, p.picked(), remember)
}

// retryWithHarness runs p's action again with harness name, first saving
// it as the workspace's harness when remember (a failure to save is shown
// but the session still starts).
func (m *Model) retryWithHarness(p *harnessPicker, name harness.Name, remember bool) tea.Cmd {
	id, slug, action, be, ctx, save := p.taskID, p.slug, p.action, m.be, m.ctx, m.saveHarness
	h := string(name)
	note := func() harnessNote {
		if !remember || save == nil {
			return harnessNote{}
		}
		if err := save(h); err != nil {
			return harnessNote{text: "warning: " + h + " not saved as the workspace's harness: " + err.Error(), warn: true}
		}
		return harnessNote{text: h + " is now the workspace's harness"}
	}
	if action == harnessSession {
		m.busy[id] = "session " + slug
		return func() tea.Msg {
			n := note()
			s, err := be.NewSession(ctx, slug, h)
			text := ""
			if err == nil {
				text = fmt.Sprintf("started %s in %s", s.Name, slug)
			}
			return opMsg{id: id, slug: slug, op: "session", text: text, err: err, note: n}
		}
	}
	m.busy[id] = "open " + slug
	return func() tea.Msg {
		n := note()
		var (
			cmd     *exec.Cmd
			choices []app.SessionChoice
			err     error
		)
		if action == harnessOpen {
			cmd, choices, err = be.OpenOrChoose(ctx, slug, h)
		} else {
			cmd, err = be.OpenNew(ctx, slug, h)
		}
		return openMsg{id: id, slug: slug, cmd: cmd, choices: choices, err: err, action: action, note: n}
	}
}

// addNote adds n to the status line after what it says (an op's outcome).
func (m *Model) addNote(n harnessNote) {
	if n.text == "" {
		return
	}
	s := m.status
	if s != "" {
		s += "; "
	}
	m.status = s + n.text
	if n.warn {
		m.statusErr, m.statusOK = true, false
	}
}

// harnessChoiceErr is err, but a *harness.ChoiceError (a new session needs
// the user to choose its agent harness) as one status line that says how
// to choose: when the picker cannot be shown now, the key of action
// (pressed again once the screen is free) opens it.
func harnessChoiceErr(err error, action harnessAction) error {
	var ce *harness.ChoiceError
	if !errors.As(err, &ce) {
		return err
	}
	names := make([]string, len(ce.Available))
	for i, n := range ce.Available {
		names[i] = string(n)
	}
	key := "enter"
	if action == harnessSession {
		key = "s"
	}
	return fmt.Errorf("several agent harnesses are available (%s): press %s again to pick one, or %s",
		strings.Join(names, ", "), key, ce.Preference())
}
