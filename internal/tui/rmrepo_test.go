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

// callNames is the names of fb's AddRepos and RemoveRepos calls, in order.
func callNames(fb *fakeBackend) []string {
	var out []string
	for _, c := range fb.calls {
		if c.name == "AddRepos" || c.name == "RemoveRepos" {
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

// Space cycles a task's ro repo keep → rw → remove → keep, its rw repo
// keep → remove → keep, any other repo none → rw → ro → none; the filter
// reaches task repos too.
func TestPickerSpaceCycles(t *testing.T) {
	p := newPicker("Pick", nil, map[string]model.Mode{"api": model.ModeRW, "docs": model.ModeRO})
	p.setAvailable([]string{"api", "docs", "lib"}, nil)
	state := func(name string) string {
		switch {
		case p.rm[name]:
			return "remove"
		case p.modeOf(name) != "":
			return string(p.modeOf(name))
		}
		return "keep"
	}
	for _, c := range []struct {
		filter string
		want   []string
	}{
		{"doc", []string{"rw", "remove", "keep", "rw"}},
		{"ap", []string{"remove", "keep", "remove"}},
		{"li", []string{"rw", "ro", "keep", "rw"}},
	} {
		p.update(keyMsg("ctrl+u"))
		p.update(keyMsg(c.filter))
		name := p.current()
		if len(p.visible()) != 1 {
			t.Fatalf("filter %q: %v", c.filter, p.visible())
		}
		for i, w := range c.want {
			p.update(keyMsg(" "))
			if got := state(name); got != w {
				t.Fatalf("%s: space %d: %s, want %s", name, i+1, got, w)
			}
		}
	}
	if got := summary(p.selection()); got != "docs(rw) lib(rw)" {
		t.Fatalf("selection %q", got)
	}
	if got := summary(p.removals()); got != "api(rw)" {
		t.Fatalf("removals %q", got)
	}
	view := strings.Join(p.lines(60, 10), "\n")
	if !strings.Contains(view, errStyle.Render("remove: api(rw)")) {
		t.Fatalf("removal not in the error style:\n%q", view)
	}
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

// Removing an rw repo asks first, in the done/cancel dialog: which worktree
// and branch go. A refusal for uncommitted changes asks again (now
// forcing); one for commits is only shown.
func TestPickerRemoveRWConfirm(t *testing.T) {
	const dirtyErr = "task beta has uncommitted changes in api; commit or stash them, or use --force to discard"
	refuse := ""
	fb := &fakeBackend{tasks: sampleTasks(), repos: []string{"api", "docs", "lib", "web"}}
	fb.rmErr = func(name string, force bool) error {
		switch {
		case refuse == "dirty" && !force:
			return errors.New(dirtyErr)
		case refuse == "unpushed":
			return errors.New("task beta: repo api: branch atl/beta has 1 commit(s) that no other branch or remote-tracking ref has; push them first")
		}
		return nil
	}
	m, _ := newTest(t, fb)
	key(m, "a")
	pickSpace(t, m, "api")
	key(m, "enter")
	v := plainView(m)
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
	key(m, "esc")
	if len(rmCalls(fb)) != 0 || m.mode != modeNormal || m.status != "remove from beta aborted; nothing changed" {
		t.Fatalf("esc: mode %d status %q", m.mode, m.status)
	}

	refuse = "dirty"
	key(m, "a")
	pickSpace(t, m, "api")
	key(m, "enter")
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
	key(m, "a")
	pickSpace(t, m, "api")
	key(m, "enter")
	key(m, " ")
	key(m, "enter")
	if m.mode != modeNormal || m.confirm != nil || !m.statusErr || !strings.Contains(m.status, "no other branch") {
		t.Fatalf("unpushed: mode %d status %q", m.mode, m.status)
	}
}

// Adds and removals together: one confirm (an rw repo goes), then
// AddRepos, then RemoveRepos with every name; a failed add removes nothing.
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
	v := plainView(m)
	for _, want := range []string{"Remove repos", "Remove api(rw) docs(ro) from beta?", "First lib(rw) is added.",
		"/tasks/beta/api", "docs: nothing on disk is deleted", "[ ] Remove them"} {
		if !strings.Contains(v, want) {
			t.Fatalf("dialog lacks %q:\n%s", want, v)
		}
	}
	key(m, " ")
	key(m, "enter")
	if got := callNames(fb); !reflect.DeepEqual(got, []string{"AddRepos", "RemoveRepos"}) {
		t.Fatalf("calls %v", got)
	}
	if calls := rmCalls(fb); !reflect.DeepEqual(calls[0][1], []string{"api", "docs"}) {
		t.Fatalf("remove call %v", calls)
	}
	if m.mode != modeNormal || m.statusErr || m.status != "added lib(rw), removed api(rw) docs(ro) in beta; restarted 1 session(s)" {
		t.Fatalf("mode %d status %q", m.mode, m.status)
	}

	// The add fails: nothing is removed.
	n := len(rmCalls(fb))
	key(m, "a")
	pickSpace(t, m, "web")
	pickSpace(t, m, "lib") // lib (rw, now in the task): remove
	key(m, "enter")
	if m.mode != modeConfirm {
		t.Fatalf("rw removal did not ask: mode %d", m.mode)
	}
	key(m, " ")
	key(m, "enter")
	if len(rmCalls(fb)) != n || !m.statusErr || !strings.Contains(m.status, "failed: web: repo web: boom") ||
		!strings.HasSuffix(m.status, "nothing removed") {
		t.Fatalf("status %q, %d removals", m.status, len(rmCalls(fb))-n)
	}
}

// Removing every repo of the task is refused in the picker (it stays
// open); adding another repo in the same enter makes it fine.
func TestPickerRemoveLastRepo(t *testing.T) {
	fb := &fakeBackend{tasks: sampleTasks(), repos: []string{"api", "docs", "lib", "web"}}
	m, _ := newTest(t, fb)
	key(m, "a")
	pickSpace(t, m, "api")
	pickSpace(t, m, "docs")
	key(m, " ") // docs: remove
	key(m, "enter")
	if m.mode != modePicker || !m.statusErr || !strings.Contains(m.status, "would have no repo left") ||
		!strings.Contains(plainView(m), "a task keeps at least one repo") || fb.count("AddRepos")+fb.count("RemoveRepos") != 0 {
		t.Fatalf("mode %d status %q\n%s", m.mode, m.status, plainView(m))
	}
	pickSpace(t, m, "web") // rw: the task keeps web
	key(m, "enter")
	if m.mode != modeConfirm || !strings.Contains(plainView(m), "First web(rw) is added.") {
		t.Fatalf("mode %d\n%s", m.mode, plainView(m))
	}
	key(m, "esc")
	if fb.count("AddRepos")+fb.count("RemoveRepos") != 0 || m.status != "remove from beta aborted; nothing changed" {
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
	lastTick := func() tea.Msg {
		var last tea.Msg
		for _, x := range *sched {
			if _, ok := x.(restartTickMsg); ok {
				last = x
			}
		}
		if last == nil {
			t.Fatal("no check scheduled")
		}
		return last
	}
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
	_, cmd := m.Update(lastTick())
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
	_, cmd = m.Update(lastTick())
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
	if m.mode != modeConfirm || !strings.Contains(fits("confirm"), "/tasks/big/cyber-2") {
		t.Fatalf("mode %d\n%s", m.mode, plainView(m))
	}
}
