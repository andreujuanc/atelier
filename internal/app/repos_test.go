package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/andreujuanc/atelier/internal/hook"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/store"
	"github.com/andreujuanc/atelier/internal/tmux"
)

// addOneRepo adds r to task ref as atl add does (AddRepos), with
// AddOpts.NoFetch noFetch: the error is the call's, else the repo's own
// failure; the task is the one it returns.
func addOneRepo(ctx context.Context, a *App, ref string, r RepoArg, noFetch bool) (*model.Task, error) {
	res, err := a.AddRepos(ctx, ref, []RepoArg{r}, AddOpts{NoFetch: noFetch})
	if err != nil {
		return nil, err
	}
	if len(res.Failed) > 0 {
		return nil, res.Failed[0]
	}
	return res.Task, nil
}

// withTaskLocks runs f under task id's lock and launch lock, as AddRepos
// and RemoveRepos run addRepoLocked and removeRepoLocked.
func withTaskLocks(t *testing.T, a *App, id int64, f func()) {
	t.Helper()
	ctx := context.Background()
	unlock, err := a.lockTask(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	unlockLaunches, err := a.lockLaunches(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	defer unlockLaunches()
	f()
}

func TestAvailableRepos(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()

	// Missing Repos dir: empty, no error.
	got, err := e.app.AvailableRepos(ctx)
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("missing dir: %v, %v", got, err)
	}

	e.addRepo(t, "zeta", "main")
	e.addRepo(t, "api", "main")
	repos := e.app.Paths.Repos
	// A plain dir, a file, a dir nested inside... and a symlink to a repo
	// living outside $ATL_REPOS, plus a dangling symlink.
	if err := os.MkdirAll(filepath.Join(repos, "plain", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repos, "file"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(e.root, "elsewhere", "linked")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, outside, "init", "-q", "-b", "main")
	if err := os.Symlink(outside, filepath.Join(repos, "linked")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(e.root, "nowhere"), filepath.Join(repos, "dangling")); err != nil {
		t.Fatal(err)
	}
	// A reserved name is never offered even if it is a repo.
	reserved := filepath.Join(repos, ".claude")
	if err := os.MkdirAll(reserved, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, reserved, "init", "-q")

	got, err = e.app.AvailableRepos(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"api", "linked", "zeta"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// guardBlocks runs the PreToolUse hook for a Write to path from the task dir.
func guardBlocks(t *testing.T, e *taskEnv, slug, path string) bool {
	t.Helper()
	in := hook.Input{SessionID: "s", Cwd: e.app.Paths.TaskDir(slug), ToolName: "Write",
		ToolInput: json.RawMessage(`{"file_path":` + strconvQuote(path) + `}`)}
	env := func(k string) string {
		if k == "ATL_TASK" {
			return slug
		}
		return ""
	}
	exit, _, err := hook.Handle(context.Background(), hook.EventPreToolUse, in, env, e.app.Store, e.app.Paths, time.Now())
	if err != nil {
		t.Fatalf("guard: %v", err)
	}
	return exit == 2
}

func strconvQuote(s string) string { b, _ := json.Marshal(s); return string(b) }

func TestAddRepoRW(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	e.addRepo(t, "lib", "trunk")
	e.writeProject(t, "shop", `
setup = 'echo "$ATL_REPO" >> "$MARKER"'
[[repos]]
name = "api"
[env]
MARKER = "`+filepath.Join(e.root, "marker")+`"
`)
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "Add things", Project: "shop"})
	if err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(e.root, "marker")); got != "api\n" {
		t.Fatalf("marker after new: %q", got)
	}

	// --no-fetch: branches from the last fetched origin/trunk, not the new tip.
	old := git(t, e.canonical("lib"), "rev-parse", "refs/remotes/origin/trunk")
	tip := e.pushOrigin(t, "lib", "newer")
	e.app.Out.(interface{ Reset() }).Reset()
	got, err := addOneRepo(ctx, e.app, task.Slug, RepoArg{Name: "lib", Mode: model.ModeRW}, true)
	if err != nil {
		t.Fatal(err)
	}
	wt := e.app.Paths.WorktreePath(task.Slug, "lib")
	if h := git(t, wt, "rev-parse", "HEAD"); h != old || h == tip {
		t.Fatalf("no-fetch HEAD %s, want %s", h, old)
	}
	if b := git(t, wt, "symbolic-ref", "--short", "HEAD"); b != task.Branch {
		t.Fatalf("branch %s", b)
	}
	want := []model.TaskRepo{task.Repos[0], {Name: "lib", Mode: model.ModeRW, BaseBranch: "trunk", BaseCommit: old}}
	if !reflect.DeepEqual(got.Repos, want) {
		t.Fatalf("returned repos %+v", got.Repos)
	}
	stored, _ := e.app.Store.GetTask(ctx, task.ID)
	if !reflect.DeepEqual(stored.Repos, want) {
		t.Fatalf("stored repos %+v", stored.Repos)
	}
	md := readFile(t, filepath.Join(e.app.Paths.TaskDir(task.Slug), "CLAUDE.md"))
	if !strings.Contains(md, "**lib** — `"+wt+"` — **rw**") {
		t.Fatalf("CLAUDE.md lacks lib:\n%s", md)
	}
	// setup ran only for the new repo
	if got := readFile(t, filepath.Join(e.root, "marker")); got != "api\nlib\n" {
		t.Fatalf("marker after add: %q", got)
	}
	out := e.outString()
	if strings.Contains(out, "fetching") || !strings.Contains(out, "added lib (rw) to "+task.Slug+": worktree at "+wt) {
		t.Fatalf("output:\n%s", out)
	}

	// With fetch: a second task gets origin's new tip.
	t2, err := e.app.NewTask(ctx, NewTaskOpts{Title: "Second", Repos: []RepoArg{{"api", model.ModeRO}}})
	if err != nil {
		t.Fatal(err)
	}
	e.app.Out.(interface{ Reset() }).Reset()
	if _, err := addOneRepo(ctx, e.app, t2.Slug, RepoArg{Name: "lib"}, false); err != nil {
		t.Fatal(err)
	}
	if h := git(t, e.app.Paths.WorktreePath(t2.Slug, "lib"), "rev-parse", "HEAD"); h != tip {
		t.Fatalf("fetched HEAD %s, want %s", h, tip)
	}
	if !strings.Contains(e.outString(), "fetching lib") {
		t.Fatalf("no fetch progress:\n%s", e.outString())
	}
}

func TestAddRepoRO(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	e.addRepo(t, "docs", "main")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "Read docs", NoFetch: true, Repos: []RepoArg{{"api", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(e.canonical("docs"), "README")
	if guardBlocks(t, e, task.Slug, target) {
		t.Fatal("guard blocks before docs is added")
	}
	before := worktreeCount(t, e.canonical("docs"))
	got, err := addOneRepo(ctx, e.app, task.Slug, RepoArg{Name: "docs", Mode: model.ModeRO}, false)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(got.Repos); n != 2 || got.Repos[1] != (model.TaskRepo{Name: "docs", Mode: model.ModeRO}) {
		t.Fatalf("repos %+v", got.Repos)
	}
	if exists(e.app.Paths.WorktreePath(task.Slug, "docs")) || worktreeCount(t, e.canonical("docs")) != before {
		t.Fatal("ro repo got a worktree")
	}
	if out, err := exec.Command("git", "-C", e.canonical("docs"), "rev-parse", "--verify", "-q", "refs/heads/"+task.Branch).CombinedOutput(); err == nil {
		t.Fatalf("ro repo got a branch: %s", out)
	}
	md := readFile(t, filepath.Join(e.app.Paths.TaskDir(task.Slug), "CLAUDE.md"))
	if !strings.Contains(md, "## READ-ONLY repositories") || !strings.Contains(md, "`"+e.canonical("docs")+"` (docs)") {
		t.Fatalf("CLAUDE.md lacks read-only docs:\n%s", md)
	}
	if strings.Contains(e.outString(), "fetching docs") ||
		!strings.Contains(e.outString(), "added docs (ro) to "+task.Slug) {
		t.Fatalf("output:\n%s", e.outString())
	}
	// The guard reads the DB live: writes into docs are blocked right away.
	if !guardBlocks(t, e, task.Slug, target) {
		t.Fatal("guard does not block writes into the newly added ro repo")
	}
	if guardBlocks(t, e, task.Slug, filepath.Join(e.app.Paths.WorktreePath(task.Slug, "api"), "x")) {
		t.Fatal("guard blocks the rw worktree")
	}
}

func TestAddRepoUpgradeROToRW(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	e.addRepo(t, "docs", "main")
	e.addRepo(t, "lib", "main")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "Upgrade", NoFetch: true, Repos: []RepoArg{
		{"api", model.ModeRW}, {"docs", model.ModeRO}, {"lib", model.ModeRO}}})
	if err != nil {
		t.Fatal(err)
	}
	e.app.Out.(interface{ Reset() }).Reset()
	got, err := addOneRepo(ctx, e.app, task.Slug, RepoArg{"docs", model.ModeRW}, true)
	if err != nil {
		t.Fatal(err)
	}
	wt := e.app.Paths.WorktreePath(task.Slug, "docs")
	if b := git(t, wt, "symbolic-ref", "--short", "HEAD"); b != task.Branch {
		t.Fatalf("branch %s", b)
	}
	head := git(t, e.canonical("docs"), "rev-parse", "refs/remotes/origin/main")
	// Same position; the other repos are untouched.
	want := []model.TaskRepo{task.Repos[0], {Name: "docs", Mode: model.ModeRW, BaseBranch: "main", BaseCommit: head}, task.Repos[2]}
	if !reflect.DeepEqual(got.Repos, want) {
		t.Fatalf("returned repos %+v\nwant %+v", got.Repos, want)
	}
	if stored, _ := e.app.Store.GetTask(ctx, task.ID); !reflect.DeepEqual(stored.Repos, want) {
		t.Fatalf("stored repos %+v", stored.Repos)
	}
	md := readFile(t, filepath.Join(e.app.Paths.TaskDir(task.Slug), "CLAUDE.md"))
	if !strings.Contains(md, "**docs** — `"+wt+"` — **rw**") || strings.Contains(md, "`"+e.canonical("docs")+"` (docs)") {
		t.Fatalf("CLAUDE.md:\n%s", md)
	}
	if !strings.Contains(e.outString(), "upgraded docs to rw in "+task.Slug+": worktree at "+wt) {
		t.Fatalf("output:\n%s", e.outString())
	}
	// Sessions launched while docs was ro still see its clone: still blocked.
	if !guardBlocks(t, e, task.Slug, filepath.Join(e.canonical("docs"), "README")) {
		t.Fatal("guard allows writes into the upgraded repo's clone")
	}
	if guardBlocks(t, e, task.Slug, filepath.Join(wt, "README")) {
		t.Fatal("guard blocks the new worktree")
	}

	// Only ro → rw: rw → ro, rw → rw and ro → ro are refused.
	for _, r := range []RepoArg{{"docs", model.ModeRO}, {"docs", model.ModeRW}, {"lib", model.ModeRO}} {
		if _, err := addOneRepo(ctx, e.app, task.Slug, r, true); err == nil || !strings.Contains(err.Error(), "already has repo "+r.Name) {
			t.Errorf("%s:%s: err = %v", r.Name, r.Mode, err)
		}
	}
}

func TestAddRepoRefusals(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	e.addRepo(t, "web", "main")
	if err := os.MkdirAll(filepath.Join(e.app.Paths.Repos, "plain"), 0o755); err != nil {
		t.Fatal(err)
	}
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "Busy", NoFetch: true, Repos: []RepoArg{{"api", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	closed, err := e.app.NewTask(ctx, NewTaskOpts{Title: "Closed", NoFetch: true, Repos: []RepoArg{{"api", model.ModeRO}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.app.Done(ctx, closed.Slug, false); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, ref string
		r         RepoArg
		want      string
	}{
		{"duplicate rw", task.Slug, RepoArg{"api", model.ModeRW}, "already has repo api"},
		{"duplicate other mode", task.Slug, RepoArg{"api", model.ModeRO}, "already has repo api"},
		{"closed", closed.Slug, RepoArg{"web", model.ModeRO}, "is done"},
		{"unknown task", "nope", RepoArg{"web", model.ModeRO}, "not found"},
		{"missing", task.Slug, RepoArg{"nope", model.ModeRW}, "does not exist"},
		{"plain dir", task.Slug, RepoArg{"plain", model.ModeRO}, "not a git repository"},
		{"path", task.Slug, RepoArg{"../web", model.ModeRW}, "invalid repo name"},
		{"dotdot", task.Slug, RepoArg{"..", model.ModeRO}, "invalid repo name"},
		{"empty", task.Slug, RepoArg{" ", model.ModeRO}, "invalid repo name"},
		{"reserved", task.Slug, RepoArg{".Claude", model.ModeRO}, "reserved"},
		{"reserved md", task.Slug, RepoArg{"claude.md", model.ModeRW}, "reserved"},
		{"bad mode", task.Slug, RepoArg{"web", "rx"}, "invalid mode"},
	}
	for _, c := range cases {
		if _, err := addOneRepo(ctx, e.app, c.ref, c.r, true); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
	got, _ := e.app.Store.GetTask(ctx, task.ID)
	if len(got.Repos) != 1 {
		t.Fatalf("repos after refusals: %+v", got.Repos)
	}
	if n := worktreeCount(t, e.canonical("web")); n != 1 {
		t.Fatalf("web has %d worktrees", n)
	}
}

// A repo added rw whose origin already has atl/<slug> (or a branch below
// it), say another workspace's task of the same slug, is refused: atl never
// takes over a branch it did not create (atl show would call the task's
// branch pushed, atl pr open a PR for that branch, push --force replace it).
// Nothing is created.
func TestAddRepoRefusesBranchOnOrigin(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	e.addRepo(t, "web", "main")
	e.addRepo(t, "lib", "main")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "Clash", NoFetch: true, Repos: []RepoArg{{"api", model.ModeRW}, {"lib", model.ModeRO}}})
	if err != nil {
		t.Fatal(err)
	}
	e.pushBranch(t, "web", "main", task.Branch, "theirs")
	e.pushBranch(t, "lib", "main", task.Branch+"/sub", "theirs")
	for _, c := range []struct {
		repo string
		add  func() error
	}{
		{"web", func() error {
			_, err := addOneRepo(ctx, e.app, task.Slug, RepoArg{"web", model.ModeRW}, false)
			return err
		}},
		{"lib", func() error { // an upgrade from ro
			res, err := e.app.AddRepos(ctx, task.Slug, []RepoArg{{"lib", model.ModeRW}}, AddOpts{})
			if err == nil {
				err = errors.Join(res.Failed...)
			}
			return err
		}},
	} {
		err := c.add()
		if err == nil || !strings.Contains(err.Error(), task.Branch) {
			t.Errorf("%s: err = %v, want a refusal naming %s", c.repo, err, task.Branch)
		}
		if exists(e.app.Paths.WorktreePath(task.Slug, c.repo)) || worktreeCount(t, e.canonical(c.repo)) != 1 {
			t.Errorf("%s: worktree created", c.repo)
		}
		noBranch(t, e.canonical(c.repo), task.Branch)
	}
	got, _ := e.app.Store.GetTask(ctx, task.ID)
	if len(got.Repos) != 2 || got.Repos[1].Mode != model.ModeRO {
		t.Fatalf("repos after the refusals: %+v", got.Repos)
	}
}

func noBranch(t *testing.T, repo, branch string) {
	t.Helper()
	if out, err := exec.Command("git", "-C", repo, "rev-parse", "--verify", "-q", "refs/heads/"+branch).CombinedOutput(); err == nil {
		t.Fatalf("branch %s left in %s: %s", branch, repo, out)
	}
}

func TestAddRepoRollback(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	e.addRepo(t, "web", "main")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "Roll", NoFetch: true, Repos: []RepoArg{{"api", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	web := e.canonical("web")
	wt := e.app.Paths.WorktreePath(task.Slug, "web")
	check := func(what string) {
		t.Helper()
		if exists(wt) || worktreeCount(t, web) != 1 {
			t.Fatalf("%s: worktree left behind", what)
		}
		if g, _ := e.app.Store.GetTask(ctx, task.ID); len(g.Repos) != 1 {
			t.Fatalf("%s: repo stored: %+v", what, g.Repos)
		}
	}

	// A failed checkout: git creates the branch, then fails.
	restore := breakCheckout(t, web, "origin/main:README")
	if _, err := addOneRepo(ctx, e.app, task.Slug, RepoArg{"web", model.ModeRW}, true); err == nil {
		t.Fatal("AddRepos succeeded despite the failed checkout")
	}
	check("checkout")
	noBranch(t, web, task.Branch)
	restore()

	// The branch already exists: AddWorktree fails, the branch is kept.
	git(t, web, "branch", task.Branch)
	if _, err := addOneRepo(ctx, e.app, task.Slug, RepoArg{"web", model.ModeRW}, true); err == nil || !strings.Contains(err.Error(), "web") {
		t.Fatalf("existing branch: err = %v", err)
	}
	check("existing branch")
	git(t, web, "rev-parse", "--verify", "refs/heads/"+task.Branch)
	git(t, web, "branch", "-D", task.Branch)

	// The insert fails after the worktree was created: both are undone.
	db, err := sql.Open("sqlite", e.app.Paths.DB)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TRIGGER no_web BEFORE INSERT ON task_repos WHEN NEW.name = 'web'
		BEGIN SELECT RAISE(ABORT, 'insert refused by test'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := addOneRepo(ctx, e.app, task.Slug, RepoArg{"web", model.ModeRW}, true); err == nil || !strings.Contains(err.Error(), "refused by test") {
		t.Fatalf("insert failure: err = %v", err)
	}
	check("insert failure")
	noBranch(t, web, task.Branch)
	if _, err := db.Exec(`DROP TRIGGER no_web`); err != nil {
		t.Fatal(err)
	}

	// Everything clean: it works now.
	if _, err := addOneRepo(ctx, e.app, task.Slug, RepoArg{"web", model.ModeRW}, true); err != nil {
		t.Fatal(err)
	}
	if b := git(t, wt, "symbolic-ref", "--short", "HEAD"); b != task.Branch {
		t.Fatalf("branch %s", b)
	}
}

// ExactRepos: the project's repos are not merged in (the TUI picker may
// have deselected some), but the project still applies (setup, env).
func TestNewTaskExactRepos(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	e.addRepo(t, "lib", "main")
	e.writeProject(t, "shop", "setup = 'touch setup.ran'\n[[repos]]\nname = \"api\"\n[[repos]]\nname = \"lib\"\n")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "exact", Project: "shop", NoFetch: true, ExactRepos: true,
		Repos: []RepoArg{{"lib", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(task.Repos) != 1 || task.Repos[0].Name != "lib" || task.Project != "shop" {
		t.Fatalf("task %+v", task)
	}
	if !exists(filepath.Join(e.app.Paths.WorktreePath(task.Slug, "lib"), "setup.ran")) {
		t.Fatal("project setup did not run")
	}
	if _, err := e.app.NewTask(ctx, NewTaskOpts{Title: "x", Project: "nope", ExactRepos: true,
		Repos: []RepoArg{{"lib", model.ModeRO}}}); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("unknown project with ExactRepos: %v", err)
	}
}

// Concurrent AddRepos of one repo to one task, from separate App/Store
// instances (as separate processes would): exactly one wins, and the
// losers neither roll back its worktree nor its branch.
func TestAddRepoConcurrent(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	e.addRepo(t, "web", "main")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "Race", NoFetch: true, Repos: []RepoArg{{"api", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	const n = 6
	apps := make([]*App, n)
	for i := range apps {
		st, err := store.Open(e.app.Paths.DB)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		apps[i] = &App{Paths: e.app.Paths, Store: st, Tmux: e.app.Tmux, Out: &bytes.Buffer{}, Now: time.Now, AtlBin: e.app.AtlBin}
	}
	start := make(chan struct{})
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range apps {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, errs[i] = addOneRepo(ctx, apps[i], task.Slug, RepoArg{"web", model.ModeRW}, true)
		}(i)
	}
	close(start)
	wg.Wait()
	ok := 0
	for i, err := range errs {
		switch {
		case err == nil:
			ok++
		case !strings.Contains(err.Error(), "already has repo web"):
			t.Errorf("app %d: err = %v, want duplicate", i, err)
		}
	}
	if ok != 1 {
		t.Fatalf("%d AddRepos calls succeeded, want 1: %v", ok, errs)
	}
	web := e.canonical("web")
	wt := e.app.Paths.WorktreePath(task.Slug, "web")
	if b := git(t, wt, "symbolic-ref", "--short", "HEAD"); b != task.Branch {
		t.Fatalf("worktree branch %s", b)
	}
	git(t, web, "rev-parse", "--verify", "refs/heads/"+task.Branch)
	if c := worktreeCount(t, web); c != 2 {
		t.Fatalf("web has %d worktrees, want 2", c)
	}
	got, _ := e.app.Store.GetTask(ctx, task.ID)
	if len(got.Repos) != 2 || got.Repos[1].Name != "web" {
		t.Fatalf("repos %+v", got.Repos)
	}
	if fi, err := os.Stat(filepath.Join(e.app.Paths.StateDir, "locks", fmt.Sprintf("task-%d.lock", task.ID))); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("lock file: %v %v", fi, err)
	}
}

// A lock held elsewhere makes AddRepos wait; a cancelled context gives up.
func TestAddRepoLockWait(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "Locked", NoFetch: true, Repos: []RepoArg{{"api", model.ModeRO}}})
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := e.app.lockTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if _, err := addOneRepo(cctx, e.app, task.Slug, RepoArg{"api", model.ModeRW}, true); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want deadline exceeded", err)
	}
	unlock()
	if _, err := addOneRepo(ctx, e.app, task.Slug, RepoArg{"api", model.ModeRO}, true); err == nil || !strings.Contains(err.Error(), "already has repo api") {
		t.Fatalf("after unlock: %v", err)
	}
}

// lockOpenTask (and lockTaskLaunches under it) holds the task's lock and
// its launch lock until the func it returns is called, and leaves neither
// held when it fails: a closed task, or a launch lock held elsewhere.
func TestLockOpenTask(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "Locking", NoFetch: true, Repos: []RepoArg{{"api", model.ModeRO}}})
	if err != nil {
		t.Fatal(err)
	}
	// held reports whether the task's lock and its launch lock are held.
	held := func() (taskLock, launches bool) {
		t.Helper()
		try := func(lock func(context.Context, int64) (func(), error), id int64) bool {
			cctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
			defer cancel()
			unlock, err := lock(cctx, id)
			if err != nil {
				return true
			}
			unlock()
			return false
		}
		return try(e.app.lockTask, task.ID), try(e.app.lockLaunches, task.ID)
	}

	got, unlock, err := e.app.lockOpenTask(ctx, task.Slug, "why")
	if err != nil || got.ID != task.ID || got.Slug != task.Slug || len(got.Repos) != 1 {
		t.Fatalf("open task: %+v, %v", got, err)
	}
	if tl, ll := held(); !tl || !ll {
		t.Fatalf("while held: task lock %v, launch lock %v; want both", tl, ll)
	}
	unlock()
	if tl, ll := held(); tl || ll {
		t.Fatalf("after unlock: task lock %v, launch lock %v; want neither", tl, ll)
	}

	// A launch under way: it is waited for, then given up on with ctx.
	unlockLaunch, err := e.app.launchLock(ctx, task.ID, syscall.LOCK_SH)
	if err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	_, _, err = e.app.lockTaskLaunches(cctx, task.Slug)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("launch under way: %v, want deadline exceeded", err)
	}
	unlockLaunch()
	if tl, ll := held(); tl || ll {
		t.Fatalf("after a failed lock: task lock %v, launch lock %v; want neither", tl, ll)
	}

	if err := e.app.Store.SetTaskStatus(ctx, task.ID, model.StatusDone); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("task %s is done; why", task.Slug)
	if _, _, err := e.app.lockOpenTask(ctx, task.Slug, "why"); err == nil || err.Error() != want {
		t.Fatalf("closed task: %v, want %q", err, want)
	}
	if tl, ll := held(); tl || ll {
		t.Fatalf("after refusing a closed task: task lock %v, launch lock %v; want neither", tl, ll)
	}
	if _, _, err := e.app.lockOpenTask(ctx, "no-such-task", "why"); err == nil {
		t.Fatal("unknown task: no error")
	}
}

// The task is closed while the worktree is being created: the insert is
// refused and the worktree and branch this call created are undone.
func TestAddRepoTaskClosedMeanwhile(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	e.addRepo(t, "web", "main")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "Closing", NoFetch: true, Repos: []RepoArg{{"api", model.ModeRO}}})
	if err != nil {
		t.Fatal(err)
	}
	web := e.canonical("web")
	afterWorktreeAdd = func(string) {
		if err := e.app.Store.SetTaskStatus(ctx, task.ID, model.StatusDone); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { afterWorktreeAdd = nil })
	_, err = addOneRepo(ctx, e.app, task.Slug, RepoArg{"web", model.ModeRW}, true)
	if err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("err = %v, want task closed", err)
	}
	if exists(e.app.Paths.WorktreePath(task.Slug, "web")) || worktreeCount(t, web) != 1 {
		t.Fatal("worktree left behind")
	}
	noBranch(t, web, task.Branch)
	if g, _ := e.app.Store.GetTask(ctx, task.ID); len(g.Repos) != 1 {
		t.Fatalf("repos %+v", g.Repos)
	}
}

// Done waits for the per-task lock and then uses the repo list as it is
// under the lock, so a repo added meanwhile has its worktree removed too.
func TestDoneWaitsForAddRepo(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	e.addRepo(t, "web", "main")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "Racing", NoFetch: true, Repos: []RepoArg{{"api", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := e.app.lockTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := e.app.Done(ctx, task.Slug, false)
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("Done did not wait for the lock: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	// What AddRepos does under the lock.
	web := e.canonical("web")
	wt := e.app.Paths.WorktreePath(task.Slug, "web")
	git(t, web, "worktree", "add", "-q", "-b", task.Branch, wt, "main")
	if err := e.app.Store.AddTaskRepo(ctx, task.ID, model.TaskRepo{Name: "web", Mode: model.ModeRW}); err != nil {
		t.Fatal(err)
	}
	unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if exists(wt) || worktreeCount(t, web) != 1 {
		t.Fatal("worktree of the repo added meanwhile left behind")
	}
}

// TestAddRepoLockedRefusesUnderLiveSessions: with the sandbox on, a repo
// added (or upgraded to rw) while the task has live sessions would not be
// in their container: addRepoLocked refuses, before anything changes
// (AddRepos restarts them first; this pins the guard should that ever
// fail). Without live sessions it adds; with the sandbox off it adds rw
// repos under live sessions too.
func TestAddRepoLockedRefusesUnderLiveSessions(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	for _, r := range []string{"api", "docs", "lib", "web"} {
		e.addRepo(t, r, "main")
	}
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "Boxed", NoFetch: true, Repos: []RepoArg{{"api", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	fd := &fakeDocker{label: "spec", agent: e.app.sandboxID(task)} // the task's container exists
	e.app.Sandbox = &sandbox.Config{Image: "task-image"}
	e.app.Docker = fd.run
	addLocked := func(r RepoArg) (err error) {
		t.Helper()
		withTaskLocks(t, e.app, task.ID, func() { _, err = e.app.addRepoLocked(ctx, task.ID, r.Name, r.Mode, true) })
		return err
	}

	// No live session: the next session gets a new container anyway.
	if err := addLocked(RepoArg{"docs", model.ModeRO}); err != nil {
		t.Fatal(err)
	}

	// A live session in the container.
	s := &model.Session{TaskID: task.ID, State: model.StateIdle}
	if err := e.app.Store.CreateSession(ctx, s); err != nil {
		t.Fatal(err)
	}
	if _, err := e.app.Tmux.NewWindow(ctx, tmux.WindowSpec{Session: tmux.SessionName(task.Slug), Name: "claude-x",
		Dir: e.app.Paths.TaskDir(task.Slug), Argv: []string{"sleep", "300"}, Tag: windowTagOf(t, e.app, s.ID)}); err != nil {
		t.Fatal(err)
	}
	for _, r := range []RepoArg{{"lib", model.ModeRO}, {"web", model.ModeRW}, {"docs", model.ModeRW}} {
		if err := addLocked(r); !errors.Is(err, errRestartNeeded) {
			t.Errorf("add %+v under a live session: %v", r, err)
		}
	}
	got, _ := e.app.Store.GetTask(ctx, task.ID)
	want := []model.TaskRepo{{Name: "api", Mode: model.ModeRW}, {Name: "docs", Mode: model.ModeRO}}
	if len(got.Repos) != 2 || got.Repos[0].Name != want[0].Name || got.Repos[1] != want[1] ||
		exists(e.app.Paths.WorktreePath(task.Slug, "web")) || exists(e.app.Paths.WorktreePath(task.Slug, "docs")) {
		t.Fatalf("a refused add changed the task: %+v", got.Repos)
	}

	// The sandbox switched off while the sessions run in its container:
	// they still would not see it.
	e.app.Sandbox = nil
	if err := addLocked(RepoArg{"web", model.ModeRW}); !errors.Is(err, errRestartNeeded) {
		t.Fatalf("rw, sandbox off, container there: %v", err)
	}
	// The sandbox off, no container: a rw worktree is seen at once, a ro
	// repo is not.
	fd.label = ""
	if err := addLocked(RepoArg{"web", model.ModeRW}); err != nil {
		t.Fatalf("rw with the sandbox off: %v", err)
	}
	if err := addLocked(RepoArg{"lib", model.ModeRO}); !errors.Is(err, errRestartNeeded) {
		t.Fatalf("ro with the sandbox off: %v", err)
	}
}

// TestConcurrentNewSameTitle: atl new run several times at once (separate
// processes: one store each) with the same title makes as many tasks, each
// with its own slug, branch, port offset and worktrees.
func TestConcurrentNewSameTitle(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	const n = 5
	apps := make([]*App, n)
	for i := range apps {
		st, err := store.Open(e.app.Paths.DB)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		apps[i] = &App{Paths: e.app.Paths, Store: st, Tmux: e.app.Tmux, Out: &bytes.Buffer{}, Now: time.Now, AtlBin: e.app.AtlBin}
	}
	start := make(chan struct{})
	tasks := make([]*model.Task, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range apps {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			tasks[i], errs[i] = apps[i].NewTask(ctx, NewTaskOpts{Title: "Same", NoFetch: true, Repos: []RepoArg{{"api", model.ModeRW}}})
		}(i)
	}
	close(start)
	wg.Wait()
	slugs, offsets := map[string]bool{}, map[int]bool{}
	for i, tk := range tasks {
		if errs[i] != nil {
			t.Fatalf("new %d: %v", i, errs[i])
		}
		if slugs[tk.Slug] || offsets[tk.PortOffset] {
			t.Fatalf("slug %s or offset %d given twice", tk.Slug, tk.PortOffset)
		}
		slugs[tk.Slug], offsets[tk.PortOffset] = true, true
		if b := git(t, e.app.Paths.WorktreePath(tk.Slug, "api"), "branch", "--show-current"); b != tk.Branch {
			t.Errorf("%s: worktree on %s", tk.Slug, b)
		}
	}
	if c := worktreeCount(t, e.canonical("api")); c != n+1 {
		t.Fatalf("api has %d worktrees, want %d", c, n+1)
	}
}

// TestConcurrentRenameAndDone: renames racing done never leave a CLAUDE.md
// (or task dir) behind the closed task, and every rename sticks.
func TestConcurrentRenameAndDone(t *testing.T) {
	for round := 0; round < 3; round++ {
		e := newTaskEnv(t)
		ctx := context.Background()
		e.addRepo(t, "api", "main")
		tk, err := e.app.NewTask(ctx, NewTaskOpts{Title: "x", NoFetch: true, Repos: []RepoArg{{"api", model.ModeRW}}})
		if err != nil {
			t.Fatal(err)
		}
		other, err := store.Open(e.app.Paths.DB)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { other.Close() })
		renamer := &App{Paths: e.app.Paths, Store: other, Tmux: e.app.Tmux, Out: &bytes.Buffer{}, Now: time.Now, AtlBin: e.app.AtlBin}
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				if _, err := renamer.Rename(ctx, tk.Slug, fmt.Sprintf("title %d", i)); err != nil {
					t.Errorf("rename: %v", err)
				}
			}
		}()
		if _, err := e.app.Done(ctx, tk.Slug, false); err != nil {
			t.Fatal(err)
		}
		wg.Wait()
		if exists(e.app.Paths.TaskDir(tk.Slug)) {
			t.Fatalf("round %d: task dir left after done", round)
		}
		if got, _ := e.app.Store.GetTask(ctx, tk.ID); got.Title != "title 9" || got.Status != model.StatusDone {
			t.Fatalf("round %d: %q %s", round, got.Title, got.Status)
		}
	}
}
