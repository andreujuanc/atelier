package tui

import (
	"cmp"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/andreujuanc/atelier/internal/app"
	"github.com/andreujuanc/atelier/internal/resource"
	"github.com/andreujuanc/atelier/internal/sandbox"
)

// The monitor view (M; docs/resources.md, "The monitor view"): the
// workspace's resources as a tree, every task collapsed to its totals
// until enter expands it, under the TOTAL row of the whole workspace; tab
// lists the images flat. It shows the scan chain's last inventory (which
// scans every scanEveryOpen while the view is open), and measures the
// disk on demand only: once as it opens (not within diskAgain of the
// last pass), on d, and on f (not within freeMeasureAgain). Collapsing is
// display only: it changes nothing of what is read. The actions, s and f
// on a task (or one of its objects), o and x on an object and P on the
// workspace, are planned and run in the background (one at a time:
// resBusy; a release as the task's operation, its steps in its panel), x
// and P, and s and f when they ask, after the confirm dialog; f's has an
// optional box that removes the volumes too. l and ! run atl res logs and
// atl res shell on the terminal (their docker commands, as those find
// them), as D runs atl diff.

// diskAgain is how long after a disk pass started opening the view does
// not start another (d always does).
const diskAgain = 30 * time.Second

// resView is the monitor view's state; nil while it is closed. What it
// shows is Model.inv.
type resView struct {
	// images: the flat images list (tab) is shown instead of the tree.
	images bool
	// open are the rows expanded, by task ID; 0 is the Shared images row.
	// Forgotten when the view closes.
	open map[int64]bool
	// tree and list are the selections of the tree and of the images
	// list.
	tree, list resCursor
}

// resCursor is a list's selection: the key of the row selected, kept
// across rescans, and back (its task's row) to fall back to when it is
// gone; cur is its index among the rows last built, offset the first
// row shown.
type resCursor struct {
	key, back   string
	cur, offset int
}

// Messages of the monitor view.
type (
	// diskMsg ends a disk pass (resource.PartDisk).
	diskMsg struct {
		inv resource.Inventory
		err error
	}
	// resPlanMsg ends the plan of an action (what: how the status line
	// names it): an object's (app.ResourcePlan) or a prune
	// (app.PrunePlan).
	resPlanMsg struct {
		what  string
		keys  int // Model.keys as it was asked
		rplan *app.ResourcePlan
		pplan *app.PrunePlan
		err   error
	}
	// resDoneMsg ends an action: what it says it did, and what failed.
	resDoneMsg struct {
		what, text string
		err        error
	}
	// releasePlanMsg ends the plan of a suspend or a free (s, f; what:
	// how the status line names it), with the disk pass f made first, if
	// it made one.
	releasePlanMsg struct {
		what string
		keys int // Model.keys as it was asked
		plan *app.ReleasePlan
		err  error
		disk *diskMsg
	}
	// replanMsg ends the plan made again for the confirm dialog c, its
	// optional box changed.
	replanMsg struct {
		c    *confirmState
		plan *app.ReleasePlan
		err  error
	}
	// resCommandMsg ends resCommand: the docker command to run on the
	// terminal, or why there is none.
	resCommandMsg struct {
		op, name string
		argv     []string
		err      error
	}
)

// resAsk is a confirm dialog's action on the resources: its plan, the
// dialog's title, what the status line says when it is cancelled, and
// what enter starts (with the plan as it is then). replan, if not nil,
// plans again as the dialog's optional box (confirmState.option) is
// ticked: its result (replanMsg) replaces plan. unticked is the dialog's
// first plan, made with the box unticked, which unticking it puts back
// at once, planning nothing.
type resAsk struct {
	plan     confirmPlan
	unticked confirmPlan
	title    string
	cancel   string
	run      func() tea.Cmd
	replan   func(c *confirmState) tea.Cmd
}

// --- opening, closing, measuring ---

// openResources opens the monitor view (M), every row collapsed: the
// sizes are measured unless a disk pass started less than diskAgain ago,
// and the objects scanned within scanEveryOpen of the last scan.
func (m *Model) openResources() tea.Cmd {
	if m.quitRequested {
		m.setStatus(m.quitText(m.opsRunning()))
		return nil
	}
	m.res = &resView{open: map[int64]bool{}}
	m.mode = modeResources
	var measure tea.Cmd
	if m.measureAt.IsZero() || m.now().Sub(m.measureAt) >= diskAgain {
		measure = m.measure()
	}
	return tea.Batch(measure, m.scanSoon())
}

// closeResources goes back to the task list. What runs goes on: a disk
// pass's sizes are kept, an action's outcome said on the status line.
func (m *Model) closeResources() {
	m.res = nil
	m.mode = modeNormal
}

// baseMode is the mode a dialog goes back to: the monitor view's while it
// is open, else the task list's.
func (m *Model) baseMode() mode {
	if m.res != nil {
		return modeResources
	}
	return modeNormal
}

// measure starts a disk pass (the sizes of volumes, container layers and
// worktrees), unless one runs.
func (m *Model) measure() tea.Cmd {
	if m.measuring {
		return nil
	}
	m.measuring, m.measureAt = true, m.now()
	be, ctx := m.be, m.ctx
	return func() tea.Msg {
		inv, err := be.Resources(ctx, resource.PartDisk)
		return diskMsg{inv: inv, err: err}
	}
}

// measured keeps the inventory a disk pass returns, with the sizes. One
// whose objects are older than those shown (a scan ended meanwhile) is
// not kept: a scan now brings the sizes with newer objects. Its error is
// said on the status line, unless docker could not be reached (the view
// says so).
func (m *Model) measured(msg diskMsg) tea.Cmd {
	m.measuring = false
	if errors.Is(msg.err, errStopped) || m.ctx.Err() != nil {
		return nil
	}
	var cmd tea.Cmd
	if m.inv == nil || !msg.inv.ObjectsAt.Before(m.inv.ObjectsAt) {
		inv := msg.inv
		m.inv = &inv
	} else {
		cmd = m.scanNow()
	}
	if msg.err != nil && msg.inv.Docker == nil && !errors.Is(msg.err, resource.ErrBusy) {
		m.setStatusErr("sizes: "+strings.TrimPrefix(strings.TrimSpace(msg.err.Error()), "resources: "), true)
	}
	return cmd
}

// scanSoon brings the chain's next scan within scanEveryOpen of the last
// one (the view scans that often): now if that is past, else a tick then
// (the tick armed before is dropped). A scan in flight arms the next tick
// itself.
func (m *Model) scanSoon() tea.Cmd {
	if m.scanning {
		return nil
	}
	due := m.scanEnd.Add(scanEveryOpen).Sub(m.now())
	if due <= 0 {
		return m.scanNow()
	}
	m.scanSeq++
	return m.after(due, scanTickMsg{seq: m.scanSeq})
}

// --- keys ---

// resourcesKey handles a key in the monitor view. Its keys are its own.
func (m *Model) resourcesKey(key string) tea.Cmd {
	v := m.res
	if v == nil {
		m.mode = modeNormal
		return nil
	}
	rows := m.resRows()
	c := v.cursor()
	c.resolve(rows)
	if d, ok := navDelta(key, len(rows), m.resPage, navLetters); ok {
		c.move(rows, d)
		return nil
	}
	switch key {
	case "esc", "q", "M":
		m.closeResources()
		return nil
	case "?":
		m.mode = modeHelp
		return nil
	case "tab":
		v.images = !v.images
		return nil
	case "d":
		if m.measuring {
			m.setStatus("measuring the sizes already…")
			return nil
		}
		m.setStatus("")
		return m.measure()
	case "P":
		return m.planPrune()
	}
	var r *resRow
	if c.cur >= 0 && c.cur < len(rows) {
		r = &rows[c.cur]
	}
	switch key {
	case "enter", "space":
		if r == nil || v.images {
			return nil
		}
		if r.group {
			v.open[r.id] = !v.open[r.id]
			return nil
		}
		if r.obj != nil && v.open[r.id] {
			// From one of its objects: the group closes on its row.
			v.open[r.id] = false
			c.key = c.back
			c.resolve(m.resRows())
		}
		return nil
	case "s", "f":
		return m.releaseKey(key, r)
	case "o", "x", "l", "!":
		return m.objectKey(key, r)
	}
	return nil
}

// cursor is the selection of the list shown.
func (v *resView) cursor() *resCursor {
	if v.images {
		return &v.list
	}
	return &v.tree
}

// resPage is how many rows pgup/pgdown move: those the view shows.
func (m *Model) resPage() int {
	_, h := m.resInner(m.layout())
	_, rowsH := resFixed(m.inv, h)
	return max(rowsH, 1)
}

// objectKey handles a key that acts on the selected object r: o, x, l, !.
func (m *Model) objectKey(key string, r *resRow) tea.Cmd {
	what := map[string]string{"o": "start/stop", "x": "remove", "l": "logs", "!": "shell"}[key]
	if r == nil || r.obj == nil {
		m.setStatus(what + ": select an object (enter expands a task)")
		return nil
	}
	o := *r.obj
	name := clean(resName(o))
	ctr := o.Kind == resource.KindContainer
	switch {
	case key != "x" && !ctr:
		m.setStatusErr(fmt.Sprintf("%s: %s %s is not a container", what, o.Kind, name), true)
		return nil
	case key == "!" && o.State != "running":
		m.setStatusErr(fmt.Sprintf("shell: container %s is not running", name), true)
		return nil
	case (key == "o" || key == "x") && o.Agent:
		m.setStatusErr(fmt.Sprintf("%s: %s is the task container of %s, not stopped or removed alone: s suspends the task, f frees its disk; "+
			"S in the task list restarts it onto a new one", what, name, clean(r.slug)), true)
		return nil
	case key == "x" && o.TaskID == 0:
		m.setStatusErr(fmt.Sprintf("remove: image %s is a shared image (atl runs its own containers from it): it is not removed here", name), true)
		return nil
	case key == "x" && o.Kind == resource.KindWorktree:
		m.setStatusErr(fmt.Sprintf("remove: worktree %s is not removed here: closing the task (d or c in the task list) or atl repo rm removes it", name), true)
		return nil
	}
	switch key {
	case "l", "!":
		return m.resCommand(what, name, o.ID)
	}
	op, verb := app.ResourceRm, "remove"
	if key == "o" {
		op, verb = app.ResourceStart, "start"
		if o.State == "running" {
			op, verb = app.ResourceStop, "stop"
		}
	}
	if m.refuseRes() {
		return nil
	}
	label := verb + " " + string(o.Kind) + " " + name
	m.resBusy = "check " + label
	be, ctx, keys := m.be, m.ctx, m.keys
	return func() tea.Msg {
		p, err := be.PlanResource(ctx, op, []resource.Object{o})
		return resPlanMsg{what: label, keys: keys, rplan: p, err: err}
	}
}

// refuseRes reports whether an action on the resources is in flight,
// saying so on the status line.
func (m *Model) refuseRes() bool {
	if m.quitRequested {
		m.setStatus(m.quitText(m.opsRunning()))
		return true
	}
	if m.resBusy != "" {
		m.setStatus("busy: " + m.resBusy + "…")
		return true
	}
	return false
}

// planPrune plans a prune (P) in the background.
func (m *Model) planPrune() tea.Cmd {
	if m.refuseRes() {
		return nil
	}
	m.resBusy = "check prune"
	be, ctx, keys := m.be, m.ctx, m.keys
	return func() tea.Msg {
		p, err := be.PlanPrune(ctx)
		return resPlanMsg{what: "prune", keys: keys, pplan: p, err: err}
	}
}

// freeMeasureAgain is how long after a disk pass started f plans without
// measuring first.
const freeMeasureAgain = 60 * time.Second

// releaseKey handles s (suspend) and f (free disk) on the selected row r,
// a task's or one of its objects', in the tree: the task's release is
// planned in the background (app.ReleaseRuntime, app.ReleaseContainers),
// f measuring the sizes first unless a disk pass started less than
// freeMeasureAgain ago (or runs: the plan does not wait for it).
func (m *Model) releaseKey(key string, r *resRow) tea.Cmd {
	level, what := app.ReleaseRuntime, "suspend"
	if key == "f" {
		level, what = app.ReleaseContainers, "free disk"
	}
	if m.res.images || r == nil || r.id == 0 {
		m.setStatus(what + ": select a task, or one of its objects, in the tree")
		return nil
	}
	if m.refuseRes() || m.refuseBusy(r.id) {
		return nil
	}
	label := what + " " + clean(r.slug)
	m.resBusy = "check " + label
	measure := level == app.ReleaseContainers && !m.measuring &&
		(m.measureAt.IsZero() || m.now().Sub(m.measureAt) >= freeMeasureAgain)
	if measure {
		m.measuring, m.measureAt = true, m.now()
	}
	be, ctx, slug, keys := m.be, m.ctx, r.slug, m.keys
	return func() tea.Msg {
		msg := releasePlanMsg{what: label, keys: keys}
		if measure {
			inv, err := be.Resources(ctx, resource.PartDisk)
			msg.disk = &diskMsg{inv: inv, err: err}
		}
		msg.plan, msg.err = be.PlanRelease(ctx, slug, level, app.ReleaseOpts{})
		return msg
	}
}

// releasePlanned asks, in the confirm dialog, to confirm a planned suspend
// or free that asks first (something runs; a free removes something), or
// a free of a task with volumes (its optional box removes them too), or
// carries out one that does not. It takes the disk pass made first, if
// any.
func (m *Model) releasePlanned(msg releasePlanMsg) tea.Cmd {
	m.resBusy = ""
	var measured tea.Cmd
	if msg.disk != nil {
		measured = m.measured(*msg.disk)
	}
	if msg.err != nil {
		m.setErr(fmt.Errorf("%s: %w", msg.what, msg.err))
		return measured
	}
	p := msg.plan
	free := p.Level == app.ReleaseContainers
	if !p.Confirm() && !(free && m.hasVolumes(p.Task.ID)) {
		return tea.Batch(measured, m.startRelease(p))
	}
	ask := &resAsk{plan: p, unticked: p, title: "Suspend", cancel: msg.what + " cancelled"}
	ask.run = func() tea.Cmd { return m.startRelease(ask.plan.(*app.ReleasePlan)) }
	if free {
		ask.title = "Free disk"
		ask.replan = m.replan
	}
	m.showConfirm(&confirmState{id: p.Task.ID, slug: p.Task.Slug, res: ask}, msg.keys)
	return measured
}

// hasVolumes reports whether the last inventory has volumes of task id.
func (m *Model) hasVolumes(id int64) bool {
	if m.inv == nil {
		return false
	}
	for _, tr := range m.inv.Tasks {
		if tr.Task.ID == id {
			return slices.ContainsFunc(tr.Objects, func(o resource.Object) bool { return o.Kind == resource.KindVolume })
		}
	}
	return false
}

// startRelease carries out the release p (Model.release: its steps shown
// in the task's panel), unless the task is busy with another operation.
func (m *Model) startRelease(p *app.ReleasePlan) tea.Cmd {
	if m.refuseBusy(p.Task.ID) {
		return nil
	}
	return m.release(p)
}

// replan plans the free of dialog c again in the background, its
// optional box just ticked: with the task's volumes.
func (m *Model) replan(c *confirmState) tea.Cmd {
	p := c.res.unticked.(*app.ReleasePlan)
	o := p.Opts
	o.Volumes = true
	be, ctx, slug, level := m.be, m.ctx, p.Task.Slug, p.Level
	return func() tea.Msg {
		plan, err := be.PlanRelease(ctx, slug, level, o)
		return replanMsg{c: c, plan: plan, err: err}
	}
}

// replanned takes the plan made again, with the volumes, for dialog c:
// its lines are now the new plan's, which enter carries out. One that
// could not be made leaves the box unticked and the dialog's first plan
// (without the volumes) armed, and says why in the dialog.
func (m *Model) replanned(msg replanMsg) tea.Cmd {
	c := msg.c
	c.replanning, c.waiting = false, false
	if msg.err != nil {
		c.ticked, c.res.plan = false, c.res.unticked
		c.optErr = firstLine(msg.err.Error())
		return nil
	}
	c.res.plan, c.ticked = msg.plan, msg.plan.Opts.Volumes
	return nil
}

// resPlanned asks to confirm a planned action that asks first (a removal,
// a prune with something to do), in the confirm dialog, or carries out
// one that does not (start, stop).
func (m *Model) resPlanned(msg resPlanMsg) tea.Cmd {
	m.resBusy = ""
	if msg.err != nil {
		m.setErr(fmt.Errorf("%s: %w", msg.what, msg.err))
		return nil
	}
	var ask *resAsk
	if p := msg.pplan; p != nil {
		if !p.Confirm() {
			text := "nothing to prune"
			if lines := p.Lines(); len(lines) > 0 {
				text += ": " + strings.Join(lines, "; ")
			}
			m.setStatus(text)
			return nil
		}
		ask = &resAsk{plan: p, title: "Prune", cancel: "prune cancelled", run: func() tea.Cmd { return m.prune(p) }}
	} else {
		p := msg.rplan
		if !p.Confirm() {
			return m.resAction(msg.what, p)
		}
		ask = &resAsk{plan: p, title: "Remove", cancel: msg.what + " cancelled", run: func() tea.Cmd { return m.resAction(msg.what, p) }}
	}
	m.showConfirm(&confirmState{res: ask}, msg.keys)
	return nil
}

// resAction carries out the object action p (what names it) in the
// background.
func (m *Model) resAction(what string, p *app.ResourcePlan) tea.Cmd {
	m.resBusy = what
	be, ctx := m.be, m.ctx
	return m.afterOut(func() tea.Msg {
		text, err := be.ResourceAction(ctx, p)
		return resDoneMsg{what: what, text: text, err: err}
	})
}

// prune carries out the prune plan p in the background.
func (m *Model) prune(p *app.PrunePlan) tea.Cmd {
	m.resBusy = "prune"
	be, ctx := m.be, m.ctx
	return m.afterOut(func() tea.Msg {
		res, err := be.Prune(ctx, p)
		text := ""
		if res != nil {
			text = res.Summary()
		}
		return resDoneMsg{what: "prune", text: text, err: err}
	})
}

// resDone says how an action ended, and scans the objects again at once
// (a prune also changes the tasks' sessions: the list is read again).
func (m *Model) resDone(msg resDoneMsg) tea.Cmd {
	m.resBusy = ""
	text := strings.Join(strings.Split(strings.TrimSpace(msg.text), "\n"), "; ")
	switch {
	case msg.err != nil && text != "":
		m.setStatusErr(text+"; "+strings.TrimSpace(msg.err.Error()), true)
	case msg.err != nil:
		m.setErr(fmt.Errorf("%s: %w", msg.what, msg.err))
	case text == "":
		m.setOK(msg.what + ": done")
	default:
		m.setOK(text)
	}
	if msg.what == "prune" {
		return tea.Batch(m.scanNow(), m.reload())
	}
	return m.scanNow()
}

// resCommand finds, in the background, the docker command that atl res
// logs -f or atl res shell (op: "logs", "shell") runs for container name
// (full ID id): resolved and refused as they do it, so that a refusal is
// told here, and the command's exit status is docker's (resCommanded
// runs it).
func (m *Model) resCommand(op, name, id string) tea.Cmd {
	if m.refuseRes() {
		return nil
	}
	m.resBusy = "check " + op + " " + name
	be, ctx := m.be, m.ctx
	return func() tea.Msg {
		var argv []string
		var err error
		if op == "logs" {
			argv, err = be.ResourceLogs(ctx, id, true, app.DefaultLogTail)
		} else {
			argv, err = be.ResourceShell(ctx, id, false)
		}
		return resCommandMsg{op: op, name: name, argv: argv, err: err}
	}
}

// resCommanded runs the command resCommand found on the terminal, unless
// it was refused (said on the status line) or another mode than the
// monitor view or the task list has the keyboard meanwhile (its keys
// would go to the command).
func (m *Model) resCommanded(msg resCommandMsg) tea.Cmd {
	m.resBusy = ""
	switch {
	case msg.err != nil:
		m.setErr(fmt.Errorf("%s %s: %w", msg.op, msg.name, msg.err))
		return nil
	case len(msg.argv) == 0:
		m.setErr(fmt.Errorf("%s %s: no command to run", msg.op, msg.name))
		return nil
	case m.quitRequested || m.mode != modeResources && m.mode != modeNormal:
		m.setStatus(msg.op + " " + msg.name + ": ready — press its key again")
		return nil
	}
	c := exec.Command(msg.argv[0], msg.argv[1:]...)
	return guardedExec(m.execing, resExec(msg.op, msg.name, c), func(err error) tea.Msg {
		return execDoneMsg{op: "res " + msg.op, slug: msg.name, err: err}
	})
}

// resExec is how the docker command of op ("logs", "shell") for
// container name runs on the terminal: the logs (--follow, which ctrl+c
// ends) wait for enter at their end, however they ended, so that their
// last lines can be read; a shell goes back at once, unless it did not
// start (shellFailed: what docker said is then read first).
func resExec(op, name string, c *exec.Cmd) *learnExec {
	x := &learnExec{cmd: c}
	if op == "logs" {
		x.prompt = func(error) string { return "The logs of " + name + " ended." }
	} else {
		x.prompt = func(err error) string {
			if !shellFailed(err) {
				return ""
			}
			return "The shell in " + name + " did not start (" + err.Error() + ")."
		}
	}
	return x
}

// shellFailed reports whether err, a shell's docker exec's, says the
// shell did not start: docker exec's own exit statuses (125: docker
// failed, 126: the shell cannot be run, 127: not found), or docker not
// run at all. Any other status is the shell's, which its last command
// left: no failure.
func shellFailed(err error) bool {
	if err == nil {
		return false
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		c := ee.ExitCode()
		return c == 125 || c == 126 || c == 127
	}
	return true
}

// resExecDone reports what resCommanded ran: the logs end with ctrl+c and
// were read on the terminal, so only a shell that did not start is told.
func (m *Model) resExecDone(msg execDoneMsg) tea.Cmd {
	if msg.op == "res shell" && shellFailed(msg.err) {
		m.setStatusErr("shell "+msg.slug+": did not start: "+msg.err.Error(), true)
	}
	return nil
}

// --- rows ---

// resRow is a row of the tree or of the images list: a group heading
// (head, not selectable), a task's row or the Shared images row (group:
// enter expands it), or an object's.
type resRow struct {
	key  string
	head string // drawn as it is
	// id is the task the row is of, 0 for the Shared images; slug its
	// slug.
	id    int64
	slug  string
	group bool
	obj   *resource.Object
	cells []string
	st    []lipgloss.Style
}

// The columns of the tree, those of atl res ls's table, and of the
// images list.
const (
	rcName = iota
	rcStatus
	rcState
	rcCPU
	rcMem
	rcSize
	rcCols
)

const (
	icRef = iota
	icSize
	icTasks
	icCols
)

var (
	treeHeader  = []string{"TASK", "STATUS", "STATE", "CPU", "MEM", "SIZE"}
	treeRight   = []bool{rcCPU: true, rcMem: true, rcSize: true}
	imageHeader = []string{"REF", "SIZE", "TASKS"}
	imageRight  = []bool{icSize: true, icTasks: false}
)

// fitStep is a step that fits a table into a narrow width, taken only
// while it is still too wide: column col cut down to min cells (its cells
// then end in …), or left out (min < 0).
type fitStep struct{ col, min int }

// treeFit are the tree's steps, as atl res ls's (internal/cli): NAME kept
// longest, then SIZE, STATUS, MEM, STATE, CPU.
var treeFit = []fitStep{
	{rcName, 32}, {rcState, 16}, {rcName, 20}, {rcCPU, -1}, {rcState, 9}, {rcName, 16},
	{rcState, -1}, {rcMem, -1}, {rcStatus, 5}, {rcName, 8}, {rcStatus, -1},
}

// imageFit are the images list's: REF kept longest, then SIZE.
var imageFit = []fitStep{{icRef, 32}, {icTasks, 16}, {icRef, 16}, {icTasks, -1}, {icRef, 8}}

// resRows are the rows of the list the view shows.
func (m *Model) resRows() []resRow {
	if m.inv == nil {
		return nil
	}
	if m.res.images {
		return m.imageRows()
	}
	return m.treeRows()
}

// treeRows are the tree's rows: each open task, then each finished one,
// under a heading, with its objects when expanded; then the Shared
// images' row under its heading, with the images when expanded.
func (m *Model) treeRows() []resRow {
	inv, v := m.inv, m.res
	also := map[string][]string{} // image ID → the slugs of the tasks that have it
	for _, tr := range inv.Tasks {
		for _, o := range tr.Objects {
			if o.Kind == resource.KindImage {
				also[o.ID] = append(also[o.ID], tr.Task.Slug)
			}
		}
	}
	closedAt := map[int64]time.Time{}
	for _, t := range m.tasks {
		closedAt[t.Task.ID] = t.Task.UpdatedAt
	}
	var rows []resRow
	finished := false
	for i := range inv.Tasks {
		tr := &inv.Tasks[i]
		if tr.Group == resource.GroupFinished && !finished {
			finished = true
			rows = append(rows, resRow{key: "h:finished", head: "finished"})
		}
		rows = append(rows, m.taskRow(tr, v.open[tr.Task.ID], closedAt[tr.Task.ID]))
		if v.open[tr.Task.ID] {
			for j := range tr.Objects {
				rows = append(rows, objectRow(&tr.Objects[j], tr.Task, also[tr.Objects[j].ID]))
			}
		}
	}
	if len(inv.Shared) > 0 {
		rows = append(rows, resRow{key: "h:shared", head: "shared"}, sharedRow(inv.Shared, v.open[0]))
		if v.open[0] {
			for j := range inv.Shared {
				rows = append(rows, objectRow(&inv.Shared[j], resource.Task{}, nil))
			}
		}
	}
	return rows
}

var plain = lipgloss.NewStyle()

// taskRow is task tr's row: its totals, as atl res ls's (open: expanded;
// at: when a finished task last changed, its age shown).
func (m *Model) taskRow(tr *resource.TaskResources, open bool, at time.Time) resRow {
	s := tr.Summary
	arrow := "▸ "
	if open {
		arrow = "▾ "
	}
	status := string(tr.Task.Status)
	if tr.Group == resource.GroupFinished && !at.IsZero() {
		status += " " + humanAge(m.now().Sub(at))
	}
	state, stateSt := "", dimStyle
	switch {
	case tr.Rest == resource.RestSuspended && s.Freeable > 0:
		state = "suspended · " + resource.Bytes(s.Freeable) + " freeable"
	case tr.Rest != resource.RestNone:
		state = string(tr.Rest)
	case s.Running > 0:
		state, stateSt = "running", runStyle
	case s.Containers > 0:
		state = "stopped"
	}
	cpu, mem := "", ""
	if s.Running > 0 {
		cpu, mem = "?", "?"
		if sampled(tr.Objects) {
			cpu, mem = percent(s.CPU), resource.Bytes(s.Mem)
		}
	}
	nameSt := titleStyle
	if tr.Group == resource.GroupFinished {
		nameSt = warnStyle
	}
	return resRow{
		key: "t:" + strconv.FormatInt(tr.Task.ID, 10), id: tr.Task.ID, slug: tr.Task.Slug, group: true,
		cells: []string{arrow + clean(tr.Task.Slug), status, state, cpu, mem, sumSize(tr.Objects)},
		st: []lipgloss.Style{nameSt, lipgloss.NewStyle().Foreground(statusColor(tr.Task.Status)), stateSt,
			valueStyle(cpu), valueStyle(mem), valueStyle(sumSize(tr.Objects))},
	}
}

// sharedRow is the Shared images' row: how many, and what they take.
func sharedRow(shared []resource.Object, open bool) resRow {
	arrow := "▸ "
	if open {
		arrow = "▾ "
	}
	size := sumSize(shared)
	if len(shared) > 1 && size != "?" {
		size = "≈" + size // their layers may be shared
	}
	n := strconv.Itoa(len(shared)) + " image"
	if len(shared) != 1 {
		n += "s"
	}
	return resRow{key: "s", id: 0, group: true,
		cells: []string{arrow + "images", "", n, "", "", size},
		st:    []lipgloss.Style{titleStyle, dimStyle, dimStyle, plain, plain, valueStyle(size)}}
}

// objectRow is object o's row, of task t (the zero Task: a shared image);
// also are the slugs of the tasks that have o, an image.
func objectRow(o *resource.Object, t resource.Task, also []string) resRow {
	kind := string(o.Kind)
	state := ""
	stateSt := dimStyle
	cpu, mem := "", ""
	switch o.Kind {
	case resource.KindContainer:
		if o.Agent {
			kind = "task ctr"
		}
		state = clean(o.State)
		if o.State == "running" {
			stateSt = runStyle
		}
		switch {
		case o.Stats != nil:
			cpu, mem = percent(o.Stats.CPU), resource.Bytes(o.Stats.Mem)
		case o.State == "running":
			cpu, mem = "?", "?"
		}
	case resource.KindVolume:
		if o.Anonymous {
			state = "anonymous"
		}
	case resource.KindImage:
		if t.ID != 0 {
			state = imageState(*o, t, also)
		}
	case resource.KindWorktree:
		if o.Partial {
			state = "partly read"
		}
	}
	size := ""
	if o.Kind != resource.KindNetwork {
		size = resource.Bytes(o.Size)
		if o.Partial && o.Size >= 0 {
			size = "≥" + size
		}
	}
	return resRow{
		key: "o:" + strconv.FormatInt(t.ID, 10) + ":" + string(o.Kind) + ":" + o.ID, id: t.ID, slug: t.Slug, obj: o,
		cells: []string{"    " + clean(resName(*o)), kind, state, cpu, mem, size},
		st:    []lipgloss.Style{plain, dimStyle, stateSt, valueStyle(cpu), valueStyle(mem), valueStyle(size)},
	}
}

// resName is o's name as the view shows it: a volume Docker named, by its
// first 6 and last 4 characters.
func resName(o resource.Object) string {
	if rs := []rune(o.Name); o.Kind == resource.KindVolume && o.Anonymous && len(rs) > 12 {
		return string(rs[:6]) + "…" + string(rs[len(rs)-4:])
	}
	return o.Name
}

// valueStyle dims a value not known ("?").
func valueStyle(s string) lipgloss.Style {
	if s == "?" {
		return dimStyle
	}
	return plain
}

// imageRows are the images list's rows: every image once, the largest
// first: its name, size, and the tasks that have it (shared: atl's own).
func (m *Model) imageRows() []resRow {
	type img struct {
		o     *resource.Object
		tasks []string
	}
	var imgs []*img
	byID := map[string]*img{}
	for i := range m.inv.Tasks {
		tr := &m.inv.Tasks[i]
		for j := range tr.Objects {
			o := &tr.Objects[j]
			if o.Kind != resource.KindImage {
				continue
			}
			if x := byID[o.ID]; x != nil {
				x.tasks = append(x.tasks, tr.Task.Slug)
				continue
			}
			x := &img{o: o, tasks: []string{tr.Task.Slug}}
			byID[o.ID] = x
			imgs = append(imgs, x)
		}
	}
	for j := range m.inv.Shared {
		o := &m.inv.Shared[j]
		if byID[o.ID] == nil {
			x := &img{o: o, tasks: []string{"shared"}}
			byID[o.ID] = x
			imgs = append(imgs, x)
		}
	}
	slices.SortStableFunc(imgs, func(a, b *img) int {
		if c := cmp.Compare(b.o.Size, a.o.Size); c != 0 {
			return c // the largest first; unknown (-1) last
		}
		return strings.Compare(a.o.Name, b.o.Name)
	})
	rows := make([]resRow, len(imgs))
	for i, x := range imgs {
		size := resource.Bytes(x.o.Size)
		tasksSt := plain
		if x.o.TaskID == 0 {
			tasksSt = dimStyle
		}
		rows[i] = resRow{key: "i:" + x.o.ID, id: x.o.TaskID, slug: x.tasks[0], obj: x.o,
			cells: []string{clean(x.o.Name), size, clean(strings.Join(x.tasks, ", "))},
			st:    []lipgloss.Style{plain, valueStyle(size), tasksSt}}
	}
	return rows
}

// sampled reports whether every running container of objs has stats.
func sampled(objs []resource.Object) bool {
	for _, o := range objs {
		if o.Kind == resource.KindContainer && o.State == "running" && o.Stats == nil {
			return false
		}
	}
	return true
}

// sumSize is what objs take on disk: "?" when a size is unknown, with ≥
// when one is a lower bound, "" when none has a size.
func sumSize(objs []resource.Object) string {
	var n int64
	sized, partial := false, false
	for _, o := range objs {
		if o.Kind == resource.KindNetwork {
			continue
		}
		if o.Size < 0 {
			return "?"
		}
		n += o.Size
		sized = true
		partial = partial || o.Partial
	}
	switch {
	case !sized:
		return ""
	case partial:
		return "≥" + resource.Bytes(n)
	}
	return resource.Bytes(n)
}

// imageState is how task t has image o: built, pulled or used, and which
// other tasks have it.
func imageState(o resource.Object, t resource.Task, also []string) string {
	how := "used"
	if o.Built {
		how = "built"
	} else {
		for _, u := range o.Uses {
			if u.TaskID == t.ID && u.Kind == sandbox.LedgerPulled {
				how = "pulled"
			}
		}
	}
	var others []string
	for _, s := range also {
		if s != t.Slug {
			others = append(others, clean(s))
		}
	}
	if len(others) > 0 {
		how += " · also " + strings.Join(others, ", ")
	}
	return how
}

// percent is a CPU share: "0.4%", "12%".
func percent(v float64) string {
	if v < 9.95 {
		return strconv.FormatFloat(v, 'f', 1, 64) + "%"
	}
	return strconv.FormatFloat(v, 'f', 0, 64) + "%"
}

// --- selection ---

// resolve finds the row c selects among rows: the one of its key, else
// its task's, else the selectable row nearest where it was.
func (c *resCursor) resolve(rows []resRow) {
	at := func(key string) int {
		for i, r := range rows {
			if key != "" && r.key == key {
				return i
			}
		}
		return -1
	}
	i := at(c.key)
	if i < 0 {
		i = at(c.back)
	}
	if i < 0 {
		i = nearestRow(rows, min(c.cur, len(rows)-1), 1)
	}
	c.set(rows, i)
}

// set selects row i of rows (none when i < 0).
func (c *resCursor) set(rows []resRow, i int) {
	c.cur, c.key, c.back = i, "", ""
	if i < 0 || i >= len(rows) {
		c.cur = -1
		return
	}
	c.key = rows[i].key
	if rows[i].obj != nil {
		c.back = "t:" + strconv.FormatInt(rows[i].id, 10)
		if rows[i].id == 0 {
			c.back = "s" // a shared image: the Shared images' row
		}
	}
}

// move moves c by d rows, over the headings: to the selectable row d
// rows away, else the nearest one on that side, else on the other.
func (c *resCursor) move(rows []resRow, d int) {
	if len(rows) == 0 || d == 0 {
		return
	}
	dir := 1
	if d < 0 {
		dir = -1
	}
	if j := nearestRow(rows, max(min(c.cur+d, len(rows)-1), 0), dir); j >= 0 {
		c.set(rows, j)
	}
}

// nearestRow is the selectable row nearest i, looking dir-wards first; -1
// when none is.
func nearestRow(rows []resRow, i, dir int) int {
	if len(rows) == 0 {
		return -1
	}
	i = max(min(i, len(rows)-1), 0)
	for d := 0; d < len(rows); d++ {
		if j := i + d*dir; j >= 0 && j < len(rows) && rows[j].head == "" {
			return j
		}
	}
	for d := 1; d < len(rows); d++ {
		if j := i - d*dir; j >= 0 && j < len(rows) && rows[j].head == "" {
			return j
		}
	}
	return -1
}

// --- drawing ---

// resBoxed reports whether the monitor view draws its box.
func resBoxed(l layout) bool { return l.boxed && l.bodyH >= 6 }

// resInner is the room inside the monitor view's box (or the body, when
// it has none).
func (m *Model) resInner(l layout) (w, h int) {
	if resBoxed(l) {
		return max(m.width-4, 0), max(l.bodyH-2, 0)
	}
	return max(m.width, 0), l.bodyH
}

// resFixed is which of the lines above the rows the view shows in h
// lines (the TOTAL row, the line under it, the column heads), and how
// many rows are left: the line under the TOTAL row goes first, unless it
// says docker cannot be reached, then the column heads.
func resFixed(inv *resource.Inventory, h int) (fixed [3]bool, rows int) {
	down := inv != nil && inv.Docker != nil
	fixed[0] = h >= 1
	fixed[1] = h >= 6 || down && h >= 3
	fixed[2] = h >= 4
	n := 0
	for _, f := range fixed {
		if f {
			n++
		}
	}
	return fixed, max(h-n, 0)
}

// resBody draws the monitor view (exactly l.bodyH lines).
func (m *Model) resBody(l layout, w int) []string {
	h := l.bodyH
	if h <= 0 {
		return nil
	}
	var out []string
	if resBoxed(l) {
		iw, ih := m.resInner(l)
		inner, hint := m.resLines(iw, ih)
		title := "Monitor"
		if m.res.images {
			title = "Monitor · images"
		}
		out = panelB(title, "", hint, inner, w, h, true)
	} else {
		out, _ = m.resLines(w, h)
	}
	for len(out) < h {
		out = append(out, "")
	}
	return out[:h]
}

// resLines draws the view's inside (w wide, at most h lines): the TOTAL
// row, a rule (or that docker cannot be reached), the column heads, and
// the rows around the selection; hint says how many rows are above and
// below them.
func (m *Model) resLines(w, h int) (out []string, hint string) {
	if w <= 0 || h <= 0 {
		return nil, ""
	}
	inv := m.inv
	if inv == nil {
		return []string{dimStyle.Render(trunc("scanning…", w))}, ""
	}
	fixed, rowsH := resFixed(inv, h)
	if fixed[0] {
		out = append(out, totalLine(inv.Total, m.allSampled(), w))
	}
	if fixed[1] {
		if inv.Docker != nil {
			out = append(out, warnStyle.Render(trunc("docker not reachable: "+clean(firstLine(inv.Docker.Error())), w)))
		} else {
			out = append(out, ruleStyle.Render(strings.Repeat("─", w)))
		}
	}
	rows := m.resRows()
	v := m.res
	header, right, steps := treeHeader, treeRight, treeFit
	if v.images {
		header, right, steps = imageHeader, imageRight, imageFit
	}
	widths, shown := fitCols(header, rows, steps, w-2)
	if fixed[2] {
		out = append(out, labelStyle.Render(tableLine(false, w, header, nil, widths, shown, right)))
	}
	if len(rows) == 0 {
		if rowsH > 0 {
			msg := "no resources: no task of this workspace has a container, network, volume, image or worktree"
			if v.images {
				msg = "no images: no task of this workspace pulled, built or ran one"
			}
			out = append(out, dimStyle.Render(trunc(msg, w)))
		}
		return out, ""
	}
	c := v.cursor()
	c.resolve(rows)
	if rowsH <= 0 {
		return out, ""
	}
	c.offset = scrollOffset(max(c.cur, 0), c.offset, len(rows), rowsH)
	end := min(c.offset+rowsH, len(rows))
	for i := c.offset; i < end; i++ {
		r := rows[i]
		if r.head != "" {
			out = append(out, headingLine(r.head, w))
			continue
		}
		out = append(out, tableLine(i == c.cur, w, r.cells, r.st, widths, shown, right))
	}
	var parts []string
	if c.offset > 0 {
		parts = append(parts, "↑ "+strconv.Itoa(c.offset))
	}
	if n := len(rows) - end; n > 0 {
		parts = append(parts, "↓ "+strconv.Itoa(n))
	}
	if len(parts) > 0 {
		hint = dimStyle.Render(strings.Join(parts, "  ") + " more")
	}
	return out, hint
}

// allSampled reports whether docker answered and every running container
// of the inventory has stats: else the workspace's CPU and memory are
// not known.
func (m *Model) allSampled() bool {
	if m.inv.Docker != nil {
		return false
	}
	for _, tr := range m.inv.Tasks {
		if !sampled(tr.Objects) {
			return false
		}
	}
	return true
}

// headingLine draws a group heading of the tree at width w.
func headingLine(head string, w int) string {
	text := ruleStyle.Render("── ")
	used := 3
	switch head {
	case "finished":
		text += headerStyle.Render("Finished") + dimStyle.Render(" · ") + keyStyle.Render("P") + dimStyle.Render(" prunes")
		used += ansi.StringWidth("Finished · P prunes")
	default:
		text += headerStyle.Render("Shared")
		used += ansi.StringWidth("Shared")
	}
	if n := w - used - 1; n > 0 {
		text += " " + ruleStyle.Render(strings.Repeat("─", n))
	}
	return trunc(text, w)
}

// fitCols returns the width of each column and which are shown so that a
// row of header and rows takes w cells, two between columns: each column
// as wide as its widest cell, then steps as long as needed; the first
// column (the name, never left out) takes the room left, so that the
// last column ends at w.
func fitCols(header []string, rows []resRow, steps []fitStep, w int) (widths []int, shown []bool) {
	n := len(header)
	widths, shown = make([]int, n), make([]bool, n)
	for i, h := range header {
		widths[i], shown[i] = ansi.StringWidth(h), true
	}
	for _, r := range rows {
		if r.head != "" {
			continue
		}
		for i, s := range r.cells {
			widths[i] = max(widths[i], ansi.StringWidth(s))
		}
	}
	total := func() int {
		t, k := 0, 0
		for i := range widths {
			if shown[i] {
				t, k = t+widths[i], k+1
			}
		}
		return t + 2*max(k-1, 0)
	}
	for _, f := range steps {
		over := total() - w
		if over <= 0 {
			break
		}
		if f.min < 0 {
			shown[f.col] = false
		} else if widths[f.col] > f.min {
			widths[f.col] = max(f.min, widths[f.col]-over)
		}
	}
	if room := w - total(); room > 0 {
		widths[0] += room
	}
	return widths, shown
}

// tableLine draws a row of the view at width w: its cells in the shown
// columns, each cut to its width (ending in …) and padded, two cells
// between columns, right-aligned where right says, drawn in st (plain
// when nil); sel: the selected row.
func tableLine(sel bool, w int, cells []string, st []lipgloss.Style, widths []int, shown, right []bool) string {
	var segs []seg
	for i, s := range cells {
		if !shown[i] {
			continue
		}
		if len(segs) > 0 {
			segs = append(segs, seg{"  ", plain})
		}
		s = trunc(s, widths[i])
		style := plain
		if st != nil {
			style = st[i]
		}
		pad := seg{strings.Repeat(" ", widths[i]-ansi.StringWidth(s)), plain}
		if right[i] {
			segs = append(segs, pad, seg{s, style})
		} else {
			segs = append(segs, seg{s, style}, pad)
		}
	}
	return rowText(sel, w, segs...)
}

// The parts of the TOTAL row, after its label.
const (
	totTasks = iota
	totCtrs
	totCPU
	totMem
	totDisk
)

// totalSteps fit the TOTAL row into a narrow width, in order, each taken
// only while it is still too wide: part shown in its form (a form past
// its last leaves it out); part -1 makes the gaps between parts narrower.
// The host's totals ("of 8", "of 16G") go only after the tasks and the
// containers.
var totalSteps = []struct{ part, form int }{
	{-1, 0}, {totCtrs, 1}, {totTasks, 1}, {totCtrs, 2}, {totCPU, 1}, {totMem, 1}, {totCPU, 2}, {totMem, 2},
}

// totalLine is the TOTAL row at width w: the whole workspace's tasks,
// containers, CPU as a share of the host's CPUs, memory against the
// host's, and disk (≥ and a ?: some size is not measured, the total is a
// lower bound). In full when it fits; else the steps of totalSteps as
// long as needed; what still does not fit is cut. CPU and memory are ?
// unless every running container has stats (sampled).
func totalLine(t resource.Total, sampled bool, w int) string {
	lbl := func(s string) string { return labelStyle.Render(s) }
	cpu := "?"
	if sampled {
		cpu = percent(t.CPU) // of one CPU, as docker stats, when the host's are unknown
		if t.NCPU > 0 {
			cpu = percent(t.CPU / float64(t.NCPU))
		}
	}
	cpuOf := cpu
	if t.NCPU > 0 {
		cpuOf += " of " + strconv.Itoa(t.NCPU)
	}
	mem := "?"
	if sampled {
		mem = resource.Bytes(t.Mem)
	}
	memOf := mem
	if t.MemTotal > 0 {
		memOf += " of " + resource.Bytes(t.MemTotal)
	}
	disk := resource.Bytes(t.Disk)
	if t.Partial {
		disk = "≥" + disk + " " + markStyle.Render("?")
	}
	tasks := strconv.Itoa(t.Tasks) + " task"
	if t.Tasks != 1 {
		tasks += "s"
	}
	ctrs := strconv.Itoa(t.Containers) + " container"
	if t.Containers != 1 {
		ctrs += "s"
	}
	forms := [][]string{
		totTasks: {tasks},
		totCtrs:  {ctrs + fmt.Sprintf(" (%d running)", t.Running), fmt.Sprintf("%d ctr (%d run)", t.Containers, t.Running)},
		totCPU:   {lbl("CPU ") + cpuOf, lbl("CPU ") + cpu},
		totMem:   {lbl("MEM ") + memOf, lbl("MEM ") + mem},
		totDisk:  {lbl("DISK ") + disk},
	}
	at := make([]int, len(forms))
	narrow := false
	line := func() string {
		var b strings.Builder
		b.WriteString(titleStyle.Render("TOTAL"))
		prev := -1
		for i, f := range forms {
			if at[i] >= len(f) {
				continue
			}
			switch {
			case prev < 0 || narrow:
				b.WriteString("  ")
			case prev == totTasks && i == totCtrs:
				b.WriteString(dimStyle.Render(" · "))
			default:
				b.WriteString("   ")
			}
			b.WriteString(f[at[i]])
			prev = i
		}
		return b.String()
	}
	s := line()
	for _, step := range totalSteps {
		if ansi.StringWidth(s) <= w {
			return s
		}
		if step.part < 0 {
			narrow = true
		} else {
			at[step.part] = step.form
		}
		s = line()
	}
	return trunc(s, w)
}

// resHeader is the right of the top bar while the view is open: whether
// docker answers, and how old the sizes are (or that they are being
// measured); how old the objects are when stale.
func (m *Model) resHeader() []string {
	inv := m.inv
	var parts []string
	switch {
	case inv == nil:
		return []string{dimStyle.Render("scanning…")}
	case inv.Docker != nil && inv.Sandbox:
		parts = append(parts, warnStyle.Render("docker not reachable"))
	case inv.Docker != nil:
		parts = append(parts, dimStyle.Render("no docker"))
	default:
		parts = append(parts, okStyle.Render("docker ok"))
	}
	if now := m.now(); m.objectsStale(inv, now) {
		parts = append(parts, warnStyle.Render("updated "+humanAge(now.Sub(inv.ObjectsAt))+" ago"))
	}
	switch {
	case m.measuring:
		parts = append(parts, keyStyle.Render("measuring sizes…"))
	case inv.DiskAt.IsZero():
		parts = append(parts, dimStyle.Render("sizes: ")+keyStyle.Render("d")+dimStyle.Render(" measures"))
	default:
		parts = append(parts, dimStyle.Render("sizes "+humanAge(m.now().Sub(inv.DiskAt))+" ago"))
	}
	return parts
}

// resHelp is the view's keys for the help line (the status line says
// where the others are: ? all keys).
func (m *Model) resHelp() []helpItem {
	tab := "images"
	if m.res != nil && m.res.images {
		tab = "tree"
	}
	return []helpItem{{"enter", "expand"}, {"s", "suspend"}, {"f", "free disk"}, {"o", "start/stop"}, {"x", "remove"},
		{"P", "prune"}, {"l", "logs"}, {"!", "shell"}, {"tab", tab}, {"d", "measure"}, {"esc", "close"}}
}

// resHelpSections is the key reference (?) of the monitor view.
var resHelpSections = []helpSection{
	{"Monitor", []helpItem{{"↑/↓ j/k", "move"}, {"pgup/pgdn", "page"}, {"home/end", "first/last row"},
		{"enter/space", "expand or collapse a task, the shared images"}, {"tab", "the tree or the images list"},
		{"d", "measure the sizes now (volumes, container layers, worktrees)"}, {"esc/q/M", "back to the tasks"}}},
	{"Tasks", []helpItem{{"s", "suspend a task: end its sessions (resumable), stop its containers (asks)"},
		{"f", "free a task's disk: suspend it, remove its containers; its volumes if ticked (asks)"}}},
	{"Objects", []helpItem{{"o", "start or stop a container a task created"},
		{"x", "remove a container, network, volume or image (asks)"},
		{"P", "prune what finished tasks left, and the images no container uses (asks)"},
		{"l", "a container's logs (ctrl+c ends them)"}, {"!", "a shell in a running container"}}},
	{"Sizes", []helpItem{{"?", "not measured yet: d measures"}, {"≥", "partly read: at least that"},
		{"≈", "images may share layers"}}},
}
