package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/andreujuanc/atelier/internal/gen"
	"github.com/andreujuanc/atelier/internal/gitx"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/nofollow"
	"github.com/andreujuanc/atelier/internal/project"
	"github.com/andreujuanc/atelier/internal/store"
	"github.com/andreujuanc/atelier/internal/textutil"
)

// RepoArg is a repo requested on the command line (`--repo name:mode`).
type RepoArg struct {
	Name string
	Mode model.Mode
}

// NewTaskOpts are the inputs of NewTask.
type NewTaskOpts struct {
	Title, Description, Project string
	Repos                       []RepoArg // override the mode of a project repo, or add one
	Backlog, NoFetch            bool
	// Base selects the branch every rw repo starts from: model.BaseAuto
	// (""; origin/dev, else origin/develop, else origin's default branch),
	// model.BaseDefault (origin's default branch) or an exact branch name
	// that must exist on origin in every rw repo. It is stored on the task
	// and used again for repos added later.
	Base string
	// ExactRepos: Repos is the complete repo list; the project's repos are
	// not merged in (the project is still loaded, for setup and env). Used
	// by the TUI, where the project only preselects repos in the picker.
	ExactRepos bool
}

// TaskView is a task with its sessions and (from Get only) repo status
// and notes text.
type TaskView struct {
	Task       model.Task
	Sessions   []model.Session
	RepoStatus []RepoStatus
	Notes      string // Get only: the task's notes text ("" if none)
}

// RepoStatus describes one repo of a task on disk.
type RepoStatus struct {
	Name       string
	Mode       model.Mode
	Path       string // worktree (rw) or canonical repo (ro)
	BaseBranch string // origin branch the task branch started from (rw)
	Dirty      bool   // rw only
	Err        string // "missing" if the worktree is gone, or the git error
}

// RepoPathFor returns where repo r of task t lives: its worktree (rw) or
// the canonical clone (ro).
func (a *App) RepoPathFor(t *model.Task, r model.TaskRepo) string {
	if r.Mode == model.ModeRO {
		return a.Paths.RepoPath(r.Name)
	}
	return a.Paths.WorktreePath(t.Slug, r.Name)
}

// checkWorktree returns the worktree path of rw repo r of task t, and nil
// if it is still a worktree of r's canonical clone (gitx.CheckWorktree).
// The task can write its task dir: before atl runs git in the path, it
// makes sure the task has not put a symlink or another repo's worktree
// there. A missing worktree is an error satisfying
// errors.Is(err, os.ErrNotExist).
func (a *App) checkWorktree(ctx context.Context, t *model.Task, r model.TaskRepo) (string, error) {
	wt := a.Paths.WorktreePath(t.Slug, r.Name)
	return wt, gitx.CheckWorktree(ctx, wt, a.Paths.RepoPath(r.Name))
}

// repoDir is RepoPathFor, with an rw repo's worktree checked
// (checkWorktree); an ro repo's canonical clone is not the task's to write.
func (a *App) repoDir(ctx context.Context, t *model.Task, r model.TaskRepo) (string, error) {
	if r.Mode == model.ModeRO {
		return a.Paths.RepoPath(r.Name), nil
	}
	return a.checkWorktree(ctx, t, r)
}

func (a *App) repoInfos(t *model.Task) []gen.RepoInfo {
	out := make([]gen.RepoInfo, 0, len(t.Repos))
	for _, r := range t.Repos {
		out = append(out, gen.RepoInfo{Name: r.Name, Mode: r.Mode, Path: a.RepoPathFor(t, r), BaseBranch: r.BaseBranch, BaseLocal: r.BaseLocal})
	}
	return out
}

// warnf tells a warning where a call made with ctx tells its progress
// (out).
func (a *App) warnf(ctx context.Context, format string, args ...any) {
	fmt.Fprintf(a.out(ctx), "warning: "+format+"\n", args...)
}

// mergeRepos combines the project's repos with opts.Repos: a --repo with the
// name of a project repo overrides its mode, others are appended in order.
func (a *App) mergeRepos(o NewTaskOpts) ([]model.TaskRepo, error) {
	var repos []model.TaskRepo
	idx := map[string]int{}
	add := func(name string, mode model.Mode) error {
		name, mode, err := validRepoArg(name, mode)
		if err != nil {
			return err
		}
		if i, ok := idx[name]; ok {
			repos[i].Mode = mode
			return nil
		}
		idx[name] = len(repos)
		repos = append(repos, model.TaskRepo{Name: name, Mode: mode})
		return nil
	}
	if o.Project != "" {
		pr, err := project.Load(a.Paths, o.Project)
		if err != nil {
			return nil, err
		}
		if !o.ExactRepos {
			for _, r := range pr.Repos {
				if err := add(r.Name, r.Mode); err != nil {
					return nil, err
				}
			}
		}
	}
	for _, r := range o.Repos {
		if err := add(r.Name, r.Mode); err != nil {
			return nil, err
		}
	}
	if len(repos) == 0 {
		if o.Project != "" {
			return nil, fmt.Errorf("project %s has no repos; add some with --repo name:rw|ro", o.Project)
		}
		return nil, errors.New("no repos: pass --project or --repo name:rw|ro")
	}
	return repos, nil
}

// validRepoArg trims and validates a requested repo name (a single path
// component, not reserved in the task dir) and mode (empty → rw).
func validRepoArg(name string, mode model.Mode) (string, model.Mode, error) {
	name = strings.TrimSpace(name)
	if err := gen.CheckRepoName(name); err != nil {
		return "", "", err
	}
	if mode == "" {
		mode = model.ModeRW
	}
	if !mode.Valid() {
		return "", "", fmt.Errorf("repo %s: invalid mode %q (want rw or ro)", name, mode)
	}
	return name, mode, nil
}

// checkRepo explains why path is not a usable canonical clone, or returns nil.
func checkRepo(ctx context.Context, name, path string) error {
	if gitx.IsRepo(ctx, path) {
		return nil
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("repo %s: %s does not exist", name, path)
	} else if err != nil {
		return fmt.Errorf("repo %s: %w", name, err)
	}
	if _, err := gitx.RevParse(ctx, path, "HEAD"); err != nil {
		return fmt.Errorf("repo %s: %s is not a usable git repository: %w", name, path, err)
	}
	return fmt.Errorf("repo %s: %s is not the root of a git repository", name, path)
}

// NewTask creates a task: validates the inputs, fetches every rw repo and
// records its base branch (see NewTaskOpts.Base and resolveBase) and that
// branch's commit on origin (a repo with no origin: a local branch, not
// fetched, with a warning; see taskBase), inserts the task row (allocating slug and port
// offset atomically: the slug also free of task dirs and atl/<slug>
// branches, see slugTaken; the offset also free of the open tasks of other
// workspaces, see otherWorkspaceTasks), creates the task dir with a
// worktree per rw repo on branch atl/<slug> starting at that commit, and
// writes CLAUDE.md and .claude/settings.json. Any failure up to this point
// after the insert rolls everything back.
func (a *App) NewTask(ctx context.Context, o NewTaskOpts) (*model.Task, error) {
	if err := outsideSandbox("create a task"); err != nil {
		return nil, err
	}
	// The title is one line: collapse whitespace runs (newlines included).
	// Then the checks of a rename (empty, other control characters, UTF-8,
	// the length cap), so `atl rename`/TUI `t` can always resave it. A
	// rejected title is one of the model.ErrTitle* errors.
	title, err := model.NormalizeTitle(strings.Join(strings.Fields(o.Title), " "))
	if err != nil {
		return nil, err
	}
	o.Project = strings.TrimSpace(o.Project)
	repos, err := a.mergeRepos(o)
	if err != nil {
		return nil, err
	}
	for _, r := range repos {
		if err := checkRepo(ctx, r.Name, a.Paths.RepoPath(r.Name)); err != nil {
			return nil, err
		}
	}
	base, err := NormalizeBase(o.Base)
	if err != nil {
		return nil, err
	}
	for i := range repos {
		r := &repos[i]
		if r.Mode != model.ModeRW {
			continue
		}
		if err := a.taskBase(ctx, r, base, !o.NoFetch, true); err != nil {
			return nil, err
		}
	}

	status := model.StatusActive
	if o.Backlog {
		status = model.StatusBacklog
	}
	t := &model.Task{
		Slug:        model.Slugify(title),
		Title:       title,
		Description: strings.TrimSpace(model.SanitizeNotes(o.Description)), // as notes: keeps newlines and tabs
		Status:      status,
		Project:     o.Project,
		Base:        base,
		Repos:       repos,
	}
	// The slug also avoids task dirs and atl/<slug> branches already there.
	slugTaken, err := a.slugTaken(ctx, repos)
	if err != nil {
		return nil, err
	}
	avoid := store.Avoid{SlugTaken: slugTaken, PortOffsets: a.otherPortOffsets(ctx)}
	if err := a.Store.CreateTaskAutoPort(ctx, t, avoid); err != nil {
		return nil, err
	}
	if err := a.populateTaskDir(ctx, t); err != nil {
		return nil, err
	}
	return t, nil
}

// NormalizeBase validates a task base choice and returns it trimmed:
// model.BaseAuto (""), model.BaseDefault (":default") or a branch name. A
// branch name must be one git takes (gitx.ValidBranchName), not start with
// "-", and be named as on origin (no refs/ or origin/ prefix).
func NormalizeBase(base string) (string, error) {
	base = strings.TrimSpace(base)
	switch {
	case base == model.BaseAuto || base == model.BaseDefault:
		return base, nil
	case strings.HasPrefix(base, ":"):
		return "", fmt.Errorf("invalid base %q (want %q, a branch name, or empty for auto)", base, model.BaseDefault)
	case strings.HasPrefix(base, "-") || !gitx.ValidBranchName(base) ||
		strings.HasPrefix(base, "refs/") || strings.HasPrefix(base, "origin/"):
		return "", fmt.Errorf("invalid base branch %q (give the branch name as on origin, e.g. dev)", base)
	}
	return base, nil
}

// BaseLabel describes a task base choice for humans: "auto", "default" or
// the branch name.
func BaseLabel(base string) string {
	switch base {
	case model.BaseAuto:
		return "auto"
	case model.BaseDefault:
		return "default"
	}
	return base
}

// resolveBase returns the branch rw repo name (canonical clone at path)
// starts from under the task base choice base, and that branch's commit on
// origin (refs/remotes/origin/<branch>, as of the last fetch): BaseAuto →
// gitx.IntegrationBranch, BaseDefault → gitx.DefaultBranch, else the named
// branch, which must exist on origin.
func resolveBase(ctx context.Context, name, path, base string) (branch, commit string, err error) {
	switch base {
	case model.BaseAuto:
		branch, err = gitx.IntegrationBranch(ctx, path)
	case model.BaseDefault:
		branch, err = gitx.DefaultBranch(ctx, path)
	default:
		var ok bool
		if ok, err = gitx.RefExists(ctx, path, "refs/remotes/origin/"+base); err == nil && !ok {
			return "", "", fmt.Errorf("repo %s: base branch %q not found on origin (no refs/remotes/origin/%s)", name, base, base)
		}
		branch = base
	}
	if err != nil {
		return "", "", fmt.Errorf("repo %s: %w", name, err)
	}
	if commit, err = gitx.RevParse(ctx, path, "refs/remotes/origin/"+branch); err != nil {
		return "", "", fmt.Errorf("repo %s: %w", name, err)
	}
	return branch, commit, nil
}

// resolveLocalBase is resolveBase for a repo with no origin (see
// originless): the branch is a local one of the canonical clone at path
// and commit its tip (refs/heads/<branch>). BaseAuto and BaseDefault take
// the branch the clone has checked out (an error while its HEAD is
// detached or not on a refs/heads/ branch); a named base must exist as refs/heads/<base>.
//
// Local branches, and the clone's HEAD, are in the git dir that the
// containers of the tasks with the repo rw can write: unlike origin's
// branches, which atl's fetch sets from the pinned origin, nothing here
// vouches for them.
func resolveLocalBase(ctx context.Context, name, path, base string) (branch, commit string, err error) {
	switch base {
	case model.BaseAuto, model.BaseDefault:
		if branch, err = gitx.CurrentBranch(ctx, path); err != nil {
			return "", "", fmt.Errorf("repo %s: %w", name, err)
		}
		if branch == "" {
			return "", "", fmt.Errorf("repo %s has no origin remote and its HEAD is detached (%s): check out the branch to start from there, or give --base <branch>", name, path)
		}
		if !gitx.ValidBranchName(branch) {
			return "", "", fmt.Errorf("repo %s has no origin remote and its checked-out branch %q is not a valid branch name", name, branch)
		}
	default:
		ok, err := gitx.RefExists(ctx, path, "refs/heads/"+base)
		if err != nil {
			return "", "", fmt.Errorf("repo %s: %w", name, err)
		}
		if !ok {
			return "", "", fmt.Errorf("repo %s has no origin remote and no local branch %q (no refs/heads/%s)", name, base, base)
		}
		branch = base
	}
	if commit, err = gitx.RevParse(ctx, path, "refs/heads/"+branch); err != nil {
		return "", "", fmt.Errorf("repo %s: local branch %s: %w", name, branch, err)
	}
	return branch, commit, nil
}

// taskBase sets the base of rw repo r (BaseBranch, BaseCommit, BaseLocal)
// under the task base choice base: after a fetch of origin if fetch
// (fetchOrigin), from origin's branches (resolveBase). A repo with no
// origin (originless) is not fetched and branches from a local branch
// (resolveLocalBase); if warn, a warning says which, and at what commit.
func (a *App) taskBase(ctx context.Context, r *model.TaskRepo, base string, fetch, warn bool) error {
	path := a.Paths.RepoPath(r.Name)
	local, err := a.originless(ctx, r.Name, path)
	if err != nil {
		return err // names the repo
	}
	if local {
		branch, commit, err := resolveLocalBase(ctx, r.Name, path, base)
		if err != nil {
			return err
		}
		if warn {
			a.warnf(ctx, "repo %s has no origin remote; branching from local %s (%s)", r.Name, branch, textutil.ShortSHA(commit))
		}
		r.BaseBranch, r.BaseCommit, r.BaseLocal = branch, commit, true
		return nil
	}
	if fetch {
		fmt.Fprintf(a.out(ctx), "fetching %s...\n", r.Name)
		if err := a.fetchOrigin(ctx, r.Name, path); err != nil {
			return fmt.Errorf("repo %s: %w", r.Name, err)
		}
	}
	branch, commit, err := resolveBase(ctx, r.Name, path, base)
	if err != nil {
		return err
	}
	r.BaseBranch, r.BaseCommit, r.BaseLocal = branch, commit, false
	return nil
}

// populateTaskDir creates the task dir, worktrees and generated files for a
// freshly inserted task (buildTaskDir, each rw repo on a new task branch at
// its base commit). On failure it undoes everything, including the task
// row, and returns the original error.
func (a *App) populateTaskDir(ctx context.Context, t *model.Task) error {
	var plan []rwCheckout
	for _, r := range t.Repos {
		if r.Mode == model.ModeRW {
			plan = append(plan, rwCheckout{Repo: r, Start: r.BaseCommit})
		}
	}
	if _, err := a.buildTaskDir(ctx, t, plan, false); err != nil {
		if rerr := a.Store.DeleteTask(context.WithoutCancel(ctx), t.ID); rerr != nil {
			a.warnf(ctx, "rollback: delete task row %s: %v", t.Slug, rerr)
		}
		return err
	}
	return nil
}

// rwCheckout says how buildTaskDir puts the worktree of rw repo Repo in
// place: Keep, it is there already; Existing, on the task branch the
// canonical clone has; otherwise on a new task branch starting at Start.
type rwCheckout struct {
	Repo     model.TaskRepo
	Start    string
	Existing bool
	Keep     bool
}

// buildTaskDir puts in place what an open task t has on disk: the task dir,
// a worktree on t.Branch per entry of plan, and the generated CLAUDE.md and
// .claude/settings.json. The task dir must not exist yet unless dirMayExist.
// On failure it undoes what it made (worktrees, the branches it created, the
// task dir if it made it) and returns the error. On success it returns that
// undo, for a caller whose next step fails; generated files it wrote into a
// task dir it did not make are left.
func (a *App) buildTaskDir(ctx context.Context, t *model.Task, plan []rwCheckout, dirMayExist bool) (undo func(), err error) {
	dir := a.Paths.TaskDir(t.Slug)
	type made struct {
		name, wt string
		branch   bool // the branch too
	}
	var created []made
	madeDir := false
	rollback := func() {
		for i := len(created) - 1; i >= 0; i-- {
			c := created[i]
			a.undoWorktree(ctx, c.name, c.wt, t.Branch, true, c.branch)
		}
		if madeDir {
			if rerr := os.RemoveAll(dir); rerr != nil {
				a.warnf(ctx, "rollback: remove %s: %v", dir, rerr)
			}
		}
	}
	defer func() {
		if err != nil {
			rollback()
		}
	}()

	if err := os.MkdirAll(a.Paths.Tasks, 0o755); err != nil {
		return nil, fmt.Errorf("create tasks dir: %w", err)
	}
	if err := os.Mkdir(dir, 0o755); err == nil {
		madeDir = true
	} else if !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("create task dir: %w", err)
	} else if !dirMayExist {
		return nil, fmt.Errorf("task dir %s already exists; remove it or choose another title", dir)
	} else if fi, lerr := os.Lstat(dir); lerr != nil || !fi.IsDir() {
		return nil, fmt.Errorf("task dir %s is there but not a directory; remove it first", dir)
	}
	for _, c := range plan {
		if c.Keep {
			continue
		}
		name := c.Repo.Name
		wt := a.Paths.WorktreePath(t.Slug, name)
		createdBranch, err := a.addTaskWorktree(ctx, t, name, wt, c.Start, c.Existing)
		if err != nil {
			return nil, fmt.Errorf("repo %s: %w", name, err)
		}
		created = append(created, made{name, wt, createdBranch})
	}
	if err := gen.WriteClaudeMD(dir, *t, a.repoInfos(t)); err != nil {
		return nil, err
	}
	if err := gen.WriteSettings(dir, a.hookBin()); err != nil {
		return nil, err
	}
	return rollback, nil
}

// taskProject loads the task's project, or returns nil if it has none.
func (a *App) taskProject(t *model.Task) (*project.Project, error) {
	if t.Project == "" {
		return nil, nil
	}
	return project.Load(a.Paths, t.Project)
}

// List returns tasks with the given statuses (all if none) with their
// sessions; RepoStatus is not filled.
func (a *App) List(ctx context.Context, statuses ...model.Status) ([]TaskView, error) {
	tasks, err := a.Store.ListTasks(ctx, statuses...)
	if err != nil {
		return nil, err
	}
	ids := make([]int64, len(tasks))
	for i, t := range tasks {
		ids[i] = t.ID
	}
	sessions, err := a.Store.ListSessionsByTask(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]TaskView, 0, len(tasks))
	for _, t := range tasks {
		out = append(out, TaskView{Task: t, Sessions: sessions[t.ID]})
	}
	return out, nil
}

// Get returns one task with sessions, notes and repo status (dirty
// check for rw worktrees).
func (a *App) Get(ctx context.Context, ref string) (*TaskView, error) {
	v, err := a.Peek(ctx, ref)
	if err != nil {
		return nil, err
	}
	for i, r := range v.Task.Repos {
		if r.Mode != model.ModeRW {
			continue
		}
		rs := &v.RepoStatus[i]
		if _, err := a.checkWorktree(ctx, &v.Task, r); errors.Is(err, os.ErrNotExist) {
			rs.Err = "missing"
		} else if err != nil {
			rs.Err = err.Error()
		} else if rs.Dirty, err = gitx.IsDirty(ctx, rs.Path); err != nil {
			rs.Err = err.Error()
		}
	}
	return v, nil
}

// Peek is Get without the repo checks: it only reads the store and runs
// no git. RepoStatus lists the task's repos (name, mode, path, base
// branch) with Dirty and Err unset.
func (a *App) Peek(ctx context.Context, ref string) (*TaskView, error) {
	t, err := a.Store.ResolveTask(ctx, ref)
	if err != nil {
		return nil, err
	}
	sessions, err := a.Store.ListSessions(ctx, t.ID)
	if err != nil {
		return nil, err
	}
	notes, err := a.Store.GetNotes(ctx, t.ID)
	if err != nil {
		return nil, err
	}
	v := &TaskView{Task: *t, Sessions: sessions, Notes: notes, RepoStatus: make([]RepoStatus, 0, len(t.Repos))}
	for _, r := range t.Repos {
		v.RepoStatus = append(v.RepoStatus, RepoStatus{Name: r.Name, Mode: r.Mode, Path: a.RepoPathFor(t, r), BaseBranch: r.BaseBranch})
	}
	return v, nil
}

// Rename changes a task's title (any status) and returns the updated task.
// The title is trimmed and its space runs collapsed; an empty title or one
// with control characters is rejected. Only the title changes: the slug,
// branch atl/<slug>, tmux session and dirs keep the original name. An open
// task's generated CLAUDE.md (if present) is rewritten with the new title;
// failing that is a warning, the rename stands.
func (a *App) Rename(ctx context.Context, ref, title string) (*model.Task, error) {
	title, err := model.NormalizeTitle(title)
	if err != nil {
		return nil, err
	}
	t, err := a.Store.ResolveTask(ctx, ref)
	if err != nil {
		return nil, err
	}
	if err := a.Store.UpdateTaskTitle(ctx, t.ID, title); err != nil {
		return nil, err
	}
	if nt, err := a.Store.GetTask(ctx, t.ID); err == nil {
		t = nt
	} else {
		t.Title = title
	}
	if t.Status.Open() {
		if err := a.rewriteClaudeMD(ctx, t.ID); err != nil {
			a.warnf(ctx, "task %s renamed but CLAUDE.md not updated: %v", t.Slug, err)
		}
	}
	return t, nil
}

// rewriteClaudeMD regenerates an open task's CLAUDE.md from the DB if the
// file exists (it is never created here: a close removes it). It holds
// the per-task lock so it cannot interleave with AddRepos' rewrite or with
// a close (which runs under the lock, so a rewrite waiting for it then sees
// the task closed). It never creates the task dir either:
// a task dir that is gone is an error, which Rename reports as a warning.
func (a *App) rewriteClaudeMD(ctx context.Context, id int64) error {
	unlock, err := a.lockTask(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	t, err := a.Store.GetTask(ctx, id)
	if err != nil {
		return err
	}
	if !t.Status.Open() {
		return nil
	}
	dir := a.Paths.TaskDir(t.Slug)
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("task dir %s is gone", dir)
	} else if err != nil {
		return err
	}
	// Every harness's instructions file atl owns (CLAUDE.md first; AGENTS.md
	// only if atl wrote it). The task dir is the task's to write: a symlink
	// in place of CLAUDE.md is replaced, not written through.
	return a.rewriteOwnInstructions(t)
}

// beforeClaudeMDRewrite, if set (tests only), runs in rewriteOwnInstructions
// (rename, add, rm) between its checks and the write of CLAUDE.md.
var beforeClaudeMDRewrite func(dir string)

// rwScope is what closeWorktrees acts on: the task's rw repos that only
// accepts (all if nil); op names the operation in the hints of its errors
// and removeWorktrees' ("use --force to <op> and leave it alone").
type rwScope struct {
	only func(model.TaskRepo) bool
	op   string
}

// has reports whether rw repo r is in s.
func (s rwScope) has(r model.TaskRepo) bool {
	return r.Mode == model.ModeRW && (s.only == nil || s.only(r))
}

// closeWorktree is the rw worktree of a repo being removed from a task.
type closeWorktree struct {
	name, repo, path string
	missing          bool // its dir was deleted by hand: only pruned
	// Its dir has no .git (gitx.ErrNoGitLink): a removal that stopped part
	// way, or a .git deleted by hand. git can tell nothing of what is in
	// it, so once the HEAD registered for it is checked for commits on no
	// branch, it is pruned, and its dir deleted only with force.
	leftover bool
}

// closeWorktrees returns the rw worktrees (of scope s) of task t to remove,
// after the checks that must pass before any is removed: no commits that only HEAD reaches (even with force) and,
// unless force, no uncommitted changes. A repo whose path is no longer a
// worktree of its clone is an error, or with force a warning and left out;
// a directory with no .git, a leftover (see closeWorktree).
func (a *App) closeWorktrees(ctx context.Context, t *model.Task, force bool, s rwScope) ([]closeWorktree, error) {
	var wts []closeWorktree
	for _, r := range t.Repos {
		if !s.has(r) {
			continue
		}
		// What is not a worktree of the repo's clone any more (a symlink
		// the task put there, say) is left alone: git would act on
		// whatever it names.
		p, cerr := a.checkWorktree(ctx, t, r)
		missing := errors.Is(cerr, os.ErrNotExist)
		if errors.Is(cerr, gitx.ErrNoGitLink) {
			wts = append(wts, closeWorktree{name: r.Name, repo: a.Paths.RepoPath(r.Name), path: p, leftover: true})
			continue
		}
		if cerr != nil && !missing {
			if !force {
				return nil, fmt.Errorf("task %s: repo %s: %w (use --force to %s and leave it alone)", t.Slug, r.Name, cerr, s.op)
			}
			a.warnf(ctx, "repo %s: %v; left alone", r.Name, cerr)
			continue
		}
		wts = append(wts, closeWorktree{name: r.Name, repo: a.Paths.RepoPath(r.Name), path: p, missing: missing})
	}
	// Commits only HEAD reaches (detached HEAD, stopped rebase) would be
	// lost with the worktree; --force never discards commits.
	var orphans []string
	checked := wts[:0:0]
	for _, w := range wts {
		if w.leftover {
			// Its HEAD is still registered in the clone, and goes with the
			// registration: what it alone reaches is checked there.
			n, heads, err := gitx.LeftoverOrphanCommits(ctx, w.repo, w.path)
			if err != nil {
				if !force {
					return nil, fmt.Errorf("task %s: repo %s: %s has no .git and its HEAD cannot be checked for commits "+
						"on no branch: %w (use --force to %s and leave it alone)", t.Slug, w.name, w.path, err, s.op)
				}
				a.warnf(ctx, "repo %s: %s has no .git and its HEAD cannot be checked: %v; left alone", w.name, w.path, err)
				continue
			}
			if n > 0 {
				orphans = append(orphans, fmt.Sprintf("%s: %s has no .git, and the HEAD still registered for it (%s) has "+
					"%d commit(s) not on any branch (git -C %s branch <name> %s)",
					w.name, w.path, strings.Join(heads, ", "), n, w.repo, heads[0]))
			}
			checked = append(checked, w)
			continue
		}
		checked = append(checked, w)
		if w.missing {
			continue
		}
		n, err := gitx.OrphanCommits(ctx, w.path)
		if err != nil {
			if !force {
				return nil, fmt.Errorf("task %s: repo %s: %w (use --force to remove anyway)", t.Slug, w.name, err)
			}
			a.warnf(ctx, "repo %s: %v", w.name, err)
			continue
		}
		if n > 0 {
			orphans = append(orphans, fmt.Sprintf("%s: HEAD has %d commit(s) not on any branch", w.name, n))
		}
	}
	if len(orphans) > 0 {
		return nil, fmt.Errorf("task %s: %s (detached HEAD or rebase in progress); put them on a branch first",
			t.Slug, strings.Join(orphans, "; "))
	}
	if !force {
		var dirty []string
		for _, w := range wts {
			if w.missing || w.leftover {
				continue
			}
			d, err := gitx.IsDirty(ctx, w.path)
			if err != nil {
				return nil, fmt.Errorf("task %s: repo %s: %w (use --force to remove anyway)", t.Slug, w.name, err)
			}
			if d {
				dirty = append(dirty, w.name)
			}
		}
		if len(dirty) > 0 {
			return nil, fmt.Errorf("task %s has uncommitted changes in %s; commit or stash them, or use --force to discard",
				t.Slug, strings.Join(dirty, ", "))
		}
	}
	return checked, nil
}

// removeWorktrees removes the worktrees wts of task t, once nothing of the
// task runs any more, and returns those it removed. Without force the first
// failure is returned; with force failures are warnings.
func (a *App) removeWorktrees(ctx context.Context, t *model.Task, wts []closeWorktree, force bool, op string) ([]closeWorktree, error) {
	var removed []closeWorktree
	for _, w := range wts {
		if w.leftover {
			// Nothing is run there, nor followed (gitx.RemoveLeftover).
			// Its registrations go, which frees the branch; what is left
			// in it is kept unless force, as what git cannot vouch for.
			if err := gitx.RemoveLeftover(w.repo, w.path, force); err != nil {
				a.warnf(ctx, "repo %s: %v%s", w.name, err, notOursHint(err))
			} else if !force {
				a.warnf(ctx, "repo %s: %s is not a worktree any more (no .git: a removal that stopped part way?); "+
					"kept what is in it, delete it yourself", w.name, w.path)
			}
			removed = append(removed, w)
			continue
		}
		// Again, now that nothing of the task runs any more: what it left
		// there last is what git would remove.
		if err := gitx.CheckWorktree(ctx, w.path, w.repo); err != nil && !errors.Is(err, os.ErrNotExist) {
			if !force {
				return nil, fmt.Errorf("task %s: repo %s: %w (use --force to %s and leave it alone)", t.Slug, w.name, err, op)
			}
			a.warnf(ctx, "repo %s: %v; left alone", w.name, err)
			continue
		}
		if err := gitx.RemoveWorktree(ctx, w.repo, w.path, force); err != nil {
			if errors.Is(err, nofollow.ErrNotEmptiable) {
				// Nothing was removed: the worktree is as it was.
				if !force {
					return nil, fmt.Errorf("task %s: repo %s: %w%s, then %s again", t.Slug, w.name, err, notOursHint(err), op)
				}
				a.warnf(ctx, "repo %s: left its worktree: %v%s", w.name, err, notOursHint(err))
				continue
			}
			if !force {
				return nil, fmt.Errorf("task %s: repo %s: %w", t.Slug, w.name, err)
			}
			a.warnf(ctx, "remove worktree %s: %v", w.path, err)
			continue
		}
		removed = append(removed, w)
	}
	return removed, nil
}

// notOursHint is what to say after err when it is a directory atl may not
// empty (nofollow.ErrNotEmptiable), else "".
func notOursHint(err error) string {
	if !errors.Is(err, nofollow.ErrNotEmptiable) {
		return ""
	}
	return "; likely made in a container run as root: remove it with sudo " +
		"(and run such containers as your user)"
}

// beforeBranchDelete, if set (tests only), runs in cleanupBranch between the
// unique-commit check and the delete.
var beforeBranchDelete func(repo, branch string)

// cleanupBranch deletes the task branch in the canonical repo after its
// worktree was removed, but only when no commits on it would be lost: every
// commit on it must be reachable from another local branch or a
// remote-tracking ref (local refs only; nothing is fetched). Otherwise the
// branch is kept. The tip is read before the check and the delete is a
// compare-and-delete against it, so a branch that moved meanwhile is kept. A
// missing branch is ignored; failures are warnings, never errors.
func (a *App) cleanupBranch(ctx context.Context, name, repo, branch string) {
	ok, err := gitx.RefExists(ctx, repo, "refs/heads/"+branch)
	if err != nil {
		a.warnf(ctx, "branch %s in %s: %v", branch, name, err)
		return
	}
	if !ok {
		return
	}
	tip, err := gitx.RevParse(ctx, repo, "refs/heads/"+branch)
	if err != nil {
		a.warnf(ctx, "kept branch %s in %s: %v", branch, name, err)
		return
	}
	n, err := gitx.UniqueCommitsAt(ctx, repo, branch, tip)
	if err != nil {
		a.warnf(ctx, "kept branch %s in %s: %v", branch, name, err)
		return
	}
	if n > 0 {
		fmt.Fprintf(a.out(ctx), "kept branch %s in %s (%d unpushed commit(s))\n", branch, name, n)
		return
	}
	if beforeBranchDelete != nil {
		beforeBranchDelete(repo, branch)
	}
	if err := gitx.DeleteBranchIfAt(ctx, repo, branch, tip); err != nil {
		a.warnf(ctx, "delete branch %s in %s: %v", branch, name, err)
		return
	}
	fmt.Fprintf(a.out(ctx), "deleted branch %s in %s\n", branch, name)
}
