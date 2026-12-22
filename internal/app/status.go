package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/andreujuanc/atelier/internal/gitx"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/nofollow"
	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/textutil"
	"github.com/andreujuanc/atelier/internal/tmux"

	"golang.org/x/sys/unix"
)

// transition is what a change of a task's status does besides setting it.
type transition int

const (
	// unchanged: the task has that status already.
	unchanged transition = iota
	// statusOnly: active ↔ review, out of backlog, done ↔ cancelled.
	statusOnly
	// park: active or review → backlog. The sessions end (resumable) and
	// what the task has on Docker goes; its worktrees, branch and task dir
	// stay.
	park
	// closing: open → done or cancelled. Everything of the task goes but
	// its record and its sessions' transcripts.
	closing
	// reopening: done or cancelled → open: new worktrees, a free port
	// offset.
	reopening
)

func transitionOf(from, to model.Status) transition {
	switch {
	case from == to:
		return unchanged
	case from.Open() && !to.Open():
		return closing
	case !from.Open() && to.Open():
		return reopening
	case to == model.StatusBacklog:
		return park
	}
	return statusOnly
}

// RepoLoss is what deleting the worktree and the task branch of an rw repo
// of a task loses (repoLoss).
type RepoLoss struct {
	Repo string
	// Uncommitted counts the worktree's files with uncommitted changes,
	// the untracked files git does not ignore included.
	Uncommitted int
	// Unpushed counts the commits of the task branch that no other branch
	// nor remote-tracking ref has, those only the worktree's HEAD has (a
	// detached HEAD), and those of its checked-out submodules no
	// remote-tracking ref of theirs has (gitx.OrphanCommits).
	Unpushed int
}

// Lost reports whether deleting the repo's worktree and branch loses work.
func (l RepoLoss) Lost() bool { return l.Uncommitted > 0 || l.Unpushed > 0 }

// String is l as one short line, counts only: "12 uncommitted files · 3
// unpushed commits".
func (l RepoLoss) String() string {
	var parts []string
	if l.Uncommitted > 0 {
		parts = append(parts, count(l.Uncommitted, "uncommitted file"))
	}
	if l.Unpushed > 0 {
		parts = append(parts, count(l.Unpushed, "unpushed commit"))
	}
	if len(parts) == 0 {
		return "nothing uncommitted or unpushed"
	}
	return strings.Join(parts, " · ")
}

// count is n (with thousands separators) and noun, plural unless n is 1.
func count(n int, noun string) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	if n != 1 {
		noun += "s"
	}
	return s + " " + noun
}

// repoLoss counts what deleting the worktree and the task branch of rw
// repo r of task t loses (RepoLoss), git listing no file it ignores. A
// worktree that is gone (or an emptyLeftover in its place) has nothing
// uncommitted; one that git cannot check (gitx.CheckWorktree:
// not a directory, no .git, its registration lost,
// another repo's) is an error that names the repo and its path, and says
// how to go on (atl repair, or deleting it by hand). If the clone is gone
// (cloneGone), a worktree gone too loses nothing, and one still there is an
// error. Nothing is removed.
func (a *App) repoLoss(ctx context.Context, t *model.Task, r model.TaskRepo) (RepoLoss, error) {
	l := RepoLoss{Repo: r.Name}
	clone := a.Paths.RepoPath(r.Name)
	wt, err := a.checkWorktree(ctx, t, r)
	if err != nil && emptyLeftover(wt) {
		err = fs.ErrNotExist
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if a.cloneGone(r.Name) {
			return l, nil
		}
	case err != nil && a.cloneGone(r.Name):
		return l, fmt.Errorf("repo %s: its clone %s is gone, so its worktree %s cannot be checked: put the clone back, or move what you need out of the worktree and delete it, then try again", r.Name, clone, wt)
	case err != nil:
		return l, fmt.Errorf("repo %s: its worktree %s cannot be checked: %w; if git lost its registration, %s repair %s registers it again; else move what you need out of it and delete it, then try again", r.Name, wt, err, a.AtlCommand(), t.Slug)
	default:
		if l.Uncommitted, err = gitx.UncommittedFiles(ctx, wt); err != nil {
			return l, fmt.Errorf("repo %s: its worktree %s cannot be checked: %w", r.Name, wt, err)
		}
		if l.Unpushed, err = gitx.OrphanCommits(ctx, wt); err != nil {
			return l, fmt.Errorf("repo %s: its worktree %s cannot be checked: %w", r.Name, wt, err)
		}
	}
	tip, err := branchTip(ctx, clone, t.Branch)
	if err != nil || tip == "" {
		return l, err
	}
	n, err := gitx.UniqueCommitsAt(ctx, clone, t.Branch, tip)
	if err != nil {
		return l, fmt.Errorf("repo %s: branch %s: %w", r.Name, t.Branch, err)
	}
	l.Unpushed += n
	return l, nil
}

// cloneGone reports whether nothing is at the path of repo name's clone,
// while the repos dir is there (one that is not, say not mounted, tells
// nothing about the clone).
func (a *App) cloneGone(name string) bool {
	if _, err := os.Lstat(a.Paths.RepoPath(name)); !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	fi, err := os.Stat(a.Paths.Repos)
	return err == nil && fi.IsDir()
}

// branchTip returns the commit of local branch branch in clone, "" if it
// has none.
func branchTip(ctx context.Context, clone, branch string) (string, error) {
	ok, err := gitx.RefExists(ctx, clone, "refs/heads/"+branch)
	if err != nil || !ok {
		return "", err
	}
	return gitx.RevParse(ctx, clone, "refs/heads/"+branch)
}

// repoLosses is repoLoss for every rw repo of repos, repos of t.
func (a *App) repoLosses(ctx context.Context, t *model.Task, repos []model.TaskRepo) ([]RepoLoss, error) {
	var out []RepoLoss
	for _, r := range repos {
		if r.Mode != model.ModeRW {
			continue
		}
		l, err := a.repoLoss(ctx, t, r)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, nil
}

// beyond describes each of losses that deletable does not cover: more
// uncommitted files or unpushed commits in its repo than deletable has
// for it (none, for a repo it lacks).
func beyond(losses, deletable []RepoLoss) []string {
	var out []string
	for _, l := range losses {
		var ok RepoLoss
		for _, d := range deletable {
			if d.Repo == l.Repo {
				ok = d
			}
		}
		if l.Uncommitted <= ok.Uncommitted && l.Unpushed <= ok.Unpushed {
			continue
		}
		s := l.Repo + ": " + l.String()
		if ok.Lost() {
			s += " (confirmed: " + ok.String() + ")"
		}
		out = append(out, s)
	}
	return out
}

// checkLosses counts again what deleting the worktrees and the task branch
// of the rw repos of repos (repos of t) loses (repoLosses), and refuses a
// loss that deletable does not cover (beyond), naming it.
func (a *App) checkLosses(ctx context.Context, t *model.Task, repos []model.TaskRepo, deletable []RepoLoss) error {
	losses, err := a.repoLosses(ctx, t, repos)
	if err != nil {
		return err
	}
	if lost := beyond(losses, deletable); len(lost) > 0 {
		return errors.New(strings.Join(lost, "; "))
	}
	return nil
}

// StatusPlan is what changing a task's status to To does, found by
// PlanStatus without changing anything; ChangeStatus carries it out.
type StatusPlan struct {
	Task model.Task
	To   model.Status
	// Sessions are the live sessions and Containers the names of the
	// running containers that moving to backlog or closing ends.
	Sessions   []model.Session
	Containers []string
	// Repos is, for a close, what each rw repo loses (RepoLoss).
	Repos []RepoLoss
	// dockerTag is the task's Docker tag (LabelTask) when the change
	// removes what carries it: "" if it does not, or the task never ran
	// with the sandbox on.
	dockerTag string
}

// PlanStatus finds what changing task ref's status to `to` does
// (StatusPlan): for a move to backlog and a close, what runs in the task
// (PlanRelease at ReleaseDocker); for a close, what each rw repo would
// lose (repoLoss: an error for a worktree git cannot check, which keeps
// the task from closing). It changes nothing.
func (a *App) PlanStatus(ctx context.Context, ref string, to model.Status) (*StatusPlan, error) {
	if !to.Valid() {
		return nil, fmt.Errorf("invalid status %q", to)
	}
	t, err := a.Store.ResolveTask(ctx, ref)
	if err != nil {
		return nil, err
	}
	p := &StatusPlan{Task: *t, To: to}
	switch p.transition() {
	case park, closing:
	default:
		return p, nil
	}
	rp, err := a.PlanRelease(ctx, t, ReleaseDocker, ReleaseOpts{EndTmux: true})
	if err != nil {
		return nil, err
	}
	p.Sessions, p.Containers, p.dockerTag = rp.Sessions, rp.Running, rp.dockerTag
	if p.transition() == closing {
		if p.Repos, err = a.repoLosses(ctx, t, t.Repos); err != nil {
			return nil, fmt.Errorf("task %s cannot be closed: %w", t.Slug, err)
		}
	}
	return p, nil
}

func (p *StatusPlan) transition() transition { return transitionOf(p.Task.Status, p.To) }

// Confirm reports whether the user confirms p before ChangeStatus: a close
// always, a move to backlog when something runs in the task.
func (p *StatusPlan) Confirm() bool {
	switch p.transition() {
	case closing:
		return true
	case park:
		return len(p.Sessions) > 0 || len(p.Containers) > 0
	}
	return false
}

// NeedsForce reports whether p is a close that deletes uncommitted changes
// or unpushed commits: ChangeStatus refuses it without force.
func (p *StatusPlan) NeedsForce() bool { return anyLost(p.Repos) }

// anyLost reports whether any of losses loses work.
func anyLost(losses []RepoLoss) bool {
	for _, l := range losses {
		if l.Lost() {
			return true
		}
	}
	return false
}

// Question is what the user is asked to confirm p.
func (p *StatusPlan) Question() string {
	if p.transition() == closing {
		return fmt.Sprintf("Close %q as %s?", p.Task.Title, p.To)
	}
	return fmt.Sprintf("Move %q to %s?", p.Task.Title, p.To)
}

// Lines say, short, what p ends and deletes, a line each: the sessions;
// what carries the task's Docker tag; for a close, the worktrees, branch
// and task dir.
func (p *StatusPlan) Lines() []string {
	var lines []string
	if len(p.Sessions) > 0 {
		lines = append(lines, endLine(p.Sessions, p.transition() == park))
	}
	if p.dockerTag != "" {
		lines = append(lines, "remove its Docker containers, volumes, networks and images")
	}
	if p.transition() == closing {
		lines = append(lines, "delete its worktrees, branch and task dir")
	}
	return lines
}

// endLine is a plan's line for ending sessions, which says they can be
// resumed if resumable.
func endLine(sessions []model.Session, resumable bool) string {
	names := make([]string, len(sessions))
	for i, s := range sessions {
		names[i] = sessionName(s)
	}
	line := "end " + count(len(sessions), "session") + ": " + strings.Join(names, ", ")
	if resumable {
		line += " (they can be resumed)"
	}
	return line
}

// RepoLines are, for a close, a line per rw repo with what it loses
// (RepoLoss), the names padded so that they line up.
func (p *StatusPlan) RepoLines() []string { return repoLines(p.Repos) }

// repoLines is a line per repo of losses with what it loses, the names
// padded so that they line up.
func repoLines(losses []RepoLoss) []string {
	width := 0
	for _, l := range losses {
		width = max(width, len(l.Repo))
	}
	lines := make([]string, len(losses))
	for i, l := range losses {
		lines[i] = fmt.Sprintf("%-*s  %s", width, l.Repo, l)
	}
	return lines
}

// ChangeStatus carries out plan p, which the user has confirmed when
// p.Confirm(), on the task as it is now: a task whose status changed since
// the plan is refused, unchanged, as is the assistant (refuseAssistant).
// force lets a close delete the uncommitted changes and unpushed commits
// p shows, no more.
//
// Only the status changes between active and review, out of backlog and
// between done and cancelled. A move to backlog ends the task's sessions
// (park); a close removes everything of the task (closeTask); a reopen
// makes it anew (reopen). Each runs under the task's lock, a move to
// backlog and a close also under its launch lock (no session starts
// meanwhile), and refuses to run in a task container. A change that fails
// leaves the task with the status it had: run again, it goes on from where
// it stopped.
func (a *App) ChangeStatus(ctx context.Context, p *StatusPlan, force bool) error {
	tr := p.transition()
	if tr == unchanged {
		return nil
	}
	if err := a.refuseAssistant(&p.Task, p.To); err != nil {
		return err
	}
	unlock, err := a.lockTask(ctx, p.Task.ID)
	if err != nil {
		return err
	}
	defer unlock()
	if tr == park || tr == closing {
		unlockLaunches, err := a.lockLaunches(ctx, p.Task.ID)
		if err != nil {
			return err
		}
		defer unlockLaunches()
	}
	t, err := a.Store.GetTask(ctx, p.Task.ID)
	if err != nil {
		return err
	}
	if t.Status != p.Task.Status {
		return fmt.Errorf("task %s is %s now, no longer %s: nothing changed", t.Slug, t.Status, p.Task.Status)
	}
	switch tr {
	case park:
		err = a.park(ctx, t)
	case closing:
		var deletable []RepoLoss
		if force {
			deletable = p.Repos
		}
		err = a.closeTask(ctx, t, p.To, deletable)
	case reopening:
		err = a.reopen(ctx, t, p.To)
	default:
		return a.Store.SetTaskStatus(ctx, t.ID, p.To)
	}
	if err != nil {
		// Not always the status it had: sessions a failed stop resumed
		// moved a task in backlog to active (resumeSessions).
		now := t.Status
		if got, gerr := a.Store.GetTask(context.WithoutCancel(ctx), t.ID); gerr == nil {
			now = got.Status
		}
		return fmt.Errorf("task %s → %s: %w (it is %s)", t.Slug, p.To, err, now)
	}
	return nil
}

// progress tells of a step of a status change of task t made with ctx
// (out).
func (a *App) progress(ctx context.Context, t *model.Task, step string) {
	fmt.Fprintf(a.out(ctx), "%s: %s\n", t.Slug, step)
}

// park moves open task t to backlog: it is released at ReleaseDocker, its
// tmux session included (its sessions end, resumable, and what it has on
// Docker goes), then its status is set.
func (a *App) park(ctx context.Context, t *model.Task) error {
	if err := outsideSandbox("move a task to backlog"); err != nil {
		return err
	}
	if err := a.release(ctx, t, ReleaseDocker, ReleaseOpts{EndTmux: true}, nil); err != nil {
		return err
	}
	return a.Store.SetTaskStatus(ctx, t.ID, model.StatusBacklog)
}

// closeTask closes open task t as `to`. It is released at ReleaseDocker,
// its tmux session included. Its sessions end first (endSessions: stopped,
// resumable while the close is not through); then, with nothing of the
// task running, what each rw repo would lose is counted again
// (checkLosses, release's check): a loss beyond what deletable allows (the
// plan's losses, confirmed with force) stops the close, as does a
// worktree git cannot check. From there the close runs to its end
// even if ctx is cancelled: what it has on Docker goes (removeSandbox),
// then its worktrees, its branch in each rw repo's clone and its task dir
// (removeTaskDir), and the status is set last, which frees its port
// offset. Each step skips what is gone already, so running the close
// again after a failure finishes it. Once closed, its sessions are ended
// and its Claude and Antigravity dirs pruned to the transcripts
// (pruneConfigDirs).
func (a *App) closeTask(ctx context.Context, t *model.Task, to model.Status, deletable []RepoLoss) error {
	if err := outsideSandbox("close a task"); err != nil {
		return err
	}
	check := func(ctx context.Context) error {
		if err := a.checkLosses(ctx, t, t.Repos, deletable); err != nil {
			return fmt.Errorf("%w; nothing was deleted (its sessions are stopped: %s resume %s resumes them)",
				err, a.AtlCommand(), t.Slug)
		}
		return nil
	}
	if err := a.release(ctx, t, ReleaseDocker, ReleaseOpts{EndTmux: true}, check); err != nil {
		return err
	}
	ctx = context.WithoutCancel(ctx)
	a.progress(ctx, t, "delete its worktrees and branch "+t.Branch)
	for _, r := range t.Repos {
		if r.Mode != model.ModeRW {
			continue
		}
		if err := a.deleteWorktree(ctx, t, r.Name); err != nil {
			return err
		}
	}
	a.progress(ctx, t, "delete its task dir")
	if err := a.removeTaskDir(t); err != nil {
		return err
	}
	if err := a.Store.SetTaskStatus(ctx, t.ID, to); err != nil {
		return err
	}
	sessions, err := a.Store.ListSessions(ctx, t.ID)
	if err != nil {
		a.warnf(ctx, "task %s: %v", t.Slug, err)
	}
	for _, s := range sessions {
		if s.State != model.StateEnded {
			if _, err := a.Store.SetStateIf(ctx, s.ID, s.State, model.StateEnded, a.now()); err != nil {
				a.warnf(ctx, "session %s: %v", sessionName(s), err)
			}
		}
	}
	a.pruneConfigDirs(ctx, t)
	return nil
}

// emptyLeftover reports whether wt is an empty directory (not a symlink to
// one): what a deletion killed after the worktree's .git went leaves, and
// counted as gone.
func emptyLeftover(wt string) bool {
	d, err := nofollow.Open(wt)
	if err != nil {
		return false
	}
	defer d.Close()
	names, err := d.ReadDirNames(".")
	return err == nil && len(names) == 0
}

// deleteWorktree deletes the worktree of rw repo name of task t, with what
// is in it, and the task branch in the repo's clone. What is gone already
// is skipped, the clone included (cloneGone); an emptyLeftover is removed
// first, as gone.
func (a *App) deleteWorktree(ctx context.Context, t *model.Task, name string) error {
	clone, wt := a.Paths.RepoPath(name), a.Paths.WorktreePath(t.Slug, name)
	// rmdir: only an empty directory goes, and no symlink is followed.
	if emptyLeftover(wt) {
		if err := unix.Rmdir(wt); err != nil {
			return fmt.Errorf("repo %s: %w", name, err)
		}
	}
	if _, err := os.Lstat(wt); errors.Is(err, fs.ErrNotExist) && a.cloneGone(name) {
		a.progress(ctx, t, "repo "+name+": its clone "+clone+" is gone: no branch deleted")
		return nil
	}
	if err := gitx.RemoveWorktree(ctx, clone, wt, true); err != nil {
		return fmt.Errorf("repo %s: %w%s", name, err, notOursHint(err))
	}
	tip, err := branchTip(ctx, clone, t.Branch)
	if err != nil {
		return fmt.Errorf("repo %s: %w", name, err)
	}
	if tip == "" {
		return nil
	}
	if err := gitx.DeleteBranch(ctx, clone, t.Branch); err != nil {
		return fmt.Errorf("repo %s: %w", name, err)
	}
	return nil
}

// endSessions ends the sessions of t for a release (closeSessions: its
// container is closed first, as how says, then their windows; each is
// stopped, so it can be resumed), and then, if endTmux, the task's tmux
// session with whatever else runs in it.
func (a *App) endSessions(ctx context.Context, t *model.Task, how containerClose, endTmux bool) error {
	if _, err := a.closeSessions(ctx, t, how); err != nil {
		return err
	}
	if !endTmux {
		return nil
	}
	if err := a.Tmux.KillSession(ctx, tmux.SessionName(t.Slug)); err != nil {
		return fmt.Errorf("kill tmux session %s: %w", tmux.SessionName(t.Slug), err)
	}
	return nil
}

// onDocker reports whether task t may have something on Docker: the
// sandbox is on, or the task has a run dir (it ran while it was).
func (a *App) onDocker(t *model.Task) bool {
	return a.Sandbox != nil || fileExists(a.Paths.RunDir(t.Slug))
}

// removeSandbox removes what task t has on Docker, when it may have
// something there (onDocker): its gate first (no container of the task
// makes another meanwhile), then its container and everything that
// carries its Docker tag (sandbox.Cleanup), then its run dir and the
// gate's log. Its error is that of the first step that failed.
func (a *App) removeSandbox(ctx context.Context, t *model.Task) error {
	if !a.onDocker(t) {
		return nil
	}
	a.progress(ctx, t, "remove what it has on Docker")
	runDir := a.Paths.RunDir(t.Slug)
	if err := sandbox.StopAndWait(runDir, 15*time.Second); err != nil {
		return fmt.Errorf("stop its gate: %w", err)
	}
	if err := sandbox.Cleanup(ctx, a.docker(), a.sandboxID(t)); err != nil {
		return fmt.Errorf("remove what it has on Docker: %w", err)
	}
	if err := os.RemoveAll(runDir); err != nil {
		return err
	}
	if err := os.Remove(a.gateLog(t)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// pruneConfigDirs empties closed task t's Claude dir but for its
// transcripts (pruneClaudeDir) and its Antigravity dir but for its
// conversation logs (pruneAgyDir). When the conversations of its
// Antigravity sessions cannot be told, that dir is kept whole. Failures
// are warnings.
func (a *App) pruneConfigDirs(ctx context.Context, t *model.Task) {
	a.pruneClaudeDir(ctx, t)
	ids, err := a.agyConversationIDs(ctx, t)
	if err != nil {
		a.warnf(ctx, "task %s: cannot tell its Antigravity conversations (%v); kept %s whole", t.Slug, err, a.Paths.AgyDir(t.Slug))
		return
	}
	a.pruneAgyDir(ctx, t, ids)
}

// removeTaskDir deletes task t's dir and everything in it, following no
// symlink, once nothing in it is in the way (nofollow.CheckEmptiable: a
// directory a container made as root, say). A dir that is gone is no
// error.
func (a *App) removeTaskDir(t *model.Task) error {
	tasks, err := nofollow.Open(a.Paths.Tasks)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer tasks.Close()
	d, err := tasks.OpenDir(t.Slug)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	err = d.CheckEmptiable()
	d.Close()
	if err != nil {
		return fmt.Errorf("%w%s", err, notOursHint(err))
	}
	return tasks.RemoveAll(t.Slug)
}

// reopen brings closed task t back to the state of a new task with the
// open status to: for each rw repo a worktree on the task branch
// (reopenPlan), a free port offset (freePortOffset), CLAUDE.md and the
// settings (buildTaskDir). What a close by an older atl left on Docker is
// removed first (removeSandbox): the first session starts a new
// container. A worktree removed by hand is pruned before it is made
// again. If a step fails, what this call made is undone and the task
// stays closed.
func (a *App) reopen(ctx context.Context, t *model.Task, to model.Status) error {
	if err := outsideSandbox("reopen a task"); err != nil {
		return err
	}
	for _, r := range t.Repos {
		if err := checkRepo(ctx, r.Name, a.Paths.RepoPath(r.Name)); err != nil {
			return err
		}
	}
	plan, rebased, err := a.reopenPlan(ctx, t)
	if err != nil {
		return err
	}
	if err := a.removeSandbox(ctx, t); err != nil {
		return err
	}
	for _, c := range plan {
		if c.Keep {
			continue
		}
		// Registered still, but removed by hand: git refuses to add it
		// again until it is pruned.
		if err := gitx.RemoveWorktree(ctx, a.Paths.RepoPath(c.Repo.Name), a.Paths.WorktreePath(t.Slug, c.Repo.Name), false); err != nil {
			return fmt.Errorf("repo %s: prune worktrees: %w", c.Repo.Name, err)
		}
	}
	if t.PortOffset, err = a.freePortOffset(ctx); err != nil {
		return err
	}
	undo, err := a.buildTaskDir(ctx, t, plan, true)
	if err != nil {
		return err
	}
	if err := a.Store.ReopenTask(ctx, t.ID, to, t.PortOffset, rebased); err != nil {
		undo()
		return err
	}
	return nil
}

// reopenPlan decides how reopen puts back the worktree of each rw repo of
// closed task t: a worktree there already, which a reopen killed part way
// made, is kept; a task branch the clone still has (made by such a
// reopen, or kept by an older atl's close) is checked out; otherwise a
// new task branch starts from the task's base (taskBase, after a fetch),
// which is set in t.Repos and the repo returned in rebased.
func (a *App) reopenPlan(ctx context.Context, t *model.Task) (plan []rwCheckout, rebased []model.TaskRepo, err error) {
	for i := range t.Repos {
		r := &t.Repos[i]
		if r.Mode != model.ModeRW {
			continue
		}
		clone := a.Paths.RepoPath(r.Name)
		wt := a.Paths.WorktreePath(t.Slug, r.Name)
		if _, err := os.Lstat(wt); err == nil {
			if err := gitx.CheckWorktree(ctx, wt, clone); err != nil {
				return nil, nil, fmt.Errorf("repo %s: %w; remove it first", r.Name, err)
			}
			plan = append(plan, rwCheckout{Repo: *r, Keep: true})
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, nil, fmt.Errorf("repo %s: %w", r.Name, err)
		}
		tip, err := branchTip(ctx, clone, t.Branch)
		if err != nil {
			return nil, nil, fmt.Errorf("repo %s: %w", r.Name, err)
		}
		if tip != "" {
			fmt.Fprintf(a.out(ctx), "repo %s: branch %s is still there (%s); the task goes on from it\n", r.Name, t.Branch, textutil.ShortSHA(tip))
			plan = append(plan, rwCheckout{Repo: *r, Existing: true})
			continue
		}
		if err := a.taskBase(ctx, r, t.Base, true, true); err != nil {
			return nil, nil, err
		}
		plan = append(plan, rwCheckout{Repo: *r, Start: r.BaseCommit})
		rebased = append(rebased, *r)
	}
	return plan, rebased, nil
}

// refuseAssistant refuses the assistant's change of task t's status to
// `to` (ForAssistant): a task's status is the user's to change.
func (a *App) refuseAssistant(t *model.Task, to model.Status) error {
	if !a.ForAssistant {
		return nil
	}
	return fmt.Errorf("task %s is %s: the assistant changes no task's status; ask the user to (atl status %s %s)", t.Slug, t.Status, t.Slug, to)
}
