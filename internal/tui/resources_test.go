package tui

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/andreujuanc/atelier/internal/app"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/resource"
	"github.com/andreujuanc/atelier/internal/sandbox"
)

const gib = int64(1) << 30

// resTasks are the tasks of the resource tests: sampleTasks, and a done
// task that left a container and a network (omega).
func resTasks() []app.TaskView {
	return append(sampleTasks(), tv(5, "omega", model.StatusDone))
}

// resScene describes the inventory scene builds.
type resScene struct {
	at      time.Time // the object scan's time
	diskAt  time.Time // the disk pass's; zero: none ran
	down    bool      // docker could not be reached
	sandbox bool
	// many adds that many more running containers to gamma.
	many int
}

// scene is the inventory a scan of resTasks' resources would make
// (resource.Attribute, as the Scanner makes it):
//   - alpha (active, ran, no live session): suspended. Its task container
//     and a db container, stopped; a labelled and an anonymous volume; a
//     pulled image; its api worktree;
//   - gamma (active, a live session): running. Its task container and a
//     db container with stats, a network, a volume;
//   - delta (review, ran): freed. Only its worktree, partly read;
//   - omega (done): a stopped container and a network left.
//
// The sizes are measured when s.diskAt is set.
func scene(s resScene) resource.Inventory {
	label := func(k, v string) map[string]string { return map[string]string{k: v} }
	ctr := func(id, name, state string, labels map[string]string) resource.RawObject {
		return resource.RawObject{Object: resource.Object{Kind: resource.KindContainer, ID: id, Name: name, State: state, ImageID: "sha256:img", Size: -1}, Labels: labels}
	}
	raw := resource.Raw{
		Objects: []resource.RawObject{
			ctr("a1", "atl-alpha", "exited", label(sandbox.LabelAgent, "sb-alpha")),
			ctr("a2", "alpha-db-1", "exited", label(sandbox.LabelTask, "sb-alpha")),
			{Object: resource.Object{Kind: resource.KindVolume, ID: "alpha_pgdata", Name: "alpha_pgdata", Size: -1}, Labels: label(sandbox.LabelTask, "sb-alpha")},
			{Object: resource.Object{Kind: resource.KindVolume, ID: strings.Repeat("3c9e", 16), Name: strings.Repeat("3c9e", 16), Size: -1},
				Labels: map[string]string{"com.docker.volume.anonymous": ""}},
			{Object: resource.Object{Kind: resource.KindImage, ID: "sha256:pg", Refs: []string{"postgres:16"}, Size: 438 << 20}},
			ctr("g1", "atl-gamma", "running", label(sandbox.LabelAgent, "sb-gamma")),
			ctr("g2", "gamma-db-1", "running", label(sandbox.LabelTask, "sb-gamma")),
			{Object: resource.Object{Kind: resource.KindNetwork, ID: "n1", Name: "gamma_default"}, Labels: label(sandbox.LabelTask, "sb-gamma")},
			{Object: resource.Object{Kind: resource.KindVolume, ID: "gamma_data", Name: "gamma_data", Size: -1}, Labels: label(sandbox.LabelTask, "sb-gamma")},
			ctr("o1", "omega-db-1", "exited", label(sandbox.LabelTask, "sb-omega")),
			{Object: resource.Object{Kind: resource.KindNetwork, ID: "n2", Name: "omega_default"}, Labels: label(sandbox.LabelTask, "sb-omega")},
		},
		Stats: map[string]resource.Stats{
			"g1": {CPU: 9.2, Mem: gib + 100<<20, At: s.at},
			"g2": {CPU: 3, Mem: 280 << 20, At: s.at},
		},
		Worktrees: map[string]bool{"/w/alpha/api": true, "/w/delta/api": true},
		Sandbox:   s.sandbox,
		ObjectsAt: s.at, StatsAt: s.at, DiskAt: s.diskAt,
	}
	for i := range s.many {
		id := fmt.Sprintf("m%d", i)
		raw.Objects = append(raw.Objects, ctr(id, "gamma-svc-"+id, "running", label(sandbox.LabelTask, "sb-gamma")))
		raw.Stats[id] = resource.Stats{CPU: 50, Mem: 3 * gib, At: s.at}
	}
	if !s.diskAt.IsZero() {
		m := func(n int64) resource.Measure { return resource.Measure{Size: n, At: s.diskAt} }
		raw.Containers = map[string]resource.Measure{"a1": m(gib + 200<<20), "a2": m(640 << 20), "o1": m(5 << 20)}
		raw.Volumes = map[string]resource.Measure{"alpha_pgdata": m(800 << 20), strings.Repeat("3c9e", 16): m(50 << 20)}
		raw.Du = map[string]resource.Measure{"/w/alpha/api": m(2*gib + 300<<20),
			"/w/delta/api": {Size: 700 << 20, Partial: true, At: s.diskAt}}
	}
	if s.down {
		raw.Objects, raw.Stats = nil, nil
		raw.Docker = errors.New("Cannot connect to the Docker daemon at unix:///var/run/docker.sock")
	}
	tasks := []resource.Task{
		{ID: 1, Slug: "alpha", Status: model.StatusActive, SandboxID: "sb-alpha", Worktrees: []string{"/w/alpha/api"}, Ran: true},
		{ID: 2, Slug: "beta", Status: model.StatusBacklog, SandboxID: "sb-beta"},
		{ID: 3, Slug: "gamma", Status: model.StatusActive, SandboxID: "sb-gamma", Live: 1, Ran: true},
		{ID: 4, Slug: "delta", Status: model.StatusReview, SandboxID: "sb-delta", Worktrees: []string{"/w/delta/api"}, Ran: true},
		{ID: 5, Slug: "omega", Status: model.StatusDone, SandboxID: "sb-omega", Ran: true},
	}
	images := []resource.ImageRow{{TaskID: 1, ImageID: "sha256:pg", Ref: "docker.io/library/postgres:16", Kind: "pulled", At: s.at}}
	volumes := []resource.VolumeRow{{TaskID: 1, Name: strings.Repeat("3c9e", 16)}}
	return resource.Attribute(raw, tasks, images, volumes, nil)
}

// panelText is task slug's Resources block at width w, plain, one line
// each.
func panelText(t *testing.T, m *Model, slug string, w int) []string {
	t.Helper()
	for _, v := range m.tasks {
		if v.Task.Slug == slug {
			return plainLines(m.resourceLines(v.Task, w))
		}
	}
	t.Fatalf("no task %s", slug)
	return nil
}

// TestScanChain: the object scan runs as one chain while the TUI runs:
// Init starts it, each result arms the next tick, a tick of an older link
// or one while a scan runs starts nothing, a status change or a release
// that ends scans at once. Nothing ever asks for the disk, and the 1s
// refresh, the selection and the panel never scan.
func TestScanChain(t *testing.T) {
	now := t0.Add(time.Hour)
	fb := &fakeBackend{tasks: resTasks(), inv: scene(resScene{at: now, sandbox: true})}
	m, sched := newTest(t, fb)
	ticks := func() []scanTickMsg {
		var out []scanTickMsg
		for _, msg := range *sched {
			if tick, ok := msg.(scanTickMsg); ok {
				out = append(out, tick)
			}
		}
		return out
	}
	if !slices.Equal(fb.parts, []resource.Part{resource.PartObjects}) || m.scanning || m.inv == nil {
		t.Fatalf("Init: parts %v, scanning %v, inv %v", fb.parts, m.scanning, m.inv)
	}
	if tk := ticks(); len(tk) != 1 || tk[0].seq != m.scanSeq {
		t.Fatalf("Init's scan armed %v (seq %d)", tk, m.scanSeq)
	}
	first := ticks()[0]

	// The 1s refresh, moving and drawing read no resources.
	*sched = nil
	for range 3 {
		_, cmd := m.Update(listTickMsg{})
		drain(m, cmd)
	}
	selectTask(t, m, "alpha")
	key(m, "j")
	plainView(m)
	if len(fb.parts) != 1 || len(ticks()) != 0 {
		t.Fatalf("scanned outside the chain: parts %v, ticks %v", fb.parts, ticks())
	}

	// The tick scans; its result arms the next one.
	_, cmd := m.Update(first)
	if !m.scanning || cmd == nil {
		t.Fatal("tick started no scan")
	}
	if _, again := m.Update(first); again != nil {
		t.Fatal("a tick while a scan runs started another")
	}
	drain(m, cmd)
	if len(fb.parts) != 2 || m.scanning || len(ticks()) != 1 || ticks()[0].seq != m.scanSeq {
		t.Fatalf("after the tick: parts %v, scanning %v, ticks %v (seq %d)", fb.parts, m.scanning, ticks(), m.scanSeq)
	}
	if _, stale := m.Update(first); stale != nil {
		t.Fatal("an older link's tick started a scan")
	}
	pending := ticks()[0]

	// A status change that ends scans at once; the tick armed before is
	// dropped, and the new result arms one.
	*sched = nil
	selectTask(t, m, "alpha")
	key(m, "1") // backlog: nothing runs, it asks nothing
	if fb.count("ChangeStatus") != 1 || len(fb.parts) != 3 {
		t.Fatalf("status change: %d changes, parts %v", fb.count("ChangeStatus"), fb.parts)
	}
	if _, cmd := m.Update(pending); cmd != nil {
		t.Fatal("the tick armed before the status change's scan started one")
	}
	if tk := ticks(); len(tk) != 1 || tk[0].seq != m.scanSeq {
		t.Fatalf("after the status change: ticks %v (seq %d)", tk, m.scanSeq)
	}

	// Asked for while one runs: once it ends, at once, and one tick.
	*sched = nil
	_, cmd = m.Update(ticks0(t, m))
	if !m.scanning {
		t.Fatal("no scan in flight")
	}
	if c := m.scanNow(); c != nil || !m.rescan {
		t.Fatal("a scan started while one runs")
	}
	drain(m, cmd)
	if len(fb.parts) != 5 || m.scanning || m.rescan || len(ticks()) != 1 {
		t.Fatalf("rescan: parts %v, scanning %v, rescan %v, ticks %v", fb.parts, m.scanning, m.rescan, ticks())
	}
	for _, p := range fb.parts {
		if p != resource.PartObjects {
			t.Fatalf("the TUI asked for %q: %v", p, fb.parts)
		}
	}
}

// ticks0 is the tick the model's chain has armed now.
func ticks0(t *testing.T, m *Model) scanTickMsg {
	t.Helper()
	if m.scanning {
		t.Fatal("a scan runs: no tick is armed")
	}
	return scanTickMsg{seq: m.scanSeq}
}

// TestScanResults: an inventory older than the one shown is not kept; the
// error of a scan is shown short, unless docker could not be reached or
// another scan ran; a stopped TUI keeps what it had and arms nothing.
func TestScanResults(t *testing.T) {
	now := t0.Add(time.Hour)
	fb := &fakeBackend{tasks: resTasks(), inv: scene(resScene{at: now.Add(-5 * time.Second), sandbox: true})}
	m, sched := newTest(t, fb)
	selectTask(t, m, "gamma")
	if got := strings.Join(panelText(t, m, "gamma", 200), "\n"); !strings.Contains(got, "containers 2 (2 running)") {
		t.Fatalf("panel:\n%s", got)
	}
	// The tasks could not be read: the objects stay as they were, with
	// their age once stale; the error, workspace-wide, is the status
	// line's, once while it lasts, never the panel's.
	m.now = func() time.Time { return now.Add(2 * time.Minute) }
	*sched = nil
	failed := errors.New("resources: cannot read the tasks: database is locked")
	m.Update(scanMsg{err: failed})
	got := strings.Join(panelText(t, m, "gamma", 200), "\n")
	if !strings.Contains(got, "containers 2 (2 running)") || !strings.Contains(got, "updated 2m ago") || strings.Contains(got, "database") {
		t.Errorf("failed scan, panel:\n%s", got)
	}
	if !m.statusErr || m.status != failed.Error() || !strings.Contains(plainView(m), "✗ "+failed.Error()) {
		t.Errorf("failed scan, status %q (err %v)", m.status, m.statusErr)
	}
	if len(*sched) != 1 {
		t.Fatalf("a failed scan armed %v", *sched)
	}
	m.setStatus("")
	m.Update(scanMsg{err: failed})
	if m.status != "" {
		t.Errorf("the same error shown again: %q", m.status)
	}
	// A busy part is no news.
	m.Update(scanMsg{inv: fb.inv, err: resource.ErrBusy})
	if m.status != "" || m.invErr != failed.Error() {
		t.Fatalf("busy: status %q, invErr %q", m.status, m.invErr)
	}
	// An error docker gave without prefix is named.
	m.Update(scanMsg{inv: fb.inv, err: errors.New("docker info: permission denied")})
	if m.status != "resources: docker info: permission denied" {
		t.Errorf("host error: %q", m.status)
	}
	// Docker down: said in the panel, not as a scan error.
	m.setStatus("")
	down := scene(resScene{at: now.Add(2 * time.Minute), down: true, sandbox: true})
	m.Update(scanMsg{inv: down, err: down.Docker})
	got = strings.Join(panelText(t, m, "gamma", 200), "\n")
	if got != "Resources "+strings.Repeat("─", 190)+"\n docker not reachable" || m.status != "" || m.invErr != "" {
		t.Fatalf("docker down: status %q\n%s", m.status, got)
	}
	// With the sandbox off, docker down is not news: nothing to say of
	// gamma; delta's worktree still shows.
	off := scene(resScene{at: now.Add(2 * time.Minute), down: true, diskAt: now})
	m.Update(scanMsg{inv: off, err: off.Docker})
	if got := panelText(t, m, "gamma", 200); len(got) != 0 {
		t.Fatalf("sandbox off, docker down: %q", got)
	}
	if got := strings.Join(panelText(t, m, "delta", 200), "\n"); !strings.Contains(got, " disk ≥700M · sizes 2m ago") || strings.Contains(got, "freed") {
		t.Fatalf("sandbox off, docker down, delta:\n%s", got)
	}
	// The TUI stops: what it had stays; nothing is armed.
	*sched = nil
	m.Update(scanMsg{err: errStopped})
	if m.inv.Docker == nil || len(*sched) != 0 {
		t.Fatalf("stopped: inv %+v, sched %v", m.inv, *sched)
	}
}

// TestResourcesPanel: what the Resources block says of each task, at a
// width where everything fits on one line, and on two when narrower.
func TestResourcesPanel(t *testing.T) {
	now := t0.Add(time.Hour)
	fb := &fakeBackend{tasks: resTasks(), inv: scene(resScene{at: now.Add(-3 * time.Second), diskAt: now.Add(-12 * time.Minute), sandbox: true})}
	m, _ := newTest(t, fb)
	rule := func(w int) string { return "Resources " + strings.Repeat("─", w-10) }
	for _, tc := range []struct {
		slug string
		want []string
	}{
		{"alpha", []string{rule(200), " suspended · 1.8G freeable · containers 2 · volumes 2 (850M) · images 1 · disk 2.3G · sizes 12m ago"}},
		{"gamma", []string{rule(200), " containers 2 (2 running) · cpu 12% · mem 1.4G · networks 1 · volumes 1"}},
		{"delta", []string{rule(200), " freed · disk ≥700M · sizes 12m ago"}},
		{"omega", []string{rule(200), " containers 1 · networks 1 · prune: atl res prune"}},
		{"beta", nil},
	} {
		if got := panelText(t, m, tc.slug, 200); !slices.Equal(got, tc.want) {
			t.Errorf("%s:\n got %q\nwant %q", tc.slug, got, tc.want)
		}
	}
	// Narrower: two lines, in full.
	if got := panelText(t, m, "alpha", 70); !slices.Equal(got, []string{rule(70),
		" suspended · 1.8G freeable · containers 2 · volumes 2 (850M)",
		" images 1 · disk 2.3G · sizes 12m ago"}) {
		t.Errorf("alpha at 70: %q", got)
	}
	// Narrower still: compact forms, then the least telling parts go.
	if got := panelText(t, m, "alpha", 44); !slices.Equal(got, []string{rule(44),
		" suspended · 1.8G freeable · ctr 2",
		" vol 2 (850M) · disk 2.3G · sizes 12m"}) {
		t.Errorf("alpha at 44: %q", got)
	}
	if got := panelText(t, m, "alpha", 30); !slices.Equal(got, []string{rule(30),
		" suspended · 1.8G freeable",
		" ctr 2 · disk 2.3G · sizes 12m"}) {
		t.Errorf("alpha at 30: %q", got)
	}
	if got := panelText(t, m, "gamma", 20); !slices.Equal(got, []string{rule(20), " ctr 2 (2 run)", " cpu 12% · mem 1.4G"}) {
		t.Errorf("gamma at 20: %q", got)
	}
	if got := panelText(t, m, "alpha", 8); !slices.Equal(got, []string{"Resourc…", " suspen…"}) {
		t.Errorf("alpha at 8: %q", got)
	}

	// Styles: the markers dimmed, a finished task's line a warning.
	for _, v := range m.tasks {
		lines := m.resourceLines(v.Task, 200)
		switch v.Task.Slug {
		case "alpha":
			if !strings.HasPrefix(lines[1], " "+dimStyle.Render("suspended")) {
				t.Errorf("alpha's marker not dimmed: %q", lines[1])
			}
		case "omega":
			if !strings.HasPrefix(lines[1], " "+warnStyle.Render("containers ")) || !strings.HasSuffix(lines[1], warnStyle.Render("prune: atl res prune")) {
				t.Errorf("omega's line not a warning: %q", lines[1])
			}
		}
	}

	// No disk pass: no size, no age, and so no freeable.
	fb.inv = scene(resScene{at: now, sandbox: true})
	drain(m, m.scanNow())
	for slug, want := range map[string]string{
		"alpha": " suspended · containers 2 · volumes 2 · images 1",
		"delta": " freed",
	} {
		if got := panelText(t, m, slug, 200); len(got) != 2 || got[1] != want {
			t.Errorf("%s without sizes: %q, want %q", slug, got, want)
		}
	}
	// A running container without a stats sample: no cpu nor mem.
	inv := scene(resScene{at: now, sandbox: true})
	for i, tr := range inv.Tasks {
		for j := range tr.Objects {
			if tr.Objects[j].ID == "g2" {
				inv.Tasks[i].Objects[j].Stats = nil
			}
		}
	}
	fb.inv = inv
	drain(m, m.scanNow())
	if got := panelText(t, m, "gamma", 200); len(got) != 2 || got[1] != " containers 2 (2 running) · networks 1 · volumes 1" {
		t.Errorf("gamma without stats: %q", got)
	}
}

// TestResourcesPanelNeverScansDisk: whatever the panel shows, drawing it
// and refreshing the details ask for no disk pass.
func TestResourcesPanelNeverScansDisk(t *testing.T) {
	now := t0.Add(time.Hour)
	fb := &fakeBackend{tasks: resTasks(), inv: scene(resScene{at: now, sandbox: true})}
	m, _ := newTest(t, fb)
	for _, slug := range []string{"alpha", "gamma", "delta", "omega"} {
		selectTask(t, m, slug)
		for _, w := range []int{40, 80, 200} {
			m.Update(tea.WindowSizeMsg{Width: w, Height: 30})
			plainView(m)
		}
		_, cmd := m.Update(listTickMsg{})
		drain(m, cmd)
	}
	if !slices.Equal(fb.parts, []resource.Part{resource.PartObjects}) {
		t.Fatalf("parts asked for: %v", fb.parts)
	}
}

// TestResourcesPanelFits: at any width and height, with long names, many
// objects, unknown sizes, docker down, stale data and a long error, no
// line of the Resources block nor of the screen is wider than its room,
// the block takes at most its rule and two lines, and the screen keeps its
// height.
func TestResourcesPanelFits(t *testing.T) {
	now := t0.Add(time.Hour)
	long := strings.Repeat("a-rather-long-task-name-", 8)
	tasks := resTasks()
	for i := range tasks {
		tasks[i].Task.Title = long + tasks[i].Task.Slug
	}
	scenes := map[string]func() (resource.Inventory, error){
		"measured": func() (resource.Inventory, error) { return scene(resScene{at: now, diskAt: now, sandbox: true}), nil },
		"unknown":  func() (resource.Inventory, error) { return scene(resScene{at: now, sandbox: true}), nil },
		"many": func() (resource.Inventory, error) {
			return scene(resScene{at: now, diskAt: now, sandbox: true, many: 400}), nil
		},
		"down": func() (resource.Inventory, error) {
			inv := scene(resScene{at: now, down: true, sandbox: true})
			return inv, inv.Docker
		},
		"stale+err": func() (resource.Inventory, error) {
			return scene(resScene{at: now.Add(-400 * 24 * time.Hour), diskAt: now.Add(-500 * 24 * time.Hour), sandbox: true, many: 30}),
				errors.New("resources: " + strings.Repeat("cannot read the volume ledger: database is locked; ", 10))
		},
	}
	widths := []int{1, 3, 8, 17, 24, 39, 40, 41, 50, 60, 80, 120, 200, 300}
	heights := []int{1, 5, 12, 40}
	for name, mk := range scenes {
		inv, err := mk()
		fb := &fakeBackend{tasks: slices.Clone(tasks), inv: inv, invErr: err}
		m, _ := newTest(t, fb)
		for _, v := range m.tasks {
			for w := 1; w <= 220; w++ {
				lines := m.resourceLines(v.Task, w)
				if len(lines) > 3 {
					t.Errorf("%s, %s at %d: %d lines", name, v.Task.Slug, w, len(lines))
				}
				for _, l := range lines {
					if lw := ansi.StringWidth(l); lw > w {
						t.Errorf("%s, %s at %d: a line %d wide: %q", name, v.Task.Slug, w, lw, ansi.Strip(l))
					}
				}
			}
		}
		for _, slug := range []string{"alpha", "gamma", "delta", "omega"} {
			selectSlug(t, m, slug)
			for _, w := range widths {
				for _, h := range heights {
					m.Update(tea.WindowSizeMsg{Width: w, Height: h})
					what := fmt.Sprintf("%s, %s at %dx%d", name, slug, w, h)
					fits(t, m.View().Content, w, h, what)
					if n := strings.Count(m.View().Content, "\n") + 1; n != h {
						t.Errorf("%s: %d lines", what, n)
					}
					l := m.layout()
					if !l.split {
						continue
					}
					for _, line := range m.infoLines(m.selected(), l.detailInW) {
						if lw := ansi.StringWidth(line); lw > l.detailInW {
							t.Errorf("%s: a details line %d wide, the pane %d: %q", what, lw, l.detailInW, ansi.Strip(line))
						}
					}
				}
			}
		}
	}
}

// TestReleaseSteps: a release shows its steps in the task's panel as a
// status change does, under its own heading, then how it ended; the
// resources are scanned again once it ended.
func TestReleaseSteps(t *testing.T) {
	fb := &fakeBackend{tasks: resTasks()}
	m, _ := newTest(t, fb)
	selectTask(t, m, "gamma")
	var during string
	fb.releaseOut = func(p *app.ReleasePlan, out io.Writer) {
		fmt.Fprintf(out, "task %s: stop its sessions\n", p.Task.Slug)
		fmt.Fprintf(out, "warning: task %s: container gamma-db-1 did not stop\n", p.Task.Slug)
		during = plainView(m)
	}
	gamma := fb.tasks[2].Task
	scans := len(fb.parts)
	cmd := m.release(&app.ReleasePlan{Task: gamma, Level: app.ReleaseRuntime})
	if m.busy[3] != "suspend gamma" {
		t.Fatalf("busy %v", m.busy)
	}
	if v := plainView(m); !strings.Contains(v, "Suspend ───") || !strings.Contains(v, "suspending…") {
		t.Fatalf("running release not in the panel:\n%s", v)
	}
	drain(m, cmd)
	v := plainView(m)
	for _, want := range []string{"task gamma: stop its sessions", "warning: task gamma: container gamma-db-1 did not stop"} {
		if !strings.Contains(during, want) || !strings.Contains(v, want) {
			t.Fatalf("%q not in the panel while it ran and after:\n%s\n%s", want, during, v)
		}
	}
	if !strings.Contains(v, "✓ suspended") || m.status != "gamma suspended" || !m.statusOK || len(m.busy) != 0 {
		t.Fatalf("after: status %q busy %v\n%s", m.status, m.busy, v)
	}
	if c := fb.last("Release"); c == nil || c.args[0] != "gamma" || c.args[1] != app.ReleaseRuntime {
		t.Fatalf("Release call: %+v", c)
	}
	if len(fb.parts) != scans+1 {
		t.Fatalf("no scan after the release: %v", fb.parts)
	}

	fb.releaseOut = nil
	fb.releaseErr = errors.New("task gamma: docker rm -v gamma-db-1: in use")
	drain(m, m.release(&app.ReleasePlan{Task: gamma, Level: app.ReleaseContainers}))
	v = plainView(m)
	if !strings.Contains(v, "Free disk ───") || !strings.Contains(v, "✗ task gamma: docker rm -v gamma-db-1: in use") ||
		strings.Contains(v, "stop its sessions") || !m.statusErr || m.status != "release: "+fb.releaseErr.Error() {
		t.Fatalf("failed release: status %q\n%s", m.status, v)
	}
}

// TestScanStale: the objects are shown stale only when a scan should have
// read them since: not while a scan runs, nor when docker answers slowly
// (a scan longer than scanStale that read them), so the age does not
// flicker; but a scan that could not read them makes them stale until one
// does, also while the next one runs.
func TestScanStale(t *testing.T) {
	now := t0.Add(time.Hour)
	fb := &fakeBackend{tasks: resTasks(), inv: scene(resScene{at: now.Add(time.Second), sandbox: true})}
	m, _ := newTest(t, fb)
	clock := now
	m.now = func() time.Time { return clock }
	stale := func() bool {
		return strings.Contains(strings.Join(panelText(t, m, "gamma", 200), "\n"), "updated")
	}
	// Init's scan read the objects a second after it started. Docker
	// hangs: each scan takes 20s (one call timing out) and reads
	// docker down, 8s apart.
	for range 5 {
		clock = clock.Add(scanEvery)
		m.startScan()
		for range 4 {
			clock = clock.Add(5 * time.Second)
			if stale() {
				t.Fatalf("stale while a scan runs, %s after it started", clock.Sub(m.scanStart))
			}
		}
		down := scene(resScene{at: clock, down: true, sandbox: true})
		m.Update(scanMsg{inv: down, err: down.Docker})
		if stale() {
			t.Fatal("stale after a scan that read the objects")
		}
	}
	// A scan that runs for scanStale is stale.
	m.startScan()
	clock = clock.Add(scanStale)
	if !stale() {
		t.Fatal("not stale after a scan ran for scanStale")
	}
	// Scans that cannot read the objects: stale from the first one that
	// ends past scanStale, and through the next ones.
	m.Update(scanMsg{err: errors.New("resources: cannot read the tasks: database is locked")})
	if !stale() {
		t.Fatal("not stale after a failed scan")
	}
	for range 3 {
		clock = clock.Add(scanEvery)
		m.startScan()
		clock = clock.Add(time.Second)
		if !stale() {
			t.Fatal("not stale while the scan after a failed one runs")
		}
		m.Update(scanMsg{err: errors.New("resources: cannot read the tasks: database is locked")})
		if !stale() {
			t.Fatal("not stale after another failed scan")
		}
	}
}
