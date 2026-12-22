package tui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sort"
	"strings"
	"time"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"github.com/andreujuanc/atelier/internal/app"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/resource"
	"github.com/andreujuanc/atelier/internal/textutil"
)

// Refresh intervals.
const (
	listEvery    = time.Second
	detailEvery  = 3 * time.Second
	recoverEvery = 5 * time.Second
	dirtyEvery   = 5 * time.Second // after the previous check finished
	dirtyTimeout = 30 * time.Second
	selDebounce  = 150 * time.Millisecond
	spinEvery    = 100 * time.Millisecond
)

type mode int

const (
	modeNormal mode = iota
	modeFilter
	modeForm
	modeConfirm
	modePicker
	modeNotes // the in-place notes editor (m) has the keyboard
	modeSessions
	modeRename
	// modeNotesLoading: m was pressed and the notes text is loading; keys
	// are swallowed (esc cancels) until it arrives or fails.
	modeNotesLoading
	// modeHelp: the key reference (?) is open; any key closes it.
	modeHelp
	// modeRestart: an `a` run waits for what runs in the task before it
	// restarts its sessions (restartState).
	modeRestart
	// modeLearnings: the learnings view (L) has the keyboard (Model.learn).
	modeLearnings
	// modeLearnEdit: a learning's text is being edited in the view.
	modeLearnEdit
	// modeAsk: a yes/no question (Model.ask), e.g. before atl learn runs.
	modeAsk
	// modeHarness: a new session needs its agent harness chosen
	// (Model.harnPick).
	modeHarness
	// modeSetup: the setup view (g) is open.
	modeSetup
	// modeRepos: the repos prompt (R) changes the repos dir (Model.reposAsk).
	modeRepos
	// modeHarnesses: the Harnesses screen (H) is open (Model.harnesses).
	modeHarnesses
	// modeHarnessConfig: the Harnesses screen's settings form (c) is open
	// (Model.harnConfig).
	modeHarnessConfig
	// modeResources: the monitor view (M) has the keyboard (Model.res).
	modeResources
)

// confirmState is the dialog that asks before something is stopped or
// deleted: a status change that asks first (plan), or, with rm set, a
// removal of repos the `a` picker marked that deletes a worktree
// (rmrepo.go), or, with res set, an action of the monitor view (an
// object's removal, a prune, a suspend, a free: monitor.go). enter
// confirms, once its box (tick) is ticked when it has one, with force
// exactly when the dialog says what work it deletes. A plan may instead
// name an optional box (option): ticking it plans again (resAsk.replan),
// unticking it puts the first plan back, and enter goes on either way.
type confirmState struct {
	id     int64
	slug   string
	plan   *app.StatusPlan
	rm     *rmReq
	res    *resAsk
	ticked bool // its box (tick), or its optional box as asked (option)
	// unticked: enter was pressed with the box unticked (shows a hint).
	unticked bool
	// replanning: the optional box changed and the plan is being made
	// again; enter waits for it (waiting: it was pressed meanwhile, which
	// shows a hint). optErr is why the plan could not be made again (the
	// box went back as it was).
	replanning, waiting bool
	optErr              string
	// late: another key was pressed between asking for the dialog and its
	// opening (Model.keys), so an enter may be meant for something else: the
	// first one only says so (held), the next confirms.
	late, held bool
	// scroll is the first line of the text shown when it does not fit
	// (lines).
	scroll int
}

// optionPlan is a plan that names an optional box (app.ReleasePlan.Option:
// whether a free removes the volumes too); "" for none.
type optionPlan interface {
	Option() string
}

// option is the label of c's optional box, "" when it has none: its plan
// names one, it can be planned again (resAsk.replan), and it has no box
// that must be ticked (tick).
func (c *confirmState) option() string {
	if c.res == nil || c.res.replan == nil || c.tick() != "" {
		return ""
	}
	if p, ok := c.asked().(optionPlan); ok {
		return p.Option()
	}
	return ""
}

// confirmPlan is what the confirm dialog shows and asks to confirm:
// app.StatusPlan, app.RemovePlan, app.ResourcePlan, app.PrunePlan.
type confirmPlan interface {
	Question() string
	Lines() []string
	RepoLines() []string
	NeedsForce() bool
}

// asked is the plan c asks to confirm.
func (c *confirmState) asked() confirmPlan {
	switch {
	case c.rm != nil:
		return c.rm.plan
	case c.res != nil:
		return c.res.plan
	}
	return c.plan
}

// tick is the label of c's box, "" when it has none: it has one when
// confirming deletes work (uncommitted changes, unpushed commits).
func (c *confirmState) tick() string {
	if c.asked().NeedsForce() {
		return "Delete these changes"
	}
	return ""
}

// statusChange is a task's last status change, to status to, or, with
// level set, its last release (app.Release) at that level, as its panel
// shows it (changeLines): the steps and warnings it told (app.WithOut)
// while it ran, then how it ended. A plan that failed ended at once.
type statusChange struct {
	to    model.Status
	level app.ReleaseLevel
	lines []string
	done  bool
	err   error
}

// Messages.
type (
	listTickMsg    struct{}
	recoverTickMsg struct{}
	dirtyTickMsg   struct{}
	selTickMsg     struct{ seq int }
	spinTickMsg    struct{}

	listMsg struct {
		tasks []app.TaskView
		err   error
	}
	detailMsg struct {
		seq  int
		id   int64
		view *app.TaskView
		err  error
		// peek: view is a Peek's, without the repos' state.
		peek bool
	}
	recoverMsg struct {
		n   int
		err error
	}
	// lockMsg ends the worktree lock pass (LockWorktrees).
	lockMsg struct {
		err error
	}
	dirtyMsg struct {
		dirty map[int64]bool
		err   error
	}
	projectsMsg struct {
		names []string
		err   error
	}
	// opMsg ends an async operation on a task.
	opMsg struct {
		id   int64
		slug string
		op   string
		text string
		err  error
	}
	// planMsg ends the plan of a status change (PlanStatus).
	planMsg struct {
		id   int64
		slug string
		to   model.Status
		keys int // Model.keys as it was asked
		plan *app.StatusPlan
		err  error
	}
	// changeLineMsg is a step or warning a status change of task id told.
	changeLineMsg struct {
		id   int64
		line string
	}
	newTaskMsg struct {
		task *model.Task
		err  error
	}
	// openMsg ends an open step: cmd attaches; choices (cmd nil) are the
	// sessions to pick from (OpenOrChoose).
	openMsg struct {
		id      int64
		slug    string
		cmd     *exec.Cmd
		choices []app.SessionChoice
		err     error
		// action is the call that ran, retried with a harness if err
		// asks to choose one.
		action harnessAction
	}
	assistantMsg struct {
		cmd *exec.Cmd
		err error
	}
	execDoneMsg struct {
		op, slug string
		stderr   *bytes.Buffer
		err      error
	}
	warnMsg string

	reposMsg struct {
		names []string
		err   error
	}
	projectReposMsg struct {
		name  string
		repos []app.RepoArg
		err   error
	}
	// notesLoadedMsg ends a GetNotes for `m` (open the editor) or, with
	// reload, for ctrl+r in the editor.
	notesLoadedMsg struct {
		id     int64
		slug   string
		text   string
		reload bool
		err    error
	}
	// notesSavedMsg ends a ctrl+s save of sent (saved: as stored).
	notesSavedMsg struct {
		id          int64
		slug        string
		sent, saved string
		err         error
	}
)

// Model is the TUI state. All backend calls run as tea.Cmds.
type Model struct {
	be  Backend
	ctx context.Context
	now func() time.Time
	// after schedules msg after d (tea.Tick); tests replace it.
	after func(d time.Duration, msg tea.Msg) tea.Cmd
	// dirtyTimeout bounds one DirtyTasks call (a hung git must not leave
	// dirtying set forever); tests shorten it.
	dirtyTimeout time.Duration
	// diffCmd returns the command that shows a task's diff (paged).
	diffCmd func(slug string) *exec.Cmd
	// learnCmd returns the command that runs atl learn (l).
	learnCmd func() *exec.Cmd
	// execing marks the children run on the terminal (signalGuard);
	// nil: not watched.
	execing *execState
	// sendOut queues msg for the program behind the App.Out lines written
	// so far, line its text (orderedSend): the lines of a status change
	// (changeLineMsg) reach its panel as it runs. flushOut, if set, returns
	// once every App.Out line written and msg queued so far has been
	// delivered to the program (App.Out lines as warnMsg): an op's result
	// message sent after it is then handled after the op's output lines
	// (afterOut).
	sendOut  func(msg tea.Msg, line string)
	flushOut func()

	width, height int

	tasks  []app.TaskView
	loaded bool
	rows   []row
	selIdx int
	selID  int64
	offset int // first visible list row
	selSeq int
	// selPending: a debounced detail fetch for a new selection is scheduled.
	selPending bool
	// stickyID is the task selected before a filter hid it; it is selected
	// again once visible (e.g. when the filter is cleared).
	stickyID int64

	detail    *app.TaskView
	detailAt  time.Time
	notesWrap notesWrap // the detail's notes, wrapped (wrappedNotes)
	// detailRepos: the next detail read checks the repos again (Get, not
	// Peek): a dirty check finished since the last one. The periodic
	// detail read otherwise peeks, leaving the git work to the dirty
	// check's cadence.
	detailRepos bool
	// detailSeq numbers detail requests; detailInflight is the latest one
	// still outstanding (0: none); detailApplied the latest one shown.
	detailSeq      int
	detailInflight int
	detailApplied  int
	// detailErr and listErr are the last detail and list read errors,
	// each shown once while it persists (every list tick retries).
	detailErr string
	listErr   string

	listing bool
	// relist: the list in flight was asked for before a change (reload);
	// its result is dropped for a fresh one.
	relist     bool
	recovering bool
	recoverErr string

	// dirty is the last DirtyTasks result (open task id → uncommitted
	// changes in a rw worktree), kept between refreshes; dirtying: a
	// DirtyTasks call is in flight.
	dirty    map[int64]bool
	dirtying bool
	dirtyErr string

	mode        mode
	filter      string
	filterInput textinput.Model
	form        *newForm
	lastForm    *newForm // kept after a failed create, to retry
	confirm     *confirmState
	// restart is the dialog of an `a` run that waits to restart the task's
	// sessions (modeRestart); restartSeq numbers its ticks.
	restart    *restartState
	restartSeq int
	picker     *picker
	// pickTask is the task the open picker adds repos to (`a`); nil: the
	// picker belongs to the new-task form.
	pickTask *app.TaskView
	repos    []string // last AvailableRepos result
	// sessPick is the session picker Enter opened (modeSessions).
	sessPick *sessionPicker
	// harnPick is the agent harness picker (modeHarness).
	harnPick *harnessPicker
	// saveHarness makes name the default harness of the workspace
	// (atelier.toml; "" removes it), for the Harnesses screen; nil: no
	// workspace is active. syncDefault takes the default atelier.toml has
	// now (an atl harness add the screen ran may have set it) for this
	// atl's next new sessions; nil: none to take.
	saveHarness func(name string) error
	syncDefault func() error
	// harnesses is the Harnesses screen (H; modeHarnesses), kept closed
	// with its last report; harnessRun is the atl command it last ran on
	// the terminal.
	harnesses  *harnessesScreen
	harnessRun string
	// harnConfig is the Harnesses screen's settings form (c;
	// modeHarnessConfig).
	harnConfig *harnessConfigForm
	// R, the repos prompt (reposAsk, back to reposBack): validateRepos
	// checks a typed path (workspace.ValidateReposDir), saveRepos saves it
	// in reposFile (the workspace's atelier.toml), both nil without a
	// workspace; reposEnv: the user's $ATL_REPOS overrides it; home is
	// shown as "~". reposChanged: one was saved, atl restarts on it
	// (restartDue).
	validateRepos func(path string) (string, []string, error)
	saveRepos     func(abs string) error
	reposFile     string
	reposEnv      bool
	home          string
	reposAsk      *reposAsk
	reposBack     mode
	reposChanged  bool
	// notes is the in-place notes editor (`m`), bound to the task it was
	// opened on; nil when not editing.
	notes *notesEditor
	// notesLoad is the task whose notes are loading (modeNotesLoading).
	notesLoad *notesLoad
	// renameInput is the `t` title being edited for task renameID/renameSlug.
	renameInput textinput.Model
	renameID    int64
	renameSlug  string
	renameOrig  string // the task's title, cleaned for the input
	// renameFill is the input's value right after prefilling: renameOrig
	// cut to the input's CharLimit (a legacy title may be longer).
	renameFill string
	// pending holds confirm dialogs (a plan's, or a removal's refused for
	// uncommitted changes) that arrived outside normal mode; they are shown
	// once back in normal mode.
	pending []*confirmState
	// keys counts the keys pressed but enter: a dialog that opens once its
	// plan is made compares it with what it was when asked (showConfirm).
	keys int
	// changes holds each task's last status change or release
	// (statusChange), by id.
	changes map[int64]*statusChange

	// inv is the last inventory of the workspace's resources the scan
	// chain read (resources.go), nil until the first scan ends; invErr is
	// the last error a scan reported on the status line, until one has
	// none. scanning: a scan is in flight, started at scanStart; lastStart:
	// when the last scan that ended started; rescan: scan again as soon as
	// it ends; scanSeq numbers the chain's links (a tick armed by an older
	// one is dropped).
	inv                  *resource.Inventory
	invErr               string
	scanning, rescan     bool
	scanStart, lastStart time.Time
	scanSeq              int
	// scanEnd is when the last scan ended (the monitor view, opening,
	// brings the next one within scanEveryOpen of it).
	scanEnd time.Time
	// measuring: a disk pass (resource.PartDisk) is in flight, started at
	// measureAt (the last one's start once it ended).
	measuring bool
	measureAt time.Time

	// res is the monitor view (M), nil while closed; resBusy: an action
	// on the resources in flight, or its plan ("remove volume x",
	// "prune"), one at a time.
	res     *resView
	resBusy string

	busy     map[int64]string // task id → op in progress
	creating bool
	// assisting: an Assistant call is in flight (A pressed, not yet attached).
	assisting bool
	projects  []string

	status    string
	statusErr bool
	// statusFromOut: the status is an App.Out line (warnMsg), which a later
	// line may replace; other error statuses are kept until the next action.
	statusFromOut bool
	// statusOK: the status reports an operation that worked (drawn with ✓).
	statusOK bool

	// quitRequested: quit once no operation is in flight. forceQuit: the
	// user forced the quit with operations still running.
	quitRequested bool
	forceQuit     bool
	// switching: the pending (or done) quit is to the workspace selector
	// (w), not out of atl.
	switching bool

	// workspace is the name of the workspace the TUI runs in ("" unknown),
	// shown in the top bar (headerLine).
	workspace string

	// spinFrame is the busy spinner's frame; spinning: its tick is armed.
	spinFrame int
	spinning  bool

	// updater finds and installs atl releases (nil: no checks, e.g. a
	// local build). available is a newer release the top bar offers (U);
	// updating: U's install runs; updated: the version installed, which
	// the TUI restarts on (restartDue); restarting: it quit to do so.
	updater    Updater
	available  string
	updating   bool
	updated    string
	restarting bool

	// learn is the learnings view (L), nil while closed; learnBusy: a
	// change of a learning in flight ("accept learning 3").
	learn     *learnView
	learnBusy string
	// ask is the open yes/no question (modeAsk).
	ask *askState
	// proposed is how many learnings wait for review (the top bar's
	// hint); counting: a count is in flight.
	proposed int
	counting bool

	// setup is the last SetupStatus (nil until the first arrives);
	// setupChecking: one is in flight; setupAgain: ask again once it
	// ends (asked for after a change). See setup.go.
	setup         *app.SetupStatus
	setupChecking bool
	setupAgain    bool
	// setupStale are the items (IDs) a change made since setup was asked
	// may have fixed (on the Harnesses screen): shown as being checked
	// until a new SetupStatus arrives.
	setupStale map[string]bool
	// imageOffered: the first setup result was looked at (or H pressed)
	// for offering to build the task image, which happens at most once
	// per run (a workspace switch starts a new one), as that result
	// arrives (offerImage).
	imageOffered bool
	// atlCmd returns the command that runs atl with args (the Harnesses
	// screen's atl harness add, rm, login, atl image build, atl restart).
	atlCmd func(args ...string) *exec.Cmd
}

// Forced reports whether the user forced the quit (second ctrl+c) while
// operations were still running.
func (m *Model) Forced() bool { return m.forceQuit }

// SwitchRequested reports whether the TUI quit to switch workspaces (w)
// rather than to leave atl. A forced quit is never a switch.
func (m *Model) SwitchRequested() bool { return m.switching && !m.forceQuit }

// New returns a Model over be.
func New(ctx context.Context, be Backend) *Model {
	fi := textinput.New()
	fi.Prompt = "/"
	fi.Placeholder = "filter"
	styleInput(&fi)
	ri := textinput.New()
	ri.Prompt = "title> "
	ri.Placeholder = "the task's new title (enter saves, esc cancels)"
	styleInput(&ri)
	ri.CharLimit = model.MaxTitleLen
	return &Model{
		be:  be,
		ctx: ctx,
		now: time.Now,
		after: func(d time.Duration, msg tea.Msg) tea.Cmd {
			return tea.Tick(d, func(time.Time) tea.Msg { return msg })
		},
		diffCmd:      func(slug string) *exec.Cmd { return exec.Command("atl", "diff", slug) },
		learnCmd:     func() *exec.Cmd { return exec.Command("atl", "learn") },
		atlCmd:       func(args ...string) *exec.Cmd { return exec.Command("atl", args...) },
		filterInput:  fi,
		renameInput:  ri,
		busy:         map[int64]string{},
		changes:      map[int64]*statusChange{},
		dirtyTimeout: dirtyTimeout,
		width:        80,
		height:       24,
	}
}

// Init loads tasks, projects and runs Recover and the worktree lock pass,
// and starts the tickers. The dirty check and the resource scan are
// single chains: each result arms the next tick.
func (m *Model) Init() tea.Cmd {
	m.listing, m.recovering, m.dirtying = true, true, true
	return tea.Batch(m.listCmd(), m.recoverCmd(), m.lockCmd(), m.projectsCmd(), m.dirtyCmd(), m.startScan(),
		m.after(listEvery, listTickMsg{}), m.after(recoverEvery, recoverTickMsg{}),
		m.updateCheckCmd(), m.countCmd(), m.setupCmd(), m.after(setupEvery, setupTickMsg{}),
		tea.RequestBackgroundColor)
}

// --- commands ---

func (m *Model) listCmd() tea.Cmd {
	be, ctx := m.be, m.ctx
	return func() tea.Msg {
		ts, err := be.List(ctx)
		return listMsg{ts, err}
	}
}

func (m *Model) recoverCmd() tea.Cmd {
	be, ctx := m.be, m.ctx
	return func() tea.Msg {
		n, err := be.Recover(ctx)
		return recoverMsg{n, err}
	}
}

func (m *Model) lockCmd() tea.Cmd {
	be, ctx := m.be, m.ctx
	return func() tea.Msg { return lockMsg{be.LockWorktrees(ctx)} }
}

func (m *Model) dirtyCmd() tea.Cmd {
	be, ctx, timeout := m.be, m.ctx, m.dirtyTimeout
	return func() tea.Msg {
		tctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		d, err := be.DirtyTasks(tctx)
		if err != nil && errors.Is(tctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			err = fmt.Errorf("timed out after %s", timeout)
		}
		return dirtyMsg{d, err}
	}
}

func (m *Model) projectsCmd() tea.Cmd {
	be := m.be
	return func() tea.Msg {
		names, err := be.ProjectNames()
		return projectsMsg{names, err}
	}
}

func (m *Model) reposCmd() tea.Cmd {
	be, ctx := m.be, m.ctx
	return func() tea.Msg {
		names, err := be.AvailableRepos(ctx)
		return reposMsg{names, err}
	}
}

// syncProject preselects the form's project repos when the project field
// names a known project other than the one already applied (loading them
// asynchronously), and drops the preselection when the field is cleared.
func (m *Model) syncProject() tea.Cmd {
	f := m.form
	if f == nil {
		return nil
	}
	name := f.project()
	if name == f.preProject || (name != "" && (name == f.loadingProject || name == f.projErrFor)) {
		return nil
	}
	if name == "" {
		m.applyFormProject("", nil)
		return nil
	}
	known := false
	for _, p := range f.projects {
		known = known || p == name
	}
	if !known {
		return nil
	}
	f.loadingProject = name
	be := m.be
	return func() tea.Msg {
		repos, err := be.ProjectRepos(name)
		return projectReposMsg{name, repos, err}
	}
}

// applyFormProject preselects project name's repos in the form and, if the
// form's picker is open, in its selection too (confirming it replaces the
// form's repos).
func (m *Model) applyFormProject(name string, repos []app.RepoArg) {
	f := m.form
	oldFrom := f.fromProject
	f.applyProject(name, repos)
	if m.picker != nil && m.pickTask == nil {
		m.picker.sel = mergeProject(m.picker.sel, oldFrom, repos)
	}
}

// openPicker shows the repo picker (for the form if t is nil, else to add
// repos to t) and refreshes the available repos.
func (m *Model) openPicker(t *app.TaskView, title string, sel []app.RepoArg, locked map[string]model.Mode) tea.Cmd {
	m.picker = newPicker(title, sel, locked)
	if m.repos != nil {
		m.picker.available = m.repos // shown until the refresh arrives
		m.picker.initCursor()
	}
	m.pickTask = t
	m.mode = modePicker
	return m.reposCmd()
}

// detailCmd reads task id's details: with Get, which checks its rw
// worktrees, or with peek set with Peek, which reads the store only (the
// repos' state shown stays the last Get's, see detailLoaded).
func (m *Model) detailCmd(id int64, slug string, peek bool) tea.Cmd {
	be, ctx := m.be, m.ctx
	m.detailSeq++
	seq := m.detailSeq
	m.detailInflight = seq
	if !peek {
		m.detailRepos = false
	}
	return func() tea.Msg {
		get := be.Get
		if peek {
			get = be.Peek
		}
		v, err := get(ctx, slug)
		return detailMsg{seq: seq, id: id, view: v, err: err, peek: peek}
	}
}

// reload asks for a fresh list and the selected task's detail. A list in
// flight may predate what changed: its result is dropped and the list
// asked for again (see listMsg).
func (m *Model) reload() tea.Cmd {
	var cmds []tea.Cmd
	if m.listing {
		m.relist = true
	} else {
		m.listing = true
		cmds = append(cmds, m.listCmd())
	}
	if t := m.selected(); t != nil {
		cmds = append(cmds, m.detailCmd(t.Task.ID, t.Task.Slug, false))
	}
	return tea.Batch(cmds...)
}

// afterOut returns fn as a Cmd whose result is handled after every App.Out
// line written while fn ran (flushOut): a late progress line would replace
// the status the result sets. The flush waits for the program to take the
// lines, so it runs in the Cmd, never in Update.
func (m *Model) afterOut(fn func() tea.Msg) tea.Cmd {
	flush := m.flushOut
	return func() tea.Msg {
		msg := fn()
		if flush != nil {
			flush()
		}
		return msg
	}
}

// startOp marks task t busy with op and runs fn asynchronously; fn returns
// the status text.
func (m *Model) startOp(t *app.TaskView, op string, fn func(ctx context.Context) (string, error)) tea.Cmd {
	id, ctx := t.Task.ID, m.ctx
	m.busy[id] = op + " " + t.Task.Slug
	return m.afterOut(func() tea.Msg {
		text, err := fn(ctx)
		return opMsg{id: id, slug: t.Task.Slug, op: op, text: text, err: err}
	})
}

// --- selection ---

func (m *Model) selected() *app.TaskView {
	if m.selIdx >= 0 && m.selIdx < len(m.rows) && m.rows[m.selIdx].isTask() {
		return m.rows[m.selIdx].task
	}
	return nil
}

// rebuild recomputes rows and restores the selection by task ID, falling
// back to the task nearest the previous position. It reports whether the
// selected task changed.
func (m *Model) rebuild() bool {
	prev := m.selID
	m.rows = buildRows(m.tasks, m.filter)
	if m.stickyID != 0 {
		if m.rowOf(m.stickyID) >= 0 {
			m.selID, m.stickyID = m.stickyID, 0
		} else if m.filter == "" {
			m.stickyID = 0 // gone
		}
	}
	found := m.rowOf(m.selID)
	if found < 0 {
		if m.filter != "" && m.selID != 0 && m.stickyID == 0 {
			m.stickyID = m.selID
		}
		found = m.nearestTask(m.selIdx)
	}
	m.selIdx = found
	m.selID = 0
	if t := m.selected(); t != nil {
		m.selID = t.Task.ID
	}
	m.clampOffset()
	return m.selID != prev
}

// rowOf returns the row index of task id, or -1.
func (m *Model) rowOf(id int64) int {
	if id == 0 {
		return -1
	}
	for i, r := range m.rows {
		if r.isTask() && r.task.Task.ID == id {
			return i
		}
	}
	return -1
}

// nearestTask returns the task row nearest to i (looking down first), or -1.
func (m *Model) nearestTask(i int) int {
	if i >= len(m.rows) {
		i = len(m.rows) - 1
	}
	if i < 0 {
		i = 0
	}
	for d := 0; d < len(m.rows); d++ {
		if j := i + d; j < len(m.rows) && m.rows[j].isTask() {
			return j
		}
		if j := i - d; j >= 0 && j < len(m.rows) && m.rows[j].isTask() {
			return j
		}
	}
	return -1
}

// move moves the selection by delta task rows, skipping headers.
func (m *Model) move(delta int) tea.Cmd {
	if len(m.rows) == 0 {
		return nil
	}
	i := m.selIdx
	for step := 0; step < abs(delta); step++ {
		j := i
		for {
			if delta > 0 {
				j++
			} else {
				j--
			}
			if j < 0 || j >= len(m.rows) {
				j = i
				break
			}
			if m.rows[j].isTask() {
				break
			}
		}
		i = j
	}
	if i == m.selIdx || !m.rows[i].isTask() {
		return nil
	}
	m.selIdx = i
	m.selID = m.rows[i].task.Task.ID
	m.stickyID = 0 // an explicit choice replaces the remembered task
	m.clampOffset()
	return m.selectionChanged()
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// selectionChanged debounces a detail fetch for the new selection.
func (m *Model) selectionChanged() tea.Cmd {
	m.selSeq++
	m.selPending = true
	return m.after(selDebounce, selTickMsg{m.selSeq})
}

// listHeight is the number of list rows visible: the list pane's inside
// (see layout).
func (m *Model) listHeight() int {
	return max(m.layout().listInH, 1)
}

func (m *Model) clampOffset() {
	h := m.listHeight()
	if m.selIdx >= 0 {
		if m.selIdx < m.offset {
			m.offset = m.selIdx
			// show the group header above the first task if possible
			if m.offset > 0 && m.rows[m.offset-1].header {
				m.offset--
			}
		}
		if m.selIdx >= m.offset+h {
			m.offset = m.selIdx - h + 1
		}
	}
	if max := len(m.rows) - h; m.offset > max {
		m.offset = max
	}
	if m.offset < 0 {
		m.offset = 0
	}
}

// --- status line ---

func (m *Model) setStatus(s string) { m.setStatusErr(s, false) }

// setErr shows err whole: the status line wraps an error that does not fit
// on it (statusLines).
func (m *Model) setErr(err error) { m.setStatusErr(strings.TrimSpace(err.Error()), true) }

func (m *Model) setStatusErr(s string, isErr bool) {
	m.status, m.statusErr, m.statusFromOut, m.statusOK = s, isErr, false, false
}

// setOK shows s as the outcome of an operation that worked.
func (m *Model) setOK(s string) {
	m.setStatus(s)
	m.statusOK = s != ""
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i] + " …"
	}
	return s
}

// --- update ---

// Update implements tea.Model.
func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	cmd := m.update(msg)
	m.syncNotesSize()
	m.syncLearnEditSize()
	if m.forceQuit {
		return m, tea.Quit
	}
	if (m.mode == modeNormal || m.mode == modeResources) && len(m.pending) > 0 && !m.quitRequested {
		m.confirm, m.pending = m.pending[0], m.pending[1:]
		m.mode = modeConfirm
	}
	if m.quitRequested {
		n := m.opsRunning()
		if n == 0 {
			return m, tea.Quit
		}
		m.setStatus(m.quitText(n))
	}
	if m.restartDue() {
		m.restarting = true
		return m, tea.Quit
	}
	// The busy spinner turns while an operation runs.
	if !m.spinning && (m.opsRunning() > 0 || m.restart != nil) {
		m.spinning = true
		cmd = tea.Batch(cmd, m.after(spinEvery, spinTickMsg{}))
	}
	return m, cmd
}

// spinner is the busy spinner's current frame (one cell).
func (m *Model) spinner() string { return spinFrames[m.spinFrame%len(spinFrames)] }

var spinFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

func (m *Model) quitText(n int) string {
	if m.switching {
		return fmt.Sprintf("%d operation(s) running — switching workspace when they finish, q quits instead, ctrl+c forces a quit", n)
	}
	return fmt.Sprintf("%d operation(s) running — quitting when they finish, ctrl+c again to force", n)
}

// requestQuit quits now if nothing is in flight; otherwise the first
// request quits once all operations end and a second ctrl+c forces.
func (m *Model) requestQuit(key string) tea.Cmd {
	if m.opsRunning() == 0 {
		return tea.Quit
	}
	if m.quitRequested && key == "ctrl+c" {
		m.forceQuit = true
		return tea.Quit
	}
	m.quitRequested = true
	return nil
}

func (m *Model) update(msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.clampOffset()
		if m.form != nil {
			m.form.setWidth(m.formInputWidth())
		}
		m.renameInput.SetWidth(m.renameInputWidth())
		return nil
	case tea.PasteMsg:
		return m.handlePaste(msg)
	case tea.KeyPressMsg:
		return m.handleKey(msg)
	case tea.BackgroundColorMsg:
		if msg.IsDark() != isDark {
			applyTheme(msg.IsDark())
			m.restyleInputs()
		}
		return nil
	case spinTickMsg:
		m.spinFrame++
		if m.opsRunning() == 0 && m.restart == nil {
			m.spinning = false
			return nil
		}
		return m.after(spinEvery, spinTickMsg{})

	case listTickMsg:
		cmds := []tea.Cmd{m.after(listEvery, listTickMsg{})}
		if !m.listing {
			m.listing = true
			cmds = append(cmds, m.listCmd())
		}
		// While a debounced selection fetch is pending, leave it to the
		// debounce: fast scrolling must not fetch every task passed.
		// Shown details are refreshed with Peek (notes, sessions): the
		// dirty check, already running git in every open task's rw
		// worktrees, asks for their state (detailRepos).
		if t := m.selected(); t != nil && m.detailInflight == 0 && !m.selPending {
			shown := m.detail != nil && m.detail.Task.ID == t.Task.ID
			if !shown || m.detailRepos || m.now().Sub(m.detailAt) >= detailEvery {
				cmds = append(cmds, m.detailCmd(t.Task.ID, t.Task.Slug, shown && !m.detailRepos))
			}
		}
		// The top bar's count of learnings to review (one query).
		cmds = append(cmds, m.countCmd())
		return tea.Batch(cmds...)
	case recoverTickMsg:
		cmds := []tea.Cmd{m.after(recoverEvery, recoverTickMsg{})}
		if !m.recovering {
			m.recovering = true
			cmds = append(cmds, m.recoverCmd())
		}
		return tea.Batch(cmds...)
	case dirtyTickMsg:
		// Not rescheduled here: the check's dirtyMsg arms the next tick.
		if m.dirtying {
			return nil
		}
		m.dirtying = true
		return m.dirtyCmd()
	case scanTickMsg:
		return m.scanTicked(msg)
	case scanMsg:
		return m.scanned(msg)
	case diskMsg:
		return m.measured(msg)
	case releasePlanMsg:
		return m.releasePlanned(msg)
	case replanMsg:
		return m.replanned(msg)
	case resPlanMsg:
		return m.resPlanned(msg)
	case resDoneMsg:
		return m.resDone(msg)
	case resCommandMsg:
		return m.resCommanded(msg)
	case selTickMsg:
		if msg.seq != m.selSeq {
			return nil
		}
		m.selPending = false
		if t := m.selected(); t != nil {
			return m.detailCmd(t.Task.ID, t.Task.Slug, false)
		}
		return nil

	case setupTickMsg:
		cmds := []tea.Cmd{m.after(setupEvery, setupTickMsg{})}
		if !m.setupChecking {
			cmds = append(cmds, m.setupCmd())
		}
		return tea.Batch(cmds...)
	case setupMsg:
		return m.setupChecked(msg)
	case reposCheckedMsg:
		return m.reposChecked(msg)
	case harnessSetMsg:
		return m.harnessSet(msg)
	case harnessReportMsg:
		return m.harnessReported(msg)
	case harnessConfigMsg:
		return m.harnessConfigured(msg)

	case updateTickMsg:
		// Not rescheduled here: the check's updateCheckMsg arms the next.
		return m.updateCheckCmd()
	case updateCheckMsg:
		return m.updateChecked(msg)
	case updateDoneMsg:
		return m.updateDone(msg)

	case listMsg:
		return m.listed(msg)
	case detailMsg:
		return m.detailLoaded(msg)
	case recoverMsg:
		return m.recovered(msg)
	case lockMsg:
		if msg.err != nil {
			m.setErr(msg.err)
		}
		return nil
	case dirtyMsg:
		return m.dirtyChecked(msg)
	case projectsMsg:
		if msg.err == nil {
			m.projects = msg.names
			if m.form != nil {
				m.form.projects = msg.names
				return m.syncProject()
			}
		}
		return nil
	case projectReposMsg:
		return m.projectReposLoaded(msg)
	case reposMsg:
		if msg.err == nil {
			m.repos = msg.names
		}
		if m.picker != nil {
			m.picker.setAvailable(msg.names, msg.err)
		}
		return nil
	case addDoneMsg:
		return m.addDone(msg)
	case rmPlanMsg:
		return m.rmPlanned(msg)
	case rmDoneMsg:
		return m.rmDone(msg)
	case restartDoneMsg:
		return m.restartDone(msg)
	case restartTickMsg:
		return m.restartTicked(msg)
	case restartCheckMsg:
		return m.restartChecked(msg)
	case warnMsg:
		if m.statusErr && !m.statusFromOut {
			return nil // never hide an error summary behind progress
		}
		s := firstLine(string(msg))
		m.setStatusErr(s, strings.HasPrefix(s, "warning:"))
		m.statusFromOut = true
		return nil

	case notesLoadedMsg:
		return m.notesLoaded(msg)
	case notesSavedMsg:
		return m.notesSaved(msg)
	case opMsg:
		return m.opDone(msg)
	case planMsg:
		return m.planned(msg)
	case changeLineMsg:
		c := m.changes[msg.id]
		c.lines = append(c.lines, msg.line)
		return nil
	case newTaskMsg:
		return m.taskCreated(msg)
	case openMsg:
		return m.opened(msg)
	case assistantMsg:
		return m.assistantOpened(msg)
	case execDoneMsg:
		return m.execDone(msg)
	case learnCountMsg:
		return m.learnCounted(msg)
	case learningsMsg:
		return m.learningsLoaded(msg)
	case learningMsg:
		return m.learningLoaded(msg)
	case learnChangedMsg:
		return m.learnChanged(msg)
	}

	switch m.mode {
	case modeLearnEdit:
		if m.learn != nil && m.learn.edit != nil {
			var cmd tea.Cmd
			m.learn.edit.ta, cmd = m.learn.edit.ta.Update(msg)
			return cmd
		}
		return nil
	case modeFilter:
		var cmd tea.Cmd
		m.filterInput, cmd = m.filterInput.Update(msg)
		return cmd
	case modeNotes:
		return m.notesUpdate(msg)
	case modeRename:
		var cmd tea.Cmd
		m.renameInput, cmd = m.renameInput.Update(msg)
		return cmd
	}
	return nil
}

// listed applies the task list read by listCmd.
func (m *Model) listed(msg listMsg) tea.Cmd {
	m.listing = false
	if m.relist {
		// Read before a change reload was asked for: list again.
		m.relist = false
		m.listing = true
		return m.listCmd()
	}
	if msg.err != nil {
		if e := msg.err.Error(); e != m.listErr {
			m.listErr = e
			m.setErr(fmt.Errorf("list: %w", msg.err))
		}
		return nil
	}
	m.listErr = ""
	m.tasks, m.loaded = msg.tasks, true
	if m.rebuild() {
		return m.selectionChanged()
	}
	return nil
}

// detailLoaded applies the selected task's details read by detailCmd.
func (m *Model) detailLoaded(msg detailMsg) tea.Cmd {
	if msg.seq == m.detailInflight {
		m.detailInflight = 0
	}
	// Drop replies for another task or older than the one shown.
	if t := m.selected(); t == nil || t.Task.ID != msg.id || msg.seq < m.detailApplied {
		return nil
	}
	m.detailApplied = msg.seq
	if msg.err != nil {
		if e := msg.err.Error(); e != m.detailErr {
			m.detailErr = e
			m.setErr(fmt.Errorf("detail: %w", msg.err))
		}
		return nil
	}
	m.detailErr = ""
	if msg.peek {
		if m.detail != nil && m.detail.Task.ID == msg.id {
			keepRepoState(msg.view.RepoStatus, m.detail.RepoStatus)
		} else {
			m.detailRepos = true // no state to keep: the next read checks
		}
	}
	m.detail, m.detailAt = msg.view, m.now()
	return nil
}

// keepRepoState copies into a Peek's repos (cur) the state (dirty, error)
// the last read found for the same repos (prev): a repo is the same when
// its name, mode and path are. A repo new to cur stays without state
// until the next Get.
func keepRepoState(cur, prev []app.RepoStatus) {
	for i := range cur {
		for _, p := range prev {
			if p.Name == cur[i].Name && p.Mode == cur[i].Mode && p.Path == cur[i].Path {
				cur[i].Dirty, cur[i].Err = p.Dirty, p.Err
				break
			}
		}
	}
}

// recovered handles the result of recoverCmd.
func (m *Model) recovered(msg recoverMsg) tea.Cmd {
	m.recovering = false
	if msg.err != nil {
		// Shown once per distinct error: tmux may simply be missing.
		if e := msg.err.Error(); e != m.recoverErr {
			m.recoverErr = e
			m.setErr(msg.err)
		}
		return nil
	}
	m.recoverErr = ""
	if msg.n > 0 {
		m.setStatus(fmt.Sprintf("%d session(s) marked stopped (tmux window gone); r resumes", msg.n))
		return m.reload()
	}
	return nil
}

// dirtyChecked applies the result of dirtyCmd and arms the next check.
func (m *Model) dirtyChecked(msg dirtyMsg) tea.Cmd {
	m.dirtying = false
	next := m.after(dirtyEvery, dirtyTickMsg{})
	if msg.err != nil {
		// Keep the last result; show each distinct error once.
		if e := msg.err.Error(); e != m.dirtyErr {
			m.dirtyErr = e
			m.setErr(fmt.Errorf("dirty check: %w", msg.err))
		}
		return next
	}
	m.dirtyErr = ""
	m.dirty = msg.dirty
	// The selected task's repos' state shown in the details is refreshed
	// once per dirty check (the periodic detail read only peeks): now, or
	// at the next list tick if a read is already on its way.
	t := m.selected()
	if t == nil || !t.Task.Status.Open() || !hasRW(t.Task) {
		return next
	}
	m.detailRepos = true
	if m.detailInflight != 0 || m.selPending {
		return next
	}
	return tea.Batch(next, m.detailCmd(t.Task.ID, t.Task.Slug, false))
}

// hasRW reports whether task t has a rw repo.
func hasRW(t model.Task) bool {
	for _, r := range t.Repos {
		if r.Mode == model.ModeRW {
			return true
		}
	}
	return false
}

// projectReposLoaded applies the repos of the project named in the form.
func (m *Model) projectReposLoaded(msg projectReposMsg) tea.Cmd {
	f := m.form
	if f == nil {
		return nil
	}
	if f.loadingProject == msg.name {
		f.loadingProject = ""
	}
	if f.project() != msg.name {
		return m.syncProject() // stale: load the current one
	}
	if msg.err != nil {
		// Not preselected: submitting sends the project as is and
		// NewTask reports the problem.
		f.projErr, f.projErrFor = firstLine(msg.err.Error()), msg.name
		return nil
	}
	m.applyFormProject(msg.name, msg.repos)
	return nil
}

// opDone reports a finished task operation (startOp, rename, a status
// change, a release). A status change or a release changed what the task
// holds on Docker: the resources are scanned again at once.
func (m *Model) opDone(msg opMsg) tea.Cmd {
	delete(m.busy, msg.id)
	var scan tea.Cmd
	if msg.op == "status" || msg.op == "release" {
		c := m.changes[msg.id]
		c.done, c.err = true, msg.err
		scan = m.scanNow()
	}
	if msg.op == "session" && m.askHarness(msg.id, msg.slug, harnessSession, msg.err) {
		return nil
	}
	if msg.err != nil {
		if msg.text != "" {
			m.setStatusErr(strings.TrimSpace(msg.text+"; "+msg.err.Error()), true)
		} else {
			m.setErr(fmt.Errorf("%s: %w", msg.op, harnessSetupErr(msg.err)))
		}
	} else {
		m.setOK(msg.text)
	}
	return tea.Batch(m.reload(), scan)
}

// planStatus plans moving task id (slug) to status to, in the background
// (planned takes it from there).
func (m *Model) planStatus(id int64, slug string, to model.Status) tea.Cmd {
	m.busy[id] = "check " + slug
	be, ctx, keys := m.be, m.ctx, m.keys
	return func() tea.Msg {
		p, err := be.PlanStatus(ctx, slug, to)
		return planMsg{id: id, slug: slug, to: to, keys: keys, plan: p, err: err}
	}
}

// planned shows the dialog of a planned status change that asks first,
// or carries out one that does not. A plan that failed is shown as the
// task's status change that ended so.
func (m *Model) planned(msg planMsg) tea.Cmd {
	delete(m.busy, msg.id)
	if msg.err != nil {
		m.changes[msg.id] = &statusChange{to: msg.to, done: true, err: msg.err}
		m.setErr(fmt.Errorf("status: %w", msg.err))
		return nil
	}
	if msg.plan.Confirm() {
		m.showConfirm(&confirmState{id: msg.id, slug: msg.slug, plan: msg.plan}, msg.keys)
		return nil
	}
	return m.changeStatus(msg.plan, false)
}

// changeStatus carries out plan p (ChangeStatus) in the background, the
// steps and warnings it tells shown in the task's panel as they come
// (changeLineMsg); opDone shows how it ended.
func (m *Model) changeStatus(p *app.StatusPlan, force bool) tea.Cmd {
	id, slug, ctx, be, send := p.Task.ID, p.Task.Slug, m.ctx, m.be, m.sendOut
	m.busy[id] = "status " + slug
	m.changes[id] = &statusChange{to: p.To}
	return m.afterOut(func() tea.Msg {
		out := &lineWriter{send: func(s string) { send(changeLineMsg{id: id, line: s}, s) }}
		msg := opMsg{id: id, slug: slug, op: "status", err: be.ChangeStatus(ctx, p, force, out)}
		if msg.err == nil {
			msg.text = fmt.Sprintf("%s → %s", slug, p.To)
		}
		return msg
	})
}

// taskCreated reports the new-task form's task and selects it.
func (m *Model) taskCreated(msg newTaskMsg) tea.Cmd {
	m.creating = false
	if msg.err != nil {
		m.setErr(fmt.Errorf("new task: %w", msg.err))
		return nil
	}
	m.lastForm = nil
	m.selID, m.stickyID = msg.task.ID, 0
	m.selIdx = len(m.rows) // fallback if it is filtered out
	m.setOK(fmt.Sprintf("created %s (%s)", msg.task.Slug, m.be.TaskDir(msg.task.Slug)))
	return tea.Batch(m.reload(), m.selectionChanged())
}

// opened attaches to the session enter opened, or shows the picker of
// the task's sessions.
func (m *Model) opened(msg openMsg) tea.Cmd {
	delete(m.busy, msg.id)
	if m.askHarness(msg.id, msg.slug, msg.action, msg.err) {
		return nil
	}
	if msg.err != nil {
		m.setErr(fmt.Errorf("open: %w", harnessSetupErr(msg.err)))
		return m.reload()
	}
	if msg.cmd != nil {
		if !m.canTakeOver() {
			// Don't attach over the form/filter/editor: the keys
			// typed there would go to Claude. Its window is running.
			m.setStatus("open " + msg.slug + ": ready — press enter again")
			return m.reload()
		}
		return m.exec("open", msg.slug, msg.cmd)
	}
	if len(msg.choices) == 0 { // defensive: the backend returns one or the other
		return m.reload()
	}
	if !m.canTakeOver() {
		// Don't yank the user out of the form/filter/another prompt.
		m.setStatus("open " + msg.slug + ": it has sessions to choose from — press enter again")
		return nil
	}
	m.sessPick = newSessionPicker(msg.id, msg.slug, msg.choices)
	m.mode = modeSessions
	return nil
}

// assistantOpened attaches to the assistant A opened.
func (m *Model) assistantOpened(msg assistantMsg) tea.Cmd {
	m.assisting = false
	if msg.err != nil {
		m.setErr(fmt.Errorf("assistant: %w", msg.err))
		return nil
	}
	if !m.canTakeOver() {
		// As for open: don't attach over another mode.
		m.setStatus("assistant ready — press A again")
		return nil
	}
	return m.exec("assistant", "", msg.cmd)
}

// execDone reports a command run with the terminal handed over (exec).
func (m *Model) execDone(msg execDoneMsg) tea.Cmd {
	if msg.op == "learn" {
		return m.learnDone(msg)
	}
	if msg.op == "harness" {
		return m.harnessExecDone(msg)
	}
	if strings.HasPrefix(msg.op, "res ") {
		return m.resExecDone(msg)
	}
	if msg.err != nil {
		prefix := strings.TrimSpace(msg.op + " " + msg.slug)
		text := prefix + ": " + msg.err.Error()
		if msg.stderr != nil {
			if s := textutil.LastLine(msg.stderr.String()); s != "" {
				text = prefix + ": " + s
			}
		}
		m.setStatusErr(text, true)
	} else if msg.op == "open" {
		m.setOK("attached " + msg.slug)
	}
	return m.reload()
}

// showConfirm opens the confirm dialog c, over the task list or the
// monitor view, or queues it while another mode has the keyboard (Update
// shows it once back in one of those). keys is Model.keys as it was asked
// for: a key pressed since, or a wait in the queue, makes it late.
func (m *Model) showConfirm(c *confirmState, keys int) {
	c.late = m.keys != keys
	if m.quitRequested || m.mode != modeNormal && m.mode != modeResources {
		// Don't yank the user out of the form/filter/another prompt.
		if m.form != nil {
			m.lastForm = m.form
		}
		c.late = true
		m.pending = append(m.pending, c)
		return
	}
	m.confirm, m.mode = c, modeConfirm
}

// exec runs c with the terminal handed over; stderr is captured for the
// status line.
func (m *Model) exec(op, slug string, c *exec.Cmd) tea.Cmd {
	buf := &bytes.Buffer{}
	if c.Stderr == nil {
		c.Stderr = buf
	}
	return guardedExec(m.execing, cmdExec{c}, func(err error) tea.Msg {
		return execDoneMsg{op: op, slug: slug, stderr: buf, err: err}
	})
}

func (m *Model) handleKey(msg tea.KeyPressMsg) tea.Cmd {
	key := msg.String()
	if key != "enter" {
		m.keys++
	}
	if key == "ctrl+c" {
		m.switching = false
		if m.mode == modeNotes && m.notes != nil {
			return m.notesQuit()
		}
		if m.mode == modeLearnEdit {
			return m.learnEditQuit()
		}
		if m.mode == modeNotesLoading {
			m.cancelNotesLoad()
		}
		if m.mode == modeRestart {
			m.closeRestart() // nothing changed; an add in flight goes on (quit waits for it)
		}
		return m.requestQuit(key)
	}
	// Bubble Tea may deliver fast-typed letters as one multi-rune event
	// ("jjj"): in normal mode and the session picker (j/k move there too)
	// replay them one key at a time (the mode may change on the way, e.g.
	// "/abc"). Pastes arrive as tea.PasteMsg and are ignored there.
	replay := m.mode == modeNormal || m.mode == modeSessions || m.mode == modeLearnings || m.mode == modeHarness ||
		m.mode == modeSetup || m.mode == modeHarnesses || m.mode == modeResources
	if replay {
		if cmd, ok := replayRunes(msg, m.handleKey); ok {
			return cmd
		}
	}
	switch m.mode {
	case modePicker:
		return m.pickerKey(msg)
	case modeForm:
		return m.formKey(msg)
	case modeConfirm:
		return m.confirmKey(key)
	case modeRestart:
		return m.restartKey(key)
	case modeFilter:
		return m.filterKey(msg)
	case modeNotes:
		return m.notesKey(msg)
	case modeNotesLoading:
		return m.notesLoadingKey(msg)
	case modeRename:
		return m.renameKey(msg)
	case modeSessions:
		return m.sessionsKey(msg)
	case modeHarness:
		return m.harnessKey(msg)
	case modeLearnings:
		return m.learningsKey(key)
	case modeLearnEdit:
		return m.learnEditKey(msg)
	case modeAsk:
		return m.askKey(key)
	case modeRepos:
		return m.reposKey(msg)
	case modeSetup:
		return m.setupViewKey(key)
	case modeHarnesses:
		return m.harnessesKey(key)
	case modeHarnessConfig:
		return m.harnessConfigKey(msg)
	case modeResources:
		return m.resourcesKey(key)
	case modeHelp:
		// Any key closes the key reference; it never acts on a task.
		// Back where it was opened (the task list, the learnings view or
		// the monitor view).
		m.mode = m.baseMode()
		if m.learn != nil {
			m.mode = modeLearnings
		}
		return nil
	}
	return m.normalKey(key)
}

// renameKey handles a key while a task's title is being edited (`t`).
func (m *Model) renameKey(msg tea.KeyPressMsg) tea.Cmd {
	switch msg.String() {
	case "esc":
		m.mode = modeNormal
		m.renameInput.Blur()
		m.setStatus("rename cancelled")
		return nil
	case "enter":
		// Submitted as prefilled: nothing to save, even when the input cut
		// a legacy title longer than its CharLimit.
		if m.renameInput.Value() == m.renameFill {
			m.mode = modeNormal
			m.renameInput.Blur()
			m.setStatus("rename: title unchanged")
			return nil
		}
		title, err := model.NormalizeTitle(m.renameInput.Value())
		if errors.Is(err, model.ErrTitleEmpty) {
			m.setStatusErr("rename: the title cannot be empty (esc cancels)", true)
			return nil
		} else if err != nil {
			m.setStatusErr("rename: "+err.Error()+" (esc cancels)", true)
			return nil
		}
		if title == m.renameOrig {
			m.mode = modeNormal
			m.renameInput.Blur()
			m.setStatus("rename: title unchanged")
			return nil
		}
		if op, busy := m.busy[m.renameID]; busy {
			m.setStatus("busy: " + op + "… (enter again to save, esc cancels)")
			return nil
		}
		m.mode = modeNormal
		m.renameInput.Blur()
		id, slug, be, ctx := m.renameID, m.renameSlug, m.be, m.ctx
		m.busy[id] = "rename " + slug
		return m.afterOut(func() tea.Msg {
			t, err := be.Rename(ctx, slug, title)
			if err != nil {
				return opMsg{id: id, op: "rename", err: err}
			}
			return opMsg{id: id, op: "rename", text: "renamed " + slug + " to " + clean(t.Title)}
		})
	}
	if m.statusErr {
		m.setStatus("") // a validation error goes away once the user edits
	}
	var cmd tea.Cmd
	m.renameInput, cmd = m.renameInput.Update(msg)
	return cmd
}

func (m *Model) filterKey(msg tea.KeyPressMsg) tea.Cmd {
	switch msg.String() {
	case "esc":
		m.mode = modeNormal
		m.filterInput.Blur()
		m.filterInput.SetValue("")
		return m.applyFilter("")
	case "enter":
		m.mode = modeNormal
		m.filterInput.Blur()
		return m.applyFilter(m.filterInput.Value())
	case "up":
		return m.move(-1)
	case "down":
		return m.move(1)
	}
	var cmd tea.Cmd
	m.filterInput, cmd = m.filterInput.Update(msg)
	return tea.Batch(cmd, m.applyFilter(m.filterInput.Value()))
}

func (m *Model) applyFilter(f string) tea.Cmd {
	m.filter = f
	if m.rebuild() {
		return m.selectionChanged()
	}
	return nil
}

// sessionsKey handles a key in the session picker: enter attaches to a live
// session, resumes a past one or starts a new one; esc launches nothing.
func (m *Model) sessionsKey(msg tea.KeyPressMsg) tea.Cmd {
	p := m.sessPick
	if p == nil {
		m.mode = modeNormal
		return nil
	}
	res := p.update(msg)
	if res == pickContinue {
		return nil
	}
	m.sessPick, m.mode = nil, modeNormal
	if res == pickCancel {
		m.setStatus("open " + p.slug + " cancelled")
		return nil
	}
	if m.refuseBusy(p.taskID) {
		return nil
	}
	id, slug, be, ctx := p.taskID, p.slug, m.be, m.ctx
	m.busy[id] = "open " + slug
	if c := p.picked(); c != nil {
		sid := c.Session.ID
		return m.afterOut(func() tea.Msg {
			cmd, err := be.OpenSession(ctx, slug, sid)
			return openMsg{id: id, slug: slug, cmd: cmd, err: err}
		})
	}
	return m.afterOut(func() tea.Msg {
		cmd, err := be.OpenNew(ctx, slug, "")
		return openMsg{id: id, slug: slug, cmd: cmd, err: err, action: harnessOpenNew}
	})
}

// pickerKey handles a key in the repo picker.
func (m *Model) pickerKey(msg tea.KeyPressMsg) tea.Cmd {
	p, t := m.picker, m.pickTask
	res := p.update(msg)
	if res == pickContinue {
		return nil
	}
	if t != nil && res == pickConfirm {
		return m.applyPicker(t, p) // adds, then removes (rmrepo.go)
	}
	m.picker, m.pickTask = nil, nil
	if t == nil { // the new-task form's picker
		m.mode = modeForm
		if m.form != nil {
			if res == pickConfirm {
				m.form.repos = p.selection()
				m.form.err = ""
				// Enter on Repos would reopen the picker: move on.
				m.form.setFocus(fieldBase)
			}
		} else {
			m.mode = modeNormal
		}
		return nil
	}
	m.mode = modeNormal
	m.setStatus("add cancelled")
	return nil
}

func (m *Model) formKey(msg tea.KeyPressMsg) tea.Cmd {
	res, cmd := m.form.update(msg)
	switch res {
	case formPick:
		f := m.form
		f.err = ""
		return m.openPicker(nil, "Repos for the new task", f.repos, nil)
	case formCancel:
		m.form, m.mode = nil, modeNormal
		m.setStatus("new task cancelled")
		return nil
	case formSubmit:
		o, err := m.form.opts()
		if err != nil { // already validated; defensive
			m.form.err = err.Error()
			return nil
		}
		m.lastForm = m.form
		m.form, m.mode = nil, modeNormal
		m.creating = true
		m.setStatus("creating " + o.Title + "…")
		be, ctx := m.be, m.ctx
		return m.afterOut(func() tea.Msg {
			t, err := be.NewTask(ctx, o)
			return newTaskMsg{t, err}
		})
	}
	return tea.Batch(cmd, m.syncProject())
}

// confirmKey handles a key in the confirm dialog: enter confirms, once
// space ticked its box when it has one (tick); ticking an optional box
// (option) plans again, and enter waits for that plan; esc and n close the
// dialog; ↑/↓
// (k/j) scroll a text that does not fit; other keys (a stray y too) do
// nothing.
func (m *Model) confirmKey(key string) tea.Cmd {
	c := m.confirm
	if c == nil {
		m.mode = m.baseMode()
		return nil
	}
	switch key {
	case "esc", "n", "N":
		m.confirm, m.mode = nil, m.baseMode()
		switch {
		case c.rm != nil:
			m.setStatus(c.rm.aborted())
		case c.res != nil:
			m.setStatus(c.res.cancel)
		default:
			m.setStatus(fmt.Sprintf("%s stays %s", c.slug, c.plan.Task.Status))
		}
		return nil
	case "up", "k":
		c.scroll = max(c.scroll-1, 0)
		return nil
	case "down", "j":
		c.scroll++ // lines keeps it in range
		return nil
	case "space":
		if c.tick() != "" {
			c.ticked, c.unticked = !c.ticked, false
		}
		if c.option() != "" && !c.replanning {
			c.waiting, c.optErr = false, ""
			if c.ticked {
				// Unticked: the plan without it, as the dialog opened.
				c.ticked, c.res.plan = false, c.res.unticked
				return nil
			}
			c.ticked, c.replanning = true, true
			return c.res.replan(c)
		}
		return nil
	case "enter":
		late := c.late
		c.late, c.held = false, false
		if c.tick() != "" && !c.ticked {
			c.unticked = true // confirms nothing, late or not
			return nil
		}
		if late {
			c.held = true
			return nil
		}
		if c.replanning {
			c.waiting = true
			return nil
		}
	default:
		return nil
	}
	m.confirm, m.mode = nil, m.baseMode()
	if c.res != nil {
		if m.refuseRes() {
			return nil
		}
		return c.res.run()
	}
	if m.refuseBusy(c.id) {
		return nil
	}
	// Forced only when the dialog said what work goes too.
	force := c.asked().NeedsForce()
	if c.rm != nil {
		q := *c.rm
		q.force = force
		return m.rmStart(q)
	}
	return m.changeStatus(c.plan, force)
}

func (m *Model) normalKey(key string) tea.Cmd {
	switch key {
	case "n", "t", "a", "d", "c", "/":
		// The pending quit fires in any mode: input opened now would be
		// thrown away.
		if m.quitRequested {
			m.setStatus(m.quitText(m.opsRunning()))
			return nil
		}
	}
	if d, ok := navDelta(key, len(m.rows), m.listHeight, navLetters); ok {
		return m.move(d)
	}
	switch key {
	case "q":
		m.switching = false
		return m.requestQuit(key)
	case "w":
		// Leave for the workspace selector once no operation is in
		// flight, as q quits.
		m.switching = true
		return m.requestQuit(key)
	case "/":
		m.mode = modeFilter
		m.filterInput.SetValue(m.filter)
		m.filterInput.CursorEnd()
		m.filterInput.Focus()
		return nil
	case "esc":
		if m.filter != "" {
			m.filterInput.SetValue("")
			return m.applyFilter("")
		}
		return nil
	case "n":
		return m.openForm()
	case "?":
		m.mode = modeHelp
		return nil
	case "A":
		return m.assistant()
	case "L":
		return m.openLearnings()
	case "M":
		return m.openResources()
	case "l":
		return m.askLearn(modeNormal)
	case "H", "R", "g":
		return m.setupKey(key, modeNormal)
	case "U":
		if m.quitRequested {
			m.setStatus(m.quitText(m.opsRunning()))
			return nil
		}
		return m.startUpdate()
	}

	t := m.selected()
	if t == nil {
		if strings.ContainsAny(key, "sSrdcpamtD12345") && len(key) == 1 || key == "enter" {
			m.setStatus("no task selected")
		}
		return nil
	}
	slug := t.Task.Slug
	switch key {
	case "enter", "s", "S", "r", "d", "c", "p", "a", "m", "t", "1", "2", "3", "4", "5":
		if m.refuseBusy(t.Task.ID) {
			return nil
		}
	}
	switch key {
	case "enter":
		m.busy[t.Task.ID] = "open " + slug
		be, ctx, id := m.be, m.ctx, t.Task.ID
		return m.afterOut(func() tea.Msg {
			c, choices, err := be.OpenOrChoose(ctx, slug, "")
			return openMsg{id: id, slug: slug, cmd: c, choices: choices, err: err, action: harnessOpen}
		})
	case "s":
		be := m.be
		return m.startOp(t, "session", func(ctx context.Context) (string, error) {
			s, err := be.NewSession(ctx, slug, "")
			if err != nil {
				return "", err // a *harness.ChoiceError opens the picker (opDone)
			}
			return fmt.Sprintf("started %s in %s", s.Name, slug), nil
		})
	case "r":
		be := m.be
		return m.startOp(t, "resume", func(ctx context.Context) (string, error) {
			n, err := be.Resume(ctx, slug)
			text := fmt.Sprintf("resumed %d session(s) in %s", n, slug)
			if err != nil && n == 0 {
				text = ""
			}
			return text, err
		})
	case "S":
		// Onto a new container, made from the image as it is now: waits
		// in the restart dialog while things run in the task.
		if !t.Task.Status.Open() {
			m.setStatusErr(fmt.Sprintf("restart: task %s is %s; only open tasks have a container", slug, t.Task.Status), true)
			return nil
		}
		return m.askRestart(t.Task.ID, slug)
	case "d", "c":
		if !t.Task.Status.Open() {
			m.setStatusErr(fmt.Sprintf("close: task %s is already %s", slug, t.Task.Status), true)
			return nil
		}
		return m.planStatus(t.Task.ID, slug, map[string]model.Status{"d": model.StatusDone, "c": model.StatusCancelled}[key])
	case "p":
		be := m.be
		return m.startOp(t, "pr", func(ctx context.Context) (string, error) {
			res, err := be.PR(ctx, slug)
			return prSummary(slug, res), err
		})
	case "a":
		if !t.Task.Status.Open() {
			m.setStatusErr(fmt.Sprintf("add: task is closed (%s is %s)", slug, t.Task.Status), true)
			return nil
		}
		locked := map[string]model.Mode{}
		for _, r := range t.Task.Repos {
			locked[r.Name] = r.Mode
		}
		tv := *t
		return m.openPicker(&tv, "Add repos to "+clean(slug), nil, locked)
	case "m":
		return m.openNotes(t)
	case "t":
		m.startRename(t)
		return nil
	case "D":
		return m.exec("diff", slug, m.diffCmd(slug))
	case "1", "2", "3", "4", "5":
		st := model.AllStatuses[int(key[0]-'1')]
		if st == t.Task.Status {
			return nil
		}
		return m.planStatus(t.Task.ID, slug, st)
	}
	return nil
}

// openForm opens the new-task form (`n`): the one kept to retry (see
// lastForm), else a blank one.
func (m *Model) openForm() tea.Cmd {
	if m.creating {
		m.setStatus("busy: a task is being created")
		return nil
	}
	if m.lastForm != nil {
		m.form = m.lastForm
	} else {
		m.form = newTaskForm(m.projects)
	}
	m.form.projects = m.projects
	m.form.projErr, m.form.projErrFor = "", "" // retry a failed project load
	m.form.setWidth(m.formInputWidth())
	m.mode = modeForm
	return tea.Batch(m.projectsCmd(), m.syncProject())
}

// startRename opens the title input for task t (`t`), prefilled with its
// title.
func (m *Model) startRename(t *app.TaskView) {
	m.renameID, m.renameSlug, m.renameOrig = t.Task.ID, t.Task.Slug, clean(t.Task.Title)
	m.renameInput.SetValue(m.renameOrig)
	m.renameFill = m.renameInput.Value()
	m.renameInput.CursorEnd()
	m.renameInput.SetWidth(m.renameInputWidth())
	m.renameInput.Focus()
	m.setStatus("")
	m.mode = modeRename
}

// assistant opens the atelier assistant, which is tied to no task.
func (m *Model) assistant() tea.Cmd {
	if m.assisting {
		m.setStatus("busy: opening the assistant…")
		return nil
	}
	m.assisting = true
	be, ctx := m.be, m.ctx
	return m.afterOut(func() tea.Msg {
		c, err := be.Assistant(ctx)
		return assistantMsg{cmd: c, err: err}
	})
}

// prSummary formats PR results for the status line.
func prSummary(slug string, res []app.PRResult) string {
	if len(res) == 0 {
		return ""
	}
	parts := make([]string, 0, len(res))
	for _, r := range res {
		if r.Skipped {
			parts = append(parts, fmt.Sprintf("%s skipped (%s)", r.Repo, r.Reason))
		} else {
			parts = append(parts, fmt.Sprintf("%s %s", r.Repo, r.URL))
		}
	}
	return "pr " + slug + ": " + strings.Join(parts, "; ")
}

// busyOps returns the operations in flight, sorted.
func (m *Model) busyOps() []string {
	var ops []string
	for _, op := range m.busy {
		ops = append(ops, op)
	}
	if m.creating {
		ops = append(ops, "new task")
	}
	if m.assisting {
		ops = append(ops, "assistant")
	}
	if m.updating {
		ops = append(ops, "update atl")
	}
	if m.learnBusy != "" {
		ops = append(ops, m.learnBusy)
	}
	if m.resBusy != "" {
		ops = append(ops, m.resBusy)
	}
	sort.Strings(ops)
	return ops
}

// opsRunning is the number of operations in flight (len(busyOps())).
func (m *Model) opsRunning() int {
	n := len(m.busy)
	if m.creating {
		n++
	}
	if m.assisting {
		n++
	}
	if m.updating {
		n++
	}
	if m.learnBusy != "" {
		n++
	}
	if m.resBusy != "" {
		n++
	}
	return n
}

// canTakeOver reports whether an async result may take the screen
// (attach, open a dialog): only in normal mode with no quit pending, else
// it would steal the keys typed in the form, filter or editor.
func (m *Model) canTakeOver() bool { return m.mode == modeNormal && !m.quitRequested }

// refuseBusy reports whether task id has an operation in flight, saying
// so on the status line.
func (m *Model) refuseBusy(id int64) bool {
	op, busy := m.busy[id]
	if busy {
		m.setStatus("busy: " + op + "…")
	}
	return busy
}

// renameInputWidth is the visible width of the `t` title input: the full
// terminal width minus its prompt (0 or less means unlimited).
func (m *Model) renameInputWidth() int {
	// At least 1: a narrower input panics drawing its placeholder.
	return max(m.width-len(m.renameInput.Prompt)-1, 1)
}
