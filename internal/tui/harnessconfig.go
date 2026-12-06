package tui

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/andreujuanc/atelier/internal/harness"
)

// The Harnesses screen's c: a form of the harness's settings (its
// [harnesses.<name>] keys, applied when a session launches): the model,
// the args as one shell-quoted line, env as KEY=VALUE words, quoted the
// same way. Saving replaces all three through the app's
// SetHarnessSettings, as atl harness config does: its checks (no
// secrets, none of atl's own variables or options) are the CLI's.
//
// A text input holds one line of at most cfgCharLimit characters: it
// would turn a newline or tab into a space and cut what is longer. So a
// field whose text has a control character or is longer is shown, not
// edited (change it with atl harness config or in the file), and a field
// left as it opened saves what the file has, not the text read back: the
// form changes only what is edited in it.

// Fields of the settings form, in order.
const (
	cfgModel = iota
	cfgArgs
	cfgEnv
	numCfgFields
)

var cfgLabels = [numCfgFields]string{"Model", "Args", "Env"}

// cfgCharLimit is the most characters a field of the settings form takes.
const cfgCharLimit = 4000

// harnessConfigForm is the open settings form (modeHarnessConfig).
type harnessConfigForm struct {
	n      harness.Name
	orig   harness.Settings // what the file had when the form opened
	inputs [numCfgFields]textinput.Model
	// initial is each field's text as it opened, and locked whether it is
	// shown only (a control character in it, or over cfgCharLimit).
	initial [numCfgFields]string
	locked  [numCfgFields]bool
	focus   int
	err     string // why the last save failed ("" it did not)
	saving  bool
}

// harnessConfigMsg is the answer to a save of the form.
type harnessConfigMsg struct {
	n   harness.Name
	err error
}

// openHarnessConfig opens the settings form of harness n (c), filled with
// what atelier.toml has.
func (m *Model) openHarnessConfig(n harness.Name) tea.Cmd {
	s, err := m.be.HarnessSettings(n)
	if err != nil {
		m.setStatusErr("settings of "+string(n)+": "+err.Error(), true)
		return nil
	}
	f := &harnessConfigForm{n: n, orig: s}
	var env []string
	for _, k := range slices.Sorted(maps.Keys(s.Env)) {
		env = append(env, k+"="+s.Env[k])
	}
	values := [numCfgFields]string{s.Model, harness.QuoteArgs(s.Args), harness.QuoteArgs(env)}
	placeholders := [numCfgFields]string{"its own default", "e.g. --verbose (shell-quoted; after atl's own)", "e.g. DISABLE_TELEMETRY=1 (no secrets)"}
	for i := range f.inputs {
		ti := textinput.New()
		ti.Prompt = ""
		ti.Placeholder = placeholders[i]
		ti.CharLimit = cfgCharLimit
		styleInput(&ti)
		f.locked[i] = utf8.RuneCountInString(values[i]) > cfgCharLimit || strings.ContainsFunc(values[i], unicode.IsControl)
		if !f.locked[i] {
			ti.SetValue(values[i])
		}
		f.inputs[i], f.initial[i] = ti, ti.Value()
	}
	f.setFocus(f.next(0, 1))
	m.harnConfig, m.mode = f, modeHarnessConfig
	return nil
}

// next is the first field from i on, stepping by d (1 or -1) and around,
// that can be edited; i itself if none can.
func (f *harnessConfigForm) next(i, d int) int {
	for k := range numCfgFields {
		if j := (i + d*k + numCfgFields*numCfgFields) % numCfgFields; !f.locked[j] {
			return j
		}
	}
	return i
}

func (f *harnessConfigForm) setFocus(i int) {
	f.focus = i
	for j := range f.inputs {
		if j == f.focus && !f.locked[j] {
			f.inputs[j].Focus()
		} else {
			f.inputs[j].Blur()
		}
	}
}

// changed reports whether field i was edited since the form opened.
func (f *harnessConfigForm) changed(i int) bool {
	return !f.locked[i] && f.inputs[i].Value() != f.initial[i]
}

// settings reads the form: a field as it opened is what the file has
// (harnessConfigForm.orig); one edited is read, the model as typed
// (trimmed), the args and env lines split as a shell would split them
// (harness.SplitArgs), each env word KEY=VALUE.
func (f *harnessConfigForm) settings() (harness.Settings, error) {
	s := f.orig
	if f.changed(cfgModel) {
		s.Model = strings.TrimSpace(f.inputs[cfgModel].Value())
	}
	if f.changed(cfgArgs) {
		args, err := harness.SplitArgs(f.inputs[cfgArgs].Value())
		if err != nil {
			return s, fmt.Errorf("args: %v", err)
		}
		s.Args = args
	}
	if !f.changed(cfgEnv) {
		return s, nil
	}
	words, err := harness.SplitArgs(f.inputs[cfgEnv].Value())
	if err != nil {
		return s, fmt.Errorf("env: %v", err)
	}
	s.Env = nil
	for _, w := range words {
		k, v, ok := strings.Cut(w, "=")
		if !ok || k == "" {
			return s, fmt.Errorf("env: %q is not KEY=VALUE", w)
		}
		if s.Env == nil {
			s.Env = map[string]string{}
		}
		s.Env[k] = v
	}
	return s, nil
}

// harnessConfigKey handles a key in the settings form: tab and the
// arrows move, enter moves on and saves on the last field, ctrl+s saves,
// esc leaves without saving; the rest goes to the field.
func (m *Model) harnessConfigKey(msg tea.KeyPressMsg) tea.Cmd {
	f := m.harnConfig
	if f == nil {
		m.mode = modeHarnesses
		return nil
	}
	if f.saving {
		return nil
	}
	switch msg.String() {
	case "esc":
		m.harnConfig, m.mode = nil, modeHarnesses
		m.setStatus("settings of " + string(f.n) + " unchanged")
		return nil
	case "tab", "down":
		f.setFocus(f.next(f.focus+1, 1))
		return nil
	case "shift+tab", "up":
		f.setFocus(f.next(f.focus-1, -1))
		return nil
	case "enter":
		if j := f.next(f.focus+1, 1); j > f.focus && !f.locked[j] {
			f.setFocus(j)
			return nil
		}
		return m.saveHarnessConfig()
	case "ctrl+s":
		return m.saveHarnessConfig()
	}
	if f.locked[f.focus] {
		return nil
	}
	f.err = ""
	var cmd tea.Cmd
	f.inputs[f.focus], cmd = f.inputs[f.focus].Update(msg)
	return cmd
}

// paste inserts pasted text into the focused field.
func (f *harnessConfigForm) paste(msg tea.PasteMsg) tea.Cmd {
	if f.saving || f.locked[f.focus] {
		return nil
	}
	f.err = ""
	var cmd tea.Cmd
	f.inputs[f.focus], cmd = f.inputs[f.focus].Update(msg)
	return cmd
}

// saveHarnessConfig saves the form (App.SetHarnessSettings) unless it
// does not read.
func (m *Model) saveHarnessConfig() tea.Cmd {
	f := m.harnConfig
	s, err := f.settings()
	if err != nil {
		f.err = err.Error()
		return nil
	}
	f.saving, f.err = true, ""
	be, ctx, n := m.be, m.ctx, f.n
	return func() tea.Msg { return harnessConfigMsg{n: n, err: be.SetHarnessSettings(ctx, n, s)} }
}

// harnessConfigured applies a save's answer: saved, back on the screen;
// refused, the form says why.
func (m *Model) harnessConfigured(msg harnessConfigMsg) tea.Cmd {
	f := m.harnConfig
	if f == nil || f.n != msg.n || !f.saving {
		return nil
	}
	f.saving = false
	if msg.err != nil {
		f.err = msg.err.Error()
		return nil
	}
	m.harnConfig, m.mode = nil, modeHarnesses
	m.setOK("settings of " + string(msg.n) + " saved: new sessions use them, running ones on their next resume or restart")
	return m.refreshHarnesses()
}

// harnessConfigDialog is the settings form, a box over the screen.
func (m *Model) harnessConfigDialog(w, h int) *dialog {
	f := m.harnConfig
	iw := dialogWidth(76, w)
	var out []string
	add := func(s string) { out = append(out, wrapText(s, iw, iw, dimStyle)...) }
	add("Its settings in atelier.toml ([harnesses." + string(f.n) + "]), used when a session launches: no rebuild. " +
		"Args and env are split as a shell would; env holds no secrets.")
	out = append(out, "")
	labelW := 0
	for _, l := range cfgLabels {
		labelW = max(labelW, len(l))
	}
	for i := range f.inputs {
		label := padRight(cfgLabels[i], labelW) + "  "
		st := descStyle
		if i == f.focus {
			st = keyStyle
		}
		if f.locked[i] {
			out = append(out, trunc(descStyle.Render(label)+dimStyle.Render("kept as written: change it with atl harness config or in atelier.toml"), iw))
			continue
		}
		f.inputs[i].SetWidth(max(iw-ansi.StringWidth(label)-1, 1))
		out = append(out, trunc(st.Render(label)+f.inputs[i].View(), iw))
	}
	if slices.Contains(f.locked[:], true) {
		out = append(out, "")
		add(fmt.Sprintf("A field kept as written has a newline, tab or other control character, or more than %d characters: "+
			"one line here cannot hold it.", cfgCharLimit))
	}
	switch {
	case f.saving:
		out = append(out, "", trunc(dimStyle.Render(m.spinner()+" saving…"), iw))
	case f.err != "":
		out = append(out, "")
		out = append(out, wrapText("✗ "+clean(f.err), iw, iw, errStyle)...)
	}
	out = append(out, "", helpStyled(harnessConfigHelp, iw))
	if hh := max(h-2, 1); len(out) > hh {
		out = out[len(out)-hh:] // the fields and keys before the intro
	}
	return box("Settings — "+harness.Label(f.n), out, iw, primary)
}

// harnessConfigHelp are the settings form's keys.
var harnessConfigHelp = []helpItem{{"tab/↑/↓", "move"}, {"enter", "next/save"}, {"ctrl+s", "save"}, {"esc", "cancel"}}
