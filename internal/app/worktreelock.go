package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"github.com/andreujuanc/atelier/internal/gitx"
	"github.com/andreujuanc/atelier/internal/model"
)

// worktreeLock is the reason the rw worktrees of task t are locked with
// (gitx.LockWorktree): a task container mounts the clones' .git but not
// the other tasks' worktrees, and a `git worktree prune` or `git gc` there
// would delete an unlocked one's registration.
func worktreeLock(t *model.Task) string { return "atl task " + t.Slug }

// LockWorktrees is worktreeProblems, locking, for every open task. atl runs
// it when it starts (the TUI, and the commands that start work in a task):
// it locks what an earlier atl left unlocked, and tells of what needs
// repairing.
func (a *App) LockWorktrees(ctx context.Context) error {
	tasks, err := a.Store.ListTasks(ctx, model.StatusBacklog, model.StatusActive, model.StatusReview)
	if err != nil {
		return fmt.Errorf("lock worktrees: %w", err)
	}
	return a.worktreeProblems(tasks, true)
}

// checkWorktrees is doctor's worktreeProblems for every open task, which
// locks nothing: a warning per problem.
func (a *App) checkWorktrees(ctx context.Context) Check {
	const name = "worktrees"
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	tasks, err := openTasks(ctx, a.Paths.DB)
	if err != nil {
		return warn(name, fmt.Sprintf("cannot read this workspace's tasks: %v", err))
	}
	if err := a.worktreeProblems(tasks, false); err != nil {
		return warn(name, strings.ReplaceAll(err.Error(), "\n", "; "))
	}
	return pass(name, "the open tasks' worktrees are registered in their clones, and locked")
}

// worktreeProblems returns what is wrong with the rw worktrees of tasks
// (gitx.CheckWorktreeLock), a line each: those whose registration git
// lost, with how to repair them, and those not locked; with lock, it
// locks these (gitx.LockWorktree) and tells of the locks that failed
// instead. A clone or a worktree that is gone is skipped. Nothing is run.
func (a *App) worktreeProblems(tasks []model.Task, lock bool) error {
	var errs []error
	for i := range tasks {
		t := &tasks[i]
		for _, r := range t.Repos {
			if r.Mode != model.ModeRW {
				continue
			}
			clone, wt := a.Paths.RepoPath(r.Name), a.Paths.WorktreePath(t.Slug, r.Name)
			err := gitx.CheckWorktreeLock(clone, wt)
			if lock && errors.Is(err, gitx.ErrUnlocked) {
				err = gitx.LockWorktree(clone, wt, worktreeLock(t))
			}
			switch {
			case errors.Is(err, gitx.ErrUnregistered):
				errs = append(errs, fmt.Errorf("task %s, repo %s: %w; repair it with `%s repair %s`", t.Slug, r.Name, err, a.AtlCommand(), t.Slug))
			case errors.Is(err, gitx.ErrUnlocked):
				errs = append(errs, fmt.Errorf("task %s, repo %s: %w; atl locks it when the TUI starts or a command starts work in a task", t.Slug, r.Name, err))
			case err != nil && !errors.Is(err, fs.ErrNotExist):
				errs = append(errs, fmt.Errorf("task %s, repo %s: %w", t.Slug, r.Name, err))
			}
		}
	}
	return errors.Join(errs...)
}

// RepairWorktrees registers again, on the task branch and locked, the rw
// worktrees of open task ref whose registration git lost
// (gitx.RepairWorktree), and returns the repos it repaired.
func (a *App) RepairWorktrees(ctx context.Context, ref string) ([]string, error) {
	t, unlock, err := a.lockOpenTask(ctx, ref, "only an open task's worktrees can be repaired")
	if err != nil {
		return nil, err
	}
	defer unlock()
	var repaired []string
	for _, r := range t.Repos {
		if r.Mode != model.ModeRW {
			continue
		}
		ok, err := gitx.RepairWorktree(ctx, a.Paths.RepoPath(r.Name), a.Paths.WorktreePath(t.Slug, r.Name), t.Branch, worktreeLock(t))
		if err != nil {
			return repaired, fmt.Errorf("repo %s: %w", r.Name, err)
		}
		if ok {
			repaired = append(repaired, r.Name)
		}
	}
	return repaired, nil
}
