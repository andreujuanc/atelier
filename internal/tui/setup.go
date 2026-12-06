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
// image and its agents, the default agent, Claude Code's token,
// Antigravity's login). While it is not done the details pane starts with
// it when there are no tasks, else the top bar says so; g ("get started")
// shows every item. I builds the task image (asking which agents), T runs
// atl token (for the agent that needs a login, asking which when both
// do), H sets the workspace's default agent, R its repos dir (repos.go).
// It is asked in the background at start, every setupEvery, and after
// each of those keys. When the first answer of the TUI's run says the
// task image is not built, I's dialog opens by itself, once, if nothing
// else has the screen as it arrives (offerImage).

// setupEvery is how often the setup is asked again.
const setupEvery = 30 * time.Second

type (
	setupTickMsg struct{}
	setupMsg     struct{ s app.SetupStatus }
	// harnessSetMsg ends H: name was saved as the workspace's default
	// agent ("": removed, ask each time).
	harnessSetMsg struct {
		name string
		err  error
	}
)

// choiceOpt is one row of a choice: what it shows and its value.
type choiceOpt struct {
	label, desc, value string
}

// choiceState is a list to pick one row of (I: which agents, H: the
// default agent; the selector's new-workspace steps too): enter picks the
// highlighted row, esc cancels. In the task TUI, do runs the pick and back
// is the mode it returns to; cancel is said on the status line.
type choiceState struct {
	title  string
	intro  []string // paragraphs above the rows
	opts   []choiceOpt
	cursor int
	back   mode
	do     func(value string) tea.Cmd
	cancel string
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

// dialog draws the choice as a box over the screen (w×h above the status
// line).
func (c *choiceState) dialog(w, h int) *dialog {
	iw := dialogWidth(72, w)
	return box(c.title, c.lines(iw, max(h-2, 1)), iw, primary)
}

// agentChoices are the agents a task image can have, for I and the new
// workspace's agents step (values: `atl image build --agents` lists).
var agentChoices = []choiceOpt{
	{harness.Product(harness.Claude), "Anthropic's agent CLI (claude); sessions log in with a token: atl harness login claude", "claude"},
	{harness.Product(harness.Antigravity), "Google's agent CLI (agy, about 265 MB); sessions log in with your Google login: atl harness login antigravity", "antigravity"},
	{"Both", "each new session asks which, unless the workspace has a default agent", "claude,antigravity"},
}

// harnessChoices are the workspace's default agent, for H ("": none, ask).
var harnessChoices = []choiceOpt{
	{harness.Product(harness.Claude), "new sessions run claude", string(harness.Claude)},
	{harness.Product(harness.Antigravity), "new sessions run agy", string(harness.Antigravity)},
	{"Ask each time", "no default: the one installed, or a picker when both are", ""},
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
		// It may predate a change (what H showed at once would go back):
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
	return s.Sandbox && s.ImageMissing && !s.CustomImage && it != nil && it.Key == "I"
}

// offerImage opens I's dialog by itself when s, the first setup result,
// says the task image is to be built, and only if the screen is free
// (canTakeOver) as it arrives: never later, on some keystroke after a
// dialog or the filter closed. Not offered then, it waits for the next
// start or workspace switch. esc dismisses it for the rest of the run;
// the checklist and I stay.
func (m *Model) offerImage(s app.SetupStatus) tea.Cmd {
	if !imageToBuild(s) || !m.canTakeOver() {
		return nil
	}
	return m.askImage(modeNormal)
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

// setupKey handles I, T, H, R and g in normal mode and in the setup view;
// back is the mode the dialogs they open return to.
func (m *Model) setupKey(key string, back mode) tea.Cmd {
	if m.quitRequested {
		m.setStatus(m.quitText(m.opsRunning()))
		return nil
	}
	switch key {
	case "I":
		return m.askImage(back)
	case "T":
		return m.runToken(back)
	case "H":
		return m.askDefaultHarness(back)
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
	case "I", "T", "H", "R":
		return m.setupKey(key, modeSetup)
	}
	return nil
}

// askImage asks which agents the task image gets (I), then builds it on
// the terminal.
func (m *Model) askImage(back mode) tea.Cmd {
	// Asked for: no need to offer it any more.
	m.imageOffered = true
	if m.setup != nil && !m.setup.Sandbox {
		m.setStatus("the sandbox is off ($ATL_SANDBOX=off): sessions run the agent CLIs on PATH; there is no task image to build")
		return nil
	}
	if m.setup != nil && m.setup.CustomImage {
		m.setStatus("custom image " + clean(m.setup.Image) + ": atl doesn't build it (rebuild it the way it was built)")
		return nil
	}
	sel := string(harness.Claude)
	image := "the task image"
	if m.setup != nil {
		sel = app.HarnessList(m.setup.BuildHarnesses())
		if m.setup.Image != "" {
			image = m.setup.ImageName()
		}
	}
	verb, cancel := "Build", "task image not built"
	if it := m.setupItem(app.SetupImage); it != nil && it.OK() {
		verb, cancel = "Rebuild", "cancelled: the task image is unchanged"
	}
	intro := []string{"Which agent CLIs should " + image + " have? Task sessions run in containers made from it."}
	switch s := m.setup; {
	case s == nil:
	case s.Legacy:
		intro = append(intro, "The build moves this workspace to its own image.")
	case s.Managed:
		intro = append(intro, "Those chosen are enabled ([harnesses.*] in atelier.toml); atl harness rm removes one.")
	case s.SharedImage:
		intro = append(intro, "Other workspaces use it too: keep the agents they need.")
	}
	intro = append(intro, "It runs atl image build here, on the terminal (it can take minutes); press enter at its end to come back. ctrl+c stops it.")
	c := newChoice(verb+" the task image", intro, agentChoices, sel)
	c.back, c.cancel = back, cancel
	c.do = func(list string) tea.Cmd {
		return m.execSetup("image", "atl image build", m.imageCmd(list))
	}
	m.choice, m.mode = c, modeChoice
	return nil
}

// tokenArgs are atl token's arguments for agent ("": atl token picks).
func tokenArgs(agent string) []string {
	if agent == "" {
		return []string{"token"}
	}
	return []string{"token", "--agent", agent}
}

// tokenChoices are the agents T can log in, when it asks.
var tokenChoices = []choiceOpt{
	{harness.Product(harness.Claude), "a token from claude setup-token (sessions, the assistant, atl learn)", string(harness.Claude)},
	{harness.Product(harness.Antigravity), "Google login in agy, kept for every task container (read-only)", string(harness.Antigravity)},
}

// needsLogin reports whether the setup item id (Claude Code's token,
// Antigravity's login) is not done and T fixes it.
func (m *Model) needsLogin(id string) bool {
	it := m.setupItem(id)
	return it != nil && !it.OK() && it.Key == "T"
}

// runToken runs atl token on the terminal (T), whatever the setup says
// (a fresh machine before its image is built, a token to renew): for the
// agent whose login is missing, asking which when both are; with none
// missing, for the one atl token picks itself (the default agent, the one
// installed), asking which when it could not. Once it ends,
// setupExecDone notes when sessions would not use the login here.
func (m *Model) runToken(back mode) tea.Cmd {
	claude, agy := m.needsLogin(app.SetupToken), m.needsLogin(app.SetupAgyAuth)
	switch {
	case claude && agy:
		return m.askTokenAgent(back, "Claude Code and Antigravity both need a login. Which one now?")
	case claude:
		return m.execToken(string(harness.Claude))
	case agy:
		return m.execToken(string(harness.Antigravity))
	}
	if s := m.setup; s != nil && s.Preferred == "" && len(s.Installed) > 1 {
		return m.askTokenAgent(back, "Which agent should atl token log in?")
	}
	return m.execToken("")
}

// askTokenAgent asks which agent T logs in (tokenChoices).
func (m *Model) askTokenAgent(back mode, intro string) tea.Cmd {
	c := newChoice("Log in", []string{intro, "It runs atl token here, on the terminal; press enter at its end to come back."}, tokenChoices, "")
	c.back, c.cancel = back, "no login started"
	c.do = m.execToken
	m.choice, m.mode = c, modeChoice
	return nil
}

// execToken runs atl token for agent ("": its own pick) on the terminal.
func (m *Model) execToken(agent string) tea.Cmd {
	m.tokenAgent = agent
	return m.execSetup("token", "atl "+strings.Join(tokenArgs(agent), " "), m.tokenCmd(agent))
}

// tokenNote is what setupExecDone adds after atl token when the sessions
// of the agent it logged in (m.tokenAgent, else the one atl token picks)
// would not use the login now ("" when they do, or unknown).
func (m *Model) tokenNote() string {
	s := m.setup
	if s == nil {
		return ""
	}
	agent := harness.Name(m.tokenAgent)
	if agent == "" {
		agent = s.Preferred
	}
	if agent == "" && len(s.Installed) == 1 {
		agent = s.Installed[0]
	}
	switch {
	case agent == harness.Antigravity && !s.Sandbox:
		return " (the sandbox is off: Antigravity sessions here use your own login in ~/.gemini)"
	case agent == harness.Antigravity:
	case !s.Sandbox:
		return " (the sandbox is off: Claude Code sessions here use your own login, not the token)"
	case !s.Claude && s.Known:
		return " (Claude Code is neither in the task image nor the default agent: only it, the assistant and atl learn use the token)"
	}
	return ""
}

// askDefaultHarness asks for the workspace's default agent (H) and saves
// it in its atelier.toml ("ask each time" removes it).
func (m *Model) askDefaultHarness(back mode) tea.Cmd {
	if m.saveHarness == nil {
		m.setStatus("no workspace is active: set $" + harness.EnvVar + " to claude or antigravity to choose the default agent")
		return nil
	}
	sel := ""
	intro := []string{"Which agent CLI should new sessions in this workspace run? It is saved as harness in atelier.toml."}
	if m.setup != nil {
		sel = string(m.setup.Preferred)
		if m.envHarness() {
			intro = append(intro, "$"+harness.EnvVar+" is set in your environment and overrides it: change or unset it there too.")
		}
	}
	c := newChoice("Default agent", intro, harnessChoices, sel)
	c.back, c.cancel = back, "default agent unchanged"
	save := m.saveHarness
	c.do = func(name string) tea.Cmd {
		return func() tea.Msg { return harnessSetMsg{name: name, err: save(name)} }
	}
	m.choice, m.mode = c, modeChoice
	return nil
}

// envHarness reports whether the default agent comes from the user's
// $ATL_HARNESS (which wins over atelier.toml at the next start).
func (m *Model) envHarness() bool {
	return m.setup != nil && m.setup.Preferred != "" && m.setup.PreferredFrom == "$"+harness.EnvVar
}

// harnessSet reports H's save, shows it in the checklist at once (the
// default agent item being checked) and asks for the setup again.
func (m *Model) harnessSet(msg harnessSetMsg) tea.Cmd {
	env := m.envHarness()
	switch {
	case msg.err != nil:
		m.setStatusErr("default agent not saved: "+msg.err.Error(), true)
		return m.refreshSetup()
	case msg.name == "":
		m.setOK("no default agent: new sessions run the one installed, asking when both are")
	default:
		m.setOK("default agent: " + harness.Label(harness.Name(msg.name)) + " (harness in atelier.toml)")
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
	return m.refreshSetup()
}

// choiceKey handles a key in a choice (modeChoice).
func (m *Model) choiceKey(key string) tea.Cmd {
	c := m.choice
	if c == nil || len(c.opts) == 0 {
		m.choice, m.mode = nil, modeNormal
		return nil
	}
	switch c.update(key) {
	case pickContinue:
		return nil
	case pickCancel:
		m.choice, m.mode = nil, c.back
		m.setStatus(c.cancel)
		return nil
	}
	m.choice, m.mode = nil, c.back
	if m.quitRequested {
		m.setStatus(m.quitText(m.opsRunning()))
		return nil
	}
	return c.do(c.picked())
}

// execSetup runs c (atl image build, atl token) on the terminal, then
// waits for enter so that its output can be read; op names it for
// execDone.
func (m *Model) execSetup(op, what string, c *exec.Cmd) tea.Cmd {
	tail := &tailBuffer{max: 4 << 10}
	x := &learnExec{cmd: c, what: what, stderr: tail}
	return guardedExec(m.execing, x, func(err error) tea.Msg {
		return execDoneMsg{op: op, stderr: bytes.NewBufferString(tail.String()), err: err}
	})
}

// setupExecDone reports atl image build or atl token, and asks for the
// setup again.
func (m *Model) setupExecDone(msg execDoneMsg) tea.Cmd {
	what := map[string]string{"image": "atl image build", "token": "atl " + strings.Join(tokenArgs(m.tokenAgent), " ")}[msg.op]
	if msg.err != nil {
		text := what + ": " + msg.err.Error()
		if msg.stderr != nil {
			if s := lastLine(msg.stderr.String()); s != "" {
				text = what + ": " + strings.TrimPrefix(s, "atl: ")
			}
		}
		m.setStatusErr(text, true)
	} else {
		note := ""
		if msg.op == "token" {
			note = m.tokenNote()
		}
		m.setOK(what + " finished" + note)
	}
	if msg.op == "image" {
		m.markStale(app.SetupImage, app.SetupHarness)
	} else {
		m.markStale(app.SetupToken, app.SetupAgyAuth)
	}
	return m.refreshSetup()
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
	verb := map[string]string{"I": "build the task image", "T": "store a Claude Code token (atl harness login claude)", "H": "choose the default agent", "R": "set the repos dir (where your git repos are)"}[it.Key]
	switch {
	case it.ID == app.SetupAgyAuth && it.Key == "T":
		verb = "log in to Antigravity (atl harness login antigravity)"
	case it.ID == app.SetupImage && it.Key == "I":
		verb = "build it (choose its agents)"
	case it.ID == app.SetupHarness && it.Key == "I":
		verb = "rebuild the image with it, or " + keyStyle.Render("H") + descStyle.Render(" change the default")
	}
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
	case s.Preferred != "":
		line += "; default " + string(s.Preferred)
	case len(s.Installed) > 1:
		line += "; each new session asks"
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
	var keys []helpItem
	if m.setup == nil || m.setup.Sandbox {
		keys = append(keys, helpItem{"I", "build image"})
	}
	keys = append(keys, helpItem{"H", "default agent"}, helpItem{"T", "token"}, helpItem{"R", "repos dir"}, helpItem{"r", "refresh"}, helpItem{"esc", "close"})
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
