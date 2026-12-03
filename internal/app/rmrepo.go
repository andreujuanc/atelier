package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/andreujuanc/atelier/internal/gen"
	"github.com/andreujuanc/atelier/internal/gitx"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/store"
)

// rmRestartNeeded is RemoveRepo's refusal (errors.Is ErrRestartNeeded)
// while the task has sessions that would go on seeing the repo.
type rmRestartNeeded struct{ slug, name string }

func (e *rmRestartNeeded) Error() string {
	return fmt.Sprintf("task %s has running sessions: they would go on seeing repo %s until they are restarted; "+
		"remove it with atl rm, which restarts them", e.slug, e.name)
}

func (e *rmRestartNeeded) Is(target error) bool { return target == ErrRestartNeeded }

// RemoveOpts are the options of RemoveRepos.
type RemoveOpts struct {
	// Force discards uncommitted changes in rw worktrees and goes on past a
	// failed teardown, as done's --force. It never discards commits.
	Force bool
	// ForceRestart restarts the task's sessions even while things run in
	// it, which ends them.
	ForceRestart bool
}

// RemoveResult is what RemoveRepos did.
type RemoveResult struct {
	Task    *model.Task // the task, re-read after the last removal that worked
	Removed []RepoArg   // name and the mode it had
	Failed  []error     // one per repo that was not removed, naming it
	// Restarted is how many sessions were resumed (in a new container).
	Restarted int
}

// rmScope is the scope of closeWorktrees for removing rw repo name.
func rmScope(name string) rwScope {
	return rwScope{only: func(r model.TaskRepo) bool { return r.Name == name }, op: "remove the repo"}
}

// RemoveRepo removes repo name from the open task ref, the reverse of
// AddRepo, under the same locks. An ro repo only leaves the task. An rw
// repo is checked as done checks its worktrees, and more: refused, even
// with force, when its worktree's HEAD has commits on no ref
// (closeWorktrees) or the task branch has commits no other branch or
// remote-tracking ref has (checkBranchPushed: removing the repo would
// strand them, and keep the branch, which a later atl add of the repo
// would refuse to take over); refused for uncommitted changes unless
// force. Then the project's teardown runs in its worktree (a failure is
// an error, or with force a warning), the worktree goes and the task
// branch is deleted as done deletes it (cleanupBranch).
//
// The repo's row goes last, after CLAUDE.md (and, as far as atl wrote
// them, AGENTS.md and the links to the ro repos) were rewritten without
// it: until then the task has the repo, so an atl rm killed part way is
// finished by running it again (a worktree that is gone is only pruned, a
// branch that is gone skipped), and nothing it leaves blocks a later
// atl add of the repo.
//
// A task keeps at least one repo (atl new makes none without): removing
// its last one is refused; close the task instead. Like AddRepo it
// refuses (ErrRestartNeeded), before anything changes, while the task has
// sessions that would go on seeing the repo (addNeedsRestart: the same
// rule); RemoveRepos restarts them around the removal.
func (a *App) RemoveRepo(ctx context.Context, ref, name string, force bool) (*model.Task, error) {
	if err := outsideSandbox("remove a repo"); err != nil {
		return nil, err
	}
	name = strings.TrimSpace(name)
	t, err := a.Store.ResolveTask(ctx, ref)
	if err != nil {
		return nil, err
	}
	unlock, err := a.lockTask(ctx, t.ID)
	if err != nil {
		return nil, err
	}
	defer unlock()
	unlockLaunches, err := a.lockLaunches(ctx, t.ID)
	if err != nil {
		return nil, err
	}
	defer unlockLaunches()
	return a.removeRepoLocked(ctx, t.ID, name, force)
}

// removeRepoLocked is RemoveRepo for the task with id, under its locks.
func (a *App) removeRepoLocked(ctx context.Context, id int64, name string, force bool) (*model.Task, error) {
	t, err := a.Store.GetTask(ctx, id)
	if err != nil {
		return nil, err
	}
	if !t.Status.Open() {
		return nil, fmt.Errorf("task %s is %s; repos can only be removed from open tasks", t.Slug, t.Status)
	}
	r, wts, err := a.checkRemove(ctx, t, name, force)
	if err != nil {
		return nil, err
	}
	if need, err := a.addNeedsRestart(ctx, t, []RepoArg{{Name: name, Mode: r.Mode}}); err != nil {
		return nil, err
	} else if need {
		return nil, &rmRestartNeeded{slug: t.Slug, name: name}
	}
	if r.Mode == model.ModeRW {
		scope := rmScope(name)
		if err := a.runTeardown(ctx, t, force, scope.only); err != nil {
			if !force {
				return nil, fmt.Errorf("task %s: repo %s: teardown: %w (use --force to continue anyway)", t.Slug, name, err)
			}
			a.warnf("teardown of %s in task %s: %v", name, t.Slug, err)
		}
		removed, err := a.removeWorktrees(ctx, t, wts, force, scope.op)
		if err != nil {
			return nil, err
		}
		for _, w := range removed {
			a.cleanupBranch(ctx, w.name, w.repo, t.Branch)
			if ok, _ := gitx.RefExists(ctx, w.repo, "refs/remotes/origin/"+t.Branch); ok {
				fmt.Fprintf(a.out(), "origin of %s still has branch %s: atl add of %s to %s refuses to take it over\n",
					w.name, t.Branch, w.name, t.Slug)
			}
		}
	}

	// What the task's sessions are told goes first, the row last (see
	// RemoveRepo).
	nt := *t
	nt.Repos = slices.DeleteFunc(slices.Clone(t.Repos), func(x model.TaskRepo) bool { return x.Name == name })
	a.writeRepoFiles(&nt, name, "removed")
	if err := a.Store.RemoveTaskRepo(ctx, t.ID, name); err != nil {
		a.writeRepoFiles(t, name, "not removed")
		switch {
		case errors.Is(err, store.ErrNotFound):
			return nil, fmt.Errorf("task %s no longer has repo %s", t.Slug, name)
		case errors.Is(err, store.ErrTaskClosed):
			return nil, fmt.Errorf("task %s was closed meanwhile; repo %s not removed", t.Slug, name)
		}
		return nil, err
	}
	if got, err := a.Store.GetTask(ctx, t.ID); err == nil {
		t = got
	} else {
		t = &nt
	}
	fmt.Fprintf(a.out(), "removed %s (%s) from %s\n", name, r.Mode, t.Slug)
	return t, nil
}

// writeRepoFiles rewrites what t's sessions are told about its repos after
// repo name was removed (what says how it went, for the warning): CLAUDE.md
// and, as far as atl wrote them, AGENTS.md and the links to the ro repos
// (refreshAgyRepos). Failures are warnings.
func (a *App) writeRepoFiles(t *model.Task, name, what string) {
	if err := gen.WriteClaudeMD(a.Paths.TaskDir(t.Slug), *t, a.repoInfos(t)); err != nil {
		a.warnf("repo %s %s but CLAUDE.md not updated: %v", name, what, err)
	}
	a.refreshAgyRepos(t)
}

// checkRemoveNames refuses what task t itself refuses of removing names
// (distinct): a repo it does not have, and all of its repos (a task keeps
// at least one; atl new makes none without).
func checkRemoveNames(t *model.Task, names []string) error {
	for _, name := range names {
		if !slices.ContainsFunc(t.Repos, func(x model.TaskRepo) bool { return x.Name == name }) {
			return fmt.Errorf("task %s has no repo %s", t.Slug, name)
		}
	}
	if len(names) >= len(t.Repos) {
		return fmt.Errorf("task %s would have no repo left (a task keeps at least one); close it with atl done or atl cancel instead", t.Slug)
	}
	return nil
}

// checkRemove checks that repo name can be removed from t and returns it
// and, for rw, its worktree to remove (none when force left it alone,
// see closeWorktrees): checkRemoveNames; for rw, a task branch with no
// commit that only it has (checkBranchPushed), then the checks done makes
// of a worktree (closeWorktrees: no commits on no ref, even with force;
// unless force, no uncommitted changes). It changes nothing.
func (a *App) checkRemove(ctx context.Context, t *model.Task, name string, force bool) (model.TaskRepo, []closeWorktree, error) {
	if err := checkRemoveNames(t, []string{name}); err != nil {
		return model.TaskRepo{}, nil, err
	}
	r := t.Repos[slices.IndexFunc(t.Repos, func(x model.TaskRepo) bool { return x.Name == name })]
	if r.Mode != model.ModeRW {
		return r, nil, nil
	}
	if err := checkBranchPushed(ctx, t, name, a.Paths.RepoPath(name)); err != nil {
		return r, nil, err
	}
	wts, err := a.closeWorktrees(ctx, t, force, rmScope(name))
	return r, wts, err
}

// checkBranchPushed refuses to remove rw repo name (clone at repo) from t
// while the task branch there has commits that no other branch or
// remote-tracking ref has (gitx.UniqueCommitsAt, local refs only): force
// never discards commits. A branch that is gone is no refusal.
func checkBranchPushed(ctx context.Context, t *model.Task, name, repo string) error {
	ok, err := gitx.RefExists(ctx, repo, "refs/heads/"+t.Branch)
	if err != nil {
		return fmt.Errorf("task %s: repo %s: %w", t.Slug, name, err)
	}
	if !ok {
		return nil
	}
	tip, err := gitx.RevParse(ctx, repo, "refs/heads/"+t.Branch)
	if err != nil {
		return fmt.Errorf("task %s: repo %s: %w", t.Slug, name, err)
	}
	n, err := gitx.UniqueCommitsAt(ctx, repo, t.Branch, tip)
	if err != nil {
		return fmt.Errorf("task %s: repo %s: %w", t.Slug, name, err)
	}
	if n > 0 {
		return fmt.Errorf("task %s: repo %s: branch %s has %d commit(s) that no other branch or remote-tracking ref has; "+
			"push them (atl push %s --repo %s) or put them on another branch first", t.Slug, name, t.Branch, n, t.Slug, name)
	}
	return nil
}

// RemoveRepos removes repos names from the open task ref (see RemoveRepo),
// one after the other, under the task's lock, restarting the task's
// sessions around the removals when they would go on seeing a repo (the
// rule of AddRepos: addNeedsRestart). A running container keeps its
// mounts, and Claude keeps the ro repos it got with --add-dir: the
// sessions' windows are closed and the container removed (which ends
// whatever runs in it), the repos removed, and the same conversations
// resumed in a new container made without them.
//
// What can fail on its own comes first, while the sessions still run: a
// name the task does not have, or names that are all its repos, refuse the
// whole call; then each repo is checked (checkRemove), and one that fails
// is in the result's Failed and is not removed; when none is left nothing
// is restarted. Then, unless o.ForceRestart, a task where things run
// (taskActivity) is refused with a *BusyError, before anything changes.
// Once the sessions are closed the rest runs to its end even if ctx is
// cancelled, and they are resumed even if every removal failed.
func (a *App) RemoveRepos(ctx context.Context, ref string, names []string, o RemoveOpts) (*RemoveResult, error) {
	if err := outsideSandbox("remove a repo"); err != nil {
		return nil, err
	}
	if len(names) == 0 {
		return nil, errors.New("no repo to remove")
	}
	var want []string
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n == "" {
			return nil, errors.New("empty repo name")
		}
		if slices.Contains(want, n) {
			return nil, fmt.Errorf("repo %s given twice", n)
		}
		want = append(want, n)
	}
	t, err := a.Store.ResolveTask(ctx, ref)
	if err != nil {
		return nil, err
	}
	unlock, err := a.lockTask(ctx, t.ID)
	if err != nil {
		return nil, err
	}
	defer unlock()
	// A launch under way has read the task's repos: it ends first, and
	// none starts until the repos are out (see lockLaunches).
	unlockLaunches, err := a.lockLaunches(ctx, t.ID)
	if err != nil {
		return nil, err
	}
	defer unlockLaunches()
	if t, err = a.Store.GetTask(ctx, t.ID); err != nil {
		return nil, err
	}
	if !t.Status.Open() {
		return nil, fmt.Errorf("task %s is %s; repos can only be removed from open tasks", t.Slug, t.Status)
	}
	if err := checkRemoveNames(t, want); err != nil {
		return nil, err
	}

	res := &RemoveResult{Task: t}
	var args []RepoArg
	for _, n := range want {
		r, _, err := a.checkRemove(ctx, t, n, o.Force)
		if err != nil {
			res.Failed = append(res.Failed, fmt.Errorf("%s: %w", n, err))
			continue
		}
		args = append(args, RepoArg{Name: n, Mode: r.Mode})
	}
	if len(args) == 0 {
		return res, nil
	}
	need, err := a.addNeedsRestart(ctx, t, args)
	if err != nil {
		return nil, err
	}
	var stopped []int64
	if need {
		if !o.ForceRestart {
			running, err := a.taskActivity(ctx, t)
			if err != nil {
				running = []string{"cannot tell what runs in it: " + cleanLine(err.Error())}
			}
			if len(running) > 0 {
				return nil, &BusyError{Slug: t.Slug, Running: running, Verb: "remove"}
			}
		}
		if stopped, err = a.stopSessions(ctx, t); err != nil {
			return nil, err
		}
		// The sessions are down: nothing may cut the rest short.
		ctx = context.WithoutCancel(ctx)
	}
	for _, r := range args {
		nt, err := a.removeRepoLocked(ctx, t.ID, r.Name, o.Force)
		if err != nil {
			res.Failed = append(res.Failed, fmt.Errorf("%s: %w", r.Name, err))
			continue
		}
		res.Task = nt
		res.Removed = append(res.Removed, r)
	}
	if len(stopped) > 0 {
		n, err := a.resumeSessions(ctx, t, stopped)
		res.Restarted = n
		if err != nil {
			return res, fmt.Errorf("task %s: resume its sessions (r resumes them, or atl resume): %w", t.Slug, err)
		}
		fmt.Fprintf(a.out(), "restarted %d session(s) of %s\n", n, t.Slug)
	}
	return res, nil
}

// RemoveCheck is what a RemoveRepos of names on task ref without
// ForceRestart would find running in the task (see taskActivity), changing
// nothing: empty when it would go on (nothing runs, or no restart is
// needed). Not knowing what runs is a line too. A name the task does not
// have counts as nothing.
func (a *App) RemoveCheck(ctx context.Context, ref string, names []string) ([]string, error) {
	t, err := a.Store.ResolveTask(ctx, ref)
	if err != nil {
		return nil, err
	}
	var args []RepoArg
	for _, r := range t.Repos {
		if slices.Contains(names, r.Name) {
			args = append(args, RepoArg{Name: r.Name, Mode: r.Mode})
		}
	}
	if len(args) == 0 {
		return nil, nil
	}
	need, err := a.addNeedsRestart(ctx, t, args)
	if err != nil || !need {
		return nil, err
	}
	running, err := a.taskActivity(ctx, t)
	if err != nil {
		running = []string{"cannot tell what runs in it: " + cleanLine(err.Error())}
	}
	return running, nil
}
