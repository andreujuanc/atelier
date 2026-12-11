package app

import (
	"context"
	"fmt"

	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/sandbox"
)

// ReleaseLevel is how much of what a task holds a release gives back,
// without changing the task's status (docs/resources.md).
type ReleaseLevel int

const (
	// ReleaseRuntime ends the sessions (resumable), stops the gate and
	// stops the containers, which are kept: CPU and memory. Not built yet.
	ReleaseRuntime ReleaseLevel = iota + 1
	// ReleaseContainers is ReleaseRuntime, then the containers are
	// removed: their disk. Not built yet.
	ReleaseContainers
	// ReleaseDocker is a move to backlog's release: the sessions end
	// (resumable) and the task container is removed at once (endSessions),
	// then everything that carries the task's Docker tag, its run dir and
	// its gate log (removeSandbox).
	ReleaseDocker
)

// check refuses a level that is not built yet, or not a level.
func (l ReleaseLevel) check() error {
	switch l {
	case ReleaseDocker:
		return nil
	case ReleaseRuntime, ReleaseContainers:
		return fmt.Errorf("release level %d is not implemented yet", l)
	}
	return fmt.Errorf("invalid release level %d", l)
}

// ReleaseOpts are the options of a release.
type ReleaseOpts struct {
	// EndTmux kills the task's tmux session, with whatever else runs in
	// it, once the sessions are closed.
	EndTmux bool
}

// ReleasePlan is what releasing a task's resources at Level does, found by
// PlanRelease without changing anything; Release carries it out. Like
// StatusPlan, it is a plan the TUI's confirm dialog and the CLI's
// confirmPlan take.
type ReleasePlan struct {
	Task  model.Task
	Level ReleaseLevel
	Opts  ReleaseOpts
	// Sessions are the live sessions the release ends, resumable, and
	// Running the names of the task's running containers.
	Sessions []model.Session
	Running  []string
	// dockerTag is the task's Docker tag (LabelTask): "" if the task never
	// ran with the sandbox on (onDocker).
	dockerTag string
}

// PlanRelease finds what releasing task t's resources at level does
// (ReleasePlan): its live sessions and, if it may have anything on Docker,
// its running containers. It changes nothing.
func (a *App) PlanRelease(ctx context.Context, t *model.Task, level ReleaseLevel, o ReleaseOpts) (*ReleasePlan, error) {
	if err := level.check(); err != nil {
		return nil, err
	}
	p := &ReleasePlan{Task: *t, Level: level, Opts: o}
	var err error
	if p.Sessions, err = a.liveSessions(ctx, t); err != nil {
		return nil, fmt.Errorf("task %s: find its running sessions: %w", t.Slug, err)
	}
	if a.onDocker(t) {
		p.dockerTag = a.sandboxID(t)
		if p.Running, err = sandbox.Running(ctx, a.docker(), p.dockerTag); err != nil {
			return nil, fmt.Errorf("task %s: list its containers: %w", t.Slug, err)
		}
	}
	return p, nil
}

// Confirm reports whether the user confirms p before Release: when
// something runs in the task, as a move to backlog.
func (p *ReleasePlan) Confirm() bool { return len(p.Sessions) > 0 || len(p.Running) > 0 }

// NeedsForce is false: a release loses no work Release would refuse.
func (p *ReleasePlan) NeedsForce() bool { return false }

// Question is what the user is asked to confirm p.
func (p *ReleasePlan) Question() string {
	return fmt.Sprintf("Remove what %q has on Docker?", p.Task.Title)
}

// Lines say, short, what p ends and removes, a line each: the sessions;
// what carries the task's Docker tag.
func (p *ReleasePlan) Lines() []string {
	var lines []string
	if len(p.Sessions) > 0 {
		lines = append(lines, endLine(p.Sessions, true))
	}
	if p.dockerTag != "" {
		lines = append(lines, "remove its Docker containers, volumes, networks and images")
	}
	return lines
}

// RepoLines are none: a release touches no repo.
func (p *ReleasePlan) RepoLines() []string { return nil }

// Release carries out plan p, which the user has confirmed when
// p.Confirm(), on the task as it is now, under the task's lock and then
// its launch lock (no session starts meanwhile): a task whose status
// changed since the plan is refused, unchanged, as is the assistant (a
// task's resources are the user's to release). It refuses to run in a
// task container. The task's status stays as it is. An error of the
// release itself names the task.
func (a *App) Release(ctx context.Context, p *ReleasePlan) error {
	if a.ForAssistant {
		return fmt.Errorf("task %s: the assistant releases no task's resources; ask the user to", p.Task.Slug)
	}
	if err := outsideSandbox("release a task's resources"); err != nil {
		return err
	}
	unlock, err := a.lockTask(ctx, p.Task.ID)
	if err != nil {
		return err
	}
	defer unlock()
	unlockLaunches, err := a.lockLaunches(ctx, p.Task.ID)
	if err != nil {
		return err
	}
	defer unlockLaunches()
	t, err := a.Store.GetTask(ctx, p.Task.ID)
	if err != nil {
		return err
	}
	if t.Status != p.Task.Status {
		return fmt.Errorf("task %s is %s now, no longer %s: nothing changed", t.Slug, t.Status, p.Task.Status)
	}
	if err := a.release(ctx, t, p.Level, p.Opts, nil); err != nil {
		return fmt.Errorf("task %s: %w", t.Slug, err)
	}
	return nil
}

// release releases task t's resources at level, its caller holding the
// task's lock and then its launch lock (lockTask, lockLaunches). At
// ReleaseDocker, the sessions end first (endSessions), then what the task
// has on Docker goes (removeSandbox). check, if not nil, runs once the
// sessions are closed, before anything is removed: its error stops the
// release there, and once it passes the rest runs to its end even if ctx
// is cancelled (a close's checkLosses). Without check, ctx holds
// throughout, as for a move to backlog. Its error is that of the first
// step that failed.
func (a *App) release(ctx context.Context, t *model.Task, level ReleaseLevel, o ReleaseOpts, check func(context.Context) error) error {
	if err := level.check(); err != nil {
		return err
	}
	a.progress(ctx, t, "end its sessions")
	if err := a.endSessions(ctx, t, o.EndTmux); err != nil {
		return err
	}
	if check != nil {
		if err := check(ctx); err != nil {
			return err
		}
		ctx = context.WithoutCancel(ctx)
	}
	return a.removeSandbox(ctx, t)
}
