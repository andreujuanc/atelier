package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/andreujuanc/atelier/internal/app"
	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/workspace"
)

// WorkspaceSelector is what the workspace selector (`atl` with no
// workspace selected, `atl workspace open` without a name) works with.
type WorkspaceSelector struct {
	Root      string // the workspaces root, shown in the title
	Home      string // the home directory, shown as "~" ("": none)
	Preselect string // the workspace selected at start (else the first)
	// Load lists the directories under the root.
	Load func(ctx context.Context) ([]workspace.Entry, error)
	// Prepare computes, without writing anything, what `atl workspace new
	// <name>` with the settings of cfg (repos, harness) writes to create
	// workspace name or adopt the directory without atelier.toml; an error
	// when it would refuse.
	Prepare func(name string, cfg workspace.Config) (*workspace.Plan, error)
	// Create writes what Prepare planned.
	Create func(p *workspace.Plan) error
	// BuildCmd is the command that builds workspace name's task image with
	// the agents list (`atl -w <name> image build --agents <list> --yes`),
	// offered once n created it; nil: not offered.
	BuildCmd func(name, list string) *exec.Cmd
	// HostOnly: the sandbox is off ($ATL_SANDBOX=off), sessions run the
	// agent CLIs on PATH: n asks which agents the user will run (no task
	// image, no build).
	HostOnly bool
	// ImageAgents says whether task image tag is built, which agent CLIs
	// it has and whether it is custom (app.ImageAgents): n preselects them
	// and offers no build of a custom image.
	// nil: not asked.
	ImageAgents func(ctx context.Context, tag string) (app.ImageInfo, error)
}

// RunWorkspaces shows the workspace selector on the terminal and returns
// the name of the workspace chosen, "" when the user quit.
func RunWorkspaces(parent context.Context, s WorkspaceSelector) (string, error) {
	// The image build a new workspace offers runs on the terminal: its
	// ctrl+c must not stop the selector (signalGuard, as in the task TUI).
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigs)
	ctx, cancel, execing := signalGuard(parent, sigs)
	defer cancel()
	m := NewWorkspacePicker(ctx, s)
	m.execing = execing
	_, err := tea.NewProgram(m, tea.WithContext(ctx)).Run()
	if errors.Is(err, tea.ErrProgramKilled) && ctx.Err() != nil {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return m.Chosen(), nil
}

type wsMode int

const (
	wsNormal wsMode = iota
	wsFilter
	wsNew   // the new workspace's name is being typed (n)
	wsAdopt // a directory without atelier.toml: what adopting it writes, y/n
	// The new workspace's next steps (n): its repos dir, the agents of
	// its task image, its default agent (when both); once created, whether
	// to build the image now.
	wsRepos
	wsProbe // the task image is asked which agents it has (ImageAgents)
	wsAgents
	wsDefault
	wsBuild
)

// wsPrepStep is the step a Prepare under way (wsPreparedMsg) answers.
type wsPrepStep int

const (
	prepAdopt  wsPrepStep = iota // enter on a directory without atelier.toml
	prepName                     // the new workspace's name (n)
	prepRepos                    // its repos dir
	prepFinish                   // its steps' answers: create it, or ask before adopting
)

type (
	wsLoadedMsg struct {
		rows []workspace.Entry
		err  error
	}
	wsCreatedMsg struct {
		plan *workspace.Plan
		err  error
	}
	// wsBuiltMsg ends the new workspace's image build (its output was
	// read on the terminal); stderr is its tail.
	wsBuiltMsg struct {
		err    error
		stderr string
	}
	// wsImageMsg is what ImageAgents said of the new workspace name's
	// task image.
	wsImageMsg struct {
		name string
		info app.ImageInfo
		err  error
	}
	// wsPreparedMsg is what Prepare said of workspace name for step (the
	// seq-th Prepare started); agents are the new workspace's (prepFinish).
	wsPreparedMsg struct {
		seq    int
		step   wsPrepStep
		name   string
		agents []harness.Name
		plan   *workspace.Plan
		err    error
	}
)

// WorkspacePicker is the workspace selector's model.
type WorkspacePicker struct {
	ctx context.Context
	s   WorkspaceSelector

	width, height int

	rows    []workspace.Entry
	loaded  bool
	loading bool
	loadErr string
	vis     []int // indexes into rows of the rows shown (the filter)
	sel     int   // index into vis
	// selName is the selected row's name, kept across reloads and filtering.
	selName string
	offset  int // first visible row

	mode        wsMode
	filter      string
	filterInput textinput.Model
	nameInput   textinput.Model
	adopt       *workspace.Plan // what the adopt confirmation shows
	creating    bool
	// preparing says what the Prepare under way checks ("": none); its
	// answer is the prepSeq-th (an older one is dropped).
	preparing string
	prepSeq   int

	// The new workspace (n): its repos dir (newRepos: as typed, made
	// absolute and checked; reposShown: shown, with the repos found), the agents
	// chosen (an `atl image build --agents` list, "" for the old flow:
	// adopting from the list), its default agent ("": none); choice is the
	// step shown (wsAgents, wsDefault); created the workspace made, whose
	// image wsBuild offers to build.
	reposInput textinput.Model
	newName    string
	newRepos   string
	reposShown string
	newAgents  string
	newHarness string
	choice     *choiceState
	created    *workspace.Plan
	// The task image it starts on: the tag, shared (sandbox.DefaultImage,
	// which it runs on until its own is built: no [sandbox] image), the
	// agents it has now
	// (ImageAgents; nil not built or not known), and custom (built, not
	// by atl: no build offered).
	image       string
	sharedImage bool
	imageAgents []harness.Name
	customImage bool
	// execing marks the image build on the terminal (signalGuard).
	execing *execState

	status    string
	statusErr bool

	chosen string
}

// NewWorkspacePicker returns the selector's model.
func NewWorkspacePicker(ctx context.Context, s WorkspaceSelector) *WorkspacePicker {
	fi := textinput.New()
	fi.Prompt = "/"
	fi.Placeholder = "filter"
	styleInput(&fi)
	ni := textinput.New()
	ni.Prompt = "new workspace> "
	ni.Placeholder = "name (lowercase letters, digits, - and _)"
	styleInput(&ni)
	ni.CharLimit = 32
	ri := textinput.New()
	ri.Prompt = "repos dir> "
	styleInput(&ri)
	m := &WorkspacePicker{ctx: ctx, s: s, selName: s.Preselect, filterInput: fi, nameInput: ni, reposInput: ri}
	m.reposInput.Placeholder = "the directory that holds your git repos (required)"
	m.resize(80, 24)
	return m
}

// resize sets the screen's size and the inputs' widths (a textinput
// without one shows only the first rune of its placeholder).
func (m *WorkspacePicker) resize(w, h int) {
	m.width, m.height = w, h
	for _, ti := range []*textinput.Model{&m.filterInput, &m.nameInput, &m.reposInput} {
		// At least 1: a narrower input panics drawing its placeholder.
		ti.SetWidth(max(w-ansi.StringWidth(ti.Prompt)-1, 1))
	}
}

// Chosen is the workspace the user opened ("" until then, or after quit).
func (m *WorkspacePicker) Chosen() string { return m.chosen }

// Init loads the list and asks for the terminal's background (the theme).
func (m *WorkspacePicker) Init() tea.Cmd { return tea.Batch(m.load(), tea.RequestBackgroundColor) }

func (m *WorkspacePicker) load() tea.Cmd {
	m.loading = true
	load, ctx := m.s.Load, m.ctx
	return func() tea.Msg {
		rows, err := load(ctx)
		return wsLoadedMsg{rows: rows, err: err}
	}
}

func (m *WorkspacePicker) create(p *workspace.Plan) tea.Cmd {
	m.creating = true
	create := m.s.Create
	return func() tea.Msg {
		return wsCreatedMsg{plan: p, err: create(p)}
	}
}

// prepare plans workspace name with the settings of cfg (see
// WorkspaceSelector.Prepare) for step, off the Update loop: Prepare scans
// the repos dir (git in each of its directories), slow on a network or
// hung file system. what says what it checks meanwhile; keys wait for its
// answer (a wsPreparedMsg, see prepared), but esc, which drops it.
func (m *WorkspacePicker) prepare(step wsPrepStep, what, name string, cfg workspace.Config, agents []harness.Name) tea.Cmd {
	m.prepSeq++
	m.preparing = what
	m.setStatus("", false)
	prep, seq := m.s.Prepare, m.prepSeq
	return func() tea.Msg {
		p, err := prep(name, cfg)
		return wsPreparedMsg{seq: seq, step: step, name: name, agents: agents, plan: p, err: err}
	}
}

// prepared applies the answer of the Prepare under way to the step that
// asked it; an answer dropped (esc) or superseded is ignored.
func (m *WorkspacePicker) prepared(msg wsPreparedMsg) tea.Cmd {
	if m.preparing == "" || msg.seq != m.prepSeq {
		return nil
	}
	m.preparing = ""
	p, err := msg.plan, msg.err
	switch msg.step {
	case prepAdopt:
		if errors.As(err, new(*workspace.ReposError)) || errors.As(err, new(*workspace.AdoptDBError)) {
			// Its repos dir is not known (nothing in its
			// devcontainer.json, no $ATL_REPOS), or not usable: the new
			// workspace's steps, from the repos dir.
			m.newName, m.newRepos, m.reposShown, m.choice, m.created = msg.name, "", "", nil, nil
			m.mode = wsRepos
			m.reposInput.SetValue("")
			m.reposInput.Focus()
			m.setStatus("adopting "+msg.name+": "+firstLine(err.Error()), true)
			return nil
		}
		cmd, _ := m.planned(p, err, nil)
		return cmd
	case prepName:
		// What refuses the name itself (a path too long for the gate's
		// socket, ...) is said now; the repos dir (a box's workspace's too)
		// is not refused yet: the next step asks it.
		if err != nil && !errors.As(err, new(*workspace.AdoptDBError)) && !errors.As(err, new(*workspace.ReposError)) {
			m.setStatus(firstLine(err.Error()), true)
			return nil
		}
		// Next: its repos dir.
		m.newName = msg.name
		m.nameInput.Blur()
		m.mode = wsRepos
		m.reposInput.Focus()
		m.setStatus("", false)
		return nil
	case prepRepos:
		return m.reposChecked(p, err)
	case prepFinish:
		cmd, ok := m.planned(p, err, msg.agents)
		if !ok {
			m.mode, m.choice = wsRepos, nil
			m.reposInput.Focus()
		}
		return cmd
	}
	return nil
}

// planned goes on with Prepare's plan p of a workspace (err: its
// refusal): a new one is created at once, adopting a directory is asked
// first, showing what it writes. A refusal (a box's workspace whose repos
// are not known) is shown on the status line and reported. agents, if not
// nil, are recorded for the workspace (Plan.Agents).
func (m *WorkspacePicker) planned(p *workspace.Plan, err error, agents []harness.Name) (tea.Cmd, bool) {
	if err != nil {
		m.setStatus(firstLine(err.Error()), true)
		return nil, false
	}
	p.Agents = agents
	if !p.Adopt {
		return m.create(p), true
	}
	m.nameInput.Blur()
	m.reposInput.Blur()
	m.mode, m.adopt = wsAdopt, p
	m.setStatus("", false)
	return nil, true
}

// Update implements tea.Model.
func (m *WorkspacePicker) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.resize(msg.Width, msg.Height)
		m.clampOffset()
		return m, nil
	case tea.PasteMsg:
		return m, m.paste(msg)
	case tea.KeyPressMsg:
		return m, m.handleKey(msg)
	case tea.BackgroundColorMsg:
		if msg.IsDark() != isDark {
			applyTheme(msg.IsDark())
			styleInput(&m.filterInput)
			styleInput(&m.nameInput)
			styleInput(&m.reposInput)
		}
		return m, nil
	case wsLoadedMsg:
		m.loading, m.loaded = false, true
		if msg.err != nil {
			m.loadErr = clean(firstLine(msg.err.Error()))
			return m, nil
		}
		m.loadErr = ""
		m.rows = msg.rows
		m.rebuild()
		return m, nil
	case wsCreatedMsg:
		m.creating = false
		if msg.err != nil {
			switch {
			case m.newAgents != "":
				// The new workspace's steps: back to its name, as typed.
				m.mode, m.adopt, m.choice = wsNew, nil, nil
				m.nameInput.Focus()
			case m.mode == wsAdopt:
				m.mode, m.adopt = wsNormal, nil
			}
			m.setStatus(firstLine(msg.err.Error()), true)
			return m, nil
		}
		verb := "created"
		if msg.plan.Adopt {
			verb = "adopted"
		}
		st := "workspace " + msg.plan.Name + " " + verb + " — enter opens it"
		for _, n := range msg.plan.Notes {
			st += "; note: " + n
		}
		m.setStatus(st, false)
		m.mode, m.adopt = wsNormal, nil
		m.nameInput.Blur()
		m.nameInput.SetValue("")
		m.filter = ""
		m.filterInput.SetValue("")
		m.selName = msg.plan.Name
		switch {
		case m.newAgents == "" || m.s.BuildCmd == nil || m.s.HostOnly:
		case m.customImage:
			m.setStatus(st+"; custom image "+m.image+": atl doesn't build it", false)
		default:
			// Offer to build its task image now (wsBuild).
			m.created, m.mode = msg.plan, wsBuild
			m.setStatus("", false)
		}
		m.choice = nil
		return m, m.load()
	case wsPreparedMsg:
		return m, m.prepared(msg)
	case wsImageMsg:
		if m.mode != wsProbe || msg.name != m.newName {
			return m, nil // cancelled meanwhile
		}
		m.imageAgents, m.customImage = nil, false
		if msg.err == nil && msg.info.Present {
			m.imageAgents, m.customImage = msg.info.Agents, msg.info.Custom
		}
		m.askAgents()
		return m, nil
	case wsBuiltMsg:
		p := m.created
		if p == nil {
			return m, nil
		}
		if msg.err != nil {
			// Its output was on the terminal; its last line here, and the
			// workspace selected: its setup checklist says what is left.
			text := "atl image build: " + firstLine(msg.err.Error())
			if s := lastLine(msg.stderr); s != "" {
				text = "atl image build: " + strings.TrimPrefix(s, "atl: ")
			}
			m.mode, m.created = wsNormal, nil
			m.setStatus(text+" — enter opens "+p.Name, true)
			return m, nil
		}
		m.chosen = p.Name
		return m, tea.Quit
	}
	return m, nil
}

// buildExec is the command y runs for the new workspace p (its task
// image's build on the terminal), its stderr's tail kept for wsBuiltMsg.
func (m *WorkspacePicker) buildExec(p *workspace.Plan) (*learnExec, func(error) tea.Msg) {
	tail := &tailBuffer{max: 4 << 10}
	x := &learnExec{cmd: m.s.BuildCmd(p.Name, m.buildList()), what: "atl image build", stderr: tail}
	return x, func(err error) tea.Msg { return wsBuiltMsg{err: err, stderr: tail.String()} }
}

func (m *WorkspacePicker) setStatus(s string, isErr bool) { m.status, m.statusErr = s, isErr }

func (m *WorkspacePicker) handleKey(msg tea.KeyPressMsg) tea.Cmd {
	key := msg.String()
	if key == "ctrl+c" {
		return tea.Quit
	}
	if m.creating {
		m.setStatus("busy: creating the workspace…", false)
		return nil
	}
	if m.preparing != "" {
		// Only esc: it drops the check under way (its answer is ignored),
		// then is esc in the step shown (cancel).
		if key != "esc" {
			return nil
		}
		m.preparing = ""
		if m.mode == wsNormal {
			return nil
		}
	}
	switch m.mode {
	case wsFilter:
		return m.filterKey(msg)
	case wsNew:
		return m.newKey(msg)
	case wsRepos:
		return m.reposKey(msg)
	case wsProbe:
		if key == "esc" {
			m.cancelNew()
		}
		return nil
	case wsAgents, wsDefault:
		return m.stepKey(key)
	case wsBuild:
		return m.buildKey(key)
	case wsAdopt:
		switch key {
		case "y", "Y":
			return m.create(m.adopt)
		case "n", "N", "esc", "q":
			m.mode, m.adopt = wsNormal, nil
			m.setStatus("", false)
		}
		return nil
	}
	// Fast-typed letters may arrive as one event ("jj"): one at a time.
	if rs := []rune(msg.Text); len(rs) > 1 && msg.Mod&(tea.ModAlt|tea.ModCtrl) == 0 {
		var cmds []tea.Cmd
		for _, r := range rs {
			cmds = append(cmds, m.handleKey(runeKey(r)))
		}
		return tea.Batch(cmds...)
	}
	switch key {
	case "q":
		return tea.Quit
	case "j", "down":
		m.move(1)
	case "k", "up":
		m.move(-1)
	case "pgdown":
		m.move(m.listHeight())
	case "pgup":
		m.move(-m.listHeight())
	case "home", "g":
		m.move(-len(m.vis))
	case "end", "G":
		m.move(len(m.vis))
	case "/":
		m.mode = wsFilter
		m.filterInput.SetValue(m.filter)
		m.filterInput.CursorEnd()
		m.filterInput.Focus()
	case "esc":
		if m.filter != "" {
			m.filterInput.SetValue("")
			m.applyFilter("")
		}
	case "n":
		m.mode = wsNew
		m.newName, m.newAgents, m.newHarness, m.choice, m.created = "", "", "", nil, nil
		m.newRepos, m.reposShown, m.image, m.sharedImage, m.imageAgents, m.customImage = "", "", "", false, nil, false
		m.nameInput.SetValue("")
		m.nameInput.Focus()
		m.reposInput.SetValue("")
		m.setStatus("", false)
	case "r":
		if !m.loading {
			return m.load()
		}
	case "enter":
		r := m.selected()
		if r == nil {
			m.setStatus("no workspace selected", false)
			return nil
		}
		if !r.Workspace {
			m.newAgents = "" // adopting: no agent steps
			return m.prepare(prepAdopt, "checking what adopting "+r.Name+" writes…", r.Name, workspace.Config{}, nil)
		}
		m.chosen = r.Name
		return tea.Quit
	}
	return nil
}

func (m *WorkspacePicker) filterKey(msg tea.KeyPressMsg) tea.Cmd {
	switch msg.String() {
	case "esc":
		m.mode = wsNormal
		m.filterInput.Blur()
		m.filterInput.SetValue("")
		m.applyFilter("")
		return nil
	case "enter":
		m.mode = wsNormal
		m.filterInput.Blur()
		m.applyFilter(m.filterInput.Value())
		return nil
	case "up":
		m.move(-1)
		return nil
	case "down":
		m.move(1)
		return nil
	}
	var cmd tea.Cmd
	m.filterInput, cmd = m.filterInput.Update(msg)
	m.applyFilter(m.filterInput.Value())
	return cmd
}

func (m *WorkspacePicker) newKey(msg tea.KeyPressMsg) tea.Cmd {
	switch msg.String() {
	case "esc":
		m.mode = wsNormal
		m.nameInput.Blur()
		m.setStatus("", false)
		return nil
	case "enter":
		name := strings.TrimSpace(m.nameInput.Value())
		if err := m.checkNew(name); err != nil {
			m.setStatus(err.Error(), true)
			return nil
		}
		// What refuses the name itself is said, else its repos dir is
		// asked (prepared).
		return m.prepare(prepName, "checking workspace "+name+"…", name, workspace.Config{}, nil)
	}
	m.setStatus("", false)
	var cmd tea.Cmd
	m.nameInput, cmd = m.nameInput.Update(msg)
	return cmd
}

// cancelNew leaves the new workspace's steps; nothing was written.
func (m *WorkspacePicker) cancelNew() {
	m.mode, m.choice = wsNormal, nil
	m.nameInput.Blur()
	m.reposInput.Blur()
	m.setStatus("new workspace cancelled", false)
}

// reposKey handles a key while the new workspace's repos dir is typed: it
// has no default, so one is required. enter resolves it ("~" and a
// relative path made absolute) and checks it with Prepare
// (workspace.ValidateReposDir: it must exist and hold git repos), see
// reposChecked.
func (m *WorkspacePicker) reposKey(msg tea.KeyPressMsg) tea.Cmd {
	switch msg.String() {
	case "esc":
		m.cancelNew()
		return nil
	case "enter":
		typed := strings.TrimSpace(m.reposInput.Value())
		if typed == "" {
			m.setStatus("type the directory that holds your git repos (there is no default)", true)
			return nil
		}
		return m.prepare(prepRepos, "checking the repos dir "+typed+"…", m.newName, workspace.Config{Repos: typed}, nil)
	}
	m.setStatus("", false)
	var cmd tea.Cmd
	m.reposInput, cmd = m.reposInput.Update(msg)
	return cmd
}

// reposChecked applies Prepare's check of the new workspace's repos dir
// (p its plan, err its refusal), saying why not; then the image's agents
// are asked (ImageAgents) before the agents step.
func (m *WorkspacePicker) reposChecked(p *workspace.Plan, err error) tea.Cmd {
	if err != nil {
		m.setStatus(firstLine(err.Error()), true)
		return nil
	}
	m.newRepos, m.reposShown = p.ReposDir, m.abbrev(p.ReposDir)
	if n := len(p.ReposFound); n > 0 {
		m.reposShown += fmt.Sprintf(" (%d git repo(s): %s)", n, strings.Join(p.ReposFound, ", "))
	}
	m.image, m.sharedImage = sandbox.DefaultImage, true
	if sb := p.Config.Sandbox; sb != nil && sb.Image != "" && sb.Image != sandbox.DefaultImage {
		m.image, m.sharedImage = sb.Image, false
	}
	m.imageAgents, m.customImage = nil, false
	m.reposInput.Blur()
	m.setStatus("", false)
	if m.s.HostOnly || m.s.ImageAgents == nil {
		m.askAgents()
		return nil
	}
	m.mode = wsProbe
	ask, ctx, name, tag := m.s.ImageAgents, m.ctx, m.newName, m.image
	return func() tea.Msg {
		info, err := ask(ctx, tag)
		return wsImageMsg{name: name, info: info, err: err}
	}
}

// imageText names the new workspace's task image for a sentence.
func (m *WorkspacePicker) imageText() string {
	if m.sharedImage {
		return "its own task image " + workspace.NewImage(m.newName) + " (once built; until then the shared " + m.image + ")"
	}
	return "its task image " + m.image + " ([sandbox] image)"
}

// agentLabels are the products of a list of agents: "Claude Code and
// Antigravity".
func agentLabels(names []harness.Name) string {
	s := make([]string, len(names))
	for i, n := range names {
		s[i] = harness.Product(n)
	}
	return strings.Join(s, " and ")
}

// askAgents shows the agents step: which agents the task image gets
// (preselecting those it has), or with the sandbox off which agents the
// user will run.
func (m *WorkspacePicker) askAgents() {
	m.mode = wsAgents
	intro := []string{"Repos dir: " + m.reposShown + "."}
	sel := string(harness.Claude)
	if m.s.HostOnly {
		intro = append(intro, "Which agents will you use? Install them on this machine: with the sandbox off ($ATL_SANDBOX=off) sessions run the agent CLIs on PATH.")
	} else {
		intro = append(intro, "Which agent CLIs should "+m.imageText()+" have? Task sessions run in containers made from it; H in the workspace (the Harnesses screen) changes them.")
		if len(m.imageAgents) > 0 {
			sel = app.HarnessList(m.imageAgents)
			now := "It has " + agentLabels(m.imageAgents) + " now."
			if m.sharedImage {
				now = "The shared " + m.image + " has " + agentLabels(m.imageAgents) + " now."
			}
			intro = append(intro, now)
		}
		if m.customImage {
			intro = append(intro, "It is a custom image: atl doesn't build it (no build is offered); the choice is recorded for the workspace.")
		}
	}
	m.choice = newChoice("New workspace "+m.newName+": agents", intro, agentChoices, sel)
}

// chosenAgents is the agents chosen in the agents step.
func (m *WorkspacePicker) chosenAgents() []harness.Name {
	var out []harness.Name
	for _, a := range strings.Split(m.newAgents, ",") {
		if a != "" {
			out = append(out, harness.Name(a))
		}
	}
	return out
}

// buildList is the agents y builds the new workspace's task image with:
// those chosen (written as its tables: the build installs only those).
func (m *WorkspacePicker) buildList() string {
	return app.HarnessList(m.chosenAgents())
}

// stepKey handles a key in the new workspace's agents or default agent
// step.
func (m *WorkspacePicker) stepKey(key string) tea.Cmd {
	c := m.choice
	if c == nil {
		m.cancelNew()
		return nil
	}
	switch c.update(key) {
	case pickContinue:
		return nil
	case pickCancel:
		m.cancelNew()
		return nil
	}
	if m.mode == wsAgents {
		m.newAgents, m.newHarness = c.picked(), ""
		if strings.Contains(m.newAgents, ",") {
			m.mode = wsDefault
			m.choice = newChoice("New workspace "+m.newName+": default harness", []string{
				"Which harness should new sessions preselect? Each new session asks which, the default preselected. Saved as harness in its atelier.toml; H in the workspace (the Harnesses screen) changes it.",
			}, harnessChoices, "")
			return nil
		}
		// One agent: sessions run it, no default needed.
	} else {
		m.newHarness = c.picked()
	}
	return m.finishNew()
}

// finishNew plans the new workspace with its steps' answers (the agents
// recorded for it) and creates it (or asks before adopting the
// directory). A refusal goes back to the repos dir, the setting it may
// need (a box's workspace): see prepared.
func (m *WorkspacePicker) finishNew() tea.Cmd {
	cfg := workspace.Config{Repos: m.newRepos, Harness: m.newHarness}
	return m.prepare(prepFinish, "planning workspace "+m.newName+"…", m.newName, cfg, m.chosenAgents())
}

// buildKey handles the question that follows creating a workspace: y or
// enter builds its task image here, on the terminal, then opens it (a
// failure stays here, saying why); n opens it at once; esc stays in the
// selector.
func (m *WorkspacePicker) buildKey(key string) tea.Cmd {
	p := m.created
	if p == nil {
		m.mode = wsNormal
		return nil
	}
	switch key {
	case "y", "Y", "enter":
		x, done := m.buildExec(p)
		return guardedExec(m.execing, x, done)
	case "n", "N":
		m.chosen = p.Name
		return tea.Quit
	case "esc", "q":
		m.mode, m.created = wsNormal, nil
		m.setStatus("workspace "+p.Name+" created — enter opens it (its setup checklist says what is left)", false)
	}
	return nil
}

// buildLines is the question after a workspace was created: what was
// written, then whether to build its task image now.
func (m *WorkspacePicker) buildLines(w, h int) []string {
	p := m.created
	out := []string{trunc(okStyle.Render("✓ ")+titleStyle.Render("Workspace "+clean(p.Name)+" created")+dimStyle.Render("  "+clean(m.abbrev(p.Dir))), w), ""}
	for _, s := range p.Settings {
		out = append(out, trunc("  • "+clean(s.String()), w))
	}
	if len(p.Settings) > 0 {
		out = append(out, "")
	}
	list := m.buildList()
	var agents []harness.Name
	for _, a := range strings.Split(list, ",") {
		agents = append(agents, harness.Name(a))
	}
	what := "Build " + m.imageText() + " with " + agentLabels(agents) + " now?"
	q := what + " It runs `atl -w " + p.Name + " image build --agents " + list +
		" --yes` here, on the terminal (it can take minutes), then opens the workspace."
	out = append(out, wrapText(q, w, w, markStyle)...)
	out = append(out, "", trunc(keyStyle.Render("y/enter")+descStyle.Render(" build, then open   ")+keyStyle.Render("n")+
		descStyle.Render(" open without it   ")+keyStyle.Render("esc")+descStyle.Render(" stay here"), w))
	if len(out) > h {
		out = out[len(out)-max(h, 0):]
	}
	return out
}

// checkNew returns why name cannot be a new workspace, nil if it can (a
// directory without atelier.toml is adopted).
func (m *WorkspacePicker) checkNew(name string) error {
	if name == "" {
		return errors.New("type the new workspace's name")
	}
	if err := workspace.CheckName(name); err != nil {
		return err
	}
	if r := m.row(name); r != nil && r.Workspace {
		return fmt.Errorf("workspace %s already exists", name)
	}
	return nil
}

func (m *WorkspacePicker) row(name string) *workspace.Entry {
	for i := range m.rows {
		if m.rows[i].Name == name {
			return &m.rows[i]
		}
	}
	return nil
}

func (m *WorkspacePicker) applyFilter(f string) {
	m.filter = f
	m.rebuild()
}

// rebuild recomputes the visible rows and keeps the selection on selName
// when it is visible, else the first row.
func (m *WorkspacePicker) rebuild() {
	f := strings.ToLower(strings.TrimSpace(m.filter))
	m.vis = m.vis[:0]
	for i, r := range m.rows {
		if f == "" || strings.Contains(r.Name, f) {
			m.vis = append(m.vis, i)
		}
	}
	m.sel = 0
	for i, ri := range m.vis {
		if m.rows[ri].Name == m.selName {
			m.sel = i
		}
	}
	if r := m.selected(); r != nil {
		m.selName = r.Name
	}
	m.clampOffset()
}

func (m *WorkspacePicker) selected() *workspace.Entry {
	if m.sel < 0 || m.sel >= len(m.vis) {
		return nil
	}
	return &m.rows[m.vis[m.sel]]
}

func (m *WorkspacePicker) move(delta int) {
	if len(m.vis) == 0 {
		return
	}
	m.sel += delta
	if m.sel < 0 {
		m.sel = 0
	}
	if m.sel >= len(m.vis) {
		m.sel = len(m.vis) - 1
	}
	m.selName = m.selected().Name
	m.clampOffset()
}

func (m *WorkspacePicker) clampOffset() {
	m.offset = scrollOffset(m.sel, m.offset, len(m.vis), m.listHeight())
}

// --- view ---

// abbrev shows p with the home directory as "~".
func (m *WorkspacePicker) abbrev(p string) string {
	h := m.s.Home
	if h == "" || h == "/" {
		return p
	}
	if p == h {
		return "~"
	}
	if rest, ok := strings.CutPrefix(p, h+"/"); ok {
		return "~/" + rest
	}
	return p
}

// boxed reports whether the list is drawn in a box (room enough).
func (m *WorkspacePicker) boxed() bool { return m.width >= 24 && m.height >= 8 }

// listHeight is the number of rows the list shows: the screen less the
// top bar, the box (or a blank line), the status and the help lines.
func (m *WorkspacePicker) listHeight() int {
	used := 4
	if m.boxed() {
		used = 5
	}
	if h := m.height - used; h > 0 {
		return h
	}
	return 0
}

// render draws the screen.
func (m *WorkspacePicker) render() string {
	w, h := m.width, m.height
	if w <= 0 || h <= 0 {
		return ""
	}
	head := brandStyle.Render(" atelier ") + " " + titleStyle.Render("workspaces") + dimStyle.Render("  "+clean(m.abbrev(m.s.Root)))
	lines := []string{trunc(head, w)}
	var body []string
	title := "Workspaces"
	iw := w // the list's width: inside the box, or the whole screen
	if m.boxed() {
		iw = w - 4
	}
	switch {
	case m.mode == wsAdopt && m.adopt != nil:
		title = "Adopt"
		body = m.adoptLines(iw, m.listHeight())
	case (m.mode == wsAgents || m.mode == wsDefault) && m.choice != nil:
		title = m.choice.title
		body = m.choice.lines(iw, m.listHeight())
	case m.mode == wsBuild && m.created != nil:
		title = "New workspace"
		body = m.buildLines(iw, m.listHeight())
	case m.mode == wsProbe:
		title = "New workspace " + m.newName
		body = wrapText("Asking the task image "+m.image+" which agent CLIs it has…", iw, iw, dimStyle)
		if len(body) > m.listHeight() {
			body = body[:m.listHeight()]
		}
	case (m.mode == wsNew || m.mode == wsRepos) && m.statusErr && m.status != "":
		// The new workspace refused: the whole reason, above the list
		// (the help line has room for its start only).
		body = append(wrapText("✗ "+clean(m.status), iw, iw, errStyle), "")
		body = append(body, m.listLines(iw, max(m.listHeight()-len(body), 0))...)
	default:
		body = m.listLines(iw, m.listHeight())
	}
	if m.boxed() {
		right := ""
		if m.loaded && m.loadErr == "" && title == "Workspaces" {
			right = labelStyle.Render(fmt.Sprintf("%d", len(m.vis)))
			if m.filter != "" {
				right = dimStyle.Render("/"+clean(m.filter)) + " " + labelStyle.Render(fmt.Sprintf("%d/%d", len(m.vis), len(m.rows)))
			}
		}
		lines = append(lines, panel(title, right, body, w, m.listHeight()+2, true)...)
	} else {
		lines = append(lines, "")
		for _, l := range body {
			lines = append(lines, trunc(l, w))
		}
	}
	for len(lines) < h-2 {
		lines = append(lines, "")
	}
	lines = append(lines, m.statusLine(w), m.helpLine(w))
	if len(lines) > h {
		lines = lines[len(lines)-h:]
	}
	return strings.Join(lines, "\n")
}

func (m *WorkspacePicker) listLines(w, h int) []string {
	if h <= 0 {
		return nil
	}
	var msg string
	switch {
	case m.loadErr != "":
		return []string{errStyle.Render(trunc("✗ cannot list the workspaces in "+clean(m.s.Root)+": "+m.loadErr, w))}
	case !m.loaded:
		msg = "loading…"
	case len(m.rows) == 0:
		out := wrapText("no workspaces in "+clean(m.abbrev(m.s.Root))+" yet — press n to create one.", w, w, titleStyle)
		out = append(out, "")
		intro := "A workspace holds your tasks, the repos they work on and its settings. n asks its name, " +
			"its repos dir, the agents of its task image (Claude Code, Antigravity or both) and its default harness, " +
			"then offers to build that image."
		if m.s.HostOnly {
			intro = "A workspace holds your tasks, the repos they work on and its settings. n asks its name, " +
				"its repos dir, the agents you will use (Claude Code, Antigravity or both: on this machine, the sandbox is off) and its default harness."
		}
		out = append(out, wrapText(intro, w, w, dimStyle)...)
		return append(out, "", trunc(keyStyle.Render("n")+descStyle.Render(" new workspace"), w))
	case len(m.vis) == 0:
		msg = "no workspaces match /" + clean(m.filter)
	}
	if msg != "" {
		return []string{dimStyle.Render(trunc(msg, w))}
	}
	nameW := 0
	for _, r := range m.rows {
		nameW = max(nameW, ansi.StringWidth(clean(r.Name)))
	}
	end := min(m.offset+h, len(m.vis))
	var out []string
	for i := m.offset; i < end; i++ {
		out = append(out, m.rowLine(m.rows[m.vis[i]], i == m.sel, w, nameW))
	}
	return out
}

// rowLine renders a row: the name and the path, dimmed; a directory
// without atelier.toml dimmed altogether and marked not adopted; the
// selected one highlighted across the width.
func (m *WorkspacePicker) rowLine(r workspace.Entry, sel bool, w, nameW int) string {
	name := lipgloss.NewStyle().Bold(true)
	if !r.Workspace {
		name = dimStyle
	}
	segs := []seg{{padRight(clean(r.Name), nameW), name}, {"  " + clean(m.abbrev(r.Dir)), dimStyle}}
	if !r.Workspace {
		segs = append(segs, seg{"  not adopted", warnStyle.Bold(false)})
	}
	return rowText(sel, w, segs...)
}

// adoptLines is the adopt confirmation: what adopting the directory
// writes (each setting and where it came from) and what it skipped, at
// most h lines.
func (m *WorkspacePicker) adoptLines(w, h int) []string {
	if h <= 0 {
		return nil
	}
	p := m.adopt
	out := []string{
		trunc(markStyle.Render("Adopt "+clean(m.abbrev(p.Dir))+" as workspace "+clean(p.Name)+"?"), w),
		dimStyle.Render(trunc("It writes "+workspace.File+" (keeping what is there) with:", w)),
		"",
	}
	item := func(s string, st lipgloss.Style) {
		wrapped := strings.Split(ansi.Wrap(clean(s), max(w-4, 1), ""), "\n")
		for i, l := range wrapped {
			ind := "    "
			if i == 0 {
				ind = "  • "
			}
			out = append(out, st.Render(trunc(ind+l, w)))
		}
	}
	if len(p.Settings) == 0 {
		item("no settings: every one at its default", dimStyle)
	}
	for _, s := range p.Settings {
		item(s.String(), lipgloss.NewStyle())
	}
	for _, s := range p.Skipped {
		item("skipped "+s, dimStyle)
	}
	for _, s := range p.Warnings {
		item("warning: "+s, errStyle)
	}
	for _, s := range p.Notes {
		item("note: "+s, markStyle)
	}
	if len(out) > h {
		out = out[:h]
	}
	return out
}

func (m *WorkspacePicker) statusLine(w int) string {
	switch m.mode {
	case wsFilter:
		return trunc(m.filterInput.View(), w)
	case wsNew:
		return trunc(m.nameInput.View(), w)
	case wsRepos:
		return trunc(m.reposInput.View(), w)
	case wsAdopt:
		if !m.creating {
			return trunc(markStyle.Render("? Adopt it? y/n"), w)
		}
	}
	switch {
	case m.preparing != "":
		return trunc(keyStyle.Render("working… ")+clean(m.preparing), w)
	case m.creating:
		return trunc(keyStyle.Render("working… ")+"creating the workspace", w)
	case m.status != "" && m.statusErr:
		return trunc(errStyle.Render("✗ "+clean(m.status)), w)
	case m.status != "":
		return trunc(okStyle.Render("✓ ")+clean(m.status), w)
	case m.loading && m.loaded:
		return trunc(dimStyle.Render("refreshing…"), w)
	case m.filter != "":
		return trunc(dimStyle.Render("filter: /"+clean(m.filter)+"  (esc clears)"), w)
	}
	return ""
}

func (m *WorkspacePicker) helpLine(w int) string {
	if m.preparing != "" {
		items := []helpItem{{"esc", "cancel"}}
		if m.mode == wsNew || m.mode == wsRepos {
			// The status line is the input: what is checked, here.
			items = append([]helpItem{{"", "working… " + clean(m.preparing)}}, items...)
		}
		return helpStyled(items, w)
	}
	var items []helpItem
	switch m.mode {
	case wsFilter:
		items = []helpItem{{"", "type to filter"}, {"enter", "apply"}, {"esc", "clear"}, {"↑/↓", "move"}}
	case wsRepos:
		if m.statusErr && m.status != "" {
			return errStyle.Render(trunc("✗ "+clean(m.status), w))
		}
		items = []helpItem{{"", "step 2 of 4, workspace " + clean(m.newName) + ":"}, {"enter", "next: its agents"}, {"esc", "cancel"}}
	case wsAgents, wsDefault:
		step := "step 3 of 4"
		if m.mode == wsDefault {
			step = "step 4 of 4"
		}
		items = []helpItem{{"", step + ":"}, {"↑/↓", "move"}, {"enter", "choose"}, {"esc", "cancel"}}
	case wsProbe:
		items = []helpItem{{"", "step 3 of 4: asking the task image…"}, {"esc", "cancel"}}
	case wsBuild:
		items = []helpItem{{"y/enter", "build its task image, then open it"}, {"n", "open it"}, {"esc", "stay here"}}
	case wsNew:
		if m.statusErr && m.status != "" {
			return errStyle.Render(trunc("✗ "+clean(m.status), w))
		}
		name := strings.TrimSpace(m.nameInput.Value())
		items = []helpItem{{"", "step 1 of 4:"}, {"enter", "next: its repos dir"}, {"esc", "cancel"}}
		if name != "" {
			if err := m.checkNew(name); err != nil {
				return errStyle.Render(trunc("✗ "+clean(err.Error()), w))
			}
			if r := m.row(name); r != nil && !r.Workspace {
				items = []helpItem{{"", clean(m.abbrev(r.Dir)) + " exists without " + workspace.File + ": it is adopted (asked at the end)"},
					{"enter", "next: its repos dir"}, {"esc", "cancel"}}
			}
		}
	case wsAdopt:
		items = []helpItem{{"y", "adopt (as `atl workspace new " + clean(m.adopt.Name) + "` does)"}, {"n/esc", "cancel"}}
	default:
		items = []helpItem{{"↑/↓", "move"}, {"enter", "open"}, {"n", "new workspace"}, {"/", "filter"}, {"r", "refresh"}, {"q", "quit"}}
	}
	return helpStyled(items, w)
}
