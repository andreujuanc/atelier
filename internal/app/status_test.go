package app

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/sandbox"
)

// setStatus moves task ref to status to as atl status --yes does: plan,
// then change (force as given).
func (a *App) setStatus(ctx context.Context, ref string, to model.Status, force bool) error {
	p, err := a.PlanStatus(ctx, ref, to)
	if err != nil {
		return err
	}
	return a.ChangeStatus(ctx, p, force)
}

// TestRepoLossString: counts with thousands separators, singular for one.
func TestRepoLossString(t *testing.T) {
	for l, want := range map[RepoLoss]string{
		{}:                             "nothing uncommitted or unpushed",
		{Uncommitted: 1}:               "1 uncommitted file",
		{Uncommitted: 12, Unpushed: 3}: "12 uncommitted files · 3 unpushed commits",
		{Unpushed: 1234567}:            "1,234,567 unpushed commits",
	} {
		if got := l.String(); got != want {
			t.Errorf("%+v: %q, want %q", l, got, want)
		}
	}
}

// TestPlanStatus: a close's plan counts, per rw repo, the files with
// uncommitted changes (untracked ones too, not the ignored) and the
// commits only the task branch has; it asks first, with force when
// something is lost. A move to backlog asks only when something runs; the
// other changes ask nothing. Planning changes nothing.
func TestPlanStatus(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	e.addRepo(t, "web", "main")
	e.addRepo(t, "docs", "main")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "plan", NoFetch: true,
		Repos: []RepoArg{{"api", model.ModeRW}, {"web", model.ModeRW}, {"docs", model.ModeRO}}})
	if err != nil {
		t.Fatal(err)
	}
	wt := e.app.Paths.WorktreePath(task.Slug, "api")
	e.commitIn(t, task.Slug, "api", "one")
	e.commitIn(t, task.Slug, "api", "two")
	if err := os.WriteFile(filepath.Join(e.canonical("api"), ".git", "info", "exclude"), []byte("node_modules/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"new.txt", filepath.Join("d", "x.txt"), filepath.Join("node_modules", "m", "a.js")} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(wt, f)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wt, f), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	p, err := e.app.PlanStatus(ctx, task.Slug, model.StatusDone)
	if err != nil {
		t.Fatal(err)
	}
	want := []RepoLoss{{Repo: "api", Uncommitted: 2, Unpushed: 2}, {Repo: "web"}}
	if !reflect.DeepEqual(p.Repos, want) || !p.Confirm() || !p.NeedsForce() || p.Question() != `Close "plan" as done?` {
		t.Fatalf("plan %+v: confirm %v, force %v, %q", p.Repos, p.Confirm(), p.NeedsForce(), p.Question())
	}
	if got := p.Lines(); !slices.Equal(got, []string{"delete its worktrees, branch and task dir"}) {
		t.Errorf("lines %q", got)
	}
	if got := p.RepoLines(); !slices.Equal(got, []string{"api  2 uncommitted files · 2 unpushed commits", "web  nothing uncommitted or unpushed"}) {
		t.Errorf("repo lines %q", got)
	}
	if got, _ := e.app.Store.GetTask(ctx, task.ID); got.Status != model.StatusActive || !exists(filepath.Join(wt, "new.txt")) {
		t.Fatalf("the plan changed the task: %s", got.Status)
	}

	for _, c := range []struct {
		to      model.Status
		running []string
		confirm bool
	}{
		{model.StatusBacklog, nil, false},
		{model.StatusBacklog, []string{"atl-plan-1"}, true},
		{model.StatusReview, nil, false},
	} {
		p, err := e.app.PlanStatus(ctx, task.Slug, c.to)
		if err != nil {
			t.Fatal(err)
		}
		p.Containers = c.running
		if p.Confirm() != c.confirm || p.NeedsForce() || p.Repos != nil {
			t.Errorf("→ %s, running %v: confirm %v, force %v, repos %v", c.to, c.running, p.Confirm(), p.NeedsForce(), p.Repos)
		}
	}
}

// TestClose: a close ends the task's sessions and deletes its worktrees,
// its branch in each rw repo, its task dir and, of its Claude dir, all but
// the transcripts; its port offset is free again. Its steps go to the
// writer WithOut gave it, not to App.Out.
func TestClose(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	e.addRepo(t, "web", "main")
	e.addRepo(t, "docs", "main")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "x", NoFetch: true,
		Repos: []RepoArg{{"api", model.ModeRW}, {"web", model.ModeRW}, {"docs", model.ModeRO}}})
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for _, st := range []model.SessionState{model.StateIdle, model.StateStopped, model.StateEnded} {
		s := &model.Session{TaskID: task.ID, State: st}
		if err := e.app.Store.CreateSession(ctx, s); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, s.ID)
	}
	claude := e.app.Paths.ClaudeDir(task.Slug)
	transcript := filepath.Join(claude, "projects", "k", "t.jsonl")
	for _, f := range []string{transcript, filepath.Join(claude, "todos", "x.json")} {
		if err := os.MkdirAll(filepath.Dir(f), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	e.app.Out.(*bytes.Buffer).Reset()

	var steps bytes.Buffer
	if err := e.app.setStatus(WithOut(ctx, &steps), task.Slug, model.StatusDone, false); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.app.Store.GetTask(ctx, task.ID); got.Status != model.StatusDone {
		t.Fatalf("status %s", got.Status)
	}
	if exists(e.app.Paths.TaskDir(task.Slug)) {
		t.Error("task dir left")
	}
	for _, r := range []string{"api", "web"} {
		if n := worktreeCount(t, e.canonical(r)); n != 1 {
			t.Errorf("%s: %d worktrees", r, n)
		}
		assertNoBranch(t, e.canonical(r), task.Branch)
	}
	if !exists(e.canonical("docs")) {
		t.Error("ro repo removed")
	}
	for _, id := range ids {
		if s, _ := e.app.Store.GetSession(ctx, id); s.State != model.StateEnded {
			t.Errorf("session %d is %s", id, s.State)
		}
	}
	if entries, err := os.ReadDir(claude); err != nil || len(entries) != 1 || !exists(transcript) {
		t.Errorf("Claude dir: %v, %v", entries, err)
	}
	if out := e.outString(); steps.String() != "x: end its sessions\nx: delete its worktrees and branch atl/x\nx: delete its task dir\n" || out != "" {
		t.Errorf("steps %q, App.Out %q", steps.String(), out)
	}
	other, err := e.app.NewTask(ctx, NewTaskOpts{Title: "next", NoFetch: true, Repos: []RepoArg{{"docs", model.ModeRO}}})
	if err != nil {
		t.Fatal(err)
	}
	if other.PortOffset != task.PortOffset {
		t.Errorf("port offset %d, want the closed task's %d", other.PortOffset, task.PortOffset)
	}
}

// TestCloseRefusals: work that would be lost needs force, which deletes
// only the work the plan showed: more refuses the close; a worktree git cannot check stops the
// close, forced or not. A refused close deletes nothing and leaves the
// sessions resumable (not ended).
func TestCloseRefusals(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "x", NoFetch: true, Repos: []RepoArg{{"api", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	s := &model.Session{TaskID: task.ID, State: model.StateStopped}
	if err := e.app.Store.CreateSession(ctx, s); err != nil {
		t.Fatal(err)
	}
	wt := e.app.Paths.WorktreePath(task.Slug, "api")
	refused := func(err error, want string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), want) || !strings.HasSuffix(err.Error(), "(it is active)") {
			t.Fatalf("err = %v, want %q", err, want)
		}
		if got, _ := e.app.Store.GetTask(ctx, task.ID); got.Status != model.StatusActive || !exists(wt) {
			t.Fatalf("refused close changed the task: %s", got.Status)
		}
		git(t, e.canonical("api"), "rev-parse", "--verify", "refs/heads/"+task.Branch)
		if got, _ := e.app.Store.GetSession(ctx, s.ID); got.State != model.StateStopped {
			t.Fatalf("session %s", got.State)
		}
	}

	e.commitIn(t, task.Slug, "api", "one")
	refused(e.app.setStatus(ctx, task.Slug, model.StatusDone, false),
		"task x → done: api: 1 unpushed commit; nothing was deleted (its sessions are stopped: atl resume x resumes them)")

	git(t, wt, "push", "-q", "origin", task.Branch)
	p, err := e.app.PlanStatus(ctx, task.Slug, model.StatusDone)
	if err != nil || p.NeedsForce() {
		t.Fatalf("pushed: %+v, %v", p.Repos, err)
	}
	if err := os.WriteFile(filepath.Join(wt, "late.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	refused(e.app.ChangeStatus(ctx, p, false), "api: 1 uncommitted file; nothing was deleted")

	if err := os.Rename(filepath.Join(wt, ".git"), filepath.Join(wt, "git")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.app.PlanStatus(ctx, task.Slug, model.StatusDone); err == nil || !strings.Contains(err.Error(), "repo api: its worktree "+wt+" cannot be checked: "+wt+" is not a worktree of "+e.canonical("api")+": it has no .git; "+
		"if git lost its registration, atl repair x registers it again; else move what you need out of it and delete it, then try again") {
		t.Fatalf("plan with a broken worktree: %v", err)
	}
	refused(e.app.ChangeStatus(ctx, p, true), "repo api: its worktree "+wt+" cannot be checked")

	if err := os.Rename(filepath.Join(wt, "git"), filepath.Join(wt, ".git")); err != nil {
		t.Fatal(err)
	}
	// force deletes only what the plan showed.
	refused(e.app.ChangeStatus(ctx, p, true), "api: 1 uncommitted file; nothing was deleted")
	if p, err = e.app.PlanStatus(ctx, task.Slug, model.StatusDone); err != nil || !p.NeedsForce() {
		t.Fatalf("dirty: %+v, %v", p.Repos, err)
	}
	head := e.commitIn(t, task.Slug, "api", "two")
	refused(e.app.ChangeStatus(ctx, p, true), "api: 1 uncommitted file · 1 unpushed commit (confirmed: 1 uncommitted file); nothing was deleted")
	git(t, e.canonical("api"), "cat-file", "-e", head)

	if p, err = e.app.PlanStatus(ctx, task.Slug, model.StatusDone); err != nil {
		t.Fatal(err)
	}
	if err := e.app.ChangeStatus(ctx, p, true); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.app.Store.GetSession(ctx, s.ID); got.State != model.StateEnded {
		t.Fatalf("session %s after the close", got.State)
	}
}

// A repo whose clone is gone is no obstacle to a close, or to removing the
// repo, once its worktree is gone too; both are refused while the worktree
// is there, or when the whole repos dir is gone.
func TestCloneGone(t *testing.T) {
	ctx := context.Background()
	for what, do := range map[string]func(a *App) error{
		"close": func(a *App) error { return a.setStatus(ctx, "x", model.StatusDone, false) },
		"repo rm": func(a *App) error {
			_, err := removeRepos(ctx, a, "x", []string{"api"}, false)
			return err
		},
	} {
		t.Run(what, func(t *testing.T) {
			e := newTaskEnv(t)
			e.addRepo(t, "api", "main")
			e.addRepo(t, "web", "main")
			task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "x", NoFetch: true, Repos: []RepoArg{{"api", model.ModeRW}, {"web", model.ModeRW}}})
			if err != nil {
				t.Fatal(err)
			}
			api, web := e.app.Paths.WorktreePath("x", "api"), e.app.Paths.WorktreePath("x", "web")
			if err := os.RemoveAll(e.canonical("api")); err != nil {
				t.Fatal(err)
			}
			want := "repo api: its clone " + e.canonical("api") + " is gone, so its worktree " + api + " cannot be checked"
			if err := do(e.app); err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "repair") {
				t.Fatalf("with the worktree there: %v", err)
			}
			if !exists(filepath.Join(api, "README")) || !exists(web) {
				t.Fatal("a refused call deleted something")
			}

			if err := os.RemoveAll(api); err != nil {
				t.Fatal(err)
			}
			away := e.app.Paths.Repos + ".away"
			if err := os.Rename(e.app.Paths.Repos, away); err != nil {
				t.Fatal(err)
			}
			if err := do(e.app); err == nil {
				t.Fatal("with the repos dir gone: no error")
			}
			if err := os.Rename(away, e.app.Paths.Repos); err != nil {
				t.Fatal(err)
			}

			if err := do(e.app); err != nil {
				t.Fatalf("with the worktree gone: %v", err)
			}
			got, err := e.app.Store.GetTask(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			if what == "repo rm" {
				if len(got.Repos) != 1 || got.Repos[0].Name != "web" || !exists(web) {
					t.Errorf("repos %+v", got.Repos)
				}
				return
			}
			if got.Status != model.StatusDone || exists(e.app.Paths.TaskDir("x")) || worktreeCount(t, e.canonical("web")) != 1 {
				t.Errorf("status %s, or something left", got.Status)
			}
			assertNoBranch(t, e.canonical("web"), task.Branch)
		})
	}
}

// sandboxTaskEnv turns the sandbox on for e, with fd as its Docker daemon
// and no gate.
func sandboxTaskEnv(t *testing.T, e *taskEnv) *fakeDocker {
	t.Helper()
	atl := filepath.Join(e.root, "atl-binary")
	if err := os.WriteFile(atl, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", testToken)
	fd := &fakeDocker{}
	e.app.AtlBin = atl
	e.app.Sandbox = &sandbox.Config{Image: "task-image"}
	e.app.Docker = fd.run
	e.app.StartGate = func(string, string, int64, string, string, []string) error { return nil }
	return fd
}

// TestCloseDocker: a Docker error stops a close, the task unchanged; once
// Docker answers, the close removes what the task has there. With the
// sandbox off, a task that once ran sandboxed (it has a run dir) is
// cleaned up too: Docker not answering stops its close.
func TestCloseDocker(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	fd := sandboxTaskEnv(t, e)
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "boxed", NoFetch: true, Repos: []RepoArg{{"api", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.app.ensureSandbox(ctx, task); err != nil {
		t.Fatal(err)
	}
	p, err := e.app.PlanStatus(ctx, task.Slug, model.StatusDone)
	if err != nil {
		t.Fatal(err)
	}
	if l := p.Lines(); !slices.Equal(l, []string{"remove its Docker containers, volumes, networks and images", "delete its worktrees, branch and task dir"}) {
		t.Errorf("lines %q", l)
	}
	fd.mu.Lock()
	fd.down = true
	fd.mu.Unlock()
	if err := e.app.ChangeStatus(ctx, p, false); err == nil || !strings.HasSuffix(err.Error(), "(it is active)") {
		t.Fatalf("close without Docker: %v", err)
	}
	if got, _ := e.app.Store.GetTask(ctx, task.ID); got.Status != model.StatusActive || !exists(e.app.Paths.WorktreePath(task.Slug, "api")) {
		t.Fatalf("failed close changed the task: %s", got.Status)
	}

	fd.mu.Lock()
	fd.down = false
	fd.mu.Unlock()
	if err := e.app.setStatus(ctx, task.Slug, model.StatusDone, false); err != nil {
		t.Fatal(err)
	}
	fd.mu.Lock()
	left := fd.label != ""
	fd.mu.Unlock()
	if left || exists(e.app.Paths.RunDir(task.Slug)) {
		t.Errorf("container left: %v; run dir left: %v", left, exists(e.app.Paths.RunDir(task.Slug)))
	}

	e.app.Sandbox = nil
	e.app.Docker = func(context.Context, ...string) (string, error) { return "", errDockerDown }
	other, err := e.app.NewTask(ctx, NewTaskOpts{Title: "other", NoFetch: true, Repos: []RepoArg{{"api", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := sandbox.MakeRunDir(e.app.Paths.RunDir(other.Slug)); err != nil { // it ran sandboxed once
		t.Fatal(err)
	}
	if err := e.app.setStatus(ctx, other.Slug, model.StatusCancelled, false); err == nil || !strings.Contains(err.Error(), errDockerDown.Error()) {
		t.Fatalf("close without Docker, sandbox off: %v", err)
	}
	if got, _ := e.app.Store.GetTask(ctx, other.ID); got.Status != model.StatusActive || !exists(e.app.Paths.RunDir(other.Slug)) {
		t.Errorf("failed close changed the task: %s", got.Status)
	}
}

// TestCloseBacklogStopFails: closing a task an older atl left in backlog
// with live sessions, when they cannot all be stopped, resumes them, which
// moves the task to active: the error says the status it has.
func TestCloseBacklogStopFails(t *testing.T) {
	e := newEnv(t) // skipped without tmux
	ctx := context.Background()
	task := e.task(t, "plain", model.StatusActive, true)
	s := e.reportedSession(t, "plain", "cid-a")
	failUpdate(t, e, fmt.Sprintf("OLD.id = %d AND NEW.state = 'stopped'", s.ID))
	if err := e.app.Store.SetTaskStatus(ctx, task.ID, model.StatusBacklog); err != nil {
		t.Fatal(err)
	}
	if err := e.app.setStatus(ctx, "plain", model.StatusDone, false); err == nil || !strings.HasSuffix(err.Error(), "(it is active)") {
		t.Fatalf("err = %v", err)
	}
	if got, _ := e.app.Store.GetTask(ctx, task.ID); got.Status != model.StatusActive {
		t.Fatalf("status %s", got.Status)
	}
}

// TestPark: backlog removes the task's container and run dir and keeps its
// worktrees, branch and task dir. A session started in it moves it to
// active, but not one the assistant starts.
func TestPark(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	fd := sandboxTaskEnv(t, e)
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "later", NoFetch: true, Repos: []RepoArg{{"api", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.app.ensureSandbox(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := e.app.setStatus(ctx, task.Slug, model.StatusBacklog, false); err != nil {
		t.Fatal(err)
	}
	fd.mu.Lock()
	left := fd.label != ""
	fd.mu.Unlock()
	if left || exists(e.app.Paths.RunDir(task.Slug)) {
		t.Errorf("container left: %v; run dir left: %v", left, exists(e.app.Paths.RunDir(task.Slug)))
	}
	if got, _ := e.app.Store.GetTask(ctx, task.ID); got.Status != model.StatusBacklog {
		t.Fatalf("status %s", got.Status)
	}
	if !exists(e.app.Paths.WorktreePath(task.Slug, "api")) || !exists(filepath.Join(e.app.Paths.TaskDir(task.Slug), "CLAUDE.md")) {
		t.Fatal("backlog removed the worktree or the task dir")
	}
	git(t, e.canonical("api"), "rev-parse", "--verify", "refs/heads/"+task.Branch)

	e.app.ForAssistant = true
	if _, err := e.app.NewSession(ctx, task.Slug, ""); err == nil || !strings.Contains(err.Error(), "the assistant changes no task's status") {
		t.Fatalf("assistant's session in backlog: %v", err)
	}
	e.app.ForAssistant = false
	e.app.Out.(*bytes.Buffer).Reset()
	if _, err := e.app.NewSession(ctx, task.Slug, ""); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.app.Store.GetTask(ctx, task.ID); got.Status != model.StatusActive {
		t.Fatalf("status %s after a session started", got.Status)
	}
	if out := e.outString(); !strings.Contains(out, "task later moved from backlog to active\n") {
		t.Errorf("output %q", out)
	}
}

// TestDoctorDockerLeftovers: doctor names the backlog and closed tasks
// that still have something with their Docker tag, not the active ones
// nor a backlog task whose sessions still run (it is in use).
func TestDoctorDockerLeftovers(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	closed := e.task(t, "closed", model.StatusDone, false)
	parked := e.task(t, "parked", model.StatusBacklog, false)
	active := e.task(t, "busy", model.StatusActive, false)
	inUse := e.task(t, "legacy", model.StatusBacklog, false) // an older atl let it run
	if err := e.app.Store.CreateSession(ctx, &model.Session{TaskID: inUse.ID, State: model.StateIdle}); err != nil {
		t.Fatal(err)
	}
	e.app.Docker = func(ctx context.Context, args ...string) (string, error) {
		switch call := strings.Join(args, " "); {
		case strings.HasPrefix(call, "ps -a --filter label=atelier.task "):
			return e.app.sandboxID(closed) + "\n" + e.app.sandboxID(active) + "\n" + e.app.sandboxID(inUse) + "\n", nil
		case strings.HasPrefix(call, "volume ls --filter label=atelier.task "):
			return e.app.sandboxID(parked) + "\n", nil
		}
		return fd.run(ctx, args...)
	}
	c := e.app.checkDockerLeftovers(ctx)
	want := "parked (backlog): 1 volume with the task's Docker tag atelier.task=" + e.app.sandboxID(parked) +
		"; closed (done): 1 container with the task's Docker tag atelier.task=" + e.app.sandboxID(closed) + "; "
	if !c.Warn || !strings.HasPrefix(c.Detail, want) || strings.Contains(c.Detail, "busy") || strings.Contains(c.Detail, "legacy") {
		t.Fatalf("leftovers: %+v", c)
	}
	e.app.Docker = fd.run
	if c := e.app.checkDockerLeftovers(ctx); c.Warn || c.Detail != "no backlog or closed task has anything on Docker" {
		t.Fatalf("none: %+v", c)
	}
}

// TestDoctorRelays: with the tcp transport a task container gets a relay
// of this atl's version of the gate's protocol; doctor names a container
// whose relay is of another version, or from before containers named it,
// and how it is replaced. A session start with none running replaces it.
func TestDoctorRelays(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	e.app.Sandbox.Transport = sandbox.Transport{TCP: true, Listen: sandbox.DefaultListen, Host: sandbox.DefaultGateHost}
	e.app.Docker = func(ctx context.Context, args ...string) (string, error) {
		if len(args) > 1 && args[0] == "volume" && args[1] == "inspect" { // the relay volume, made anew
			return "", fmt.Errorf("Error response from daemon: get %s: no such volume", args[len(args)-1])
		}
		return fd.run(ctx, args...)
	}
	task := e.task(t, "boxed", model.StatusActive, true)
	if _, err := e.app.ensureSandbox(ctx, task); err != nil {
		t.Fatal(err)
	}
	if c := e.app.checkRelays(ctx); c.Warn || fd.relay != sandbox.GateProtocol {
		t.Errorf("a new container: relay %q, %+v", fd.relay, c)
	}
	for relay, want := range map[string]string{"2": "boxed (version 2)", "": "boxed (version unknown"} {
		fd.relay = relay
		c := e.app.checkRelays(ctx)
		if !c.Warn || !strings.HasPrefix(c.Detail, want) || !strings.Contains(c.Detail, "next session start") ||
			!strings.Contains(c.Detail, "restart <task>") {
			t.Errorf("relay %q: %+v", relay, c)
		}
	}

	// Made by an atl of another version: another spec, replaced.
	fd.label, fd.relay = "of-version-2", "2"
	if _, err := e.app.ensureSandbox(ctx, task); err != nil {
		t.Fatal(err)
	}
	if n := len(fd.find("rm")); n != 1 || fd.relay != sandbox.GateProtocol {
		t.Errorf("not replaced: %d docker rm, relay %q", n, fd.relay)
	}
	if c := e.app.checkRelays(ctx); c.Warn {
		t.Errorf("replaced: %+v", c)
	}
}
