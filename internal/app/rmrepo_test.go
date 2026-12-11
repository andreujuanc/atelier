package app

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/andreujuanc/atelier/internal/model"
)

// removeRepos removes repos names from task ref as atl repo rm --yes does:
// plan (PlanRemove), then remove (RemoveRepos, with RemoveOpts.Force
// force).
func removeRepos(ctx context.Context, a *App, ref string, names []string, force bool) (*RemoveResult, error) {
	p, err := a.PlanRemove(ctx, ref, names, 0)
	if err != nil {
		return nil, err
	}
	return a.RemoveRepos(ctx, p, RemoveOpts{Force: force})
}

// removeOneRepo is removeRepos of name alone; the task is the one it
// returns.
func removeOneRepo(ctx context.Context, a *App, ref, name string, force bool) (*model.Task, error) {
	res, err := removeRepos(ctx, a, ref, []string{name}, force)
	if err != nil {
		return nil, err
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

// An rw repo: its worktree goes and its branch (no commits of its own) is
// deleted; the other repos stay. Adding it again makes a new worktree on a
// new branch.
func TestRemoveRepoRW(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	e.addRepo(t, "web", "main")
	e.writeProject(t, "shop", "[[repos]]\nname = \"api\"\n[[repos]]\nname = \"web\"\n")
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
	if names := taskRepoNames(t, e, task.ID); !slices.Equal(names, []string{"api"}) {
		t.Fatalf("repos %v", names)
	}
	out := e.outString()
	if !strings.Contains(out, "removed web (rw) from "+task.Slug+"\n") {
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

// A removal's plan counts, per rw repo it removes, what deleting its
// worktree and branch loses, and asks first only then. Work lost needs
// force, which deletes only what the plan showed: more removes no repo.
// Forced, the worktree and the branch go, unpushed commits and all;
// origin's branch is kept, which the output says.
func TestRemoveRepoLosses(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	e.addRepo(t, "web", "main")
	e.addRepo(t, "docs", "main")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "Work", NoFetch: true,
		Repos: []RepoArg{{"api", model.ModeRW}, {"web", model.ModeRW}, {"docs", model.ModeRO}}})
	if err != nil {
		t.Fatal(err)
	}
	if p, err := e.app.PlanRemove(ctx, task.Slug, []string{"docs"}, 0); err != nil || p.Confirm() || p.Repos != nil {
		t.Fatalf("ro alone: %+v, %v", p, err)
	}
	web, wt := e.canonical("web"), e.app.Paths.WorktreePath(task.Slug, "web")
	e.commitIn(t, task.Slug, "web", "pushed")
	git(t, wt, "push", "-q", "origin", task.Branch)
	e.commitIn(t, task.Slug, "web", "local")
	if err := os.WriteFile(filepath.Join(wt, "wip"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	p, err := e.app.PlanRemove(ctx, task.Slug, []string{"web", "docs"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if want := []RepoLoss{{Repo: "web", Uncommitted: 1, Unpushed: 1}}; !reflect.DeepEqual(p.Repos, want) ||
		!p.Confirm() || !p.NeedsForce() || p.Question() != `Remove web, docs from "Work"?` {
		t.Fatalf("plan %+v: confirm %v, force %v, %q", p.Repos, p.Confirm(), p.NeedsForce(), p.Question())
	}
	if l, r := p.Lines(), p.RepoLines(); !slices.Equal(l, []string{"delete the worktree and branch atl/work of web"}) ||
		!slices.Equal(r, []string{"web  1 uncommitted file · 1 unpushed commit"}) {
		t.Fatalf("lines %q, repo lines %q", l, r)
	}
	refused := func(err error, want string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), want+"; nothing was removed") {
			t.Fatalf("err = %v, want %q", err, want)
		}
		if len(taskRepoNames(t, e, task.ID)) != 3 || !exists(filepath.Join(wt, "wip")) {
			t.Fatal("a refused removal changed things")
		}
		git(t, web, "rev-parse", "--verify", "refs/heads/"+task.Branch)
	}
	_, err = e.app.RemoveRepos(ctx, p, RemoveOpts{})
	refused(err, "task work: web: 1 uncommitted file · 1 unpushed commit")
	if err := os.WriteFile(filepath.Join(wt, "late"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = e.app.RemoveRepos(ctx, p, RemoveOpts{Force: true})
	refused(err, "web: 2 uncommitted files · 1 unpushed commit (confirmed: 1 uncommitted file · 1 unpushed commit)")

	if err := os.Remove(filepath.Join(wt, "late")); err != nil {
		t.Fatal(err)
	}
	e.app.Out.(*bytes.Buffer).Reset()
	res, err := e.app.RemoveRepos(ctx, p, RemoveOpts{Force: true})
	if err != nil || !slices.Equal(res.Removed, []RepoArg{{"web", model.ModeRW}, {"docs", model.ModeRO}}) {
		t.Fatalf("forced: %+v, %v", res, err)
	}
	if exists(wt) || !slices.Equal(taskRepoNames(t, e, task.ID), []string{"api"}) {
		t.Fatal("forced removal left the worktree or the rows")
	}
	assertNoBranch(t, web, task.Branch)
	if out := e.outString(); !strings.Contains(out, "origin of web still has branch "+task.Branch) {
		t.Fatalf("output:\n%s", out)
	}
}

// What the task refuses: a closed task (also one closed since the plan), a
// repo it does not have, its last repo (a task keeps one, unless one is
// added first), a repo given
// twice.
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
		if _, err := e.app.PlanRemove(ctx, task.Slug, tc.names, 0); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("PlanRemove %q: err = %v, want %q", tc.names, err, tc.want)
		}
	}
	// Repos the caller adds first count as repos left.
	if p, err := e.app.PlanRemove(ctx, task.Slug, []string{"api", "docs"}, 1); err != nil || len(p.Removing) != 2 {
		t.Errorf("all repos, one added first: %v", err)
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
	p, err := e.app.PlanRemove(ctx, task.Slug, []string{"docs"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.app.setStatus(ctx, task.Slug, model.StatusDone, false); err != nil {
		t.Fatal(err)
	}
	for _, f := range []func() error{
		func() error { _, err := e.app.PlanRemove(ctx, task.Slug, []string{"docs"}, 0); return err },
		func() error { _, err := e.app.RemoveRepos(ctx, p, RemoveOpts{}); return err },
	} {
		if err := f(); err == nil || !strings.Contains(err.Error(), "repos can only be removed from open tasks") {
			t.Errorf("closed task: %v", err)
		}
	}
	if names := taskRepoNames(t, e, task.ID); len(names) != 2 {
		t.Fatalf("closed task's repos changed: %v", names)
	}
}

// A worktree left without its .git cannot be checked: the refusal names it
// and says how to go on. Emptied (as a deletion killed after its .git went
// leaves it), it is gone: the plan shows no loss and leaves it; the removal
// removes the repo and the directory, prunes its registration and deletes
// its branch.
func TestRemoveRepoLeftover(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	e.addRepo(t, "web", "main")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "Left", NoFetch: true,
		Repos: []RepoArg{{"api", model.ModeRW}, {"web", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	wt := e.app.Paths.WorktreePath(task.Slug, "web")
	if err := os.Remove(filepath.Join(wt, ".git")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.app.PlanRemove(ctx, task.Slug, []string{"web"}, 0); err == nil ||
		!strings.Contains(err.Error(), "its worktree "+wt+" cannot be checked") || !strings.HasSuffix(err.Error(), "delete it, then try again") {
		t.Fatalf("leftover: %v", err)
	}
	entries, err := os.ReadDir(wt)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range entries {
		if err := os.RemoveAll(filepath.Join(wt, d.Name())); err != nil {
			t.Fatal(err)
		}
	}
	// The plan (here not carried out) counts it as gone and changes nothing.
	if p, err := e.app.PlanRemove(ctx, task.Slug, []string{"web"}, 0); err != nil || p.NeedsForce() {
		t.Fatalf("plan with an empty leftover: %+v, %v", p, err)
	}
	if !exists(wt) {
		t.Fatal("empty leftover removed by the plan")
	}
	if _, err := removeOneRepo(ctx, e.app, task.Slug, "web", false); err != nil {
		t.Fatal(err)
	}
	if exists(wt) {
		t.Fatal("empty leftover kept")
	}
	web := e.canonical("web")
	assertNoBranch(t, web, task.Branch)
	if out := git(t, web, "worktree", "list", "--porcelain"); strings.Contains(out, wt) {
		t.Fatalf("registration left:\n%s", out)
	}
}

// An empty leftover whose registration git lost (pruned while unlocked) is
// gone too: the plan shows no loss, and the removal removes the directory
// and deletes the branch.
func TestRemoveRepoUnregisteredLeftover(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	e.addRepo(t, "web", "main")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "Left", NoFetch: true,
		Repos: []RepoArg{{"api", model.ModeRW}, {"web", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	wt := e.app.Paths.WorktreePath(task.Slug, "web")
	entries, err := os.ReadDir(wt)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range entries {
		if err := os.RemoveAll(filepath.Join(wt, d.Name())); err != nil {
			t.Fatal(err)
		}
	}
	web := e.canonical("web")
	git(t, web, "worktree", "unlock", wt)
	git(t, web, "worktree", "prune")
	if p, err := e.app.PlanRemove(ctx, task.Slug, []string{"web"}, 0); err != nil || p.NeedsForce() {
		t.Fatalf("plan: %+v, %v", p, err)
	}
	if _, err := removeOneRepo(ctx, e.app, task.Slug, "web", false); err != nil {
		t.Fatal(err)
	}
	if exists(wt) {
		t.Fatal("empty leftover kept")
	}
	assertNoBranch(t, web, task.Branch)
}

// A checked-out submodule whose git dir is gone (as after atl repair) is a
// loss, not an error: the plan shows it, the removal is refused without
// force and goes with it.
func TestRemoveRepoBrokenSubmodule(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	e.addRepo(t, "web", "main")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "Sub", NoFetch: true,
		Repos: []RepoArg{{"api", model.ModeRW}, {"web", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	wt := e.app.Paths.WorktreePath(task.Slug, "web")
	git(t, wt, "-c", "protocol.file.allow=always", "submodule", "add", "-q", e.origin("api"), "sub")
	git(t, wt, "commit", "-q", "-m", "sub")
	git(t, wt, "push", "-q", "origin", task.Branch)
	sub := filepath.Join(wt, "sub")
	if err := os.RemoveAll(git(t, sub, "rev-parse", "--absolute-git-dir")); err != nil {
		t.Fatal(err)
	}
	p, err := e.app.PlanRemove(ctx, task.Slug, []string{"web"}, 0)
	if err != nil || !p.NeedsForce() || p.Repos[0].Unpushed != 1 {
		t.Fatalf("plan: %+v, %v", p, err)
	}
	if _, err := e.app.RemoveRepos(ctx, p, RemoveOpts{}); err == nil || !strings.Contains(err.Error(), "nothing was removed") {
		t.Fatalf("unforced: %v", err)
	}
	if _, err := e.app.RemoveRepos(ctx, p, RemoveOpts{Force: true}); err != nil {
		t.Fatal(err)
	}
	if exists(wt) || !slices.Equal(taskRepoNames(t, e, task.ID), []string{"api"}) {
		t.Fatal("forced removal left the worktree or the row")
	}
}

// An atl repo rm killed part way leaves the row, so running it again finishes:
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
	plan, err := e.app.PlanRemove(ctx, "plain", []string{"docs"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.app.RemoveRepos(ctx, plan, RemoveOpts{})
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
	res, err := e.app.RemoveRepos(ctx, plan, RemoveOpts{})
	if err != nil || len(res.Removed) != 1 || res.Restarted != 1 {
		t.Fatalf("idle = %+v, %v", res, err)
	}
	if argv := e.argv(t, s.ID); !slices.Equal(argv, []string{"--resume=cid-1", "--add-dir=" + p.RepoPath("lib")}) {
		t.Fatalf("resumed argv %q", argv)
	}
}
