package tui

import (
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/andreujuanc/atelier/internal/app"
	"github.com/andreujuanc/atelier/internal/model"
)

// rmCalls is the RemoveRepos calls: ref, names, force, forceRestart.
func rmCalls(fb *fakeBackend) [][]any {
	var out [][]any
	for _, c := range fb.calls {
		if c.name == "RemoveRepos" {
			out = append(out, c.args)
		}
	}
	return out
}

// `x` picks one of the task's repos, says what goes, and removes it once
// the box is ticked. A refusal for uncommitted changes asks again (now
// forcing); one for commits is only shown.
func TestRemoveRepoFlow(t *testing.T) {
	const dirtyErr = "task beta has uncommitted changes in api; commit or stash them, or use --force to discard"
	refuse := ""
	fb := &fakeBackend{tasks: sampleTasks()}
	fb.rmErr = func(name string, force bool) error {
		switch {
		case refuse == "dirty" && !force:
			return errors.New(dirtyErr)
		case refuse == "unpushed":
			return errors.New("task beta: repo api: branch atl/beta has 1 commit(s) that no other branch or remote-tracking ref has; push them first")
		}
		return nil
	}
	m, _ := newTest(t, fb) // beta selected: api rw, docs ro
	key(m, "?")
	if v := plainView(m); !strings.Contains(v, "remove a repo (asks first)") {
		t.Fatalf("key reference lacks x:\n%s", v)
	}
	key(m, "esc")

	key(m, "x")
	v := plainView(m)
	if m.mode != modeChoice || !strings.Contains(v, "Remove a repo from beta") || !strings.Contains(v, "1  api (rw)") ||
		!strings.Contains(v, "deletes its worktree /tasks/beta/api and branch atl/beta") || !strings.Contains(v, "2  docs (ro)") ||
		!strings.Contains(v, "read-only: nothing on disk is deleted") {
		t.Fatalf("choice:\n%s", v)
	}
	key(m, "esc")
	if m.mode != modeNormal || m.status != "remove cancelled" || len(rmCalls(fb)) != 0 {
		t.Fatalf("esc: mode %d status %q", m.mode, m.status)
	}

	// rw: the dialog says what is deleted; enter needs the box.
	refuse = "dirty"
	key(m, "x")
	key(m, "enter") // api
	v = plainView(m)
	for _, want := range []string{"Remove repo", "Remove api(rw) from beta?", "deletes its worktree", "/tasks/beta/api",
		"branch atl/beta", "[ ] Remove it"} {
		if !strings.Contains(v, want) {
			t.Fatalf("dialog lacks %q:\n%s", want, v)
		}
	}
	if m.mode != modeConfirm || strings.Contains(v, dirtyLine) {
		t.Fatalf("mode %d\n%s", m.mode, v)
	}
	key(m, "enter")
	if len(rmCalls(fb)) != 0 || !strings.Contains(plainView(m), "Tick the box") {
		t.Fatal("removed without the box ticked")
	}
	key(m, " ")
	key(m, "enter")
	// Refused for uncommitted changes: asked again, saying they go.
	v = plainView(m)
	if calls := rmCalls(fb); len(calls) != 1 || calls[0][2] != false || calls[0][3] != false {
		t.Fatalf("calls %v", calls)
	}
	if m.mode != modeConfirm || !m.confirm.dirty || m.confirm.ticked || m.confirm.rm == nil ||
		!strings.Contains(v, dirtyLine) || !strings.Contains(v, "uncommitted changes in api") {
		t.Fatalf("refusal did not ask again: mode %d\n%s", m.mode, v)
	}
	key(m, " ")
	key(m, "enter")
	if calls := rmCalls(fb); len(calls) != 2 || calls[1][2] != true || calls[1][3] != false {
		t.Fatalf("not forced: %v", calls)
	}
	if m.mode != modeNormal || m.statusErr || m.status != "removed api(rw) from beta" {
		t.Fatalf("mode %d status %q", m.mode, m.status)
	}

	// A refusal for commits: shown, never offered a force.
	fb.tasks[1].Task.Repos = append(fb.tasks[1].Task.Repos, model.TaskRepo{Name: "api", Mode: model.ModeRW})
	drain(m, m.reload())
	refuse = "unpushed"
	key(m, "x")
	key(m, "2") // api, now after docs
	if m.mode != modeConfirm || !strings.Contains(plainView(m), "Remove api(rw) from beta?") {
		t.Fatalf("mode %d\n%s", m.mode, plainView(m))
	}
	key(m, " ")
	key(m, "enter")
	if m.mode != modeNormal || m.confirm != nil || !m.statusErr || !strings.Contains(m.status, "no other branch") {
		t.Fatalf("unpushed: mode %d status %q", m.mode, m.status)
	}

	// esc on the dialog: nothing runs.
	n := len(rmCalls(fb))
	key(m, "x")
	key(m, "1")
	key(m, "esc")
	if len(rmCalls(fb)) != n || m.mode != modeNormal || !strings.Contains(m.status, "aborted") {
		t.Fatalf("esc: %d calls, status %q", len(rmCalls(fb))-n, m.status)
	}
}

// A task with one repo, or closed: `x` says why, opens nothing.
func TestRemoveRepoRefusedUpFront(t *testing.T) {
	one := tv(1, "solo", model.StatusActive)
	one.Task.Repos = one.Task.Repos[:1]
	fb := &fakeBackend{tasks: []app.TaskView{one, tv(2, "old", model.StatusDone)}}
	m, _ := newTest(t, fb)
	for _, c := range []struct{ slug, want string }{{"solo", "has only one repo"}, {"old", "task is closed"}} {
		for m.selected() == nil || m.selected().Task.Slug != c.slug {
			key(m, "j")
		}
		key(m, "x")
		if m.mode != modeNormal || !m.statusErr || !strings.Contains(m.status, c.want) {
			t.Fatalf("%s: mode %d status %q", c.slug, m.mode, m.status)
		}
	}
}

// While things run in the task, the removal waits in the restart dialog
// (RemoveCheck), then runs with the restart.
func TestRemoveRepoRestartWaits(t *testing.T) {
	running := []string{"session claude-1: the agent is working"}
	fb := &fakeBackend{tasks: sampleTasks(), addRestart: 1, addBusy: func() []string { return running }}
	m, sched := newTest(t, fb) // beta selected
	key(m, "x")
	key(m, "2") // docs
	key(m, " ")
	key(m, "enter")
	v := plainView(m)
	if m.mode != modeRestart || m.restart == nil || m.restart.rm == nil {
		t.Fatalf("no restart dialog: mode %d status %q", m.mode, m.status)
	}
	for _, want := range []string{"Cannot remove docs(ro) from beta yet", "removing it restarts them", "• session claude-1: the agent is working",
		"Waiting: removed"} {
		if !strings.Contains(v, want) {
			t.Fatalf("dialog lacks %q:\n%s", want, v)
		}
	}
	running = nil
	var last tea.Msg
	for _, x := range *sched {
		if _, ok := x.(restartTickMsg); ok {
			last = x
		}
	}
	if last == nil {
		t.Fatal("no check scheduled")
	}
	_, cmd := m.Update(last)
	drain(m, cmd)
	if m.mode != modeNormal || m.restart != nil || m.status != "removed docs(ro) from beta; restarted 1 session(s)" {
		t.Fatalf("mode %d status %q", m.mode, m.status)
	}
	if fb.count("RemoveCheck") != 1 || fb.count("RemoveRepos") != 2 || fb.count("AddRepos")+fb.count("AddCheck") != 0 {
		t.Fatalf("calls %+v", fb.calls)
	}

	// esc gives up, nothing changed.
	fb.tasks[1].Task.Repos = append(fb.tasks[1].Task.Repos, model.TaskRepo{Name: "docs", Mode: model.ModeRO})
	drain(m, m.reload())
	running = []string{"process 42: bash"}
	key(m, "x")
	key(m, "1")
	key(m, " ")
	key(m, "enter")
	if m.mode != modeRestart {
		t.Fatalf("mode %d", m.mode)
	}
	key(m, "esc")
	if m.mode != modeNormal || m.status != "remove from beta cancelled; nothing changed" {
		t.Fatalf("esc: mode %d status %q", m.mode, m.status)
	}
}
