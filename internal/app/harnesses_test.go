package app

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/workspace"
)

// TestHarnessState: one state per harness, the same on every surface; not
// installed wins (rebuild needed when the workspace's tables enable it),
// then the legacy image, then not enabled (an own image only), then the
// login.
func TestHarnessState(t *testing.T) {
	for _, c := range []struct {
		enabled, installed, loggedIn, legacy, managed bool
		want                                          HarnessState
	}{
		{true, true, true, false, true, HarnessReady},
		{true, true, false, false, true, HarnessNotLoggedIn},
		{true, false, true, false, true, HarnessRebuildNeeded},
		{false, false, true, false, true, HarnessNotInstalled},
		{true, false, true, false, false, HarnessNotInstalled}, // a custom image: no tables
		{false, true, true, false, true, HarnessNotEnabled},
		{false, true, true, false, false, HarnessReady}, // a custom image has what it has
		{true, true, true, true, true, HarnessLegacy},
		{false, true, false, true, true, HarnessLegacy},
		{true, false, true, true, true, HarnessRebuildNeeded},
	} {
		if got := harnessState(c.enabled, c.installed, c.loggedIn, c.legacy, c.managed); got != c.want {
			t.Errorf("%+v: %q", c, got)
		}
	}
}

// TestCheckManagedImage: atl harness add and rm need the workspace's own
// image: refused with the sandbox off, without a workspace, and for a
// user-managed [sandbox] image.
func TestCheckManagedImage(t *testing.T) {
	t.Setenv("ATL_SANDBOX_IMAGE", "")
	a := wsApp(t, "alpha", "", &imageDocker{})
	if err := a.CheckManagedImage(); err != nil {
		t.Fatalf("own image: %v", err)
	}
	a.Sandbox.Image = "mine:1"
	if _, err := a.EnableHarness(harness.Claude); err == nil || !strings.Contains(err.Error(), "mine:1 is a user-managed image") {
		t.Errorf("custom: %v", err)
	}
	if _, _, err := a.DisableHarness(harness.Claude); err == nil || !strings.Contains(err.Error(), "user-managed image") {
		t.Errorf("custom rm: %v", err)
	}
	a.Sandbox = nil
	if err := a.CheckManagedImage(); err == nil || !strings.Contains(err.Error(), "sandbox is off") {
		t.Errorf("off: %v", err)
	}
	a.Sandbox, a.Workspace = &sandbox.Config{Image: sandbox.DefaultImage}, nil
	if err := a.CheckManagedImage(); err == nil || !strings.Contains(err.Error(), "no workspace") {
		t.Errorf("no workspace: %v", err)
	}
}

// TestDisableHarness: the last harness enabled is not removed; removing
// the default clears it; one not enabled is no change; a default atl
// cannot remove keeps the table too.
func TestDisableHarness(t *testing.T) {
	t.Setenv("ATL_SANDBOX_IMAGE", "")
	a := wsApp(t, "alpha", "harness = \"agy\"\n\n[harnesses.claude]\n\n[harnesses.antigravity]\n", &imageDocker{})
	if removed, cleared, err := a.DisableHarness(harness.Antigravity); err != nil || !removed || !cleared {
		t.Fatalf("rm the default: %v %v %v", removed, cleared, err)
	}
	c, _ := workspace.ReadConfig(a.Workspace.Dir)
	if c.Harness != "" || len(c.Enabled()) != 1 {
		t.Errorf("after rm: %+v", c)
	}
	if removed, _, err := a.DisableHarness(harness.Antigravity); err != nil || removed {
		t.Errorf("rm again: %v %v", removed, err)
	}
	if _, _, err := a.DisableHarness(harness.Claude); err == nil || !strings.Contains(err.Error(), "only harness the workspace enables") {
		t.Errorf("rm the last: %v", err)
	}
	if added, err := a.EnableHarness(harness.Antigravity); err != nil || !added {
		t.Errorf("add: %v %v", added, err)
	}
	if added, err := a.EnableHarness("agy"); err != nil || added {
		t.Errorf("add again (alias): %v %v", added, err)
	}

	// A default atl cannot remove: the table stays too (one rewrite).
	in := "harness = \"\"\"\nagy\"\"\"\n\n[harnesses.claude]\n\n[harnesses.antigravity]\n"
	path := filepath.Join(a.Workspace.Dir, workspace.File)
	if err := os.WriteFile(path, []byte(in), 0o644); err != nil {
		t.Fatal(err)
	}
	if removed, cleared, err := a.DisableHarness(harness.Antigravity); err == nil || removed || cleared {
		t.Errorf("rm, the default by hand: %v %v %v", removed, cleared, err)
	}
	if got, _ := os.ReadFile(path); string(got) != in {
		t.Errorf("rm, the default by hand: changed to %q", got)
	}
}

// TestSetDefaultHarness: set and unset in atelier.toml; $ATL_HARNESS
// overriding it is reported; no workspace is refused.
func TestSetDefaultHarness(t *testing.T) {
	t.Setenv(harness.EnvVar, "")
	a := wsApp(t, "alpha", "[harnesses.claude]\n", &imageDocker{})
	if env, err := a.SetDefaultHarness("antigravity"); err != nil || env {
		t.Fatalf("set: %v %v", env, err)
	}
	if c, _ := workspace.ReadConfig(a.Workspace.Dir); c.Harness != "antigravity" {
		t.Errorf("harness = %q", c.Harness)
	}
	t.Setenv(harness.EnvVar, "claude")
	a.Workspace.Settings = []workspace.Setting{{Key: "harness", Var: harness.EnvVar, Value: "claude", Source: workspace.FromEnv}}
	if env, err := a.SetDefaultHarness(""); err != nil || !env {
		t.Errorf("unset under $ATL_HARNESS: %v %v", env, err)
	}
	if c, _ := workspace.ReadConfig(a.Workspace.Dir); c.Harness != "" {
		t.Errorf("harness = %q after unset", c.Harness)
	}
	a.Workspace = nil
	if _, err := a.SetDefaultHarness("claude"); err == nil || !strings.Contains(err.Error(), "no workspace") {
		t.Errorf("no workspace: %v", err)
	}
}

// TestResumeRemovedHarness: a stopped session of a harness the workspace
// no longer has (atl harness rm) is resumed only after re-adding it, which
// the refusal names.
func TestResumeRemovedHarness(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	t.Setenv("ATL_SANDBOX_IMAGE", "")
	dir := filepath.Join(wsRoot(t), "alpha")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, workspace.File), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	e.app.Sandbox.Image = sandbox.DefaultImage
	e.app.Workspace = &workspace.Applied{Workspace: &workspace.Workspace{Name: "alpha", Dir: dir}}
	task := e.task(t, "boxed", model.StatusActive, true)
	fd.harnesses, fd.imageHarnesses = "claude", "claude"
	stopped := &model.Session{TaskID: task.ID, State: model.StateStopped, ClaudeSessionID: "conv-9", Harness: "antigravity"}
	if err := e.app.Store.CreateSession(ctx, stopped); err != nil {
		t.Fatal(err)
	}
	putAgyConversation(t, e.app.Paths.AgyDir("boxed"), "conv-9")
	_, err := e.app.OpenSession(ctx, "boxed", stopped.ID)
	if err == nil || !strings.Contains(err.Error(), "(image atelier-task-alpha): re-add antigravity to resume the session: `atl -w alpha harness add antigravity`") {
		t.Fatalf("resume of a removed harness: %v", err)
	}
}

// TestHarnessSessions: the sessions of open tasks in a harness: live ones
// (a window), and stopped ones with a conversation to resume; other
// harnesses' and conversation-less ones are not listed.
func TestHarnessSessions(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	task := e.task(t, "t1", model.StatusActive, true)
	live, err := e.app.NewSession(ctx, "t1", "claude")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []*model.Session{
		{TaskID: task.ID, State: model.StateStopped, ClaudeSessionID: "conv-1", Harness: "claude", Name: "old"},
		{TaskID: task.ID, State: model.StateStopped, Harness: "claude", Name: "empty"},
		{TaskID: task.ID, State: model.StateStopped, ClaudeSessionID: "conv-2", Harness: "antigravity", Name: "agy"},
	} {
		if err := e.app.Store.CreateSession(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	l, s, err := e.app.HarnessSessions(ctx, harness.Claude)
	if err != nil || len(l) != 1 || l[0].Task != "t1" || l[0].Session != sessionName(*live) || len(s) != 1 || s[0].String() != "t1/old" {
		t.Errorf("claude: live %v stopped %v, %v", l, s, err)
	}
	if l, s, err := e.app.HarnessSessions(ctx, harness.Antigravity); err != nil || len(l) != 0 || len(s) != 1 || s[0].String() != "t1/agy" {
		t.Errorf("antigravity: live %v stopped %v, %v", l, s, err)
	}
}

// settingsWorkspace applies to e a workspace whose atelier.toml is toml.
func settingsWorkspace(t *testing.T, e *env, toml string) string {
	t.Helper()
	dir := filepath.Join(wsRoot(t), "alpha")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, workspace.File), []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	e.app.Workspace = &workspace.Applied{Workspace: &workspace.Workspace{Name: "alpha", Dir: dir}}
	return dir
}

// TestHarnessSettingsAtLaunch: a session runs with its harness's settings
// as atelier.toml has them at its launch: the model and args after atl's
// own options, env in its environment (under atl's own variables, over the
// project's); an edit applies to the next launch, a resume included.
func TestHarnessSettingsAtLaunch(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	dir := settingsWorkspace(t, e, "[harnesses.claude]\nmodel = \"opus\"\nargs = [\"--verbose\", \"say hi\"]\nenv = { SETTING = \"a b\" }\n")
	e.task(t, "t", model.StatusActive, true, model.TaskRepo{Name: "docs", Mode: model.ModeRO})
	docs := "--add-dir=" + e.app.Paths.RepoPath("docs")

	s, err := e.app.NewSession(ctx, "t", "")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := e.argv(t, s.ID), []string{docs, "--model=opus", "--verbose", "say hi"}; !slices.Equal(got, want) {
		t.Errorf("new session argv %q, want %q", got, want)
	}
	if env := readFile(t, filepath.Join(e.out, "env-"+strconv.FormatInt(s.ID, 10))); !strings.Contains(env, "\nSETTING=a b\n") ||
		!strings.Contains(env, "\nATL_TASK=t\n") {
		t.Errorf("new session env:\n%s", env)
	}

	// Changed while it runs: its next launch, a resume, has the new ones.
	if err := e.app.SetHarnessSettings(ctx, harness.Claude, harness.Settings{Model: "sonnet"}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, workspace.File)); string(b) != "[harnesses.claude]\nmodel = \"sonnet\"\n" {
		t.Errorf("atelier.toml:\n%s", b)
	}
	s.ClaudeSessionID = "cid-1"
	if err := e.app.Store.UpdateSession(ctx, s); err != nil {
		t.Fatal(err)
	}
	if err := e.app.Tmux.KillSession(ctx, "atl-t"); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(e.out, "argv-"+strconv.FormatInt(s.ID, 10)))
	if n, err := e.app.Resume(ctx, "t"); err != nil || n != 1 {
		t.Fatalf("Resume = %d, %v", n, err)
	}
	if got, want := e.argv(t, s.ID), []string{"--resume=cid-1", docs, "--model=sonnet"}; !slices.Equal(got, want) {
		t.Errorf("resumed argv %q, want %q", got, want)
	}
	if env := readFile(t, filepath.Join(e.out, "env-"+strconv.FormatInt(s.ID, 10))); strings.Contains(env, "SETTING=") {
		t.Errorf("resumed env still has the old setting:\n%s", env)
	}

	// A hand-edited file atl would not apply stops the launch, saying why.
	if err := os.WriteFile(filepath.Join(dir, workspace.File), []byte("[harnesses.claude]\nenv = { ATL_TASK = \"x\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := e.app.NewSession(ctx, "t", ""); err == nil || !strings.Contains(err.Error(), "env.ATL_TASK: remove it from") {
		t.Errorf("bad settings: %v", err)
	}
}

// TestHarnessSettingsSandboxed: in the sandbox, env reaches the harness in
// the task container by name (docker exec -e), its value never on the
// window's command line.
func TestHarnessSettingsSandboxed(t *testing.T) {
	e, _ := sandboxEnv(t)
	ctx := context.Background()
	settingsWorkspace(t, e, "[harnesses.claude]\nmodel = \"opus\"\nenv = { SETTING = \"secret-free value\" }\n")
	e.task(t, "boxed", model.StatusActive, true)
	s, err := e.app.NewSession(ctx, "boxed", "")
	if err != nil {
		t.Fatal(err)
	}
	if got := e.argv(t, s.ID); !slices.Equal(got, []string{"--model=opus"}) {
		t.Errorf("argv %q", got)
	}
	if env := readFile(t, filepath.Join(e.out, "env-"+strconv.FormatInt(s.ID, 10))); !strings.Contains(env, "\nSETTING=secret-free value\n") {
		t.Errorf("env:\n%s", env)
	}
	cmd := e.tmux(t, "display-message", "-p", "-t", s.TmuxTarget, "#{pane_start_command}")
	if !strings.Contains(cmd, "-e SETTING ") || strings.Contains(cmd, "secret-free") {
		t.Errorf("window command: %s", cmd)
	}
}

// TestSetHarnessSettings: settings atl would not apply are refused before
// anything is written; with the workspace's own image the harness must be
// enabled (a workspace still on the shared image with no table first gets
// that image's harnesses); without one (a custom image) the table is
// added for an installed harness; no workspace, no settings.
func TestSetHarnessSettings(t *testing.T) {
	ctx := context.Background()
	t.Setenv("ATL_SANDBOX_IMAGE", "")
	own := sandbox.DefaultImage + "-alpha"
	read := func(a *App) string {
		b, _ := os.ReadFile(filepath.Join(a.Workspace.Dir, workspace.File))
		return string(b)
	}
	f := &imageDocker{images: map[string]string{own: "sha256:own"}, probe: "claude\n"}
	a := wsApp(t, "alpha", "[harnesses.claude]\n", f)
	if err := a.SetHarnessSettings(ctx, harness.Claude, harness.Settings{Env: map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "x"}}); err == nil ||
		!strings.Contains(err.Error(), "never holds secrets") || read(a) != "[harnesses.claude]\n" {
		t.Errorf("secret: %v\n%s", err, read(a))
	}
	if err := a.SetHarnessSettings(ctx, harness.Antigravity, harness.Settings{Model: "g"}); err == nil ||
		!strings.Contains(err.Error(), "Antigravity (agy) is not enabled in workspace alpha: enable it first (atl -w alpha harness add antigravity)") {
		t.Errorf("not enabled: %v", err)
	}
	if err := a.SetHarnessSettings(ctx, harness.Claude, harness.Settings{Model: "opus"}); err != nil || read(a) != "[harnesses.claude]\nmodel = \"opus\"\n" {
		t.Errorf("set: %v\n%s", err, read(a))
	}

	// Legacy, no table: the shared image's harnesses are enabled first.
	f = &imageDocker{images: map[string]string{sandbox.DefaultImage: "sha256:shared"}, probe: "claude\nagy\n"}
	a = wsApp(t, "beta", "repos = \"r\"\n", f)
	if err := a.SetHarnessSettings(ctx, harness.Antigravity, harness.Settings{Model: "g"}); err != nil ||
		read(a) != "repos = \"r\"\n\n[harnesses.claude]\n\n[harnesses.antigravity]\nmodel = \"g\"\n" {
		t.Errorf("legacy: %v\n%s", err, read(a))
	}

	// A custom image: the table holds settings only; added when installed.
	f = &imageDocker{images: map[string]string{"corp/dev": "sha256:corp"}, probe: "claude\n"}
	a = wsApp(t, "gamma", "", f)
	a.Sandbox.Image = "corp/dev"
	if err := a.SetHarnessSettings(ctx, harness.Antigravity, harness.Settings{Model: "g"}); err == nil ||
		!strings.Contains(err.Error(), "Antigravity (agy) is not installed in the image corp/dev") {
		t.Errorf("custom, not installed: %v", err)
	}
	if err := a.SetHarnessSettings(ctx, harness.Claude, harness.Settings{Args: []string{"--verbose"}}); err != nil ||
		read(a) != "[harnesses.claude]\nargs = [\"--verbose\"]\n" {
		t.Errorf("custom: %v\n%s", err, read(a))
	}

	a.Workspace = nil
	if err := a.SetHarnessSettings(ctx, harness.Claude, harness.Settings{}); err == nil || !strings.Contains(err.Error(), "no workspace") {
		t.Errorf("no workspace: %v", err)
	}
}

// TestUpdateHarnesses: refused for an image atl does not build; else a
// build of the workspace's own image that fetches Claude Code anew
// (CLAUDE_REFRESH) and looks up Antigravity's current version.
func TestUpdateHarnesses(t *testing.T) {
	ctx := context.Background()
	t.Setenv("ATL_SANDBOX_IMAGE", "")
	f := &imageDocker{images: map[string]string{"corp/dev": "sha256:corp"}, probe: "claude\n"}
	a := wsApp(t, "alpha", "[harnesses.claude]\n", f)
	a.Sandbox.Image = "corp/dev"
	if err := a.UpdateHarnesses(ctx); err == nil || !strings.Contains(err.Error(), "user-managed image") {
		t.Errorf("custom: %v", err)
	}
	a.Sandbox = nil
	if err := a.UpdateHarnesses(ctx); err == nil || !strings.Contains(err.Error(), "sandbox is off") {
		t.Errorf("sandbox off: %v", err)
	}
}
