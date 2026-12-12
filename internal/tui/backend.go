// Package tui implements atelier's terminal UI (`atl` with no arguments)
// with Bubble Tea. It talks to the service layer only through Backend.
package tui

import (
	"context"
	"io"
	"os/exec"

	"github.com/andreujuanc/atelier/internal/app"
	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/learn"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/project"
	"github.com/andreujuanc/atelier/internal/resource"
	"github.com/andreujuanc/atelier/internal/store"
)

// Backend is everything the UI needs from the service layer.
type Backend interface {
	List(ctx context.Context) ([]app.TaskView, error)
	Get(ctx context.Context, ref string) (*app.TaskView, error)
	// Peek is Get without the repo checks (app.Peek): the store only, no
	// git; RepoStatus has no Dirty or Err.
	Peek(ctx context.Context, ref string) (*app.TaskView, error)
	NewTask(ctx context.Context, o app.NewTaskOpts) (*model.Task, error)
	// OpenOrChoose returns either the command that attaches to the task
	// (a new session was started: nothing to choose from) or the sessions
	// to choose from (live first, then resumable past ones).
	OpenOrChoose(ctx context.Context, ref, harness string) (*exec.Cmd, []app.SessionChoice, error)
	// OpenSession attaches to a live session or resumes a past one, with
	// its window selected; OpenNew starts a new session and attaches.
	// harness, for a new session, is the explicit agent harness choice
	// ("": none); when one is needed the error is a *harness.ChoiceError.
	OpenSession(ctx context.Context, ref string, sessionID int64) (*exec.Cmd, error)
	OpenNew(ctx context.Context, ref, harness string) (*exec.Cmd, error)
	NewSession(ctx context.Context, ref, harness string) (*model.Session, error)
	Resume(ctx context.Context, ref string) (int, error)
	// PlanStatus finds what moving the task to a status does
	// (app.PlanStatus); it changes nothing. ChangeStatus carries the plan
	// out (app.ChangeStatus), telling its steps and warnings to out
	// (app.WithOut).
	PlanStatus(ctx context.Context, ref string, to model.Status) (*app.StatusPlan, error)
	ChangeStatus(ctx context.Context, p *app.StatusPlan, force bool, out io.Writer) error
	PR(ctx context.Context, ref string) ([]app.PRResult, error)
	Recover(ctx context.Context) (int, error)
	// LockWorktrees locks the open tasks' worktrees that are not, and
	// returns what is wrong with them (app.LockWorktrees).
	LockWorktrees(ctx context.Context) error
	// DirtyTasks maps open task ids to true when any of their rw worktrees
	// has uncommitted changes.
	DirtyTasks(ctx context.Context) (map[int64]bool, error)
	ProjectNames() ([]string, error)
	// ProjectRepos returns project name's repos with their default modes.
	ProjectRepos(name string) ([]app.RepoArg, error)
	AvailableRepos(ctx context.Context) ([]string, error)
	// AddRepos adds repos to the task, restarting its sessions if they would
	// not see them (app.AddRepos); *app.BusyError while things run there.
	AddRepos(ctx context.Context, ref string, repos []app.RepoArg, o app.AddOpts) (*app.AddResult, error)
	// AddCheck is what AddRepos without force would find running there
	// (app.AddCheck); it changes nothing.
	AddCheck(ctx context.Context, ref string, repos []app.RepoArg) ([]string, error)
	// PlanRemove finds what removing repos from the task does
	// (app.PlanRemove); it changes nothing. RemoveRepos carries the plan
	// out, restarting the task's sessions if they would go on seeing the
	// repos (app.RemoveRepos); *app.BusyError while things run there.
	PlanRemove(ctx context.Context, ref string, names []string, adding int) (*app.RemovePlan, error)
	RemoveRepos(ctx context.Context, p *app.RemovePlan, o app.RemoveOpts) (*app.RemoveResult, error)
	// RemoveCheck is what RemoveRepos without ForceRestart would find
	// running there (app.RemoveCheck); it changes nothing.
	RemoveCheck(ctx context.Context, ref string, names []string) ([]string, error)
	// RestartTask restarts the task onto a new container, resuming its
	// sessions (app.RestartTask); *app.BusyError while things run there.
	RestartTask(ctx context.Context, ref string, force bool) (app.RestartResult, error)
	// RestartCheck is what RestartTask without force would find running
	// there (app.RestartCheck); it changes nothing.
	RestartCheck(ctx context.Context, ref string) ([]string, error)
	// GetNotes returns the task's notes text.
	GetNotes(ctx context.Context, ref string) (string, error)
	// SetNotes replaces the task's notes with text if they are still base
	// (compare-and-set), returning the text as stored; else the error is a
	// *model.NotesConflictError holding the current text.
	SetNotes(ctx context.Context, ref, text, base string) (string, error)
	// Rename changes the task's title only (slug, branch and dirs stay).
	Rename(ctx context.Context, ref, title string) (*model.Task, error)
	TaskDir(slug string) string
	// Assistant ensures the atelier assistant runs (told about task slug,
	// if non-empty) and returns the command that attaches to it and a hint
	// for the user ("" if none), e.g. how to paste the task sentence into
	// an assistant that was already running.
	Assistant(ctx context.Context, slug string) (*exec.Cmd, string, error)

	// Learnings returns every learning scored now (app.Learnings).
	Learnings(ctx context.Context) ([]app.LearningView, error)
	// Learning returns learning id scored now, with its occurrences
	// (oldest first).
	Learning(ctx context.Context, id int64) (app.LearningView, []store.LearningOccurrence, error)
	// ProposedLearnings counts the learnings waiting for review (the top
	// bar's hint).
	ProposedLearnings(ctx context.Context) (int, error)
	// DecideLearning accepts or rejects learning id; EditLearning rewords
	// it (the text checked by learn.CheckLearningText); DeleteLearning
	// forgets it and its occurrences. All refuse with
	// app.ErrLearnRunning while atl learn runs.
	DecideLearning(ctx context.Context, id int64, accept bool) error
	EditLearning(ctx context.Context, id int64, text string) (string, error)
	DeleteLearning(ctx context.Context, id int64) (int, error)
	// LearnConfig is the workspace's [learn] settings (the models atl
	// learn calls); it only reads what is loaded.
	LearnConfig() learn.Config

	// SetupStatus is what a new user still has to set up before sessions
	// can start (app.SetupStatus); it only reads, with timeouts. Its error
	// is only that the TUI stopped.
	SetupStatus(ctx context.Context) (app.SetupStatus, error)
	// HarnessReport is every harness's status in the workspace, for the
	// Harnesses screen (app.HarnessReport; versions: one probe container
	// per harness installed); it only reads, with timeouts.
	HarnessReport(ctx context.Context, versions bool) (app.HarnessReport, error)
	// CheckManagedImage refuses what only the workspace's own image allows
	// (app.CheckManagedImage: atl harness add, rm); it reads no files.
	CheckManagedImage() error
	// HarnessSettings are harness n's settings in the workspace
	// (app.HarnessSettings); it only reads atelier.toml.
	HarnessSettings(n harness.Name) (harness.Settings, error)
	// SetHarnessSettings replaces them (app.SetHarnessSettings, as atl
	// harness config): refused when atl would not apply them.
	SetHarnessSettings(ctx context.Context, n harness.Name, s harness.Settings) error

	// Resources refreshes part of the workspace's resource inventory, which
	// the App keeps between calls, and returns it with what could not be
	// read (app.Resources). It only reads. The scan chain asks for
	// resource.PartObjects only: the disk is measured on demand, by the
	// monitor view.
	Resources(ctx context.Context, part resource.Part) (resource.Inventory, error)
	// PlanResource finds what op does to objects of the inventory
	// (app.PlanResource), from a scan made now; it changes nothing.
	// ResourceAction carries the plan out (app.ResourceAction): a line
	// per object, and the errors of those that failed.
	PlanResource(ctx context.Context, op app.ResourceOp, objs []resource.Object) (*app.ResourcePlan, error)
	ResourceAction(ctx context.Context, p *app.ResourcePlan) (string, error)
	// PlanPrune finds what a prune does now (app.PlanPrune); it changes
	// nothing. Prune carries the plan out (app.Prune): what it did, with
	// its failures joined in the error.
	PlanPrune(ctx context.Context) (*app.PrunePlan, error)
	Prune(ctx context.Context, p *app.PrunePlan) (*app.PruneResult, error)
	// ResourceLogs and ResourceShell are the docker commands atl res logs
	// and atl res shell run for a container of the inventory
	// (app.ResourceLogs, app.ResourceShell), which the monitor view runs
	// on the terminal; they change nothing.
	ResourceLogs(ctx context.Context, ref string, follow bool, tail int) ([]string, error)
	ResourceShell(ctx context.Context, ref string, root bool) ([]string, error)
	// PlanRelease finds what releasing the task's resources at level does
	// (app.PlanRelease: s suspends, f frees the disk); it changes nothing.
	PlanRelease(ctx context.Context, ref string, level app.ReleaseLevel, o app.ReleaseOpts) (*app.ReleasePlan, error)
	// Release carries out a confirmed release plan (app.Release), telling
	// its steps and warnings to out (app.WithOut), shown in the task's
	// panel as a status change's are.
	Release(ctx context.Context, p *app.ReleasePlan, out io.Writer) error
}

// appBackend adapts *app.App to Backend.
type appBackend struct{ *app.App }

var _ Backend = appBackend{}

// NewBackend returns a Backend backed by a.
func NewBackend(a *app.App) Backend { return appBackend{a} }

func (b appBackend) List(ctx context.Context) ([]app.TaskView, error) { return b.App.List(ctx) }

func (b appBackend) ProjectNames() ([]string, error) { return project.List(b.Paths) }

func (b appBackend) TaskDir(slug string) string { return b.Paths.TaskDir(slug) }

func (b appBackend) ChangeStatus(ctx context.Context, p *app.StatusPlan, force bool, out io.Writer) error {
	return b.App.ChangeStatus(app.WithOut(ctx, out), p, force)
}

func (b appBackend) PlanRelease(ctx context.Context, ref string, level app.ReleaseLevel, o app.ReleaseOpts) (*app.ReleasePlan, error) {
	t, err := b.Store.ResolveTask(ctx, ref)
	if err != nil {
		return nil, err
	}
	return b.App.PlanRelease(ctx, t, level, o)
}

func (b appBackend) Release(ctx context.Context, p *app.ReleasePlan, out io.Writer) error {
	return b.App.Release(app.WithOut(ctx, out), p)
}

func (b appBackend) SetupStatus(ctx context.Context) (app.SetupStatus, error) {
	return b.App.SetupStatus(ctx), nil
}

func (b appBackend) GetNotes(ctx context.Context, ref string) (string, error) {
	_, text, err := b.App.Notes(ctx, ref)
	return text, err
}

func (b appBackend) ProposedLearnings(ctx context.Context) (int, error) {
	return b.Store.CountLearnings(ctx, learn.StatusProposed)
}

func (b appBackend) ProjectRepos(name string) ([]app.RepoArg, error) {
	pr, err := project.Load(b.Paths, name)
	if err != nil {
		return nil, err
	}
	out := make([]app.RepoArg, 0, len(pr.Repos))
	for _, r := range pr.Repos {
		out = append(out, app.RepoArg{Name: r.Name, Mode: r.Mode})
	}
	return out, nil
}
