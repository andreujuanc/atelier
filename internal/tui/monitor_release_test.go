package tui

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/andreujuanc/atelier/internal/app"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/resource"
)

// releasePlans is a planRelease for fakeBackend that plans as the app
// would for the monitor's scene: gamma runs (a session, two running
// containers); alpha is suspended (two stopped containers, two volumes);
// delta has nothing on Docker. Its containers and volumes are named name
// (with the default "").
func releasePlans(fb *fakeBackend, name string) func(ref string, level app.ReleaseLevel, o app.ReleaseOpts) (*app.ReleasePlan, error) {
	return func(ref string, level app.ReleaseLevel, o app.ReleaseOpts) (*app.ReleasePlan, error) {
		var task model.Task
		for _, t := range fb.tasks {
			if t.Task.Slug == ref {
				task = t.Task
			}
		}
		if task.ID == 0 {
			return nil, fmt.Errorf("no task %q", ref)
		}
		p := &app.ReleasePlan{Task: task, Level: level, Opts: o}
		ctr := func(id, n string, size int64) resource.Object {
			return resource.Object{Kind: resource.KindContainer, ID: id, Name: name + n, TaskID: task.ID, Size: size}
		}
		vol := func(n string, size int64) resource.Object {
			return resource.Object{Kind: resource.KindVolume, ID: n, Name: name + n, TaskID: task.ID, Size: size}
		}
		switch ref {
		case "gamma":
			p.Sessions = []model.Session{{ID: 7, Name: "claude-7", State: model.StateWaiting}}
			p.Running = []string{name + "atl-gamma", name + "gamma-db-1"}
			p.Busy = []string{"session claude-7 waits for a permission answer " + name}
			if level == app.ReleaseContainers {
				p.Containers = []resource.Object{ctr("g1", "atl-gamma", 1<<30), ctr("g2", "gamma-db-1", 5<<20)}
			}
			if o.Volumes {
				p.Volumes = []resource.Object{vol("gamma_data", -1)}
			}
		case "alpha":
			if level == app.ReleaseContainers {
				p.Containers = []resource.Object{ctr("a1", "atl-alpha", 1<<30), ctr("a2", "alpha-db-1", 640<<20)}
			}
			if o.Volumes {
				p.Volumes = []resource.Object{vol("alpha_pgdata", 800<<20), vol(strings.Repeat("3c9e", 16), 50<<20)}
				p.Volumes[1].Anonymous = true
			}
		}
		for _, obj := range append(append([]resource.Object(nil), p.Containers...), p.Volumes...) {
			if obj.Size > 0 {
				p.Freed += obj.Size
			}
		}
		return p, nil
	}
}

// TestMonitorSuspend: s on a task's row, or on one of its objects, plans
// its suspend (level 1) and asks in the confirm dialog, with no box, when
// something runs; esc cancels, enter carries it out, its steps shown in
// the task's panel; a task where nothing runs is suspended with no
// question. A plan that cannot be made, and a release refused because the
// task changed since its plan, are told on the status line.
func TestMonitorSuspend(t *testing.T) {
	now := t0.Add(time.Hour)
	fb := &fakeBackend{tasks: resTasks(), inv: monScene(resScene{at: now, sandbox: true})}
	fb.planRelease = releasePlans(fb, "")
	var released []*app.ReleasePlan
	fb.releaseOut = func(p *app.ReleasePlan, out io.Writer) {
		released = append(released, p)
		fmt.Fprintf(out, "%s: end its sessions\n", p.Task.Slug)
	}
	m := openMonitor(t, fb, nil)

	selectRow(t, m, "▸ gamma")
	key(m, "s")
	if c := fb.last("PlanRelease"); c == nil || c.args[0] != "gamma" || c.args[1] != app.ReleaseRuntime || c.args[2] != (app.ReleaseOpts{}) {
		t.Fatalf("s: %+v", fb.calls)
	}
	if m.mode != modeConfirm || m.confirm == nil || m.confirm.res == nil || m.confirm.option() != "" {
		t.Fatalf("s: mode %v", m.mode)
	}
	v := plainView(m)
	for _, want := range []string{"Suspend", `Suspend "Title of gamma"?`, "end 1 session: claude-7 (they can be resumed)",
		"lose: session claude-7 waits for a permission answer", "stop 2 running containers: atl-gamma, gamma-db-1 (kept)", "enter confirm"} {
		if !strings.Contains(v, want) {
			t.Errorf("s's dialog lacks %q:\n%s", want, v)
		}
	}
	if strings.Contains(v, "[ ]") || strings.Contains(v, "tick/untick") {
		t.Errorf("s's dialog has a box:\n%s", v)
	}
	key(m, "esc")
	if m.mode != modeResources || fb.count("Release") != 0 || m.status != "suspend gamma cancelled" {
		t.Fatalf("esc: mode %v, status %q, calls %+v", m.mode, m.status, fb.calls)
	}
	key(m, "s")
	key(m, "enter")
	if len(released) != 1 || released[0].Task.Slug != "gamma" || released[0].Level != app.ReleaseRuntime || m.mode != modeResources {
		t.Fatalf("enter: released %+v, mode %v", released, m.mode)
	}
	if m.status != "gamma suspended" || !m.statusOK {
		t.Fatalf("after: %q", m.status)
	}
	if c := m.changes[3]; c == nil || c.level != app.ReleaseRuntime || !c.done || len(c.lines) != 1 || c.lines[0] != "gamma: end its sessions" {
		t.Fatalf("the panel's release block: %+v", c)
	}

	// From one of its objects: the same task's suspend.
	key(m, "enter")
	selectRow(t, m, "gamma-db-1")
	key(m, "s")
	if c := fb.last("PlanRelease"); c.args[0] != "gamma" || m.mode != modeConfirm {
		t.Fatalf("s on an object: %+v, mode %v", c, m.mode)
	}
	key(m, "esc")

	// Nothing runs: no question.
	selectRow(t, m, "▸ alpha")
	key(m, "s")
	if m.mode != modeResources || len(released) != 2 || released[1].Task.Slug != "alpha" || m.status != "alpha suspended" {
		t.Fatalf("s with nothing running: mode %v, released %d, status %q", m.mode, len(released), m.status)
	}

	// A plan that cannot be made.
	fb.planRelease = func(string, app.ReleaseLevel, app.ReleaseOpts) (*app.ReleasePlan, error) {
		return nil, errors.New("task omega is done: only an open task can be suspended or have its disk freed")
	}
	selectRow(t, m, "omega")
	key(m, "s")
	if !m.statusErr || m.status != "suspend omega: task omega is done: only an open task can be suspended or have its disk freed" || m.mode != modeResources {
		t.Fatalf("refused plan: %q, mode %v", m.status, m.mode)
	}

	// The task changed between the plan and the release: refused, told.
	fb.planRelease = releasePlans(fb, "")
	fb.releaseErr = errors.New("task gamma changed since the plan (container web-1 runs): nothing was done; run it again")
	selectRow(t, m, "gamma active")
	key(m, "s")
	key(m, "enter")
	if !m.statusErr || m.status != "release: "+fb.releaseErr.Error() {
		t.Fatalf("stale plan: %q", m.status)
	}
	if c := m.changes[3]; !c.done || c.err == nil {
		t.Fatalf("stale plan, the panel: %+v", c)
	}
}

// TestMonitorFree: f plans the free of a task's disk (level 2), measuring
// the sizes first unless a disk pass started within freeMeasureAgain, and
// asks in the confirm dialog with an optional box: ticking it plans again
// with the volumes, the lines then saying which go; enter goes on ticked
// or not, carrying out the plan as the box says; enter waits while the
// plan is made again; unticking puts the first plan back, planning
// nothing; a plan that cannot be made again leaves the box unticked and
// the first plan (no volumes) armed, and says why.
// A task with nothing to remove and no volume is freed with no question.
func TestMonitorFree(t *testing.T) {
	now := t0.Add(time.Hour)
	fb := &fakeBackend{tasks: resTasks(), inv: monScene(resScene{at: now, diskAt: now, sandbox: true})}
	fb.planRelease = releasePlans(fb, "")
	var released []*app.ReleasePlan
	fb.releaseOut = func(p *app.ReleasePlan, _ io.Writer) { released = append(released, p) }
	m := openMonitor(t, fb, nil)
	disks := func() int { return strings.Count(fmt.Sprint(fb.parts), string(resource.PartDisk)) }

	// Measured as the view opened: f does not measure again.
	before := disks()
	selectRow(t, m, "▸ alpha")
	key(m, "f")
	if disks() != before {
		t.Fatalf("f measured within %v of the last pass: %v", freeMeasureAgain, fb.parts)
	}
	if c := fb.last("PlanRelease"); c == nil || c.args[0] != "alpha" || c.args[1] != app.ReleaseContainers || c.args[2] != (app.ReleaseOpts{}) {
		t.Fatalf("f: %+v", fb.calls)
	}
	if m.mode != modeConfirm || m.confirm.option() != app.VolumesOption || m.confirm.ticked {
		t.Fatalf("f: mode %v, option %q", m.mode, m.confirm.option())
	}
	v := plainView(m)
	for _, want := range []string{"Free disk", `Free the disk of "Title of alpha"?`, "remove 2 containers and what was installed in them",
		"free 1.6G", "keep its volumes, networks, worktrees, conversations and images", "[ ] Also remove its volumes (their data is lost)",
		"space tick/untick"} {
		if !strings.Contains(v, want) {
			t.Errorf("f's dialog lacks %q:\n%s", want, v)
		}
	}
	// Unticked, enter frees without the volumes.
	key(m, "enter")
	if len(released) != 1 || released[0].Level != app.ReleaseContainers || released[0].Opts.Volumes || m.status != "alpha disk freed" {
		t.Fatalf("enter unticked: %+v, %q", released, m.status)
	}

	// Ticked: planned again with the volumes, which the lines name.
	key(m, "f")
	replan := press(m, "space")
	if replan == nil || !m.confirm.replanning || !m.confirm.ticked {
		t.Fatalf("space: replanning %v", m.confirm.replanning)
	}
	if v := plainView(m); !strings.Contains(v, "[x] Also remove its volumes") || !strings.Contains(v, "Checking what that removes…") {
		t.Errorf("while planning again:\n%s", v)
	}
	// enter waits for the plan, and space does not plan twice.
	if cmd := press(m, "enter"); cmd != nil || m.mode != modeConfirm || len(released) != 1 || !m.confirm.waiting {
		t.Fatalf("enter while planning again: mode %v, released %d", m.mode, len(released))
	}
	if cmd := press(m, "space"); cmd != nil || !m.confirm.ticked {
		t.Fatalf("space while planning again changed the box")
	}
	if !strings.Contains(plainView(m), "enter goes on once it is known") {
		t.Errorf("no hint after enter:\n%s", plainView(m))
	}
	drain(m, replan)
	if c := fb.last("PlanRelease"); c.args[2] != (app.ReleaseOpts{Volumes: true}) {
		t.Fatalf("space planned %+v", c)
	}
	v = plainView(m)
	for _, want := range []string{"[x] Also remove its volumes", "remove 2 volumes and their data: alpha_pgdata,", "free 2.5G",
		"keep its networks, worktrees, conversations and images"} {
		if !strings.Contains(v, want) {
			t.Errorf("ticked, the dialog lacks %q:\n%s", want, v)
		}
	}
	if strings.Contains(v, "Checking") {
		t.Errorf("still checking:\n%s", v)
	}
	key(m, "enter")
	if len(released) != 2 || !released[1].Opts.Volumes || len(released[1].Volumes) != 2 {
		t.Fatalf("enter ticked: %+v", released)
	}

	// Ticked, then unticked: the dialog's first plan is back, with no
	// planning; unticking never plans.
	key(m, "f")
	first := m.confirm.res.plan
	key(m, "space")
	plans := fb.count("PlanRelease")
	if cmd := press(m, "space"); cmd != nil || fb.count("PlanRelease") != plans {
		t.Fatalf("unticking planned: %+v", fb.calls)
	}
	if m.confirm.ticked || m.confirm.res.plan != first || strings.Contains(plainView(m), "their data:") {
		t.Fatalf("unticked: ticked %v\n%s", m.confirm.ticked, plainView(m))
	}
	key(m, "enter")
	if len(released) != 3 || released[2].Opts.Volumes || released[2] != first {
		t.Fatalf("enter unticked again: %+v", released[2])
	}

	// Planning again fails, after a plan with the volumes was armed and
	// unticked: the box stays unticked, the first plan armed, the dialog
	// says why, and enter goes on without the volumes.
	key(m, "f")
	first = m.confirm.res.plan
	key(m, "space")
	key(m, "space")
	fb.planRelease = func(ref string, level app.ReleaseLevel, o app.ReleaseOpts) (*app.ReleasePlan, error) {
		if o.Volumes {
			return nil, errors.New("task alpha: list its volumes: docker volume ls: timeout")
		}
		return releasePlans(fb, "")(ref, level, o)
	}
	key(m, "space")
	if m.confirm.ticked || m.confirm.replanning || m.confirm.res.plan != first || m.confirm.res.plan.(*app.ReleasePlan).Opts.Volumes ||
		!strings.Contains(plainView(m), "task alpha: list its volumes: docker volume ls: timeout") {
		t.Fatalf("failed replan: ticked %v\n%s", m.confirm.ticked, plainView(m))
	}
	// Ticked again, failing again: still the first plan.
	key(m, "space")
	if m.confirm.ticked || m.confirm.res.plan != first {
		t.Fatalf("failed replan again: ticked %v", m.confirm.ticked)
	}
	key(m, "enter")
	if len(released) != 4 || released[3].Opts.Volumes || len(released[3].Volumes) != 0 {
		t.Fatalf("enter after a failed replan: %+v", released[3])
	}

	// A dialog closed while its plan is made again: the plan that comes
	// back carries out nothing.
	fb.planRelease = releasePlans(fb, "")
	key(m, "f")
	replan = press(m, "space")
	key(m, "esc")
	drain(m, replan)
	if m.mode != modeResources || len(released) != 4 || m.status != "free disk alpha cancelled" {
		t.Fatalf("closed while planning again: mode %v, released %d, %q", m.mode, len(released), m.status)
	}

	// f from an object, with the last disk pass older than
	// freeMeasureAgain: measured first.
	m.measureAt = now.Add(-freeMeasureAgain)
	key(m, "enter")
	selectRow(t, m, "alpha-db-1")
	before = disks()
	key(m, "f")
	if disks() != before+1 || m.measuring || fb.last("PlanRelease").args[0] != "alpha" || m.mode != modeConfirm {
		t.Fatalf("f after %v: parts %v, mode %v", freeMeasureAgain, fb.parts, m.mode)
	}
	key(m, "esc")

	// A task with nothing to remove and no volume: no question.
	selectRow(t, m, "▸ delta")
	key(m, "f")
	if m.mode != modeResources || len(released) != 5 || released[4].Task.Slug != "delta" {
		t.Fatalf("f on delta: mode %v, released %d", m.mode, len(released))
	}
}

// TestMonitorReleaseRefusals: s and f need a task: not the shared
// images, nor the images list; one action at a time; o and x on the task
// container point to s and f (and to S); the view's help names them, the
// task list's key reference too.
func TestMonitorReleaseRefusals(t *testing.T) {
	now := t0.Add(time.Hour)
	fb := &fakeBackend{tasks: resTasks(), inv: monScene(resScene{at: now, sandbox: true})}
	fb.planRelease = releasePlans(fb, "")
	m := openMonitor(t, fb, nil)
	if v := plainView(m); !strings.Contains(v, "s suspend") || !strings.Contains(v, "f free disk") {
		t.Errorf("the help line lacks s and f:\n%s", v)
	}
	selectRow(t, m, "▸ images")
	for _, k := range []string{"s", "f"} {
		key(m, k)
		if !strings.Contains(m.status, "select a task, or one of its objects, in the tree") || m.mode != modeResources {
			t.Errorf("%s on the shared images: %q", k, m.status)
		}
	}
	key(m, "tab")
	key(m, "f")
	if !strings.Contains(m.status, "select a task") {
		t.Errorf("f in the images list: %q", m.status)
	}
	key(m, "tab")
	if fb.count("PlanRelease") != 0 {
		t.Fatalf("a refusal planned: %+v", fb.calls)
	}

	// One action at a time.
	selectRow(t, m, "▸ gamma")
	plan := press(m, "s")
	if m.resBusy != "check suspend gamma" {
		t.Fatalf("busy %q", m.resBusy)
	}
	key(m, "f")
	if !strings.HasPrefix(m.status, "busy: check suspend gamma") || fb.count("PlanRelease") != 0 {
		t.Fatalf("f while s plans: %q", m.status)
	}
	drain(m, plan)
	key(m, "esc")

	// A task busy with another operation.
	m.busy[3] = "restart gamma"
	key(m, "s")
	if m.status != "busy: restart gamma…" || fb.count("PlanRelease") != 1 {
		t.Fatalf("s on a busy task: %q", m.status)
	}
	delete(m.busy, 3)

	key(m, "enter")
	for _, k := range []string{"o", "x"} {
		selectRow(t, m, "atl-gamma")
		key(m, k)
		if !strings.Contains(m.status, "s suspends the task, f frees its disk; S in the task list restarts it") {
			t.Errorf("%s on the task container: %q", k, m.status)
		}
	}
	key(m, "?")
	if v := plainView(m); !strings.Contains(v, "suspend a task") || !strings.Contains(v, "free a task's disk") {
		t.Errorf("the view's keys lack s and f:\n%s", v)
	}
	key(m, "esc")
	key(m, "esc")
	// Tall enough for the key reference's one column, which has room for
	// it in full.
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 80})
	key(m, "?")
	if !strings.Contains(plainView(m), "monitor: resources; suspend, free disk, prune") {
		t.Errorf("? lacks M's words:\n%s", plainView(m))
	}
}

// TestMonitorReleaseFits: the dialogs of s and f, with long names and
// many lines, its optional box unticked, ticked, while planned again
// (enter pressed meanwhile) and after that failed, fit the screen at
// every width and height.
func TestMonitorReleaseFits(t *testing.T) {
	now := t0.Add(time.Hour)
	long := strings.Repeat("ラベル🙂-a-rather-long-name-", 6)
	fb := &fakeBackend{tasks: resTasks(), inv: monScene(resScene{at: now, diskAt: now, sandbox: true})}
	fb.planRelease = releasePlans(fb, long)
	m := openMonitor(t, fb, nil)
	var sizes [][2]int
	for _, w := range []int{1, 2, 3, 5, 8, 12, 17, 23, 24, 30, 39, 40, 41, 50, 60, 79, 80, 81, 100, 133, 200, 320} {
		for _, h := range []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 12, 24, 40, 120} {
			sizes = append(sizes, [2]int{w, h})
		}
	}
	check := func(what string) {
		t.Helper()
		if m.mode != modeConfirm {
			t.Fatalf("%s: no dialog: %q", what, m.status)
		}
		for _, sz := range sizes {
			m.Update(tea.WindowSizeMsg{Width: sz[0], Height: sz[1]})
			v := m.View().Content
			label := fmt.Sprintf("%s at %dx%d", what, sz[0], sz[1])
			if !fits(t, v, sz[0], sz[1], label) {
				t.FailNow()
			}
			if n := strings.Count(v, "\n") + 1; n != sz[1] {
				t.Fatalf("%s: %d lines", label, n)
			}
		}
		m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	}
	selectRow(t, m, "▸ gamma")
	key(m, "s")
	check("suspend")
	key(m, "esc")
	key(m, "f")
	check("free, unticked")
	replan := press(m, "space")
	press(m, "enter")
	check("free, planned again")
	drain(m, replan)
	check("free, ticked")
	fb.planRelease = func(string, app.ReleaseLevel, app.ReleaseOpts) (*app.ReleasePlan, error) {
		return nil, errors.New(strings.Repeat("a long error that wraps, "+long, 3))
	}
	key(m, "space") // unticked
	key(m, "space") // ticked: planning fails
	if m.confirm.optErr == "" {
		t.Fatal("no error after a failed replan")
	}
	check("free, failed to plan again")
}
