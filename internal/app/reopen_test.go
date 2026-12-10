package app

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/sandbox"
)

// reopened checks that task slug is open as st and has what a new task has:
// its task dir with CLAUDE.md and the settings, and for rw repo api a
// worktree of the canonical clone on the task branch at head. It returns
// the task as stored.
func reopened(t *testing.T, e *taskEnv, slug string, st model.Status, head string) *model.Task {
	t.Helper()
	ctx := context.Background()
	task, err := e.app.Store.GetTaskBySlug(ctx, slug)
	if err != nil {
		t.Fatal(err)
	}
	if task.Status != st {
		t.Fatalf("status %s, want %s", task.Status, st)
	}
	dir := e.app.Paths.TaskDir(slug)
	for _, f := range []string{"CLAUDE.md", filepath.Join(".claude", "settings.json")} {
		if !exists(filepath.Join(dir, f)) {
			t.Errorf("%s missing after reopen", f)
		}
	}
	wt := e.app.Paths.WorktreePath(slug, "api")
	if b := git(t, wt, "symbolic-ref", "--short", "HEAD"); b != "atl/"+slug {
		t.Fatalf("worktree on %s", b)
	}
	if got := git(t, wt, "rev-parse", "HEAD"); got != head {
		t.Fatalf("worktree HEAD %s, want %s", got, head)
	}
	v, err := e.app.Get(ctx, slug)
	if err != nil {
		t.Fatal(err)
	}
	for _, rs := range v.RepoStatus {
		if rs.Err != "" || rs.Dirty {
			t.Errorf("repo %+v after reopen", rs)
		}
	}
	// Sessions can start in it again.
	if _, err := e.app.checkLaunchable(task); err != nil {
		t.Fatal(err)
	}
	return task
}

// done → active: the task branch starts again from the task's base as of
// now (recorded), in a new worktree, with the task dir, CLAUDE.md and the
// settings back; the old sessions are not resumed.
func TestReopenFromBase(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	e.addRepo(t, "docs", "main")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "again", Repos: []RepoArg{{"api", model.ModeRW}, {"docs", model.ModeRO}}})
	if err != nil {
		t.Fatal(err)
	}
	e.commitIn(t, task.Slug, "api", "work")
	s := &model.Session{TaskID: task.ID, State: model.StateIdle}
	if err := e.app.Store.CreateSession(ctx, s); err != nil {
		t.Fatal(err)
	}
	if err := e.app.setStatus(ctx, task.Slug, model.StatusDone, true); err != nil {
		t.Fatal(err)
	}
	tip := e.pushOrigin(t, "api", "newer")

	if err := e.app.setStatus(ctx, task.Slug, model.StatusActive, false); err != nil {
		t.Fatal(err)
	}
	got := reopened(t, e, task.Slug, model.StatusActive, tip)
	if got.Repos[0].BaseCommit != tip || got.Repos[0].BaseBranch != "main" {
		t.Errorf("base not recorded: %+v", got.Repos[0])
	}
	if exists(filepath.Join(e.app.Paths.TaskDir(task.Slug), "docs")) {
		t.Error("ro repo got a worktree")
	}
	md, _ := os.ReadFile(filepath.Join(e.app.Paths.TaskDir(task.Slug), "CLAUDE.md"))
	if !strings.Contains(string(md), e.canonical("docs")) {
		t.Errorf("CLAUDE.md does not list docs:\n%s", md)
	}
	if old, _ := e.app.Store.GetSession(ctx, s.ID); old.State != model.StateEnded {
		t.Errorf("old session %s", old.State)
	}
}

// A task branch the clone still has (an older atl's close kept it, or a
// reopen was killed after making it) is checked out again, its commits
// kept; so is a worktree still there (an older atl's atl status done kept
// it), also when its directory was removed by hand.
func TestReopenKeepsWork(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	// closedAsOld marks task done as an older atl left it: its worktree
	// removed but not its branch, or (keepWorktree) both kept.
	closedAsOld := func(title string, keepWorktree bool) (*model.Task, string) {
		t.Helper()
		task, err := e.app.NewTask(ctx, NewTaskOpts{Title: title, Repos: []RepoArg{{"api", model.ModeRW}}})
		if err != nil {
			t.Fatal(err)
		}
		head := e.commitIn(t, task.Slug, "api", "work")
		if !keepWorktree {
			git(t, e.canonical("api"), "worktree", "remove", "-f", "-f", e.app.Paths.WorktreePath(task.Slug, "api"))
			if err := os.RemoveAll(e.app.Paths.TaskDir(task.Slug)); err != nil {
				t.Fatal(err)
			}
		}
		if err := e.app.Store.SetTaskStatus(ctx, task.ID, model.StatusDone); err != nil {
			t.Fatal(err)
		}
		return task, head
	}

	task, head := closedAsOld("kept branch", false)
	e.app.Out.(*bytes.Buffer).Reset()
	var steps bytes.Buffer
	if err := e.app.setStatus(WithOut(ctx, &steps), task.Slug, model.StatusReview, false); err != nil {
		t.Fatal(err)
	}
	reopened(t, e, task.Slug, model.StatusReview, head)
	if out := steps.String(); !strings.Contains(out, "repo api: branch atl/kept-branch is still there") || e.outString() != "" {
		t.Errorf("steps %q, App.Out %q", out, e.outString())
	}

	task, head = closedAsOld("kept worktree", true)
	if err := e.app.setStatus(ctx, task.Slug, model.StatusActive, false); err != nil {
		t.Fatal(err)
	}
	reopened(t, e, task.Slug, model.StatusActive, head)

	task, head = closedAsOld("by hand", true)
	if err := os.RemoveAll(e.app.Paths.TaskDir(task.Slug)); err != nil {
		t.Fatal(err)
	}
	if err := e.app.setStatus(ctx, task.Slug, model.StatusActive, false); err != nil {
		t.Fatal(err)
	}
	reopened(t, e, task.Slug, model.StatusActive, head)
}

// A reopen takes a port offset no open task has, of this workspace or
// another: its old one may have been given to a task since it closed.
func TestReopenFreePortOffset(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	beta := twoWorkspaces(t, e)
	mkOtherTask(t, beta, "theirs", model.StatusActive, 100)
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "old", NoFetch: true, Repos: []RepoArg{{"api", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.app.setStatus(ctx, task.Slug, model.StatusCancelled, false); err != nil {
		t.Fatal(err)
	}
	other, err := e.app.NewTask(ctx, NewTaskOpts{Title: "new", NoFetch: true, Repos: []RepoArg{{"api", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	if other.PortOffset != task.PortOffset {
		t.Fatalf("test setup: offsets %d and %d", other.PortOffset, task.PortOffset)
	}
	if err := e.app.setStatus(ctx, task.Slug, model.StatusActive, false); err != nil {
		t.Fatal(err)
	}
	got, _ := e.app.Store.GetTask(ctx, task.ID)
	if got.PortOffset != 200 {
		t.Fatalf("offset %d, want 200 (0 is %s's, 100 the other workspace's)", got.PortOffset, other.Slug)
	}
}

// A reopen that fails part way undoes what it made and leaves the task
// closed: here the second repo's task branch is checked out elsewhere.
func TestReopenFailureLeavesTaskClosed(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	e.addRepo(t, "web", "main")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "half", Repos: []RepoArg{{"api", model.ModeRW}, {"web", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.app.setStatus(ctx, task.Slug, model.StatusDone, false); err != nil {
		t.Fatal(err)
	}
	e.pushOrigin(t, "api", "newer")
	elsewhere := filepath.Join(e.root, "elsewhere")
	git(t, e.canonical("web"), "worktree", "add", "-q", "-b", "atl/half", elsewhere)

	err = e.app.setStatus(ctx, task.Slug, model.StatusActive, false)
	if err == nil || !strings.Contains(err.Error(), "task half → active: ") || !strings.Contains(err.Error(), "it stays done") {
		t.Fatalf("err = %v", err)
	}
	got, err := e.app.Store.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != model.StatusDone || got.Repos[0].BaseCommit != task.Repos[0].BaseCommit {
		t.Fatalf("task changed: %+v", got)
	}
	if exists(e.app.Paths.TaskDir(task.Slug)) {
		t.Fatal("task dir left behind")
	}
	if n := worktreeCount(t, e.canonical("api")); n != 1 {
		t.Fatalf("api has %d worktrees", n)
	}
	assertNoBranch(t, e.canonical("api"), "atl/half")

	// Once the branch is free the reopen works.
	git(t, e.canonical("web"), "worktree", "remove", elsewhere)
	if err := e.app.setStatus(ctx, task.Slug, model.StatusActive, false); err != nil {
		t.Fatal(err)
	}
}

// Between active and review, out of backlog and between done and
// cancelled only the status changes.
func TestStatusOnlyChanges(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "plain", Backlog: true, Repos: []RepoArg{{"api", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	wt := e.app.Paths.WorktreePath(task.Slug, "api")
	for _, st := range []model.Status{model.StatusActive, model.StatusReview, model.StatusActive} {
		if err := e.app.setStatus(ctx, task.Slug, st, false); err != nil {
			t.Fatal(err)
		}
		if got, _ := e.app.Store.GetTask(ctx, task.ID); got.Status != st || !exists(wt) {
			t.Fatalf("→ %s: status %s, worktree there: %v", st, got.Status, exists(wt))
		}
	}
	if err := e.app.setStatus(ctx, task.Slug, model.StatusDone, false); err != nil {
		t.Fatal(err)
	}
	if err := e.app.setStatus(ctx, task.Slug, model.StatusCancelled, false); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.app.Store.GetTask(ctx, task.ID); got.Status != model.StatusCancelled || exists(e.app.Paths.TaskDir(task.Slug)) {
		t.Fatalf("done → cancelled: %s, task dir made: %v", got.Status, exists(e.app.Paths.TaskDir(task.Slug)))
	}
}

// A plan carried out after the task's status changed is refused, and
// changes nothing.
func TestChangeStatusStalePlan(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "racing", NoFetch: true, Repos: []RepoArg{{"api", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	p, err := e.app.PlanStatus(ctx, task.Slug, model.StatusDone)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.app.Store.SetTaskStatus(ctx, task.ID, model.StatusReview); err != nil {
		t.Fatal(err)
	}
	if err := e.app.ChangeStatus(ctx, p, true); err == nil || err.Error() != "task racing is review now, no longer active: nothing changed" {
		t.Fatalf("err = %v", err)
	}
	if !exists(e.app.Paths.WorktreePath(task.Slug, "api")) {
		t.Fatal("stale plan removed the worktree")
	}
}

// Reopening is refused inside a task container, like closing.
func TestReopenInsideSandbox(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "boxed", Repos: []RepoArg{{"api", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.app.setStatus(ctx, task.Slug, model.StatusDone, false); err != nil {
		t.Fatal(err)
	}
	t.Setenv(sandbox.InEnv, "boxed-123456")
	if err := e.app.setStatus(ctx, task.Slug, model.StatusActive, false); err == nil || !strings.Contains(err.Error(), "inside a task container") {
		t.Fatalf("err = %v", err)
	}
	t.Setenv(sandbox.InEnv, "")
	if got, _ := e.app.Store.GetTask(ctx, task.ID); got.Status != model.StatusDone || exists(e.app.Paths.TaskDir(task.Slug)) {
		t.Fatalf("task changed: %+v", got)
	}
}

// With the sandbox on: a container an older atl's close left is removed by
// the reopen, and the next session gets a new container.
func TestReopenSandboxed(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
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

	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "boxed", Repos: []RepoArg{{"api", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.app.ensureSandbox(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := e.app.Store.SetTaskStatus(ctx, task.ID, model.StatusDone); err != nil {
		t.Fatal(err)
	}
	runs := len(fd.find("run"))

	if err := e.app.setStatus(ctx, task.Slug, model.StatusActive, false); err != nil {
		t.Fatal(err)
	}
	fd.mu.Lock()
	left := fd.label != ""
	fd.mu.Unlock()
	if left {
		t.Fatalf("the old container was not removed: %q", fd.calls)
	}
	settings, err := os.ReadFile(filepath.Join(e.app.Paths.TaskDir(task.Slug), ".claude", "settings.json"))
	if err != nil || !strings.Contains(string(settings), "'"+sandbox.InBin+"' hook SessionStart") {
		t.Fatalf("settings do not call the container's atl: %v\n%s", err, settings)
	}
	if _, err := e.app.ensureSandbox(ctx, task); err != nil {
		t.Fatal(err)
	}
	if n := len(fd.find("run")); n != runs+1 {
		t.Fatalf("docker run calls %d, want a new container (%d)", n, runs+1)
	}
}

// A reopen is refused, and the task stays closed with nothing changed,
// when what is at a worktree's path is not a worktree of the repo's clone,
// or when a repo's canonical clone is gone.
func TestReopenRefusals(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	e.addRepo(t, "docs", "main")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "refused",
		Repos: []RepoArg{{"api", model.ModeRW}, {"docs", model.ModeRO}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.app.setStatus(ctx, task.Slug, model.StatusDone, false); err != nil {
		t.Fatal(err)
	}
	wt := e.app.Paths.WorktreePath(task.Slug, "api")
	if err := os.MkdirAll(filepath.Join(wt, "mine"), 0o755); err != nil {
		t.Fatal(err)
	}
	stays := func(what string) {
		t.Helper()
		got, err := e.app.Store.GetTask(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != model.StatusDone {
			t.Fatalf("%s: status %s", what, got.Status)
		}
		if !exists(filepath.Join(wt, "mine")) {
			t.Fatalf("%s: the directory at the worktree path was touched", what)
		}
	}
	err = e.app.setStatus(ctx, task.Slug, model.StatusActive, false)
	if err == nil || !strings.Contains(err.Error(), "repo api:") || !strings.Contains(err.Error(), "remove it first") ||
		!strings.Contains(err.Error(), "it stays done") {
		t.Fatalf("reopen over a plain directory: %v", err)
	}
	stays("plain directory")

	if err := os.Rename(e.canonical("docs"), e.canonical("docs")+".away"); err != nil {
		t.Fatal(err)
	}
	err = e.app.setStatus(ctx, task.Slug, model.StatusActive, false)
	if err == nil || !strings.Contains(err.Error(), "repo docs") || !strings.Contains(err.Error(), "it stays done") {
		t.Fatalf("reopen without the docs clone: %v", err)
	}
	stays("missing clone")
}
