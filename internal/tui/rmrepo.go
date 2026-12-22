package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/andreujuanc/atelier/internal/app"
)

// Removing repos from a task: space in the `a` picker marks the task's
// repos for removal, and enter applies the picker. Removals are planned
// first (app.PlanRemove, the adds counted as repos left); one that deletes
// a worktree asks then, before anything changes, in the confirm dialog
// (confirmState with rm set), as a status change does: what each rw repo
// loses, and the "Delete these changes" box when that is work; ro repos
// alone go without asking. Then the adds and upgrades (AddRepos, as `a`
// always did), then the removals (one app.RemoveRepos). While things run
// in the task each call waits in the restart dialog.

// rmReq is the removal of an `a` picker's enter on task id: repos to add
// first, repos to remove, its plan once made, and what earlier steps of
// the same enter did (for the status line).
type rmReq struct {
	id    int64
	slug  string
	add   []app.RepoArg // to add (or upgrade) before removing; done once added is set
	repos []app.RepoArg // to remove, with their mode in the task
	plan  *app.RemovePlan
	keys  int  // Model.keys as it was asked
	force bool // confirmed with what work it deletes (RemoveOpts.Force)
	// added, removed and restarted: what this enter did so far.
	added, removed []app.RepoArg
	restarted      int
}

// rmPlanMsg ends the PlanRemove of rmReq req.
type rmPlanMsg struct {
	req  rmReq
	plan *app.RemovePlan
	err  error
}

// rmDoneMsg ends a RemoveRepos call of rmReq req (forceRestart: the
// restart forced).
type rmDoneMsg struct {
	req          rmReq
	forceRestart bool
	res          *app.RemoveResult
	err          error
}

// repoNames is the names of repos.
func repoNames(repos []app.RepoArg) []string {
	out := make([]string, len(repos))
	for i, r := range repos {
		out[i] = r.Name
	}
	return out
}

// applyPicker applies the `a` picker p of task t, confirmed: refuses (the
// picker stays open) to leave the task without a repo; else plans the
// removals, if any, then adds, then removes.
func (m *Model) applyPicker(t *app.TaskView, p *picker) tea.Cmd {
	slug := t.Task.Slug
	if p.leavesNone() {
		p.msg = "a task keeps at least one repo"
		m.setStatusErr("remove: "+slug+" would have no repo left (a task keeps at least one); close it with d or c instead", true)
		return nil
	}
	m.picker, m.pickTask, m.mode = nil, nil, modeNormal
	add, rm := p.selection(), p.removals()
	if len(add) == 0 && len(rm) == 0 {
		m.setStatus("nothing selected; repos unchanged")
		return nil
	}
	if m.refuseBusy(t.Task.ID) {
		return nil
	}
	if len(rm) == 0 {
		return m.addRun(t.Task.ID, slug, add, false, nil)
	}
	return m.planRemove(rmReq{keys: m.keys, id: t.Task.ID, slug: slug, add: add, repos: rm})
}

// planRemove plans q's removal in the background, its adds counted as
// repos left (rmPlanned takes it from there).
func (m *Model) planRemove(q rmReq) tea.Cmd {
	m.busy[q.id] = "check " + q.slug
	be, ctx := m.be, m.ctx
	return func() tea.Msg {
		p, err := be.PlanRemove(ctx, q.slug, repoNames(q.repos), len(q.add))
		return rmPlanMsg{req: q, plan: p, err: err}
	}
}

// rmStart runs q, planned and confirmed: its adds first, if any, then its
// removal.
func (m *Model) rmStart(q rmReq) tea.Cmd {
	if len(q.add) > 0 {
		return m.addRun(q.id, q.slug, q.add, false, &q)
	}
	return m.rmRun(q, false)
}

// addedThen goes on with q's removal once its adds are done (added, and
// restarted sessions).
func (m *Model) addedThen(q rmReq, added []app.RepoArg, restarted int) tea.Cmd {
	q.add, q.added, q.restarted = nil, added, restarted
	return m.rmRun(q, false)
}

// rmPlanned shows the dialog of a planned removal that asks first, or
// starts one that does not (rmStart).
func (m *Model) rmPlanned(msg rmPlanMsg) tea.Cmd {
	q := msg.req
	delete(m.busy, q.id)
	if msg.err != nil {
		m.rmFailed(q, msg.err)
		return m.reload()
	}
	q.plan = msg.plan
	if q.plan.Confirm() {
		m.showConfirm(&confirmState{id: q.id, slug: q.slug, rm: &q}, q.keys)
		return nil
	}
	return m.rmStart(q)
}

// rmRun runs RemoveRepos for q.
func (m *Model) rmRun(q rmReq, forceRestart bool) tea.Cmd {
	m.busy[q.id] = "remove " + summary(q.repos) + " from " + q.slug
	be, ctx := m.be, m.ctx
	return m.afterOut(func() tea.Msg {
		res, err := be.RemoveRepos(ctx, q.plan, app.RemoveOpts{Force: q.force, ForceRestart: forceRestart})
		return rmDoneMsg{req: q, forceRestart: forceRestart, res: res, err: err}
	})
}

// rmDone reports a removal: waits in the restart dialog while things run
// in the task, else says how it went.
func (m *Model) rmDone(msg rmDoneMsg) tea.Cmd {
	q := msg.req
	delete(m.busy, q.id)
	r := m.dialogFor(q.id)
	if r != nil && (!r.adding || r.kind() != "remove") {
		r = nil // not this dialog's call
	}
	if cmd, ok := m.restartBusy(r, msg.err, msg.forceRestart, "remove from "+q.slug, func(running []string) *restartState {
		return &restartState{id: q.id, slug: q.slug, repos: q.repos, running: running, rm: &q}
	}); ok {
		return cmd
	}
	if r != nil {
		m.closeRestart()
	}
	if msg.res != nil {
		q.removed = append(q.removed, msg.res.Removed...)
		q.restarted = max(q.restarted, msg.res.Restarted)
	}
	switch text := q.summary(); {
	case msg.err != nil:
		m.rmFailed(q, msg.err)
	case text != "":
		m.setOK(text)
	default:
		m.setStatus("remove from " + q.slug + ": nothing removed")
	}
	return m.reload()
}

// rmFailed says on the status line that q's removal failed with err, after
// what q did so far.
func (m *Model) rmFailed(q rmReq, err error) {
	e := "remove: " + firstLine(err.Error())
	if text := q.summary(); text != "" {
		e = text + "; " + e
	}
	m.setStatusErr(e, true)
}

// summary is the status text of what q did so far: "added a(rw), removed
// b(ro) in slug; restarted 1 session(s)", "" for nothing.
func (q *rmReq) summary() string {
	var text string
	switch {
	case len(q.added) > 0 && len(q.removed) > 0:
		text = "added " + summary(q.added) + ", removed " + summary(q.removed) + " in " + q.slug
	case len(q.added) > 0:
		text = "added " + summary(q.added) + " to " + q.slug
	case len(q.removed) > 0:
		text = "removed " + summary(q.removed) + " from " + q.slug
	default:
		return ""
	}
	if q.restarted > 0 {
		text += fmt.Sprintf("; restarted %d session(s)", q.restarted)
	}
	return text
}

// aborted is the status text when q's dialog is given up on.
func (q *rmReq) aborted() string {
	if len(q.added) > 0 || len(q.removed) > 0 {
		return "remove " + strings.Join(repoNames(q.repos), " ") + " from " + q.slug + " aborted"
	}
	return "remove from " + q.slug + " aborted; nothing changed"
}
