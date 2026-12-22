package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/resource"
	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/store"
	"github.com/andreujuanc/atelier/internal/tmux"
)

// fakeCreated is a container a task created, as taskDocker has it.
type fakeCreated struct {
	id, name string
	running  bool
	size     int64
}

// taskDocker answers, over fakeDocker (next), for what a task created
// through its gate: its containers (ps, stop, rm, inspect --size) and
// volumes (ls, inspect, rm), for the sandbox ID id, also as sandbox.Cleanup
// asks (ps -aq, rm -f -v and volume rm -f of several). It tells docker stop
// of fakeDocker's task container: inspect then says it is not running.
type taskDocker struct {
	mu         sync.Mutex
	next       sandbox.Runner
	id         string
	created    []fakeCreated
	agentSize  int64
	agentDown  bool                         // the task container was stopped
	volumes    map[string]map[string]string // name → labels
	inUse      map[string]bool              // volumes a container uses
	removedVol []string
	// vanish are containers that are gone when docker stop comes (a --rm
	// container that ended); onStop, if not nil, runs at the first docker
	// stop, f locked.
	vanish map[string]bool
	onStop func(f *taskDocker)
}

func (f *taskDocker) run(ctx context.Context, args ...string) (string, error) {
	f.mu.Lock()
	out, err, done := f.answer(args)
	agentDown := f.agentDown
	f.mu.Unlock()
	if done {
		return out, err
	}
	out, err = f.next(ctx, args...)
	if args[0] == "inspect" && agentDown && err == nil {
		out = strings.Replace(out, " true ", " false ", 1)
	}
	return out, err
}

// answer is f's answer to args, if done; else fakeDocker's.
func (f *taskDocker) answer(args []string) (string, error, bool) {
	own := "label=" + sandbox.LabelTask + "=" + f.id
	switch {
	case args[0] == "ps" && slices.Contains(args, own):
		var lines []string
		ids := slices.Contains(args, "-aq") // sandbox.Cleanup
		for _, c := range f.created {
			if !c.running && !slices.Contains(args, "-a") && !ids {
				continue
			}
			if ids {
				lines = append(lines, c.id)
				continue
			}
			if args[len(args)-1] == "{{.Names}}" { // sandbox.Running
				lines = append(lines, c.name)
				continue
			}
			state := "exited"
			if c.running {
				state = "running"
			}
			lines = append(lines, c.id+"\t"+c.name+"\t"+state)
		}
		return strings.Join(lines, "\n"), nil, true
	case args[0] == "stop":
		if f.onStop != nil {
			f.onStop(f)
			f.onStop = nil
		}
		for _, id := range args[1:] {
			if f.vanish[id] {
				f.created = slices.DeleteFunc(f.created, func(c fakeCreated) bool { return c.id == id })
				return "", errors.New("docker stop: Error response from daemon: No such container: " + id), true
			}
			if id == fakeContainerID {
				f.agentDown = true
			}
			for i := range f.created {
				if f.created[i].id == id {
					f.created[i].running = false
				}
			}
		}
		return "", nil, true
	case args[0] == "rm":
		id := args[len(args)-1]
		if id == fakeContainerID {
			f.agentDown = false
			return "", nil, false
		}
		for _, id := range args[1:] {
			if strings.HasPrefix(id, "-") {
				continue
			}
			i := slices.IndexFunc(f.created, func(c fakeCreated) bool { return c.id == id })
			if i < 0 {
				return "", errors.New("docker rm: Error response from daemon: No such container: " + id), true
			}
			f.created = slices.Delete(f.created, i, i+1)
		}
		return "", nil, true
	case args[0] == "container" && args[1] == "inspect":
		var lines []string
		for _, id := range args[5:] {
			if id == fakeContainerID {
				lines = append(lines, fmt.Sprintf("%s\t%d", id, f.agentSize))
			}
			for _, c := range f.created {
				if c.id == id && c.size >= 0 {
					lines = append(lines, fmt.Sprintf("%s\t%d", id, c.size))
				}
			}
		}
		return strings.Join(lines, "\n"), nil, true
	case args[0] == "volume" && args[1] == "ls":
		var names []string
		for name, labels := range f.volumes {
			if slices.Contains(args, own) && labels[sandbox.LabelTask] == f.id {
				names = append(names, name)
			}
		}
		slices.Sort(names)
		return strings.Join(names, "\n"), nil, true
	case args[0] == "volume" && args[1] == "inspect":
		name := args[len(args)-1]
		labels, ok := f.volumes[name]
		if !ok {
			return "", errors.New("docker volume: Error response from daemon: get " + name + ": no such volume"), true
		}
		b, _ := json.Marshal(labels)
		return string(b), nil, true
	case args[0] == "volume" && args[1] == "rm":
		force := slices.Contains(args, "-f")
		for _, name := range args[2:] {
			if name == "-f" {
				continue
			}
			if f.inUse[name] && !force {
				return "", errors.New("docker volume: Error response from daemon: remove " + name + ": volume is in use - [" + fakeContainerID + "]"), true
			}
			delete(f.volumes, name)
			f.removedVol = append(f.removedVol, name)
		}
		return "", nil, true
	}
	return "", nil, false
}

// hex64 is a made-up full Docker ID of digit d.
func hex64(d string) string { return strings.Repeat(d, 64) }

// releaseFixture is a boxedTask of e with two containers it created (one
// running, one exited) and, with volumes, its volumes: one with its tag,
// and in its volume ledger an anonymous one, an anonymous one a container
// uses, a named one without a tag (the user's own), one with another
// task's tag and one that is gone. It returns the task, its live session
// and f, set up for it.
func releaseFixture(t *testing.T, e *taskEnv, f *taskDocker, fd *fakeDocker, title string) (*model.Task, model.Session) {
	t.Helper()
	ctx := context.Background()
	fd.label = "" // the previous task's container is another
	task := boxedTask(t, e, title)
	sessions, err := e.app.Store.ListSessions(ctx, task.ID)
	if err != nil || len(sessions) != 1 {
		t.Fatalf("sessions %v, %v", sessions, err)
	}
	s := sessions[0]
	// What the task container runs when only the idle session's Claude
	// runs there (sandbox.ParseActivity): nothing busy.
	fd.ps = fmt.Sprintf("1\t0\t\t/sbin/docker-init -- sleep infinity\n7\t1\t\tsleep infinity\n8\t0\t%d\tclaude --resume cid\n", s.ID)
	id := e.app.sandboxID(task)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.id, f.agentDown, f.agentSize = id, false, 1<<20
	f.created = []fakeCreated{{hex64("1"), "db-1", true, 1 << 19}, {hex64("2"), "migrate-1", false, 1 << 19}}
	f.volumes = map[string]map[string]string{
		"pgdata":    {sandbox.LabelTask: id},
		hex64("a"):  {"com.docker.volume.anonymous": ""},
		hex64("b"):  {"com.docker.volume.anonymous": ""},
		"cache":     nil,
		"theirs":    {sandbox.LabelTask: "other-123456"},
		"elsewhere": {sandbox.LabelTask: "else-abcdef"},
	}
	f.inUse = map[string]bool{hex64("b"): true}
	f.removedVol, f.vanish, f.onStop = nil, nil, nil
	at := time.Unix(1000, 0)
	for i, name := range []string{hex64("a"), hex64("b"), "cache", "theirs", "gone"} {
		if err := e.app.Store.RecordVolume(ctx, store.VolumeUse{TaskID: task.ID, Name: name, At: at.Add(time.Duration(i) * time.Second)}); err != nil {
			t.Fatal(err)
		}
	}
	return task, s
}

// fileState is what a release below ReleaseDocker must leave as it is:
// whether each of the task's dirs and files is there, and its run dir's
// entries.
func fileState(t *testing.T, e *taskEnv, task *model.Task) string {
	t.Helper()
	p := e.app.Paths
	var parts []string
	for _, path := range []string{p.TaskDir(task.Slug), p.WorktreePath(task.Slug, "api"), p.RunDir(task.Slug), e.app.gateLog(task), p.ClaudeDir(task.Slug)} {
		parts = append(parts, fmt.Sprintf("%s=%v", path, exists(path)))
	}
	entries, err := os.ReadDir(p.RunDir(task.Slug))
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range entries {
		parts = append(parts, d.Name())
	}
	return strings.Join(parts, "\n")
}

// TestReleaseLevels: a release at ReleaseRuntime and at ReleaseContainers
// makes these docker and tmux calls, in this order, and tells these steps.
// Level 1: the task container is stopped (kept) before the sessions'
// windows are killed, the sessions are stopped (resumable), the task's
// tmux session stays without EndTmux, the gate stops, then the containers
// the task created that run. Level 2: level 1, then each container is
// removed with rm -v, and with Volumes the volumes with its tag and the
// anonymous ones its ledger knows (one in use is kept), never a named
// volume without its tag nor another task's. Never -f; no file is
// touched.
func TestReleaseLevels(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	fd := sandboxTaskEnv(t, e)
	f := &taskDocker{next: fd.run}
	e.app.Docker = f.run
	l := recordCalls(t, e.app)
	check := func(task *model.Task, want []string) {
		t.Helper()
		id := e.app.sandboxID(task)
		got := l.lines(t, sandbox.ContainerName(id), "CONTAINER", id, "ID", task.Slug+":", "TASK:", tmux.SessionName(task.Slug), "SESSION")
		// Release plans again first (planRelease): docker calls that read
		// only (the activity probe's script spans lines).
		start := slices.Index(got, "out TASK: end its sessions")
		for _, c := range got[:max(start, 0)] {
			readOnly := false
			for _, p := range []string{"docker ps ", "docker inspect ", "docker exec ", "docker container inspect ", "docker volume ls ", "docker volume inspect "} {
				readOnly = readOnly || strings.HasPrefix(c, p)
			}
			if !readOnly && (strings.HasPrefix(c, "docker ") || strings.HasPrefix(c, "tmux ") || strings.HasPrefix(c, "out ")) {
				t.Errorf("%s: before the release: %q", task.Slug, c)
			}
		}
		got = got[max(start, 0):]
		if !slices.Equal(got, want) {
			t.Errorf("%s:\n%s\nwant:\n%s", task.Slug, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		for _, c := range got {
			if strings.HasPrefix(c, "docker rm ") && !strings.HasPrefix(c, "docker rm -v ") || strings.Contains(c, " -f") {
				t.Errorf("%s: %q", task.Slug, c)
			}
		}
	}
	release := func(task *model.Task, level ReleaseLevel, o ReleaseOpts) {
		t.Helper()
		if err := os.WriteFile(e.app.gateLog(task), []byte("gate\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		files := fileState(t, e, task)
		p, err := e.app.PlanRelease(ctx, task, level, o)
		if err != nil {
			t.Fatal(err)
		}
		l.lines(t)
		if err := e.app.Release(ctx, p); err != nil {
			t.Fatal(err)
		}
		if got := fileState(t, e, task); got != files {
			t.Errorf("%s: files\n%s\nwere\n%s", task.Slug, got, files)
		}
		if got, _ := e.app.Store.GetTask(ctx, task.ID); got.Status != model.StatusActive {
			t.Errorf("%s: status %s", task.Slug, got.Status)
		}
	}
	inspect := "docker inspect --type container --format {{.Id}} {{.State.Running}} {{.Image}} {{json .Config.Labels}} CONTAINER"
	level1 := []string{
		"out TASK: end its sessions",
		inspect,
		"docker stop " + fakeContainerID,
		"tmux kill-window -t @W",
		"out TASK: stop its gate and containers",
		"docker ps --no-trunc --filter label=atelier.task=ID --format {{.ID}}\t{{.Names}}\t{{.State}}",
		"docker stop " + hex64("1"),
	}

	suspended, s := releaseFixture(t, e, f, fd, "suspended")
	release(suspended, ReleaseRuntime, ReleaseOpts{})
	check(suspended, level1)
	if got, _ := e.app.Store.GetSession(ctx, s.ID); got.State != model.StateStopped {
		t.Errorf("session %s after a suspend", got.State)
	}
	if !e.app.Tmux.HasSession(ctx, tmux.SessionName(suspended.Slug)) {
		t.Error("a suspend without EndTmux killed the task's tmux session")
	}
	if len(f.created) != 2 || f.created[0].running || fd.label == "" || len(f.removedVol) != 0 {
		t.Errorf("after a suspend: containers %+v, task container kept %v, volumes removed %q", f.created, fd.label != "", f.removedVol)
	}
	// Again: nothing runs, nothing is stopped.
	release(suspended, ReleaseRuntime, ReleaseOpts{})
	check(suspended, []string{"out TASK: end its sessions", inspect, "out TASK: stop its gate and containers", level1[5]})

	ended, _ := releaseFixture(t, e, f, fd, "ended")
	release(ended, ReleaseRuntime, ReleaseOpts{EndTmux: true})
	check(ended, slices.Insert(slices.Clone(level1), 4, "tmux kill-session -t =SESSION"))
	if e.app.Tmux.HasSession(ctx, tmux.SessionName(ended.Slug)) {
		t.Error("a suspend with EndTmux left the task's tmux session")
	}

	level2 := append(slices.Clone(level1),
		"out TASK: remove its containers",
		inspect,
		"docker ps -a --no-trunc --filter label=atelier.task=ID --format {{.ID}}\t{{.Names}}\t{{.State}}",
		"docker rm -v "+fakeContainerID,
		"docker rm -v "+hex64("1"),
		"docker rm -v "+hex64("2"),
	)
	freed, _ := releaseFixture(t, e, f, fd, "freed")
	release(freed, ReleaseContainers, ReleaseOpts{})
	check(freed, level2)
	if len(f.created) != 0 || fd.label != "" || len(f.removedVol) != 0 {
		t.Errorf("after a free: containers %+v, task container kept %v, volumes removed %q", f.created, fd.label != "", f.removedVol)
	}

	all, _ := releaseFixture(t, e, f, fd, "all")
	release(all, ReleaseContainers, ReleaseOpts{Volumes: true})
	check(all, append(slices.Clone(level2),
		"out TASK: remove its volumes",
		"docker volume ls -q --filter label=atelier.task=ID",
		"docker volume inspect --format {{json .Labels}} pgdata",
		"docker volume inspect --format {{json .Labels}} "+hex64("a"),
		"docker volume inspect --format {{json .Labels}} "+hex64("b"),
		"docker volume inspect --format {{json .Labels}} cache",
		"docker volume inspect --format {{json .Labels}} theirs",
		"docker volume inspect --format {{json .Labels}} gone",
		"docker volume rm pgdata",
		"docker volume rm "+hex64("a"),
		"docker volume rm "+hex64("b"),
		"out TASK: volume "+hex64("b")+": in use, kept",
	))
	if !slices.Equal(f.removedVol, []string{"pgdata", hex64("a")}) {
		t.Errorf("volumes removed %q", f.removedVol)
	}
	for _, name := range []string{"cache", "theirs", "elsewhere", hex64("b")} {
		if _, ok := f.volumes[name]; !ok {
			t.Errorf("volume %s removed", name)
		}
	}

	// A container that is gone when it is to be stopped (a --rm one that
	// ended): told, and the release goes on.
	vanished, _ := releaseFixture(t, e, f, fd, "vanished")
	f.vanish = map[string]bool{hex64("1"): true}
	release(vanished, ReleaseRuntime, ReleaseOpts{})
	check(vanished, append(slices.Clone(level1), "out TASK: container db-1: already gone"))

	// What the task makes after Release planned again (here: as the task
	// container stops) is not the plan's: it is left as it is.
	late, _ := releaseFixture(t, e, f, fd, "late")
	f.onStop = func(f *taskDocker) {
		f.created = append(f.created, fakeCreated{hex64("3"), "web-1", true, 0})
		f.volumes["fresh"] = map[string]string{sandbox.LabelTask: f.id}
	}
	release(late, ReleaseContainers, ReleaseOpts{Volumes: true})
	check(late, append(slices.Clone(level1),
		"out TASK: container web-1: not in the plan, left running",
		"out TASK: remove its containers",
		inspect,
		"docker ps -a --no-trunc --filter label=atelier.task=ID --format {{.ID}}\t{{.Names}}\t{{.State}}",
		"docker rm -v "+fakeContainerID,
		"docker rm -v "+hex64("1"),
		"docker rm -v "+hex64("2"),
		"out TASK: container web-1: not in the plan, kept",
		"out TASK: remove its volumes",
		"docker volume ls -q --filter label=atelier.task=ID",
		"docker volume inspect --format {{json .Labels}} fresh",
		"docker volume inspect --format {{json .Labels}} pgdata",
		"docker volume inspect --format {{json .Labels}} "+hex64("a"),
		"docker volume inspect --format {{json .Labels}} "+hex64("b"),
		"docker volume inspect --format {{json .Labels}} cache",
		"docker volume inspect --format {{json .Labels}} theirs",
		"docker volume inspect --format {{json .Labels}} gone",
		"out TASK: volume fresh: not in the plan, kept",
		"docker volume rm pgdata",
		"docker volume rm "+hex64("a"),
		"docker volume rm "+hex64("b"),
		"out TASK: volume "+hex64("b")+": in use, kept",
	))
	if len(f.created) != 1 || f.created[0].name != "web-1" || !f.created[0].running || f.volumes["fresh"] == nil {
		t.Errorf("what came after the plan: containers %+v, volume fresh kept %v", f.created, f.volumes["fresh"] != nil)
	}
}

// TestReleaseChanged: Release acts on no more than the plan: a task that
// has, under the locks, a container or a volume the plan did not have, or
// a session, is refused with nothing done. What the plan had that is gone
// since is no matter: the rest is released.
func TestReleaseChanged(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	fd := sandboxTaskEnv(t, e)
	f := &taskDocker{next: fd.run}
	e.app.Docker = f.run

	task, s := releaseFixture(t, e, f, fd, "changed")
	p, err := e.app.PlanRelease(ctx, task, ReleaseContainers, ReleaseOpts{Volumes: true})
	if err != nil {
		t.Fatal(err)
	}
	f.created = append(f.created, fakeCreated{hex64("3"), "web-1", true, 0})
	f.volumes["fresh"] = map[string]string{sandbox.LabelTask: f.id}
	before := len(fd.changes())
	err = e.app.Release(ctx, p)
	want := "task changed changed since the plan (container web-1 runs; container web-1 is there; volume fresh is there): nothing was done; run it again"
	if err == nil || err.Error() != want {
		t.Fatalf("Release of a changed task = %v", err)
	}
	for _, c := range fd.changes()[before:] {
		if c[0] != "ps" && c[0] != "inspect" && !(c[0] == "exec" && slices.Equal(c, sandbox.ActivityArgs(fakeContainerID))) {
			t.Errorf("a refused release ran docker %q", c)
		}
	}
	if got, _ := e.app.Store.GetSession(ctx, s.ID); !got.State.Live() || f.agentDown || len(f.created) != 3 || !f.created[0].running || len(f.removedVol) != 0 {
		t.Fatalf("a refused release changed things: session %s, task container stopped %v, containers %+v, volumes removed %q",
			got.State, f.agentDown, f.created, f.removedVol)
	}

	// A session started since a plan that had none.
	if p, err = e.app.PlanRelease(ctx, task, ReleaseRuntime, ReleaseOpts{}); err != nil {
		t.Fatal(err)
	}
	p.Sessions = nil
	if err := e.app.Release(ctx, p); err == nil || !strings.Contains(err.Error(), "session "+sessionName(s)+" runs") {
		t.Fatalf("Release with a new session = %v", err)
	}

	// Gone since the plan: a container and a volume. The rest goes.
	f.created = f.created[:2]
	delete(f.volumes, "fresh")
	if p, err = e.app.PlanRelease(ctx, task, ReleaseContainers, ReleaseOpts{Volumes: true}); err != nil {
		t.Fatal(err)
	}
	f.created = f.created[:1]
	delete(f.volumes, hex64("a"))
	if err := e.app.Release(ctx, p); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.app.Store.GetSession(ctx, s.ID); got.State != model.StateStopped || len(f.created) != 0 || fd.label != "" ||
		!slices.Equal(f.removedVol, []string{"pgdata"}) {
		t.Errorf("after a release: session %s, containers %+v, task container kept %v, volumes removed %q", got.State, f.created, fd.label != "", f.removedVol)
	}
}

// TestPlanReleaseLevels: the plans of ReleaseRuntime and ReleaseContainers
// say what ends, stops and is removed, what that frees and what is kept;
// the containers' writable layers are measured now, the volumes' sizes
// come from the last disk pass. Planning changes nothing.
func TestPlanReleaseLevels(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	fd := sandboxTaskEnv(t, e)
	f := &taskDocker{next: fd.run}
	e.app.Docker = f.run
	task, s := releaseFixture(t, e, f, fd, "planned")
	session := sessionName(s)
	before := len(fd.changes())

	p, err := e.app.PlanRelease(ctx, task, ReleaseRuntime, ReleaseOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if !p.Confirm() || p.NeedsForce() || p.Question() != `Suspend "planned"?` || p.RepoLines() != nil || len(p.Busy) != 0 || p.Containers != nil {
		t.Errorf("plan %+v: confirm %v, force %v, %q", p, p.Confirm(), p.NeedsForce(), p.Question())
	}
	want := []string{"end 1 session: " + session + " (they can be resumed)", "stop 2 running containers: " + sandbox.ContainerName(e.app.sandboxID(task)) + ", db-1 (kept)"}
	if got := p.Lines(); !slices.Equal(got, want) {
		t.Errorf("level 1 lines %q", got)
	}
	if p, err = e.app.PlanRelease(ctx, task, ReleaseRuntime, ReleaseOpts{EndTmux: true}); err != nil {
		t.Fatal(err)
	}
	if got := p.Lines(); !slices.Equal(got, append(slices.Clone(want), "kill its tmux session, with every window in it")) {
		t.Errorf("level 1 lines with EndTmux %q", got)
	}

	if p, err = e.app.PlanRelease(ctx, task, ReleaseContainers, ReleaseOpts{}); err != nil {
		t.Fatal(err)
	}
	var names []string
	var sizes []int64
	for _, c := range p.Containers {
		names, sizes = append(names, c.Name), append(sizes, c.Size)
	}
	if !slices.Equal(names, []string{sandbox.ContainerName(e.app.sandboxID(task)), "db-1", "migrate-1"}) ||
		!slices.Equal(sizes, []int64{1 << 20, 1 << 19, 1 << 19}) || !p.Containers[0].Agent || p.Volumes != nil || p.Freed != 2<<20 {
		t.Errorf("containers %q, sizes %v, volumes %v, freed %d", names, sizes, p.Volumes, p.Freed)
	}
	want = []string{
		"end 1 session: " + session + " (they can be resumed)",
		"stop 2 running containers: " + sandbox.ContainerName(e.app.sandboxID(task)) + ", db-1",
		"remove 3 containers and what was installed in them: " + strings.Join(names, ", "),
		"free 2.0M",
		"keep its volumes, networks, worktrees, conversations and images",
	}
	if got := p.Lines(); !p.Confirm() || p.Question() != `Free the disk of "planned"?` || !slices.Equal(got, want) {
		t.Errorf("level 2: confirm %v, %q, lines\n%s", p.Confirm(), p.Question(), strings.Join(got, "\n"))
	}

	// The last disk pass measured the volume with the tag and one
	// anonymous volume; the other is unknown.
	measured := time.Now()
	e.app.res.collected = &resource.Inventory{Tasks: []resource.TaskResources{{Objects: []resource.Object{
		{Kind: resource.KindVolume, ID: "pgdata", Size: 1 << 20, SizeAt: measured},
		{Kind: resource.KindVolume, ID: hex64("a"), Size: 1 << 20, SizeAt: measured},
		{Kind: resource.KindVolume, ID: "cache", Size: 1 << 30, SizeAt: measured},
	}}}}
	if p, err = e.app.PlanRelease(ctx, task, ReleaseContainers, ReleaseOpts{Volumes: true}); err != nil {
		t.Fatal(err)
	}
	var vols []string
	for _, v := range p.Volumes {
		vols = append(vols, fmt.Sprintf("%s %v %d", v.Name, v.Anonymous, v.Size))
	}
	if !slices.Equal(vols, []string{"pgdata false 1048576", hex64("a") + " true 1048576", hex64("b") + " true -1"}) || p.Freed != 4<<20 {
		t.Errorf("volumes %q, freed %d", vols, p.Freed)
	}
	want = append(want[:3],
		"remove 3 volumes and their data: pgdata, aaaaaaaaaaaa, bbbbbbbbbbbb",
		"free at least 4.0M",
		"keep its networks, worktrees, conversations and images",
	)
	if got := p.Lines(); !slices.Equal(got, want) {
		t.Errorf("level 2 with volumes: lines\n%s", strings.Join(got, "\n"))
	}

	for _, c := range fd.changes()[before:] {
		switch {
		case c[0] == "ps", c[0] == "inspect", c[0] == "exec" && slices.Equal(c, sandbox.ActivityArgs(fakeContainerID)),
			c[0] == "container" && c[1] == "inspect", c[0] == "volume" && (c[1] == "ls" || c[1] == "inspect"):
		default:
			t.Errorf("the plan ran docker %q", c)
		}
	}
	if got, _ := e.app.Store.GetSession(ctx, s.ID); !got.State.Live() || len(f.removedVol) != 0 || len(f.created) != 2 || f.agentDown {
		t.Errorf("the plan changed things: session %s, volumes removed %q, containers %+v, task container stopped %v", got.State, f.removedVol, f.created, f.agentDown)
	}
}

// TestReleaseBusy: the plan of a suspend lists what runs in the task that
// ending it loses, and asks, as a move to backlog does; confirmed, the
// release goes on (no force): the container is stopped, not removed.
func TestReleaseBusy(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	task := e.task(t, "busy", model.StatusActive, true)
	s := e.reportedSession(t, "busy", "cid-1")
	if err := e.app.Store.SetSessionState(ctx, s.ID, model.StateRunning, e.app.now()); err != nil {
		t.Fatal(err)
	}
	sid := fmt.Sprint(s.ID)
	fd.ps = "1\t0\t\t/sbin/docker-init -- sleep infinity\n7\t1\t\tsleep infinity\n8\t0\t" + sid + "\tclaude --resume x\n" +
		"20\t8\t" + sid + "\t/bin/bash -c source snap.sh && eval 'npm run dev'\n21\t20\t" + sid + "\tnpm run dev\n40\t0\t\tbash\n"
	p, err := e.app.PlanRelease(ctx, task, ReleaseRuntime, ReleaseOpts{})
	if err != nil {
		t.Fatal(err)
	}
	name := sessionName(*e.session(t, s.ID))
	busy := []string{"session " + name + ": the agent is working", "session " + name + " runs npm run dev", "process 40: bash"}
	want := []string{"end 1 session: " + name + " (they can be resumed)"}
	for _, b := range busy {
		want = append(want, "lose: "+b)
	}
	want = append(want, "stop 1 running container: "+sandbox.ContainerName(e.app.sandboxID(task))+" (kept)")
	if !slices.Equal(p.Busy, busy) || !slices.Equal(p.Lines(), want) || !p.Confirm() || p.NeedsForce() {
		t.Fatalf("busy %q, lines %q, confirm %v, force %v", p.Busy, p.Lines(), p.Confirm(), p.NeedsForce())
	}
	if err := e.app.Release(ctx, p); err != nil {
		t.Fatal(err)
	}
	if got := e.session(t, s.ID); got.State != model.StateStopped || len(fd.find("stop")) != 1 || len(fd.find("rm")) != 0 {
		t.Errorf("session %s, docker stop %q, docker rm %q", got.State, fd.find("stop"), fd.find("rm"))
	}
}

// TestReleaseBusyChanged: what a session runs that was in the middle of a
// turn at the plan is no change; anything else busy since then is.
func TestReleaseBusyChanged(t *testing.T) {
	for _, tc := range []struct {
		name       string
		planned    model.SessionState // the first session's at the plan; it works at the release
		otherWorks bool               // the second session, idle at the plan, works at the release
		ps         string             // more processes at the release
		want       string             // the refusal's reason; "": it goes on
	}{
		{"another command of the turn", model.StateRunning, false, "", ""},
		{"after a permission answer", model.StateWaiting, false, "", ""},
		{"idle at the plan", model.StateIdle, false, "", "session NAME: the agent is working; session NAME runs go test ./..."},
		{"a new shell", model.StateRunning, false, "99\t0\t\tbash\n", "process 99: bash"},
		{"another session works", model.StateRunning, true, "", "session OTHER: the agent is working"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, fd := sandboxEnv(t)
			ctx := context.Background()
			task := e.task(t, "busy", model.StatusActive, true)
			s, other := e.reportedSession(t, "busy", "cid-1"), e.reportedSession(t, "busy", "cid-2")
			state := func(id int64, st model.SessionState) {
				t.Helper()
				if err := e.app.Store.SetSessionState(ctx, id, st, e.app.now()); err != nil {
					t.Fatal(err)
				}
			}
			state(s.ID, tc.planned)
			state(other.ID, model.StateIdle)
			agents := fmt.Sprintf("1\t0\t\t/sbin/docker-init -- sleep infinity\n7\t1\t\tsleep infinity\n8\t0\t%d\tclaude --resume x\n9\t0\t%d\tclaude --resume y\n", s.ID, other.ID)
			fd.ps = agents
			p, err := e.app.PlanRelease(ctx, task, ReleaseRuntime, ReleaseOpts{})
			if err != nil {
				t.Fatal(err)
			}
			state(s.ID, model.StateRunning)
			if tc.otherWorks {
				state(other.ID, model.StateRunning)
			}
			fd.ps = agents + fmt.Sprintf("20\t8\t%[1]d\t/bin/bash -c source snap.sh && eval 'go test ./...'\n21\t20\t%[1]d\tgo test ./...\n", s.ID) + tc.ps
			err = e.app.Release(ctx, p)
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				if got := e.session(t, s.ID); got.State != model.StateStopped {
					t.Errorf("session %s", got.State)
				}
				return
			}
			want := strings.NewReplacer("NAME", sessionName(*e.session(t, s.ID)), "OTHER", sessionName(*e.session(t, other.ID))).Replace(tc.want)
			if want = "task busy changed since the plan (" + want + "): nothing was done; run it again"; err == nil || err.Error() != want {
				t.Errorf("Release = %v, want %q", err, want)
			}
			if got := e.session(t, s.ID); got.State != model.StateRunning || len(fd.find("stop")) != 0 {
				t.Errorf("a refused release: session %s, docker stop %q", got.State, fd.find("stop"))
			}
		})
	}
}

// TestReleaseLevelRefusals: levels 1 and 2 refuse a closed task, by
// PlanRelease and by Release; the volumes option is level 2's only; the
// assistant is refused. Nothing changes.
func TestReleaseLevelRefusals(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	open := e.task(t, "open", model.StatusActive, true)
	s := e.reportedSession(t, "open", "cid-1")
	before := len(fd.changes())
	for _, st := range []model.Status{model.StatusDone, model.StatusCancelled} {
		closed := e.task(t, "closed-"+string(st), st, true)
		for _, l := range []ReleaseLevel{ReleaseRuntime, ReleaseContainers} {
			want := "task " + closed.Slug + " is " + string(st) + "; only an open task can be suspended or have its disk freed"
			if _, err := e.app.PlanRelease(ctx, closed, l, ReleaseOpts{}); err == nil || err.Error() != want {
				t.Errorf("PlanRelease of a %s task at %d: %v", st, l, err)
			}
			if err := e.app.Release(ctx, &ReleasePlan{Task: *closed, Level: l}); err == nil || err.Error() != want {
				t.Errorf("Release of a %s task at %d: %v", st, l, err)
			}
		}
	}
	for _, l := range []ReleaseLevel{ReleaseRuntime, ReleaseDocker} {
		want := fmt.Sprintf("release level %d: only level 2 takes the volumes option", l)
		if _, err := e.app.PlanRelease(ctx, open, l, ReleaseOpts{Volumes: true}); err == nil || err.Error() != want {
			t.Errorf("PlanRelease at %d with volumes: %v", l, err)
		}
		if err := e.app.Release(ctx, &ReleasePlan{Task: *open, Level: l, Opts: ReleaseOpts{Volumes: true}}); err == nil || err.Error() != want {
			t.Errorf("Release at %d with volumes: %v", l, err)
		}
	}
	p, err := e.app.PlanRelease(ctx, open, ReleaseRuntime, ReleaseOpts{})
	if err != nil {
		t.Fatal(err)
	}
	e.app.ForAssistant = true
	if err := e.app.Release(ctx, p); err == nil || err.Error() != "task open: the assistant releases no task's resources; ask the user to" {
		t.Errorf("the assistant's Release = %v", err)
	}
	e.app.ForAssistant = false
	for _, c := range fd.changes()[before:] {
		if c[0] != "ps" && c[0] != "inspect" && !(c[0] == "exec" && slices.Equal(c, sandbox.ActivityArgs(fakeContainerID))) {
			t.Errorf("a refused release ran docker %q", c)
		}
	}
	if got := e.session(t, s.ID); !got.State.Live() {
		t.Errorf("a refused release ended session %d: %s", s.ID, got.State)
	}
}

// TestReleaseSandboxOff: with the sandbox off, a task that ran sandboxed
// (it has a run dir) is suspended with Docker down: its windows close,
// and Docker not answering is no error.
func TestReleaseSandboxOff(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	task := e.task(t, "boxed", model.StatusActive, true)
	s := e.reportedSession(t, "boxed", "cid-1")
	if !exists(e.app.Paths.RunDir(task.Slug)) {
		t.Fatal("no run dir")
	}
	e.app.Sandbox = nil
	fd.down = true
	for _, l := range []ReleaseLevel{ReleaseRuntime, ReleaseContainers} {
		p, err := e.app.PlanRelease(ctx, task, l, ReleaseOpts{})
		if err != nil {
			t.Fatal(err)
		}
		if p.dockerTag != "" || p.Running != nil || p.Containers != nil {
			t.Errorf("plan at %d with Docker down: %+v", l, p)
		}
		if err := e.app.Release(ctx, p); err != nil {
			t.Fatalf("Release at %d with Docker down: %v", l, err)
		}
	}
	if got := e.session(t, s.ID); got.State != model.StateStopped || !exists(e.app.Paths.RunDir(task.Slug)) {
		t.Errorf("session %s; run dir kept %v", got.State, exists(e.app.Paths.RunDir(task.Slug)))
	}
}

// TestReleaseDockerLedgerVolumes: a move to backlog and a close (level 3)
// end with one more step, after sandbox.Cleanup: the anonymous volumes the
// task's volume ledger names that are still there go, each inspected just
// before, with a plain docker volume rm. Never a named volume without the
// task's tag (cache), nor a volume with another task's tag, named
// (theirs) or anonymous; one gone is skipped. One in use is kept with a
// warning, and Docker failing at this step is warnings only: the status
// changes all the same.
func TestReleaseDockerLedgerVolumes(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	fd := sandboxTaskEnv(t, e)
	f := &taskDocker{next: fd.run}
	var down atomic.Bool // docker volume inspect cannot reach the daemon
	e.app.Docker = func(ctx context.Context, args ...string) (string, error) {
		if down.Load() && args[0] == "volume" && args[1] == "inspect" {
			return "", errors.New("docker volume: Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?")
		}
		return f.run(ctx, args...)
	}
	l := recordCalls(t, e.app)
	theirsAnon := hex64("c") // anonymous, with another task's tag
	fixture := func(title string) *model.Task {
		t.Helper()
		task, _ := releaseFixture(t, e, f, fd, title)
		f.mu.Lock()
		f.volumes[theirsAnon] = map[string]string{"com.docker.volume.anonymous": "", sandbox.LabelTask: "other-123456"}
		f.mu.Unlock()
		if err := e.app.Store.RecordVolume(ctx, store.VolumeUse{TaskID: task.ID, Name: theirsAnon, At: time.Unix(2000, 0)}); err != nil {
			t.Fatal(err)
		}
		l.lines(t)
		return task
	}
	// step is the ledger step of the calls and lines since the last: from
	// its line on, its docker volume calls and its warnings. It comes
	// right after Cleanup's last call.
	step := func(task *model.Task) []string {
		t.Helper()
		id := e.app.sandboxID(task)
		got := l.lines(t, sandbox.ContainerName(id), "CONTAINER", id, "ID", task.Slug+":", "TASK:", tmux.SessionName(task.Slug), "SESSION")
		i := slices.Index(got, "out TASK: remove its anonymous volumes")
		if i < 1 || got[i-1] != "docker volume rm -f pgdata" {
			t.Fatalf("%s: no ledger step after Cleanup:\n%s", task.Slug, strings.Join(got, "\n"))
		}
		j := i + 1
		for j < len(got) && (strings.HasPrefix(got[j], "docker volume ") || strings.HasPrefix(got[j], "out warning: ")) {
			j++
		}
		for _, c := range got[i:j] {
			if strings.Contains(c, " -f") {
				t.Errorf("%s: forced: %q", task.Slug, c)
			}
		}
		return got[i:j]
	}
	inspect := func(name string) string { return "docker volume inspect --format {{json .Labels}} " + name }
	want := []string{
		"out TASK: remove its anonymous volumes",
		inspect(hex64("a")), "docker volume rm " + hex64("a"),
		inspect(hex64("b")), "docker volume rm " + hex64("b"),
		inspect("cache"), inspect("theirs"), inspect("gone"), inspect(theirsAnon),
		"out warning: task TASK: volume " + hex64("b") + ": in use, kept",
	}
	kept := func(task *model.Task, status model.Status, removed ...string) {
		t.Helper()
		if got, _ := e.app.Store.GetTask(ctx, task.ID); got.Status != status {
			t.Errorf("%s: status %s", task.Slug, got.Status)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if !slices.Equal(f.removedVol, removed) {
			t.Errorf("%s: volumes removed %q; want %q", task.Slug, f.removedVol, removed)
		}
		for _, name := range []string{hex64("b"), "cache", "theirs", "elsewhere", theirsAnon} {
			if _, ok := f.volumes[name]; !ok {
				t.Errorf("%s: volume %s removed", task.Slug, name)
			}
		}
	}

	parked := fixture("parked")
	if err := e.app.setStatus(ctx, parked.Slug, model.StatusBacklog, false); err != nil {
		t.Fatal(err)
	}
	if got := step(parked); !slices.Equal(got, want) {
		t.Errorf("backlog:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	kept(parked, model.StatusBacklog, "pgdata", hex64("a"))

	closed := fixture("closed")
	if err := e.app.setStatus(ctx, closed.Slug, model.StatusDone, false); err != nil {
		t.Fatal(err)
	}
	if got := step(closed); !slices.Equal(got, want) {
		t.Errorf("close:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	kept(closed, model.StatusDone, "pgdata", hex64("a"))

	// Docker down at this step: a warning per volume, nothing removed,
	// and the move to backlog done.
	downed := fixture("downed")
	down.Store(true)
	if err := e.app.setStatus(ctx, downed.Slug, model.StatusBacklog, false); err != nil {
		t.Fatalf("a move to backlog with Docker down at the ledger step: %v", err)
	}
	down.Store(false)
	got := step(downed)
	warnings := 0
	for _, c := range got {
		if strings.HasPrefix(c, "out warning: task TASK: remove its anonymous volumes: volume ") && strings.HasSuffix(c, "Is the docker daemon running?") {
			warnings++
		}
		if strings.HasPrefix(c, "docker volume rm") {
			t.Errorf("Docker down: %q", c)
		}
	}
	if warnings != 6 {
		t.Errorf("Docker down: %d warnings:\n%s", warnings, strings.Join(got, "\n"))
	}
	kept(downed, model.StatusBacklog, "pgdata")
	if _, ok := f.volumes[hex64("a")]; !ok {
		t.Error("Docker down: volume a removed")
	}
}
