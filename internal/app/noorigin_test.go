package app

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andreujuanc/atelier/internal/gitx"
	"github.com/andreujuanc/atelier/internal/model"
)

// addLocalRepo creates repo name in $ATL_REPOS with no remote: branch main
// with one commit, then branch work (checked out) one commit ahead. It
// returns the tips of main and work.
func (e *taskEnv) addLocalRepo(t *testing.T, name string) (mainSHA, workSHA string) {
	t.Helper()
	dir := e.canonical(name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "README"), []byte("local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", "README")
	git(t, dir, "commit", "-q", "-m", "init")
	mainSHA = git(t, dir, "rev-parse", "HEAD")
	git(t, dir, "checkout", "-q", "-b", "work")
	git(t, dir, "commit", "-q", "--allow-empty", "-m", "work")
	return mainSHA, git(t, dir, "rev-parse", "HEAD")
}

func TestNewTaskNoOrigin(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	mainSHA, workSHA := e.addLocalRepo(t, "solo")
	out := e.app.Out.(*bytes.Buffer)

	// Auto: the branch the clone has checked out; origin's repos as ever.
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "auto",
		Repos: []RepoArg{{"api", model.ModeRW}, {"solo", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	if got := git(t, e.app.Paths.WorktreePath(task.Slug, "solo"), "rev-parse", "HEAD"); got != workSHA {
		t.Fatalf("solo worktree at %s, want work %s", got, workSHA)
	}
	stored, err := e.app.Store.GetTaskBySlug(ctx, task.Slug)
	if err != nil {
		t.Fatal(err)
	}
	if r := stored.Repos[0]; r.BaseBranch != "main" || r.BaseLocal {
		t.Fatalf("api repo %+v", r)
	}
	if r := stored.Repos[1]; r.BaseBranch != "work" || r.BaseCommit != workSHA || !r.BaseLocal {
		t.Fatalf("solo repo %+v", r)
	}
	o := out.String()
	if want := "warning: repo solo has no origin remote; branching from local work (" + workSHA[:8] + ")\n"; !strings.Contains(o, want) {
		t.Errorf("output lacks %q:\n%s", want, o)
	}
	if !strings.Contains(o, "fetching api") || strings.Contains(o, "fetching solo") {
		t.Errorf("fetches:\n%s", o)
	}
	md := readFile(t, filepath.Join(e.app.Paths.TaskDir(task.Slug), "CLAUDE.md"))
	for _, s := range []string{"branched from `origin/main`", "branched from local branch `work`; the repo has no origin remote"} {
		if !strings.Contains(md, s) {
			t.Errorf("CLAUDE.md lacks %q:\n%s", s, md)
		}
	}
	d, err := e.app.Show(ctx, task.Slug)
	if err != nil {
		t.Fatal(err)
	}
	if d.Repos[1].BaseBranch != "work" || !d.Repos[1].BaseLocal || d.Repos[0].BaseLocal {
		t.Fatalf("show repos %+v", d.Repos)
	}
	// Pinned as having none, in the pin file's own form.
	if got := readFile(t, e.app.Paths.OriginPin("solo")); got != "{\n  \"none\": true\n}\n" {
		t.Errorf("solo pin %q", got)
	}

	// Default (production) is the checked-out branch too.
	out.Reset()
	def, err := e.app.NewTask(ctx, NewTaskOpts{Title: "default", Base: model.BaseDefault, NoFetch: true,
		Repos: []RepoArg{{"solo", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	if r := def.Repos[0]; r.BaseBranch != "work" || r.BaseCommit != workSHA || !r.BaseLocal {
		t.Fatalf("default: %+v", r)
	}

	// A named base: refs/heads/<name>, whatever is checked out.
	named, err := e.app.NewTask(ctx, NewTaskOpts{Title: "named", Base: "main",
		Repos: []RepoArg{{"solo", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	if r := named.Repos[0]; r.BaseBranch != "main" || r.BaseCommit != mainSHA || !r.BaseLocal {
		t.Fatalf("named: %+v", r)
	}
	if got := git(t, e.app.Paths.WorktreePath(named.Slug, "solo"), "rev-parse", "HEAD"); got != mainSHA {
		t.Fatalf("named worktree at %s, want %s", got, mainSHA)
	}
}

func TestNewTaskNoOriginTagNamedLikeBranch(t *testing.T) {
	// A tag named like the checked-out branch must not turn the auto base
	// into "heads/work" (what `git symbolic-ref --short HEAD` prints then).
	e := newTaskEnv(t)
	ctx := context.Background()
	_, workSHA := e.addLocalRepo(t, "solo")
	git(t, e.canonical("solo"), "tag", "work", "main")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "x", Repos: []RepoArg{{"solo", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	if r := task.Repos[0]; r.BaseBranch != "work" || r.BaseCommit != workSHA || !r.BaseLocal {
		t.Fatalf("solo repo %+v", r)
	}
}

func TestNewTaskNoOriginErrors(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addLocalRepo(t, "solo")
	rw := []RepoArg{{"solo", model.ModeRW}}

	// A named base the repo has no local branch of.
	if _, err := e.app.NewTask(ctx, NewTaskOpts{Title: "x", Base: "nope", Repos: rw}); err == nil ||
		!strings.Contains(err.Error(), `repo solo has no origin remote and no local branch "nope" (no refs/heads/nope)`) {
		t.Fatalf("missing base: %v", err)
	}
	// A remote-tracking-looking ref does not count: only refs/heads.
	git(t, e.canonical("solo"), "update-ref", "refs/remotes/origin/rel", "HEAD")
	if _, err := e.app.NewTask(ctx, NewTaskOpts{Title: "x", Base: "rel", Repos: rw}); err == nil ||
		!strings.Contains(err.Error(), `no local branch "rel"`) {
		t.Fatalf("remote-only base: %v", err)
	}
	// Detached HEAD: auto and default have no branch to go by.
	git(t, e.canonical("solo"), "checkout", "-q", "--detach")
	for _, base := range []string{model.BaseAuto, model.BaseDefault} {
		if _, err := e.app.NewTask(ctx, NewTaskOpts{Title: "x", Base: base, Repos: rw}); err == nil ||
			!strings.Contains(err.Error(), "repo solo has no origin remote and its HEAD is detached") {
			t.Fatalf("detached (%q): %v", base, err)
		}
	}
	// A named base still works with HEAD detached.
	if _, err := e.app.NewTask(ctx, NewTaskOpts{Title: "x", Base: "main", Repos: rw}); err != nil {
		t.Fatalf("named base, detached HEAD: %v", err)
	}
	if n := countRows(t, e); n != 1 {
		t.Fatalf("%d task rows, want 1", n)
	}
}

// A repo whose origin was pinned and has since gone from its config is not
// a repo with no origin: it starts from the pinned origin's branches, and
// without a fetch it still needs the clone's refs of them.
func TestNewTaskPinnedOriginRemoved(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	api := e.canonical("api")
	if _, _, err := e.app.pinOrigin(ctx, "api", api, true); err != nil {
		t.Fatal(err)
	}
	git(t, api, "remote", "remove", "origin")
	rw := []RepoArg{{"api", model.ModeRW}}
	if _, err := e.app.NewTask(ctx, NewTaskOpts{Title: "x", NoFetch: true, Repos: rw}); err == nil ||
		!strings.Contains(err.Error(), "has no origin remote") {
		t.Fatalf("no-fetch: err = %v", err)
	}
	if n := countRows(t, e); n != 0 {
		t.Fatalf("%d task rows", n)
	}
	tip := e.pushOrigin(t, "api", "new")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "x", Repos: rw})
	if err != nil {
		t.Fatal(err)
	}
	if r := task.Repos[0]; r.BaseLocal || r.BaseBranch != "main" || r.BaseCommit != tip {
		t.Fatalf("repo %+v, want the pinned origin's main at %s", r, tip)
	}
	if o := e.app.Out.(*bytes.Buffer).String(); strings.Contains(o, "branching from local") || !strings.Contains(o, "its config now has origin no origin; using the pinned") {
		t.Fatalf("output:\n%s", o)
	}
}

func TestAddRepoNoOrigin(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	_, workSHA := e.addLocalRepo(t, "solo")
	mainSHA, _ := e.addLocalRepo(t, "lib")
	git(t, e.canonical("lib"), "checkout", "-q", "main")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "add", Repos: []RepoArg{{"api", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	out := e.app.Out.(*bytes.Buffer)

	// AddRepos (atl repo add): checked and resolved first, then added; one
	// warning per repo.
	out.Reset()
	res, err := e.app.AddRepos(ctx, task.Slug, []RepoArg{{"solo", model.ModeRW}}, AddOpts{})
	if err != nil || len(res.Failed) > 0 {
		t.Fatalf("add: %v %v", err, res.Failed)
	}
	if got := git(t, e.app.Paths.WorktreePath(task.Slug, "solo"), "rev-parse", "HEAD"); got != workSHA {
		t.Fatalf("solo at %s, want %s", got, workSHA)
	}
	o := out.String()
	if n := strings.Count(o, "warning: repo solo has no origin remote; branching from local work"); n != 1 || strings.Contains(o, "fetching solo") {
		t.Fatalf("%d warnings:\n%s", n, o)
	}

	// AddRepos, an ro repo upgraded to rw.
	if _, err := addOneRepo(ctx, e.app, task.Slug, RepoArg{Name: "lib", Mode: model.ModeRO}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := addOneRepo(ctx, e.app, task.Slug, RepoArg{Name: "lib", Mode: model.ModeRW}, false); err != nil {
		t.Fatal(err)
	}
	stored, err := e.app.Store.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]model.TaskRepo{
		"solo": {Name: "solo", Mode: model.ModeRW, BaseBranch: "work", BaseCommit: workSHA, BaseLocal: true},
		"lib":  {Name: "lib", Mode: model.ModeRW, BaseBranch: "main", BaseCommit: mainSHA, BaseLocal: true},
	}
	for _, r := range stored.Repos {
		if w, ok := want[r.Name]; ok && r != w {
			t.Errorf("stored %+v, want %+v", r, w)
		}
	}
	md := readFile(t, filepath.Join(e.app.Paths.TaskDir(task.Slug), "CLAUDE.md"))
	if !strings.Contains(md, "branched from local branch `main`") || !strings.Contains(md, "branched from local branch `work`") {
		t.Fatalf("CLAUDE.md:\n%s", md)
	}

	// A detached HEAD fails the add before anything changes.
	e.addLocalRepo(t, "loose")
	git(t, e.canonical("loose"), "checkout", "-q", "--detach")
	res, err = e.app.AddRepos(ctx, task.Slug, []RepoArg{{"loose", model.ModeRW}}, AddOpts{})
	if err != nil || len(res.Failed) != 1 || !strings.Contains(res.Failed[0].Error(), "HEAD is detached") {
		t.Fatalf("detached add: %v %v", err, res.Failed)
	}
	if exists(e.app.Paths.WorktreePath(task.Slug, "loose")) {
		t.Fatal("worktree made for a failed add")
	}
}

func TestPushFetchNoOrigin(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addLocalRepo(t, "solo")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "ship", Repos: []RepoArg{{"solo", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	e.commitIn(t, task.Slug, "solo", "change")
	res, err := e.app.Push(ctx, task.Slug, PushOpts{}, nil)
	if err != nil || len(res) != 1 || res[0].Err == nil ||
		res[0].Err.Error() != "repo solo has no origin remote; add one (git remote add origin <url>) to push, then run `atl repo pin solo` on the host" {
		t.Fatalf("push: %v %+v", err, res)
	}
	res, err = e.app.Fetch(ctx, task.Slug, FetchOpts{}, nil)
	if err != nil || len(res) != 1 || res[0].Err == nil ||
		res[0].Err.Error() != "repo solo has no origin remote; add one (git remote add origin <url>) to fetch, then run `atl repo pin solo` on the host" {
		t.Fatalf("fetch: %v %+v", err, res)
	}
}

func TestReopenNoOrigin(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	_, workSHA := e.addLocalRepo(t, "api")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "lost", Repos: []RepoArg{{"api", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.app.setStatus(ctx, task.Slug, model.StatusDone, false); err != nil {
		t.Fatal(err)
	}
	if branchExists(e.canonical("api"), "atl/lost") {
		t.Fatal("branch with no commits of its own kept")
	}
	// The clone moved on: the task starts again from its new tip.
	dir := e.canonical("api")
	git(t, dir, "commit", "-q", "--allow-empty", "-m", "more")
	tip := git(t, dir, "rev-parse", "HEAD")
	if tip == workSHA {
		t.Fatal("test setup")
	}
	e.app.Out.(*bytes.Buffer).Reset()
	var steps bytes.Buffer
	if err := e.app.setStatus(WithOut(ctx, &steps), task.Slug, model.StatusActive, false); err != nil {
		t.Fatal(err)
	}
	got := reopened(t, e, task.Slug, model.StatusActive, tip)
	if r := got.Repos[0]; r.BaseBranch != "work" || r.BaseCommit != tip || !r.BaseLocal {
		t.Errorf("base not recorded: %+v", r)
	}
	o := steps.String()
	if want := "warning: repo api has no origin remote; branching from local work (" + tip[:8] + ")"; !strings.Contains(o, want) || strings.Contains(o, "fetch") || e.outString() != "" {
		t.Errorf("steps %q, App.Out %q", o, e.outString())
	}
}

// git-lfs in a repo with no origin: the checkout is not refused for want of
// one (there is none to download from), but an origin appearing in the
// config without a pin is.
func TestHazardsLFSNoOrigin(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addLocalRepo(t, "solo")
	dir := e.canonical("solo")
	git(t, dir, "config", "filter.lfs.process", "git-lfs filter-process")
	git(t, dir, "config", "filter.lfs.required", "true")
	blocks := func() string {
		hs, err := gitx.Hazards(ctx, dir, &gitx.Origin{})
		if err != nil {
			t.Fatal(err)
		}
		var s []string
		for _, h := range hs {
			s = append(s, h.Key+": "+h.Blocks())
		}
		return strings.Join(s, "; ")
	}
	if b := blocks(); b != "" {
		t.Fatalf("hazards with no origin: %s", b)
	}
	git(t, dir, "remote", "add", "origin", "https://example.invalid/x.git")
	if b := blocks(); !strings.Contains(b, "remote.origin.url: atl new") {
		t.Fatalf("hazards with an unpinned origin: %q", b)
	}
}

// A repo pinned as having no origin whose config gets one (a task can write
// it) is refused everywhere atl would use or pin it, until `atl repo pin`
// accepts it; then fetch and push go there.
func TestNoOriginPinRefusesNewOrigin(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	e.addLocalRepo(t, "solo")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "local", Repos: []RepoArg{{"solo", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	other, err := e.app.NewTask(ctx, NewTaskOpts{Title: "other", Repos: []RepoArg{{"api", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	dir := e.canonical("solo")
	bare := filepath.Join(e.root, "origins", "solo.git")
	git(t, e.root, "init", "-q", "--bare", bare)
	git(t, dir, "remote", "add", "origin", bare)
	want := "repo solo: its config now has origin " + bare + ", but atl pinned it as having none; run `atl repo pin solo` on the host to accept it"

	for _, noFetch := range []bool{false, true} {
		if _, err := e.app.NewTask(ctx, NewTaskOpts{Title: "x", NoFetch: noFetch, Repos: []RepoArg{{"solo", model.ModeRW}}}); err == nil || err.Error() != want {
			t.Fatalf("new (no-fetch %v): %v", noFetch, err)
		}
	}
	res, err := e.app.AddRepos(ctx, other.Slug, []RepoArg{{"solo", model.ModeRW}}, AddOpts{})
	if err != nil || len(res.Failed) != 1 || res.Failed[0].Error() != "solo: "+want {
		t.Fatalf("add: %v %v", err, res.Failed)
	}
	if res, err := e.app.Push(ctx, task.Slug, PushOpts{}, nil); err != nil || res[0].Err == nil || res[0].Err.Error() != want {
		t.Fatalf("push: %+v %v", res, err)
	}
	if res, err := e.app.Fetch(ctx, task.Slug, FetchOpts{}, nil); err != nil || res[0].Err == nil || res[0].Err.Error() != want {
		t.Fatalf("fetch: %+v %v", res, err)
	}
	found := false
	for _, c := range e.app.Doctor(ctx) {
		if c.Name == "repo solo" && c.Warn && c.Detail == want {
			found = true
		}
	}
	if !found {
		t.Errorf("doctor does not report the new origin: %+v", e.app.Doctor(ctx))
	}
	// A reopen that makes the worktree again is refused too.
	if err := e.app.setStatus(ctx, task.Slug, model.StatusDone, false); err != nil {
		t.Fatal(err)
	}
	if err := e.app.setStatus(ctx, task.Slug, model.StatusActive, false); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("reopen: %v", err)
	}
	if pin, ok, err := e.app.loadPin("solo"); err != nil || !ok || !pin.None {
		t.Fatalf("pin replaced: %+v %v %v", pin, ok, err)
	}

	// Origin gets the clone's main (as a user's first push would).
	git(t, dir, "push", "-q", bare, "main")
	// Accepted: the old pin reads as none, and the origin is used.
	old, had, now, err := e.app.RepinOrigin(ctx, "solo")
	if err != nil || !had || old.String() != "none" || !now.Equal(gitx.Origin{URLs: []string{bare}}) {
		t.Fatalf("repin: %v %v %v %v", old, had, now, err)
	}
	if err := e.app.setStatus(ctx, task.Slug, model.StatusActive, false); err != nil {
		t.Fatal(err)
	}
	sha := e.commitIn(t, task.Slug, "solo", "change")
	if res, err := e.app.Push(ctx, task.Slug, PushOpts{}, nil); err != nil || res[0].Err != nil {
		t.Fatalf("push after repin: %+v %v", res, err)
	}
	if got := git(t, bare, "rev-parse", task.Branch); got != sha {
		t.Fatalf("origin %s at %s, want %s", task.Branch, got, sha)
	}
	if res, err := e.app.Fetch(ctx, task.Slug, FetchOpts{}, nil); err != nil || res[0].Err != nil {
		t.Fatalf("fetch after repin: %+v %v", res, err)
	}
	// New tasks go by origin now.
	n, err := e.app.NewTask(ctx, NewTaskOpts{Title: "by origin", Repos: []RepoArg{{"solo", model.ModeRW}}})
	if err != nil {
		t.Fatal(err)
	}
	if r := n.Repos[0]; r.BaseLocal || r.BaseBranch != "main" || r.BaseCommit != git(t, bare, "rev-parse", "main") {
		t.Fatalf("after repin: %+v", r)
	}
}

// RepinOrigin of a repo pinned as having none, still with no origin: an
// error, the pin kept.
func TestRepinNoOrigin(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addLocalRepo(t, "solo")
	if err := e.app.writePin("solo", originPin{None: true}); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := e.app.RepinOrigin(ctx, "solo"); err == nil || !strings.Contains(err.Error(), "has no origin URL") {
		t.Fatalf("repin: %v", err)
	}
	if pin, ok, err := e.app.loadPin("solo"); err != nil || !ok || !pin.None {
		t.Fatalf("pin: %+v %v %v", pin, ok, err)
	}
}

// Pin files: those from before pins of no origin still load; a pin of no
// origin is {"none": true}; anything else is damaged.
func TestOriginPinFormats(t *testing.T) {
	e := newTaskEnv(t)
	path := e.app.Paths.OriginPin("api")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	load := func(data string) (originPin, bool, error) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
		return e.app.loadPin("api")
	}
	for data, want := range map[string]originPin{
		`{"urls": ["/o.git"]}`:                          {Origin: gitx.Origin{URLs: []string{"/o.git"}}},
		`{"urls": ["/o.git"], "push_urls": ["/p.git"]}`: {Origin: gitx.Origin{URLs: []string{"/o.git"}, PushURLs: []string{"/p.git"}}},
		`{"none": true}`:                                {None: true},
	} {
		if got, ok, err := load(data); err != nil || !ok || got.None != want.None || !got.Equal(want.Origin) {
			t.Errorf("%s: %+v %v %v", data, got, ok, err)
		}
	}
	for _, data := range []string{`{`, `{}`, `{"none": false}`, `{"none": true, "urls": ["/o.git"]}`,
		`{"none": true, "push_urls": ["/p.git"]}`, `{"urls": [""]}`, `{"urls": []}`} {
		if _, ok, err := load(data); ok || err == nil || !strings.Contains(err.Error(), "is damaged") {
			t.Errorf("%s: ok %v err %v", data, ok, err)
		}
	}
	// A pin of an origin is written as pins always were.
	if err := e.app.writePin("api", originPin{Origin: gitx.Origin{URLs: []string{"/o.git"}}}); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, path); got != "{\n  \"urls\": [\n    \"/o.git\"\n  ]\n}\n" {
		t.Errorf("written %q", got)
	}
}

// TestPinOriginsStopped: a repo whose git check is stopped by ctx is not
// taken for a missing repo and silently left unpinned: pinOrigins fails.
func TestPinOriginsStopped(t *testing.T) {
	e := newTaskEnv(t)
	e.addRepo(t, "api", "main")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	task := &model.Task{Repos: []model.TaskRepo{{Name: "api", Mode: model.ModeRW}}}
	if err := e.app.pinOrigins(ctx, task); !errors.Is(err, context.Canceled) {
		t.Errorf("pinOrigins with ctx canceled = %v, want context.Canceled", err)
	}
	if exists(e.app.Paths.OriginPin("api")) {
		t.Error("pinned with ctx canceled")
	}
}
