package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/tmux"
)

// TestPlanRelease: at ReleaseDocker the plan has the task's live sessions
// and its Docker tag, asks first when something runs and says what ends
// and goes. Planning changes nothing. Levels 1 and 2 are refused, by
// PlanRelease and by Release, as is a level that is none.
func TestPlanRelease(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	task := e.task(t, "boxed", model.StatusActive, true)
	s := e.reportedSession(t, "boxed", "cid-1")
	before := len(fd.changes())

	p, err := e.app.PlanRelease(ctx, task, ReleaseDocker, ReleaseOpts{EndTmux: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Sessions) != 1 || p.Sessions[0].ID != s.ID || p.dockerTag != e.app.sandboxID(task) || p.Level != ReleaseDocker || !p.Opts.EndTmux {
		t.Fatalf("plan %+v", p)
	}
	if !p.Confirm() || p.NeedsForce() || p.Question() != `Remove what "T boxed" has on Docker?` || p.RepoLines() != nil {
		t.Errorf("confirm %v, force %v, %q, repo lines %q", p.Confirm(), p.NeedsForce(), p.Question(), p.RepoLines())
	}
	want := []string{"end 1 session: " + sessionName(*s) + " (they can be resumed)", "remove its Docker containers, volumes, networks and images"}
	if got := p.Lines(); !slices.Equal(got, want) {
		t.Errorf("lines %q", got)
	}
	for _, c := range fd.changes()[before:] {
		if c[0] != "ps" {
			t.Errorf("the plan ran docker %q", c)
		}
	}
	if got := e.session(t, s.ID); !got.State.Live() {
		t.Errorf("the plan ended session %d: %s", s.ID, got.State)
	}

	for _, l := range []ReleaseLevel{0, ReleaseRuntime, ReleaseContainers, ReleaseDocker + 1} {
		want := "not implemented yet"
		if l == 0 || l > ReleaseDocker {
			want = "invalid release level"
		}
		if _, err := e.app.PlanRelease(ctx, task, l, ReleaseOpts{}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("PlanRelease at %d: %v", l, err)
		}
		if err := e.app.Release(ctx, &ReleasePlan{Task: *task, Level: l}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Release at %d: %v", l, err)
		}
	}
	if got := e.session(t, s.ID); !got.State.Live() {
		t.Errorf("a refused release ended session %d: %s", s.ID, got.State)
	}

	// The sandbox off and no run dir: nothing on Docker, nothing asked.
	e.app.Sandbox = nil
	other := e.task(t, "plain", model.StatusActive, true)
	before = len(fd.changes())
	if p, err = e.app.PlanRelease(ctx, other, ReleaseDocker, ReleaseOpts{}); err != nil {
		t.Fatal(err)
	}
	if p.Confirm() || p.Lines() != nil || len(fd.changes()) != before {
		t.Errorf("plan %+v: confirm %v, lines %q, docker %q", p, p.Confirm(), p.Lines(), fd.changes()[before:])
	}
}

// callLog is a log of calls, one a line, in the order they were made.
type callLog struct {
	path string
	from int // lines already returned
}

// recordCalls logs, from now on, the docker calls of a but the
// reachability check and image inspects, the tmux calls (through a tmux
// on PATH that logs and runs the real one) and the steps a tells.
func recordCalls(t *testing.T, a *App) *callLog {
	t.Helper()
	real, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("no tmux")
	}
	dir := t.TempDir()
	l := &callLog{path: filepath.Join(dir, "calls")}
	script := fmt.Sprintf("#!/bin/sh\nprintf 'tmux %%s\\n' \"$*\" >> %q\nexec %q \"$@\"\n", l.path, real)
	if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	docker := a.Docker
	a.Docker = func(ctx context.Context, args ...string) (string, error) {
		if args[0] != "version" && !(args[0] == "image" && args[1] == "inspect") {
			l.add(t, "docker "+strings.Join(args, " "))
		}
		return docker(ctx, args...)
	}
	a.Out = io.MultiWriter(a.Out, writerFunc(func(p []byte) (int, error) {
		l.add(t, "out "+strings.TrimSuffix(string(p), "\n"))
		return len(p), nil
	}))
	return l
}

// writerFunc is an io.Writer that is a func.
type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// add appends line to l.
func (l *callLog) add(t *testing.T, line string) {
	f, err := os.OpenFile(l.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Error(err)
		return
	}
	defer f.Close()
	fmt.Fprintln(f, line)
}

// lines returns what was recorded since the last call, the tmux calls
// that kill nothing left out, tmux's own options and window IDs dropped,
// and each of the replacements' old strings replaced by the new.
func (l *callLog) lines(t *testing.T, replace ...string) []string {
	t.Helper()
	b, err := os.ReadFile(l.path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	all := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	if len(b) == 0 {
		all = nil
	}
	got, r := []string{}, strings.NewReplacer(replace...)
	for _, s := range all[l.from:] {
		if strings.HasPrefix(s, "tmux ") {
			i := strings.Index(s, " kill-")
			if i < 0 {
				continue
			}
			s = "tmux" + windowID.ReplaceAllString(s[i:], "@W")
		}
		got = append(got, r.Replace(s))
	}
	l.from = len(all)
	return got
}

var windowID = regexp.MustCompile(`@[0-9]+`)

// boxedTask is a new task of e with rw repo api, its container, a live
// session and, in its tmux session, a shell of the user's.
func boxedTask(t *testing.T, e *taskEnv, title string) *model.Task {
	t.Helper()
	ctx := context.Background()
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: title, NoFetch: true, Repos: []RepoArg{{"api", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.app.ensureSandbox(ctx, task); err != nil {
		t.Fatal(err)
	}
	s := &model.Session{TaskID: task.ID, State: model.StateIdle, ClaudeSessionID: "cid"}
	if err := e.app.Store.CreateSession(ctx, s); err != nil {
		t.Fatal(err)
	}
	for _, w := range []tmux.WindowSpec{{Name: "claude", Tag: windowTagOf(t, e.app, s.ID)}, {Name: "shell"}} {
		w.Session, w.Argv = tmux.SessionName(task.Slug), []string{"sleep", "60"}
		if _, err := e.app.Tmux.NewWindow(ctx, w); err != nil {
			t.Fatal(err)
		}
	}
	return task
}

// releaseSteps are the docker and tmux calls and the steps, in order, of a
// release at ReleaseDocker of a boxedTask, after its plan (PlanRelease),
// ID standing for its sandbox ID, CONTAINER for its container's name,
// SESSION for its tmux session and TASK for its slug. endTmux: its tmux
// session is killed; stop: the release stops once the sessions are
// closed (a close's loss check refused it).
func releaseSteps(endTmux, stop bool) []string {
	steps := []string{
		"docker ps --filter label=atelier.agent=ID --format {{.Names}}",
		"docker ps --filter label=atelier.task=ID --format {{.Names}}",
		"out TASK: end its sessions",
		"docker inspect --type container --format {{.Id}} {{.State.Running}} {{.Image}} {{json .Config.Labels}} CONTAINER",
		"docker rm -f " + fakeContainerID,
		"tmux kill-window -t @W",
	}
	if endTmux {
		steps = append(steps, "tmux kill-session -t =SESSION")
	}
	if stop {
		return steps
	}
	return append(steps,
		"out TASK: remove what it has on Docker",
		"docker inspect --type container --format {{.Id}} {{.State.Running}} {{.Image}} {{json .Config.Labels}} CONTAINER",
		"docker ps -aq --filter label=atelier.task=ID",
		"docker network ls -q --filter label=atelier.task=ID",
		"docker volume ls -q --filter label=atelier.task=ID",
		"docker image ls --no-trunc --filter label=atelier.task=ID --format {{.ID}} {{.Repository}}:{{.Tag}}",
	)
}

// TestReleaseSteps: a move to backlog, a close and Release at
// ReleaseDocker make these docker and tmux calls, in this order, and tell
// these steps: the sessions end (the task container removed at once, then
// their windows killed), the task's tmux session is killed (not by Release
// without EndTmux), a close checks its losses (git only: a close that
// loses work stops there), then the gate stops and what carries the task's
// Docker tag goes; a close then deletes the worktrees, branch and task
// dir.
func TestReleaseSteps(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	sandboxTaskEnv(t, e)
	l := recordCalls(t, e.app)
	check := func(task *model.Task, want []string) {
		t.Helper()
		id := e.app.sandboxID(task)
		got := l.lines(t, sandbox.ContainerName(id), "CONTAINER", id, "ID", task.Slug+":", "TASK:", tmux.SessionName(task.Slug), "SESSION")
		if !slices.Equal(got, want) {
			t.Errorf("%s:\n%s\nwant:\n%s", task.Slug, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}

	parked := boxedTask(t, e, "parked")
	l.lines(t)
	if err := e.app.setStatus(ctx, parked.Slug, model.StatusBacklog, false); err != nil {
		t.Fatal(err)
	}
	check(parked, releaseSteps(true, false))

	closed := boxedTask(t, e, "closed")
	l.lines(t)
	if err := e.app.setStatus(ctx, closed.Slug, model.StatusDone, false); err != nil {
		t.Fatal(err)
	}
	check(closed, append(releaseSteps(true, false),
		"out TASK: delete its worktrees and branch atl/closed",
		"out TASK: delete its task dir",
	))

	lossy := boxedTask(t, e, "lossy")
	e.commitIn(t, lossy.Slug, "api", "one")
	l.lines(t)
	if err := e.app.setStatus(ctx, lossy.Slug, model.StatusDone, false); err == nil || !strings.Contains(err.Error(), "nothing was deleted") {
		t.Fatalf("lossy close: %v", err)
	}
	check(lossy, releaseSteps(true, true))
	if !exists(e.app.Paths.RunDir(lossy.Slug)) {
		t.Error("a close that loses work removed the run dir")
	}

	freed := boxedTask(t, e, "freed")
	l.lines(t)
	p, err := e.app.PlanRelease(ctx, freed, ReleaseDocker, ReleaseOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.app.Release(ctx, p); err != nil {
		t.Fatal(err)
	}
	check(freed, releaseSteps(false, false))
	if got, _ := e.app.Store.GetTask(ctx, freed.ID); got.Status != model.StatusActive || exists(e.app.Paths.RunDir(freed.Slug)) ||
		!e.app.Tmux.HasSession(ctx, tmux.SessionName(freed.Slug)) {
		t.Errorf("after a release: status %s, run dir left %v, tmux session gone %v", got.Status,
			exists(e.app.Paths.RunDir(freed.Slug)), !e.app.Tmux.HasSession(ctx, tmux.SessionName(freed.Slug)))
	}
}

// TestReleaseRefusals: a task whose status changed since the plan is
// refused, unchanged, as is the assistant. An error of the release itself
// names the task.
func TestReleaseRefusals(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	task := e.task(t, "boxed", model.StatusActive, true)
	s := e.reportedSession(t, "boxed", "cid-1")
	p, err := e.app.PlanRelease(ctx, task, ReleaseDocker, ReleaseOpts{EndTmux: true})
	if err != nil {
		t.Fatal(err)
	}
	unchanged := func() {
		t.Helper()
		if got := e.session(t, s.ID); !got.State.Live() || len(fd.find("rm")) != 0 {
			t.Fatalf("session %s, docker rm %q", got.State, fd.find("rm"))
		}
	}

	e.app.ForAssistant = true
	if err := e.app.Release(ctx, p); err == nil || err.Error() != "task boxed: the assistant releases no task's resources; ask the user to" {
		t.Fatalf("the assistant's Release = %v", err)
	}
	unchanged()
	e.app.ForAssistant = false

	if err := e.app.Store.SetTaskStatus(ctx, task.ID, model.StatusReview); err != nil {
		t.Fatal(err)
	}
	if err := e.app.Release(ctx, p); err == nil || err.Error() != "task boxed is review now, no longer active: nothing changed" {
		t.Fatalf("Release = %v", err)
	}
	unchanged()

	p.Task.Status = model.StatusReview
	e.app.Docker = func(ctx context.Context, args ...string) (string, error) {
		if args[0] == "network" {
			return "", errDockerDown
		}
		return fd.run(ctx, args...)
	}
	if err := e.app.Release(ctx, p); err == nil || err.Error() != "task boxed: remove what it has on Docker: "+errDockerDown.Error() {
		t.Fatalf("Release with Docker failing = %v", err)
	}
}

// TestReleaseCheck: release's check runs once the sessions are closed and
// before anything goes: its error stops the release there. Once it passes,
// the rest runs to its end even if ctx is cancelled.
func TestReleaseCheck(t *testing.T) {
	e, fd := sandboxEnv(t)
	task := e.task(t, "boxed", model.StatusActive, true)
	s := e.reportedSession(t, "boxed", "cid-1")
	e.app.Docker = func(ctx context.Context, args ...string) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return fd.run(ctx, args...)
	}
	refusal := errors.New("refused")
	err := e.app.release(context.Background(), task, ReleaseDocker, ReleaseOpts{}, func(context.Context) error {
		if got := e.session(t, s.ID); got.State != model.StateStopped {
			t.Errorf("session %s when checked", got.State)
		}
		return refusal
	})
	if !errors.Is(err, refusal) || !exists(e.app.Paths.RunDir(task.Slug)) {
		t.Fatalf("release = %v; run dir kept: %v", err, exists(e.app.Paths.RunDir(task.Slug)))
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err = e.app.release(ctx, task, ReleaseDocker, ReleaseOpts{}, func(context.Context) error {
		cancel()
		return nil
	})
	if err != nil || exists(e.app.Paths.RunDir(task.Slug)) {
		t.Fatalf("release after a cancel = %v; run dir left: %v", err, exists(e.app.Paths.RunDir(task.Slug)))
	}
}
