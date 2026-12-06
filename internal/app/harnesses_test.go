package app

import (
	"context"
	"os"
	"path/filepath"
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
// the default clears it; one not enabled is no change.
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
