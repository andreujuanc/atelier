package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/andreujuanc/atelier/internal/config"
	"github.com/andreujuanc/atelier/internal/gen"
	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/tmux"
)

// TestAgyROLinks: agy gets the ro repos as links in the task dir (it runs
// commands in the first of its workspace dirs in sorted order, and repos
// may sort before tasks): .atl-ro/<name> → the repo. Whatever the task left
// in their place (a symlink for .atl-ro, a dir for a link, stray entries)
// is replaced without being followed. AGENTS.md names the links; closing
// the task removes them.
func TestAgyROLinks(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	repo := e.app.Paths.RepoPath("docs")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	task := e.task(t, "t", model.StatusActive, true, model.TaskRepo{Name: "docs", Mode: model.ModeRO})
	addAgy(t, e)
	dir := e.app.Paths.TaskDir("t")
	links := filepath.Join(dir, ".atl-ro")
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "keep"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, links); err != nil {
		t.Fatal(err)
	}
	check := func(when string) {
		t.Helper()
		if fi, err := os.Lstat(links); err != nil || !fi.IsDir() {
			t.Fatalf("%s: .atl-ro is not a dir: %v %v", when, fi, err)
		}
		if got, err := os.Readlink(filepath.Join(links, "docs")); err != nil || got != repo {
			t.Errorf("%s: link %q, %v; want %q", when, got, err, repo)
		}
		if entries, _ := os.ReadDir(links); len(entries) != 1 {
			t.Errorf("%s: entries %v", when, entries)
		}
		if entries, _ := os.ReadDir(outside); len(entries) != 1 {
			t.Errorf("%s: the dir a planted symlink pointed to changed: %v", when, entries)
		}
	}
	s, err := e.app.NewSession(ctx, "t", "agy")
	if err != nil {
		t.Fatal(err)
	}
	if argv, want := e.argv(t, s.ID), []string{"--add-dir", filepath.Join(links, "docs")}; !reflect.DeepEqual(argv, want) {
		t.Errorf("agy argv %q, want %q", argv, want)
	}
	check("planted symlink")
	if md := readFile(t, filepath.Join(dir, "AGENTS.md")); !strings.Contains(md, filepath.Join(links, "docs")) {
		t.Errorf("AGENTS.md does not name the link:\n%s", md)
	}

	// A dir in place of the link, a stray entry, a link elsewhere.
	if err := os.Remove(filepath.Join(links, "docs")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(links, "docs", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(links, "stray")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.app.NewSession(ctx, "t", "agy"); err != nil {
		t.Fatal(err)
	}
	check("planted dir")
	if err := os.Remove(filepath.Join(links, "docs")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(links, "docs")); err != nil {
		t.Fatal(err)
	}
	if err := e.app.syncROLinks(task); err != nil {
		t.Fatal(err)
	}
	check("link elsewhere")

	// The repo becomes rw (or goes): its link goes.
	task.Repos = nil
	e.app.refreshAgyRepos(task)
	if exists(links) {
		t.Error(".atl-ro left with no ro repos")
	}
	task.Repos = []model.TaskRepo{{Name: "docs", Mode: model.ModeRO}}
	if err := e.app.syncROLinks(task); err != nil {
		t.Fatal(err)
	}
	e.crash(t)
	e.app.removeTaskDir("t")
	if exists(links) {
		t.Error(".atl-ro left after close")
	}
}

// TestUserInstructionsKept: in a task that never ran Antigravity, the
// user's own AGENTS.md and a .agents/hooks.json without atelier's
// definition are neither rewritten (rename, add) nor removed or re-encoded
// (close); atl's own AGENTS.md is rewritten and removed.
func TestUserInstructionsKept(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	task := e.task(t, "plain", model.StatusActive, true)
	if _, err := e.app.NewSession(ctx, "plain", ""); err != nil {
		t.Fatal(err)
	}
	dir := e.app.Paths.TaskDir("plain")
	agents := filepath.Join(dir, "AGENTS.md")
	hooks := filepath.Join(dir, ".agents", "hooks.json")
	const mine = "my own codex notes\n"
	const myHooks = `{"mine": {"Stop": []}}`
	if err := os.WriteFile(agents, []byte(mine), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(hooks), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hooks, []byte(myHooks), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := e.app.Rename(ctx, "plain", "New title"); err != nil {
		t.Fatal(err)
	}
	e.app.refreshAgyRepos(task)
	if got := readFile(t, agents); got != mine {
		t.Errorf("user's AGENTS.md rewritten: %q", got)
	}
	if !strings.Contains(readFile(t, filepath.Join(dir, "CLAUDE.md")), "New title") {
		t.Error("CLAUDE.md not rewritten")
	}
	e.crash(t)
	e.app.removeTaskDir("plain")
	if got := readFile(t, agents); got != mine {
		t.Errorf("user's AGENTS.md after close: %q", got)
	}
	if got := readFile(t, hooks); got != myHooks {
		t.Errorf("user's hooks.json after close: %q", got)
	}
	if exists(filepath.Join(dir, "CLAUDE.md")) {
		t.Error("CLAUDE.md left after close")
	}

	// atl's own AGENTS.md: rewritten on rename, removed on close.
	other := e.task(t, "gen", model.StatusActive, true)
	if err := gen.WriteInstructions(e.app.Paths.TaskDir("gen"), "AGENTS.md", *other, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := e.app.Rename(ctx, "gen", "Renamed"); err != nil {
		t.Fatal(err)
	}
	genAgents := filepath.Join(e.app.Paths.TaskDir("gen"), "AGENTS.md")
	if !strings.Contains(readFile(t, genAgents), "Renamed") {
		t.Error("atl's AGENTS.md not rewritten")
	}
	e.app.removeTaskDir("gen")
	if exists(genAgents) {
		t.Error("atl's AGENTS.md left after close")
	}
}

// TestHarnessWindowPath: with the sandbox off a window atl creates gets
// atl's PATH (the tmux client's), not the tmux server's global one, so a
// harness only the server's PATH has is not one the window could run:
// detection looks on atl's PATH (and the project's), and finds none.
func TestHarnessWindowPath(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.task(t, "t", model.StatusActive, true)
	root := filepath.Dir(e.out)
	bin2 := filepath.Join(root, "bin2")
	if err := os.MkdirAll(bin2, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(root, "bin", "claude"), filepath.Join(bin2, "claude")); err != nil {
		t.Fatal(err)
	}
	e.tmux(t, "set-environment", "-g", "PATH", bin2+string(os.PathListSeparator)+os.Getenv("PATH"))
	if _, err := e.app.NewSession(ctx, "t", ""); !errors.Is(err, harness.ErrNone) {
		t.Fatalf("NewSession: %v", err)
	}
	out := filepath.Join(root, "window-path")
	if _, err := e.app.Tmux.NewWindow(ctx, tmux.WindowSpec{Session: "atl-t", Name: "p", Dir: root,
		Argv: []string{"/bin/sh", "-c", `printf '%s' "$PATH" > "$0"; sleep 5`, out}, Tag: "p"}); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); !exists(out) && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	if got := readFile(t, out); got != os.Getenv("PATH") {
		t.Errorf("window PATH %q, want atl's %q", got, os.Getenv("PATH"))
	}
}

// TestSandboxDockerAndTokenOrder: without a Docker daemon that is what a
// launch says first, token or not, preference or not, new or resumed; with
// Docker but no token and a task image without agy (Claude Code the only
// candidate) nothing is started.
func TestSandboxDockerAndTokenOrder(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	e.task(t, "boxed", model.StatusActive, true)
	s, err := e.app.NewSession(ctx, "boxed", "")
	if err != nil {
		t.Fatal(err)
	}
	e.argv(t, s.ID)
	e.tmux(t, "kill-window", "-t", s.TmuxTarget)
	if _, err := e.app.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.app.Store.SetClaudeSessionID(ctx, s.ID, "cid-1", time.Time{}); err != nil {
		t.Fatal(err)
	}
	fd.down = true
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
	if _, err := e.app.Resume(ctx, "boxed"); err == nil || !strings.Contains(err.Error(), "cannot reach Docker") {
		t.Errorf("resume: %v", err)
	}
	t.Setenv(harness.EnvVar, "claude")
	if _, err := e.app.NewSession(ctx, "boxed", ""); err == nil || !strings.Contains(err.Error(), "cannot reach Docker") {
		t.Errorf("preferred claude: %v", err)
	}
	t.Setenv(harness.EnvVar, "")

	e2, fd2 := sandboxEnv(t)
	e2.task(t, "fresh", model.StatusActive, true)
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
	if _, err := e2.app.NewSession(ctx, "fresh", ""); err == nil || !strings.Contains(err.Error(), "atl harness login") {
		t.Fatalf("no token: %v", err)
	}
	if len(fd2.changes()) != 0 || exists(e2.app.Paths.RunDir("fresh")) {
		t.Errorf("started something without a token: %q", fd2.changes())
	}
}

// TestHarnessProbeErrors: a harness probe that fails (docker hiccups) does
// not block the resume of a session whose harness is recorded (its window
// shows any failure); for a new session it is an error, on one line and
// without the control characters the container printed.
func TestHarnessProbeErrors(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	e.task(t, "boxed", model.StatusActive, true)
	s, err := e.app.NewSession(ctx, "boxed", "")
	if err != nil {
		t.Fatal(err)
	}
	e.argv(t, s.ID)
	e.tmux(t, "kill-window", "-t", s.TmuxTarget)
	if _, err := e.app.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.app.Store.SetClaudeSessionID(ctx, s.ID, "cid-1", time.Time{}); err != nil {
		t.Fatal(err)
	}
	var deadline bool
	e.app.Docker = func(ctx context.Context, args ...string) (string, error) {
		for _, a := range args {
			if a == harnessProbe {
				_, deadline = ctx.Deadline()
				return "", errors.New("docker exec: Error response from daemon: container is restarting\x1b]0;pwned\x07\nnext line")
			}
		}
		return fd.run(ctx, args...)
	}
	if n, err := e.app.Resume(ctx, "boxed"); err != nil || n != 1 {
		t.Fatalf("Resume = %d, %v", n, err)
	}
	if !deadline {
		t.Error("the probe runs without a timeout")
	}
	_, err = e.app.NewSession(ctx, "boxed", "")
	if err == nil || strings.ContainsAny(err.Error(), "\x1b\x07\n") || !strings.Contains(err.Error(), "container is restarting") {
		t.Fatalf("new session: %q", err)
	}
}

// TestUntaggedImageExistingContainer: the task image's name is gone from
// the daemon but the task's container (of it) is there and current: the
// remembered answer about agy keeps the spec, and the container is reused.
func TestUntaggedImageExistingContainer(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	e.task(t, "boxed", model.StatusActive, true)
	e.app.Sandbox = &sandbox.Config{Image: sandbox.DefaultImage}
	if _, err := e.app.NewSession(ctx, "boxed", ""); err != nil {
		t.Fatal(err)
	}
	fd.missing = map[string]bool{sandbox.DefaultImage: true}
	if _, err := e.app.NewSession(ctx, "boxed", ""); err != nil {
		t.Errorf("existing container not reused: %v", err)
	}
	if n := len(fd.find("run")); n != 1 {
		t.Errorf("docker run calls = %d, want 1", n)
	}
}

// TestAgyStaleContainerRefused: an Antigravity session is not started in a
// container that lacks the task's agy config dir at ~/.gemini (one kept
// for its running sessions from before agy was in the image): the error
// says how to get it replaced.
func TestAgyStaleContainerRefused(t *testing.T) {
	e, fd := sandboxEnv(t)
	t.Setenv("GEMINI_API_KEY", "test-key") // logged in: ready
	ctx := context.Background()
	e.task(t, "boxed", model.StatusActive, true)
	addAgy(t, e)
	fd.harnesses = "agy"
	fd.imageAgy = true
	home, _ := os.UserHomeDir()
	mounts := `[]`
	e.app.Docker = func(ctx context.Context, args ...string) (string, error) {
		if len(args) > 3 && args[0] == "inspect" && strings.Contains(strings.Join(args, " "), ".Mounts") {
			return mounts, nil
		}
		return fd.run(ctx, args...)
	}
	_, err := e.app.NewSession(ctx, "boxed", "agy")
	if err == nil || !strings.Contains(err.Error(), "~/.gemini") || !strings.Contains(err.Error(), "`atl restart ") || !strings.Contains(err.Error(), "quit its running sessions") {
		t.Fatalf("container without the mount: %v", err)
	}
	mounts = `[{"Type":"bind","Source":"` + e.app.Paths.AgyDir("boxed") + `","Destination":"` + filepath.Join(home, ".gemini") + `"}]`
	if _, err := e.app.NewSession(ctx, "boxed", "agy"); err != nil {
		t.Fatalf("container with the mount: %v", err)
	}
}

// TestImageProbeErrorsClean: what the image probe's container prints
// reaches the error on one line, without control characters.
func TestImageProbeErrorsClean(t *testing.T) {
	e, fd := sandboxEnv(t)
	e.task(t, "boxed", model.StatusActive, true)
	fd.probeErr = errors.New("docker run: \x1b[2Jboom\x07\nmore")
	_, err := e.app.imageHasAgy(context.Background(), "fresh-image", "")
	if err == nil || strings.ContainsAny(err.Error(), "\x1b\x07\n") || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("imageHasAgy: %q", err)
	}
}

// TestAgyResumableNoFollow: a symlink in the task's agy config dir (the
// task can write it) is never followed: a conversations dir, or a conversation,
// that is a symlink makes nothing resumable, and the id is quoted.
func TestAgyResumableNoFollow(t *testing.T) {
	host := t.TempDir()
	if err := os.WriteFile(filepath.Join(host, "secret.db"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cfg, "antigravity-cli"), 0o700); err != nil {
		t.Fatal(err)
	}
	convs := filepath.Join(cfg, "antigravity-cli", "conversations")
	if err := os.Symlink(host, convs); err != nil {
		t.Fatal(err)
	}
	if err := agyResumable(cfg, model.Session{ClaudeSessionID: "secret"}); err == nil {
		t.Error("resumable through a symlinked conversations dir")
	}
	if err := os.Remove(convs); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(convs, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(host, "secret.db"), filepath.Join(convs, "c-1.db")); err != nil {
		t.Fatal(err)
	}
	err := agyResumable(cfg, model.Session{ClaudeSessionID: "c-1"})
	if err == nil {
		t.Error("resumable through a symlinked conversation")
	} else if !strings.Contains(err.Error(), `"c-1"`) {
		t.Errorf("id not quoted: %v", err)
	}
	putAgyConversation(t, cfg, "c-2")
	if err := agyResumable(cfg, model.Session{ClaudeSessionID: "c-2"}); err != nil {
		t.Error(err)
	}
}

// TestDoctorAgyRows: a Claude-only setup gets no agy rows; agy credentials,
// the preference, agy where atl runs or a task image known to have it
// bring them.
func TestDoctorAgyRows(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	t.Setenv(sandbox.InEnv, "")
	t.Setenv("ATL_SANDBOX", "off")
	for _, k := range []string{harness.EnvVar, "GEMINI_API_KEY", "AGY_ADC_AUTH", "GOOGLE_APPLICATION_CREDENTIALS"} {
		t.Setenv(k, "")
	}
	a := &App{WorkspaceErr: errors.New("no workspace")}
	hasAgy := func() bool {
		for _, c := range a.Doctor(context.Background()) {
			if c.Name == "agy" {
				return true
			}
		}
		return false
	}
	if hasAgy() {
		t.Error("agy row for a Claude-only setup")
	}
	t.Setenv("GEMINI_API_KEY", "k")
	if !hasAgy() {
		t.Error("no agy row with $GEMINI_API_KEY")
	}
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv(harness.EnvVar, "agy")
	if !hasAgy() {
		t.Error("no agy row with ATL_HARNESS=agy")
	}
	t.Setenv(harness.EnvVar, "")
	if err := os.WriteFile(filepath.Join(bin, "agy"), []byte("#!/bin/sh\necho 1.5.21\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !hasAgy() {
		t.Error("no agy row with agy on PATH")
	}
	os.Remove(filepath.Join(bin, "agy"))

	t.Setenv("ATL_SANDBOX", "")
	t.Setenv("ATL_SANDBOX_IMAGE", "img")
	b := &App{Paths: config.Paths{StateDir: t.TempDir()}}
	if b.agyRelevant(false) {
		t.Error("relevant without any sign of agy")
	}
	b.rememberAgyImage(map[string]bool{agyImageKey("ref:img", "/p"): true})
	if !b.agyRelevant(false) {
		t.Error("not relevant for an image known to have agy")
	}
}
