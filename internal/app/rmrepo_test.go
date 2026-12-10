package app

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/tmux"
)

// removeOneRepo removes repo name from task ref as atl rm does
// (RemoveRepos), with RemoveOpts.Force force: the error is the call's,
// else the repo's own failure; the task is the one it returns.
func removeOneRepo(ctx context.Context, a *App, ref, name string, force bool) (*model.Task, error) {
	res, err := a.RemoveRepos(ctx, ref, []string{name}, RemoveOpts{Force: force})
	if err != nil {
		return nil, err
	}
	if len(res.Failed) > 0 {
		return nil, res.Failed[0]
	}
	return res.Task, nil
}

// taskRepoNames is the names of task id's repos, as stored.
func taskRepoNames(t *testing.T, e *taskEnv, id int64) []string {
	t.Helper()
	got, err := e.app.Store.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, r := range got.Repos {
		names = append(names, r.Name)
	}
	return names
}

// An ro repo leaves the task: its row, its lines in CLAUDE.md, its link in
// .atl-ro and the guard's protection go; nothing on disk of the repo
// changes. Adding it again works.
func TestRemoveRepoRO(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	e.addRepo(t, "docs", "main")
	e.addRepo(t, "lib", "main")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "Read docs", NoFetch: true,
		Repos: []RepoArg{{"api", model.ModeRW}, {"docs", model.ModeRO}, {"lib", model.ModeRO}}})
	if err != nil {
		t.Fatal(err)
	}
	dir := e.app.Paths.TaskDir(task.Slug)
	if err := e.app.syncROLinks(task); err != nil { // as an agy launch makes them
		t.Fatal(err)
	}
	target := filepath.Join(e.canonical("docs"), "README")
	if !guardBlocks(t, e, task.Slug, target) {
		t.Fatal("guard does not block docs before the removal")
	}
	e.app.Out.(*bytes.Buffer).Reset()
	got, err := removeOneRepo(ctx, e.app, task.Slug, "docs", false)
	if err != nil {
		t.Fatal(err)
	}
	if names := taskRepoNames(t, e, task.ID); !slices.Equal(names, []string{"api", "lib"}) || len(got.Repos) != 2 {
		t.Fatalf("repos %v, returned %+v", names, got.Repos)
	}
	if out := e.outString(); !strings.Contains(out, "removed docs (ro) from "+task.Slug+"\n") {
		t.Fatalf("output:\n%s", out)
	}
	md := readFile(t, filepath.Join(dir, "CLAUDE.md"))
	if strings.Contains(md, "(docs)") || !strings.Contains(md, "(lib)") {
		t.Fatalf("CLAUDE.md:\n%s", md)
	}
	if exists(filepath.Join(dir, roLinksDir, "docs")) || !exists(filepath.Join(dir, roLinksDir, "lib")) {
		t.Fatal("links to the ro repos not updated")
	}
	if guardBlocks(t, e, task.Slug, target) {
		t.Fatal("guard still blocks docs")
	}
	if !exists(target) {
		t.Fatal("the ro repo's clone was touched")
	}
	// The last ro repo goes: so does .atl-ro.
	if _, err := removeOneRepo(ctx, e.app, task.Slug, "lib", false); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(dir, roLinksDir)) {
		t.Fatal(".atl-ro left with no ro repo")
	}
	if _, err := addOneRepo(ctx, e.app, task.Slug, RepoArg{"docs", model.ModeRO}, true); err != nil {
		t.Fatalf("add again: %v", err)
	}
	if !strings.Contains(readFile(t, filepath.Join(dir, "CLAUDE.md")), "(docs)") {
		t.Fatal("CLAUDE.md lacks docs added again")
	}
}

// An rw repo: its teardown runs (only its own), its worktree goes and its
// branch (no commits of its own) is deleted; the other repos stay. Adding
// it again makes a new worktree on a new branch.
func TestRemoveRepoRW(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	e.addRepo(t, "web", "main")
	marker := filepath.Join(e.root, "marker")
	e.writeProject(t, "shop", `
teardown = 'echo "$ATL_REPO" >> "$MARKER"'
[[repos]]
name = "api"
[[repos]]
name = "web"
[env]
MARKER = "`+marker+`"
`)
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "Two", NoFetch: true, Project: "shop"})
	if err != nil {
		t.Fatal(err)
	}
	web, wt := e.canonical("web"), e.app.Paths.WorktreePath(task.Slug, "web")
	e.app.Out.(*bytes.Buffer).Reset()
	if _, err := removeOneRepo(ctx, e.app, task.Slug, "web", false); err != nil {
		t.Fatal(err)
	}
	if exists(wt) || worktreeCount(t, web) != 1 {
		t.Fatal("worktree not removed")
	}
	assertNoBranch(t, web, task.Branch)
	if !exists(e.app.Paths.WorktreePath(task.Slug, "api")) {
		t.Fatal("api's worktree removed")
	}
	if got := readFile(t, marker); got != "web\n" {
		t.Fatalf("teardown ran in %q", got)
	}
	if names := taskRepoNames(t, e, task.ID); !slices.Equal(names, []string{"api"}) {
		t.Fatalf("repos %v", names)
	}
	out := e.outString()
	if !strings.Contains(out, "deleted branch "+task.Branch+" in web\n") || !strings.Contains(out, "removed web (rw) from "+task.Slug+"\n") {
		t.Fatalf("output:\n%s", out)
	}
	if md := readFile(t, filepath.Join(e.app.Paths.TaskDir(task.Slug), "CLAUDE.md")); strings.Contains(md, "**web**") {
		t.Fatalf("CLAUDE.md still lists web:\n%s", md)
	}

	if _, err := addOneRepo(ctx, e.app, task.Slug, RepoArg{"web", model.ModeRW}, true); err != nil {
		t.Fatalf("add again: %v", err)
	}
	if b := git(t, wt, "symbolic-ref", "--short", "HEAD"); b != task.Branch {
		t.Fatalf("branch %s", b)
	}
	if md := readFile(t, filepath.Join(e.app.Paths.TaskDir(task.Slug), "CLAUDE.md")); !strings.Contains(md, "**web** — `"+wt+"` — **rw**") {
		t.Fatalf("CLAUDE.md lacks web added again:\n%s", md)
	}
}

// Uncommitted changes refuse the removal, changing nothing, until force,
// which discards them.
func TestRemoveRepoDirty(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	e.addRepo(t, "web", "main")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "Dirty", NoFetch: true,
		Repos: []RepoArg{{"api", model.ModeRW}, {"web", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	wt := e.app.Paths.WorktreePath(task.Slug, "web")
	if err := os.WriteFile(filepath.Join(wt, "wip"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = removeOneRepo(ctx, e.app, task.Slug, "web", false)
	if err == nil || !strings.Contains(err.Error(), "uncommitted changes in web") || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("dirty: err = %v", err)
	}
	res, err := e.app.RemoveRepos(ctx, task.Slug, []string{"web"}, RemoveOpts{})
	if err != nil || len(res.Removed) != 0 || len(res.Failed) != 1 || !strings.Contains(res.Failed[0].Error(), "uncommitted") {
		t.Fatalf("RemoveRepos dirty = %+v, %v", res, err)
	}
	if !exists(filepath.Join(wt, "wip")) || len(taskRepoNames(t, e, task.ID)) != 2 {
		t.Fatal("a refused removal changed things")
	}
	git(t, e.canonical("web"), "rev-parse", "--verify", "refs/heads/"+task.Branch)

	res, err = e.app.RemoveRepos(ctx, task.Slug, []string{"web"}, RemoveOpts{Force: true})
	if err != nil || len(res.Removed) != 1 || res.Removed[0] != (RepoArg{"web", model.ModeRW}) || len(res.Failed) != 0 {
		t.Fatalf("forced = %+v, %v", res, err)
	}
	if exists(wt) || !slices.Equal(taskRepoNames(t, e, task.ID), []string{"api"}) {
		t.Fatal("forced removal left the worktree or the row")
	}
	assertNoBranch(t, e.canonical("web"), task.Branch)
}

// Commits no other ref has (on the task branch, or on a detached HEAD) are
// never thrown away, force or not. Pushed, the repo goes and its local
// branch with it; origin's is kept (and atl add says so if asked again).
func TestRemoveRepoCommits(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	e.addRepo(t, "web", "main")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "Work", NoFetch: true,
		Repos: []RepoArg{{"api", model.ModeRW}, {"web", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	web, wt := e.canonical("web"), e.app.Paths.WorktreePath(task.Slug, "web")
	sha := e.commitIn(t, task.Slug, "web", "f")
	for _, force := range []bool{false, true} {
		_, err := removeOneRepo(ctx, e.app, task.Slug, "web", force)
		if err == nil || !strings.Contains(err.Error(), "branch "+task.Branch+" has 1 commit(s) that no other branch") ||
			strings.Contains(err.Error(), "uncommitted") {
			t.Fatalf("unpushed, force=%v: err = %v", force, err)
		}
		if !exists(wt) || len(taskRepoNames(t, e, task.ID)) != 2 {
			t.Fatalf("force=%v: a refused removal changed things", force)
		}
	}

	// A detached HEAD with a commit of its own.
	git(t, wt, "checkout", "-q", "--detach")
	e.commitIn(t, task.Slug, "web", "g")
	git(t, web, "branch", "keep", sha) // the task branch's commit is safe now
	for _, force := range []bool{false, true} {
		_, err := removeOneRepo(ctx, e.app, task.Slug, "web", force)
		if err == nil || !strings.Contains(err.Error(), "web: HEAD has 1 commit(s) not on any branch") {
			t.Fatalf("detached, force=%v: err = %v", force, err)
		}
		if !exists(wt) {
			t.Fatal("a refused removal removed the worktree")
		}
	}
	git(t, wt, "checkout", "-q", task.Branch)
	git(t, web, "branch", "-D", "keep")

	// Pushed: removed, the local branch deleted, origin's kept.
	git(t, wt, "push", "-q", e.origin("web"), task.Branch)
	git(t, web, "fetch", "-q", "origin")
	e.app.Out.(*bytes.Buffer).Reset()
	if _, err := removeOneRepo(ctx, e.app, task.Slug, "web", false); err != nil {
		t.Fatal(err)
	}
	assertNoBranch(t, web, task.Branch)
	git(t, web, "rev-parse", "--verify", "refs/remotes/origin/"+task.Branch)
	if out := e.outString(); !strings.Contains(out, "deleted branch "+task.Branch+" in web") ||
		!strings.Contains(out, "origin of web still has branch "+task.Branch) {
		t.Fatalf("output:\n%s", out)
	}
	if exists(wt) || !slices.Equal(taskRepoNames(t, e, task.ID), []string{"api"}) {
		t.Fatal("pushed repo not removed")
	}
}

// What the task refuses: a closed task, a repo it does not have, its last
// repo (a task keeps one), a repo given twice.
func TestRemoveRepoRefusals(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	e.addRepo(t, "docs", "main")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "Refuse", NoFetch: true,
		Repos: []RepoArg{{"api", model.ModeRW}, {"docs", model.ModeRO}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		names []string
		want  string
	}{
		{[]string{"nope"}, "task " + task.Slug + " has no repo nope"},
		{[]string{"api", "docs"}, "would have no repo left"},
		{[]string{"docs", "docs"}, "docs given twice"},
		{[]string{" "}, "empty repo name"},
	} {
		if _, err := e.app.RemoveRepos(ctx, task.Slug, tc.names, RemoveOpts{Force: true}); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("RemoveRepos %q: err = %v, want %q", tc.names, err, tc.want)
		}
	}
	if _, err := removeOneRepo(ctx, e.app, task.Slug, "nope", true); err == nil || !strings.Contains(err.Error(), "has no repo nope") {
		t.Errorf("unknown repo: %v", err)
	}
	if _, err := removeOneRepo(ctx, e.app, task.Slug, "docs", false); err != nil {
		t.Fatal(err)
	}
	if _, err := removeOneRepo(ctx, e.app, task.Slug, "api", true); err == nil || !strings.Contains(err.Error(), "would have no repo left") ||
		!exists(e.app.Paths.WorktreePath(task.Slug, "api")) {
		t.Fatalf("last repo: %v", err)
	}

	if _, err := addOneRepo(ctx, e.app, task.Slug, RepoArg{"docs", model.ModeRO}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := e.app.Done(ctx, task.Slug, false); err != nil {
		t.Fatal(err)
	}
	for _, f := range []func() error{
		func() error { _, err := removeOneRepo(ctx, e.app, task.Slug, "docs", false); return err },
		func() error { _, err := e.app.RemoveRepos(ctx, task.Slug, []string{"docs"}, RemoveOpts{}); return err },
	} {
		if err := f(); err == nil || !strings.Contains(err.Error(), "repos can only be removed from open tasks") {
			t.Errorf("closed task: %v", err)
		}
	}
	if names := taskRepoNames(t, e, task.ID); len(names) != 2 {
		t.Fatalf("closed task's repos changed: %v", names)
	}
}

// An atl rm killed part way leaves the row, so running it again finishes:
// a worktree already removed is only pruned, a branch already deleted
// skipped. If the row cannot be deleted, CLAUDE.md lists the repo again.
func TestRemoveRepoRecovers(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	e.addRepo(t, "web", "main")
	e.addRepo(t, "lib", "main")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "Half", NoFetch: true,
		Repos: []RepoArg{{"api", model.ModeRW}, {"web", model.ModeRW}, {"lib", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	md := func() string { return readFile(t, filepath.Join(e.app.Paths.TaskDir(task.Slug), "CLAUDE.md")) }

	// Killed after the worktree went (the branch and row stay).
	web, wt := e.canonical("web"), e.app.Paths.WorktreePath(task.Slug, "web")
	if err := os.RemoveAll(wt); err != nil {
		t.Fatal(err)
	}
	if _, err := removeOneRepo(ctx, e.app, task.Slug, "web", false); err != nil {
		t.Fatal(err)
	}
	assertNoBranch(t, web, task.Branch)
	if worktreeCount(t, web) != 1 || strings.Contains(md(), "**web**") {
		t.Fatal("half-done removal not finished")
	}

	// Killed after the branch went too: only the row is left.
	lib, lwt := e.canonical("lib"), e.app.Paths.WorktreePath(task.Slug, "lib")
	git(t, lib, "worktree", "remove", "-f", "-f", lwt) // it is locked
	git(t, lib, "branch", "-D", task.Branch)

	// The row cannot be deleted: CLAUDE.md lists lib again.
	db, err := sql.Open("sqlite", e.app.Paths.DB)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TRIGGER keep_lib BEFORE DELETE ON task_repos WHEN OLD.name = 'lib'
		BEGIN SELECT RAISE(ABORT, 'delete refused by test'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := removeOneRepo(ctx, e.app, task.Slug, "lib", false); err == nil || !strings.Contains(err.Error(), "refused by test") {
		t.Fatalf("delete failure: err = %v", err)
	}
	if !strings.Contains(md(), "**lib**") || len(taskRepoNames(t, e, task.ID)) != 2 {
		t.Fatal("a failed delete left CLAUDE.md without lib, or the row gone")
	}
	if _, err := db.Exec(`DROP TRIGGER keep_lib`); err != nil {
		t.Fatal(err)
	}
	if _, err := removeOneRepo(ctx, e.app, task.Slug, "lib", false); err != nil {
		t.Fatal(err)
	}
	if names := taskRepoNames(t, e, task.ID); !slices.Equal(names, []string{"api"}) || strings.Contains(md(), "**lib**") {
		t.Fatalf("repos %v", names)
	}
	// Both can be added again.
	for _, r := range []string{"web", "lib"} {
		if _, err := addOneRepo(ctx, e.app, task.Slug, RepoArg{r, model.ModeRW}, true); err != nil {
			t.Fatalf("add %s again: %v", r, err)
		}
	}
}

// With the sandbox on, a repo is never removed under live sessions: they
// would go on seeing it (their container keeps its mounts).
// removeRepoLocked refuses before anything changes (RemoveRepos restarts
// them first; this pins the guard should that ever fail); without live
// sessions it removes.
func TestRemoveRepoLockedRefusesUnderLiveSessions(t *testing.T) {
	e := newEnv(t) // skipped without tmux
	ctx := context.Background()
	p := e.app.Paths
	gitInit(t, p.RepoPath("api"))
	gitInit(t, p.RepoPath("docs"))
	gitInit(t, p.RepoPath("lib"))
	task := e.task(t, "boxed", model.StatusActive, true, model.TaskRepo{Name: "api", Mode: model.ModeRO},
		model.TaskRepo{Name: "docs", Mode: model.ModeRO}, model.TaskRepo{Name: "lib", Mode: model.ModeRO})
	fd := &fakeDocker{label: "spec", agent: e.app.sandboxID(task)}
	e.app.Sandbox = &sandbox.Config{Image: "task-image"}
	e.app.Docker = fd.run
	rmLocked := func(name string) (err error) {
		t.Helper()
		withTaskLocks(t, e.app, task.ID, func() { _, err = e.app.removeRepoLocked(ctx, task.ID, name, false) })
		return err
	}

	if err := rmLocked("lib"); err != nil {
		t.Fatalf("no live session: %v", err)
	}
	s := &model.Session{TaskID: task.ID, State: model.StateIdle}
	if err := e.app.Store.CreateSession(ctx, s); err != nil {
		t.Fatal(err)
	}
	if _, err := e.app.Tmux.NewWindow(ctx, tmux.WindowSpec{Session: tmux.SessionName(task.Slug), Name: "claude-x",
		Dir: e.app.Paths.TaskDir(task.Slug), Argv: []string{"sleep", "300"}, Tag: windowTagOf(t, e.app, s.ID)}); err != nil {
		t.Fatal(err)
	}
	if err := rmLocked("docs"); !errors.Is(err, errRestartNeeded) || !strings.Contains(err.Error(), "repo docs") {
		t.Fatalf("live session: %v", err)
	}
	if got, _ := e.app.Store.GetTask(ctx, task.ID); len(got.Repos) != 2 {
		t.Fatalf("a refused removal changed the task: %+v", got.Repos)
	}
}

// RemoveRepos closes the task's live sessions around the removal and
// resumes the same conversations, which no longer get the repo; while
// Claude works it refuses (BusyError), unless forced.
func TestRemoveReposRestartsSessions(t *testing.T) {
	e := newEnv(t) // skipped without tmux
	ctx := context.Background()
	p := e.app.Paths
	gitInit(t, p.RepoPath("docs"))
	gitInit(t, p.RepoPath("lib"))
	e.task(t, "plain", model.StatusActive, true, model.TaskRepo{Name: "docs", Mode: model.ModeRO},
		model.TaskRepo{Name: "lib", Mode: model.ModeRO})
	s, err := e.app.NewSession(ctx, "plain", "")
	if err != nil {
		t.Fatal(err)
	}
	e.argv(t, s.ID)
	s = e.session(t, s.ID)
	s.ClaudeSessionID = "cid-1"
	if err := e.app.Store.UpdateSession(ctx, s); err != nil {
		t.Fatal(err)
	}
	if err := e.app.Store.SetSessionState(ctx, s.ID, model.StateRunning, e.app.now()); err != nil {
		t.Fatal(err)
	}
	_, err = e.app.RemoveRepos(ctx, "plain", []string{"docs"}, RemoveOpts{})
	var busy *BusyError
	if !errors.As(err, &busy) || !strings.Contains(err.Error(), "to remove the repo") {
		t.Fatalf("while Claude works: %v", err)
	}
	if running, err := e.app.RemoveCheck(ctx, "plain", []string{"docs"}); err != nil || len(running) != 1 {
		t.Fatalf("RemoveCheck: %q, %v", running, err)
	}
	if got := s2task(t, e, "plain"); len(got.Repos) != 2 {
		t.Fatalf("a refused RemoveRepos changed the task: %+v", got.Repos)
	}
	if err := e.app.Store.SetSessionState(ctx, s.ID, model.StateIdle, e.app.now()); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(e.out, fmt.Sprintf("argv-%d", s.ID)))
	res, err := e.app.RemoveRepos(ctx, "plain", []string{"docs"}, RemoveOpts{})
	if err != nil || len(res.Removed) != 1 || res.Restarted != 1 {
		t.Fatalf("idle = %+v, %v", res, err)
	}
	if argv := e.argv(t, s.ID); !slices.Equal(argv, []string{"--resume=cid-1", "--add-dir=" + p.RepoPath("lib")}) {
		t.Fatalf("resumed argv %q", argv)
	}
}
