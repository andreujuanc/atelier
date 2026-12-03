package tui

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/andreujuanc/atelier/internal/app"
	"github.com/andreujuanc/atelier/internal/model"
)

// Removing repos from a task: space in the `a` picker marks the task's
// repos for removal, and enter applies the picker: the adds and upgrades
// first (AddRepos, as `a` always did), then the removals (one
// app.RemoveRepos). Removing an rw repo asks first, in the confirm dialog
// (confirmState with rm set: which worktrees and branch are deleted); ro
// repos alone go without asking (nothing on disk is lost). While things run
// in the task each call waits in the restart dialog. A refusal for
// uncommitted changes asks again, now saying they will be deleted
// (confirming forces); any other refusal (commits on no branch, unpushed
// commits) is only shown: nothing forces it.

// rmReq is the removal of an `a` picker's enter on task id: repos to add
// first, repos to remove, the task dir and branch (for the dialog's text),
// and what earlier steps of the same enter did (for the status line).
type rmReq struct {
	id     int64
	slug   string
	add    []app.RepoArg // to add (or upgrade) before removing; done once added is set
	repos  []app.RepoArg // to remove, with their mode in the task
	dir    string        // the task dir: an rw repo's worktree is dir/<name>
	branch string
	// added, removed and restarted: what this enter did so far.
	added, removed []app.RepoArg
	restarted      int
}

// rmDoneMsg ends a RemoveRepos call of rmReq req (discard: uncommitted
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

// applyPicker applies the `a` picker p of task t, confirmed: refuses (the
// picker stays open) to leave the task without a repo; else adds, then
// removes, asking first when an rw repo goes.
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
	q := rmReq{id: t.Task.ID, slug: slug, add: add, repos: rm, dir: m.be.TaskDir(slug), branch: t.Task.Branch}
	for _, r := range rm {
		if r.Mode == model.ModeRW {
			m.showConfirm(&confirmState{verb: "remove", id: q.id, slug: slug, rm: &q})
			return nil
		}
	}
	return m.rmStart(q, false)
}

// rmStart runs q: its adds first, if any, then its removal.
func (m *Model) rmStart(q rmReq, discard bool) tea.Cmd {
	if len(q.add) > 0 {
		return m.addRun(q.id, q.slug, q.add, false, &q)
	}
	return m.rmRun(q, discard, false)
}

// addedThen goes on with q's removal once its adds are done (added, and
// restarted sessions).
func (m *Model) addedThen(q rmReq, added []app.RepoArg, restarted int) tea.Cmd {
	q.add, q.added, q.restarted = nil, added, restarted
	return m.rmRun(q, false, false)
}

// rmRun runs RemoveRepos for q.
func (m *Model) rmRun(q rmReq, discard, forceRestart bool) tea.Cmd {
	m.busy[q.id] = "remove " + summary(q.repos) + " from " + q.slug
	be, ctx, flush := m.be, m.ctx, m.flushOut
	return func() tea.Msg {
		res, err := be.RemoveRepos(ctx, q.slug, repoNames(q.repos), app.RemoveOpts{Force: discard, ForceRestart: forceRestart})
		if flush != nil {
			flush() // RemoveRepos' output lines land before this result
		}
		return rmDoneMsg{req: q, discard: discard, forceRestart: forceRestart, res: res, err: err}
	}
}

// rmDone reports a removal: waits in the restart dialog while things run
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
		m.restart = &restartState{id: q.id, slug: q.slug, repos: q.repos, running: busy.Running,
			rm: &q, discard: msg.discard}
		m.mode = modeRestart
		return m.restartTick(m.restart)
	}
	if r != nil {
		m.closeRestart()
	}
	var failed []error
	if msg.res != nil {
		failed = msg.res.Failed
		q.removed = append(q.removed, msg.res.Removed...)
		q.restarted = max(q.restarted, msg.res.Restarted)
	}
	// The repos refused for uncommitted changes alone.
	var dirty []app.RepoArg
	var errs []string
	for _, f := range failed {
		errs = append(errs, firstLine(f.Error()))
		for _, x := range q.repos {
			if strings.HasPrefix(f.Error(), x.Name+": ") && isDirtyErr(f) {
				dirty = append(dirty, x)
			}
		}
	}
	if msg.err != nil {
		errs = append(errs, firstLine(msg.err.Error()))
	}
	text := q.summary()
	switch {
	case len(errs) == 0 && text != "":
		m.setOK(text)
	case len(errs) > 0:
		e := "remove: " + strings.Join(errs, "; ")
		if text != "" {
			e = text + "; " + e
		}
		m.setStatusErr(e, true)
		if !msg.discard && msg.err == nil && len(dirty) > 0 {
			// Changes the dialog did not show: ask again, now saying
			// they will be deleted. Never forced without that, and
			// never for commits (no other refusal is offered a force).
			next := q
			next.repos = dirty
			m.showConfirm(&confirmState{verb: "remove", id: q.id, slug: q.slug, rm: &next, dirty: true})
		}
	default:
		m.setStatus("remove from " + q.slug + ": nothing removed")
	}
	return m.reload()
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

// removeText is the head and the text of q's confirm dialog (before the
// uncommitted-changes line and the box).
func (q *rmReq) removeText() (head, what string) {
	head = "Remove " + clean(summary(q.repos)) + " from " + clean(q.slug) + "?"
	var rw, paths, ro []string
	for _, r := range q.repos {
		if r.Mode == model.ModeRW {
			rw = append(rw, clean(r.Name))
			paths = append(paths, clean(filepath.Join(q.dir, r.Name)))
		} else {
			ro = append(ro, clean(r.Name))
		}
	}
	var parts []string
	if len(q.add) > 0 {
		parts = append(parts, "First "+clean(summary(q.add))+" is added.")
	}
	refused := " (refused while the branch has commits that are not pushed or on another branch). " +
		"Files that are not committed cannot be recovered."
	switch len(rw) {
	case 0:
	case 1:
		parts = append(parts, "This runs the project's teardown in "+rw[0]+", then deletes its worktree "+paths[0]+
			" and branch "+clean(q.branch)+" in its clone"+refused)
	default:
		parts = append(parts, "This runs the project's teardown in "+strings.Join(rw, ", ")+", then deletes their worktrees "+
			strings.Join(paths, ", ")+" and branch "+clean(q.branch)+" in each clone"+refused)
	}
	if len(ro) > 0 {
		parts = append(parts, "Read-only "+strings.Join(ro, ", ")+": nothing on disk is deleted.")
	}
	parts = append(parts, "Running sessions are restarted (closed and resumed) so that they no longer see them.")
	return head, strings.Join(parts, " ")
}
