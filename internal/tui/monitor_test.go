package tui

import (
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/andreujuanc/atelier/internal/app"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/resource"
)

// monScene is scene's inventory with the host read (8 CPUs, 16G) and a
// shared image, the task image atl runs its containers from.
func monScene(s resScene) resource.Inventory {
	inv := scene(s)
	inv.Total.NCPU, inv.Total.MemTotal = 8, 16*gib
	// An image's size comes with the objects (image inspect).
	inv.Shared = []resource.Object{{Kind: resource.KindImage, ID: "sha256:task", Name: "atelier-task-me:latest",
		Refs: []string{"atelier-task-me:latest"}, Size: 2*gib + 900<<20}}
	return inv
}

// openMonitor is a model over fb (its scan ticks' delays in delays, when
// not nil) with the monitor view open, its disk pass done.
func openMonitor(t *testing.T, fb *fakeBackend, delays *[]time.Duration) *Model {
	t.Helper()
	m, _ := newTestWith(t, fb, func(m *Model) {
		m.after = func(d time.Duration, msg tea.Msg) tea.Cmd {
			if _, ok := msg.(scanTickMsg); ok && delays != nil {
				*delays = append(*delays, d)
			}
			return nil
		}
	})
	key(m, "M")
	if m.mode != modeResources || m.res == nil {
		t.Fatalf("M: mode %v", m.mode)
	}
	return m
}

// selectRow moves the view's selection to the row whose plain text
// contains text.
func selectRow(t *testing.T, m *Model, text string) {
	t.Helper()
	key(m, "home")
	for range 1000 {
		rows := m.resRows()
		c := m.res.cursor()
		c.resolve(rows)
		if c.cur >= 0 && strings.Contains(strings.Join(rows[c.cur].cells, " "), text) {
			return
		}
		before := c.cur
		key(m, "j")
		if m.res.cursor().cur == before {
			break
		}
	}
	t.Fatalf("no row with %q:\n%s", text, plainView(m))
}

// TestMonitorOpen: M opens the view from the task list with one disk pass
// and every row collapsed; the objects are scanned every scanEveryOpen
// while it is open, every scanEvery once closed; opening again within
// diskAgain measures nothing, after it once more; d measures (not twice at
// once); esc, q and M close it, and each opening starts collapsed.
func TestMonitorOpen(t *testing.T) {
	now := t0.Add(time.Hour)
	fb := &fakeBackend{tasks: resTasks(), inv: monScene(resScene{at: now, sandbox: true})}
	var delays []time.Duration
	m := openMonitor(t, fb, &delays)
	clock := now
	m.now = func() time.Time { return clock }
	if !slices.Equal(fb.parts, []resource.Part{resource.PartObjects, resource.PartDisk}) {
		t.Fatalf("parts after M: %v", fb.parts)
	}
	v := plainView(m)
	for _, want := range []string{"Monitor", "TOTAL", "▸ alpha", "▸ gamma", "▸ delta", "Finished · P prunes", "▸ omega", "Shared", "▸ images"} {
		if !strings.Contains(v, want) {
			t.Errorf("view lacks %q:\n%s", want, v)
		}
	}
	for _, hidden := range []string{"atl-gamma", "alpha_pgdata", "postgres:16", "atelier-task-me"} {
		if strings.Contains(v, hidden) {
			t.Errorf("%q shown with every row collapsed:\n%s", hidden, v)
		}
	}
	// The scan comes within scanEveryOpen of the last one, and each
	// result arms the next one scanEveryOpen later.
	if !slices.Equal(delays, []time.Duration{scanEvery, scanEveryOpen}) {
		t.Fatalf("tick delays %v", delays)
	}
	_, cmd := m.Update(scanTickMsg{seq: m.scanSeq})
	drain(m, cmd)
	if len(fb.parts) != 3 || delays[len(delays)-1] != scanEveryOpen {
		t.Fatalf("open: parts %v, delays %v", fb.parts, delays)
	}

	// d measures again; not while a pass runs.
	cmd = press(m, "d")
	if cmd == nil || !m.measuring || !strings.Contains(plainView(m), "measuring sizes…") {
		t.Fatalf("d: measuring %v\n%s", m.measuring, plainView(m))
	}
	if again := press(m, "d"); again != nil || !strings.Contains(m.status, "already") {
		t.Fatalf("d while measuring: %q", m.status)
	}
	drain(m, cmd)
	if n := strings.Count(fmt.Sprint(fb.parts), string(resource.PartDisk)); n != 2 || m.measuring {
		t.Fatalf("d: parts %v", fb.parts)
	}

	// Expanded, then closed: the next result arms scanEvery.
	selectRow(t, m, "gamma")
	key(m, "enter")
	if !strings.Contains(plainView(m), "atl-gamma") {
		t.Fatalf("enter did not expand gamma:\n%s", plainView(m))
	}
	for _, k := range []string{"esc", "q", "M"} {
		key(m, k)
		if m.mode != modeNormal || m.res != nil {
			t.Fatalf("%s: mode %v", k, m.mode)
		}
		if k != "M" {
			key(m, "M")
		}
	}
	_, cmd = m.Update(scanTickMsg{seq: m.scanSeq})
	drain(m, cmd)
	if delays[len(delays)-1] != scanEvery {
		t.Fatalf("closed: delays %v", delays)
	}
	// Opened again: collapsed; within diskAgain of the last pass, no
	// pass; after it, one.
	disk := func() int { return strings.Count(fmt.Sprint(fb.parts), string(resource.PartDisk)) }
	clock = clock.Add(diskAgain - time.Second)
	key(m, "M")
	if strings.Contains(plainView(m), "atl-gamma") || disk() != 2 {
		t.Fatalf("reopened: %d disk passes\n%s", disk(), plainView(m))
	}
	key(m, "esc")
	clock = clock.Add(time.Second)
	key(m, "M")
	if disk() != 3 {
		t.Fatalf("reopened after diskAgain: %d disk passes", disk())
	}
	// The task list never measures.
	key(m, "esc")
	key(m, "d") // the task list's d: done (asks)
	if disk() != 3 {
		t.Fatalf("the task list measured: %v", fb.parts)
	}
}

// TestMonitorExpand: enter and space expand and collapse a task, a
// finished task and the shared images; collapsing is display only (no
// backend call, no scan); the expanded rows and the selection stay across
// rescans; a selected object gone falls back to its task's row.
func TestMonitorExpand(t *testing.T) {
	now := t0.Add(time.Hour)
	fb := &fakeBackend{tasks: resTasks(), inv: monScene(resScene{at: now, sandbox: true})}
	m := openMonitor(t, fb, nil)
	calls, parts := len(fb.calls), len(fb.parts)
	for _, tc := range []struct{ row, k, shown string }{
		{"alpha", "enter", "alpha_pgdata"}, {"omega", "space", "omega-db-1"}, {"images", "enter", "atelier-task-me:latest"},
	} {
		selectRow(t, m, tc.row)
		key(m, tc.k)
		if v := plainView(m); !strings.Contains(v, tc.shown) || !strings.Contains(v, "▾ "+tc.row) {
			t.Errorf("%s %s: %q not shown:\n%s", tc.k, tc.row, tc.shown, v)
		}
	}
	// What alpha shows: its objects with kind and state.
	v := plainView(m)
	for _, want := range []string{"task ctr", "alpha-db-1", "anonymous", "3c9e3c…3c9e", "postgres:16", "pulled", "api"} {
		if !strings.Contains(v, want) {
			t.Errorf("expanded alpha lacks %q:\n%s", want, v)
		}
	}
	selectRow(t, m, "omega")
	key(m, "space")
	if strings.Contains(plainView(m), "omega-db-1") {
		t.Fatal("space did not collapse omega")
	}
	// enter on an object closes its task, on its row.
	selectRow(t, m, "alpha-db-1")
	key(m, "enter")
	if strings.Contains(plainView(m), "alpha-db-1") || !strings.HasPrefix(m.res.tree.key, "t:1") {
		t.Fatalf("enter on an object: key %q\n%s", m.res.tree.key, plainView(m))
	}
	if len(fb.calls) != calls || len(fb.parts) != parts {
		t.Fatalf("expanding called the backend: %v, parts %v", fb.calls[calls:], fb.parts[parts:])
	}

	// Across rescans.
	key(m, "enter")
	selectRow(t, m, "alpha-db-1")
	fb.inv = monScene(resScene{at: now.Add(time.Minute), sandbox: true})
	drain(m, m.scanNow())
	if v := plainView(m); !strings.Contains(v, "alpha-db-1") || !strings.Contains(v, "atelier-task-me:latest") {
		t.Fatalf("rescan collapsed:\n%s", v)
	}
	if m.res.tree.key != "o:1:container:a2" {
		t.Fatalf("rescan moved the selection to %q", m.res.tree.key)
	}
	// The object gone: its task's row.
	inv := monScene(resScene{at: now.Add(2 * time.Minute), sandbox: true})
	for i := range inv.Tasks {
		inv.Tasks[i].Objects = slices.DeleteFunc(inv.Tasks[i].Objects, func(o resource.Object) bool { return o.ID == "a2" })
	}
	fb.inv = inv
	drain(m, m.scanNow())
	plainView(m)
	if m.res.tree.key != "t:1" {
		t.Fatalf("object gone: selection %q", m.res.tree.key)
	}
}

// TestMonitorTotal: the TOTAL row is the whole workspace, CPU as a share
// of the host's CPUs and memory against its total; partial sizes show ≥
// and ?; CPU and memory are ? without a stats sample; narrower, it takes
// its compact form, then loses tasks, containers, CPU and memory.
func TestMonitorTotal(t *testing.T) {
	tot := resource.Total{Tasks: 5, Containers: 9, Running: 4, CPU: 302.4, NCPU: 8, Mem: 3*gib + 200<<20,
		MemTotal: 16 * gib, Disk: 9*gib + 400<<20}
	partial := tot
	partial.Disk, partial.Partial = 4*gib+100<<20, true
	for _, tc := range []struct {
		t       resource.Total
		sampled bool
		w       int
		want    string
	}{
		{tot, true, 200, "TOTAL  5 tasks · 9 containers (4 running)   CPU 38% of 8   MEM 3.2G of 16G   DISK 9.4G"},
		{partial, true, 200, "TOTAL  5 tasks · 9 containers (4 running)   CPU 38% of 8   MEM 3.2G of 16G   DISK ≥4.1G ?"},
		{tot, false, 200, "TOTAL  5 tasks · 9 containers (4 running)   CPU ? of 8   MEM ? of 16G   DISK 9.4G"},
		{resource.Total{Tasks: 1, Containers: 1, Running: 1, CPU: 12.5, Mem: gib, Disk: gib}, true, 200,
			"TOTAL  1 task · 1 container (1 running)   CPU 12%   MEM 1.0G   DISK 1.0G"},
		{tot, true, 86, "TOTAL  5 tasks · 9 containers (4 running)   CPU 38% of 8   MEM 3.2G of 16G   DISK 9.4G"},
		{tot, true, 85, "TOTAL  5 tasks  9 containers (4 running)  CPU 38% of 8  MEM 3.2G of 16G  DISK 9.4G"},
		{tot, true, 76, "TOTAL  5 tasks  9 ctr (4 run)  CPU 38% of 8  MEM 3.2G of 16G  DISK 9.4G"},
		{resource.Total{Tasks: 12, Containers: 23, Running: 11, CPU: 608, NCPU: 16, Mem: 12 * gib, MemTotal: 64 * gib,
			Disk: 104 * gib, Partial: true}, true, 76,
			"TOTAL  23 ctr (11 run)  CPU 38% of 16  MEM 12G of 64G  DISK ≥104G ?"},
		{tot, true, 62, "TOTAL  9 ctr (4 run)  CPU 38% of 8  MEM 3.2G of 16G  DISK 9.4G"},
		{tot, true, 60, "TOTAL  CPU 38% of 8  MEM 3.2G of 16G  DISK 9.4G"},
		{tot, true, 52, "TOTAL  CPU 38% of 8  MEM 3.2G of 16G  DISK 9.4G"},
		{tot, true, 45, "TOTAL  CPU 38%  MEM 3.2G of 16G  DISK 9.4G"},
		{tot, true, 40, "TOTAL  CPU 38%  MEM 3.2G  DISK 9.4G"},
		{tot, true, 30, "TOTAL  MEM 3.2G  DISK 9.4G"},
		{partial, true, 20, "TOTAL  DISK ≥4.1G ?"},
		{tot, true, 10, "TOTAL  DI…"},
		{tot, true, 1, "…"},
	} {
		got := ansiStrip(totalLine(tc.t, tc.sampled, tc.w))
		if got != tc.want {
			t.Errorf("at %d: %q, want %q", tc.w, got, tc.want)
		}
	}
	// In the view: the inventory's, ? and ≥ before any disk pass.
	now := t0.Add(time.Hour)
	fb := &fakeBackend{tasks: resTasks(), inv: monScene(resScene{at: now, sandbox: true})}
	m := openMonitor(t, fb, nil)
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
	v := plainView(m)
	if !strings.Contains(v, "TOTAL  4 tasks · 5 containers (2 running)   CPU 1.5% of 8   MEM 1.4G of 16G   DISK ≥438M ?") {
		t.Errorf("TOTAL row:\n%s", v)
	}
	// At 80 and 90 columns the host's totals show.
	for w, want := range map[int]string{
		80: "│ TOTAL  4 tasks  5 ctr (2 run)  CPU 1.5% of 8  MEM 1.4G of 16G  DISK ≥438M ?  │",
		90: "│ TOTAL  4 tasks  5 containers (2 running)  CPU 1.5% of 8  MEM 1.4G of 16G  DISK ≥438M ? │",
	} {
		m.Update(tea.WindowSizeMsg{Width: w, Height: 24})
		if v := plainView(m); !strings.Contains(v, want) {
			t.Errorf("TOTAL row at %d:\n%s", w, v)
		}
		// The columns take the box's width: the last ends at its edge.
		if v := plainView(m); !regexp.MustCompile(`TASK +STATUS +STATE +CPU +MEM +SIZE │`).MatchString(v) ||
			!regexp.MustCompile(`▸ gamma +active +running +12% +1\.4G +\? │`).MatchString(v) {
			t.Errorf("columns at %d:\n%s", w, v)
		}
	}
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
	if !strings.Contains(v, "sizes: d measures") {
		t.Errorf("no sizes yet, not said:\n%s", v)
	}
	fb.inv = monScene(resScene{at: now, diskAt: now.Add(-40 * time.Second), sandbox: true})
	drain(m, m.scanNow())
	if v := plainView(m); !strings.Contains(v, "docker ok") || !strings.Contains(v, "sizes 40s ago") ||
		!strings.Contains(v, "suspended · 1.8G freeable              5.4G") || !strings.Contains(v, "≥700M") {
		t.Errorf("measured:\n%s", v)
	}
}

func ansiStrip(s string) string { return plainLines([]string{s})[0] }

// TestMonitorActions: o starts or stops a container a task created, at
// once; x asks first, then removes; P plans a prune and asks, with what
// goes; l and ! run atl res logs -f and atl res shell on the terminal;
// the task container, a shared image and a worktree are refused, saying
// what to use; one action at a time; a cancelled dialog does nothing.
func TestMonitorActions(t *testing.T) {
	now := t0.Add(time.Hour)
	fb := &fakeBackend{tasks: resTasks(), inv: monScene(resScene{at: now, sandbox: true})}
	m := openMonitor(t, fb, nil)
	for _, slug := range []string{"alpha", "gamma"} {
		selectRow(t, m, slug)
		key(m, "enter")
	}
	scans := len(fb.parts)

	// o: start a stopped container, stop a running one; no question.
	fb.resText = "container alpha-db-1: started"
	selectRow(t, m, "alpha-db-1")
	key(m, "o")
	if c := fb.last("PlanResource"); c == nil || c.args[0] != app.ResourceStart {
		t.Fatalf("o on a stopped container: %+v", fb.calls)
	}
	if c := fb.last("ResourceAction"); c == nil || c.args[0] != app.ResourceStart || m.mode != modeResources {
		t.Fatalf("o: action %+v, mode %v", c, m.mode)
	}
	if m.status != "container alpha-db-1: started" || !m.statusOK || m.resBusy != "" || len(fb.parts) != scans+1 {
		t.Fatalf("o: status %q, busy %q, parts %v", m.status, m.resBusy, fb.parts)
	}
	selectRow(t, m, "gamma-db-1")
	key(m, "o")
	if c := fb.last("ResourceAction"); c.args[0] != app.ResourceStop {
		t.Fatalf("o on a running container: %+v", c)
	}

	// x: asks first; esc cancels; enter removes.
	actions := fb.count("ResourceAction")
	selectRow(t, m, "alpha_pgdata")
	key(m, "x")
	if m.mode != modeConfirm || m.confirm == nil || m.confirm.res == nil {
		t.Fatalf("x: mode %v", m.mode)
	}
	v := plainView(m)
	for _, want := range []string{"Remove", "Remove volume alpha_pgdata?", "remove volume alpha_pgdata and its data", "enter confirm"} {
		if !strings.Contains(v, want) {
			t.Errorf("x's dialog lacks %q:\n%s", want, v)
		}
	}
	key(m, "esc")
	if m.mode != modeResources || fb.count("ResourceAction") != actions || m.status != "remove volume alpha_pgdata cancelled" {
		t.Fatalf("esc: mode %v, status %q", m.mode, m.status)
	}
	key(m, "x")
	fb.resText, fb.resErr = "volume alpha_pgdata: in use, kept", nil
	key(m, "enter")
	if fb.count("ResourceAction") != actions+1 || m.mode != modeResources || m.status != "volume alpha_pgdata: in use, kept" {
		t.Fatalf("x confirmed: mode %v, status %q", m.mode, m.status)
	}
	// An action that fails says so, with what it did.
	fb.resText, fb.resErr = "", errors.New("docker cannot be reached: down")
	selectRow(t, m, "gamma_default")
	key(m, "x")
	key(m, "enter")
	if !m.statusErr || m.status != "remove network gamma_default: docker cannot be reached: down" {
		t.Fatalf("failed x: %q", m.status)
	}

	// Refused: the task container (o, x), a worktree, a shared image, a
	// network for o; a task row.
	planned := fb.count("PlanResource")
	for _, tc := range []struct{ row, k, says string }{
		{"atl-alpha", "o", "S in the task list restarts it"},
		{"atl-gamma", "x", "task container of gamma"},
		{"api", "x", "closing the task (d or c in the task list)"},
		{"gamma_default", "o", "is not a container"},
		{"gamma_data", "l", "is not a container"},
		{"alpha-db-1", "!", "is not running"},
		{"▾ gamma", "x", "select an object"},
	} {
		selectRow(t, m, tc.row)
		key(m, tc.k)
		if !strings.Contains(m.status, tc.says) || m.mode != modeResources {
			t.Errorf("%s on %s: %q, mode %v", tc.k, tc.row, m.status, m.mode)
		}
	}
	selectRow(t, m, "images")
	key(m, "enter")
	selectRow(t, m, "atelier-task-me")
	key(m, "x")
	if !strings.Contains(m.status, "shared image") {
		t.Errorf("x on a shared image: %q", m.status)
	}
	if fb.count("PlanResource") != planned {
		t.Fatalf("a refusal planned: %+v", fb.calls)
	}

	// l and !: the docker commands of atl res logs -f and atl res shell,
	// by full ID, run on the terminal; a refusal is told.
	for _, tc := range []struct{ row, k, call, argv string }{
		{"gamma-db-1", "l", "ResourceLogs", "[docker logs --follow --tail 200 g2]"},
		{"atl-gamma", "!", "ResourceShell", "[docker exec -it g1 sh]"},
	} {
		selectRow(t, m, tc.row)
		msg, ok := press(m, tc.k)().(resCommandMsg)
		if !ok || fmt.Sprint(msg.argv) != tc.argv || fb.last(tc.call) == nil || m.resBusy == "" {
			t.Fatalf("%s: %+v, busy %q", tc.k, msg, m.resBusy)
		}
		if _, run := m.Update(msg); run == nil || m.resBusy != "" {
			t.Fatalf("%s: nothing run, busy %q", tc.k, m.resBusy)
		}
	}
	fb.cmdErr = errors.New(`no container "g1" among the resources of this workspace's tasks`)
	key(m, "!")
	if !m.statusErr || !strings.HasPrefix(m.status, "shell atl-gamma: no container") {
		t.Fatalf("refused shell: %q", m.status)
	}
	fb.cmdErr = nil

	// One action at a time.
	selectRow(t, m, "gamma-db-1")
	plan := press(m, "o")
	if m.resBusy == "" || !strings.Contains(plainView(m), "working…") {
		t.Fatalf("o in flight: busy %q", m.resBusy)
	}
	key(m, "x")
	key(m, "P")
	if !strings.HasPrefix(m.status, "busy: ") || fb.count("PlanPrune") != 0 {
		t.Fatalf("second action: %q", m.status)
	}
	drain(m, plan)
	if m.resBusy != "" {
		t.Fatalf("busy after: %q", m.resBusy)
	}

	// P: nothing to do, then a plan that asks.
	fb.prunePlan = &app.PrunePlan{Skipped: []app.PruneSkip{{Task: model.Task{Slug: "omega", Status: model.StatusDone}, Reason: "it has a live session"}}}
	key(m, "P")
	if m.mode != modeResources || m.status != "nothing to prune: skip task omega (done): it has a live session" {
		t.Fatalf("P with nothing: mode %v, %q", m.mode, m.status)
	}
	fb.prunePlan = &app.PrunePlan{Tasks: []app.PruneTask{{Task: model.Task{Slug: "omega", Status: model.StatusDone},
		Objects: []resource.Object{{Kind: resource.KindContainer, ID: "o1", Name: "omega-db-1", State: "exited"}}}}}
	fb.pruneRes = &app.PruneResult{Tasks: []app.PrunedTask{{Task: model.Task{Slug: "omega"}, Freed: 5 << 20}}}
	key(m, "P")
	v = plainView(m)
	for _, want := range []string{"Prune", "task omega (done)", "remove containers: omega-db-1 (exited)", "kill its tmux session"} {
		if !strings.Contains(v, want) {
			t.Errorf("P's dialog lacks %q:\n%s", want, v)
		}
	}
	key(m, "n")
	if fb.count("Prune") != 0 || m.status != "prune cancelled" || m.mode != modeResources {
		t.Fatalf("P cancelled: %q", m.status)
	}
	key(m, "P")
	key(m, "enter")
	if fb.count("Prune") != 1 || m.status != "pruned 1 task (5.0M)" || m.mode != modeResources {
		t.Fatalf("P confirmed: %q, mode %v", m.status, m.mode)
	}
	// A plan that fails.
	fb.prunePlanErr = errors.New("cannot read everything: docker ps: timeout")
	key(m, "P")
	if !m.statusErr || m.status != "prune: cannot read everything: docker ps: timeout" {
		t.Fatalf("P failed: %q", m.status)
	}
}

// TestMonitorKeysAreItsOwn: the task list's keys do nothing in the view
// (it binds each key once): no backend call, no other mode; ? shows its
// own keys and any key goes back to it.
func TestMonitorKeysAreItsOwn(t *testing.T) {
	now := t0.Add(time.Hour)
	fb := &fakeBackend{tasks: resTasks(), inv: monScene(resScene{at: now, sandbox: true})}
	m := openMonitor(t, fb, nil)
	calls := len(fb.calls)
	for _, k := range []string{"n", "s", "S", "r", "c", "p", "a", "m", "t", "D", "1", "5", "A", "L", "w", "U", "H", "R", "g", "/", "f"} {
		if cmd := press(m, k); cmd != nil {
			t.Errorf("%s in the view returned a command", k)
		}
		if m.mode != modeResources || m.res == nil {
			t.Fatalf("%s left the view: mode %v", k, m.mode)
		}
	}
	if len(fb.calls) != calls {
		t.Fatalf("task list keys reached the backend: %+v", fb.calls[calls:])
	}
	key(m, "?")
	v := plainView(m)
	for _, want := range []string{"Keys", "expand or collapse", "prune what finished tasks left", "a shell in a running container"} {
		if !strings.Contains(v, want) {
			t.Errorf("the view's keys lack %q:\n%s", want, v)
		}
	}
	key(m, "x")
	if m.mode != modeResources || m.confirm != nil {
		t.Fatalf("the key closing ? acted: mode %v", m.mode)
	}
	// The task list's key reference names M.
	key(m, "esc")
	key(m, "?")
	if !strings.Contains(plainView(m), "monitor: resources") {
		t.Errorf("? lacks M:\n%s", plainView(m))
	}
}

// TestMonitorImages: tab lists every image once, the largest first, with
// the tasks that have it (shared: atl's own); x removes one of a task's;
// tab goes back to the tree, as it was.
func TestMonitorImages(t *testing.T) {
	now := t0.Add(time.Hour)
	inv := monScene(resScene{at: now, sandbox: true})
	// gamma has postgres:16 too.
	var pg resource.Object
	for _, o := range inv.Tasks[0].Objects {
		if o.Kind == resource.KindImage {
			pg = o
		}
	}
	for i := range inv.Tasks {
		if inv.Tasks[i].Task.Slug == "gamma" {
			inv.Tasks[i].Objects = append(inv.Tasks[i].Objects, pg)
		}
	}
	fb := &fakeBackend{tasks: resTasks(), inv: inv}
	m := openMonitor(t, fb, nil)
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	selectRow(t, m, "gamma")
	key(m, "tab")
	v := plainView(m)
	// The largest first, REF taking the room left: the last column ends
	// at the box.
	ref := regexp.MustCompile(`atelier-task-me:latest +2\.9G  shared       │`).FindStringIndex(v)
	pgAt := regexp.MustCompile(`postgres:16 +438M  alpha, gamma │`).FindStringIndex(v)
	if !strings.Contains(v, "REF") || !strings.Contains(v, "TASKS") || ref == nil || pgAt == nil || pgAt[0] < ref[0] ||
		strings.Count(v, "postgres:16") != 1 {
		t.Fatalf("images list:\n%s", v)
	}
	selectRow(t, m, "postgres")
	key(m, "x")
	if m.mode != modeConfirm {
		t.Fatalf("x on an image: mode %v, %q", m.mode, m.status)
	}
	if c := fb.last("PlanResource"); c == nil || c.args[0] != app.ResourceRm || c.args[1].([]resource.Object)[0].ID != "sha256:pg" {
		t.Fatalf("x on an image planned %+v", c)
	}
	key(m, "esc")
	key(m, "tab")
	if m.res.images || m.res.tree.key != "t:3" {
		t.Fatalf("back to the tree: images %v, selection %q", m.res.images, m.res.tree.key)
	}
}

// TestMonitorDisk: a disk pass's inventory is kept with its sizes; one
// whose objects are older than those shown is not, and a scan brings the
// sizes with newer objects; its error is said, unless docker is down.
func TestMonitorDisk(t *testing.T) {
	now := t0.Add(time.Hour)
	fb := &fakeBackend{tasks: resTasks(), inv: monScene(resScene{at: now, sandbox: true})}
	m := openMonitor(t, fb, nil)
	m.Update(diskMsg{inv: monScene(resScene{at: now, diskAt: now, sandbox: true})})
	if m.inv.DiskAt.IsZero() {
		t.Fatal("the disk pass's sizes not kept")
	}
	parts := len(fb.parts)
	cmd := m.measured(diskMsg{inv: monScene(resScene{at: now.Add(-time.Minute), diskAt: now.Add(time.Second), sandbox: true})})
	if cmd == nil || m.inv.DiskAt != now {
		t.Fatalf("an older inventory kept: %v", m.inv.DiskAt)
	}
	drain(m, cmd)
	if len(fb.parts) != parts+1 || fb.parts[parts] != resource.PartObjects {
		t.Fatalf("no scan after an older disk pass: %v", fb.parts)
	}
	m.Update(diskMsg{inv: *m.inv, err: errors.New("resources: docker system df: timed out")})
	if !m.statusErr || m.status != "sizes: docker system df: timed out" {
		t.Fatalf("disk error: %q", m.status)
	}
	m.setStatus("")
	down := monScene(resScene{at: now.Add(time.Hour), down: true, sandbox: true})
	m.Update(diskMsg{inv: down, err: down.Docker})
	if m.status != "" || !strings.Contains(plainView(m), "docker not reachable") {
		t.Fatalf("docker down: %q\n%s", m.status, plainView(m))
	}
}

// TestMonitorFits: at every size from 1×1 to very large, with long names,
// CJK and emoji, hundreds of objects expanded, unknown sizes, docker down,
// nothing at all or nothing read yet, in the tree and the images list,
// with the dialogs and the key reference open: no line is wider than the
// screen, and the screen is exactly as high as the terminal.
func TestMonitorFits(t *testing.T) {
	now := t0.Add(time.Hour)
	long := strings.Repeat("ラベル🙂-a-rather-long-name-", 6)
	wide := func(inv resource.Inventory) resource.Inventory {
		for i := range inv.Tasks {
			inv.Tasks[i].Task.Slug = long + inv.Tasks[i].Task.Slug
			for j := range inv.Tasks[i].Objects {
				inv.Tasks[i].Objects[j].Name = "名前🐳" + long + inv.Tasks[i].Objects[j].Name
				inv.Tasks[i].Objects[j].State += " 状態🙂"
			}
		}
		for j := range inv.Shared {
			inv.Shared[j].Name = "共有🙂" + long
		}
		inv.Total.Tasks, inv.Total.Containers, inv.Total.Running = 123456, 987654, 456789
		return inv
	}
	scenes := map[string]func() resource.Inventory{
		"measured": func() resource.Inventory { return monScene(resScene{at: now, diskAt: now, sandbox: true}) },
		"unknown":  func() resource.Inventory { return monScene(resScene{at: now, sandbox: true}) },
		"many":     func() resource.Inventory { return monScene(resScene{at: now, sandbox: true, many: 400}) },
		"wide": func() resource.Inventory {
			return wide(monScene(resScene{at: now, diskAt: now, sandbox: true, many: 30}))
		},
		"down":  func() resource.Inventory { return monScene(resScene{at: now, down: true, sandbox: true}) },
		"empty": func() resource.Inventory { return resource.Inventory{ObjectsAt: now, Sandbox: true} },
	}
	sizes := [][2]int{}
	for _, w := range []int{1, 2, 3, 5, 8, 12, 17, 23, 24, 30, 39, 40, 41, 50, 60, 79, 80, 81, 100, 133, 200, 320} {
		for _, h := range []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 12, 24, 40, 120} {
			sizes = append(sizes, [2]int{w, h})
		}
	}
	check := func(m *Model, what string) {
		t.Helper()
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
	for name, mk := range scenes {
		inv := mk()
		fb := &fakeBackend{tasks: resTasks(), inv: inv, invErr: inv.Docker}
		fb.prunePlan = &app.PrunePlan{Tasks: []app.PruneTask{{Task: model.Task{Slug: long, Status: model.StatusDone},
			Objects: []resource.Object{{Kind: resource.KindContainer, ID: "o1", Name: long, State: "exited"}}}}}
		m := openMonitor(t, fb, nil)
		check(m, name+", collapsed")
		// Every row expanded, the selection at the end.
		for range 2 {
			rows := m.resRows()
			for _, r := range rows {
				if r.group {
					m.res.open[r.id] = true
				}
			}
		}
		key(m, "end")
		check(m, name+", expanded, at the end")
		key(m, "home")
		check(m, name+", expanded, at the top")
		if c := m.res.cursor(); len(m.resRows()) > 0 && c.cur < 0 {
			t.Fatalf("%s: nothing selected", name)
		}
		key(m, "tab")
		check(m, name+", images")
		key(m, "tab")
		key(m, "?")
		check(m, name+", keys")
		key(m, "esc")
		key(m, "P")
		if m.mode != modeConfirm {
			t.Fatalf("%s: P opened no dialog: %q", name, m.status)
		}
		check(m, name+", prune dialog")
		key(m, "esc")
		if name != "down" && name != "empty" {
			selectRow(t, m, "gamma_data")
			key(m, "x")
			if m.mode != modeConfirm {
				t.Fatalf("%s: x opened no dialog: %q", name, m.status)
			}
			check(m, name+", remove dialog")
			key(m, "esc")
		}
		m.setStatusErr(strings.Repeat("a long error that wraps, "+long, 4), true)
		check(m, name+", error")
	}
	// Nothing read yet.
	fb := &fakeBackend{tasks: resTasks(), inv: monScene(resScene{at: now, sandbox: true})}
	m := openMonitor(t, fb, nil)
	m.inv = nil
	if !strings.Contains(plainView(m), "scanning…") {
		t.Fatalf("before the first scan:\n%s", plainView(m))
	}
	check(m, "nothing read")
}

// TestMonitorScrolls: with hundreds of objects the rows scroll within the
// height, the selection always shown, and the box says how many rows are
// above and below.
func TestMonitorScrolls(t *testing.T) {
	now := t0.Add(time.Hour)
	fb := &fakeBackend{tasks: resTasks(), inv: monScene(resScene{at: now, sandbox: true, many: 300})}
	m := openMonitor(t, fb, nil)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 20})
	selectRow(t, m, "gamma")
	key(m, "enter")
	for range 50 {
		key(m, "pgdown")
		key(m, "j")
		v := plainView(m)
		rows := m.resRows()
		sel := rows[m.res.tree.cur]
		name := strings.TrimSpace(sel.cells[rcName])
		if !strings.Contains(v, "▌ "+name) && !strings.Contains(v, "▌   "+name) && !strings.Contains(v, "▌     "+name) {
			t.Fatalf("selection %q not shown:\n%s", name, v)
		}
	}
	if v := plainView(m); !strings.Contains(v, "↑ ") || !strings.Contains(v, " more") {
		t.Fatalf("no scroll hint:\n%s", v)
	}
	key(m, "end")
	if v := plainView(m); !strings.Contains(v, "atelier-task-me") && !strings.Contains(v, "▸ images") {
		t.Fatalf("end does not show the last row:\n%s", v)
	}
}

// TestMonitorTerminal: the logs wait for enter at their end, however they
// ended (ctrl+c ends -f); a shell goes back at once, unless it failed,
// which the status line then says; the logs' end is never an error.
func TestMonitorTerminal(t *testing.T) {
	run := func(op, script string) (string, error) {
		x := resExec(op, "db-1", exec.Command("sh", "-c", script))
		x.cmd.Stdin = strings.NewReader("")
		var term strings.Builder
		x.SetStdin(strings.NewReader("\n"))
		x.SetStdout(&term)
		x.SetStderr(&term)
		err := x.Run()
		return term.String(), err
	}
	if out, err := run("logs", "echo line; exit 130"); err == nil || !strings.Contains(out, "line") ||
		!strings.Contains(out, "The logs of db-1 ended. Press enter to go back to atelier.") {
		t.Errorf("logs: %v %q", err, out)
	}
	// A shell whose last command failed, exited as usual: no failure.
	lastFailed, err := run("shell", "false; exit 1")
	if err == nil || strings.Contains(lastFailed, "Press enter") || shellFailed(err) {
		t.Errorf("shell after a failed command: %v %q", err, lastFailed)
	}
	if out, err := run("shell", "echo hi"); err != nil || strings.Contains(out, "Press enter") {
		t.Errorf("shell: %v %q", err, out)
	}
	// docker exec's own statuses: the shell did not start.
	var notStarted []error
	for _, code := range []int{125, 126, 127} {
		out, err := run("shell", fmt.Sprintf("echo cannot exec >&2; exit %d", code))
		if !shellFailed(err) || !strings.Contains(out, fmt.Sprintf("The shell in db-1 did not start (exit status %d). Press enter", code)) {
			t.Errorf("exit %d: %v %q", code, err, out)
		}
		notStarted = append(notStarted, err)
	}
	if !shellFailed(exec.Command("/nonexistent/docker").Run()) {
		t.Error("docker not run: not a failure")
	}

	fb := &fakeBackend{tasks: resTasks(), inv: monScene(resScene{at: t0.Add(time.Hour), sandbox: true})}
	m := openMonitor(t, fb, nil)
	_, logsErr := run("logs", "exit 1")
	m.Update(execDoneMsg{op: "res logs", slug: "db-1", err: logsErr})
	_, lastErr := run("shell", "exit 1")
	m.Update(execDoneMsg{op: "res shell", slug: "db-1", err: lastErr})
	if m.status != "" || m.mode != modeResources {
		t.Fatalf("logs ended, shell exited 1: %q, mode %v", m.status, m.mode)
	}
	m.Update(execDoneMsg{op: "res shell", slug: "db-1", err: notStarted[2]})
	if !m.statusErr || m.status != "shell db-1: did not start: exit status 127" || m.mode != modeResources {
		t.Fatalf("shell not started: %q, mode %v", m.status, m.mode)
	}
}
