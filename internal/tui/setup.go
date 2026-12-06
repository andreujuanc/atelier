package tui

import (
	"bytes"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/andreujuanc/atelier/internal/app"
	"github.com/andreujuanc/atelier/internal/harness"
)

// The setup checklist: what a new user still has to set up before
// sessions can start (Backend.SetupStatus: the repos dir, Docker, the task
// image and its harnesses, the default harness, Claude Code's token,
// Antigravity's login). While it is not done the details pane starts with
// it when there are no tasks, else the top bar says so; g ("get started")
// shows every item. Its harness items (image, default, logins) point to
// the Harnesses screen (H, harnesses.go), the repos dir to R (repos.go).
// It is asked in the background at start, every setupEvery, and after
// what those change. When the first answer of the TUI's run says the
// task image is not built, the Harnesses screen opens by itself, once, if
// nothing else has the screen as it arrives (offerImage).

// setupEvery is how often the setup is asked again.
const setupEvery = 30 * time.Second

type (
	setupTickMsg struct{}
	setupMsg     struct{ s app.SetupStatus }
	// harnessSetMsg ends the Harnesses screen's d: name was saved as the
	// workspace's default harness ("": removed).
	harnessSetMsg struct {
		name string
		err  error
	}
)

// choiceOpt is one row of a choice: what it shows and its value.
type choiceOpt struct {
	label, desc, value string
}

// choiceState is a list to pick one row of (the selector's new-workspace
// steps: its harnesses, its default): enter picks the highlighted row,
// esc cancels.
type choiceState struct {
	title  string
	intro  []string // paragraphs above the rows
	opts   []choiceOpt
	cursor int
}

// newChoice returns a choice of opts with the cursor on the row whose
// value is sel (else the first).
func newChoice(title string, intro []string, opts []choiceOpt, sel string) *choiceState {
	c := &choiceState{title: title, intro: intro, opts: opts}
	for i, o := range opts {
		if o.value == sel {
			c.cursor = i
		}
	}
	return c
}

// update handles a key.
func (c *choiceState) update(key string) pickResult {
	switch key {
	case "esc":
		return pickCancel
	case "enter":
		return pickConfirm
	case "up", "ctrl+p", "k", "shift+tab":
		c.cursor--
	case "down", "ctrl+n", "j", "tab":
		c.cursor++
	case "home":
		c.cursor = 0
	case "end":
		c.cursor = len(c.opts) - 1
	default:
		// 1-9 picks a row by its number.
		if n, err := strconv.Atoi(key); err == nil && n >= 1 && n <= len(c.opts) {
			c.cursor = n - 1
			return pickConfirm
		}
	}
	c.cursor = max(min(c.cursor, len(c.opts)-1), 0)
	return pickContinue
}

func (c *choiceState) picked() string { return c.opts[c.cursor].value }

// lines renders the choice in w cells, at most h lines: the intro (dropped
// first when it does not fit), the rows (each with its description,
// dropped next), the keys.
func (c *choiceState) lines(w, h int) []string {
	var intro []string
	for i, p := range c.intro {
		if i > 0 {
			intro = append(intro, "")
		}
		intro = append(intro, wrapText(p, w, w, dimStyle)...)
	}
	if len(intro) > 0 {
		intro = append(intro, "")
	}
	rows := func(desc bool) []string {
		var out []string
		for i, o := range c.opts {
			out = append(out, rowText(i == c.cursor, w, seg{strconv.Itoa(i+1) + "  " + o.label, keyStyle}))
			if desc && o.desc != "" {
				out = append(out, trunc("     "+dimStyle.Render(o.desc), w))
			}
		}
		return out
	}
	keys := []string{"", trunc(keyStyle.Render("enter")+descStyle.Render(" choose   ")+keyStyle.Render("↑/↓")+
		descStyle.Render(" move   ")+keyStyle.Render("esc")+descStyle.Render(" cancel"), w)}
	body := rows(true)
	if len(intro)+len(body)+len(keys) > h {
		intro = nil
	}
	if len(body)+len(keys) > h {
		body = rows(false)
	}
	if len(body)+len(keys) > h {
		keys = keys[1:]
	}
	out := append(append(intro, body...), keys...)
	if len(out) > h {
		out = out[:max(h, 0)]
	}
	return out
}

// agentChoices are the harnesses a task image can have, for the new
// workspace's agents step (values: `atl image build --agents` lists).
var agentChoices = []choiceOpt{
	{harness.Product(harness.Claude), "Anthropic's agent CLI (claude); sessions log in with a token: atl harness login claude", "claude"},
	{harness.Product(harness.Antigravity), "Google's agent CLI (agy, about 265 MB); sessions log in with your Google login: atl harness login antigravity", "antigravity"},
	{"Both", "each new session asks which (the default, if any, preselected)", "claude,antigravity"},
}

// harnessChoices are the default harness, for the new workspace's step
// ("": none).
var harnessChoices = []choiceOpt{
	{harness.Product(harness.Claude), "preselected for new sessions (claude)", string(harness.Claude)},
	{harness.Product(harness.Antigravity), "preselected for new sessions (agy)", string(harness.Antigravity)},
	{"No default", "new sessions ask which when both are ready, else run the one ready", ""},
}

// --- asking ---

func (m *Model) setupCmd() tea.Cmd {
	m.setupChecking = true
	be, ctx := m.be, m.ctx
	return func() tea.Msg {
		s, err := be.SetupStatus(ctx)
		if err != nil {
			return nil // the TUI is stopping
		}
		return setupMsg{s}
	}
}

// refreshSetup asks for the setup again now, or once the check in flight
// ends (it may predate what changed).
func (m *Model) refreshSetup() tea.Cmd {
	if m.setupChecking {
		m.setupAgain = true
		return nil
	}
	return m.setupCmd()
}

// setupChecked applies a SetupStatus result.
func (m *Model) setupChecked(msg setupMsg) tea.Cmd {
	m.setupChecking = false
	s := msg.s
	if m.setupAgain {
		// It may predate a change (what d showed at once would go back):
		// only the next one counts, unless there is none yet.
		if m.setup == nil {
			m.setup = &s
		}
		m.setupAgain = false
		return m.setupCmd()
	}
	m.setup = &s
	m.setupStale = nil
	if !m.imageOffered {
		m.imageOffered = true
		return m.offerImage(s)
	}
	return nil
}

// imageToBuild reports whether s says the task image, one atl builds, is
// not on the Docker daemon (which answered).
func imageToBuild(s app.SetupStatus) bool {
	it := s.Item(app.SetupImage)
	return s.Sandbox && s.ImageMissing && !s.CustomImage && it != nil && it.Key != ""
}

// offerImage opens the Harnesses screen by itself when s, the first setup
// result, says the task image is to be built (b there builds it), and
// only if the screen is free (canTakeOver) as it arrives: never later, on
// some keystroke after a dialog or the filter closed. Not offered then,
// it waits for the next start or workspace switch. esc dismisses it for
// the rest of the run; the checklist and H stay.
func (m *Model) offerImage(s app.SetupStatus) tea.Cmd {
	if !imageToBuild(s) || !m.canTakeOver() {
		return nil
	}
	return m.openHarnesses(modeNormal)
}

// markStale shows items ids as being checked until the next SetupStatus
// arrives (a change may have fixed them).
func (m *Model) markStale(ids ...string) {
	if m.setupStale == nil {
		m.setupStale = map[string]bool{}
	}
	for _, id := range ids {
		m.setupStale[id] = true
	}
}

// setupPending reports whether the setup is known not to be done.
func (m *Model) setupPending() bool { return m.setup != nil && !m.setup.Done }

// --- keys ---

// setupKey handles H (the Harnesses screen), R and g in normal mode and
// in the setup view; back is the mode what they open returns to.
func (m *Model) setupKey(key string, back mode) tea.Cmd {
	if m.quitRequested {
		m.setStatus(m.quitText(m.opsRunning()))
		return nil
	}
	switch key {
	case "H":
		return m.openHarnesses(back)
	case "R":
		return m.askRepos(back)
	case "g":
		if m.mode == modeSetup {
			m.mode = modeNormal
			return nil
		}
		m.mode = modeSetup
		return m.refreshSetup()
	}
	return nil
}

// setupViewKey handles a key in the setup view (g).
func (m *Model) setupViewKey(key string) tea.Cmd {
	switch key {
	case "esc", "q", "g":
		m.mode = modeNormal
	case "r":
		return m.refreshSetup()
	case "H", "R":
		return m.setupKey(key, modeSetup)
	}
	return nil
}

// envHarness reports whether the default harness comes from the user's
// $ATL_HARNESS (which wins over atelier.toml at the next start).
func (m *Model) envHarness() bool {
	return m.setup != nil && m.setup.Preferred != "" && m.setup.PreferredFrom == "$"+harness.EnvVar
}

// harnessSet reports the Harnesses screen's d (the default saved, or
// removed), shows it in the checklist and on the screen at once (the
// default harness item being checked) and asks for both again.
func (m *Model) harnessSet(msg harnessSetMsg) tea.Cmd {
	env := m.envHarness()
	switch {
	case msg.err != nil:
		m.setStatusErr("default harness not saved: "+msg.err.Error(), true)
		return tea.Batch(m.refreshSetup(), m.refreshHarnesses())
	case msg.name == "":
		m.setOK("no default harness: new sessions ask when several are ready, else run the one ready")
	default:
		m.setOK("default harness: " + harness.Label(harness.Name(msg.name)) + " (harness in atelier.toml), preselected for new sessions")
	}
	if env {
		m.setStatusErr("saved in atelier.toml, but $"+harness.EnvVar+" in your environment overrides it at the next start: change or unset it", true)
	}
	if m.setup != nil {
		s := *m.setup
		s.Preferred, s.PreferredFrom = harness.Name(msg.name), "atelier.toml"
		m.setup = &s
		m.markStale(app.SetupHarness)
	}
	if s := m.harnesses; s != nil && s.report != nil && !env {
		r := *s.report
		r.Harnesses = slices.Clone(r.Harnesses)
		r.Default, r.DefaultFrom = harness.Name(msg.name), "atelier.toml"
		for i := range r.Harnesses {
			r.Harnesses[i].Default = r.Harnesses[i].Name == r.Default
		}
		s.report = &r
	}
	return tea.Batch(m.refreshSetup(), m.refreshHarnesses())
}

// execSetup runs c (the Harnesses screen's atl commands) on the terminal, then
// waits for enter so that its output can be read; op names it for
// execDone.
func (m *Model) execSetup(op, what string, c *exec.Cmd) tea.Cmd {
	tail := &tailBuffer{max: 4 << 10}
	x := &learnExec{cmd: c, what: what, stderr: tail}
	return guardedExec(m.execing, x, func(err error) tea.Msg {
		return execDoneMsg{op: op, stderr: bytes.NewBufferString(tail.String()), err: err}
	})
}

func (m *Model) setupItem(id string) *app.SetupItem {
	if m.setup == nil {
		return nil
	}
	return m.setup.Item(id)
}

// --- views ---

// setupGlyph is an item's mark: ✓ done, ✗ missing, ! a warning.
func setupGlyph(it app.SetupItem) string {
	switch it.State {
	case app.SetupOK:
		return okStyle.Render("✓")
	case app.SetupWarn:
		return warnStyle.Render("!")
	}
	return errStyle.Render("✗")
}

// setupRank orders the items of the setup view: required and missing
// first, then missing, warnings, done.
func setupRank(it app.SetupItem) int {
	switch {
	case it.State == app.SetupMissing && it.Required:
		return 0
	case it.State == app.SetupMissing:
		return 1
	case it.State == app.SetupWarn:
		return 2
	}
	return 3
}

// stale reports whether item it is being checked again after a change
// (setupStale).
func (m *Model) stale(it app.SetupItem) bool { return m.setupStale[it.ID] }

// setupFix is what fixes item it, styled: its key and what it does, else
// the command.
func setupFix(it app.SetupItem) string {
	verb := map[string]string{
		app.SetupImage:   "Harnesses screen: b builds it",
		app.SetupHarness: "Harnesses screen: add it, or change the default",
		app.SetupToken:   "Harnesses screen: l logs in Claude Code",
		app.SetupAgyAuth: "Harnesses screen: l logs in Antigravity",
		app.SetupRepos:   "set the repos dir (where your git repos are)",
	}[it.ID]
	if it.Key != "" {
		return keyStyle.Render(it.Key) + descStyle.Render(" "+verb)
	}
	if it.Fix != "" {
		return descStyle.Render(clean(it.Fix))
	}
	return ""
}

// setupLines is the checklist at the top of the details pane (w cells):
// every item, with how to fix those not done (an item being checked
// again after a change says so).
func (m *Model) setupLines(w int) []string {
	s := m.setup
	out := []string{rule("Set up", w)}
	nameW := 0
	for _, it := range s.Items {
		nameW = max(nameW, ansi.StringWidth(it.Name))
	}
	for _, it := range s.Items {
		name := padRight(clean(it.Name), nameW) + "  "
		if w < nameW+30 {
			name = clean(it.Name) + ": "
		}
		if m.stale(it) {
			out = append(out, trunc(dimStyle.Render("…")+" "+titleStyle.Render(name)+dimStyle.Render("checking…"), w))
			continue
		}
		out = append(out, trunc(setupGlyph(it)+" "+titleStyle.Render(name)+clean(it.Text), w))
		if !it.OK() {
			if fix := setupFix(it); fix != "" {
				out = append(out, trunc("    "+fix, w))
			}
		}
	}
	return append(out, trunc(keyStyle.Render("g")+descStyle.Render(" every detail   ")+
		dimStyle.Render("atl doctor checks the rest"), w))
}

// agentsLine says which agents sessions can run, for the welcome when the
// setup is done ("" unknown).
func (m *Model) agentsLine() string {
	s := m.setup
	if s == nil || len(s.Installed) == 0 {
		return ""
	}
	labels := make([]string, len(s.Installed))
	for i, n := range s.Installed {
		labels[i] = harness.Label(n)
	}
	where := "in the task image"
	if !s.Sandbox {
		where = "on PATH"
	}
	line := "Agents " + where + ": " + strings.Join(labels, ", ")
	switch {
	case len(s.Installed) > 1 && s.Preferred != "":
		line += "; new sessions ask which, default " + string(s.Preferred)
	case len(s.Installed) > 1:
		line += "; new sessions ask which"
	case s.Preferred != "":
		line += "; default " + string(s.Preferred)
	}
	return line
}

// setupDialog is the setup view (g): every item, its text and its fix,
// wrapped.
func (m *Model) setupDialog(w, h int) *dialog {
	iw := dialogWidth(80, w)
	var out []string
	indent := func(s string, st lipgloss.Style) {
		for _, l := range wrapText(s, max(iw-2, 1), max(iw-2, 1), st) {
			out = append(out, "  "+l)
		}
	}
	switch s := m.setup; {
	case s == nil:
		out = append(out, dimStyle.Render(trunc(m.spinner()+" checking…", iw)))
	default:
		head := okStyle.Render("Ready: sessions can start.")
		if !s.Done {
			n := 0
			for _, it := range s.Items {
				if it.Required && it.State == app.SetupMissing {
					n++
				}
			}
			head = errStyle.Render(strconv.Itoa(n) + " thing(s) to set up before sessions can start.")
		}
		if m.setupChecking {
			head += dimStyle.Render("  " + m.spinner() + " checking")
		}
		out = append(out, trunc(head, iw), "")
		// What is missing first: a short screen cuts the end, the items
		// done.
		items := slices.Clone(s.Items)
		slices.SortStableFunc(items, func(a, b app.SetupItem) int { return setupRank(a) - setupRank(b) })
		for _, it := range items {
			if m.stale(it) {
				out = append(out, trunc(dimStyle.Render("… ")+titleStyle.Render(clean(it.Name)), iw))
				indent("checking…", dimStyle)
				continue
			}
			tag := ""
			if !it.Required && !it.OK() {
				tag = dimStyle.Render("  (optional)")
			}
			out = append(out, trunc(setupGlyph(it)+" "+titleStyle.Render(clean(it.Name))+tag, iw))
			indent(clean(it.Text), lipgloss.NewStyle())
			if it.OK() {
				continue
			}
			if it.Key != "" {
				out = append(out, trunc("  "+setupFix(it), iw))
			}
			switch {
			case it.Fix == "":
			case strings.HasPrefix(it.Fix, "atl "):
				indent("or run: "+clean(it.Fix), dimStyle)
			default:
				indent("fix: "+clean(it.Fix), dimStyle)
			}
		}
	}
	keys := []helpItem{{"H", "harnesses"}, {"R", "repos dir"}, {"r", "refresh"}, {"esc", "close"}}
	out = append(out, "", helpStyled(keys, iw))
	if hh := max(h-2, 1); len(out) > hh {
		// Keep the keys; cut the items.
		out = append(out[:max(hh-2, 0)], out[len(out)-2:]...)
		if len(out) > hh {
			out = out[len(out)-hh:]
		}
	}
	return box("Setup", out, iw, primary)
}

// setupHint is the top bar's hint while the setup is not done ("" when
// it is, or when the details pane shows the checklist).
func (m *Model) setupHint(split bool) string {
	if !m.setupPending() || (split && m.loaded && len(m.tasks) == 0 && m.filter == "") {
		return ""
	}
	return markStyle.Render("setup incomplete") + " " + dimStyle.Render("(") + keyStyle.Render("g") + dimStyle.Render(")")
}
