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

// harnessPicker is the modal list a new session opens when several
// harnesses are ready (a *harness.ChoiceError: the TUI's App asks, see
// App.AskHarness): the ready ones, the workspace's default preselected,
// then those not ready, greyed out and not selectable, with why (the
// default among them when it is not ready: the picker then opens even for
// a single ready harness, saying so, nothing preselected). enter
// retries the action with the highlighted harness, esc cancels. It never
// saves a default: that is the Harnesses screen's (H).
type harnessPicker struct {
	taskID  int64
	slug    string
	action  harnessAction
	names   []harness.Name // the ready ones: the rows the cursor moves on
	def     harness.Name   // the default ("" none)
	gone    harness.Name   // the default when not ready ("" none)
	unready []harness.Unready
	cursor  int
}

// newHarnessPicker is the picker of ce for action on task id/slug, the
// cursor on the default.
func newHarnessPicker(id int64, slug string, action harnessAction, ce *harness.ChoiceError) *harnessPicker {
	p := &harnessPicker{taskID: id, slug: slug, action: action, def: ce.Default, gone: ce.Unavailable,
		names: append([]harness.Name(nil), ce.Available...), unready: append([]harness.Unready(nil), ce.Unready...)}
	for i, n := range p.names {
		if n == ce.Default {
			p.cursor = i
		}
	}
	return p
}

// update handles a key.
func (p *harnessPicker) update(msg tea.KeyPressMsg) pickResult {
	switch msg.String() {
	case "esc":
		return pickCancel
	case "enter":
		return pickConfirm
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
	return pickContinue
}

func (p *harnessPicker) picked() harness.Name { return p.names[p.cursor] }

// dialog is the picker as a box over the screen (w×h above the status
// line). When it does not fit, the intro goes first, then the key hints
// (the last first), then the rows not ready; the ready rows stay,
// scrolled to the cursor only when even they do not fit.
func (p *harnessPicker) dialog(w, h int) *dialog {
	iw := dialogWidth(64, w)
	q := "Which agent harness should the new session run?"
	if p.gone != "" {
		q = "The default, " + harness.Product(p.gone) + ", is not ready. Which harness should the new session run?"
	}
	intro := append(wrapText(q, iw, iw, dimStyle), "")
	rows := make([]string, len(p.names))
	for i, n := range p.names {
		segs := []seg{{harness.Label(n), keyStyle}}
		if n == p.def {
			segs = append(segs, seg{"  default", dimStyle})
		}
		rows[i] = rowText(i == p.cursor, iw, segs...)
	}
	var grey []string
	for _, u := range p.unready {
		def := ""
		if u.Name == p.gone {
			def = "  default"
		}
		grey = append(grey, trunc("  "+dimStyle.Render(harness.Label(u.Name)+"  "+u.Why+def), iw))
	}
	if len(grey) > 0 {
		grey = append(grey, trunc("  "+dimStyle.Render("not ready: ")+keyStyle.Render("H")+dimStyle.Render(" (the Harnesses screen) sets them up"), iw))
	}
	hints := []string{"", trunc(keyStyle.Render("enter")+descStyle.Render(" start   ")+keyStyle.Render("esc")+descStyle.Render(" cancel"), iw)}
	hh := max(h-2, 1)
	if len(intro)+len(rows)+len(grey)+len(hints) > hh {
		intro = nil
	}
	if len(rows)+len(grey)+len(hints) > hh {
		hints = hints[1:] // the blank line first
	}
	if keep := max(hh-len(rows)-len(hints), 0); len(grey) > keep {
		grey = grey[:keep]
	}
	if keep := max(hh-len(rows), 0); len(hints) > keep {
		hints = hints[:keep]
	}
	if len(rows) > hh {
		first := min(max(p.cursor-hh+1, 0), len(rows)-hh)
		rows = rows[first : first+hh]
	}
	out := append(append(append(intro, rows...), grey...), hints...)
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
	m.harnPick = newHarnessPicker(id, slug, action, ce)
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
	res := p.update(msg)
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
	return m.retryWithHarness(p, p.picked())
}

// retryWithHarness runs p's action again with harness name.
func (m *Model) retryWithHarness(p *harnessPicker, name harness.Name) tea.Cmd {
	id, slug, action, be, ctx := p.taskID, p.slug, p.action, m.be, m.ctx
	h := string(name)
	if action == harnessSession {
		m.busy[id] = "session " + slug
		return m.afterOut(func() tea.Msg {
			s, err := be.NewSession(ctx, slug, h)
			text := ""
			if err == nil {
				text = fmt.Sprintf("started %s in %s", s.Name, slug)
			}
			return opMsg{id: id, slug: slug, op: "session", text: text, err: err}
		})
	}
	m.busy[id] = "open " + slug
	return m.afterOut(func() tea.Msg {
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
		return openMsg{id: id, slug: slug, cmd: cmd, choices: choices, err: err, action: action}
	})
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
	if ce.Unavailable != "" {
		return fmt.Errorf("the default agent harness %s is not ready: press %s again to pick another (%s)", ce.Unavailable, key, strings.Join(names, ", "))
	}
	return fmt.Errorf("several agent harnesses are ready (%s): press %s again to pick one", strings.Join(names, ", "), key)
}

// harnessSetupErr is err with, when a new session failed for want of a
// ready harness (none installed, or the one chosen or preferred not
// installed or not logged in), where to set one up: the Harnesses screen.
func harnessSetupErr(err error) error {
	if errors.Is(err, harness.ErrNone) || errors.Is(err, harness.ErrNotAvailable) || errors.Is(err, harness.ErrNotLoggedIn) {
		return fmt.Errorf("%w (H: the Harnesses screen)", err)
	}
	return err
}
