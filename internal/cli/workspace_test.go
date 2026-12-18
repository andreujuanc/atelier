package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/andreujuanc/atelier/internal/app"
	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/tmux"
	"github.com/andreujuanc/atelier/internal/workspace"
)

// TestWorkspaces: atl workspace new/list/open, selecting a workspace by
// --workspace, $ATL_WORKSPACE and the current directory, and what atl says
// when none is selected.
func TestWorkspaces(t *testing.T) {
	root := setup(t)
	wsRoot := os.Getenv("ATL_WORKSPACES")
	t.Setenv("ATL_WORKSPACE", "")

	// No workspaces yet.
	if code, _, errs := atl(t, "ls"); code != exitErr || !strings.Contains(errs, "none yet") ||
		!strings.Contains(errs, "atl workspace new <name>") {
		t.Errorf("ls, no workspaces: %d %q", code, errs)
	}
	if code, out, errs := atl(t, "workspace", "list"); code != 0 || out != "" || !strings.Contains(errs, "no workspaces in "+wsRoot) {
		t.Errorf("list, none: %d %q %q", code, out, errs)
	}
	if code, out, _ := atl(t, "workspace", "list", "--json"); code != 0 || strings.TrimSpace(out) != "[]" {
		t.Errorf("list --json, none: %d %q", code, out)
	}

	// new: atelier.toml and the dirs; settings not given come from the
	// environment ($ATL_REPOS here).
	code, out, errs := atl(t, "workspace", "new", "a", "--image", "img-a", "--mount", "~/.npmrc")
	if code != 0 || out != "a\t"+filepath.Join(wsRoot, "a")+"\n" {
		t.Fatalf("new a: %d %q %q", code, out, errs)
	}
	toml, _ := os.ReadFile(filepath.Join(wsRoot, "a", "atelier.toml"))
	for _, want := range []string{`repos = "` + filepath.Join(root, "repos") + `"`, `image = "img-a"`, `mounts = ["~/.npmrc"]`} {
		if !strings.Contains(string(toml), want) {
			t.Errorf("atelier.toml lacks %s:\n%s", want, toml)
		}
	}
	for _, d := range []string{"tasks", "data", "config", "state"} {
		if _, err := os.Stat(filepath.Join(wsRoot, "a", d)); err != nil {
			t.Error(err)
		}
	}
	if code, _, errs := atl(t, "workspace", "new", "b"); code != 0 {
		t.Fatalf("new b: %d %s", code, errs)
	}
	if code, _, errs := atl(t, "workspace", "new", "a"); code != exitErr || !strings.Contains(errs, "already exists") {
		t.Errorf("new a again: %d %q", code, errs)
	}
	if code, _, _ := atl(t, "workspace", "new", "Bad"); code != exitUsage {
		t.Errorf("new Bad: %d", code)
	}
	// A directory without atelier.toml: listed, and selecting it says how
	// to adopt it.
	if err := os.MkdirAll(filepath.Join(wsRoot, "old", "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := atl(t, "-w", "old", "ls"); code != exitErr || !strings.Contains(errs, "atl workspace new old") {
		t.Errorf("ls in old: %d %q", code, errs)
	}

	// None selected: one line naming the ways and the workspaces.
	code, out, errs = atl(t, "ls")
	if code != exitErr || out != "" || strings.Count(strings.TrimSpace(errs), "\n") != 0 ||
		!strings.Contains(errs, "--workspace <name>") || !strings.Contains(errs, "cd $ATL_WORKSPACES/<name>") ||
		!strings.Contains(errs, "workspaces: a, b") {
		t.Errorf("ls, none selected: %d %q %q", code, out, errs)
	}
	// doctor reports it and still checks the tools.
	code, out, _ = atl(t, "doctor")
	if code != exitErr || doctorLevel(out, "workspace") != "FAIL" || doctorLevel(out, "git") == "" || doctorLevel(out, "database") != "" {
		t.Errorf("doctor, none selected: %d\n%s", code, out)
	}
	// With the sandbox on, also the host's side of it; nothing of a workspace's.
	t.Setenv("ATL_SANDBOX", "docker")
	t.Setenv("DOCKER_HOST", "unix:///nonexistent/docker.sock")
	_, out, _ = atl(t, "doctor")
	if doctorLevel(out, "sandbox") != "ok" || doctorLevel(out, "docker daemon") != "FAIL" || doctorLevel(out, "claude token") != "" {
		t.Errorf("doctor, none selected, sandbox on:\n%s", out)
	}
	t.Setenv("ATL_SANDBOX", "off")
	// help needs none; neither does atl alone off a terminal (the help).
	if code, out, _ := atl(t); code != 0 || !strings.Contains(out, "--workspace") || !strings.Contains(out, "workspace") {
		t.Errorf("atl: %d\n%s", code, out)
	}

	// --workspace, and the settings' sources in doctor.
	if code, _, errs := atl(t, "-w", "b", "new", "in b", "--repo", "api", "--no-fetch"); code != 0 {
		t.Fatalf("new in b: %d %s", code, errs)
	}
	_, out, _ = atl(t, "--workspace", "a", "doctor")
	for name, want := range map[string]string{
		"workspace":     "a: " + filepath.Join(wsRoot, "a") + " (from --workspace)",
		"sandbox.image": "$ATL_SANDBOX_IMAGE = img-a (atelier.toml)",
		"tmux_socket":   "$ATL_TMUX_SOCKET = " + os.Getenv("ATL_TMUX_SOCKET") + " (env)",
		"git_config":    "(env)",
		"database":      filepath.Join(wsRoot, "a", "data", "atelier.db"),
	} {
		if !strings.Contains(out, want) || doctorLevel(out, name) != "ok" {
			t.Errorf("doctor -w a: %s lacks %q:\n%s", name, want, out)
		}
	}
	if v := os.Getenv("ATL_SANDBOX_IMAGE"); v != "" {
		t.Errorf("$ATL_SANDBOX_IMAGE = %q after the run", v)
	}
	if _, out, _ := atl(t, "-w", "a", "ls"); strings.Contains(out, "in-b") {
		t.Errorf("a has b's task:\n%s", out)
	}
	// $ATL_WORKSPACE: a name or a path.
	t.Setenv("ATL_WORKSPACE", "b")
	if _, out, _ := atl(t, "ls"); !strings.Contains(out, "in-b") {
		t.Errorf("ls with $ATL_WORKSPACE=b:\n%s", out)
	}
	t.Setenv("ATL_WORKSPACE", filepath.Join(wsRoot, "a"))
	if _, out, _ := atl(t, "ls"); strings.Contains(out, "in-b") {
		t.Errorf("ls with $ATL_WORKSPACE a path:\n%s", out)
	}
	// The flag wins over it.
	if _, out, _ := atl(t, "-w", "b", "ls"); !strings.Contains(out, "in-b") {
		t.Errorf("ls -w b with $ATL_WORKSPACE=a:\n%s", out)
	}
	t.Setenv("ATL_WORKSPACE", "")
	// The current directory, inside the workspace.
	t.Chdir(filepath.Join(wsRoot, "b", "data"))
	if code, out, errs := atl(t, "ls"); code != 0 || !strings.Contains(out, "in-b") {
		t.Errorf("ls in b's dir: %d %q %q", code, out, errs)
	}

	// list: the name and the path, the current one marked, a directory
	// without atelier.toml marked not adopted; no counts.
	code, out, _ = atl(t, "workspace", "list")
	want := "  a    " + filepath.Join(wsRoot, "a") + "\n* b    " + filepath.Join(wsRoot, "b") + "\n  old  " + filepath.Join(wsRoot, "old") + "  not adopted (no atelier.toml)\n"
	if code != 0 || out != want {
		t.Errorf("list:\n%s\nwant:\n%s", out, want)
	}
	code, out, _ = atl(t, "workspace", "list", "--json")
	var list []jsonWorkspace
	if err := json.Unmarshal([]byte(out), &list); code != 0 || err != nil || len(list) != 3 {
		t.Fatalf("list --json: %d %v\n%s", code, err, out)
	}
	if w := list[1]; w != (jsonWorkspace{Name: "b", Path: filepath.Join(wsRoot, "b"), Adopted: true, Current: true}) {
		t.Errorf("b: %+v", w)
	}
	if w := list[2]; w.Name != "old" || w.Adopted || w.Current {
		t.Errorf("old: %+v", w)
	}
	if strings.Contains(out, "open") || strings.Contains(out, "waiting") {
		t.Errorf("counts in --json:\n%s", out)
	}

	// open: the workspace must exist; the TUI needs a terminal.
	if code, _, errs := atl(t, "workspace", "open", "nope"); code != exitErr || !strings.Contains(errs, "atl workspace new nope") {
		t.Errorf("open nope: %d %q", code, errs)
	}
	if code, _, errs := atl(t, "workspace", "open", "a"); code != exitErr || !strings.Contains(errs, "needs a terminal") {
		t.Errorf("open a: %d %q", code, errs)
	}
	if code, _, _ := atl(t, "-w", "b", "workspace", "open", "a"); code != exitUsage {
		t.Errorf("open a -w b: %d", code)
	}
}

// wsEnv is setup without the ATL_* values it exports, so that the
// workspace's own (atelier.toml, defaults) apply; tmux servers it names go
// under the test's dir. It returns setup's root and the workspaces root.
func wsEnv(t *testing.T) (string, string) {
	root := setup(t)
	for _, k := range []string{"ATL_WORKSPACE", "ATL_WORKSPACE_VARS", "ATL_TMUX_SOCKET", "ATL_REPOS", "ATL_TASKS",
		"ATL_SANDBOX_IMAGE", "ATL_SANDBOX_MOUNTS", "ATL_SANDBOX_CONTEXT", "ATL_SANDBOX_REGISTRIES", "ATL_CONTEXT", "ATL_HARNESS"} {
		t.Setenv(k, "")
	}
	t.Setenv("TMUX_TMPDIR", filepath.Join(root, "t"))
	if err := os.MkdirAll(filepath.Join(root, "t"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	return root, os.Getenv("ATL_WORKSPACES")
}

// doctorDetail returns the detail of doctor's check name.
func doctorDetail(out, name string) string {
	for _, line := range strings.Split(out, "\n") {
		if f := strings.Fields(line); len(f) >= 2 && f[1] == name {
			return strings.Join(f[2:], " ")
		}
	}
	return ""
}

// TestWorkspaceSettings: the settings come from atelier.toml and the
// defaults (a tmux server per workspace); what atl set for one workspace
// is not taken for the user's by an atl it starts for another, follows
// atelier.toml, and a value the user set wins; atl workspace new takes
// only the user's values.
func TestWorkspaceSettings(t *testing.T) {
	root, wsRoot := wsEnv(t)
	repos := filepath.Join(root, "repos")
	if code, _, errs := atl(t, "workspace", "new", "a", "--repos", repos); code != 0 {
		t.Fatalf("new a: %d %s", code, errs)
	}
	if code, _, errs := atl(t, "workspace", "new", "b", "--repos", repos); code != 0 {
		t.Fatalf("new b: %d %s", code, errs)
	}
	a, b := filepath.Join(wsRoot, "a"), filepath.Join(wsRoot, "b")
	if toml, _ := os.ReadFile(filepath.Join(a, "atelier.toml")); !strings.Contains(string(toml), `repos = "`+repos+`"`) {
		t.Errorf("atelier.toml lacks the repos given:\n%s", toml)
	}
	writeTOML := func(dir, s string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "atelier.toml"), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeTOML(b, "repos = \""+filepath.Join(root, "repos")+"\"\ncontext = \"ctx-b\"\n[sandbox]\nmounts = [\"~/.npmrc\"]\n")

	_, out, _ := atl(t, "-w", "a", "doctor")
	for name, want := range map[string]string{
		"tmux_socket": "$ATL_TMUX_SOCKET = atl-a (default)",
		"repos":       "$ATL_REPOS = " + repos + " (atelier.toml)",
		"context":     "$ATL_CONTEXT unset",
	} {
		if want != "" && doctorDetail(out, name) != want {
			t.Errorf("doctor -w a: %s = %q, want %q\n%s", name, doctorDetail(out, name), want, out)
		}
	}
	if !strings.Contains(out, filepath.Join(a, "tasks")) {
		t.Errorf("doctor -w a: tasks dir not a's:\n%s", out)
	}
	_, out, _ = atl(t, "-w", "b", "doctor")
	if d := doctorDetail(out, "context"); d != "$ATL_CONTEXT = 5 bytes (atelier.toml)" {
		t.Errorf("doctor -w b: context %q", d)
	}
	if d := doctorDetail(out, "repos"); d != "$ATL_REPOS = "+filepath.Join(root, "repos")+" (atelier.toml)" {
		t.Errorf("doctor -w b: repos %q", d)
	}

	// The tmux server is the workspace's: a session goes to atl-b.
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\n[ \"$1\" = --version ] && exec echo stub\nexec sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	if code, _, errs := atl(t, "-w", "b", "new", "x", "--repo", "api", "--no-fetch"); code != 0 {
		t.Fatalf("new x: %d %s", code, errs)
	}
	if code, _, errs := atl(t, "-w", "b", "session", "x"); code != 0 {
		t.Fatalf("session x: %d %s", code, errs)
	}
	sb := &tmux.Client{Socket: "atl-b"}
	t.Cleanup(func() { _ = exec.Command("tmux", "-L", "atl-b", "kill-server").Run() })
	if !sb.HasSession(context.Background(), tmux.SessionName("x")) {
		t.Error("no session atl-x on tmux server atl-b")
	}

	// An atl started from b's (what atl b sets in its environment, and
	// gives everything it starts).
	wb, err := workspace.Load(b)
	if err != nil {
		t.Fatal(err)
	}
	ap, err := workspace.Apply(wb, workspace.ByFlag)
	if err != nil {
		t.Fatal(err)
	}
	defer ap.Undo()
	// ... for a: b's values are not the user's.
	_, out, _ = atl(t, "-w", "a", "doctor")
	for name, want := range map[string]string{
		"tmux_socket":    "$ATL_TMUX_SOCKET = atl-a (default)",
		"repos":          "$ATL_REPOS = " + repos + " (atelier.toml)",
		"context":        "$ATL_CONTEXT unset",
		"sandbox.mounts": "$ATL_SANDBOX_MOUNTS unset",
	} {
		if d := doctorDetail(out, name); d != want {
			t.Errorf("-w a from b: %s = %q, want %q", name, d, want)
		}
	}
	// ... nor are they for atl workspace new: its repos dir is not set.
	if code, _, errs := atl(t, "workspace", "new", "c"); code != exitErr || !strings.Contains(errs, "repos dir not set: pass --repos DIR") {
		t.Fatalf("new c without --repos: %d %s", code, errs)
	}
	if code, _, errs := atl(t, "workspace", "new", "c", "--repos", "repos"); code != 0 {
		t.Fatalf("new c: %d %s", code, errs)
	}
	if toml, _ := os.ReadFile(filepath.Join(wsRoot, "c", "atelier.toml")); !strings.Contains(string(toml), `repos = "`+repos+`"`) ||
		strings.Contains(string(toml), "ctx-b") || strings.Contains(string(toml), "npmrc") {
		t.Errorf("new c from b took b's values:\n%s", toml)
	}
	// ... for b itself, after atelier.toml changed: the file's new values.
	writeTOML(b, "context = \"changed\"\n")
	_, out, _ = atl(t, "doctor")
	if d := doctorDetail(out, "context"); d != "$ATL_CONTEXT = 7 bytes (atelier.toml)" {
		t.Errorf("b after an edit: context %q", d)
	}
	if d := doctorDetail(out, "repos"); d != "$ATL_REPOS unset" || !strings.Contains(out, "FAIL  repos dir ") {
		t.Errorf("b after an edit: repos %q\n%s", d, out)
	}
	// A value the user set wins, also when switching.
	t.Setenv("ATL_TMUX_SOCKET", "mine")
	_, out, _ = atl(t, "-w", "a", "doctor")
	if d := doctorDetail(out, "tmux_socket"); d != "$ATL_TMUX_SOCKET = mine (env)" {
		t.Errorf("user's socket: %q", d)
	}
	if os.Getenv("ATL_TMUX_SOCKET") != "mine" {
		t.Error("the user's value was changed")
	}
	t.Setenv("ATL_TMUX_SOCKET", "atl-b")
	// $ATL_WORKSPACE_VARS left over without $ATL_WORKSPACE: still atl's.
	t.Setenv("ATL_WORKSPACE", "")
	_, out, _ = atl(t, "-w", "a", "doctor")
	if d := doctorDetail(out, "tmux_socket"); d != "$ATL_TMUX_SOCKET = atl-a (default)" {
		t.Errorf("leftover vars: %q", d)
	}
}

// TestWorkspaceAdoptTmux: adopting a directory that has a database (a
// box's workspace). In that box ($ATL_WORKSPACE is the directory) while
// $ATL_TMUX_SOCKET is unset it keeps the sessions on tmux's default
// server; on the host it needs the repos and refuses without them.
func TestWorkspaceAdoptTmux(t *testing.T) {
	root, wsRoot := wsEnv(t)
	mkdb := func(name string) string {
		dir := filepath.Join(wsRoot, name)
		if err := os.MkdirAll(filepath.Join(dir, "data"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "data", "atelier.db"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	old := mkdb("old")
	t.Setenv("ATL_WORKSPACE", old)
	code, _, errs := atl(t, "workspace", "new", "old", "--repos", filepath.Join(root, "repos"))
	if code != 0 || !strings.Contains(errs, `atl: note: tmux_socket = "default"`) {
		t.Fatalf("new old: %d %q", code, errs)
	}
	if toml, _ := os.ReadFile(filepath.Join(old, "atelier.toml")); !strings.Contains(string(toml), "\ntmux_socket = \"default\"\n") ||
		!strings.Contains(string(toml), "# Remove this line") {
		t.Errorf("atelier.toml:\n%s", toml)
	}
	_, out, _ := atl(t, "-w", "old", "doctor")
	if d := doctorDetail(out, "tmux_socket"); d != "$ATL_TMUX_SOCKET = default (atelier.toml)" {
		t.Errorf("tmux_socket %q", d)
	}
	t.Setenv("ATL_WORKSPACE", "")

	// On the host: refused without the repos, nothing written.
	host := mkdb("host")
	code, out, errs = atl(t, "workspace", "new", "host")
	if code != exitErr || out != "" || !strings.Contains(errs, "atl workspace new host --repos DIR [--mount PATH]...") ||
		!strings.Contains(errs, `"Moving from a devcontainer box" in atelier's docs/workspaces.md`) {
		t.Errorf("new host, no repos: %d %q %q", code, out, errs)
	}
	for _, p := range []string{"atelier.toml", "repos"} {
		if _, err := os.Stat(filepath.Join(host, p)); err == nil {
			t.Errorf("refused adoption made %s", p)
		}
	}
	repos := filepath.Join(wsRoot, "..", "box-repos")
	git(t, root, "init", "-q", filepath.Join(repos, "app"))
	if code, _, errs := atl(t, "workspace", "new", "host", "--repos", repos, "--mount", "/etc/hosts"); code != 0 ||
		!strings.HasPrefix(errs, "atl: repos = ~/box-repos (from --repos)\natl: sandbox.mounts = /etc/hosts (from --mount)\n\nNext steps:\n") {
		t.Fatalf("new host --repos: %d %q", code, errs)
	}
	toml, _ := os.ReadFile(filepath.Join(host, "atelier.toml"))
	if strings.Contains(string(toml), "tmux_socket") || !strings.Contains(string(toml), `repos = "`+filepath.Clean(repos)+`"`) ||
		!strings.Contains(string(toml), `mounts = ["/etc/hosts"]`) {
		t.Errorf("host atelier.toml:\n%s", toml)
	}
	// $ATL_REPOS set by the user counts as given.
	mkdb("host2")
	t.Setenv("ATL_REPOS", repos)
	if code, _, errs := atl(t, "workspace", "new", "host2"); code != 0 || !strings.HasPrefix(errs, "atl: repos = ~/box-repos (from $ATL_REPOS)\n\nNext steps:\n") {
		t.Errorf("new host2 with $ATL_REPOS: %d %q", code, errs)
	}
	t.Setenv("ATL_REPOS", "")

	// A new workspace (no database) gets its own server.
	if code, _, errs := atl(t, "workspace", "new", "fresh", "--repos", repos); code != 0 || !strings.HasPrefix(errs, "atl: repos = ~/box-repos (from --repos)\n\nNext steps:\n") {
		t.Errorf("new fresh: %d %q", code, errs)
	}
	if toml, _ := os.ReadFile(filepath.Join(wsRoot, "fresh", "atelier.toml")); strings.Contains(string(toml), "tmux_socket") {
		t.Errorf("fresh atelier.toml:\n%s", toml)
	}
}

// TestNoWorkspaceToken: atl token needs a workspace (its token file is
// the workspace's) and says so; it writes nothing.
func TestNoWorkspaceToken(t *testing.T) {
	root, _ := wsEnv(t)
	for _, args := range [][]string{{"token", "--paste"}, {"token"}} {
		code, out, errs := atl(t, args...)
		if code != exitErr || out != "" || !strings.Contains(errs, "no workspace selected") {
			t.Errorf("%v: %d %q %q", args, code, out, errs)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "-run")); !os.IsNotExist(err) {
		t.Errorf("token wrote in the current directory: %v", err)
	}
	code, out, _ := atl(t, "doctor")
	if code != exitErr || doctorLevel(out, "workspace") != "FAIL" || doctorLevel(out, "tmux") == "" {
		t.Errorf("doctor: %d\n%s", code, out)
	}
}

// TestWorkspaceSelectorRouting: off a terminal, atl with no workspace
// selected still shows the help, and atl workspace open without a name
// (the selector) says it needs a terminal, whatever $ATL_WORKSPACE says.
func TestWorkspaceSelectorRouting(t *testing.T) {
	root, wsRoot := wsEnv(t)
	if code, _, errs := atl(t, "workspace", "new", "a", "--repos", filepath.Join(root, "repos")); code != 0 {
		t.Fatalf("new a: %d %s", code, errs)
	}
	if code, out, errs := atl(t); code != 0 || !strings.Contains(out, "Usage:") || errs != "" {
		t.Errorf("atl, none selected: %d %q %q", code, out, errs)
	}
	for _, env := range []string{"", "a"} {
		t.Setenv("ATL_WORKSPACE", env)
		code, out, errs := atl(t, "workspace", "open")
		if code != exitErr || out != "" || !strings.Contains(errs, "shows the workspace selector, which needs a terminal") ||
			!strings.Contains(errs, "atl workspace open <name>") {
			t.Errorf("open, $ATL_WORKSPACE=%q: %d %q %q", env, code, out, errs)
		}
	}
	t.Setenv("ATL_WORKSPACE", "")
	// With --workspace and no name: that workspace (here: no terminal).
	if code, _, errs := atl(t, "-w", "a", "workspace", "open"); code != exitErr || !strings.Contains(errs, "atl workspace open needs a terminal") {
		t.Errorf("-w a workspace open: %d %q", code, errs)
	}
	if code, _, _ := atl(t, "workspace", "open", "a", "b"); code != exitUsage {
		t.Errorf("open a b: %d", code)
	}
	if _, err := os.Stat(filepath.Join(wsRoot, ".last")); !os.IsNotExist(err) {
		t.Errorf(".last written without a TUI: %v", err)
	}
}

// TestReexec: opening the selector's choice re-executes atl as
// `atl --workspace <name>` in the environment atl started with, not the
// one a workspace was applied to.
func TestReexec(t *testing.T) {
	root, wsRoot := wsEnv(t)
	if code, _, errs := atl(t, "workspace", "new", "a", "--repos", filepath.Join(root, "repos")); code != 0 {
		t.Fatalf("new a: %d %s", code, errs)
	}
	var gotBin string
	var gotArgv, gotEnv []string
	old := execProcess
	t.Cleanup(func() { execProcess = old })
	execProcess = func(bin string, argv, env []string) error {
		gotBin, gotArgv, gotEnv = bin, argv, env
		return nil
	}
	t.Setenv("ATL_BIN", "/opt/atl")

	// The snapshot is taken at the first Apply of the process: forget the
	// one an earlier test took.
	workspace.ResetOriginalEnv()
	t.Cleanup(workspace.ResetOriginalEnv)
	before := os.Environ()
	ws, err := workspace.Load(filepath.Join(wsRoot, "a"))
	if err != nil {
		t.Fatal(err)
	}
	ap, err := workspace.Apply(ws, workspace.ByFlag)
	if err != nil {
		t.Fatal(err)
	}
	defer ap.Undo()
	if os.Getenv("ATL_WORKSPACE") != ws.Dir {
		t.Fatalf("not applied: $ATL_WORKSPACE = %q", os.Getenv("ATL_WORKSPACE"))
	}
	c := &cli{}
	if err := c.openChosen("beta"); err != nil {
		t.Fatal(err)
	}
	if gotBin != "/opt/atl" || strings.Join(gotArgv, " ") != "/opt/atl --workspace beta" {
		t.Errorf("exec %q %q", gotBin, gotArgv)
	}
	if !slices.Equal(gotEnv, before) {
		t.Errorf("exec environment is not the one before Apply:\n got %q\nwant %q", gotEnv, before)
	}

	execProcess = func(string, []string, []string) error { return os.ErrPermission }
	if err := c.reexec("workspace", "open"); err == nil || !strings.Contains(err.Error(), "run /opt/atl workspace open") {
		t.Errorf("failed exec: %v", err)
	}
}

// TestWorkspaceAdoptDevcontainer: atl workspace new adopts a box's
// workspace (it has a database) on the host without flags when its
// .devcontainer/devcontainer.json names the repos, says what it took from
// where and what it skipped, and leaves .devcontainer/ in place; a flag
// wins over it.
func TestWorkspaceAdoptDevcontainer(t *testing.T) {
	_, wsRoot := wsEnv(t)
	home := os.Getenv("HOME")
	git(t, home, "init", "-q", filepath.Join(home, "src", "work", "app"))
	dir := filepath.Join(wsRoot, "work")
	for _, d := range []string{"data", ".devcontainer"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "data", "atelier.db"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	dc := `{
  // the box
  "mounts": ["source=` + dir + `/gitconfig,target=/home/node/.gitconfig,type=bind,readonly"],
  "containerEnv": {
    "ATL_REPOS": "${localEnv:HOME}/src/work",
    "ATL_SANDBOX_MOUNTS": "${localEnv:HOME}/.work.npmrc",
    "ATL_SANDBOX_IMAGE": "work-task",
    "CLAUDE_CODE_OAUTH_TOKEN": "not-for-the-file",
  },
}`
	if err := os.WriteFile(filepath.Join(dir, ".devcontainer", "devcontainer.json"), []byte(dc), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, errs := atl(t, "workspace", "new", "work", "--image", "flag-task")
	if code != 0 || out != "work\t"+dir+"\n" {
		t.Fatalf("new work: %d %q %q", code, out, errs)
	}
	for _, want := range []string{
		"atl: repos = ~/src/work (from .devcontainer/devcontainer.json)\n",
		"atl: sandbox.image = flag-task (from --image)\n",
		"atl: sandbox.mounts = ~/.work.npmrc (from .devcontainer/devcontainer.json)\n",
		"atl: skipped CLAUDE_CODE_OAUTH_TOKEN: a secret",
		"which git_config already defaults to",
	} {
		if !strings.Contains(errs, want) {
			t.Errorf("output lacks %q:\n%s", want, errs)
		}
	}
	if strings.Contains(errs, "not-for-the-file") {
		t.Errorf("a secret printed:\n%s", errs)
	}
	toml, _ := os.ReadFile(filepath.Join(dir, "atelier.toml"))
	for _, want := range []string{`repos = "` + filepath.Join(home, "src", "work") + `"`, `image = "flag-task"`,
		`mounts = ["` + filepath.Join(home, ".work.npmrc") + `"]`} {
		if !strings.Contains(string(toml), want) {
			t.Errorf("atelier.toml lacks %s:\n%s", want, toml)
		}
	}
	if strings.Contains(string(toml), "not-for-the-file") || strings.Contains(string(toml), "git_config") || strings.Contains(string(toml), "tmux_socket") {
		t.Errorf("atelier.toml:\n%s", toml)
	}
	if _, err := os.Stat(filepath.Join(dir, ".devcontainer", "devcontainer.json")); err != nil {
		t.Errorf(".devcontainer/: %v", err)
	}
	_, out, _ = atl(t, "-w", "work", "doctor")
	if d := doctorDetail(out, "tmux_socket"); d != "$ATL_TMUX_SOCKET = atl-work (default)" {
		t.Errorf("tmux_socket %q", d)
	}
}

// The task image is never asked in tests (no Docker): as when it does not
// answer, unless a test says otherwise (stubImage).
func init() {
	imageAgents = func(context.Context, string) (app.ImageInfo, error) {
		return app.ImageInfo{}, errors.New("no docker in tests")
	}
}

// stubImage makes the task image have agents (built when not nil).
func stubImage(t *testing.T, agents []harness.Name, custom bool) {
	old := imageAgents
	t.Cleanup(func() { imageAgents = old })
	imageAgents = func(context.Context, string) (app.ImageInfo, error) {
		return app.ImageInfo{Present: agents != nil, Agents: agents, Custom: custom}, nil
	}
}

// TestWorkspaceNewNextSteps: atl workspace new prints, after what it
// wrote, the commands that set the workspace up for its agents (--agents,
// else the --harness one, else those of the task image, else claude),
// never asking without a terminal, and records the agents chosen.
func TestWorkspaceNewNextSteps(t *testing.T) {
	setup(t)
	wsRoot := os.Getenv("ATL_WORKSPACES")
	t.Setenv("ATL_WORKSPACE", "")
	t.Setenv("ATL_SANDBOX", "")
	os.Unsetenv("ATL_SANDBOX")
	recorded := func(name string) []harness.Name {
		c, _ := workspace.ReadConfig(filepath.Join(wsRoot, name))
		return c.Enabled()
	}

	code, out, errs := atl(t, "workspace", "new", "both", "--agents", "claude,agy", "--harness", "agy")
	if code != 0 || out != "both\t"+filepath.Join(wsRoot, "both")+"\n" {
		t.Fatalf("new both: %d %q %q", code, out, errs)
	}
	for _, want := range []string{"atl: harness = antigravity (from --harness)\n", "\nNext steps:\n",
		"  1. atl -w both image build ", "# its own task image atelier-task-both, with claude,antigravity",
		"  2. atl -w both harness login claude ", "  3. atl -w both harness login antigravity ", "# Antigravity's Google login for task sessions (once)",
		"  4. atl -w both ", "g shows what is left to set up"} {
		if !strings.Contains(errs, want) {
			t.Errorf("both: no %q in\n%s", want, errs)
		}
	}
	if cfg, err := workspace.ReadConfig(filepath.Join(wsRoot, "both")); err != nil || cfg.Harness != "antigravity" {
		t.Errorf("both: harness %q, %v", cfg.Harness, err)
	}
	if got := recorded("both"); !slices.Equal(got, []harness.Name{harness.Claude, harness.Antigravity}) {
		t.Errorf("both: recorded %v", got)
	}

	// --agents only: no harness written; no Claude Code token step without it, Antigravity's login instead.
	code, _, errs = atl(t, "workspace", "new", "agy-only", "--agents", "antigravity")
	if code != 0 || !strings.Contains(errs, "image build ") || !strings.Contains(errs, "with antigravity\n") || strings.Contains(errs, "Claude Code's login") || !strings.Contains(errs, "agy-only harness login antigravity ") ||
		strings.Contains(errs, "harness =") || strings.Contains(errs, "GEMINI_API_KEY") {
		t.Errorf("agy-only: %d\n%s", code, errs)
	}
	// --harness only: its agent.
	if code, _, errs = atl(t, "workspace", "new", "cc", "--harness", "claude-code"); code != 0 ||
		!strings.Contains(errs, "with claude\n") || !strings.Contains(errs, "atl -w cc harness login claude") || strings.Contains(errs, "GEMINI") ||
		!slices.Equal(recorded("cc"), []harness.Name{harness.Claude}) {
		t.Errorf("cc: %d\n%s", code, errs)
	}
	// Neither, no terminal: no question; Claude Code, saying how to add
	// Antigravity; nothing recorded.
	if code, _, errs = atl(t, "workspace", "new", "plain"); code != 0 || strings.Contains(errs, "Choose") ||
		!strings.Contains(errs, "with claude (atl harness add antigravity for Antigravity too)") ||
		recorded("plain") != nil {
		t.Errorf("plain: %d\n%s", code, errs)
	}
	// Refused before anything is written.
	for _, c := range [][]string{{"--agents", "gemini"}, {"--agents", ","}, {"--agents", "claude", "--harness", "antigravity"}, {"--harness", "x"}} {
		code, _, errs := atl(t, append([]string{"workspace", "new", "bad"}, c...)...)
		if code != exitUsage {
			t.Errorf("%v: %d %q", c, code, errs)
		}
		if _, err := os.Stat(filepath.Join(wsRoot, "bad")); err == nil {
			t.Fatalf("%v: created", c)
		}
	}

	// The shared image has both: a Claude-only workspace's own image gets
	// only what it chose (its tables); without a choice, what the shared one
	// has (the first build moves it).
	stubImage(t, []harness.Name{harness.Claude, harness.Antigravity}, false)
	if code, _, errs = atl(t, "workspace", "new", "second", "--agents", "claude"); code != 0 ||
		!strings.Contains(errs, "# its own task image atelier-task-second, with claude\n") || strings.Contains(errs, "GEMINI") ||
		!slices.Equal(recorded("second"), []harness.Name{harness.Claude}) {
		t.Errorf("second: %d\n%s", code, errs)
	}
	if code, _, errs = atl(t, "workspace", "new", "third"); code != 0 ||
		!strings.Contains(errs, "with claude,antigravity\n") || strings.Contains(errs, "for Antigravity too") {
		t.Errorf("third: %d\n%s", code, errs)
	}
	// Its own image: only what it chose.
	if code, _, errs = atl(t, "workspace", "new", "own", "--image", "corp/dev", "--agents", "claude"); code != 0 ||
		!strings.Contains(errs, "image build --agents claude ") || !strings.Contains(errs, "# the task image ([sandbox] image): what task sessions run in") {
		t.Errorf("own: %d\n%s", code, errs)
	}
	// A custom image: not atl's to build.
	stubImage(t, []harness.Name{harness.Claude}, true)
	if code, _, errs = atl(t, "workspace", "new", "cust", "--image", "corp/dev", "--agents", "claude"); code != 0 ||
		strings.Contains(errs, "image build") || !strings.Contains(errs, "custom image corp/dev: atl doesn't build it; it needs claude") {
		t.Errorf("cust: %d\n%s", code, errs)
	}

	// The sandbox off: the agent CLIs on PATH, no image, no token.
	t.Setenv("ATL_SANDBOX", "off")
	if code, _, errs = atl(t, "workspace", "new", "host", "--agents", "claude,antigravity"); code != 0 || strings.Contains(errs, "image build") ||
		strings.Contains(errs, "token") || !strings.Contains(errs, "install claude and agy on PATH and log in") {
		t.Errorf("host: %d\n%s", code, errs)
	}
}

// TestWorkspaceNewPrompts: on a terminal, without --agents or --harness,
// atl workspace new asks which agents (image.AskAgents, preselecting
// those of the task image) and, for both, which default; enter takes the
// default, a bad answer asks again, the end of input creates nothing. A
// workspace that would be refused is refused before any question.
func TestWorkspaceNewPrompts(t *testing.T) {
	setup(t)
	wsRoot, repos := os.Getenv("ATL_WORKSPACES"), os.Getenv("ATL_REPOS")
	t.Setenv("ATL_WORKSPACE", "")
	t.Setenv("ATL_SANDBOX", "")
	os.Unsetenv("ATL_SANDBOX")
	old := promptable
	t.Cleanup(func() { promptable = old })
	asked := 0
	promptable = func(io.Reader, io.Writer) bool { asked++; return true }
	run := func(name, input string, flags ...string) (int, string) {
		var out, errb bytes.Buffer
		code := runIn(context.Background(), append([]string{"workspace", "new", name}, flags...), strings.NewReader(input), &out, &errb)
		return code, errb.String()
	}
	for _, c := range []struct {
		name, input, harness string
		agents               []harness.Name
		has, hasNot          []string
	}{
		{"both-agy", "3\n2\n", "antigravity", []harness.Name{harness.Claude, harness.Antigravity}, []string{
			"Workspace both-agy: task sessions run in containers made from its own task image atelier-task-both-agy (once built; until then the shared atelier-task).",
			"Which agent CLIs should the task image have?", "  1) Claude Code (claude)\n  2) Antigravity (agy)\n  3) both\n",
			"Choose 1, 2 or 3 [1]: ", "Default harness, preselected", "  3. no default\n", "Choice [1-3, default 3]: ", "with claude,antigravity\n"}, nil},
		{"both-ask", "3\n\n", "", []harness.Name{harness.Claude, harness.Antigravity}, []string{"with claude,antigravity\n"}, []string{"harness ="}},
		{"dflt", "\n", "", []harness.Name{harness.Claude}, []string{"with claude\n", "harness login claude"}, []string{"Default harness", "for Antigravity too"}},
		{"retry", "9\nx\n2\n", "", []harness.Name{harness.Antigravity}, []string{`"9" is not 1, 2 or 3.`, `"x" is not 1, 2 or 3.`, "with antigravity\n", "harness login antigravity"}, []string{"Claude Code's login"}},
	} {
		code, errs := run(c.name, c.input)
		if code != 0 {
			t.Fatalf("%s: %d %s", c.name, code, errs)
		}
		for _, s := range c.has {
			if !strings.Contains(errs, s) {
				t.Errorf("%s: no %q in\n%s", c.name, s, errs)
			}
		}
		for _, s := range c.hasNot {
			if strings.Contains(errs, s) {
				t.Errorf("%s: %q in\n%s", c.name, s, errs)
			}
		}
		cfg, err := workspace.ReadConfig(filepath.Join(wsRoot, c.name))
		if err != nil || cfg.Harness != c.harness {
			t.Errorf("%s: harness %q, %v", c.name, cfg.Harness, err)
		}
		if got := cfg.Enabled(); !slices.Equal(got, c.agents) {
			t.Errorf("%s: enabled %v", c.name, got)
		}
	}
	// The end of input: nothing created.
	for _, input := range []string{"", "3\n", "9\n"} {
		if code, errs := run("eof", input); code == 0 || !strings.Contains(errs, "not created") {
			t.Errorf("%q: %d %s", input, code, errs)
		}
		if _, err := os.Stat(filepath.Join(wsRoot, "eof")); err == nil {
			t.Fatalf("%q: created", input)
		}
	}
	// Flags given: no question.
	n := asked
	if code, errs := run("flagged", "", "--agents", "claude"); code != 0 || strings.Contains(errs, "Choose") || asked != n {
		t.Errorf("flagged: %d %d %s", code, asked-n, errs)
	}
	if code, errs := run("flagged2", "", "--harness", "agy"); code != 0 || strings.Contains(errs, "Choose") || asked != n {
		t.Errorf("flagged2: %d %s", code, errs)
	}
	// Refused (it exists; a box's workspace without its repos): said
	// before any question, on a terminal or not.
	box := filepath.Join(wsRoot, "box")
	if err := os.MkdirAll(filepath.Join(box, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(box, "data", "atelier.db"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ATL_REPOS", "")
	for _, name := range []string{"both-agy", "box"} {
		for _, tty := range []bool{true, false} {
			promptable = func(io.Reader, io.Writer) bool { asked++; return tty }
			n := asked
			code, errs := run(name, "3\n2\n")
			if code == 0 || strings.Contains(errs, "Which agent") || strings.Contains(errs, "Next steps") || asked != n {
				t.Errorf("%s (tty %v): %d, asked %d\n%s", name, tty, code, asked-n, errs)
			}
		}
	}

	t.Setenv("ATL_REPOS", repos)

	// The shared image has Antigravity: it is preselected.
	promptable = func(io.Reader, io.Writer) bool { return true }
	stubImage(t, []harness.Name{harness.Antigravity}, false)
	if code, errs := run("pre", "\n"); code != 0 || !strings.Contains(errs, "Choose 1, 2 or 3 [2]: ") ||
		!strings.Contains(errs, "atelier-task has Antigravity now.\n") {
		t.Errorf("preselected: %d\n%s", code, errs)
	}
	// The sandbox off: which agents the user will run, no image.
	t.Setenv("ATL_SANDBOX", "off")
	if code, errs := run("hostq", "2\n"); code != 0 || !strings.Contains(errs, "Which agents will you use in workspace hostq? (install them on this machine") ||
		strings.Contains(errs, "task image") || !strings.Contains(errs, "install agy on PATH") {
		t.Errorf("sandbox off: %d\n%s", code, errs)
	}
}

// TestAskNewWorkspaceCancel: Ctrl-C (the context done) ends either
// question at once, even though the read is still blocked.
func TestAskNewWorkspaceCancel(t *testing.T) {
	for _, typed := range []string{"", "3\n"} {
		pr, pw := io.Pipe()
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			if typed != "" {
				pw.Write([]byte(typed))
			}
			time.Sleep(50 * time.Millisecond)
			cancel()
		}()
		done := make(chan error, 1)
		var w strings.Builder
		go func() {
			_, _, err := askNewWorkspace(ctx, pr, &w, stepsFor{name: "x", image: "atelier-task"})
			done <- err
		}()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("%q: %v", typed, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%q: the cancel was ignored", typed)
		}
		pw.Close()
		cancel()
	}
}

func TestNextSteps(t *testing.T) {
	got := nextSteps(stepsFor{name: "w", agents: []harness.Name{harness.Claude}, image: "corp/dev"})
	want := "\nNext steps:\n" +
		"  1. atl -w w image build --agents claude  # the task image ([sandbox] image): what task sessions run in\n" +
		"  2. atl -w w harness login claude         # Claude Code's login for task sessions (once)\n" +
		"  3. atl -w w                              # the TUI; g shows what is left to set up\n"
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}
