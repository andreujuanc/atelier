package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/andreujuanc/atelier/internal/gitx"
	"github.com/andreujuanc/atelier/internal/model"
)

// RemovePlan is what removing repos from an open task does, found by
// PlanRemove without changing anything; RemoveRepos carries it out.
type RemovePlan struct {
	Task model.Task
	// Removing are the repos to remove, as the task has them.
	Removing []model.TaskRepo
	// Repos is what each rw repo of Removing loses (RepoLoss): its
	// worktree and the task branch in its clone are deleted.
	Repos []RepoLoss
}

// Confirm reports whether the user confirms p before RemoveRepos: when it
// deletes a worktree.
func (p *RemovePlan) Confirm() bool { return len(p.Repos) > 0 }

// NeedsForce reports whether p deletes uncommitted changes or unpushed
// commits: RemoveRepos refuses it without force.
func (p *RemovePlan) NeedsForce() bool { return anyLost(p.Repos) }

// Question is what the user is asked to confirm p.
func (p *RemovePlan) Question() string {
	names := make([]string, len(p.Removing))
	for i, r := range p.Removing {
		names[i] = r.Name
	}
	return fmt.Sprintf("Remove %s from %q?", strings.Join(names, ", "), p.Task.Title)
}

// Lines say what p deletes: the worktree and the task branch of each rw
// repo.
func (p *RemovePlan) Lines() []string {
	if len(p.Repos) == 0 {
		return nil
	}
	names := make([]string, len(p.Repos))
	for i, l := range p.Repos {
		names[i] = l.Repo
	}
	return []string{"delete the worktree and branch " + p.Task.Branch + " of " + strings.Join(names, ", ")}
}

// RepoLines are a line per rw repo with what it loses (RepoLoss), the
// names padded so that they line up.
func (p *RemovePlan) RepoLines() []string { return repoLines(p.Repos) }

// removeOpenOnly is why a closed task is refused a removal (checkOpen).
const removeOpenOnly = "repos can only be removed from open tasks"

// PlanRemove finds what removing repos names from the open task ref does
// (RemovePlan), adding being how many repos the caller adds to it first
// (the TUI picker; they count as repos left): what the task refuses is
// refused (reposToRemove), and for
// each rw repo it counts what deleting its worktree and branch loses
// (repoLoss: an error for a worktree git cannot check, which keeps the
// repo from being removed). It changes nothing.
func (a *App) PlanRemove(ctx context.Context, ref string, names []string, adding int) (*RemovePlan, error) {
	t, err := a.Store.ResolveTask(ctx, ref)
	if err != nil {
		return nil, err
	}
	if err := checkOpen(t, removeOpenOnly); err != nil {
		return nil, err
	}
	p := &RemovePlan{Task: *t}
	if p.Removing, err = reposToRemove(t, names, adding); err != nil {
		return nil, err
	}
	if p.Repos, err = a.repoLosses(ctx, t, p.Removing); err != nil {
		return nil, fmt.Errorf("task %s: %w", t.Slug, err)
	}
	return p, nil
}

// reposToRemove returns the repos of t named names, refusing an empty
// name, one given twice, one t does not have, and all of its repos when
// adding (how many are added first) is 0 (a task keeps at least one; atl
// new makes none without).
func reposToRemove(t *model.Task, names []string, adding int) ([]model.TaskRepo, error) {
	if len(names) == 0 {
		return nil, errors.New("no repo to remove")
	}
	var out []model.TaskRepo
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n == "" {
			return nil, errors.New("empty repo name")
		}
		if slices.ContainsFunc(out, func(r model.TaskRepo) bool { return r.Name == n }) {
			return nil, fmt.Errorf("repo %s given twice", n)
		}
		i := slices.IndexFunc(t.Repos, func(r model.TaskRepo) bool { return r.Name == n })
		if i < 0 {
			return nil, fmt.Errorf("task %s has no repo %s", t.Slug, n)
		}
		out = append(out, t.Repos[i])
	}
	if len(out) == len(t.Repos) && adding == 0 {
		return nil, fmt.Errorf("task %s would have no repo left (a task keeps at least one); close it with atl status %s done (or cancelled) instead", t.Slug, t.Slug)
	}
	return out, nil
}

// RemoveOpts are the options of RemoveRepos.
type RemoveOpts struct {
	// Force deletes the uncommitted changes and unpushed commits the plan
	// shows, no more.
	Force bool
	// ForceRestart restarts the task's sessions even while things run in
	// it, which ends them.
	ForceRestart bool
}

// RemoveResult is what RemoveRepos did.
type RemoveResult struct {
	Task    *model.Task // the task, as it is after the last removal
	Removed []RepoArg   // name and the mode it had
	// Restarted is how many sessions were resumed (in a new container).
	Restarted int
}

// RemoveRepos carries out plan p, which the user has confirmed when
// p.Confirm(), on the task as it is now, under its lock and launch lock (no
// session starts meanwhile). The task's sessions are restarted around the
// removals (restartTask) when they would go on seeing a repo (the rule of
// AddRepos: addNeedsRestart): a running container keeps its mounts, and
// Claude keeps the ro repos it got with --add-dir. Unless o.ForceRestart,
// a task where things run (busyLines) is then refused with a *BusyError,
// before anything changes. With the sessions closed, what the repos lose
// is counted again (checkLosses): a loss beyond what o.Force allows
// removes no repo. Then each is removed (removeRepoLocked) and the
// sessions are resumed in a new container made without them, even if a
// removal failed. It returns what it removed and restarted (nil when
// refused before it got to the removals).
func (a *App) RemoveRepos(ctx context.Context, p *RemovePlan, o RemoveOpts) (*RemoveResult, error) {
	if err := outsideSandbox("remove a repo"); err != nil {
		return nil, err
	}
	t, unlock, err := a.lockOpenTask(ctx, p.Task.Slug, removeOpenOnly)
	if err != nil {
		return nil, err
	}
	defer unlock()
	names := make([]string, len(p.Removing))
	for i, r := range p.Removing {
		names[i] = r.Name
	}
	repos, err := reposToRemove(t, names, 0)
	if err != nil {
		return nil, err
	}
	var deletable []RepoLoss
	if o.Force {
		deletable = p.Repos
	}
	args := make([]RepoArg, len(repos))
	for i, r := range repos {
		args[i] = RepoArg{Name: r.Name, Mode: r.Mode}
	}
	need, err := a.addNeedsRestart(ctx, t, args)
	if err != nil {
		return nil, err
	}
	res := &RemoveResult{Task: t}
	if !need {
		return res, a.removeRepos(ctx, repos, deletable, res)
	}
	var rmErr error
	n, ran, err := a.restartTask(ctx, t, o.ForceRestart, "remove", func(ctx context.Context) {
		rmErr = a.removeRepos(ctx, repos, deletable, res)
	})
	if !ran {
		return nil, err
	}
	res.Restarted = n
	return res, errors.Join(rmErr, err)
}

// removeRepos removes repos, repos of the task res has, one after the
// other (removeRepoLocked), its caller holding the task's locks, once what
// they lose was counted again (checkLosses): a loss beyond deletable
// removes none. res gets the task and the repos removed.
func (a *App) removeRepos(ctx context.Context, repos []model.TaskRepo, deletable []RepoLoss, res *RemoveResult) error {
	t := res.Task
	if err := a.checkLosses(ctx, t, repos, deletable); err != nil {
		return fmt.Errorf("task %s: %w; nothing was removed", t.Slug, err)
	}
	for _, r := range repos {
		nt, err := a.removeRepoLocked(ctx, res.Task, r)
		if err != nil {
			return fmt.Errorf("task %s: %w", t.Slug, err)
		}
		res.Task = nt
		res.Removed = append(res.Removed, RepoArg{Name: r.Name, Mode: r.Mode})
	}
	return nil
}

// removeRepoLocked removes repo r from task t, the reverse of
// addRepoLocked, and returns t without it. An ro repo only leaves the
// task; an rw repo's worktree and the task branch go (deleteWorktree).
//
// The repo's row goes last, after CLAUDE.md (and, as far as atl wrote
// them, AGENTS.md and the links to the ro repos) were rewritten without
// it: until then the task has the repo, so a removal killed part way is
// finished by running it again (deleteWorktree skips what is gone), and
// nothing it leaves blocks a later add of the repo.
func (a *App) removeRepoLocked(ctx context.Context, t *model.Task, r model.TaskRepo) (*model.Task, error) {
	if r.Mode == model.ModeRW {
		if err := a.deleteWorktree(ctx, t, r.Name); err != nil {
			return nil, err
		}
		if ok, _ := gitx.RefExists(ctx, a.Paths.RepoPath(r.Name), "refs/remotes/origin/"+t.Branch); ok {
			fmt.Fprintf(a.out(ctx), "origin of %s still has branch %s: atl repo add of %s to %s refuses to take it over\n",
				r.Name, t.Branch, r.Name, t.Slug)
		}
	}
	nt := *t
	nt.Repos = slices.DeleteFunc(slices.Clone(t.Repos), func(x model.TaskRepo) bool { return x.Name == r.Name })
	a.writeRepoFiles(ctx, &nt, r.Name, "removed")
	if err := a.Store.RemoveTaskRepo(ctx, t.ID, r.Name); err != nil {
		a.writeRepoFiles(ctx, t, r.Name, "not removed")
		return nil, fmt.Errorf("repo %s: %w", r.Name, err)
	}
	fmt.Fprintf(a.out(ctx), "removed %s (%s) from %s\n", r.Name, r.Mode, t.Slug)
	return &nt, nil
}

// writeRepoFiles rewrites what t's sessions are told about its repos after
// repo name was added or removed (what says how it went, for the
// warning): CLAUDE.md and, as far as atl wrote them, AGENTS.md
// (rewriteOwnInstructions) and the links to the ro repos (refreshROLinks).
// As for atl rename, none of them is created, nor the task dir: the next
// launch writes what is missing. Failures are warnings.
func (a *App) writeRepoFiles(ctx context.Context, t *model.Task, name, what string) {
	if err := a.rewriteOwnInstructions(t); err != nil {
		a.warnf(ctx, "repo %s %s but the task's instructions not updated: %v", name, what, err)
	}
	a.refreshROLinks(ctx, t)
}

// RemoveCheck is what a RemoveRepos of names on task ref without
// ForceRestart would find running in the task (see busyLines), changing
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
	return a.busyLines(ctx, t), nil
}
