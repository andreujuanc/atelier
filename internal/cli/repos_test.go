package cli

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andreujuanc/atelier/internal/tui"
	"github.com/andreujuanc/atelier/internal/workspace"
)

// TestRequireRepos: without a repos dir set (no default), or with one
// that is not usable, every command refuses and says why; the exempt ones
// (doctor fails it as a check instead) still run.
func TestRequireRepos(t *testing.T) {
	root := setup(t)
	ws := filepath.Join(root, "ws")
	if code, _, errs := atl(t, "ls"); code != 0 {
		t.Fatalf("ls with repos: %d %s", code, errs)
	}
	t.Setenv("ATL_REPOS", "")
	want := "atl: repos dir not set: set repos in " + filepath.Join(ws, "atelier.toml") + " or $ATL_REPOS\n"
	for _, args := range [][]string{{"ls"}, {"repo", "ls"}, {"new", "x", "--repo", "api"}, {"show", "x"}, {"image", "status"}, {"learnings", "ls"}, {"token", "--paste"}} {
		if code, out, errs := atl(t, args...); code != exitErr || out != "" || errs != want {
			t.Errorf("%v: %d %q %q", args, code, out, errs)
		}
	}
	for _, args := range [][]string{{"version"}, {"help"}, {"workspace", "list"}, {"hook", "SessionStart"}, {"completion", "bash"}} {
		if code, _, errs := atl(t, args...); code != 0 || strings.Contains(errs, "repos dir") {
			t.Errorf("%v (exempt): %d %q", args, code, errs)
		}
	}
	code, out, _ := atl(t, "doctor")
	if code != exitErr || !strings.Contains(out, "FAIL  repos dir ") || !strings.Contains(out, "not set (there is no default)") {
		t.Errorf("doctor: %d\n%s", code, out)
	}
	// Set, but not usable: why, and where it comes from.
	t.Setenv("ATL_REPOS", filepath.Join(root, "nope"))
	if code, _, errs := atl(t, "ls"); code != exitErr || !strings.HasPrefix(errs, "atl: repos dir ($ATL_REPOS, which overrides repos in "+
		filepath.Join(ws, "atelier.toml")+"): "+filepath.Join(root, "nope")+" does not exist") {
		t.Errorf("ls, missing repos dir: %d %q", code, errs)
	}
	if err := os.MkdirAll(filepath.Join(root, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ATL_REPOS", filepath.Join(root, "empty"))
	if code, _, errs := atl(t, "ls"); code != exitErr || !strings.Contains(errs, "has no git repos in it") {
		t.Errorf("ls, no repos in it: %d %q", code, errs)
	}
	// From atelier.toml.
	t.Setenv("ATL_REPOS", "")
	if err := os.WriteFile(filepath.Join(ws, "atelier.toml"), []byte("repos = \""+filepath.Join(root, "repos")+"\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := atl(t, "ls"); code != 0 {
		t.Errorf("ls, repos in atelier.toml: %d %q", code, errs)
	}
}

// TestWorkspaceNewReposPrompt: atl workspace new without a repos dir (no
// --repos, $ATL_REPOS or devcontainer.json) asks for it on a terminal,
// again after an empty or refused answer; off a terminal it refuses,
// pointing to --repos; the end of input creates nothing.
func TestWorkspaceNewReposPrompt(t *testing.T) {
	root := setup(t)
	wsRoot := os.Getenv("ATL_WORKSPACES")
	t.Setenv("ATL_WORKSPACE", "")
	t.Setenv("ATL_REPOS", "")
	old := promptable
	t.Cleanup(func() { promptable = old })
	tty := false
	promptable = func(io.Reader, io.Writer) bool { return tty }
	run := func(name, input string) (int, string) {
		var out, errb bytes.Buffer
		code := runIn(context.Background(), []string{"workspace", "new", name, "--agents", "claude"}, strings.NewReader(input), &out, &errb)
		return code, errb.String()
	}
	if code, errs := run("off", ""); code != exitErr || !strings.Contains(errs, "repos dir not set: pass --repos DIR") {
		t.Errorf("off a terminal: %d %q", code, errs)
	}
	tty = true
	repos := filepath.Join(root, "repos")
	code, errs := run("on", "\n"+filepath.Join(root, "nope")+"\n"+repos+"\n")
	if code != 0 {
		t.Fatalf("on a terminal: %d %s", code, errs)
	}
	for _, want := range []string{"Workspace on: where are your git repos?", "there is no default", "A repos dir is needed (Ctrl-C cancels).",
		filepath.Join(root, "nope") + " does not exist", "Found 1 git repo(s) in " + repos + ": api"} {
		if !strings.Contains(errs, want) {
			t.Errorf("no %q in\n%s", want, errs)
		}
	}
	if c, err := workspace.ReadConfig(filepath.Join(wsRoot, "on")); err != nil || c.Repos != repos {
		t.Errorf("atelier.toml repos %q, %v", c.Repos, err)
	}
	for _, input := range []string{"", "\n", filepath.Join(root, "nope")} {
		if code, errs := run("eof", input); code == 0 || !strings.Contains(errs, "workspace eof not created") {
			t.Errorf("%q: %d %s", input, code, errs)
		}
		if _, err := os.Stat(filepath.Join(wsRoot, "eof")); err == nil {
			t.Fatalf("%q: created", input)
		}
	}
}

// TestAskReposDirCancel: Ctrl-C (the context done) ends the repos
// question at once, though the read is still blocked.
func TestAskReposDirCancel(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	done := make(chan error, 1)
	var w strings.Builder
	go func() {
		_, err := askReposDir(ctx, bufio.NewReader(pr), &w, "x", func(string) (string, []string, error) { return "", nil, errors.New("no") })
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the cancel was ignored")
	}
}

// TestAskRepos: before the TUI, a workspace without a usable repos dir
// gets the repos prompt; what it saves is in atelier.toml and set for atl
// (and what it starts); leaving it quits atl; with one, no prompt.
func TestAskRepos(t *testing.T) {
	root := setup(t)
	ws := filepath.Join(root, "ws")
	old := runReposPrompt
	t.Cleanup(func() { runReposPrompt = old })
	var got tui.ReposPrompt
	answer := ""
	runReposPrompt = func(_ context.Context, p tui.ReposPrompt) (string, error) {
		got = p
		if answer == "" {
			return "", nil
		}
		abs, _, err := p.Validate(answer)
		if err != nil {
			return "", err
		}
		return abs, p.Save(abs)
	}
	newCLI := func() *cli {
		c := &cli{stdout: io.Discard, stderr: io.Discard}
		if err := c.applyWorkspace(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(c.ws.Undo)
		return c
	}
	// Set: no prompt.
	if ok, err := newCLI().askRepos(context.Background()); !ok || err != nil || got.Validate != nil {
		t.Fatalf("set: %v %v %+v", ok, err, got)
	}
	t.Setenv("ATL_REPOS", "")
	// Left: atl quits, nothing saved.
	if ok, err := newCLI().askRepos(context.Background()); ok || err != nil ||
		got.Reason != "repos dir not set: set repos in "+filepath.Join(ws, "atelier.toml")+" or $ATL_REPOS" || got.Workspace != "ws" {
		t.Fatalf("left: %v %v %+v", ok, err, got)
	}
	if c, _ := workspace.ReadConfig(ws); c.Repos != "" {
		t.Errorf("saved %q after leaving", c.Repos)
	}
	answer = filepath.Join(root, "repos")
	c := newCLI()
	if ok, err := c.askRepos(context.Background()); !ok || err != nil {
		t.Fatalf("answered: %v %v", ok, err)
	}
	if cfg, err := workspace.ReadConfig(ws); err != nil || cfg.Repos != answer {
		t.Errorf("atelier.toml repos %q, %v", cfg.Repos, err)
	}
	if os.Getenv("ATL_REPOS") != answer || !workspace.AtlSet("ATL_REPOS") {
		t.Errorf("$ATL_REPOS %q (atl's %v)", os.Getenv("ATL_REPOS"), workspace.AtlSet("ATL_REPOS"))
	}
}
