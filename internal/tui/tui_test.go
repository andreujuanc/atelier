package tui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/andreujuanc/atelier/internal/app"
	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/learn"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/resource"
	"github.com/andreujuanc/atelier/internal/store"
)

// Compile-time check that the adapter satisfies Backend over *app.App.
var _ Backend = appBackend{App: (*app.App)(nil)}

type call struct {
	name string
	args []any
}

type fakeBackend struct {
	tasks     []app.TaskView
	calls     []call
	planErr   error          // returned by PlanStatus
	changeErr error          // returned by ChangeStatus
	losses    []app.RepoLoss // the Repos of a close's plan and, of the repos it names, a removal's
	getErr    error          // returned by Get and Peek
	listErr   error          // returned by List
	projects  []string
	newTask   *model.Task
	// repos is AvailableRepos' result; projRepos ProjectRepos' per project.
	repos     []string
	projRepos map[string][]app.RepoArg
	addErr    map[string]error    // AddRepos error per repo name
	addOut    func(r app.RepoArg) // called by AddRepos per repo (to write App.Out)
	// out, if set, is called by NewTask, NewSession, Resume, ChangeStatus,
	// PR and Rename with the method name (to write App.Out).
	out func(op string)
	// changeOut, if set, is called by ChangeStatus with p and its out (to
	// tell steps and warnings).
	changeOut func(p *app.StatusPlan, out io.Writer)
	// addBusy, if set, is what runs in the task: AddRepos without force
	// refuses with an *app.BusyError while it returns something.
	addBusy    func() []string
	addRestart int               // AddRepos' Restarted when it adds
	notesText  map[string]string // notes per slug (Get, Peek, GetNotes, SetNotes)
	notesErr   error             // GetNotes' error
	setErr     error             // SetNotes' error (other than a conflict)
	renameErr  error
	assistErr  error
	dirty      map[int64]bool // DirtyTasks' result
	dirtyErr   error
	dirtyHang  bool  // DirtyTasks blocks until its context is done
	lockErr    error // LockWorktrees' result (not recorded)
	// choices are OpenOrChoose's sessions per slug (none: it attaches).
	choices map[string][]app.SessionChoice
	openErr error
	sessErr error // NewSession's error
	newErr  error // OpenNew's error (besides openErr)
	// learnings is what Learnings returns (by id); occs the occurrences
	// per learning; learnErr the error of Decide/Edit/DeleteLearning;
	// proposedN ProposedLearnings' count (not recorded: every tick asks).
	learnings  []app.LearningView
	occs       map[int64][]store.LearningOccurrence
	learnErr   error
	proposedN  int
	countCalls int
	learnCfg   learn.Config
	// setup is SetupStatus' result (nil: done, nothing to set up);
	// setupCalls counts the calls (not recorded: ticks ask).
	setup      *app.SetupStatus
	setupCalls int
	rmErr      error // RemoveRepos' error, once nothing runs
	// harnesses is HarnessReport's result (versions: the versions filled
	// in only when asked for); harnessErr its error; managedErr
	// CheckManagedImage's. Recorded as calls.
	harnesses  *app.HarnessReport
	harnessErr error
	managedErr error
	// settings are HarnessSettings' answers, what SetHarnessSettings
	// saved; settingsErr its refusal.
	settings    map[harness.Name]harness.Settings
	settingsErr error
	// inv and invErr are what Resources returns; parts the parts it was
	// asked for, in order (not recorded as calls: the chain asks).
	inv    resource.Inventory
	invErr error
	parts  []resource.Part
	// releaseOut, if set, is called by Release with p and its out (to
	// tell steps and warnings); releaseErr is its error.
	releaseOut func(p *app.ReleasePlan, out io.Writer)
	releaseErr error
	// planRelease, if set, is PlanRelease's answer; else its plan is the
	// task as f.tasks has it, at the level and with the options asked,
	// with nothing in it. Recorded as calls.
	planRelease func(ref string, level app.ReleaseLevel, o app.ReleaseOpts) (*app.ReleasePlan, error)
	// resPlanErr is PlanResource's error (its plan: the objects as they
	// are); resText and resErr ResourceAction's result. prunePlan is
	// PlanPrune's plan (nil: nothing to do), prunePlanErr its error;
	// pruneRes and pruneErr Prune's result. Recorded as calls.
	resPlanErr   error
	resText      string
	resErr       error
	prunePlan    *app.PrunePlan
	prunePlanErr error
	pruneRes     *app.PruneResult
	pruneErr     error
	// cmdErr is ResourceLogs' and ResourceShell's error; else they
	// return the command they would (recorded as calls).
	cmdErr error
}

func (f *fakeBackend) rec(name string, args ...any) { f.calls = append(f.calls, call{name, args}) }

// write calls f.out, if set, for method op.
func (f *fakeBackend) write(op string) {
	if f.out != nil {
		f.out(op)
	}
}

func (f *fakeBackend) count(name string) int {
	n := 0
	for _, c := range f.calls {
		if c.name == name {
			n++
		}
	}
	return n
}

func (f *fakeBackend) last(name string) *call {
	for i := len(f.calls) - 1; i >= 0; i-- {
		if f.calls[i].name == name {
			return &f.calls[i]
		}
	}
	return nil
}

func (f *fakeBackend) List(ctx context.Context) ([]app.TaskView, error) {
	f.rec("List")
	if f.listErr != nil {
		return nil, f.listErr
	}
	out := make([]app.TaskView, len(f.tasks))
	copy(out, f.tasks)
	return out, nil
}

func (f *fakeBackend) Get(ctx context.Context, ref string) (*app.TaskView, error) {
	f.rec("Get", ref)
	if f.getErr != nil {
		return nil, f.getErr
	}
	for _, t := range f.tasks {
		if t.Task.Slug == ref {
			v := t
			for _, r := range t.Task.Repos {
				rs := app.RepoStatus{Name: r.Name, Mode: r.Mode, BaseBranch: r.BaseBranch, Dirty: r.Name == "dirtyrepo"}
				switch r.Name {
				case "gonerepo":
					rs.Err = "missing"
				case "brokenrepo":
					rs.Err = "git status: exit status 128"
				}
				v.RepoStatus = append(v.RepoStatus, rs)
			}
			v.Notes = f.notesText[ref]
			return &v, nil
		}
	}
	return nil, fmt.Errorf("task %s not found", ref)
}

// Peek is Get without the repos' state (no Dirty or Err).
func (f *fakeBackend) Peek(ctx context.Context, ref string) (*app.TaskView, error) {
	f.rec("Peek", ref)
	if f.getErr != nil {
		return nil, f.getErr
	}
	for _, t := range f.tasks {
		if t.Task.Slug == ref {
			v := t
			for _, r := range t.Task.Repos {
				v.RepoStatus = append(v.RepoStatus, app.RepoStatus{Name: r.Name, Mode: r.Mode, BaseBranch: r.BaseBranch})
			}
			v.Notes = f.notesText[ref]
			return &v, nil
		}
	}
	return nil, fmt.Errorf("task %s not found", ref)
}

func (f *fakeBackend) NewTask(ctx context.Context, o app.NewTaskOpts) (*model.Task, error) {
	f.rec("NewTask", o)
	f.write("NewTask")
	if f.newTask != nil {
		return f.newTask, nil
	}
	return &model.Task{ID: 999, Slug: model.Slugify(o.Title), Title: o.Title}, nil
}

// OpenOrChoose returns the attach command when the task has a live window
// (f.live) or nothing to choose from (a new session "starts"), else
// f.choices[ref].
func (f *fakeBackend) OpenOrChoose(ctx context.Context, ref, harness string) (*exec.Cmd, []app.SessionChoice, error) {
	f.rec("OpenOrChoose", ref, harness)
	if err := chosen(f.openErr, harness); err != nil {
		return nil, nil, err
	}
	if c := f.choices[ref]; len(c) > 0 {
		return nil, append([]app.SessionChoice(nil), c...), nil
	}
	return exec.Command("true"), nil, nil
}

func (f *fakeBackend) OpenSession(ctx context.Context, ref string, sessionID int64) (*exec.Cmd, error) {
	f.rec("OpenSession", ref, sessionID)
	if f.openErr != nil {
		return nil, f.openErr
	}
	return exec.Command("true"), nil
}

func (f *fakeBackend) OpenNew(ctx context.Context, ref, harness string) (*exec.Cmd, error) {
	f.rec("OpenNew", ref, harness)
	if err := chosen(f.openErr, harness); err != nil {
		return nil, err
	}
	if err := chosen(f.newErr, harness); err != nil {
		return nil, err
	}
	return exec.Command("true"), nil
}

func (f *fakeBackend) Assistant(ctx context.Context) (*exec.Cmd, error) {
	f.rec("Assistant")
	if f.assistErr != nil {
		return nil, f.assistErr
	}
	return exec.Command("true"), nil
}

func (f *fakeBackend) NewSession(ctx context.Context, ref, harness string) (*model.Session, error) {
	f.rec("NewSession", ref, harness)
	f.write("NewSession")
	if err := chosen(f.sessErr, harness); err != nil {
		return nil, err
	}
	if harness == "antigravity" {
		return &model.Session{ID: 1, Name: "agy-1", Harness: harness}, nil
	}
	return &model.Session{ID: 1, Name: "claude-1"}, nil
}

// chosen is err, but nil for a *harness.ChoiceError once a harness h was
// chosen.
func chosen(err error, h string) error {
	var ce *harness.ChoiceError
	if h != "" && errors.As(err, &ce) {
		return nil
	}
	return err
}

func (f *fakeBackend) Resume(ctx context.Context, ref string) (int, error) {
	f.rec("Resume", ref)
	f.write("Resume")
	return 1, nil
}

// PlanStatus plans as app.PlanStatus does: a move to backlog or a close
// ends the task's sessions, and a close counts losses (f.losses).
func (f *fakeBackend) PlanStatus(ctx context.Context, ref string, to model.Status) (*app.StatusPlan, error) {
	f.rec("PlanStatus", ref, to)
	if f.planErr != nil {
		return nil, f.planErr
	}
	p := &app.StatusPlan{To: to}
	for _, v := range f.tasks {
		if v.Task.Slug != ref {
			continue
		}
		p.Task = v.Task
		if to == model.StatusBacklog || !to.Open() {
			p.Sessions = v.Sessions
		}
	}
	if !to.Open() {
		p.Repos = f.losses
	}
	return p, nil
}

func (f *fakeBackend) ChangeStatus(ctx context.Context, p *app.StatusPlan, force bool, out io.Writer) error {
	f.rec("ChangeStatus", p.Task.Slug, p.To, force)
	f.write("ChangeStatus")
	if f.changeOut != nil {
		f.changeOut(p, out)
	}
	return f.changeErr
}

func (f *fakeBackend) Resources(ctx context.Context, part resource.Part) (resource.Inventory, error) {
	f.parts = append(f.parts, part)
	return f.inv, f.invErr
}

func (f *fakeBackend) PlanRelease(ctx context.Context, ref string, level app.ReleaseLevel, o app.ReleaseOpts) (*app.ReleasePlan, error) {
	f.rec("PlanRelease", ref, level, o)
	if f.planRelease != nil {
		return f.planRelease(ref, level, o)
	}
	for _, t := range f.tasks {
		if t.Task.Slug == ref {
			return &app.ReleasePlan{Task: t.Task, Level: level, Opts: o}, nil
		}
	}
	return nil, fmt.Errorf("no task %q", ref)
}

func (f *fakeBackend) Release(ctx context.Context, p *app.ReleasePlan, out io.Writer) error {
	f.rec("Release", p.Task.Slug, p.Level)
	if f.releaseOut != nil {
		f.releaseOut(p, out)
	}
	return f.releaseErr
}

func (f *fakeBackend) PlanResource(ctx context.Context, op app.ResourceOp, objs []resource.Object) (*app.ResourcePlan, error) {
	f.rec("PlanResource", op, objs)
	if f.resPlanErr != nil {
		return nil, f.resPlanErr
	}
	return &app.ResourcePlan{Op: op, Objects: objs}, nil
}

func (f *fakeBackend) ResourceAction(ctx context.Context, p *app.ResourcePlan) (string, error) {
	f.rec("ResourceAction", p.Op, p.Objects)
	return f.resText, f.resErr
}

func (f *fakeBackend) PlanPrune(ctx context.Context) (*app.PrunePlan, error) {
	f.rec("PlanPrune")
	if f.prunePlanErr != nil {
		return nil, f.prunePlanErr
	}
	if f.prunePlan == nil {
		return &app.PrunePlan{}, nil
	}
	return f.prunePlan, nil
}

func (f *fakeBackend) Prune(ctx context.Context, p *app.PrunePlan) (*app.PruneResult, error) {
	f.rec("Prune", p)
	return f.pruneRes, f.pruneErr
}

func (f *fakeBackend) ResourceLogs(ctx context.Context, ref string, follow bool, tail int) ([]string, error) {
	f.rec("ResourceLogs", ref, follow, tail)
	if f.cmdErr != nil {
		return nil, f.cmdErr
	}
	return []string{"docker", "logs", "--follow", "--tail", fmt.Sprint(tail), ref}, nil
}

func (f *fakeBackend) ResourceShell(ctx context.Context, ref string, root bool) ([]string, error) {
	f.rec("ResourceShell", ref, root)
	if f.cmdErr != nil {
		return nil, f.cmdErr
	}
	return []string{"docker", "exec", "-it", ref, "sh"}, nil
}

func (f *fakeBackend) PR(ctx context.Context, ref string) ([]app.PRResult, error) {
	f.rec("PR", ref)
	f.write("PR")
	return []app.PRResult{{Repo: "api", URL: "https://example.com/pr/1"}, {Repo: "web", Skipped: true, Reason: "no commits"}}, nil
}

func (f *fakeBackend) Recover(ctx context.Context) (int, error) {
	f.rec("Recover")
	return 0, nil
}

func (f *fakeBackend) LockWorktrees(ctx context.Context) error { return f.lockErr }

func (f *fakeBackend) DirtyTasks(ctx context.Context) (map[int64]bool, error) {
	f.rec("DirtyTasks")
	if f.dirtyHang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if f.dirtyErr != nil {
		return nil, f.dirtyErr
	}
	out := map[int64]bool{}
	for id, d := range f.dirty {
		out[id] = d
	}
	return out, nil
}

func (f *fakeBackend) ProjectNames() ([]string, error) { return f.projects, nil }

func (f *fakeBackend) TaskDir(slug string) string { return "/tasks/" + slug }

func (f *fakeBackend) ProjectRepos(name string) ([]app.RepoArg, error) {
	f.rec("ProjectRepos", name)
	r, ok := f.projRepos[name]
	if !ok {
		return nil, fmt.Errorf("project %q not found", name)
	}
	return r, nil
}

func (f *fakeBackend) AvailableRepos(ctx context.Context) ([]string, error) {
	f.rec("AvailableRepos")
	return f.repos, nil
}

func (f *fakeBackend) RestartCheck(ctx context.Context, ref string) ([]string, error) {
	f.rec("RestartCheck", ref)
	if f.addBusy == nil {
		return nil, nil
	}
	return f.addBusy(), nil
}

// RestartTask refuses (as app.RestartTask) while addBusy reports something
// and the restart is not forced; else it resumed addRestart sessions.
func (f *fakeBackend) RestartTask(ctx context.Context, ref string, force bool) (app.RestartResult, error) {
	f.rec("RestartTask", ref, force)
	if f.addBusy != nil && !force {
		if running := f.addBusy(); len(running) > 0 {
			return app.RestartResult{}, &app.BusyError{Slug: ref, Running: running, Verb: "restart"}
		}
	}
	return app.RestartResult{Removed: true, Resumed: f.addRestart}, nil
}

func (f *fakeBackend) AddCheck(ctx context.Context, ref string, repos []app.RepoArg) ([]string, error) {
	f.rec("AddCheck", ref, repos)
	if f.addBusy == nil {
		return nil, nil
	}
	return f.addBusy(), nil
}

func (f *fakeBackend) AddRepos(ctx context.Context, ref string, repos []app.RepoArg, o app.AddOpts) (*app.AddResult, error) {
	f.rec("AddRepos", ref, repos, o.Force)
	if f.addBusy != nil && !o.Force {
		if running := f.addBusy(); len(running) > 0 {
			return nil, &app.BusyError{Slug: ref, Running: running}
		}
	}
	var task *app.TaskView
	for i := range f.tasks {
		if f.tasks[i].Task.Slug == ref {
			task = &f.tasks[i]
		}
	}
	if task == nil {
		return nil, fmt.Errorf("task %s not found", ref)
	}
	res := &app.AddResult{Restarted: f.addRestart}
	for _, r := range repos {
		if f.addOut != nil {
			f.addOut(r)
		}
		if err := f.addErr[r.Name]; err != nil {
			res.Failed = append(res.Failed, fmt.Errorf("%s: %w", r.Name, err))
			continue
		}
		task.Task.Repos = append(task.Task.Repos, model.TaskRepo{Name: r.Name, Mode: r.Mode})
		res.Added = append(res.Added, r)
	}
	t := task.Task
	res.Task = &t
	return res, nil
}

func (f *fakeBackend) RemoveCheck(ctx context.Context, ref string, names []string) ([]string, error) {
	f.rec("RemoveCheck", ref, names)
	if f.addBusy == nil {
		return nil, nil
	}
	return f.addBusy(), nil
}

// PlanRemove plans as app.PlanRemove does: each rw repo of names loses
// what f.losses has for it (nothing, if none).
func (f *fakeBackend) PlanRemove(ctx context.Context, ref string, names []string, adding int) (*app.RemovePlan, error) {
	f.rec("PlanRemove", ref, names, adding)
	p := &app.RemovePlan{}
	for _, v := range f.tasks {
		if v.Task.Slug == ref {
			p.Task = v.Task
		}
	}
	for _, r := range p.Task.Repos {
		if !slices.Contains(names, r.Name) {
			continue
		}
		p.Removing = append(p.Removing, r)
		if r.Mode != model.ModeRW {
			continue
		}
		l := app.RepoLoss{Repo: r.Name}
		for _, x := range f.losses {
			if x.Repo == r.Name {
				l = x
			}
		}
		p.Repos = append(p.Repos, l)
	}
	return p, nil
}

// RemoveRepos refuses (as app.RemoveRepos) while addBusy reports something
// and the restart is not forced; then fails with rmErr, if set.
func (f *fakeBackend) RemoveRepos(ctx context.Context, p *app.RemovePlan, o app.RemoveOpts) (*app.RemoveResult, error) {
	ref := p.Task.Slug
	var names []string
	for _, r := range p.Removing {
		names = append(names, r.Name)
	}
	f.rec("RemoveRepos", ref, names, o.Force, o.ForceRestart)
	if f.addBusy != nil && !o.ForceRestart {
		if running := f.addBusy(); len(running) > 0 {
			return nil, &app.BusyError{Slug: ref, Running: running, Verb: "remove"}
		}
	}
	var task *app.TaskView
	for i := range f.tasks {
		if f.tasks[i].Task.Slug == ref {
			task = &f.tasks[i]
		}
	}
	if task == nil {
		return nil, fmt.Errorf("task %s not found", ref)
	}
	if f.rmErr != nil {
		return nil, f.rmErr
	}
	res := &app.RemoveResult{Restarted: f.addRestart}
	for _, n := range names {
		for i, r := range task.Task.Repos {
			if r.Name == n {
				res.Removed = append(res.Removed, app.RepoArg{Name: n, Mode: r.Mode})
				task.Task.Repos = append(task.Task.Repos[:i:i], task.Task.Repos[i+1:]...)
				break
			}
		}
	}
	t := task.Task
	res.Task = &t
	return res, nil
}

func (f *fakeBackend) GetNotes(ctx context.Context, ref string) (string, error) {
	f.rec("GetNotes", ref)
	if f.notesErr != nil {
		return "", f.notesErr
	}
	return f.notesText[ref], nil
}

// SetNotes is a compare-and-set like the store's.
func (f *fakeBackend) SetNotes(ctx context.Context, ref, text, base string) (string, error) {
	f.rec("SetNotes", ref, text, base)
	if f.setErr != nil {
		return "", f.setErr
	}
	if cur := f.notesText[ref]; cur != base {
		return "", &model.NotesConflictError{Current: cur}
	}
	if f.notesText == nil {
		f.notesText = map[string]string{}
	}
	saved := model.SanitizeNotes(text)
	f.notesText[ref] = saved
	return saved, nil
}

func (f *fakeBackend) Rename(ctx context.Context, ref, title string) (*model.Task, error) {
	f.rec("Rename", ref, title)
	f.write("Rename")
	if f.renameErr != nil {
		return nil, f.renameErr
	}
	for i := range f.tasks {
		if f.tasks[i].Task.Slug == ref {
			f.tasks[i].Task.Title = title
			t := f.tasks[i].Task
			return &t, nil
		}
	}
	return nil, fmt.Errorf("task %s not found", ref)
}

var t0 = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

func tv(id int64, slug string, st model.Status, sessions ...model.Session) app.TaskView {
	return app.TaskView{
		Task: model.Task{
			ID: id, Slug: slug, Title: "Title of " + slug, Status: st, Branch: "atl/" + slug,
			PortOffset: int(id) * 100, Repos: []model.TaskRepo{{Name: "api", Mode: model.ModeRW, BaseBranch: "dev"}, {Name: "docs", Mode: model.ModeRO}},
			UpdatedAt: t0.Add(time.Duration(id) * time.Minute),
		},
		Sessions: sessions,
	}
}

// newTest returns a model over fb with ticks disabled and the list loaded.
func newTest(t *testing.T, fb *fakeBackend) (*Model, *[]tea.Msg) {
	t.Helper()
	return newTestWith(t, fb, nil)
}

// newTestWith is newTest with setup, if not nil, run on the model before
// it is sized and Init's commands (the list load, the update check) run.
func newTestWith(t *testing.T, fb *fakeBackend, setup func(*Model)) (*Model, *[]tea.Msg) {
	t.Helper()
	m := New(context.Background(), fb)
	m.sendOut = func(msg tea.Msg, _ string) { m.Update(msg) }
	m.now = func() time.Time { return t0.Add(time.Hour) }
	var scheduled []tea.Msg
	m.after = func(d time.Duration, msg tea.Msg) tea.Cmd {
		scheduled = append(scheduled, msg)
		return nil
	}
	if setup != nil {
		setup(m)
	}
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	drain(m, m.Init())
	return m, &scheduled
}

// drain runs cmd and feeds the resulting messages back into m until none
// are left. Exec messages (unexported) are dropped.
func drain(m *Model, cmd tea.Cmd) {
	pump(m, cmd, func(msg tea.Msg) bool {
		return strings.Contains(fmt.Sprintf("%T", msg), "execMsg")
	})
}

func key(m *Model, k string) {
	_, cmd := m.Update(keyMsg(k))
	drain(m, cmd)
}

// press sends key k and returns the resulting command without running it.
func press(m *Model, k string) tea.Cmd {
	_, cmd := m.Update(keyMsg(k))
	return cmd
}

// keyMsg is the key press k: a key name ("enter", "ctrl+s", "shift+tab",
// " " for space) or typed text (one event, as fast typing may deliver).
func keyMsg(k string) tea.KeyPressMsg {
	named := map[string]rune{
		"enter": tea.KeyEnter, "esc": tea.KeyEscape, "tab": tea.KeyTab, "up": tea.KeyUp,
		"down": tea.KeyDown, "left": tea.KeyLeft, "right": tea.KeyRight, "end": tea.KeyEnd,
		"home": tea.KeyHome, "backspace": tea.KeyBackspace, "pgdown": tea.KeyPgDown,
		"pgup": tea.KeyPgUp, "delete": tea.KeyDelete,
	}
	if k == " " || k == "space" {
		return tea.KeyPressMsg{Code: tea.KeySpace, Text: " "}
	}
	var mod tea.KeyMod
	name := k
	for _, p := range []struct {
		prefix string
		mod    tea.KeyMod
	}{{"ctrl+", tea.ModCtrl}, {"alt+", tea.ModAlt}, {"shift+", tea.ModShift}} {
		if rest, ok := strings.CutPrefix(name, p.prefix); ok && rest != "" {
			mod |= p.mod
			name = rest
		}
	}
	if code, ok := named[name]; ok {
		return tea.KeyPressMsg{Code: code, Mod: mod}
	}
	if mod != 0 && len([]rune(name)) == 1 {
		return tea.KeyPressMsg{Code: []rune(name)[0], Mod: mod}
	}
	return textKey(k)
}

// textKey is typed text s delivered as one key event.
func textKey(s string) tea.KeyPressMsg {
	rs := []rune(s)
	if len(rs) == 1 {
		return tea.KeyPressMsg{Code: rs[0], Text: s}
	}
	return tea.KeyPressMsg{Code: tea.KeyExtended, Text: s}
}

func typeText(m *Model, s string) {
	for _, r := range s {
		if r == ' ' {
			key(m, " ")
		} else {
			key(m, string(r))
		}
	}
}

func plainView(m *Model) string { return ansi.Strip(m.View().Content) }

// plainLines is ls without their styles.
func plainLines(ls []string) []string {
	out := make([]string, len(ls))
	for i, l := range ls {
		out[i] = ansi.Strip(l)
	}
	return out
}

func sampleTasks() []app.TaskView {
	return []app.TaskView{
		tv(1, "alpha", model.StatusActive),
		tv(2, "beta", model.StatusBacklog),
		tv(3, "gamma", model.StatusActive, model.Session{ID: 7, Name: "claude-7", State: model.StateWaiting, LastEventAt: t0.Add(58 * time.Minute)}),
		tv(4, "delta", model.StatusReview),
	}
}

func rowSlugs(m *Model) []string {
	var out []string
	for _, r := range m.rows {
		if r.header {
			out = append(out, "#"+string(r.status))
		} else {
			out = append(out, r.task.Task.Slug)
		}
	}
	return out
}

func TestGroupingAndClosedLimit(t *testing.T) {
	tasks := sampleTasks()
	for i := 0; i < 15; i++ {
		tasks = append(tasks, tv(int64(100+i), fmt.Sprintf("done-%02d", i), model.StatusDone))
		tasks = append(tasks, tv(int64(200+i), fmt.Sprintf("cxl-%02d", i), model.StatusCancelled))
	}
	rows := buildRows(tasks, "")
	var order []model.Status
	counts := map[model.Status]int{}
	for _, r := range rows {
		if r.header {
			order = append(order, r.status)
			continue
		}
		if r.task.Task.Status != r.status {
			t.Fatalf("task %s under %s", r.task.Task.Slug, r.status)
		}
		counts[r.status]++
	}
	if !reflect.DeepEqual(order, model.AllStatuses) {
		t.Fatalf("header order %v", order)
	}
	if counts[model.StatusDone] != 10 || counts[model.StatusCancelled] != 10 || counts[model.StatusActive] != 2 {
		t.Fatalf("counts %v", counts)
	}
	// most recent done tasks kept: done-14 .. done-05
	for _, r := range rows {
		if r.isTask() && r.status == model.StatusDone && r.task.Task.Slug < "done-05" {
			t.Fatalf("old done task %s shown", r.task.Task.Slug)
		}
	}
	m, _ := newTest(t, &fakeBackend{tasks: tasks})
	if !strings.Contains(plainView(m), "DONE 10/15") {
		t.Fatalf("header count missing:\n%s", plainView(m))
	}
}

func TestSelectionSkipsHeadersAndSurvivesReload(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks()}
	m, _ := newTest(t, fb)
	want := []string{"#backlog", "beta", "#active", "alpha", "gamma", "#review", "delta"}
	if got := rowSlugs(m); !reflect.DeepEqual(got, want) {
		t.Fatalf("rows %v", got)
	}
	if m.selected().Task.Slug != "beta" {
		t.Fatalf("initial selection %s", m.selected().Task.Slug)
	}
	key(m, "j")
	if m.selected().Task.Slug != "alpha" {
		t.Fatalf("after j: %s", m.selected().Task.Slug)
	}
	key(m, "down")
	key(m, "j")
	if m.selected().Task.Slug != "delta" {
		t.Fatalf("after 3 down: %s", m.selected().Task.Slug)
	}
	key(m, "j") // at the end: stays
	if m.selected().Task.Slug != "delta" {
		t.Fatal("moved past end")
	}
	key(m, "k")
	key(m, "up")
	key(m, "k")
	key(m, "k")
	if m.selected().Task.Slug != "beta" {
		t.Fatalf("after ups: %s", m.selected().Task.Slug)
	}

	// select gamma, then it moves to review: selection follows the ID
	key(m, "j")
	key(m, "j")
	fb.tasks[2].Task.Status = model.StatusReview
	drain(m, m.listCmd())
	if s := m.selected().Task.Slug; s != "gamma" {
		t.Fatalf("selection after reload: %s", s)
	}
	// gamma disappears: nearest task is selected
	fb.tasks = append(fb.tasks[:2], fb.tasks[3])
	drain(m, m.listCmd())
	if m.selected() == nil {
		t.Fatal("no selection after task vanished")
	}
	if s := m.selected().Task.Slug; s != "delta" {
		t.Fatalf("nearest after vanish: %s (rows %v)", s, rowSlugs(m))
	}
	// everything disappears
	fb.tasks = nil
	drain(m, m.listCmd())
	if m.selected() != nil || !strings.Contains(plainView(m), "no tasks") {
		t.Fatal("expected empty list")
	}
	key(m, "j")
	// every task key says so, and does nothing else
	for _, k := range []string{"enter", "s", "S", "r", "d", "c", "p", "a", "m", "t", "D", "1", "2", "3", "4", "5"} {
		m.setStatus("")
		n := len(fb.calls)
		key(m, k)
		if m.mode != modeNormal || m.status != "no task selected" || len(fb.calls) != n || len(m.busy) != 0 {
			t.Errorf("%s without selection: mode %d status %q calls %+v busy %v", k, m.mode, m.status, fb.calls[n:], m.busy)
		}
	}
}

func TestFilter(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks()}
	fb.tasks[3].Task.Title = "Fix the LOGIN page"
	m, _ := newTest(t, fb)
	key(m, "/")
	typeText(m, "login")
	if got := rowSlugs(m); !reflect.DeepEqual(got, []string{"#review", "delta"}) {
		t.Fatalf("filtered rows %v", got)
	}
	key(m, "enter")
	if m.mode != modeNormal || m.filter != "login" {
		t.Fatalf("enter did not apply: mode %d filter %q", m.mode, m.filter)
	}
	drain(m, m.listCmd()) // filter survives reload
	if len(m.rows) != 2 {
		t.Fatalf("rows after reload %v", rowSlugs(m))
	}
	key(m, "esc")
	if m.filter != "" || len(m.rows) != 7 {
		t.Fatalf("esc did not clear: %q %v", m.filter, rowSlugs(m))
	}
	key(m, "/")
	typeText(m, "AMM") // gamma, case-insensitive
	if got := rowSlugs(m); !reflect.DeepEqual(got, []string{"#active", "gamma"}) {
		t.Fatalf("rows %v", got)
	}
	key(m, "esc")
	if m.filter != "" || m.mode != modeNormal || len(m.rows) != 7 {
		t.Fatal("esc in filter mode did not clear")
	}
}

func TestWaitingMarkerAndHighlight(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks()}
	fb.tasks[0].Sessions = []model.Session{{ID: 3, Name: "claude-3", State: model.StateEnded, LastEventAt: t0}}
	m, _ := newTest(t, fb)
	v := plainView(m)
	if !strings.Contains(v, "● Title of gamma") {
		t.Fatalf("no waiting marker:\n%s", v)
	}
	if strings.Contains(v, "● Title of alpha") || strings.Contains(v, "● Title of beta") {
		t.Fatalf("marker on non-waiting task:\n%s", v)
	}
	key(m, "j")
	key(m, "j") // gamma
	v = plainView(m)
	if !strings.Contains(v, "claude-7") {
		t.Fatalf("session line missing:\n%s", v)
	}
	raw := m.View().Content
	var line string
	for _, l := range strings.Split(raw, "\n") {
		if strings.Contains(ansi.Strip(l), "claude-7") {
			line = l
		}
	}
	if line == "" {
		t.Fatal("no session line")
	}
	right := line[strings.Index(line, "│"):]
	if waitStyle.Render("x") != "x" && right == ansi.Strip(right) {
		t.Fatalf("waiting session not styled: %q", line)
	}
	// state and age on the session line itself: "waiting" and "2m" are
	// also in the top bar, the legend and the list
	for _, s := range []string{"waiting", "2m", "needs you"} {
		if !strings.Contains(ansi.Strip(line), s) {
			t.Fatalf("session line lacks %q: %q", s, ansi.Strip(line))
		}
	}
	// details pane
	for _, s := range []string{"slug", "atl/gamma", "+300", "/tasks/gamma", "rw  api   ← dev", "ro  docs"} {
		if !strings.Contains(v, s) {
			t.Errorf("details missing %q:\n%s", s, v)
		}
	}
}

func TestDirtyRepoShown(t *testing.T) {
	fb := &fakeBackend{tasks: []app.TaskView{tv(1, "alpha", model.StatusActive)}}
	fb.tasks[0].Task.Repos[0].Name = "dirtyrepo"
	m, _ := newTest(t, fb)
	drain(m, m.detailCmd(1, "alpha", false))
	if !strings.Contains(plainView(m), "rw  dirtyrepo *") {
		t.Fatalf("dirty marker missing:\n%s", plainView(m))
	}
}

// TestDetailRefreshPeeks: the periodic detail read peeks (notes, sessions:
// no git) and keeps the repos' state the last Get found; each finished
// dirty check reads the selected open task's repos again (Get), as do a
// new selection and reload.
func TestDetailRefreshPeeks(t *testing.T) {
	fb := &fakeBackend{tasks: []app.TaskView{tv(1, "alpha", model.StatusActive), tv(2, "omega", model.StatusDone),
		tv(3, "rofs", model.StatusActive)}, notesText: map[string]string{}}
	fb.tasks[0].Task.Repos[0].Name = "dirtyrepo"
	fb.tasks[1].Task.Repos[0].Name = "gonerepo"
	fb.tasks[2].Task.Repos = fb.tasks[2].Task.Repos[1:] // ro only
	m, sched := newTest(t, fb)
	selectSlug(t, m, "alpha")
	drain(m, m.selectionChanged())
	for _, msg := range *sched {
		if msg, ok := msg.(selTickMsg); ok {
			drain(m, func() tea.Msg { return msg })
		}
	}
	if fb.count("Get") != 1 || m.selPending || m.detailRepos || !strings.Contains(plainView(m), "rw  dirtyrepo *") {
		t.Fatalf("selection: %d gets, pending %v:\n%s", fb.count("Get"), m.selPending, plainView(m))
	}
	clock := m.now()
	tick := func(d time.Duration) {
		t.Helper()
		clock = clock.Add(d)
		m.now = func() time.Time { return clock }
		_, cmd := m.Update(listTickMsg{})
		drain(m, cmd)
	}
	// ticks past detailEvery peek: fresh notes, the dirty mark kept
	fb.notesText["alpha"] = "a fresh note"
	tick(detailEvery + time.Second)
	tick(detailEvery + time.Second)
	if fb.count("Get") != 1 || fb.count("Peek") != 2 {
		t.Fatalf("ticks: %d gets, %d peeks", fb.count("Get"), fb.count("Peek"))
	}
	if v := plainView(m); !strings.Contains(v, "rw  dirtyrepo *") || !strings.Contains(v, "a fresh note") {
		t.Fatalf("after peeks:\n%s", v)
	}
	// a repo the last Get did not see shows without state until the next
	fb.tasks[0].Task.Repos = append(fb.tasks[0].Task.Repos, model.TaskRepo{Name: "gonerepo", Mode: model.ModeRW})
	tick(detailEvery + time.Second)
	if v := plainView(m); !strings.Contains(v, "rw  dirtyrepo *") || !strings.Contains(v, "rw  gonerepo") ||
		strings.Contains(v, "missing") {
		t.Fatalf("new repo after a peek:\n%s", v)
	}
	// a finished dirty check reads the repos again, once
	drain(m, func() tea.Msg { return dirtyMsg{dirty: map[int64]bool{1: true}} })
	if c := fb.last("Get"); fb.count("Get") != 2 || c.args[0] != "alpha" || m.detailRepos {
		t.Fatalf("dirty check: %d gets", fb.count("Get"))
	}
	if v := plainView(m); !strings.Contains(v, "missing") {
		t.Fatalf("after the dirty check's Get:\n%s", v)
	}
	tick(time.Second)
	if fb.count("Get") != 2 || fb.count("Peek") != 3 {
		t.Fatalf("tick after the dirty check: %d gets, %d peeks", fb.count("Get"), fb.count("Peek"))
	}
	// a failed dirty check does not
	drain(m, func() tea.Msg { return dirtyMsg{err: errors.New("boom")} })
	if fb.count("Get") != 2 {
		t.Fatalf("failed dirty check: %d gets", fb.count("Get"))
	}
	// one finishing while a read is in flight: the next tick, even within
	// detailEvery, reads the repos
	inflight := m.detailCmd(1, "alpha", true)
	drain(m, func() tea.Msg { return dirtyMsg{} })
	if fb.count("Get") != 2 || !m.detailRepos {
		t.Fatalf("dirty check over a read in flight: %d gets, detailRepos %v", fb.count("Get"), m.detailRepos)
	}
	drain(m, inflight)
	tick(time.Millisecond)
	if fb.count("Get") != 3 || m.detailRepos {
		t.Fatalf("tick after it: %d gets, detailRepos %v", fb.count("Get"), m.detailRepos)
	}
	// reload reads the repos
	drain(m, m.reload())
	if fb.count("Get") != 4 {
		t.Fatalf("reload: %d gets", fb.count("Get"))
	}
	// closed, or without a rw repo: the dirty check reads nothing
	for _, slug := range []string{"omega", "rofs"} {
		selectSlug(t, m, slug)
		*sched = nil
		drain(m, m.selectionChanged())
		drain(m, func() tea.Msg { return (*sched)[0] })
		gets := fb.count("Get")
		if c := fb.last("Get"); c.args[0] != slug {
			t.Fatalf("selection of %s: %+v", slug, c)
		}
		drain(m, func() tea.Msg { return dirtyMsg{} })
		if fb.count("Get") != gets || m.detailRepos {
			t.Fatalf("dirty check with %s: %d → %d gets", slug, gets, fb.count("Get"))
		}
	}
}

// TestStatusKeys: keys 1-5 plan the change, then carry it out at once
// when it asks nothing (only the status changes, or nothing runs to stop);
// a close, and backlog with something running, ask first (confirmed
// here). A busy task refuses them.
func TestStatusKeys(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks()}
	m, _ := newTest(t, fb)
	key(m, "j") // alpha (active)
	if m.selected().Task.Slug != "alpha" || model.AllStatuses[1] != model.StatusActive {
		t.Fatalf("selected %s; key 2 is %s", m.selected().Task.Slug, model.AllStatuses[1])
	}
	// the status the task has already: nothing to do
	m.setStatus("")
	key(m, "2")
	if fb.count("PlanStatus") != 0 || m.status != "" || len(m.busy) != 0 {
		t.Fatalf("same status: %d calls, status %q, busy %v", fb.count("PlanStatus"), m.status, m.busy)
	}
	for i, st := range model.AllStatuses {
		if st == model.StatusActive {
			continue
		}
		n := fb.count("ChangeStatus")
		key(m, fmt.Sprint(i+1))
		if p := fb.last("PlanStatus"); p.args[0] != "alpha" || p.args[1] != st {
			t.Fatalf("key %d: plan %+v", i+1, p)
		}
		if !st.Open() {
			if m.mode != modeConfirm {
				t.Fatalf("key %d: a close asks nothing", i+1)
			}
			key(m, "enter")
		}
		c := fb.last("ChangeStatus")
		if fb.count("ChangeStatus") != n+1 || c.args[0] != "alpha" || c.args[1] != st || c.args[2] != false {
			t.Fatalf("key %d: %d calls, last %+v", i+1, fb.count("ChangeStatus")-n, c)
		}
		if want := "alpha → " + string(st); m.status != want || m.statusErr {
			t.Fatalf("key %d: status %q, want %q", i+1, m.status, want)
		}
	}
	if m.selected().Task.Slug != "alpha" {
		t.Fatal("selection lost")
	}
	// a busy task refuses every status key
	m.busy[1] = "pr alpha"
	n := fb.count("PlanStatus")
	for i := range model.AllStatuses {
		m.setStatus("")
		key(m, fmt.Sprint(i+1))
		if fb.count("PlanStatus") != n || m.status != "busy: pr alpha…" || m.busy[1] != "pr alpha" {
			t.Fatalf("key %d while busy: %d calls, status %q, busy %v", i+1, fb.count("PlanStatus")-n, m.status, m.busy)
		}
	}
	delete(m.busy, 1)

	// backlog with sessions running asks first; a plan error is shown
	key(m, "j") // gamma, a session waiting
	key(m, "1")
	if m.mode != modeConfirm || !strings.Contains(plainView(m), "end 1 session: claude-7 (they can be resumed)") {
		t.Fatalf("backlog of a running task:\n%s", plainView(m))
	}
	key(m, "esc")
	if m.mode != modeNormal || m.status != "gamma stays active" {
		t.Fatalf("esc: mode %d, status %q", m.mode, m.status)
	}
	fb.planErr = errors.New("boom")
	key(m, "4")
	if m.mode != modeNormal || !m.statusErr || m.status != "status: boom" {
		t.Fatalf("plan error: mode %d status %q", m.mode, m.status)
	}
}

// TestStatusChangePanel: a status change runs in the background, its
// steps and warnings shown in the task's panel as they come, while the
// TUI goes on: the task refuses a second change, another task's change
// runs meanwhile. Its end stays in the panel and shows on the status
// line; an error (the plan's too) shows there whole, and pressing the key
// again plans afresh.
func TestStatusChangePanel(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks()}
	m, _ := newTest(t, fb)
	key(m, "j") // alpha (active, nothing runs): backlog asks nothing
	var during string
	fb.changeOut = func(p *app.StatusPlan, out io.Writer) {
		fmt.Fprintf(out, "%s: end its sessions\n", p.Task.Slug)
		fmt.Fprintf(out, "warning: task %s: kept its notes\n", p.Task.Slug)
		if p.Task.Slug == "alpha" {
			during = plainView(m)
		}
	}
	_, change := m.Update(press(m, "1")()) // the plan is back: the change starts
	if m.busy[1] != "status alpha" || m.mode != modeNormal {
		t.Fatalf("change not started: busy %v mode %d", m.busy, m.mode)
	}
	if v := plainView(m); !strings.Contains(v, "Status → backlog") || !strings.Contains(v, "changing…") {
		t.Fatalf("running change not in the panel:\n%s", v)
	}
	key(m, "2")
	if fb.count("PlanStatus") != 1 || m.status != "busy: status alpha…" {
		t.Fatalf("second change of a busy task: %d plans, status %q", fb.count("PlanStatus"), m.status)
	}
	key(m, "j")
	key(m, "j") // delta
	key(m, "2")
	if c := fb.last("ChangeStatus"); c == nil || c.args[0] != "delta" || m.status != "delta → active" || m.busy[1] == "" {
		t.Fatalf("other task's change: %+v, status %q, busy %v", c, m.status, m.busy)
	}
	key(m, "k")
	key(m, "k") // alpha again
	drain(m, change)
	for _, want := range []string{"alpha: end its sessions", "warning: task alpha: kept its notes"} {
		if !strings.Contains(during, want) || !strings.Contains(plainView(m), want) {
			t.Fatalf("%q not in the panel while it ran and after:\n%s\n%s", want, during, plainView(m))
		}
	}
	if v := plainView(m); !strings.Contains(v, "✓ changed") || m.status != "alpha → backlog" || !m.statusOK || len(m.busy) != 0 {
		t.Fatalf("after: status %q, busy %v\n%s", m.status, m.busy, v)
	}

	fb.changeOut = nil
	fb.changeErr = errors.New("task alpha → backlog: remove what it has on Docker: Cannot connect to the Docker daemon (it stays active)")
	key(m, "1")
	v := plainView(m)
	if !strings.Contains(v, "✗ task alpha → backlog: remove what it has on Docker:") || !strings.Contains(v, "(it stays active)") ||
		strings.Contains(v, "kept its notes") || !m.statusErr || m.status != "status: "+fb.changeErr.Error() {
		t.Fatalf("error: status %q\n%s", m.status, v)
	}
	fb.changeErr = nil
	fb.planErr = errors.New("task alpha cannot be closed: repo api: its worktree /w/api cannot be checked")
	key(m, "d")
	if v := plainView(m); !strings.Contains(v, "Status → done") || !strings.Contains(v, "✗ task alpha cannot be closed: repo api: its worktree") ||
		m.status != "status: "+fb.planErr.Error() || fb.count("PlanStatus") != 4 {
		t.Fatalf("plan error: status %q\n%s", m.status, v)
	}
}

const lossLine = "There is work that is not committed or not pushed. It will be deleted."

// TestCloseDialog: d/c plan the close, then open a dialog that enter
// confirms; nothing lost, it has no box and closes without force.
func TestCloseDialog(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks(), losses: []app.RepoLoss{{Repo: "api"}}}
	m, _ := newTest(t, fb)
	key(m, "d")
	if c := fb.last("PlanStatus"); c == nil || c.args[0] != "beta" || c.args[1] != model.StatusDone {
		t.Fatalf("no plan: %+v", fb.calls)
	}
	v := plainView(m)
	for _, want := range []string{`Close "Title of beta" as done?`, "• delete its worktrees, branch and task dir",
		"api  nothing uncommitted or unpushed", "enter confirm   esc cancel", "enter confirm  esc/n cancel"} {
		if !strings.Contains(v, want) {
			t.Fatalf("dialog misses %q:\n%s", want, v)
		}
	}
	if m.mode != modeConfirm || strings.Contains(v, lossLine) || strings.Contains(v, "[ ]") {
		t.Fatalf("clean dialog: mode %d\n%s", m.mode, v)
	}
	// stray keys (y too) do nothing
	for _, k := range []string{"y", "Y", "F", "x", "q", " "} {
		key(m, k)
	}
	if fb.count("ChangeStatus") != 0 || m.mode != modeConfirm || strings.Contains(plainView(m), "[x]") {
		t.Fatalf("stray keys: mode %d calls %+v", m.mode, fb.calls)
	}
	key(m, "enter")
	c := fb.last("ChangeStatus")
	if c == nil || c.args[0] != "beta" || c.args[1] != model.StatusDone || c.args[2] != false || fb.count("ChangeStatus") != 1 {
		t.Fatalf("change call %+v", fb.calls)
	}
	if m.mode != modeNormal || m.status != "beta → done" {
		t.Fatalf("after done: mode %d status %q", m.mode, m.status)
	}

	// esc and n close the dialog
	for _, k := range []string{"esc", "n"} {
		key(m, "d")
		key(m, k)
		if m.mode != modeNormal || m.confirm != nil || fb.count("ChangeStatus") != 1 || m.status != "beta stays backlog" {
			t.Fatalf("%s: mode %d status %q", k, m.mode, m.status)
		}
	}

	// c: the same dialog, for cancelled
	key(m, "c")
	if v := plainView(m); !strings.Contains(v, `Close "Title of beta" as cancelled?`) {
		t.Fatalf("cancel dialog:\n%s", v)
	}
	key(m, "enter")
	if c := fb.last("ChangeStatus"); c == nil || c.args[1] != model.StatusCancelled || c.args[2] != false {
		t.Fatalf("cancel call %+v", c)
	}
}

// TestCloseDialogLines pins the dialog's text, with nothing lost (no box)
// and with work lost.
func TestCloseDialogLines(t *testing.T) {
	plan := func(design app.RepoLoss) *app.StatusPlan {
		return &app.StatusPlan{Task: model.Task{Slug: "beta", Title: "Beta", Branch: "atl/beta", Status: model.StatusActive}, To: model.StatusDone,
			Repos: []app.RepoLoss{{Repo: "api"}, design}}
	}
	head := []string{`Close "Beta" as done?`, "", "• delete its worktrees, branch and task dir", "",
		"api     nothing uncommitted or unpushed"}
	c := &confirmState{id: 2, slug: "beta", plan: plan(app.RepoLoss{Repo: "design"})}
	want := slices.Concat(head, []string{"design  nothing uncommitted or unpushed", "", "enter confirm   esc cancel"})
	if got := plainLines(c.lines(80, 20)); !reflect.DeepEqual(got, want) {
		t.Fatalf("clean dialog:\n%s", strings.Join(got, "\n"))
	}
	c = &confirmState{id: 2, slug: "beta", plan: plan(app.RepoLoss{Repo: "design", Uncommitted: 2, Unpushed: 1}), unticked: true}
	want = slices.Concat(head, []string{"design  2 uncommitted files · 1 unpushed commit", "", lossLine, "",
		"[ ] Delete these changes", "Tick the box with space to confirm.", "", "space tick/untick   enter confirm   esc cancel"})
	lines := c.lines(80, 20)
	if got := plainLines(lines); !reflect.DeepEqual(got, want) {
		t.Fatalf("dirty dialog:\n%s", strings.Join(got, "\n"))
	}
	if lines[7] != errStyle.Bold(true).Render(lossLine) {
		t.Fatalf("warning line not in the error style: %q", lines[7])
	}

	// narrow: a bullet's and a repo's lines that wrap start under their text
	want = []string{`Close "Beta" as done?`, "", "• delete its worktrees,", "  branch and task dir", "",
		"api     nothing", "        uncommitted or", "        unpushed",
		"design  2 uncommitted", "        files · 1 unpushed", "        commit"}
	if got := plainLines(c.lines(26, 40)); !reflect.DeepEqual(got[:len(want)], want) {
		t.Fatalf("narrow dialog:\n%s", strings.Join(got, "\n"))
	}
	// a repo name that leaves its loss too little room: no hang, the line
	// wraps whole
	c = &confirmState{plan: &app.StatusPlan{Task: model.Task{Status: model.StatusActive}, To: model.StatusDone,
		Repos: []app.RepoLoss{{Repo: "frontend-dashboard-service", Uncommitted: 3, Unpushed: 2}, {Repo: "api"}}}}
	want = []string{"frontend-dashboard-service  3", "uncommitted files · 2 unpushed", "commits",
		"api", "nothing uncommitted or unpushed"}
	if got := plainLines(c.lines(34, 40)); !reflect.DeepEqual(got[5:5+len(want)], want) {
		t.Fatalf("wide repo name:\n%s", strings.Join(got, "\n"))
	}
}

// TestCloseDialogSmall: on a short terminal the dialog keeps its box at
// the bottom, the keys under it, and its text scrolls (↑/↓, k/j) between
// them, a line saying where it is.
func TestCloseDialogSmall(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks(), losses: []app.RepoLoss{{Repo: "api", Uncommitted: 1}, {Repo: "web"}, {Repo: "docs"}}}
	m, _ := newTest(t, fb)
	m.Update(tea.WindowSizeMsg{Width: 50, Height: 12})
	key(m, "d")
	v := plainView(m)
	if !fits(t, v, 50, 12, "short dialog") || !strings.Contains(v, `Close "Title of beta" as done?`) ||
		!strings.Contains(v, "[ ] Delete these changes") || !strings.Contains(v, "space tick/untick") || !strings.Contains(v, "↑/↓ 1-") {
		t.Fatalf("short dialog:\n%s", v)
	}
	for range 20 {
		key(m, "j")
	}
	v = plainView(m)
	if strings.Contains(v, `Close "Title of beta"`) || !strings.Contains(v, lossLine[len(lossLine)-10:]) || !strings.Contains(v, "[ ] Delete these changes") {
		t.Fatalf("scrolled to the end:\n%s", v)
	}
	key(m, "up")
	if m.confirm.scroll == 0 || m.confirm.scroll >= 20 {
		t.Fatalf("scroll %d: not kept in range", m.confirm.scroll)
	}
	key(m, "k")
	key(m, "home") // not a scroll key: nothing
	key(m, " ")
	key(m, "enter")
	if c := fb.last("ChangeStatus"); c == nil || c.args[2] != true {
		t.Fatalf("not confirmed with the box ticked: %+v", fb.calls)
	}
	// too short for any text: the box alone
	c := &confirmState{plan: &app.StatusPlan{To: model.StatusDone, Repos: fb.losses}}
	if got := plainLines(c.lines(40, 1)); !reflect.DeepEqual(got, []string{"[ ] Delete these changes"}) {
		t.Fatalf("one line: %q", got)
	}
	// two lines, no box: the keys go (the help line has them), the text
	// still scrolls from the question
	c = &confirmState{plan: &app.StatusPlan{Task: model.Task{Title: "Beta", Status: model.StatusActive}, To: model.StatusDone, Repos: []app.RepoLoss{{Repo: "api"}}}}
	if got := plainLines(c.lines(60, 2)); !reflect.DeepEqual(got, []string{`Close "Beta" as done?`, "↑/↓ 1-1 of 3"}) {
		t.Fatalf("two lines: %q", got)
	}
}

// TestCloseDialogLoss: work lost adds the warning line, and confirming
// that dialog closes with force; a refusal is shown as an error.
func TestCloseDialogLoss(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks(), losses: []app.RepoLoss{{Repo: "api", Unpushed: 3}}}
	m, _ := newTest(t, fb)
	for _, k := range []string{"d", "c"} {
		key(m, k)
		v := plainView(m)
		if m.mode != modeConfirm || !strings.Contains(v, lossLine) || !strings.Contains(v, "[ ] Delete these changes") ||
			!strings.Contains(v, "api  3 unpushed commits") {
			t.Fatalf("%s: dirty dialog:\n%s", k, v)
		}
		closes := fb.count("ChangeStatus")
		key(m, "enter")
		key(m, "y")
		if fb.count("ChangeStatus") != closes || m.mode != modeConfirm {
			t.Fatalf("%s: closed without the box ticked", k)
		}
		key(m, " ")
		key(m, "enter")
		if c := fb.last("ChangeStatus"); c == nil || c.args[2] != true || fb.count("ChangeStatus") != closes+1 {
			t.Fatalf("%s: not forced: %+v", k, fb.calls)
		}
	}

	fb.changeErr = errors.New("task beta → done: api: 1 uncommitted file; nothing was deleted (it stays backlog)")
	key(m, "d")
	key(m, " ")
	key(m, "enter")
	if m.mode != modeNormal || m.confirm != nil || !m.statusErr || !strings.Contains(m.status, "nothing was deleted") {
		t.Fatalf("refusal: mode %d status %q", m.mode, m.status)
	}
}

func TestNewTaskForm(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks(), projects: []string{"shop", "site"}, repos: []string{"api", "docs", "web"},
		projRepos: map[string][]app.RepoArg{"site": {{Name: "web", Mode: model.ModeRW}, {Name: "docs", Mode: model.ModeRO}}}}
	m, _ := newTest(t, fb)
	key(m, "n")
	if m.mode != modeForm {
		t.Fatal("no form")
	}
	typeText(m, "Add login")
	key(m, "enter")
	key(m, "s")
	key(m, "tab") // completes s → shop
	if v := m.form.inputs[fieldProject].Value(); v != "shop" {
		t.Fatalf("project after tab %q", v)
	}
	key(m, "tab")
	if v := m.form.inputs[fieldProject].Value(); v != "site" {
		t.Fatalf("project after 2nd tab %q", v)
	}
	if !strings.Contains(plainView(m), "projects: shop, site") {
		t.Fatalf("no project hint:\n%s", plainView(m))
	}
	// site's repos are preselected with the project's modes
	if got := summary(m.form.repos); got != "web(rw) docs(ro)" || m.form.preProject != "site" {
		t.Fatalf("preselection %q (pre %q); calls %v", got, m.form.preProject, fb.calls)
	}
	if fb.count("ProjectRepos") != 2 { // shop (unknown to the fake) then site
		t.Fatalf("ProjectRepos calls: %d", fb.count("ProjectRepos"))
	}
	key(m, "enter") // → Repos
	if !strings.Contains(plainView(m), "Repos       web(rw) docs(ro)") {
		t.Fatalf("repos field:\n%s", plainView(m))
	}
	key(m, "enter") // opens the picker
	if m.mode != modePicker || m.picker == nil {
		t.Fatalf("picker not open: mode %d", m.mode)
	}
	v := plainView(m)
	for _, want := range []string{"[rw] web", "[ro] docs", "[  ] api", "selected: web(rw) docs(ro)"} {
		if !strings.Contains(v, want) {
			t.Fatalf("picker lacks %q:\n%s", want, v)
		}
	}
	key(m, " ") // api (highlighted first) → rw
	key(m, "down")
	key(m, " ") // docs ro → none
	typeText(m, "we")
	key(m, " ") // web rw → ro
	key(m, "enter")
	if m.mode != modeForm || summary(m.form.repos) != "web(ro) api(rw)" {
		t.Fatalf("after picker: mode %d repos %q", m.mode, summary(m.form.repos))
	}
	// confirming moves on to Base: enter does not reopen the picker
	if m.form.focus != fieldBase {
		t.Fatalf("focus after confirm: %d", m.form.focus)
	}
	key(m, "up")
	// esc in the picker keeps the previous selection (and Repos focused)
	key(m, " ")
	key(m, " ")
	key(m, "esc")
	if m.mode != modeForm || summary(m.form.repos) != "web(ro) api(rw)" || m.form.focus != fieldRepos {
		t.Fatalf("after esc: mode %d repos %q focus %d", m.mode, summary(m.form.repos), m.form.focus)
	}
	key(m, "down") // Base: auto by default, toggled by right/space/left
	if v := plainView(m); !strings.Contains(v, "● auto (dev → develop → default)") || !strings.Contains(v, "auto = origin/dev → develop → default branch;") {
		t.Fatalf("base field:\n%s", v)
	}
	key(m, "right")
	if !m.form.prodBase || !strings.Contains(plainView(m), "● production patch (default branch)") {
		t.Fatalf("right did not toggle:\n%s", plainView(m))
	}
	key(m, " ")
	if m.form.prodBase {
		t.Fatal("space did not toggle back")
	}
	key(m, "left")
	if !m.form.prodBase || m.form.focus != fieldBase {
		t.Fatalf("left: prod %v focus %d", m.form.prodBase, m.form.focus)
	}
	key(m, "enter") // enter advances to Description without toggling
	if !m.form.prodBase || m.form.focus != fieldDesc {
		t.Fatalf("enter: prod %v focus %d", m.form.prodBase, m.form.focus)
	}
	typeText(m, "the description")
	key(m, "ctrl+b")
	key(m, "enter") // focus backlog
	key(m, "enter") // submit
	c := fb.last("NewTask")
	if c == nil {
		t.Fatalf("no NewTask call; form err %q", m.form.err)
	}
	want := app.NewTaskOpts{
		Title: "Add login", Project: "site", Description: "the description", Backlog: true, ExactRepos: true,
		Base:  model.BaseDefault,
		Repos: []app.RepoArg{{Name: "web", Mode: model.ModeRO}, {Name: "api", Mode: model.ModeRW}},
	}
	if got := c.args[0].(app.NewTaskOpts); !reflect.DeepEqual(got, want) {
		t.Fatalf("opts\n got %+v\nwant %+v", got, want)
	}
	if m.mode != modeNormal || !strings.Contains(m.status, "created add-login") {
		t.Fatalf("after submit: mode %d status %q", m.mode, m.status)
	}
}

// The project preselection is replaced when the project changes, manual
// picks are kept, and a project left alone (not yet loaded) is sent as is.
func TestNewTaskFormProjectSwitch(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks(), projects: []string{"shop", "site"}, repos: []string{"api", "docs", "lib", "web"},
		projRepos: map[string][]app.RepoArg{
			"shop": {{Name: "api", Mode: model.ModeRW}, {Name: "lib", Mode: model.ModeRO}},
			"site": {{Name: "web", Mode: model.ModeRW}},
		}}
	m, _ := newTest(t, fb)
	key(m, "n")
	typeText(m, "T")
	key(m, "down")
	key(m, "down") // Repos
	key(m, " ")    // picker
	typeText(m, "docs")
	key(m, " ")
	key(m, "enter") // → Description
	key(m, "up")
	key(m, "up") // Project
	typeText(m, "shop")
	if got := summary(m.form.repos); got != "api(rw) lib(ro) docs(rw)" {
		t.Fatalf("shop preselect: %q", got)
	}
	for range "shop" {
		key(m, "backspace")
	}
	typeText(m, "site")
	if got := summary(m.form.repos); got != "web(rw) docs(rw)" {
		t.Fatalf("site preselect: %q", got)
	}
	key(m, "ctrl+u") // textinput: clear the field → preselection dropped
	if got := summary(m.form.repos); got != "docs(rw)" || m.form.preProject != "" {
		t.Fatalf("cleared project: %q", got)
	}
	key(m, "down")
	key(m, "down")
	key(m, "down")
	key(m, "down")
	key(m, "enter")
	c := fb.last("NewTask")
	want := app.NewTaskOpts{Title: "T", Repos: []app.RepoArg{{Name: "docs", Mode: model.ModeRW}}}
	if c == nil || !reflect.DeepEqual(c.args[0].(app.NewTaskOpts), want) {
		t.Fatalf("opts %+v; err %q", c, m.lastForm.err)
	}

	// Project typed but its repos never loaded (no picker selection): sent
	// as the project alone, so NewTask uses the project's repos.
	fb.projRepos = nil
	m.lastForm = nil
	key(m, "n")
	typeText(m, "U")
	key(m, "down")
	typeText(m, "shop") // load fails: not preselected
	if !strings.Contains(plainView(m), "project \"shop\" not found") {
		t.Fatalf("project error not shown:\n%s", plainView(m))
	}
	key(m, "down")
	key(m, "down")
	key(m, "down")
	key(m, "down")
	key(m, "enter")
	if c := fb.last("NewTask"); c == nil || c.args[0].(app.NewTaskOpts).Title != "U" {
		t.Fatalf("NewTask not called: %q", m.form.err)
	}
}

func TestNewTaskFormValidation(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks(), repos: []string{"api"}, projects: []string{"shop"},
		projRepos: map[string][]app.RepoArg{"shop": {{Name: "api", Mode: model.ModeRW}}}}
	m, _ := newTest(t, fb)
	key(m, "n")
	for i := 0; i < numFields-1; i++ {
		key(m, "down")
	}
	key(m, "enter") // submit with empty title
	if fb.count("NewTask") != 0 || !strings.Contains(m.form.err, "title") {
		t.Fatalf("empty title: err %q", m.form.err)
	}
	for i := 0; i < numFields-1; i++ {
		key(m, "up")
	}
	typeText(m, "T")
	for i := 0; i < numFields-1; i++ {
		key(m, "down")
	}
	key(m, "enter") // no repos, no project
	if fb.count("NewTask") != 0 || m.mode != modeForm || !strings.Contains(plainView(m), "pick at least one repo") {
		t.Fatalf("no repos: calls %v err %q", fb.calls, m.form.err)
	}
	// a preselected project whose repos were all deselected
	for i := fieldBacklog; i > fieldProject; i-- {
		key(m, "up")
	}
	typeText(m, "shop")
	key(m, "down")
	key(m, "enter") // picker
	key(m, " ")     // api rw → ro
	key(m, " ")     // → none
	key(m, "enter")
	key(m, "down")
	key(m, "down")
	key(m, "enter")
	if fb.count("NewTask") != 0 || !strings.Contains(m.form.err, "no repos selected") {
		t.Fatalf("deselected all: err %q", m.form.err)
	}
	key(m, "esc")
	if m.mode != modeNormal || fb.count("NewTask") != 0 {
		t.Fatal("esc did not cancel")
	}
}

func manyRepos(n int) []string {
	var out []string
	for i := 0; i < n; i++ {
		out = append(out, fmt.Sprintf("repo-%03d", i))
	}
	return out
}

func TestPicker(t *testing.T) {
	if v := strings.Join(newPicker("Pick", nil, nil).lines(40, 8), "\n"); !strings.Contains(ansi.Strip(v), "loading repos") {
		t.Fatalf("loading: %s", v)
	}
	p := newPicker("Pick", []app.RepoArg{{Name: "gone", Mode: model.ModeRO}}, map[string]model.Mode{"api": model.ModeRW})
	p.setAvailable([]string{"api", "Bill-app", "docs", "web-app"}, nil)
	// a selected repo missing on disk is still listed (sorted in)
	if got := p.visible(); !reflect.DeepEqual(got, []string{"Bill-app", "api", "docs", "gone", "web-app"}) {
		t.Fatalf("items %v", got)
	}
	upd := func(k string) pickResult { return p.update(keyMsg(k)) }
	for _, r := range "BIL" {
		upd(string(r))
	}
	if got := p.visible(); !reflect.DeepEqual(got, []string{"Bill-app"}) {
		t.Fatalf("filter %q: %v", p.filter, got)
	}
	upd("backspace")
	upd("backspace")
	upd("backspace")
	if p.filter != "" || len(p.visible()) != 5 {
		t.Fatalf("backspace: %q %v", p.filter, p.visible())
	}
	upd("a") // Bill-app, api, web-app
	if got := p.visible(); !reflect.DeepEqual(got, []string{"Bill-app", "api", "web-app"}) {
		t.Fatalf("filter a: %v", got)
	}
	// mode cycling: none → rw → ro → none
	upd(" ")
	if p.modeOf("Bill-app") != model.ModeRW {
		t.Fatal("not rw")
	}
	upd(" ")
	if p.modeOf("Bill-app") != model.ModeRO {
		t.Fatal("not ro")
	}
	upd(" ")
	if p.modeOf("Bill-app") != "" {
		t.Fatal("not none")
	}
	upd(" ")
	// locked (in task) repos: dimmed; space on an rw one: keep → remove → keep
	upd("ctrl+n")
	if p.current() != "api" {
		t.Fatalf("current %q", p.current())
	}
	view := ansi.Strip(strings.Join(p.lines(60, 10), "\n"))
	if !strings.Contains(view, "[rw] api  (in task)") {
		t.Fatalf("locked row:\n%s", view)
	}
	upd(" ")
	raw := strings.Join(p.lines(60, 10), "\n")
	view = ansi.Strip(raw)
	if p.modeOf("api") != "" || !p.rm["api"] || !strings.Contains(view, "▌ [rw] api  remove") ||
		!strings.Contains(view, "remove: api(rw)") {
		t.Fatalf("api not marked for removal: %v %v\n%s", p.sel, p.rm, view)
	}
	if !strings.Contains(raw, errStyle.Render("remove: api(rw)")) {
		t.Fatalf("removal not in the error style:\n%q", raw)
	}
	upd(" ")
	if len(p.rm) != 0 || p.modeOf("api") != "" {
		t.Fatalf("api not kept: %v %v", p.sel, p.rm)
	}
	upd(" ") // marked again: in the selection's footer below
	upd("ctrl+n")
	upd(" ")
	upd("ctrl+p")
	upd("ctrl+p")
	if p.current() != "Bill-app" {
		t.Fatalf("ctrl+p: %q", p.current())
	}
	upd("ctrl+u")
	upd("up") // clamps at the top
	if p.current() != "Bill-app" {
		t.Fatalf("top clamp: %q", p.current())
	}
	want := []app.RepoArg{{Name: "gone", Mode: model.ModeRO}, {Name: "Bill-app", Mode: model.ModeRW}, {Name: "web-app", Mode: model.ModeRW}}
	if !reflect.DeepEqual(p.selection(), want) {
		t.Fatalf("selection %v", p.selection())
	}
	view = ansi.Strip(strings.Join(p.lines(60, 12), "\n"))
	for _, s := range []string{"[ro] gone", "[rw] Bill-app", "[  ] docs", "selected: gone(ro) Bill-app(rw) web-app(rw)  remove: api(rw)", "[rw] api  remove", "› "} {
		if !strings.Contains(view, s) {
			t.Fatalf("view lacks %q:\n%s", s, view)
		}
	}
	if upd("enter") != pickConfirm || upd("esc") != pickCancel {
		t.Fatal("enter/esc")
	}
	upd("zzz")
	if v := ansi.Strip(strings.Join(p.lines(40, 6), "\n")); !strings.Contains(v, "no repos match zzz") {
		t.Fatalf("no match:\n%s", v)
	}
	// a pasted multi-rune string filters; spaces are dropped
	p.paste(" do cs")
	if p.filter != "zzzdocs" {
		t.Fatalf("paste: %q", p.filter)
	}
}

func TestPickerScroll(t *testing.T) {
	p := newPicker("Pick", nil, nil)
	p.setAvailable(manyRepos(100), nil)
	for _, size := range [][2]int{{1, 1}, {5, 2}, {10, 3}, {20, 5}, {30, 8}, {80, 24}} {
		w, h := size[0], size[1]
		p.cursor, p.offset = 0, 0
		for i := 0; i < 120; i++ {
			lines := p.lines(w, h)
			if len(lines) != h {
				t.Fatalf("%dx%d: %d lines", w, h, len(lines))
			}
			found := false
			for _, l := range lines {
				if ansi.StringWidth(l) > w {
					t.Fatalf("%dx%d: line too wide: %q", w, h, ansi.Strip(l))
				}
				found = found || strings.Contains(ansi.Strip(l), p.current()) && w >= 20
			}
			if w >= 20 && !found {
				t.Fatalf("%dx%d: cursor row %q not visible at step %d:\n%s", w, h, p.current(), i, ansi.Strip(strings.Join(lines, "\n")))
			}
			p.update(keyMsg("down"))
		}
		if p.current() != "repo-099" {
			t.Fatalf("bottom clamp: %q", p.current())
		}
		p.update(keyMsg("pgup"))
		if p.current() != "repo-089" {
			t.Fatalf("pgup: %q", p.current())
		}
	}
}

func TestAddRepoFlow(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks(), repos: []string{"api", "docs", "lib", "web"},
		addErr: map[string]error{"web": errors.New("repo web: boom")}}
	m, _ := newTest(t, fb) // beta (backlog) selected; it has api rw, docs ro
	if !strings.Contains(plainView(m), "a repos") {
		t.Fatal("help line lacks a")
	}
	key(m, "a")
	if m.mode != modePicker || m.pickTask == nil || m.pickTask.Task.Slug != "beta" {
		t.Fatalf("picker not open for beta: mode %d", m.mode)
	}
	v := plainView(m)
	if !strings.Contains(v, "Add repos to beta") || !strings.Contains(v, "[rw] api  (in task)") || !strings.Contains(v, "[ro] docs  (in task; space: upgrade to rw)") {
		t.Fatalf("add picker:\n%s", v)
	}
	// the cursor starts on the first repo not in the task
	if cur := m.picker.current(); cur != "lib" || !strings.Contains(plainView(m), "▌ [  ] lib") {
		t.Fatalf("initial cursor on %q:\n%s", cur, plainView(m))
	}
	key(m, "up") // docs: locked ro, still shows the cursor marker
	if !strings.Contains(plainView(m), "▌ [ro] docs  (in task") {
		t.Fatalf("no cursor on locked row:\n%s", plainView(m))
	}
	key(m, " ") // space on an ro task repo: keep → upgrade to rw
	if !strings.Contains(plainView(m), "▌ [ro→rw] docs  (upgrade)") || !strings.Contains(plainView(m), "selected: docs(rw)") {
		t.Fatalf("upgrade not selected:\n%s", plainView(m))
	}
	key(m, " ") // → remove
	if v := plainView(m); len(m.picker.sel) != 0 || !strings.Contains(v, "▌ [ro] docs  remove") ||
		!strings.Contains(v, "selected: none  remove: docs(ro)") {
		t.Fatalf("docs not marked for removal: %v\n%s", m.picker.sel, v)
	}
	key(m, " ") // → keep
	if len(m.picker.sel) != 0 || len(m.picker.rm) != 0 || !strings.Contains(plainView(m), "▌ [ro] docs  (in task") {
		t.Fatalf("docs not kept: %v %v\n%s", m.picker.sel, m.picker.rm, plainView(m))
	}
	key(m, "up") // api: rw task repo: keep → remove → keep
	key(m, " ")
	if len(m.picker.sel) != 0 || !m.picker.rm["api"] || !strings.Contains(plainView(m), "▌ [rw] api  remove") {
		t.Fatalf("api not marked for removal: %v\n%s", m.picker.sel, plainView(m))
	}
	key(m, " ")
	if len(m.picker.sel) != 0 || len(m.picker.rm) != 0 {
		t.Fatalf("api not kept: %v %v", m.picker.sel, m.picker.rm)
	}
	key(m, "down")
	key(m, "down") // lib
	key(m, " ")
	key(m, " ") // lib ro
	key(m, "down")
	key(m, " ") // web rw
	key(m, "down")
	if !strings.Contains(plainView(m), "selected: lib(ro) web(rw)") {
		t.Fatalf("summary:\n%s", plainView(m))
	}
	cmd := press(m, "enter")
	if m.mode != modeNormal || m.busy[2] != "add lib(ro) web(rw) to beta" {
		t.Fatalf("busy %q", m.busy[2])
	}
	if !strings.Contains(plainView(m), "working… add lib(ro) web(rw) to beta") {
		t.Fatalf("no progress:\n%s", plainView(m))
	}
	// another op on the task waits
	key(m, "a")
	if m.mode != modeNormal || !strings.Contains(m.status, "busy") {
		t.Fatalf("a while busy: mode %d status %q", m.mode, m.status)
	}
	drain(m, cmd)
	var got []string
	for _, c := range fb.calls {
		if c.name == "AddRepos" {
			got = append(got, fmt.Sprintf("%v %v %v", c.args[0], c.args[1], c.args[2]))
		}
	}
	if want := []string{"beta [{lib ro} {web rw}] false"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("AddRepos calls %v", got)
	}
	if _, busy := m.busy[2]; busy {
		t.Fatal("still busy")
	}
	if !m.statusErr || !strings.Contains(m.status, "added lib(ro) to beta; failed") ||
		!strings.Contains(m.status, "failed: web: repo web: boom") {
		t.Fatalf("status %q", m.status)
	}

	// esc cancels; enter with nothing selected does nothing
	n := fb.count("AddRepos")
	key(m, "a")
	key(m, "esc")
	key(m, "a")
	key(m, "enter")
	if fb.count("AddRepos") != n || m.mode != modeNormal || !strings.Contains(m.status, "nothing selected") {
		t.Fatalf("cancel/empty: %d calls, status %q", fb.count("AddRepos")-n, m.status)
	}
}

func TestAddRepoClosedTask(t *testing.T) {
	fb := &fakeBackend{tasks: []app.TaskView{tv(1, "old", model.StatusDone)}, repos: []string{"api"}}
	m, _ := newTest(t, fb)
	key(m, "a")
	if m.mode != modeNormal || !m.statusErr || !strings.Contains(m.status, "task is closed") {
		t.Fatalf("mode %d status %q", m.mode, m.status)
	}
	if fb.count("AvailableRepos") != 0 {
		t.Fatal("picker loaded repos for a closed task")
	}
}

// TestClosedTaskRefusals: d/c on a done or cancelled task say it is
// already closed, and S that it has no container; none checks the task,
// opens a dialog or marks it busy.
func TestClosedTaskRefusals(t *testing.T) {
	fb := &fakeBackend{tasks: []app.TaskView{tv(1, "old", model.StatusDone), tv(2, "gone", model.StatusCancelled)}}
	m, _ := newTest(t, fb)
	for _, tc := range []struct{ slug, key, want string }{
		{"old", "d", "close: task old is already done"},
		{"old", "c", "close: task old is already done"},
		{"old", "S", "restart: task old is done; only open tasks have a container"},
		{"gone", "d", "close: task gone is already cancelled"},
		{"gone", "c", "close: task gone is already cancelled"},
		{"gone", "S", "restart: task gone is cancelled; only open tasks have a container"},
	} {
		selectSlug(t, m, tc.slug)
		n := len(fb.calls)
		key(m, tc.key)
		if m.mode != modeNormal || !m.statusErr || m.status != tc.want {
			t.Errorf("%s on %s: mode %d err %v status %q, want %q", tc.key, tc.slug, m.mode, m.statusErr, m.status, tc.want)
		}
		if len(fb.calls) != n || m.confirm != nil || m.ask != nil || len(m.busy) != 0 {
			t.Errorf("%s on %s: calls %+v, confirm %v, ask %v, busy %v", tc.key, tc.slug, fb.calls[n:], m.confirm, m.ask, m.busy)
		}
	}
}

func TestTicks(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks()}
	m, sched := newTest(t, fb)
	n := fb.count("List")
	// the initial selection's debounced fetch is pending: ticks skip it
	if !m.selPending {
		t.Fatal("no pending selection fetch after load")
	}
	var selTicks []tea.Msg
	for _, msg := range *sched {
		if _, ok := msg.(selTickMsg); ok {
			selTicks = append(selTicks, msg)
		}
	}
	*sched = nil
	_, cmd := m.Update(listTickMsg{})
	if len(*sched) != 1 || (*sched)[0] != (listTickMsg{}) {
		t.Fatalf("list tick not rescheduled: %v", *sched)
	}
	drain(m, cmd)
	if fb.count("List") != n+1 {
		t.Fatalf("list calls %d → %d", n, fb.count("List"))
	}
	if fb.count("Get") != 0 {
		t.Fatalf("tick bypassed the selection debounce: %v", fb.calls)
	}
	for _, msg := range selTicks {
		drain(m, func() tea.Msg { return msg })
	}
	if fb.count("Get") != 1 || m.selPending {
		t.Fatalf("debounced fetch: %d gets, pending %v", fb.count("Get"), m.selPending)
	}
	// detail: not read again within 3s, then peeked (the dirty check
	// reads the repos' state: TestDetailRefreshPeeks)
	gets := fb.count("Get")
	m.Update(listTickMsg{})
	if fb.count("Get") != gets {
		t.Fatal("Get without running cmd?")
	}
	_, cmd = m.Update(listTickMsg{})
	drain(m, cmd)
	if fb.count("Get") != gets || fb.count("Peek") != 0 {
		t.Fatalf("read within 3s: %d → %d gets, %d peeks", gets, fb.count("Get"), fb.count("Peek"))
	}
	now := m.now()
	m.now = func() time.Time { return now.Add(4 * time.Second) }
	_, cmd = m.Update(listTickMsg{})
	drain(m, cmd)
	if fb.count("Get") != gets || fb.count("Peek") != 1 {
		t.Fatalf("read after 3s: %d → %d gets, %d peeks", gets, fb.count("Get"), fb.count("Peek"))
	}
	// recover
	r := fb.count("Recover")
	*sched = nil
	_, cmd = m.Update(recoverTickMsg{})
	drain(m, cmd)
	if fb.count("Recover") != r+1 || len(*sched) != 1 || (*sched)[0] != (recoverTickMsg{}) {
		t.Fatalf("recover tick: %d → %d, sched %v", r, fb.count("Recover"), *sched)
	}
	// selection change: debounced Get for the new task
	*sched = nil
	key(m, "j")
	if len(*sched) != 1 {
		t.Fatalf("no debounce scheduled: %v", *sched)
	}
	drain(m, func() tea.Msg { return (*sched)[0] })
	if c := fb.last("Get"); c == nil || c.args[0] != "alpha" {
		t.Fatalf("Get after move: %+v", c)
	}
}

func TestOtherKeys(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks()}
	m, _ := newTest(t, fb)
	key(m, "s")
	key(m, "r")
	key(m, "p")
	key(m, "enter")
	for _, n := range []string{"NewSession", "Resume", "PR", "OpenOrChoose"} {
		if c := fb.last(n); c == nil || c.args[0] != "beta" {
			t.Errorf("%s: %+v", n, c)
		}
	}
	// busy flag: a pending op blocks a second one on the same task
	m.busy[2] = "pr beta"
	key(m, "s")
	if fb.count("NewSession") != 1 || !strings.Contains(m.status, "busy") {
		t.Fatalf("busy not honoured: %q", m.status)
	}
	delete(m.busy, 2)
	key(m, "p")
	if !strings.Contains(m.status, "https://example.com/pr/1") || !strings.Contains(m.status, "web skipped (no commits)") {
		t.Fatalf("pr status %q", m.status)
	}
	_, cmd := m.Update(textKey("q"))
	if cmd == nil || cmd() != tea.Quit() {
		t.Fatal("q does not quit")
	}
}

func TestSmallSizes(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks(), projects: []string{"p"}, repos: manyRepos(100)}
	for i := 0; i < 30; i++ {
		fb.tasks = append(fb.tasks, tv(int64(10+i), fmt.Sprintf("task-with-a-rather-long-slug-%d", i), model.StatusActive,
			model.Session{ID: int64(i), State: model.StateWaiting, LastEventAt: t0}))
	}
	// enter opens the session picker on any task
	fb.choices = map[string][]app.SessionChoice{}
	for _, task := range fb.tasks {
		fb.choices[task.Task.Slug] = []app.SessionChoice{
			choice(7, model.StateWaiting, true, "Fix the login redirect on a rather long title", "now add a test", 2*time.Minute),
			choice(5, model.StateEnded, false, "Refactor the session store", "run the tests again", 3*time.Hour),
		}
	}
	m, _ := newTest(t, fb)
	sizes := [][2]int{{0, 0}, {1, 1}, {10, 5}, {30, 10}, {39, 12}, {40, 3}, {80, 24}, {200, 60}}
	check := func(w, h int) {
		t.Helper()
		fits(t, m.View().Content, w, h, fmt.Sprintf("%dx%d", w, h))
	}
	for _, s := range sizes {
		m.Update(tea.WindowSizeMsg{Width: s[0], Height: s[1]})
		check(s[0], s[1])
		for i := 0; i < 40; i++ {
			key(m, "j")
		}
		check(s[0], s[1])
		key(m, "n")
		check(s[0], s[1])
		key(m, "down")
		key(m, "down")
		key(m, " ") // repo picker
		check(s[0], s[1])
		key(m, "esc")
		key(m, "esc")
		key(m, "a")
		check(s[0], s[1])
		key(m, "esc")
		key(m, "d")
		check(s[0], s[1])
		key(m, "enter") // unticked: the hint
		check(s[0], s[1])
		key(m, "esc")
		key(m, "t") // rename
		if m.mode != modeRename {
			t.Fatalf("%dx%d: t opened mode %d", s[0], s[1], m.mode)
		}
		check(s[0], s[1])
		key(m, "esc")
		runOpen(t, m, press(m, "enter")) // the session picker
		if m.mode != modeSessions {
			t.Fatalf("%dx%d: enter opened mode %d", s[0], s[1], m.mode)
		}
		check(s[0], s[1])
		key(m, "esc")
	}
	m.Update(tea.WindowSizeMsg{Width: 30, Height: 10})
	if v := plainView(m); strings.Contains(v, "slug ") || strings.Contains(v, "Repos") {
		t.Fatal("narrow terminal shows the details pane")
	}
}

func TestHumanAge(t *testing.T) {
	for d, want := range map[time.Duration]string{
		-time.Second: "0s", 5 * time.Second: "5s", 3 * time.Minute: "3m", 2*time.Hour + 5*time.Minute: "2h", 100 * time.Hour: "4d",
	} {
		if got := humanAge(d); got != want {
			t.Errorf("%v: %q want %q", d, got, want)
		}
	}
}

func TestLineWriter(t *testing.T) {
	var got []string
	w := &lineWriter{send: func(s string) { got = append(got, s) }}
	fmt.Fprint(w, "fetching a...\nwarn")
	fmt.Fprint(w, "ing: x\n\n")
	if !reflect.DeepEqual(got, []string{"fetching a...", "warning: x"}) {
		t.Fatal(got)
	}
}

// isQuit reports whether cmd is tea.Quit.
func isQuit(cmd tea.Cmd) bool {
	if cmd == nil {
		return false
	}
	_, ok := cmd().(tea.QuitMsg)
	return ok
}

func TestQuitWaitsForOps(t *testing.T) {
	for _, first := range []string{"q", "ctrl+c"} {
		fb := &fakeBackend{tasks: sampleTasks()}
		m, _ := newTest(t, fb)
		if !isQuit(press(m, first)) || m.quitRequested {
			t.Fatalf("idle %s does not quit at once", first)
		}
		op := press(m, "s") // session on beta, not yet run
		if len(m.busyOps()) != 1 {
			t.Fatal("op not busy")
		}
		if isQuit(press(m, first)) {
			t.Fatalf("%s quit with an op in flight", first)
		}
		if !strings.Contains(plainView(m), "1 operation(s) running") || !m.quitRequested {
			t.Fatalf("%s: no quit notice:\n%s", first, plainView(m))
		}
		if isQuit(press(m, "q")) {
			t.Fatal("second q quit with an op in flight")
		}
		// input that the pending quit would throw away is refused, also
		// on a task that is not busy
		press(m, "j")
		if sel := m.selected(); sel == nil || m.busy[sel.Task.ID] != "" {
			t.Fatal("no idle task selected")
		}
		for _, k := range []string{"n", "t", "a", "d", "c", "/"} {
			press(m, k)
			if m.mode != modeNormal || m.form != nil || m.confirm != nil ||
				!strings.Contains(plainView(m), "quitting when they finish") {
				t.Fatalf("%s: %q opened input while quitting (mode %v):\n%s", first, k, m.mode, plainView(m))
			}
		}
		// the op ends: the TUI quits by itself
		_, cmd := m.Update(op())
		if !isQuit(cmd) || m.Forced() {
			t.Fatalf("%s: no automatic quit after the op ended", first)
		}
	}

	// second ctrl+c forces
	fb := &fakeBackend{tasks: sampleTasks()}
	m, _ := newTest(t, fb)
	press(m, "s")
	if isQuit(press(m, "q")) {
		t.Fatal("q quit")
	}
	if !isQuit(press(m, "ctrl+c")) || !m.Forced() {
		t.Fatal("second ctrl+c did not force")
	}

	// a new task in flight counts too
	fb.repos = []string{"api"}
	m, _ = newTest(t, fb)
	key(m, "n")
	typeText(m, "x")
	key(m, "down")
	key(m, "down")
	key(m, " ") // picker
	key(m, " ") // api rw
	key(m, "enter")
	key(m, "down")
	key(m, "down")
	create := press(m, "enter")
	if !m.creating || isQuit(press(m, "ctrl+c")) {
		t.Fatal("ctrl+c quit while creating")
	}
	_, cmd := m.Update(create())
	if !isQuit(cmd) {
		t.Fatal("no quit after create ended")
	}
}

func TestShutdown(t *testing.T) {
	// not forced: the context stays live until the call returns
	tr := &tracker{}
	ctx, cancel := context.WithCancel(context.Background())
	release := make(chan struct{})
	cancelledEarly := make(chan bool, 1)
	if !tr.begin() {
		t.Fatal("begin")
	}
	go func(tr *tracker) {
		defer tr.end()
		select {
		case <-ctx.Done():
			cancelledEarly <- true
		case <-release:
			cancelledEarly <- false
		}
	}(tr)
	time.AfterFunc(50*time.Millisecond, func() { close(release) })
	if !shutdown(context.Background(), cancel, tr, false, time.Second) {
		t.Fatal("shutdown reported unfinished calls")
	}
	if <-cancelledEarly {
		t.Fatal("context cancelled before the call returned")
	}
	if ctx.Err() == nil {
		t.Fatal("context not cancelled after shutdown")
	}
	if tr.begin() {
		t.Fatal("begin after close")
	}
	tb := &trackedBackend{Backend: &fakeBackend{}, tr: tr}
	if _, err := tb.PlanStatus(context.Background(), "x", model.StatusDone); !errors.Is(err, errStopped) {
		t.Fatalf("call after close: %v", err)
	}

	// forced: cancelled at once; a call honouring ctx ends in time
	tr = &tracker{}
	fctx, fcancel := context.WithCancel(context.Background())
	tr.begin()
	go func(tr *tracker) { defer tr.end(); <-fctx.Done() }(tr)
	if !shutdown(context.Background(), fcancel, tr, true, 5*time.Second) {
		t.Fatal("forced shutdown did not see the call end")
	}

	// forced with a stuck call: gives up after the grace period
	tr = &tracker{}
	_, cancel = context.WithCancel(context.Background())
	stuck := make(chan struct{})
	defer close(stuck)
	tr.begin()
	go func(tr *tracker) { defer tr.end(); <-stuck }(tr)
	start := time.Now()
	if shutdown(context.Background(), cancel, tr, true, 50*time.Millisecond) {
		t.Fatal("stuck call reported finished")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("grace period not honoured")
	}

	// parent cancelled while waiting (not forced): stops waiting
	tr = &tracker{}
	parent, cancelParent := context.WithCancel(context.Background())
	pctx, pcancel := context.WithCancel(parent)
	tr.begin()
	go func(tr *tracker) { defer tr.end(); <-pctx.Done() }(tr)
	time.AfterFunc(20*time.Millisecond, cancelParent)
	if !shutdown(parent, pcancel, tr, false, 5*time.Second) {
		t.Fatal("parent cancel: call did not end")
	}
}

// slowDirty is a backend whose DirtyTasks runs until its context ends.
type slowDirty struct {
	Backend
	started chan struct{}
}

func (s slowDirty) DirtyTasks(ctx context.Context) (map[int64]bool, error) {
	close(s.started)
	<-ctx.Done()
	return nil, ctx.Err()
}

// A plain quit never waits for a dirty check in flight (it only reads; up
// to dirtyTimeout): shutdown cancels it.
func TestShutdownDoesNotWaitForDirtyCheck(t *testing.T) {
	tr := &tracker{}
	ctx, cancel := context.WithCancel(context.Background())
	sd := slowDirty{Backend: &fakeBackend{}, started: make(chan struct{})}
	tb := &trackedBackend{Backend: sd, tr: tr}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		tb.DirtyTasks(ctx)
	}()
	<-sd.started
	returned := make(chan bool, 1)
	go func() { returned <- shutdown(context.Background(), cancel, tr, false, time.Second) }()
	select {
	case ok := <-returned:
		if !ok {
			t.Fatal("shutdown reported unfinished calls")
		}
	case <-time.After(2 * time.Second):
		cancel() // unblock the check
		t.Fatal("quit waited for the dirty check")
	}
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Fatal("dirty check not cancelled")
	}
	if _, err := tb.DirtyTasks(context.Background()); !errors.Is(err, errStopped) {
		t.Fatalf("dirty check after stop: %v", err)
	}
}

// Every backend call that may run when the TUI stops (and write to App.Out)
// goes through the tracker: once it is closed, none reaches the backend
// (nil here, so an untracked call panics). TaskDir only builds a path;
// LearnConfig and CheckManagedImage only read the loaded config;
// HarnessSettings only reads atelier.toml.
func TestTrackedBackendTracksEveryCall(t *testing.T) {
	tr := &tracker{}
	tr.close()
	tb := reflect.ValueOf(&trackedBackend{tr: tr})
	ctxType := reflect.TypeOf((*context.Context)(nil)).Elem()
	bt := reflect.TypeOf((*Backend)(nil)).Elem()
	for i := 0; i < bt.NumMethod(); i++ {
		name := bt.Method(i).Name
		if name == "TaskDir" || name == "LearnConfig" || name == "CheckManagedImage" || name == "HarnessSettings" {
			continue
		}
		fn := tb.MethodByName(name)
		args := make([]reflect.Value, fn.Type().NumIn())
		for j := range args {
			if in := fn.Type().In(j); in == ctxType {
				args[j] = reflect.ValueOf(context.Background())
			} else {
				args[j] = reflect.Zero(in)
			}
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("%s is not tracked (reached the backend)", name)
				}
			}()
			out := fn.Call(args)
			if err, _ := out[len(out)-1].Interface().(error); !errors.Is(err, errStopped) {
				t.Errorf("%s after close: %v", name, err)
			}
			for j, v := range out[:len(out)-1] {
				if !v.IsZero() {
					t.Errorf("%s after close: result %d = %v, want zero", name, j, v)
				}
			}
		}()
	}
}

func TestTrackedBackendCall(t *testing.T) {
	tr := &tracker{}
	b := &trackedBackend{tr: tr}
	boom := errors.New("boom")

	// open: f runs as a tracked call and its results come back as they are
	ran := false
	waited := make(chan struct{})
	n, err := tracked(b, func() (int, error) {
		ran = true
		go func() { tr.wg.Wait(); close(waited) }()
		select {
		case <-waited:
			t.Error("call not tracked while it runs")
		case <-time.After(20 * time.Millisecond):
		}
		return 7, boom
	})
	<-waited // the call ended
	if !ran || n != 7 || !errors.Is(err, boom) {
		t.Fatalf("tracked = %d, %v (ran %v), want 7, boom", n, err, ran)
	}
	if err := b.call(func() error { return boom }); !errors.Is(err, boom) {
		t.Fatalf("call = %v, want boom", err)
	}
	tr.wg.Wait() // every call ended

	// stopped: f does not run; the zero value and errStopped
	tr.close()
	n, err = tracked(b, func() (int, error) {
		t.Error("f ran after close")
		return 7, nil
	})
	if n != 0 || !errors.Is(err, errStopped) {
		t.Fatalf("tracked after close = %d, %v", n, err)
	}
}

func TestOrderedSend(t *testing.T) {
	var mu sync.Mutex
	var got []string
	send, _, stop := orderedSend(func(msg tea.Msg) {
		mu.Lock()
		got = append(got, string(msg.(warnMsg)))
		mu.Unlock()
	}, io.Discard)
	var want []string
	for i := 0; i < 200; i++ {
		s := fmt.Sprint(i)
		want = append(want, s)
		send(warnMsg(s), s)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n == len(want) || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	stop()
	mu.Lock()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("out of order or lost: %v", got)
	}
	mu.Unlock()
}

// TestOrderedSendStopKeepsQueued: lines still queued when stop is called
// are not delivered (the program is gone) but written to the fallback, in
// order, before the lines sent after stop; while the consumer is stuck,
// send does not block after stop.
func TestOrderedSendStopKeepsQueued(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	var delivered []string
	var fallback bytes.Buffer
	send, _, stop := orderedSend(func(msg tea.Msg) {
		s := string(msg.(warnMsg))
		mu.Lock()
		delivered = append(delivered, s)
		mu.Unlock()
		if s == "0" {
			close(started)
			<-release
		}
	}, writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return fallback.Write(p)
	}))
	for i := 0; i < 10; i++ {
		send(warnMsg(fmt.Sprint(i)), fmt.Sprint(i))
	}
	<-started // "0" is being delivered, the others are queued
	stop()
	// The consumer is still stuck: send must not block after stop, even for
	// more lines than the queue holds (maxQueued).
	want := "1\n2\n3\n4\n5\n6\n7\n8\n9\n"
	done := make(chan struct{})
	go func() {
		for i := 0; i < 200; i++ {
			send(warnMsg(fmt.Sprint("stuck", i)), fmt.Sprint("stuck", i))
		}
		close(done)
	}()
	for i := 0; i < 200; i++ {
		want += fmt.Sprint("stuck", i) + "\n"
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("send blocked after stop")
	}
	close(release)
	send(warnMsg("late"), "late")
	want += "late\n"
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		got, gotDelivered := fallback.String(), slices.Clone(delivered)
		mu.Unlock()
		if got == want && reflect.DeepEqual(gotDelivered, []string{"0"}) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("delivered %q, fallback %q; want [0] and %q", gotDelivered, got, want)
		}
		time.Sleep(time.Millisecond)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestSanitize(t *testing.T) {
	if got := clean("a\n\nb\x1b[31mc\t\r d\x00\x7f"); got != "a b [31mc d" {
		t.Fatalf("clean: %q", got)
	}
	fb := &fakeBackend{tasks: sampleTasks()}
	fb.tasks[1].Task.Title = "evil\x1b[2J\nsecond line\ttab"
	fb.tasks[1].Task.Description = "\x1b]0;pwn\x07desc\r\nmore"
	fb.tasks[1].Task.Project = "p\nq"
	m, _ := newTest(t, fb)
	raw := m.View().Content
	for _, bad := range []string{"\x1b[2J", "\x1b]0;", "\x07", "\t", "\r"} {
		if strings.Contains(raw, bad) {
			t.Fatalf("view contains %q", bad)
		}
	}
	if n := len(strings.Split(raw, "\n")); n != m.height {
		t.Fatalf("%d lines, want %d", n, m.height)
	}
	v := plainView(m)
	for _, want := range []string{"▌  evil [2J second line tab", "evil [2J second line tab", "]0;pwn desc", "p q"} {
		if !strings.Contains(v, want) {
			t.Errorf("view missing %q:\n%s", want, v)
		}
	}
}

// TestCloseDialogQueued: a plan done while another mode has the keyboard
// opens its dialog once back in normal mode.
func TestCloseDialogQueued(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks()}
	m, _ := newTest(t, fb)
	plan := press(m, "d") // PlanStatus runs in the background…
	key(m, "n")           // …while the user opens the form
	typeText(m, "half typed")
	m.Update(plan())
	if m.mode != modeForm || m.form == nil || m.form.inputs[fieldTitle].Value() != "half typed" {
		t.Fatalf("plan switched mode: %d", m.mode)
	}
	key(m, "esc")
	if m.mode != modeConfirm || m.confirm == nil || m.confirm.plan.To != model.StatusDone {
		t.Fatalf("queued dialog not shown: mode %d\n%s", m.mode, plainView(m))
	}
	key(m, "esc")
	if m.mode != modeNormal {
		t.Fatal("abort")
	}
	key(m, "n")
	if m.form.inputs[fieldTitle].Value() != "" {
		t.Fatal("the cancelled form came back")
	}
	key(m, "esc")

	// filter mode: queued until the filter closes
	plan = press(m, "c")
	key(m, "/")
	m.Update(plan())
	if m.mode != modeFilter || m.confirm != nil {
		t.Fatalf("plan switched mode from filter: %d", m.mode)
	}
	key(m, "esc")
	if m.mode != modeConfirm || m.confirm.plan.To != model.StatusCancelled {
		t.Fatalf("queued dialog not shown: %d", m.mode)
	}
	key(m, "enter") // perhaps meant for the list: only the next one confirms
	if fb.count("ChangeStatus") != 0 || m.mode != modeConfirm {
		t.Fatal("the first enter confirmed a queued dialog")
	}
	key(m, "enter")
	if c := fb.last("ChangeStatus"); c == nil || c.args[1] != model.StatusCancelled || c.args[2] != false {
		t.Fatalf("cancel: %+v", c)
	}
}

func TestDetailStaleDropped(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks()}
	m, _ := newTest(t, fb) // beta (id 2) selected
	// a reply for another task is dropped
	alpha := m.detailCmd(1, "alpha", false)
	m.Update(alpha())
	if m.detail != nil {
		t.Fatalf("detail for unselected task applied: %+v", m.detail.Task.Slug)
	}
	// per-request in-flight tracking and ordering
	c1 := m.detailCmd(2, "beta", false)
	c2 := m.detailCmd(2, "beta", false)
	r1, r2 := c1(), c2()
	m.Update(r1)
	if m.detailInflight == 0 {
		t.Fatal("earlier reply cleared the in-flight flag of a later request")
	}
	m.Update(r2)
	if m.detailInflight != 0 || m.detail == nil || m.detail.Task.Slug != "beta" {
		t.Fatal("latest reply not applied")
	}
	applied := m.detailApplied
	m.Update(r1) // a late duplicate of the older reply
	if m.detailApplied != applied {
		t.Fatal("older reply applied after a newer one")
	}
}

// A list in flight when an operation ends may have been read before the
// operation's change: it is not shown, a fresh one is asked for instead. A
// created task ends up selected (the stale list does not have it).
func TestStaleListAfterOp(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks()}
	m, _ := newTest(t, fb)
	stale := m.listCmd()() // read before the task exists…
	m.listing = true       // …and still in flight
	created := tv(9, "fresh", model.StatusActive)
	fb.tasks = append(fb.tasks, created)
	_, cmd := m.Update(newTaskMsg{task: &created.Task})
	drain(m, cmd)
	_, cmd = m.Update(stale)
	drain(m, cmd)
	_, cmd = m.Update(listTickMsg{})
	drain(m, cmd)
	if s := m.selected(); s == nil || s.Task.Slug != "fresh" {
		t.Fatalf("selected %v, want the created task", s)
	}
}

func TestRemovedRepoOfClosedTask(t *testing.T) {
	done := tv(1, "old", model.StatusDone)
	done.Task.Repos[0].Name = "gonerepo"
	active := tv(2, "live", model.StatusActive)
	active.Task.Repos[0].Name = "gonerepo"
	fb := &fakeBackend{tasks: []app.TaskView{done, active}}
	m, _ := newTest(t, fb) // live (active) first
	drain(m, m.detailCmd(2, "live", false))
	if !strings.Contains(plainView(m), "gonerepo  missing") {
		t.Fatalf("active task: no missing marker:\n%s", plainView(m))
	}
	key(m, "j")
	drain(m, m.detailCmd(1, "old", false))
	v := plainView(m)
	if strings.Contains(v, "missing") || !strings.Contains(v, "gonerepo  removed") {
		t.Fatalf("done task repo:\n%s", v)
	}
}

func TestFilterRestoresSelection(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks()}
	m, _ := newTest(t, fb)
	key(m, "j")
	key(m, "j") // gamma
	key(m, "/")
	typeText(m, "delta")
	if m.selected().Task.Slug != "delta" {
		t.Fatal("filtered selection")
	}
	drain(m, m.listCmd()) // a reload while filtered keeps the memory
	key(m, "esc")
	if s := m.selected().Task.Slug; s != "gamma" {
		t.Fatalf("after clearing the filter: %s", s)
	}
	// applied filter cleared with esc in normal mode
	key(m, "/")
	typeText(m, "alp")
	key(m, "enter")
	key(m, "esc")
	if s := m.selected().Task.Slug; s != "gamma" {
		t.Fatalf("after esc in normal mode: %s", s)
	}
	// reopening and clearing an applied filter keeps the memory
	key(m, "/")
	typeText(m, "a") // alpha, beta, gamma, delta all match "a"… narrow it
	typeText(m, "l") // alpha
	key(m, "enter")
	key(m, "/")
	key(m, "esc")
	if s := m.selected().Task.Slug; s != "gamma" {
		t.Fatalf("gamma not restored: %s", s)
	}
	key(m, "/")
	typeText(m, "et") // beta
	key(m, "enter")
	key(m, "k") // no-op move (single match) does not forget gamma
	key(m, "esc")
	if s := m.selected().Task.Slug; s != "gamma" {
		t.Fatalf("after no-op move: %s", s)
	}
	// an explicit move while filtered wins
	key(m, "/")
	typeText(m, "ta") // beta, delta; gamma is hidden
	key(m, "enter")
	if s := m.selected().Task.Slug; s != "delta" {
		t.Fatalf("filtered selection: %s", s)
	}
	key(m, "k") // beta
	if s := m.selected().Task.Slug; s != "beta" {
		t.Fatalf("move while filtered: %s", s)
	}
	key(m, "esc")
	if s := m.selected().Task.Slug; s != "beta" {
		t.Fatalf("after an explicit move: %s, want beta", s)
	}
}

func TestMultiRuneKeys(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks()}
	m, _ := newTest(t, fb) // beta
	key(m, "jj")
	if s := m.selected().Task.Slug; s != "gamma" {
		t.Fatalf("jj: %s", s)
	}
	key(m, "/del")
	if m.mode != modeFilter || m.filterInput.Value() != "del" {
		t.Fatalf("/del: mode %d value %q", m.mode, m.filterInput.Value())
	}
	key(m, "esc")
	// a paste in normal mode does nothing
	_, cmd := m.Update(tea.PasteMsg{Content: "dy"})
	drain(m, cmd)
	if m.mode != modeNormal || fb.count("PlanStatus") != 0 {
		t.Fatal("paste acted")
	}
	// in the form, multi-rune input is text
	key(m, "n")
	key(m, "abc")
	if v := m.form.inputs[fieldTitle].Value(); v != "abc" {
		t.Fatalf("form text %q", v)
	}
}

// AddRepos' output lines travel through the ordered queue; the summary of
// the `a` run must land after them, and no later progress line may hide an
// error summary.
func TestAddSummaryAfterOutput(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks(), repos: []string{"api", "docs", "lib", "web"},
		addErr: map[string]error{"web": errors.New("repo web: boom")}}
	m, _ := newTest(t, fb)
	var mu sync.Mutex
	var delivered []tea.Msg
	send, flush, stop := orderedSend(func(msg tea.Msg) {
		time.Sleep(20 * time.Millisecond) // a slow program: lines lag behind
		mu.Lock()
		delivered = append(delivered, msg)
		mu.Unlock()
	}, io.Discard)
	defer stop()
	m.flushOut = flush
	fb.addOut = func(r app.RepoArg) {
		for _, s := range []string{"fetching " + r.Name + "...", "added " + r.Name + " (rw) to beta: worktree at /x"} {
			send(warnMsg(s), s)
		}
	}
	// run cmd (the AddRepos call) as the program would: its result is
	// handled after whatever the queue delivered while it ran, and lines
	// the queue delivers later after it
	feed := func() {
		mu.Lock()
		msgs := delivered
		delivered = nil
		mu.Unlock()
		for _, x := range msgs {
			m.Update(x)
		}
	}
	step := func(cmd tea.Cmd) {
		msg := cmd()
		feed()
		m.Update(msg)
		flush()
		feed()
	}

	key(m, "a")
	key(m, " ") // lib rw
	step(press(m, "enter"))
	if m.statusErr || m.status != "added lib(rw) to beta" {
		t.Fatalf("summary overwritten: %q (err %v)", m.status, m.statusErr)
	}

	key(m, "a")
	key(m, "down")
	key(m, " ") // web rw: fails
	step(press(m, "enter"))
	if !m.statusErr || !strings.Contains(m.status, "failed: web: repo web: boom") {
		t.Fatalf("error summary overwritten: %q (err %v)", m.status, m.statusErr)
	}
	want := m.status
	for _, line := range []string{"fetching api...", "warning: something else"} {
		m.Update(warnMsg(line))
		if m.status != want || !m.statusErr {
			t.Fatalf("%q replaced the error summary: %q", line, m.status)
		}
	}
	// once a new action sets the status, lines show again
	key(m, "a")
	key(m, "esc")
	m.Update(warnMsg("fetching api..."))
	if m.status != "fetching api..." || m.statusErr {
		t.Fatalf("progress after action: %q", m.status)
	}
	m.Update(warnMsg("warning: w1"))
	m.Update(warnMsg("warning: w2"))
	m.Update(warnMsg("fetching docs..."))
	if m.status != "fetching docs..." {
		t.Fatalf("a line did not replace a line: %q", m.status)
	}
}

// The output lines of every task operation travel through the ordered
// queue (a status change's to its panel): its result's success status
// must land after them, not be replaced by a line the queue delivers late.
func TestOpStatusAfterOutput(t *testing.T) {
	newTask := func(m *Model) tea.Cmd {
		key(m, "n")
		typeText(m, "T")
		key(m, "down")
		typeText(m, "shop") // its repos are picked
		for i := fieldProject; i < fieldBacklog; i++ {
			key(m, "down")
		}
		return press(m, "enter")
	}
	closeTask := func(k string) func(m *Model) tea.Cmd {
		return func(m *Model) tea.Cmd {
			key(m, k) // the dialog, once the plan is back
			return press(m, "enter")
		}
	}
	rename := func(m *Model) tea.Cmd {
		key(m, "t")
		m.renameInput.SetValue("New title")
		return press(m, "enter")
	}
	for _, tc := range []struct {
		name string
		run  func(m *Model) tea.Cmd
		want string
	}{
		{"done", closeTask("d"), "beta → done"},
		{"cancel", closeTask("c"), "beta → cancelled"},
		{"new task", newTask, "created t (/tasks/t)"},
		{"session", func(m *Model) tea.Cmd { return press(m, "s") }, "started claude-1 in beta"},
		{"resume", func(m *Model) tea.Cmd { return press(m, "r") }, "resumed 1 session(s) in beta"},
		{"pr", func(m *Model) tea.Cmd { return press(m, "p") }, prSummary("beta", []app.PRResult{{Repo: "api", URL: "https://example.com/pr/1"}, {Repo: "web", Skipped: true, Reason: "no commits"}})},
		{"status", func(m *Model) tea.Cmd { _, cmd := m.Update(press(m, "2")()); return cmd }, "beta → " + string(model.AllStatuses[1])},
		{"rename", rename, "renamed beta to New title"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fb := &fakeBackend{tasks: sampleTasks(), repos: []string{"api"}, projects: []string{"shop"},
				projRepos: map[string][]app.RepoArg{"shop": {{Name: "api", Mode: model.ModeRW}}}}
			m, _ := newTest(t, fb)
			if s := m.selected().Task.Slug; s != "beta" {
				t.Fatalf("selected %s", s)
			}
			var mu sync.Mutex
			var delivered []tea.Msg
			send, flush, stop := orderedSend(func(msg tea.Msg) {
				time.Sleep(20 * time.Millisecond) // a slow program: lines lag behind
				mu.Lock()
				delivered = append(delivered, msg)
				mu.Unlock()
			}, io.Discard)
			defer stop()
			m.sendOut, m.flushOut = send, flush
			fb.out = func(op string) { send(warnMsg(op+": progress..."), op+": progress...") }
			fb.changeOut = func(p *app.StatusPlan, out io.Writer) { fmt.Fprintln(out, "beta: a step") }
			// as in TestAddSummaryAfterOutput: the result is handled after
			// what the queue delivered while the call ran, later lines after it
			feed := func() {
				mu.Lock()
				msgs := delivered
				delivered = nil
				mu.Unlock()
				for _, x := range msgs {
					m.Update(x)
				}
			}
			cmd := tc.run(m)
			if cmd == nil {
				t.Fatalf("no command; status %q", m.status)
			}
			msg := cmd()
			feed()
			if c := m.changes[2]; strings.HasPrefix(tc.want, "beta → ") && (c == nil || !slices.Equal(c.lines, []string{"beta: a step"})) {
				t.Fatalf("the change's line not in its panel before its result: %+v", c)
			}
			m.Update(msg)
			flush()
			feed()
			if m.status != tc.want || m.statusErr || !m.statusOK {
				t.Fatalf("status %q (err %v, ok %v), want %q", m.status, m.statusErr, m.statusOK, tc.want)
			}
		})
	}
}

func TestOrderedSendFlush(t *testing.T) {
	var mu sync.Mutex
	n := 0
	send, flush, stop := orderedSend(func(tea.Msg) {
		time.Sleep(time.Millisecond)
		mu.Lock()
		n++
		mu.Unlock()
	}, io.Discard)
	for i := 0; i < 20; i++ {
		send(warnMsg("x"), "x")
	}
	flush()
	mu.Lock()
	if n != 20 {
		t.Fatalf("flush returned after %d of 20 lines", n)
	}
	mu.Unlock()
	stop()
	done := make(chan struct{})
	go func() { flush(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("flush blocked after stop")
	}
}

// esc in the picker clears a filter first, then cancels.
func TestPickerEscClearsFilter(t *testing.T) {
	p := newPicker("Pick", nil, nil)
	p.setAvailable([]string{"api", "web"}, nil)
	p.update(keyMsg("w"))
	if res := p.update(keyMsg("esc")); res != pickContinue || p.filter != "" || len(p.visible()) != 2 {
		t.Fatalf("esc with filter: res %d filter %q", res, p.filter)
	}
	if res := p.update(keyMsg("esc")); res != pickCancel {
		t.Fatalf("esc without filter: res %d", res)
	}

	fb := &fakeBackend{tasks: sampleTasks(), repos: []string{"api", "docs", "lib", "web"}}
	m, _ := newTest(t, fb)
	key(m, "a")
	typeText(m, "we")
	key(m, "esc")
	if m.mode != modePicker || m.picker == nil || m.picker.filter != "" {
		t.Fatalf("esc with filter left the picker: mode %d", m.mode)
	}
	key(m, "esc")
	if m.mode != modeNormal || m.picker != nil {
		t.Fatalf("esc without filter: mode %d", m.mode)
	}
}

// The picker shows the last known repos at once and the refreshed list when
// it arrives: a cursor the user moved stays on the same repo, so space never
// toggles a repo the user did not highlight.
func TestPickerRefreshKeepsCursor(t *testing.T) {
	p := newPicker("Pick", nil, nil)
	p.available = []string{"api", "lib", "web"} // shown until the refresh
	p.initCursor()
	p.update(keyMsg("down"))
	if p.current() != "lib" {
		t.Fatalf("cursor on %q", p.current())
	}
	p.setAvailable([]string{"api", "docs", "lib", "web"}, nil)
	if p.current() != "lib" {
		t.Fatalf("after the refresh the cursor is on %q, want lib", p.current())
	}
	p.update(keyMsg(" "))
	if got := p.selection(); len(got) != 1 || got[0].Name != "lib" {
		t.Fatalf("space selected %v", got)
	}
	// Its repo gone from disk: the cursor stays at its row, clamped.
	p.update(keyMsg(" "))
	p.update(keyMsg(" ")) // deselected again
	p.update(keyMsg("end"))
	p.setAvailable([]string{"api", "docs"}, nil)
	if p.current() != "docs" {
		t.Fatalf("after its repo went the cursor is on %q, want docs", p.current())
	}
}

// Locked rows: the cursor marker is drawn on them, the cursor starts on
// the first unlocked row (also when the repo list is already known) and a
// hint (the last-repo refusal) survives moves.
func TestPickerLockedRows(t *testing.T) {
	locked := map[string]model.Mode{"api": model.ModeRW, "docs": model.ModeRO}
	p := newPicker("Pick", nil, locked)
	p.setAvailable([]string{"api", "docs", "lib", "web"}, nil)
	if p.current() != "lib" {
		t.Fatalf("initial cursor on %q", p.current())
	}
	p.update(keyMsg("home"))
	view := ansi.Strip(strings.Join(p.lines(60, 10), "\n"))
	if !strings.Contains(view, "▌ [rw] api  (in task)") {
		t.Fatalf("locked cursor row:\n%s", view)
	}
	p.msg = "a task keeps at least one repo"
	p.update(keyMsg("down"))
	p.update(keyMsg("down"))
	if !strings.Contains(p.msg, "at least one repo") {
		t.Fatal("hint cleared by moving")
	}
	// a refresh after the user moved keeps the cursor where it is
	p.setAvailable([]string{"api", "docs", "lib", "web"}, nil)
	if p.current() != "lib" || !strings.Contains(p.msg, "at least one repo") {
		t.Fatalf("refresh moved the cursor to %q / dropped the hint", p.current())
	}
	p.update(keyMsg("x")) // filter change clears the hint
	if p.msg != "" {
		t.Fatalf("hint kept after filtering: %q", p.msg)
	}

	// everything locked: cursor on the first row
	p = newPicker("Pick", nil, map[string]model.Mode{"a": model.ModeRO, "b": model.ModeRO})
	p.setAvailable([]string{"a", "b"}, nil)
	if p.current() != "a" {
		t.Fatalf("all locked: %q", p.current())
	}

	// the second `a` opens with the known repo list: cursor on lib too
	fb := &fakeBackend{tasks: sampleTasks(), repos: []string{"api", "docs", "lib", "web"}}
	m, _ := newTest(t, fb)
	key(m, "a")
	key(m, "esc")
	_, cmd := m.Update(keyMsg("a")) // repos refresh not yet delivered
	if m.picker == nil || m.picker.current() != "lib" {
		t.Fatalf("known repos: cursor not on lib")
	}
	drain(m, cmd)
	if m.picker.current() != "lib" {
		t.Fatalf("after refresh: cursor on %q", m.picker.current())
	}
}

// Project repos that arrive while the form's picker is open are
// preselected in the picker too, so confirming keeps them.
func TestProjectReposWhilePickerOpen(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks(), projects: []string{"shop"}, repos: []string{"api", "docs", "lib", "web"},
		projRepos: map[string][]app.RepoArg{"shop": {{Name: "api", Mode: model.ModeRW}, {Name: "lib", Mode: model.ModeRO}}}}
	m, _ := newTest(t, fb)
	key(m, "n")
	typeText(m, "T")
	key(m, "down")
	// type the project but hold back the repos load
	var load tea.Cmd
	for _, r := range "shop" {
		_, c := m.Update(keyMsg(string(r)))
		load = c
	}
	key(m, "down") // Repos
	key(m, " ")    // picker opens before the load completes
	if m.mode != modePicker {
		t.Fatalf("mode %d", m.mode)
	}
	key(m, "end")
	key(m, " ") // web rw
	drain(m, load)
	if got := summary(m.picker.sel); got != "api(rw) lib(ro) web(rw)" {
		t.Fatalf("picker selection %q", got)
	}
	key(m, "enter")
	if got := summary(m.form.repos); got != "api(rw) lib(ro) web(rw)" || m.form.preProject != "shop" {
		t.Fatalf("form repos after confirm %q (pre %q)", got, m.form.preProject)
	}
}

// selectTask selects the task with slug and loads its detail (as the
// debounced selection fetch would).
func selectTask(t *testing.T, m *Model, slug string) {
	t.Helper()
	for i := 0; i < len(m.rows) && (m.selected() == nil || m.selected().Task.Slug != slug); i++ {
		key(m, "k")
	}
	for i := 0; i < len(m.rows) && (m.selected() == nil || m.selected().Task.Slug != slug); i++ {
		key(m, "j")
	}
	sel := m.selected()
	if sel == nil || sel.Task.Slug != slug {
		t.Fatalf("cannot select %s (rows %v)", slug, rowSlugs(m))
	}
	drain(m, m.detailCmd(sel.Task.ID, slug, false))
}

func TestAssistantKey(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks()}
	m, _ := newTest(t, fb)
	selectTask(t, m, "gamma")
	if !strings.Contains(plainView(m), "A assistant") {
		t.Fatal("help lacks A")
	}
	cmd := press(m, "A")
	if cmd == nil || !m.assisting {
		t.Fatalf("A: cmd=%v assisting=%v", cmd, m.assisting)
	}
	// a second A while the first is in flight is refused
	if press(m, "A") != nil || !strings.Contains(m.status, "busy") {
		t.Fatalf("second A not refused: %q", m.status)
	}
	msg := cmd()
	if fb.count("Assistant") != 1 {
		t.Fatalf("Assistant calls: %+v", fb.calls)
	}
	_, next := m.Update(msg)
	if m.assisting || next == nil {
		t.Fatalf("after assistantMsg: assisting=%v next=%v", m.assisting, next)
	}
	if got := fmt.Sprintf("%T", next()); !strings.Contains(got, "execMsg") {
		t.Fatalf("A did not exec the attach command: %s", got)
	}

	// no task at all: the assistant opens all the same
	fb2 := &fakeBackend{}
	m2, _ := newTest(t, fb2)
	key(m2, "A")
	if fb2.count("Assistant") != 1 {
		t.Fatalf("Assistant without tasks: %+v", fb2.calls)
	}

	// errors land in the status line
	fb3 := &fakeBackend{tasks: sampleTasks(), assistErr: errors.New("tmux exploded")}
	m3, _ := newTest(t, fb3)
	key(m3, "A")
	if !strings.Contains(m3.status, "assistant: tmux exploded") || m3.assisting {
		t.Fatalf("status %q assisting=%v", m3.status, m3.assisting)
	}
}

func sess(id int64, st model.SessionState) model.Session {
	return model.Session{ID: id, State: st, LastEventAt: t0}
}

func TestAggregateDot(t *testing.T) {
	cases := []struct {
		name  string
		ss    []model.Session
		want  dotKind
		glyph string
		style lipgloss.Style
	}{
		{"none", nil, dotNone, " ", lipgloss.NewStyle()},
		{"ended only", []model.Session{sess(1, model.StateEnded), sess(2, model.StateEnded)}, dotNone, " ", lipgloss.NewStyle()},
		{"stopped", []model.Session{sess(1, model.StateEnded), sess(2, model.StateStopped)}, dotStopped, "○", stopStyle},
		{"idle beats stopped", []model.Session{sess(1, model.StateStopped), sess(2, model.StateIdle)}, dotIdle, "●", idleStyle},
		{"running beats idle", []model.Session{sess(1, model.StateIdle), sess(2, model.StateRunning), sess(3, model.StateStopped)}, dotRunning, "●", runStyle},
		{"waiting beats all", []model.Session{sess(1, model.StateRunning), sess(2, model.StateWaiting), sess(3, model.StateIdle)}, dotWaiting, "●", waitStyle},
	}
	for _, c := range cases {
		k := aggregate(c.ss)
		if k != c.want {
			t.Errorf("%s: aggregate %d, want %d", c.name, k, c.want)
		}
		g, st := dotFor(k)
		if g != c.glyph || st.GetForeground() != c.style.GetForeground() || st.GetBold() != c.style.GetBold() {
			t.Errorf("%s: dot %q fg %v bold %v", c.name, g, st.GetForeground(), st.GetBold())
		}
		if ansi.StringWidth(g) != 1 {
			t.Errorf("%s: glyph width %d", c.name, ansi.StringWidth(g))
		}
	}
	if waitStyle.GetForeground() != accent || !waitStyle.GetBold() {
		t.Error("waiting dot is not accent + bold")
	}
	if runStyle.GetForeground() != okColor {
		t.Error("running dot is not green")
	}
}

// listLine returns the plain list line of task slug (left pane).
func listLine(t *testing.T, m *Model, slug string) string {
	t.Helper()
	for _, l := range strings.Split(plainView(m), "\n") {
		// "│ " + the row (its lead: the selection bar or a space) + " │ │ details"
		parts := strings.SplitN(l, "│", 3)
		if len(parts) < 3 {
			continue
		}
		left := []rune(parts[1])
		if len(left) < 2 {
			continue
		}
		if row := string(left[2:]); strings.Contains(row, slug) && !strings.Contains(row, "slug") {
			return row
		}
	}
	t.Fatalf("no list line for %s:\n%s", slug, plainView(m))
	return ""
}

// selectSlug selects task slug directly (no debounce).
func selectSlug(t *testing.T, m *Model, slug string) {
	t.Helper()
	for i, r := range m.rows {
		if r.isTask() && r.task.Task.Slug == slug {
			m.selIdx, m.selID = i, r.task.Task.ID
			return
		}
	}
	t.Fatalf("no row for %s", slug)
}

func TestRowDots(t *testing.T) {
	fb := &fakeBackend{tasks: []app.TaskView{
		tv(1, "ended", model.StatusActive, sess(1, model.StateEnded)),
		tv(2, "empty", model.StatusActive),
		tv(3, "waits", model.StatusActive, sess(2, model.StateRunning), sess(3, model.StateWaiting)),
		tv(4, "runs", model.StatusActive, sess(4, model.StateIdle), sess(5, model.StateRunning)),
		tv(5, "idles", model.StatusActive, sess(6, model.StateIdle), sess(7, model.StateStopped)),
		tv(6, "stops", model.StatusActive, sess(8, model.StateStopped), sess(9, model.StateEnded)),
	}}
	m, _ := newTest(t, fb)
	want := map[string]string{"ended": "  ", "empty": "  ", "waits": "● ", "runs": "● ", "idles": "● ", "stops": "○ "}
	for slug, dot := range want {
		prefix := dot + "Title of " + slug
		for _, sel := range []bool{false, true} {
			if sel {
				selectSlug(t, m, slug)
			}
			if l := listLine(t, m, slug); !strings.HasPrefix(l, prefix) {
				t.Errorf("%s (sel %v): %q, want prefix %q", slug, sel, l, prefix)
			}
		}
	}
}

func TestDirtyStar(t *testing.T) {
	fb := &fakeBackend{tasks: append(sampleTasks(),
		tv(5, "shut", model.StatusDone), tv(6, "busy", model.StatusActive, sess(1, model.StateRunning))),
		dirty: map[int64]bool{1: true, 3: true, 5: true, 6: true}}
	m, _ := newTest(t, fb)
	if fb.count("DirtyTasks") != 1 {
		t.Fatalf("DirtyTasks at start: %d", fb.count("DirtyTasks"))
	}
	for slug, want := range map[string]string{
		"alpha": "  Title of alpha* ",
		"beta":  "  Title of beta ",
		"gamma": "● Title of gamma* ",
		"delta": "  Title of delta ",
		"shut":  "  Title of shut ", // closed: never starred
		"busy":  "● Title of busy* ",
	} {
		for _, sel := range []bool{false, true} {
			if sel {
				selectSlug(t, m, slug)
			}
			if l := listLine(t, m, slug); !strings.HasPrefix(l, want) {
				t.Errorf("%s (sel %v): %q, want prefix %q", slug, sel, l, want)
			}
		}
	}
	// the star survives truncation of a long title
	fb.tasks[0].Task.Title = "alpha has a long title"
	drain(m, m.reload())
	m.Update(tea.WindowSizeMsg{Width: 12, Height: 20})
	found := false
	for _, l := range strings.Split(plainView(m), "\n") {
		if strings.HasPrefix(strings.TrimLeft(l, "▌ "), "alpha") { // selected or not
			found = true
			if !strings.Contains(l, "*") || ansi.StringWidth(l) > 12 {
				t.Errorf("narrow alpha row %q", l)
			}
		}
	}
	if !found {
		t.Fatalf("no alpha row:\n%s", plainView(m))
	}
}

func TestDirtyTicks(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks(), dirty: map[int64]bool{1: true}}
	m, sched := newTest(t, fb)
	countTicks := func() int {
		n := 0
		for _, msg := range *sched {
			if _, ok := msg.(dirtyTickMsg); ok {
				n++
			}
		}
		return n
	}
	// Init runs one check; its result arms the (single) next tick
	if countTicks() != 1 || fb.count("DirtyTasks") != 1 || !m.dirty[1] || m.dirtying {
		t.Fatalf("start: ticks %d calls %d dirty %v", countTicks(), fb.count("DirtyTasks"), m.dirty)
	}
	// a tick starts one check and does not reschedule itself
	*sched = nil
	fb.dirty = map[int64]bool{2: true}
	_, cmd := m.Update(dirtyTickMsg{})
	if countTicks() != 0 || !m.dirtying || cmd == nil {
		t.Fatalf("tick: sched %v dirtying %v", *sched, m.dirtying)
	}
	if fb.count("DirtyTasks") != 1 {
		t.Fatal("tick blocked on DirtyTasks")
	}
	if !m.dirty[1] {
		t.Fatal("last result dropped before the new one arrived")
	}
	// a stray tick while the check is in flight starts and arms nothing
	if _, cmd2 := m.Update(dirtyTickMsg{}); cmd2 != nil || countTicks() != 0 {
		t.Fatalf("in-flight tick: cmd %v ticks %d", cmd2 != nil, countTicks())
	}
	// the next tick is armed only once the check finished
	drain(m, cmd)
	if fb.count("DirtyTasks") != 2 || m.dirtying || m.dirty[1] || !m.dirty[2] {
		t.Fatalf("result not applied: %v", m.dirty)
	}
	if countTicks() != 1 {
		t.Fatalf("ticks after result: %d", countTicks())
	}
	if !strings.Contains(listLine(t, m, "beta"), "beta*") || strings.Contains(listLine(t, m, "alpha"), "alpha*") {
		t.Fatalf("view:\n%s", plainView(m))
	}
	// an error keeps the last result, is reported once and still re-arms
	fb.dirtyErr = errors.New("boom")
	*sched = nil
	_, cmd = m.Update(dirtyTickMsg{})
	drain(m, cmd)
	if !m.dirty[2] || !m.statusErr || !strings.Contains(m.status, "boom") || countTicks() != 1 {
		t.Fatalf("error: dirty %v status %q ticks %d", m.dirty, m.status, countTicks())
	}
	m.status, m.statusErr = "", false
	_, cmd = m.Update(dirtyTickMsg{})
	drain(m, cmd)
	if m.status != "" {
		t.Fatalf("same error shown again: %q", m.status)
	}
	// list ticks do not start dirty checks
	n := fb.count("DirtyTasks")
	_, cmd = m.Update(listTickMsg{})
	drain(m, cmd)
	if fb.count("DirtyTasks") != n {
		t.Fatal("list tick ran DirtyTasks")
	}
}

func TestDirtyTimeout(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks(), dirty: map[int64]bool{1: true}}
	m, sched := newTest(t, fb)
	if m.dirtyTimeout != dirtyTimeout {
		t.Fatalf("default timeout %v", m.dirtyTimeout)
	}
	m.dirtyTimeout = 20 * time.Millisecond
	fb.dirtyHang = true
	for i := 0; i < 2; i++ {
		*sched = nil
		_, cmd := m.Update(dirtyTickMsg{})
		drain(m, cmd)
		if m.dirtying || !m.dirty[1] || len(*sched) != 1 {
			t.Fatalf("hung check %d: dirtying %v dirty %v sched %v", i, m.dirtying, m.dirty, *sched)
		}
		if i == 0 && (!m.statusErr || !strings.Contains(m.status, "timed out")) {
			t.Fatalf("timeout not shown: %q", m.status)
		}
		if i == 1 && m.status != "" {
			t.Fatalf("timeout shown again: %q", m.status)
		}
		m.status, m.statusErr = "", false
	}
	// recovery clears the error so a later timeout is shown again
	fb.dirtyHang, fb.dirty = false, map[int64]bool{2: true}
	_, cmd := m.Update(dirtyTickMsg{})
	drain(m, cmd)
	if !m.dirty[2] || m.dirtyErr != "" {
		t.Fatalf("after recovery: dirty %v err %q", m.dirty, m.dirtyErr)
	}
}

func TestSelectedRowSeparator(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks()}
	m, _ := newTest(t, fb)
	var r row
	for _, x := range m.rows {
		if x.isTask() && x.task.Task.Slug == "gamma" {
			r = x
		}
	}
	glyph, dotStyle := dotFor(aggregate(r.task.Sessions))
	dot := dotStyle.Render(glyph)
	selDot := barStyle.Render("▌") + dotStyle.Background(surface).Render(glyph)
	if l := m.rowLine(r, true, 40); !strings.HasPrefix(l, selDot+selStyle.Render(" ")) {
		t.Fatalf("selected row %q", l)
	}
	if l := m.rowLine(r, false, 40); !strings.HasPrefix(l, " "+dot+" ") {
		t.Fatalf("unselected row %q", l)
	}
}

func TestLegend(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks()}
	m, _ := newTest(t, fb)
	keys := strings.Split(listKeys, "  ")
	// Wide enough for the keys and the whole legend: one line.
	m.Update(tea.WindowSizeMsg{Width: 220, Height: 30})
	lines := strings.Split(plainView(m), "\n")
	if help := lines[len(lines)-1]; !strings.HasPrefix(help, listKeys) || !strings.Contains(help, "● waiting/running/idle  ○ stopped  * uncommitted") ||
		ansi.StringWidth(help) > 220 || len(lines) != 30 {
		t.Fatalf("wide help %q", help)
	}
	// Just too narrow for the stopped mark: the short legend.
	m.Update(tea.WindowSizeMsg{Width: ansi.StringWidth(lines[len(lines)-1]) - 1, Height: 30})
	lines = strings.Split(plainView(m), "\n")
	if help := lines[len(lines)-1]; !strings.Contains(help, "● waiting/running/idle  * uncommitted") || strings.Contains(help, "stopped") {
		t.Fatalf("short legend %q", help)
	}
	// 120 and 80 columns: the keys wrap onto a second line, every one of
	// them shown; the legend follows when it fits.
	for _, c := range []struct {
		w      int
		legend string
	}{{120, "● waiting/running/idle  ○ stopped  * uncommitted"}, {80, ""}} {
		m.Update(tea.WindowSizeMsg{Width: c.w, Height: 30})
		lines = strings.Split(plainView(m), "\n")
		if len(lines) != 30 {
			t.Fatalf("width %d: %d lines", c.w, len(lines))
		}
		help := lines[len(lines)-2:]
		for _, l := range help {
			if ansi.StringWidth(l) > c.w || strings.Contains(l, "…") {
				t.Fatalf("width %d: help line %q", c.w, l)
			}
		}
		joined := strings.TrimRight(help[0], " ") + "  " + help[1]
		if !strings.HasPrefix(joined, listKeys) {
			t.Fatalf("width %d: keys %q", c.w, help)
		}
		for _, k := range keys {
			if !strings.Contains(help[0], k) && !strings.Contains(help[1], k) {
				t.Errorf("width %d: %q not shown: %q", c.w, k, help)
			}
		}
		if c.legend != "" && !strings.HasSuffix(help[1], c.legend) {
			t.Errorf("width %d: no legend: %q", c.w, help)
		}
		if c.legend == "" && strings.Contains(help[1], "uncommitted") {
			t.Errorf("width %d: legend that does not fit: %q", c.w, help)
		}
	}
	// Narrower still: two lines, the second truncated; a short terminal:
	// one line.
	m.Update(tea.WindowSizeMsg{Width: 30, Height: 30})
	lines = strings.Split(plainView(m), "\n")
	if l := lines[len(lines)-1]; !strings.HasSuffix(l, "…") || ansi.StringWidth(l) > 30 || !strings.HasPrefix(lines[len(lines)-2], "n new  enter open") {
		t.Fatalf("width 30: %q", lines[len(lines)-2:])
	}
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 7})
	lines = strings.Split(plainView(m), "\n")
	if len(lines) != 7 || !strings.HasPrefix(lines[6], "n new") || strings.HasPrefix(lines[5], "n new") || !strings.HasSuffix(lines[6], "…") {
		t.Fatalf("height 7: %q", lines)
	}
}

func TestDotsSmallSizes(t *testing.T) {
	fb := &fakeBackend{tasks: []app.TaskView{
		tv(1, "a-very-long-slug-that-will-not-fit", model.StatusActive, sess(1, model.StateWaiting)),
		tv(2, "b", model.StatusActive, sess(2, model.StateStopped)),
		tv(3, "c", model.StatusReview),
		tv(4, "d", model.StatusDone, sess(3, model.StateRunning)),
	}, dirty: map[int64]bool{1: true, 2: true, 3: true, 4: true}}
	m, _ := newTest(t, fb)
	m.busy[1] = "pr"
	for w := 0; w <= 50; w++ {
		for _, h := range []int{0, 1, 2, 3, 6} {
			m.Update(tea.WindowSizeMsg{Width: w, Height: h})
			for _, slug := range []string{"a-very-long-slug-that-will-not-fit", "b", "d"} {
				selectSlug(t, m, slug)
				if !fits(t, m.View().Content, w, h, fmt.Sprintf("%dx%d %s", w, h, slug)) {
					t.FailNow()
				}
			}
		}
	}
}

func choice(id int64, st model.SessionState, live bool, title, last string, age time.Duration) app.SessionChoice {
	return app.SessionChoice{
		Session: model.Session{ID: id, Name: fmt.Sprintf("claude-%d", id), State: st, LastEventAt: t0.Add(time.Hour - age)},
		Live:    live, Title: title, LastPrompt: last,
	}
}

// runOpen runs the command an open step returned and feeds its openMsg back,
// returning the follow-up command (the exec, if it attached).
func runOpen(t *testing.T, m *Model, cmd tea.Cmd) tea.Cmd {
	t.Helper()
	if cmd == nil {
		t.Fatal("no open command")
	}
	msg := cmd()
	if _, ok := msg.(openMsg); !ok {
		t.Fatalf("open step returned %T", msg)
	}
	_, next := m.Update(msg)
	return next
}

func isExec(cmd tea.Cmd) bool {
	return cmd != nil && strings.Contains(fmt.Sprintf("%T", cmd()), "execMsg")
}

func TestOpenNoSessionsAttachesDirectly(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks()}
	m, _ := newTest(t, fb)
	selectTask(t, m, "alpha")
	next := runOpen(t, m, press(m, "enter"))
	if !isExec(next) || m.mode != modeNormal || m.sessPick != nil {
		t.Fatalf("enter without sessions: exec=%v mode=%v", next != nil, m.mode)
	}
	if c := fb.last("OpenOrChoose"); c == nil || c.args[0] != "alpha" || fb.count("OpenNew")+fb.count("OpenSession") != 0 {
		t.Fatalf("calls %+v", fb.calls)
	}
	if _, busy := m.busy[1]; busy {
		t.Fatal("task still busy after open")
	}
}

func TestOpenSessionPicker(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks(), choices: map[string][]app.SessionChoice{"gamma": {
		choice(7, model.StateWaiting, true, "Fix the login redirect", "now add a test", 2*time.Minute),
		choice(5, model.StateEnded, false, "Refactor the session store", "run the tests again", 3*time.Hour),
		choice(4, model.StateStopped, false, "claude-4", "", 50*time.Hour),
	}}}
	m, _ := newTest(t, fb)
	selectTask(t, m, "gamma")

	// Enter shows the picker and launches nothing.
	if next := runOpen(t, m, press(m, "enter")); next != nil {
		t.Fatalf("picker step returned a command")
	}
	// It opens on the most recently active session.
	if m.mode != modeSessions || m.sessPick == nil || m.sessPick.cursor != 1 {
		t.Fatalf("mode %v picker %+v", m.mode, m.sessPick)
	}
	v := plainView(m)
	for _, s := range []string{"Open gamma", "+ New session", "1 live (attach)  2 past",
		"▌ ● waiting  2m ago   Fix the login redirect  claude-7  last: now add a test",
		"ended    3h ago   Refactor the session store  claude-5  last: run the tests again",
		"stopped  2d ago   claude-4", "↑/↓ move  enter open (live: attach, past: resume)  esc cancel"} {
		if !strings.Contains(v, s) {
			t.Errorf("picker view lacks %q:\n%s", s, v)
		}
	}
	if strings.Contains(v, "claude-4  claude-4") {
		t.Errorf("name repeated when it is the title:\n%s", v)
	}
	// New session first, then the sessions in the backend's order.
	lines := strings.Split(v, "\n")
	idx := func(s string) int {
		for i, l := range lines {
			if strings.Contains(l, s) {
				return i
			}
		}
		return -1
	}
	if !(idx("New session") < idx("Fix the login") && idx("Fix the login") < idx("Refactor") && idx("Refactor") < idx("stopped")) {
		t.Errorf("row order wrong:\n%s", v)
	}

	// Navigation stays within the rows.
	for _, c := range []struct {
		key  string
		want int
	}{{"up", 0}, {"down", 1}, {"j", 2}, {"down", 3}, {"down", 3}, {"k", 2}, {"ctrl+p", 1}, {"ctrl+n", 2}, {"pgup", 0}, {"pgdown", 3}} {
		key(m, c.key)
		if m.sessPick.cursor != c.want {
			t.Fatalf("after %s cursor = %d, want %d", c.key, m.sessPick.cursor, c.want)
		}
	}
	if !strings.Contains(plainView(m), "▌ ○ stopped  2d ago") {
		t.Errorf("highlight not on the stopped session:\n%s", plainView(m))
	}

	// Esc launches nothing.
	key(m, "esc")
	if m.mode != modeNormal || m.sessPick != nil || !strings.Contains(m.status, "cancelled") {
		t.Fatalf("esc: mode %v status %q", m.mode, m.status)
	}
	if fb.count("OpenNew")+fb.count("OpenSession") != 0 {
		t.Fatalf("esc launched something: %+v", fb.calls)
	}

	// Enter on "New session" starts one and attaches.
	runOpen(t, m, press(m, "enter"))
	key(m, "up")
	cmd := press(m, "enter")
	if m.mode != modeNormal || m.busy[3] == "" {
		t.Fatalf("after pick: mode %v busy %v", m.mode, m.busy)
	}
	if next := runOpen(t, m, cmd); !isExec(next) {
		t.Fatal("new session did not attach")
	}
	if c := fb.last("OpenNew"); c == nil || c.args[0] != "gamma" || fb.count("OpenSession") != 0 {
		t.Fatalf("calls %+v", fb.calls)
	}

	// Enter on a past session resumes exactly that one and attaches.
	runOpen(t, m, press(m, "enter"))
	key(m, "down")
	if next := runOpen(t, m, press(m, "enter")); !isExec(next) {
		t.Fatal("past session did not attach")
	}
	if c := fb.last("OpenSession"); c == nil || c.args[0] != "gamma" || c.args[1] != int64(5) {
		t.Fatalf("OpenSession %+v", c)
	}

	// A live session too (attach with its window selected: the backend's
	// job); plain enter picks the most recent one.
	runOpen(t, m, press(m, "enter"))
	runOpen(t, m, press(m, "enter"))
	if c := fb.last("OpenSession"); c == nil || c.args[1] != int64(7) {
		t.Fatalf("OpenSession %+v", c)
	}

	// Errors land in the status line.
	runOpen(t, m, press(m, "enter"))
	fb.openErr = errors.New("session 5 was resumed meanwhile")
	key(m, "down")
	key(m, "enter")
	if !strings.Contains(m.status, "open: session 5 was resumed meanwhile") || !m.statusErr || m.mode != modeNormal {
		t.Fatalf("status %q mode %v", m.status, m.mode)
	}
}

func TestSessionPickerStartsOnMostRecent(t *testing.T) {
	for _, tc := range []struct {
		name    string
		choices []app.SessionChoice
		want    int
	}{
		{"past newer than live", []app.SessionChoice{
			choice(7, model.StateIdle, true, "live", "", 3*time.Hour),
			choice(5, model.StateEnded, false, "past", "", time.Minute),
			choice(4, model.StateEnded, false, "older", "", 2*time.Hour),
		}, 2},
		{"tie keeps list order", []app.SessionChoice{
			choice(7, model.StateIdle, true, "a", "", time.Hour),
			choice(5, model.StateEnded, false, "b", "", time.Hour),
		}, 1},
		{"none", nil, 0},
	} {
		if got := newSessionPicker(1, "x", tc.choices).cursor; got != tc.want {
			t.Errorf("%s: cursor %d, want %d", tc.name, got, tc.want)
		}
	}
}

// Fast j/k in the session picker may arrive as one event ("jj"): each
// letter moves, as in the task list.
func TestSessionPickerMultiRuneKeys(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks(), choices: map[string][]app.SessionChoice{"gamma": {
		choice(7, model.StateIdle, true, "a", "", time.Minute),
		choice(5, model.StateEnded, false, "b", "", time.Hour),
		choice(4, model.StateEnded, false, "c", "", 2*time.Hour),
	}}}
	m, _ := newTest(t, fb)
	selectTask(t, m, "gamma")
	runOpen(t, m, press(m, "enter"))
	if m.mode != modeSessions || m.sessPick.cursor != 1 {
		t.Fatalf("mode %v, picker %+v", m.mode, m.sessPick)
	}
	key(m, "jj")
	if m.sessPick.cursor != 3 {
		t.Fatalf("jj: cursor %d, want 3", m.sessPick.cursor)
	}
	key(m, "kkk")
	if m.sessPick.cursor != 0 {
		t.Fatalf("kkk: cursor %d, want 0", m.sessPick.cursor)
	}
}

func TestOpenChoicesWhileBusyElsewhere(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks(), choices: map[string][]app.SessionChoice{
		"gamma": {choice(7, model.StateIdle, true, "t", "", time.Minute)}}}
	m, _ := newTest(t, fb)
	selectTask(t, m, "gamma")
	cmd := press(m, "enter")
	key(m, "/") // the user moved on before the choices arrived
	if next := runOpen(t, m, cmd); next != nil || m.mode != modeFilter || m.sessPick != nil {
		t.Fatalf("picker yanked the user out of the filter: mode %v", m.mode)
	}
	if !strings.Contains(m.status, "press enter again") {
		t.Fatalf("status %q", m.status)
	}
}

// An attach that arrives after the user moved to another mode (or asked to
// quit) is not run: the keys typed there must not go to Claude.
func TestLateAttachDoesNotStealKeys(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks()}
	m, _ := newTest(t, fb)
	selectTask(t, m, "alpha")
	cmd := press(m, "enter")
	key(m, "/")
	if next := runOpen(t, m, cmd); isExec(next) || m.mode != modeFilter {
		t.Fatalf("late open attached: mode %v", m.mode)
	}
	if !strings.Contains(m.status, "open alpha: ready — press enter again") {
		t.Fatalf("status %q", m.status)
	}
	if _, busy := m.busy[1]; busy {
		t.Fatal("task still busy after open")
	}

	m, _ = newTest(t, &fakeBackend{tasks: sampleTasks()})
	cmd = press(m, "A")
	key(m, "/")
	if _, next := m.Update(cmd()); next != nil || m.mode != modeFilter || m.assisting {
		t.Fatalf("late assistant attached: mode %v assisting %v", m.mode, m.assisting)
	}
	if !strings.Contains(m.status, "assistant ready — press A again") {
		t.Fatalf("status %q", m.status)
	}
}

func TestChoiceRowSnippetFits(t *testing.T) {
	c := choice(5, model.StateEnded, false, "Refactor the session store", "run the tests again", time.Hour)
	now := t0.Add(time.Hour)
	wide := ansi.Strip(choiceRow(c, false, 120, now))
	if !strings.Contains(wide, "Refactor the session store  claude-5  last: run the tests again") {
		t.Fatalf("wide row %q", wide)
	}
	// Narrow: the snippet goes first, then the name; the title stays.
	mid := ansi.Strip(choiceRow(c, false, 60, now))
	if strings.Contains(mid, "last:") || !strings.Contains(mid, "Refactor the session store") {
		t.Fatalf("mid row %q", mid)
	}
	narrow := ansi.Strip(choiceRow(c, true, 40, now))
	if strings.Contains(narrow, "claude-5") || !strings.Contains(narrow, "▌ · ended    1h ago   Refactor") || ansi.StringWidth(narrow) != 40 {
		t.Fatalf("narrow row %q", narrow)
	}
	// Same text as the title: no snippet.
	c.LastPrompt = c.Title
	if s := ansi.Strip(choiceRow(c, false, 200, now)); strings.Contains(s, "last:") {
		t.Fatalf("snippet repeats the title: %q", s)
	}
	// Tiny sizes never panic.
	p := newSessionPicker(1, "x", []app.SessionChoice{c})
	for w := 0; w < 12; w++ {
		for h := 0; h < 8; h++ {
			got := p.lines(w, h, now)
			if h > 0 && w > 0 && len(got) != h {
				t.Fatalf("lines(%d,%d) = %d lines", w, h, len(got))
			}
			fits(t, strings.Join(got, "\n"), w, 0, fmt.Sprintf("lines(%d,%d)", w, h))
		}
	}
}

// titledTasks are tasks whose titles share nothing with their slugs.
func titledTasks() []app.TaskView {
	ts := []app.TaskView{
		tv(1, "fix-login", model.StatusActive),
		tv(2, "spike-cache", model.StatusBacklog),
		tv(3, "long-one", model.StatusActive),
	}
	ts[0].Task.Title = "Repair the sign-in page"
	ts[1].Task.Title = "Try Redis"
	ts[2].Task.Title = "A very long title that will never fit in the narrow left pane of the list"
	return ts
}

func TestListShowsTitleNotSlug(t *testing.T) {
	fb := &fakeBackend{tasks: titledTasks(), dirty: map[int64]bool{3: true}}
	m, _ := newTest(t, fb)
	selectTask(t, m, "fix-login")
	var left []string
	for _, l := range strings.Split(plainView(m), "\n") {
		if parts := strings.SplitN(l, "│", 3); len(parts) == 3 {
			left = append(left, parts[1]) // the list box's inside
		}
	}
	list := strings.Join(left, "\n")
	for _, want := range []string{"  Repair the sign-in page", "  Try Redis", "  A very long title"} {
		if !strings.Contains(list, want) {
			t.Errorf("list lacks %q:\n%s", want, list)
		}
	}
	for _, slug := range []string{"fix-login", "spike-cache", "long-one"} {
		if strings.Contains(list, slug) {
			t.Errorf("list shows slug %q:\n%s", slug, list)
		}
	}
	// long titles are truncated to the pane, keeping the dirty star
	for _, l := range left {
		if strings.Contains(l, "A very long") {
			if !strings.Contains(l, "…*") || ansi.StringWidth(strings.TrimRight(l, " ")) > 48 {
				t.Errorf("long title row %q", l)
			}
		}
	}
	// the slug is still in the details pane
	if v := plainView(m); !strings.Contains(v, "slug      fix-login") || !strings.Contains(v, "Repair the sign-in page") {
		t.Fatalf("details pane:\n%s", v)
	}
	// a blank title falls back to the slug
	fb.tasks[1].Task.Title = " \t"
	drain(m, m.reload())
	if !strings.Contains(plainView(m), "  spike-cache") {
		t.Fatalf("blank title not replaced by the slug:\n%s", plainView(m))
	}
}

func TestFilterMatchesSlugAndTitle(t *testing.T) {
	fb := &fakeBackend{tasks: titledTasks()}
	m, _ := newTest(t, fb)
	for _, c := range []struct {
		filter string
		want   []string
	}{
		{"spike", []string{"#backlog", "spike-cache"}}, // slug only
		{"REDIS", []string{"#backlog", "spike-cache"}}, // title only, any case
		{"sign-in", []string{"#active", "fix-login"}},  // title
		{"login", []string{"#active", "fix-login"}},    // slug
		{"nothing-matches", nil},
	} {
		key(m, "/")
		m.filterInput.SetValue("")
		typeText(m, c.filter)
		key(m, "enter")
		if got := rowSlugs(m); !reflect.DeepEqual(got, c.want) {
			t.Errorf("filter %q: rows %v, want %v", c.filter, got, c.want)
		}
	}
}

func TestRenameKey(t *testing.T) {
	fb := &fakeBackend{tasks: titledTasks()}
	m, _ := newTest(t, fb)
	selectTask(t, m, "fix-login")
	if v := plainView(m); !strings.Contains(v, "t rename") {
		t.Fatalf("help lacks t:\n%s", v)
	}

	// t opens the input prefilled with the current title; esc cancels
	key(m, "t")
	if m.mode != modeRename || m.renameInput.Value() != "Repair the sign-in page" {
		t.Fatalf("t: mode %v value %q", m.mode, m.renameInput.Value())
	}
	if v := plainView(m); !strings.Contains(v, "title> Repair the sign-in page") || !strings.Contains(v, "enter save  esc cancel") {
		t.Fatalf("rename input not shown:\n%s", v)
	}
	typeText(m, " NOT SAVED")
	key(m, "esc")
	if m.mode != modeNormal || fb.count("Rename") != 0 || !strings.Contains(m.status, "cancelled") {
		t.Fatalf("esc: mode %v calls %d status %q", m.mode, fb.count("Rename"), m.status)
	}
	if fb.tasks[0].Task.Title != "Repair the sign-in page" {
		t.Fatal("esc changed the title")
	}

	// enter saves (async, busy while running); typed keys don't trigger commands
	key(m, "t")
	if m.renameInput.Value() != "Repair the sign-in page" {
		t.Fatalf("not prefilled again: %q", m.renameInput.Value())
	}
	m.renameInput.SetValue("")
	typeText(m, "  d s q   Fix login  ")
	if m.mode != modeRename || m.confirm != nil || fb.count("NewSession") != 0 {
		t.Fatal("keys leaked to normal mode")
	}
	cmd := press(m, "enter")
	if m.mode != modeNormal || m.busy[1] != "rename fix-login" {
		t.Fatalf("after enter: mode %v busy %v", m.mode, m.busy)
	}
	drain(m, cmd)
	c := fb.last("Rename")
	if c == nil || c.args[0] != "fix-login" || c.args[1] != "d s q Fix login" {
		t.Fatalf("Rename call %+v", c)
	}
	if len(m.busy) != 0 || m.status != "renamed fix-login to d s q Fix login" {
		t.Fatalf("busy %v status %q", m.busy, m.status)
	}
	if l := listLine(t, m, "d s q Fix login"); !strings.Contains(l, "d s q Fix login") {
		t.Fatalf("list not updated: %q", l)
	}

	// empty title: refused, input stays open with an error; esc then cancels
	key(m, "t")
	m.renameInput.SetValue("   ")
	key(m, "enter")
	if m.mode != modeRename || fb.count("Rename") != 1 || !m.statusErr || !strings.Contains(plainView(m), "cannot be empty") {
		t.Fatalf("empty: mode %v calls %d status %q", m.mode, fb.count("Rename"), m.status)
	}
	typeText(m, "x") // editing clears the error
	if m.statusErr {
		t.Fatalf("error kept while editing: %q", m.status)
	}
	key(m, "esc")
	if m.mode != modeNormal || fb.count("Rename") != 1 {
		t.Fatal("esc after an empty title")
	}

	// unchanged title: nothing saved
	key(m, "t")
	key(m, "enter")
	if m.mode != modeNormal || fb.count("Rename") != 1 || !strings.Contains(m.status, "unchanged") {
		t.Fatalf("unchanged: calls %d status %q", fb.count("Rename"), m.status)
	}

	// backend errors land in the status line
	fb.renameErr = errors.New("database is locked")
	key(m, "t")
	typeText(m, "!")
	key(m, "enter")
	if !m.statusErr || !strings.Contains(m.status, "rename: database is locked") {
		t.Fatalf("error status %q", m.status)
	}

	// busy task: t refused
	m.busy[1] = "pr fix-login"
	key(m, "t")
	if m.mode != modeNormal || !strings.Contains(m.status, "busy") {
		t.Fatalf("busy: mode %v status %q", m.mode, m.status)
	}
	delete(m.busy, 1)

	// resizing while editing resizes the input
	key(m, "t")
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 40})
	if want := 80 - len(m.renameInput.Prompt) - 1; m.renameInput.Width() != want {
		t.Fatalf("rename input width after resize = %d, want %d", m.renameInput.Width(), want)
	}
}

// TestRenameLongLegacyTitle: a title longer than the input's CharLimit
// (from before the cap) is cut when prefilled; submitting it unchanged
// saves nothing, an edit saves at most MaxTitleLen.
func TestRenameLongLegacyTitle(t *testing.T) {
	fb := &fakeBackend{tasks: titledTasks()}
	legacy := strings.Repeat("legacy ", 73) // 511 chars
	legacy = legacy[:len(legacy)-1]
	fb.tasks[0].Task.Title = legacy
	m, _ := newTest(t, fb)
	selectTask(t, m, "fix-login")
	if m.renameInput.CharLimit != model.MaxTitleLen {
		t.Fatalf("CharLimit = %d", m.renameInput.CharLimit)
	}
	key(m, "t")
	if got := m.renameInput.Value(); len([]rune(got)) != model.MaxTitleLen || !strings.HasPrefix(legacy, got) {
		t.Fatalf("prefilled %d runes: %q", len([]rune(got)), got)
	}
	key(m, "enter")
	if m.mode != modeNormal || fb.count("Rename") != 0 || !strings.Contains(m.status, "unchanged") {
		t.Fatalf("unchanged submit: mode %v calls %d status %q", m.mode, fb.count("Rename"), m.status)
	}
	if fb.tasks[0].Task.Title != legacy {
		t.Fatal("legacy title changed")
	}
	// an edit (here: deleting the last character) saves the edited text
	key(m, "t")
	key(m, "backspace")
	key(m, "enter")
	c := fb.last("Rename")
	if c == nil {
		t.Fatal("edited title not saved")
	}
	if got, _ := c.args[1].(string); len([]rune(got)) != model.MaxTitleLen-1 || !strings.HasPrefix(legacy, got) {
		t.Fatalf("edited rename: %+v", c)
	}
	// the new-task form's title input has the same cap
	if f := newTaskForm(nil); f.inputs[fieldTitle].CharLimit != model.MaxTitleLen {
		t.Fatalf("form title CharLimit = %d", f.inputs[fieldTitle].CharLimit)
	}
}

// An `a` run whose restart is refused while things run opens the restart
// dialog: it checks again on each tick and adds once nothing runs.
func TestAddRestartWaits(t *testing.T) {
	running := []string{"session claude-1: Claude is working", "session claude-1 runs npm run dev"}
	fb := &fakeBackend{tasks: sampleTasks(), repos: []string{"api", "docs", "lib", "web"}, addRestart: 1,
		addBusy: func() []string { return running }}
	m, sched := newTest(t, fb) // beta selected
	key(m, "a")
	key(m, " ") // lib rw
	key(m, "enter")
	if m.mode != modeRestart || m.restart == nil {
		t.Fatalf("no restart dialog: mode %d status %q", m.mode, m.status)
	}
	v := plainView(m)
	for _, want := range []string{"Restart needed", "Cannot add lib(rw) to beta yet", "• session claude-1: Claude is working",
		"• session claude-1 runs npm run dev", "Waiting", "[ ] Force restart (ends what runs)", "enter force restart"} {
		if !strings.Contains(v, want) {
			t.Fatalf("dialog lacks %q:\n%s", want, v)
		}
	}
	if _, busy := m.busy[2]; busy {
		t.Fatal("busy while waiting between checks")
	}
	tick := func() {
		t.Helper()
		last := lastOf[restartTickMsg](t, *sched)
		*sched = nil
		_, cmd := m.Update(last)
		drain(m, cmd)
	}
	running = running[:1]
	tick()
	if m.mode != modeRestart || strings.Contains(plainView(m), "npm run dev") {
		t.Fatalf("check did not refresh the list: mode %d\n%s", m.mode, plainView(m))
	}
	// keys other than space/enter/esc do nothing; enter unticked hints
	key(m, "q")
	key(m, "enter")
	if m.mode != modeRestart || !strings.Contains(plainView(m), "Tick the box with space") {
		t.Fatalf("enter unticked:\n%s", plainView(m))
	}
	running = nil
	tick()
	if m.mode != modeNormal || m.restart != nil {
		t.Fatalf("dialog still open once idle: mode %d", m.mode)
	}
	if m.statusErr || m.status != "added lib(rw) to beta; restarted 1 session(s)" {
		t.Fatalf("status %q", m.status)
	}
	// checks only read: AddRepos ran first and once nothing ran
	if n, c := fb.count("AddRepos"), fb.count("AddCheck"); n != 2 || c != 2 {
		t.Fatalf("AddRepos calls: %d, AddCheck calls: %d", n, c)
	}
	// a stale tick does nothing
	_, cmd := m.Update(restartTickMsg{id: 2, seq: 1})
	drain(m, cmd)
	if fb.count("AddCheck") != 2 {
		t.Fatal("stale tick ran a check")
	}
}

// Ticking the box and enter forces the restart; esc gives up with nothing
// changed.
func TestAddRestartForceAndCancel(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks(), repos: []string{"api", "docs", "lib", "web"}, addRestart: 2,
		addBusy: func() []string { return []string{"process 42: bash"} }}
	m, sched := newTest(t, fb)
	key(m, "a")
	key(m, " ")
	key(m, "enter")
	if m.mode != modeRestart {
		t.Fatalf("mode %d", m.mode)
	}
	key(m, "esc")
	if m.mode != modeNormal || m.restart != nil || !strings.Contains(m.status, "cancelled; nothing changed") {
		t.Fatalf("esc: mode %d status %q", m.mode, m.status)
	}
	for _, x := range *sched {
		if tk, ok := x.(restartTickMsg); ok {
			_, cmd := m.Update(tk)
			drain(m, cmd)
		}
	}
	if n := fb.count("AddRepos"); n != 1 {
		t.Fatalf("a tick after esc ran a check: %d calls", n)
	}

	key(m, "a")
	key(m, " ")
	key(m, "enter")
	key(m, " ")
	if !strings.Contains(plainView(m), "[x] Force restart") {
		t.Fatalf("box not ticked:\n%s", plainView(m))
	}
	cmd := press(m, "enter")
	if m.mode != modeRestart || !strings.Contains(plainView(m), "Restarting the sessions") {
		t.Fatalf("forced restart not shown:\n%s", plainView(m))
	}
	key(m, "esc") // ignored while the restart runs
	if m.mode != modeRestart {
		t.Fatal("esc closed the dialog during the restart")
	}
	drain(m, cmd)
	if m.mode != modeNormal || m.status != "added lib(rw) to beta; restarted 2 session(s)" {
		t.Fatalf("after force: mode %d status %q", m.mode, m.status)
	}
	last := fb.calls[len(fb.calls)-1]
	for i := len(fb.calls) - 1; i >= 0; i-- {
		if fb.calls[i].name == "AddRepos" {
			last = fb.calls[i]
			break
		}
	}
	if last.args[2] != true {
		t.Fatalf("last AddRepos not forced: %v", last.args)
	}
}

// S asks first, then restarts the selected task onto a new container
// (app.RestartTask): at once when idle; while things run, in the restart
// dialog, which checks again (app.RestartCheck) and restarts once nothing
// runs, or forces it, or gives up.
func TestTaskRestart(t *testing.T) {
	var running []string
	calls := 0 // RestartTask calls so far
	fb := &fakeBackend{tasks: sampleTasks(), setup: claudeNoToken(), addRestart: 2, addBusy: func() []string { return running }}
	m, sched := newTest(t, fb) // beta selected
	restart := func() {
		t.Helper()
		drain(m, press(m, "S"))
		if m.mode != modeAsk || fb.count("RestartTask") != calls {
			t.Fatalf("S did not ask first: mode %d, %d calls", m.mode, fb.count("RestartTask"))
		}
		drain(m, press(m, "y"))
		calls++
	}
	// Asked, refused: nothing.
	drain(m, press(m, "S"))
	if v := plainView(m); m.mode != modeAsk || !strings.Contains(v, "Restart beta?") || !strings.Contains(v, "What was installed in its container is lost") {
		t.Fatalf("S: mode %d\n%s", m.mode, v)
	}
	key(m, "n")
	if m.mode != modeNormal || fb.count("RestartTask") != 0 || m.status != "restart of beta cancelled; nothing changed" {
		t.Fatalf("n: mode %d, %d calls, status %q", m.mode, fb.count("RestartTask"), m.status)
	}

	restart()
	if m.mode != modeNormal || m.statusErr || m.status != "restarted beta: resumed 2 session(s) in a new container" {
		t.Fatalf("idle: mode %d status %q", m.mode, m.status)
	}
	if c := fb.last("RestartTask"); c == nil || c.args[0] != "beta" || c.args[1] != false {
		t.Fatalf("RestartTask call %+v", c)
	}

	running = []string{"session claude-1: Claude is working"}
	restart()
	if m.mode != modeRestart || m.restart == nil || !m.restart.plain {
		t.Fatalf("no restart dialog: mode %d status %q", m.mode, m.status)
	}
	v := plainView(m)
	for _, want := range []string{"Restart task", "Cannot restart beta yet", "• session claude-1: Claude is working",
		"Waiting: restarted as soon as nothing runs", "[ ] Force restart (ends what runs)"} {
		if !strings.Contains(v, want) {
			t.Fatalf("dialog lacks %q:\n%s", want, v)
		}
	}
	key(m, "esc")
	if m.mode != modeNormal || m.status != "restart of beta cancelled; nothing changed" {
		t.Fatalf("esc: mode %d status %q", m.mode, m.status)
	}

	// Waits, then restarts once idle.
	*sched = nil
	restart()
	tick := lastOf[restartTickMsg](t, *sched)
	running = nil
	_, cmd := m.Update(tick)
	drain(m, cmd)
	calls++ // the dialog's
	if m.mode != modeNormal || !strings.HasPrefix(m.status, "restarted beta: resumed 2") || fb.count("RestartCheck") != 1 {
		t.Fatalf("once idle: mode %d status %q, %d checks", m.mode, m.status, fb.count("RestartCheck"))
	}

	// Forced.
	running = []string{"process 42: bash"}
	restart()
	key(m, " ")
	drain(m, press(m, "enter"))
	if c := fb.last("RestartTask"); m.mode != modeNormal || c.args[1] != true || !strings.HasPrefix(m.status, "restarted beta") {
		t.Fatalf("forced: mode %d status %q, last call %+v", m.mode, m.status, c)
	}
}

// S's help line is not shown with the sandbox off: there is no container.
func TestTaskRestartHelpSandboxOff(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks(), setup: &app.SetupStatus{Done: true}}
	m, _ := newTest(t, fb)
	key(m, "?")
	if v := plainView(m); strings.Contains(v, "restart onto a new container") {
		t.Errorf("S shown with the sandbox off:\n%s", v)
	}
	key(m, "x")
	key(m, "S")
	if m.mode != modeNormal || !strings.Contains(m.status, "the sandbox is off") {
		t.Errorf("S with the sandbox off: mode %v status %q", m.mode, m.status)
	}
	m.setup = claudeNoToken()
	key(m, "?")
	if v := plainView(m); !strings.Contains(v, "restart onto a new container") {
		t.Errorf("S not shown with the sandbox on:\n%s", v)
	}
}

// The restart dialog fits a short terminal: the list gives way, the box
// stays.
func TestRestartDialogShort(t *testing.T) {
	r := &restartState{slug: "beta", repos: []app.RepoArg{{Name: "lib", Mode: model.ModeRW}}}
	for i := 0; i < 20; i++ {
		r.running = append(r.running, fmt.Sprintf("process %d: sleep 100", i))
	}
	lines := r.lines(60, 12, "⠋")
	got := ansi.Strip(strings.Join(lines, "\n"))
	if len(lines) > 12 || !strings.Contains(got, "Force restart") || !strings.Contains(got, "more") ||
		!strings.Contains(got, "process 0: sleep 100") {
		t.Fatalf("%d lines:\n%s", len(lines), got)
	}
}

// Esc while a check is in flight gives up for good: the check only reads,
// and its result (even "nothing runs") adds nothing. A check that finds
// the task idle runs AddRepos, which may find something started meanwhile:
// the dialog waits again, keys held while AddRepos ran.
func TestAddRestartCheckInFlight(t *testing.T) {
	running := []string{"process 42: bash"}
	fb := &fakeBackend{tasks: sampleTasks(), repos: []string{"api", "docs", "lib", "web"},
		addBusy: func() []string { return running }}
	m, sched := newTest(t, fb)
	lastTick := func() tea.Msg {
		t.Helper()
		last := lastOf[restartTickMsg](t, *sched)
		*sched = nil
		return last
	}
	key(m, "a")
	key(m, " ")
	key(m, "enter")
	_, check := m.Update(lastTick()) // the check starts
	running = nil
	key(m, "esc")
	if m.mode != modeNormal || m.restart != nil {
		t.Fatalf("esc: mode %d", m.mode)
	}
	drain(m, check) // finds nothing running: too late, nothing happens
	if n := fb.count("AddRepos"); n != 1 || !strings.Contains(m.status, "cancelled; nothing changed") {
		t.Fatalf("a check after esc added: %d AddRepos calls, status %q", n, m.status)
	}

	// Again; this time the check finds the task idle, but AddRepos does not.
	running = []string{"process 42: bash"}
	key(m, "a")
	key(m, " ")
	key(m, "enter")
	_, check = m.Update(lastTick())
	running = nil
	add := check().(restartCheckMsg)
	_, addCmd := m.Update(add)
	if m.restart == nil || !m.restart.adding || !strings.Contains(plainView(m), "Restarting the sessions") {
		t.Fatalf("idle check did not add:\n%s", plainView(m))
	}
	key(m, "esc") // held while AddRepos runs
	if m.mode != modeRestart {
		t.Fatal("esc closed the dialog while AddRepos ran")
	}
	running = []string{"session claude-1: Claude is working"}
	drain(m, addCmd)
	if m.mode != modeRestart || m.restart.adding || !strings.Contains(plainView(m), "Claude is working") {
		t.Fatalf("refused AddRepos did not wait again: mode %d\n%s", m.mode, plainView(m))
	}
	key(m, "esc")
	if m.mode != modeNormal {
		t.Fatal("esc did not close the dialog after the refused add")
	}
}

// TestExecDoneAndRecovered: the status line after a command run on the
// terminal (its last stderr line on failure, "attached" after an open),
// and after a recovery pass (an error shown once; stopped sessions
// counted and the list reloaded). D runs atl diff on the selected task; a
// status key for the status the task has does nothing.
func TestExecDoneAndRecovered(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks()}
	m, _ := newTest(t, fb)
	var diffed []string
	m.diffCmd = func(slug string) *exec.Cmd { diffed = append(diffed, slug); return exec.Command("true") }
	if press(m, "D") == nil || !slices.Equal(diffed, []string{"beta"}) {
		t.Fatalf("D: diffed %q", diffed)
	}
	key(m, "1") // beta is backlog already
	if fb.count("PlanStatus") != 0 {
		t.Fatal("status key for the same status called PlanStatus")
	}

	lists := fb.count("List")
	drain(m, func() tea.Msg {
		return execDoneMsg{op: "diff", slug: "beta", stderr: bytes.NewBufferString("warning: x\nfatal: boom\n\n"), err: errors.New("exit status 128")}
	})
	if m.status != "diff beta: fatal: boom" || !m.statusErr {
		t.Fatalf("failed exec: %q %v", m.status, m.statusErr)
	}
	if fb.count("List") == lists {
		t.Fatal("no reload after an exec")
	}
	drain(m, func() tea.Msg {
		return execDoneMsg{op: "assistant", stderr: &bytes.Buffer{}, err: errors.New("exit status 1")}
	})
	if m.status != "assistant: exit status 1" || !m.statusErr {
		t.Fatalf("failed exec without stderr: %q", m.status)
	}
	drain(m, func() tea.Msg { return execDoneMsg{op: "open", slug: "beta", stderr: &bytes.Buffer{}} })
	if m.status != "attached beta" || m.statusErr {
		t.Fatalf("open: %q %v", m.status, m.statusErr)
	}

	drain(m, func() tea.Msg { return recoverMsg{err: errors.New("tmux: no server")} })
	if !strings.Contains(m.status, "tmux: no server") || !m.statusErr {
		t.Fatalf("recover error: %q", m.status)
	}
	m.setStatus("")
	drain(m, func() tea.Msg { return recoverMsg{err: errors.New("tmux: no server")} })
	if m.status != "" {
		t.Fatalf("the same recover error shown again: %q", m.status)
	}
	lists = fb.count("List")
	drain(m, func() tea.Msg { return recoverMsg{n: 2} })
	if !strings.Contains(m.status, "2 session(s) marked stopped") || fb.count("List") == lists {
		t.Fatalf("recovered 2: %q, reloaded %v", m.status, fb.count("List") != lists)
	}
	drain(m, func() tea.Msg { return recoverMsg{err: errors.New("tmux: no server")} })
	if !strings.Contains(m.status, "tmux: no server") {
		t.Fatalf("a recover error after a success not shown: %q", m.status)
	}
}

// A new session with several ready harnesses opens the harness picker,
// the default preselected; enter retries the same action with the
// highlighted harness, esc cancels it. It has no w: the picker never saves
// a default.
func TestHarnessPicker(t *testing.T) {
	ce := &harness.ChoiceError{Available: []harness.Name{harness.Claude, harness.Antigravity}, Default: harness.Antigravity}
	fb := &fakeBackend{tasks: sampleTasks(), openErr: ce, sessErr: ce}
	m, _ := newTest(t, fb)
	selectTask(t, m, "gamma")

	// enter: OpenOrChoose asks; the picker lists the harnesses, the
	// cursor on the default.
	if next := runOpen(t, m, press(m, "enter")); next != nil || m.mode != modeHarness || m.harnPick == nil {
		t.Fatalf("enter: mode %v picker %+v status %q", m.mode, m.harnPick, m.status)
	}
	v := plainView(m)
	for _, s := range []string{"Agent harness for gamma", "Claude Code (claude)", "Antigravity (agy)  default", "enter start", "esc cancel"} {
		if !strings.Contains(v, s) {
			t.Errorf("picker lacks %q:\n%s", s, v)
		}
	}
	if m.harnPick.picked() != harness.Antigravity {
		t.Errorf("preselected %q, want the default", m.harnPick.picked())
	}
	if strings.Contains(v, "workspace's harness") || strings.Contains(v, "w start") {
		t.Errorf("remember offered:\n%s", v)
	}
	key(m, "w") // no such key: nothing happens
	if m.mode != modeHarness || fb.count("OpenOrChoose") != 1 {
		t.Fatalf("w: mode %v", m.mode)
	}
	key(m, "esc")
	if m.mode != modeNormal || m.harnPick != nil || !strings.Contains(m.status, "cancelled") || fb.count("OpenOrChoose") != 1 {
		t.Fatalf("esc: mode %v status %q calls %+v", m.mode, m.status, fb.calls)
	}

	// enter takes the default: OpenOrChoose again with it, and attaches.
	runOpen(t, m, press(m, "enter"))
	cmd := press(m, "enter")
	if m.mode != modeNormal || m.busy[3] == "" {
		t.Fatalf("after pick: mode %v busy %v", m.mode, m.busy)
	}
	if next := runOpen(t, m, cmd); !isExec(next) {
		t.Fatalf("retry did not attach: status %q", m.status)
	}
	if c := fb.last("OpenOrChoose"); c == nil || c.args[0] != "gamma" || c.args[1] != "antigravity" {
		t.Fatalf("OpenOrChoose %+v", c)
	}

	// s: NewSession asks; up, enter starts Claude Code.
	key(m, "s")
	if m.mode != modeHarness || m.harnPick.action != harnessSession {
		t.Fatalf("s: mode %v status %q", m.mode, m.status)
	}
	key(m, "up")
	key(m, "enter")
	if c := fb.last("NewSession"); c == nil || c.args[1] != "claude" || !strings.Contains(m.status, "started claude-1 in gamma") {
		t.Fatalf("NewSession %+v, status %q", c, m.status)
	}

	// Outside normal mode the status line says how to choose instead.
	m.setStatus("")
	m.mode = modeFilter
	drain(m, func() tea.Msg { return opMsg{id: 3, slug: "gamma", op: "session", err: ce} })
	if m.mode != modeFilter || m.harnPick != nil || !strings.Contains(m.status, "several agent harnesses are ready (claude, antigravity)") ||
		!strings.Contains(m.status, "press s again to pick one") || strings.Contains(m.status, "\n") || !m.statusErr {
		t.Fatalf("busy elsewhere: mode %v status %q", m.mode, m.status)
	}
}

// Harnesses that are not ready are shown greyed out after the ready ones,
// with why and the key of the Harnesses screen; the cursor never reaches
// them. Without a default the first ready one is preselected.
func TestHarnessPickerUnready(t *testing.T) {
	p := newHarnessPicker(3, "gamma", harnessSession, &harness.ChoiceError{Available: []harness.Name{harness.Claude, harness.Antigravity},
		Unready: []harness.Unready{{Name: "codex", Why: harness.WhyNotLoggedIn}}})
	if p.picked() != harness.Claude {
		t.Errorf("no default: preselected %q", p.picked())
	}
	for _, k := range []string{"down", "down", "down", "end"} {
		p.update(keyMsg(k))
	}
	if p.picked() != harness.Antigravity {
		t.Errorf("cursor past the ready rows: %q", p.picked())
	}
	got := ansi.Strip(strings.Join(p.dialog(80, 20).lines, "\n"))
	for _, s := range []string{"codex  not logged in", "not ready: H (the Harnesses screen) sets them up"} {
		if !strings.Contains(got, s) {
			t.Errorf("picker lacks %q:\n%s", s, got)
		}
	}
	if strings.Index(got, "codex") < strings.Index(got, "Antigravity") {
		t.Errorf("not ready before ready:\n%s", got)
	}
	// The default not ready: a picker even for one ready harness, saying
	// so, the default marked among those not ready.
	p = newHarnessPicker(3, "gamma", harnessSession, &harness.ChoiceError{Available: []harness.Name{harness.Claude},
		Unready: []harness.Unready{{Name: harness.Antigravity, Why: harness.WhyNotLoggedIn}}, Unavailable: harness.Antigravity})
	got = ansi.Strip(strings.Join(p.dialog(80, 20).lines, "\n"))
	for _, s := range []string{"The default, Antigravity, is not ready.", "Antigravity (agy)  not logged in  default", "Claude Code (claude)"} {
		if !strings.Contains(got, s) {
			t.Errorf("picker, default not ready, lacks %q:\n%s", s, got)
		}
	}
	if p.picked() != harness.Claude {
		t.Errorf("default not ready: picked %q", p.picked())
	}
	err := harnessChoiceErr(&harness.ChoiceError{Available: []harness.Name{harness.Claude}, Unavailable: harness.Antigravity}, harnessSession)
	if !strings.Contains(err.Error(), "the default agent harness antigravity is not ready: press s again") {
		t.Errorf("status, default not ready: %v", err)
	}
}

// One ready harness: the backend starts the session, no picker. None
// ready, or the one asked for not ready: the error points to the
// Harnesses screen.
func TestHarnessNoPicker(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks()}
	m, _ := newTest(t, fb)
	selectTask(t, m, "gamma")
	key(m, "s")
	if m.mode != modeNormal || m.harnPick != nil || !strings.Contains(m.status, "started claude-1 in gamma") {
		t.Fatalf("one ready: mode %v status %q", m.mode, m.status)
	}
	for _, err := range []error{harness.ErrNone, fmt.Errorf("x: %w: y", harness.ErrNotLoggedIn), fmt.Errorf("x: %w: y", harness.ErrNotAvailable)} {
		fb.sessErr = err
		key(m, "s")
		if m.mode != modeNormal || !m.statusErr || !strings.HasSuffix(m.status, "(H: the Harnesses screen)") {
			t.Errorf("%v: mode %v status %q", err, m.mode, m.status)
		}
	}
	fb.sessErr = nil
	fb.openErr = harness.ErrNone
	runOpen(t, m, press(m, "enter"))
	if !strings.HasPrefix(m.status, "open: no agent harness found") || !strings.HasSuffix(m.status, "(H: the Harnesses screen)") {
		t.Errorf("enter, none: %q", m.status)
	}
}

// The session picker's "New session" asks too, and retries OpenNew.
func TestHarnessPickerNewSession(t *testing.T) {
	ce := &harness.ChoiceError{Available: []harness.Name{harness.Claude, harness.Antigravity}}
	fb := &fakeBackend{tasks: sampleTasks(), newErr: ce, sessErr: ce, choices: map[string][]app.SessionChoice{"gamma": {
		choice(7, model.StateWaiting, true, "Fix the login redirect", "", 2*time.Minute),
	}}}
	m, _ := newTest(t, fb)
	selectTask(t, m, "gamma")

	runOpen(t, m, press(m, "enter"))
	key(m, "home") // "New session"
	if next := runOpen(t, m, press(m, "enter")); next != nil || m.mode != modeHarness || m.harnPick.action != harnessOpenNew {
		t.Fatalf("New session: mode %v status %q", m.mode, m.status)
	}
	key(m, "down")
	cmd := press(m, "enter")
	if next := runOpen(t, m, cmd); !isExec(next) {
		t.Fatalf("retry did not attach: status %q", m.status)
	}
	if c := fb.last("OpenNew"); c == nil || c.args[1] != "antigravity" {
		t.Fatalf("OpenNew %+v", c)
	}
}

// The details pane names a session's harness when it is not Claude Code.
func TestSessionLinesHarness(t *testing.T) {
	m, _ := newTest(t, &fakeBackend{tasks: sampleTasks()})
	lines := m.sessionLines([]model.Session{
		{ID: 1, Name: "agy-1", State: model.StateIdle, Harness: "antigravity"},
		{ID: 2, Name: "claude-2", State: model.StateIdle, Harness: "claude"},
		{ID: 3, State: model.StateEnded, Harness: "antigravity"},
	}, 80)
	got := ansi.Strip(strings.Join(lines, "\n"))
	if !strings.Contains(ansi.Strip(lines[0]), "antigravity") || strings.Contains(ansi.Strip(lines[1]), "antigravity") ||
		!strings.Contains(ansi.Strip(lines[2]), "agy-3") {
		t.Fatalf("session lines:\n%s", got)
	}
}

// On a short screen the harness picker drops its intro, then its key
// hints (the last first), never the harness rows; with no room even for
// them it shows the rows around the cursor.
func TestHarnessPickerShort(t *testing.T) {
	p := &harnessPicker{slug: "gamma", names: []harness.Name{harness.Claude, harness.Antigravity}}
	text := func(h int) string {
		d := p.dialog(80, h)
		if len(d.lines) > max(h, 3) {
			t.Errorf("h %d: %d lines", h, len(d.lines))
		}
		return ansi.Strip(strings.Join(d.lines, "\n"))
	}
	for h, want := range map[int][]string{
		20: {"Which agent harness", "Claude Code (claude)", "Antigravity (agy)", "enter start", "esc cancel"},
		5:  {"Claude Code (claude)", "Antigravity (agy)", "enter start"},
		4:  {"Claude Code (claude)", "Antigravity (agy)"},
	} {
		got := text(h)
		for _, s := range want {
			if !strings.Contains(got, s) {
				t.Errorf("h %d lacks %q:\n%s", h, s, got)
			}
		}
		if h < 20 && strings.Contains(got, "Which agent harness") {
			t.Errorf("h %d kept the intro:\n%s", h, got)
		}
	}
	p.cursor = 1
	if got := text(3); !strings.Contains(got, "Antigravity (agy)") || strings.Contains(got, "Claude Code") {
		t.Errorf("h 3, cursor on the second row:\n%s", got)
	}
}

func (f *fakeBackend) SetupStatus(ctx context.Context) (app.SetupStatus, error) {
	f.setupCalls++
	if f.setup == nil {
		return app.SetupStatus{Done: true}, nil
	}
	s := *f.setup
	s.Items = slices.Clone(s.Items)
	return s, nil
}

func (f *fakeBackend) HarnessReport(ctx context.Context, versions bool) (app.HarnessReport, error) {
	f.rec("HarnessReport", versions)
	if f.harnessErr != nil || f.harnesses == nil {
		return app.HarnessReport{}, f.harnessErr
	}
	r := *f.harnesses
	r.Harnesses = slices.Clone(r.Harnesses)
	if !versions {
		for i := range r.Harnesses {
			r.Harnesses[i].Version = ""
		}
	}
	return r, nil
}

func (f *fakeBackend) CheckManagedImage() error {
	f.rec("CheckManagedImage")
	return f.managedErr
}

func (f *fakeBackend) HarnessSettings(n harness.Name) (harness.Settings, error) {
	f.rec("HarnessSettings", n)
	return f.settings[n], nil
}

func (f *fakeBackend) SetHarnessSettings(ctx context.Context, n harness.Name, s harness.Settings) error {
	f.rec("SetHarnessSettings", n, s)
	if f.settingsErr != nil {
		return f.settingsErr
	}
	if f.settings == nil {
		f.settings = map[harness.Name]harness.Settings{}
	}
	f.settings[n] = s
	return nil
}

// TestRefreshErrorsShownOnce: a list or detail read error that persists is
// shown once, not again on every list tick over what the user was told
// since; a different error, or the same one after a success, is shown.
func TestRefreshErrorsShownOnce(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks()}
	m, sched := newTest(t, fb)
	// run the selection's debounced detail read, so ticks read it again
	for _, msg := range *sched {
		if msg, ok := msg.(selTickMsg); ok {
			drain(m, func() tea.Msg { return msg })
		}
	}
	if m.selPending || m.detail == nil {
		t.Fatalf("detail not loaded: pending %v", m.selPending)
	}
	clock := m.now()
	tick := func() {
		t.Helper()
		// past detailEvery, so every tick reads the detail again
		clock = clock.Add(detailEvery + time.Second)
		m.now = func() time.Time { return clock }
		_, cmd := m.Update(listTickMsg{})
		drain(m, cmd)
	}
	wantStatus := func(what, s string, isErr bool) {
		t.Helper()
		if m.status != s || m.statusErr != isErr {
			t.Fatalf("%s: status %q (err %v), want %q (err %v)", what, m.status, m.statusErr, s, isErr)
		}
	}

	// detail
	fb.getErr = errors.New("database is locked")
	tick()
	wantStatus("detail error", "detail: database is locked", true)
	m.setOK("task beta renamed")
	peeks := fb.count("Peek")
	tick()
	if fb.count("Peek") != peeks+1 {
		t.Fatalf("detail not read again: %d → %d", peeks, fb.count("Peek"))
	}
	wantStatus("same detail error", "task beta renamed", false)
	fb.getErr = errors.New("disk I/O error")
	tick()
	wantStatus("other detail error", "detail: disk I/O error", true)
	fb.getErr = nil
	tick()
	m.setOK("")
	fb.getErr = errors.New("disk I/O error")
	tick()
	wantStatus("detail error after success", "detail: disk I/O error", true)
	fb.getErr = nil
	tick()
	m.setOK("")

	// list
	fb.listErr = errors.New("database is locked")
	tick()
	wantStatus("list error", "list: database is locked", true)
	m.setOK("task beta renamed")
	lists := fb.count("List")
	tick()
	if fb.count("List") != lists+1 {
		t.Fatalf("list not read again: %d → %d", lists, fb.count("List"))
	}
	wantStatus("same list error", "task beta renamed", false)
	fb.listErr = errors.New("disk I/O error")
	tick()
	wantStatus("other list error", "list: disk I/O error", true)
	fb.listErr = nil
	tick()
	m.setOK("")
	fb.listErr = errors.New("disk I/O error")
	tick()
	wantStatus("list error after success", "list: disk I/O error", true)
}

// TestLockPassAtStart: the TUI runs the worktree lock pass at start and
// shows what it finds wrong.
func TestLockPassAtStart(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks(), lockErr: errors.New("task beta, repo api: lost; repair it with `atl repair beta`")}
	m, _ := newTest(t, fb)
	if m.status != fb.lockErr.Error() || !m.statusErr {
		t.Fatalf("status %q, err %v", m.status, m.statusErr)
	}
}

// TestLateConfirm: a dialog that opens after another key was pressed takes
// two enters, the first may be meant for the list; one that opens as the
// answer to its key takes one, an enter pressed too early changes nothing.
func TestLateConfirm(t *testing.T) {
	for _, tc := range []struct {
		between string
		enters  int
	}{{"", 1}, {"enter", 1}, {"j", 2}} {
		fb := &fakeBackend{tasks: sampleTasks()}
		m, _ := newTest(t, fb)
		selectTask(t, m, "alpha")
		plan := press(m, "d")
		if tc.between != "" {
			key(m, tc.between)
		}
		m.Update(plan())
		for i := 1; i <= tc.enters; i++ {
			if m.mode != modeConfirm || fb.count("ChangeStatus") != 0 {
				t.Fatalf("%q: confirmed before enter %d", tc.between, i)
			}
			key(m, "enter")
			if i < tc.enters && !strings.Contains(plainView(m), "press enter again to confirm") {
				t.Fatalf("%q: no hint:\n%s", tc.between, plainView(m))
			}
		}
		if fb.count("ChangeStatus") != 1 || m.mode != modeNormal {
			t.Fatalf("%q: not confirmed: mode %v", tc.between, m.mode)
		}
	}
	// A late dialog with a box to tick: the first enter asks for the tick, which
	// confirms nothing, so ticked it takes one more.
	fb := &fakeBackend{tasks: sampleTasks(), losses: []app.RepoLoss{{Repo: "api", Uncommitted: 1}}}
	m, _ := newTest(t, fb)
	selectTask(t, m, "alpha")
	plan := press(m, "d")
	key(m, "j")
	m.Update(plan())
	key(m, "enter")
	if v := plainView(m); !strings.Contains(v, "Tick the box with space") || strings.Contains(v, "press enter again") {
		t.Fatalf("late, unticked:\n%s", v)
	}
	key(m, "space")
	key(m, "enter")
	if fb.count("ChangeStatus") != 1 {
		t.Fatal("late, ticked: not confirmed")
	}
}

// TestSessionLinesOrder: the waiting session comes first, then the live
// and stopped ones, then the last ended ones and how many more ended.
func TestSessionLinesOrder(t *testing.T) {
	m, _ := newTest(t, &fakeBackend{tasks: sampleTasks()})
	var ss []model.Session
	for i, st := range []model.SessionState{model.StateEnded, model.StateEnded, model.StateStopped, model.StateEnded,
		model.StateEnded, model.StateEnded, model.StateIdle, model.StateWaiting} {
		ss = append(ss, model.Session{ID: int64(i + 1), Name: fmt.Sprintf("claude-%d", i+1), State: st})
	}
	var got []string
	for _, l := range m.sessionLines(ss, 80) {
		got = append(got, strings.Fields(ansi.Strip(l))[1])
	}
	if want := []string{"claude-8", "claude-7", "claude-3", "claude-6", "claude-5", "claude-4", "2"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("order %q, want %q", got, want)
	}
	if ss[0].Name != "claude-1" {
		t.Fatal("the task's sessions were reordered")
	}
}

// TestFailedFormRetry: a failed create keeps its form for the next n; esc
// there discards it.
func TestFailedFormRetry(t *testing.T) {
	m, _ := newTest(t, &fakeBackend{tasks: sampleTasks()})
	key(m, "n")
	typeText(m, "old")
	m.creating, m.lastForm, m.form, m.mode = true, m.form, nil, modeNormal // submitted
	m.Update(newTaskMsg{err: errors.New("boom")})
	for _, want := range []string{"old", ""} {
		key(m, "n")
		if got := m.form.inputs[fieldTitle].Value(); got != want {
			t.Fatalf("n: title %q, want %q", got, want)
		}
		key(m, "esc")
	}
}
