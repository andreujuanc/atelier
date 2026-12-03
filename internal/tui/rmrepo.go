package tui

import (
	"errors"
	"fmt"
	"path/filepath"

	tea "charm.land/bubbletea/v2"

	"github.com/andreujuanc/atelier/internal/app"
	"github.com/andreujuanc/atelier/internal/model"
)

// Removing a repo from a task (`x`): a choice of the task's repos, then the
// confirm dialog (confirmState with rm set: what will be deleted, an rw
// repo's worktree and branch), then app.RemoveRepos. While things run in
// the task it waits in the restart dialog, as `a` does. A refusal for
// uncommitted changes asks again, now saying they will be deleted
// (confirming forces); any other refusal (commits on no branch, unpushed
// commits) is only shown: nothing forces it.

// rmReq is an `x` run: repo of task id, its worktree path and the task
// branch (for the dialog's text).
type rmReq struct {
	id           int64
	slug         string
	repo         app.RepoArg
	path, branch string
}

// rmDoneMsg ends a RemoveRepos call of an `x` run (discard: uncommitted
// changes discarded; forceRestart: the restart forced).
type rmDoneMsg struct {
	req                   rmReq
	discard, forceRestart bool
	res                   *app.RemoveResult
	err                   error
}

// repoNames is the names of repos.
func repoNames(repos []app.RepoArg) []string {
	out := make([]string, len(repos))
	for i, r := range repos {
		out[i] = r.Name
	}
	return out
}

// askRemoveRepo opens the choice of task t's repos for `x`.
func (m *Model) askRemoveRepo(t *app.TaskView) tea.Cmd {
	slug := t.Task.Slug
	if !t.Task.Status.Open() {
		m.setStatusErr(fmt.Sprintf("remove: task is closed (%s is %s)", slug, t.Task.Status), true)
		return nil
	}
	if len(t.Task.Repos) < 2 {
		m.setStatusErr("remove: "+slug+" has only one repo (a task keeps at least one); close it with d or c instead", true)
		return nil
	}
	dir := m.be.TaskDir(slug)
	var opts []choiceOpt
	reqs := map[string]rmReq{}
	for _, r := range t.Task.Repos {
		q := rmReq{id: t.Task.ID, slug: slug, repo: app.RepoArg{Name: r.Name, Mode: r.Mode}, branch: t.Task.Branch}
		desc := "read-only: nothing on disk is deleted"
		if r.Mode == model.ModeRW {
			q.path = filepath.Join(dir, r.Name)
			desc = "deletes its worktree " + q.path + " and branch " + t.Task.Branch
		}
		reqs[r.Name] = q
		opts = append(opts, choiceOpt{label: clean(r.Name) + " (" + string(r.Mode) + ")", desc: clean(desc), value: r.Name})
	}
	c := newChoice("Remove a repo from "+clean(slug), []string{"Which repo should the task stop using?"}, opts, "")
	c.back, c.cancel = modeNormal, "remove cancelled"
	c.do = func(name string) tea.Cmd {
		q := reqs[name]
		m.showConfirm(&confirmState{verb: "remove", id: q.id, slug: q.slug, rm: &q})
		return nil
	}
	m.choice, m.mode = c, modeChoice
	return nil
}

// rmRun runs RemoveRepos for q.
func (m *Model) rmRun(q rmReq, discard, forceRestart bool) tea.Cmd {
	m.busy[q.id] = "remove " + summary([]app.RepoArg{q.repo}) + " from " + q.slug
	be, ctx, flush := m.be, m.ctx, m.flushOut
	return func() tea.Msg {
		res, err := be.RemoveRepos(ctx, q.slug, []string{q.repo.Name}, app.RemoveOpts{Force: discard, ForceRestart: forceRestart})
		if flush != nil {
			flush() // RemoveRepos' output lines land before this result
		}
		return rmDoneMsg{req: q, discard: discard, forceRestart: forceRestart, res: res, err: err}
	}
}

// rmDone reports an `x` run: waits in the restart dialog while things run
// in the task, asks again (to discard them) after a refusal for
// uncommitted changes, else says how it went.
func (m *Model) rmDone(msg rmDoneMsg) tea.Cmd {
	q := msg.req
	delete(m.busy, q.id)
	r := m.dialogFor(q.id)
	if r != nil && (!r.adding || r.rm == nil) {
		r = nil // not this dialog's call
	}
	var busy *app.BusyError
	if errors.As(msg.err, &busy) && !msg.forceRestart {
		switch {
		case r != nil: // something started since the check: wait again
			r.adding, r.running = false, busy.Running
			if r.force {
				return m.dialogAdd(r)
			}
			return m.restartTick(r)
		case !m.canTakeOver():
			m.setStatusErr(firstLine("remove from "+q.slug+" not done: "+busy.Error()), true)
			return nil
		}
		m.restart = &restartState{id: q.id, slug: q.slug, repos: []app.RepoArg{q.repo}, running: busy.Running,
			rm: &q, discard: msg.discard}
		m.mode = modeRestart
		return m.restartTick(m.restart)
	}
	if r != nil {
		m.closeRestart()
	}
	var failed []error
	removed, restarted := false, 0
	if msg.res != nil {
		failed, removed, restarted = msg.res.Failed, len(msg.res.Removed) > 0, msg.res.Restarted
	}
	err := errors.Join(append(failed, msg.err)...)
	switch {
	case removed && err == nil:
		text := "removed " + summary([]app.RepoArg{q.repo}) + " from " + q.slug
		if restarted > 0 {
			text += fmt.Sprintf("; restarted %d session(s)", restarted)
		}
		m.setOK(text)
	case err != nil:
		m.setErr(fmt.Errorf("remove %s: %w", q.repo.Name, err))
		if !removed && !msg.discard && msg.err == nil && len(failed) == 1 && isDirtyErr(failed[0]) {
			// Changes the dialog did not show: ask again, now saying
			// they will be deleted. Never forced without that, and
			// never for commits (no other refusal is offered a force).
			m.showConfirm(&confirmState{verb: "remove", id: q.id, slug: q.slug, rm: &q, dirty: true})
			return nil
		}
	default:
		m.setStatus("remove " + q.repo.Name + ": nothing removed")
	}
	return m.reload()
}

// removeText is the head and the text of the confirm dialog of an `x`
// run (before the uncommitted-changes line and the box).
func (q *rmReq) removeText() (head, what string) {
	head = "Remove " + clean(summary([]app.RepoArg{q.repo})) + " from " + clean(q.slug) + "?"
	if q.repo.Mode == model.ModeRW {
		what = "This runs the project's teardown in it, then deletes its worktree " + clean(q.path) +
			" and branch " + clean(q.branch) + " in its clone (refused while the branch has commits that are " +
			"not pushed or on another branch). Files that are not committed cannot be recovered."
	} else {
		what = "It is read-only: nothing on disk is deleted."
	}
	return head, what + " Running sessions are restarted (closed and resumed) so that they no longer see it."
}
