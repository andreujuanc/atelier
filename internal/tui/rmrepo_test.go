package tui

import (
	"errors"
	"fmt"
	"reflect"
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

// callNames is the names of the AddRepos, PlanRemove and RemoveRepos calls
// of calls, in order.
func callNames(calls []call) []string {
	var out []string
	for _, c := range calls {
		if c.name == "AddRepos" || c.name == "PlanRemove" || c.name == "RemoveRepos" {
			out = append(out, c.name)
		}
	}
	return out
}

// pickSpace filters the open picker for name, presses space on it and
// clears the filter.
func pickSpace(t *testing.T, m *Model, name string) {
	t.Helper()
	typeText(m, name)
	if m.picker == nil || m.picker.current() != name {
		t.Fatalf("filter %q: cursor not on it", name)
	}
	key(m, " ")
	key(m, "esc") // clears the filter
}

// Removing ro repos alone asks nothing: enter removes them (one call).
func TestPickerRemoveRO(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks(), repos: []string{"api", "docs", "lib", "web"}}
	m, _ := newTest(t, fb) // beta selected: api rw, docs ro
	key(m, "a")
	if !strings.Contains(plainView(m), "space none/rw/ro; in task: keep/rw (ro)/remove") {
		t.Fatalf("hint line:\n%s", plainView(m))
	}
	pickSpace(t, m, "docs") // upgrade
	key(m, " ")             // remove
	if v := plainView(m); !strings.Contains(v, "[ro] docs  remove") || !strings.Contains(v, "remove: docs(ro)") {
		t.Fatalf("not marked:\n%s", v)
	}
	key(m, "enter")
	if calls := rmCalls(fb); len(calls) != 1 || !reflect.DeepEqual(calls[0][1], []string{"docs"}) || calls[0][2] != false {
		t.Fatalf("calls %v", calls)
	}
	if m.mode != modeNormal || m.statusErr || m.status != "removed docs(ro) from beta" || fb.count("AddRepos") != 0 {
		t.Fatalf("mode %d status %q", m.mode, m.status)
	}
}

// Removing an rw repo asks first, in the status dialog's way: what each
// rw repo loses, enter confirms; with work lost, the "Delete these
// changes" box, and confirming forces. A refusal is shown.
func TestPickerRemoveRWConfirm(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks(), repos: []string{"api", "docs", "lib", "web"}}
	m, _ := newTest(t, fb)
	key(m, "a")
	pickSpace(t, m, "api")
	key(m, "enter")
	v := plainView(m)
	for _, want := range []string{"Remove repo", `Remove api from "Title of beta"?`, "• delete the worktree and branch atl/beta of api",
		"api  nothing uncommitted or unpushed", "enter confirm   esc cancel"} {
		if !strings.Contains(v, want) {
			t.Fatalf("dialog lacks %q:\n%s", want, v)
		}
	}
	if m.mode != modeConfirm || strings.Contains(v, lossLine) || strings.Contains(v, "[ ]") || len(rmCalls(fb)) != 0 {
		t.Fatalf("clean dialog: mode %d\n%s", m.mode, v)
	}
	key(m, "esc")
	if len(rmCalls(fb)) != 0 || m.mode != modeNormal || m.status != "remove from beta aborted; nothing changed" {
		t.Fatalf("esc: mode %d status %q", m.mode, m.status)
	}
	key(m, "a")
	pickSpace(t, m, "api")
	key(m, "enter")
	key(m, "enter")
	if calls := rmCalls(fb); len(calls) != 1 || calls[0][2] != false || m.mode != modeNormal || m.status != "removed api(rw) from beta" {
		t.Fatalf("clean: calls %v, mode %d, status %q", calls, m.mode, m.status)
	}

	// Work lost: the box, then a forced removal.
	fb.tasks[1].Task.Repos = append(fb.tasks[1].Task.Repos, model.TaskRepo{Name: "api", Mode: model.ModeRW})
	fb.losses = []app.RepoLoss{{Repo: "api", Uncommitted: 1, Unpushed: 2}}
	drain(m, m.reload())
	key(m, "a")
	pickSpace(t, m, "api")
	key(m, "enter")
	v = plainView(m)
	for _, want := range []string{"api  1 uncommitted file · 2 unpushed commits", lossLine, "[ ] Delete these changes", "space tick/untick   enter confirm   esc cancel"} {
		if !strings.Contains(v, want) {
			t.Fatalf("dialog lacks %q:\n%s", want, v)
		}
	}
	key(m, "enter")
	if len(rmCalls(fb)) != 1 || !strings.Contains(plainView(m), "Tick the box") {
		t.Fatal("removed without the box ticked")
	}
	key(m, " ")
	key(m, "enter")
	if calls := rmCalls(fb); len(calls) != 2 || calls[1][2] != true || calls[1][3] != false || m.status != "removed api(rw) from beta" {
		t.Fatalf("not forced: %v, status %q", calls, m.status)
	}

	// A refusal (more work than the dialog showed): shown.
	fb.tasks[1].Task.Repos = append(fb.tasks[1].Task.Repos, model.TaskRepo{Name: "api", Mode: model.ModeRW})
	fb.rmErr = errors.New("task beta: api: 2 uncommitted files · 2 unpushed commits (confirmed: 1 uncommitted file · 2 unpushed commits); nothing was removed")
	drain(m, m.reload())
	key(m, "a")
	pickSpace(t, m, "api")
	key(m, "enter")
	key(m, " ")
	key(m, "enter")
	if m.mode != modeNormal || !m.statusErr || m.status != "remove: "+fb.rmErr.Error() {
		t.Fatalf("refused: mode %d status %q", m.mode, m.status)
	}
}

// Adds and removals together: the removal is planned, the adds counted
// as repos left, and asked (an rw repo goes) before anything changes;
// confirmed, the adds run (AddRepos), then RemoveRepos with every name; a
// failed add removes nothing.
func TestPickerAddAndRemove(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks(), repos: []string{"api", "docs", "lib", "web"}, addRestart: 1,
		addErr: map[string]error{"web": errors.New("repo web: boom")}}
	m, _ := newTest(t, fb)
	key(m, "a")
	pickSpace(t, m, "lib")  // rw
	pickSpace(t, m, "api")  // remove
	pickSpace(t, m, "docs") // upgrade
	key(m, " ")             // docs: remove
	key(m, "enter")
	if got := callNames(fb.calls); !reflect.DeepEqual(got, []string{"PlanRemove"}) || m.mode != modeConfirm ||
		!strings.Contains(plainView(m), `Remove api, docs from "Title of beta"?`) || !strings.Contains(plainView(m), "• first add lib(rw)") {
		t.Fatalf("calls %v, mode %d\n%s", got, m.mode, plainView(m))
	}
	if c := fb.calls[len(fb.calls)-1]; c.args[2] != 1 {
		t.Fatalf("PlanRemove adding = %v, want 1", c.args[2])
	}
	key(m, "enter")
	if got := callNames(fb.calls); !reflect.DeepEqual(got, []string{"PlanRemove", "AddRepos", "RemoveRepos"}) {
		t.Fatalf("calls %v", got)
	}
	if calls := rmCalls(fb); len(calls) != 1 || !reflect.DeepEqual(calls[0][1], []string{"api", "docs"}) {
		t.Fatalf("remove call %v", calls)
	}
	if m.mode != modeNormal || m.statusErr || m.status != "added lib(rw), removed api(rw) docs(ro) in beta; restarted 1 session(s)" {
		t.Fatalf("mode %d status %q", m.mode, m.status)
	}

	// The add fails: nothing is removed.
	n := len(fb.calls)
	key(m, "a")
	pickSpace(t, m, "web")
	pickSpace(t, m, "lib") // lib (rw, now in the task): remove
	key(m, "enter")
	key(m, "enter") // confirm
	if got := callNames(fb.calls[n:]); !reflect.DeepEqual(got, []string{"PlanRemove", "AddRepos"}) || !m.statusErr ||
		!strings.Contains(m.status, "failed: web: repo web: boom") || !strings.HasSuffix(m.status, "nothing removed") {
		t.Fatalf("status %q, calls %v", m.status, got)
	}
}

// Removing every repo of the task is refused in the picker (it stays
// open); adding another repo in the same enter makes it fine, and esc in
// its dialog changes nothing: no add, no removal.
func TestPickerRemoveLastRepo(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks(), repos: []string{"api", "docs", "lib", "web"}}
	m, _ := newTest(t, fb)
	key(m, "a")
	pickSpace(t, m, "api")
	pickSpace(t, m, "docs")
	key(m, " ") // docs: remove
	key(m, "enter")
	if m.mode != modePicker || !m.statusErr || !strings.Contains(m.status, "would have no repo left") ||
		!strings.Contains(plainView(m), "a task keeps at least one repo") || len(callNames(fb.calls)) != 0 {
		t.Fatalf("mode %d status %q\n%s", m.mode, m.status, plainView(m))
	}
	pickSpace(t, m, "web") // rw: the task keeps web
	key(m, "enter")
	if m.mode != modeConfirm || !reflect.DeepEqual(callNames(fb.calls), []string{"PlanRemove"}) {
		t.Fatalf("mode %d calls %v", m.mode, fb.calls)
	}
	key(m, "esc")
	if !reflect.DeepEqual(callNames(fb.calls), []string{"PlanRemove"}) || m.status != "remove from beta aborted; nothing changed" {
		t.Fatalf("status %q calls %v", m.status, fb.calls)
	}
}

// While things run in the task, the removal waits in the restart dialog
// (RemoveCheck), then runs with the restart; with adds, the add waits
// first and the removal follows it.
func TestPickerRemoveRestartWaits(t *testing.T) {
	running := []string{"session claude-1: the agent is working"}
	fb := &fakeBackend{tasks: sampleTasks(), repos: []string{"api", "docs", "lib", "web"}, addRestart: 1,
		addBusy: func() []string { return running }}
	m, sched := newTest(t, fb) // beta selected
	key(m, "a")
	pickSpace(t, m, "docs")
	key(m, " ") // docs: remove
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
	_, cmd := m.Update(lastOf[restartTickMsg](t, *sched))
	drain(m, cmd)
	if m.mode != modeNormal || m.restart != nil || m.status != "removed docs(ro) from beta; restarted 1 session(s)" {
		t.Fatalf("mode %d status %q", m.mode, m.status)
	}
	if fb.count("RemoveCheck") != 1 || fb.count("RemoveRepos") != 2 || fb.count("AddRepos")+fb.count("AddCheck") != 0 {
		t.Fatalf("calls %+v", fb.calls)
	}

	// Add and remove: the add waits, then the removal runs.
	fb.tasks[1].Task.Repos = append(fb.tasks[1].Task.Repos, model.TaskRepo{Name: "docs", Mode: model.ModeRO})
	drain(m, m.reload())
	running = []string{"process 42: bash"}
	key(m, "a")
	pickSpace(t, m, "lib")
	pickSpace(t, m, "docs")
	key(m, " ") // docs: remove
	key(m, "enter")
	if m.mode != modeRestart || m.restart.rm != nil || m.restart.then == nil ||
		!strings.Contains(plainView(m), "Cannot add lib(rw) to beta yet") {
		t.Fatalf("mode %d\n%s", m.mode, plainView(m))
	}
	running = nil
	_, cmd = m.Update(lastOf[restartTickMsg](t, *sched))
	drain(m, cmd)
	if m.mode != modeNormal || m.status != "added lib(rw), removed docs(ro) in beta; restarted 1 session(s)" {
		t.Fatalf("mode %d status %q", m.mode, m.status)
	}

	// esc gives up, nothing changed.
	fb.tasks[1].Task.Repos = append(fb.tasks[1].Task.Repos, model.TaskRepo{Name: "docs", Mode: model.ModeRO})
	drain(m, m.reload())
	running = []string{"process 42: bash"}
	n := len(rmCalls(fb))
	key(m, "a")
	pickSpace(t, m, "docs")
	key(m, " ")
	key(m, "enter")
	if m.mode != modeRestart {
		t.Fatalf("mode %d", m.mode)
	}
	key(m, "esc")
	if m.mode != modeNormal || m.status != "remove from beta aborted; nothing changed" || len(rmCalls(fb)) != n+1 {
		t.Fatalf("esc: mode %d status %q", m.mode, m.status)
	}
}

// Many repos on a short terminal: a task repo far down the list is reached
// by moving (it stays in view) or by filtering, can be marked for removal,
// and the picker never outgrows the screen.
func TestPickerRemoveManyReposShort(t *testing.T) {
	var repos []string
	for i := 0; i < 40; i++ {
		repos = append(repos, fmt.Sprintf("app-%02d", i))
	}
	repos = append(repos, "cyber-2", "web")
	task := tv(1, "big", model.StatusActive)
	task.Task.Repos = []model.TaskRepo{{Name: "app-00", Mode: model.ModeRW}, {Name: "cyber-2", Mode: model.ModeRW}}
	fb := &fakeBackend{tasks: []app.TaskView{task}, repos: repos}
	m, _ := newTest(t, fb)
	const h = 15
	m.Update(tea.WindowSizeMsg{Width: 80, Height: h})
	fits := func(step string) string {
		t.Helper()
		v := plainView(m)
		if n := strings.Count(v, "\n") + 1; n > h {
			t.Fatalf("%s: %d lines on a %d-line screen:\n%s", step, n, h, v)
		}
		return v
	}
	key(m, "a")
	fits("open")
	for i := 0; m.picker.current() != "cyber-2"; i++ {
		if i > len(repos) {
			t.Fatal("cyber-2 never reached")
		}
		key(m, "down")
		v, shown := fits("down"), false
		for _, l := range strings.Split(v, "\n") {
			shown = shown || strings.Contains(l, "▌ ") && strings.Contains(l, "] "+m.picker.current())
		}
		if !shown {
			t.Fatalf("cursor row %q not shown:\n%s", m.picker.current(), v)
		}
	}
	key(m, " ")
	if v := fits("marked"); !strings.Contains(v, "▌ [rw] cyber-2  remove") {
		t.Fatalf("not marked:\n%s", v)
	}
	key(m, " ") // keep again

	key(m, "home")
	typeText(m, "cyb")
	if v := fits("filter"); m.picker.current() != "cyber-2" || !strings.Contains(v, "[rw] cyber-2  (in task)") {
		t.Fatalf("filter cyb: %v\n%s", m.picker.visible(), v)
	}
	key(m, " ")
	key(m, "enter")
	if m.mode != modeConfirm || !strings.Contains(fits("confirm"), "atl/big of cyber-2") {
		t.Fatalf("mode %d\n%s", m.mode, plainView(m))
	}
}
