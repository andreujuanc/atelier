package hook

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andreujuanc/atelier/internal/config"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/store"
)

// TestWorkspaceByName: $ATL_WORKSPACE may be a workspace name, as for every
// atl command (docs/workspaces.md); the hook and the status line resolve it
// under $ATL_WORKSPACES like the CLI, not as a path relative to the current
// directory, so the ro guard still blocks an edit into an ro repo.
func TestWorkspaceByName(t *testing.T) {
	root := t.TempDir()
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	wsDir := filepath.Join(root, "ws", "work")
	for k, v := range map[string]string{
		"HOME":           root,
		"ATL_WORKSPACES": filepath.Join(root, "ws"),
		"ATL_WORKSPACE":  wsDir,
		"ATL_REPOS":      filepath.Join(root, "repos"),
		"ATL_TASKS":      "",
	} {
		t.Setenv(k, v)
	}
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	p, err := config.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{p.RepoPath("docs"), p.WorktreePath("fix", "api")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	st, err := store.Open(p.DB)
	if err != nil {
		t.Fatal(err)
	}
	task := &model.Task{Slug: "fix", Title: "Fix", Status: model.StatusActive, Branch: "atl/fix",
		Repos: []model.TaskRepo{{Name: "api", Mode: model.ModeRW}, {Name: "docs", Mode: model.ModeRO}}}
	if err := st.CreateTask(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	st.Close()

	t.Setenv("ATL_WORKSPACE", "work") // a name, run from the task dir
	t.Chdir(p.TaskDir("fix"))
	env := envOf(map[string]string{"ATL_TASK": "fix"})
	in := `{"session_id":"s","cwd":"` + p.TaskDir("fix") + `","tool_name":"Edit","tool_input":{"file_path":"` +
		filepath.Join(p.RepoPath("docs"), "a.md") + `"}}`
	var out, errb bytes.Buffer
	if code := run([]string{EventPreToolUse}, strings.NewReader(in), &out, &errb, env); code != 2 ||
		!strings.Contains(errb.String(), "inside read-only repo docs") {
		t.Errorf("PreToolUse: exit=%d stderr=%q; want 2, blocked", code, errb.String())
	}
	out.Reset()
	errb.Reset()
	sl := envOf(map[string]string{"ATL_TASK": "fix", "NO_COLOR": "1"})
	if code := runStatusLine(strings.NewReader(`{"session_id":"s"}`), &out, &errb, sl); code != 0 ||
		strings.TrimSpace(out.String()) != "● Fix" {
		t.Errorf("statusline: exit=%d out=%q stderr=%q; want ● Fix", code, out.String(), errb.String())
	}
}

// hookEnv sets the variables a hook test runs with: HOME and the
// workspaces root under root, every workspace setting's variable unset
// (and restored after the test, whatever the hook applies), no XDG dirs
// of the developer's.
func hookEnv(t *testing.T, root string) {
	t.Helper()
	for k, v := range map[string]string{
		"HOME":                   root,
		"ATL_WORKSPACES":         filepath.Join(root, "ws"),
		"ATL_WORKSPACE":          "",
		"ATL_WORKSPACE_VARS":     "",
		"ATL_REPOS":              "",
		"ATL_TASKS":              "",
		"ATL_CONTEXT":            "",
		"ATL_TMUX_SOCKET":        "",
		"ATL_HARNESS":            "",
		"ATL_SANDBOX_IMAGE":      "",
		"ATL_SANDBOX_MOUNTS":     "",
		"ATL_SANDBOX_CONTEXT":    "",
		"ATL_SANDBOX_REGISTRIES": "",
		"GIT_CONFIG_GLOBAL":      "",
		"XDG_DATA_HOME":          filepath.Join(root, "data"),
		"XDG_STATE_HOME":         filepath.Join(root, "state"),
		"XDG_CONFIG_HOME":        filepath.Join(root, "config"),
	} {
		t.Setenv(k, v)
	}
}

// TestWorkspaceByCwd: with $ATL_WORKSPACE unset (a Claude started in a
// task directory from a shell atl did not set up), the hook and the status
// line take the workspace the current directory is in, as the CLI does,
// with its atelier.toml: its database, its hook.log, its repos (the ro
// guard blocks), not the XDG ones.
func TestWorkspaceByCwd(t *testing.T) {
	root := t.TempDir()
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	hookEnv(t, root)
	wsDir := filepath.Join(root, "ws", "w")
	repos := filepath.Join(root, "repos")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "atelier.toml"), []byte("repos = \""+repos+"\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ATL_WORKSPACE", wsDir)
	t.Setenv("ATL_REPOS", repos)
	p, err := config.Resolve()
	t.Setenv("ATL_WORKSPACE", "")
	t.Setenv("ATL_REPOS", "")
	if err != nil {
		t.Fatal(err)
	}
	xdg, err := config.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{p.RepoPath("docs"), p.WorktreePath("fix", "api")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	st, err := store.Open(p.DB)
	if err != nil {
		t.Fatal(err)
	}
	task := &model.Task{Slug: "fix", Title: "Fix", Status: model.StatusActive, Branch: "atl/fix",
		Repos: []model.TaskRepo{{Name: "api", Mode: model.ModeRW}, {Name: "docs", Mode: model.ModeRO}}}
	if err := st.CreateTask(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	st.Close()

	t.Chdir(p.TaskDir("fix"))
	env := envOf(nil)
	in := `{"session_id":"s","cwd":"` + p.TaskDir("fix") + `","tool_name":"Write","tool_input":{"file_path":"` +
		filepath.Join(p.RepoPath("docs"), "a.md") + `"}}`
	var out, errb bytes.Buffer
	if code := run([]string{EventPreToolUse}, strings.NewReader(in), &out, &errb, env); code != 2 ||
		!strings.Contains(errb.String(), "inside read-only repo docs") {
		t.Errorf("PreToolUse: exit=%d stderr=%q; want 2, blocked", code, errb.String())
	}
	// No file_path: the guard logs, to the workspace's hook.log.
	errb.Reset()
	if code := run([]string{EventPreToolUse}, strings.NewReader(`{"session_id":"s","tool_name":"Write","tool_input":{}}`), &out, &errb, env); code != 0 {
		t.Errorf("PreToolUse without a path: exit=%d stderr=%q; want 0", code, errb.String())
	}
	if b, err := os.ReadFile(p.HookLog()); err != nil || !strings.Contains(string(b), "no file_path") {
		t.Errorf("workspace hook.log = %q, %v; want the guard's error", b, err)
	}
	for _, f := range []string{xdg.DB, xdg.HookLog()} {
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			t.Errorf("%s: %v; want none", f, err)
		}
	}
	if v := os.Getenv("ATL_WORKSPACE"); v != "" {
		t.Errorf("$ATL_WORKSPACE = %q after the hook; want it undone", v)
	}

	out.Reset()
	errb.Reset()
	sl := envOf(map[string]string{"NO_COLOR": "1"})
	if code := runStatusLine(strings.NewReader(`{"session_id":"s","cwd":"`+p.TaskDir("fix")+`"}`), &out, &errb, sl); code != 0 ||
		strings.TrimSpace(out.String()) != "● Fix" {
		t.Errorf("statusline: exit=%d out=%q stderr=%q; want ● Fix", code, out.String(), errb.String())
	}
}

// TestHookCreatesNoDB: outside any workspace (no $ATL_WORKSPACE, the
// current directory in none) and without a database at the XDG path, no
// hook creates one: the events do nothing, a PreToolUse is allowed and
// logged.
func TestHookCreatesNoDB(t *testing.T) {
	root := t.TempDir()
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	hookEnv(t, root)
	p, err := config.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	cwd := filepath.Join(root, "tasks", "fix")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cwd)
	env := envOf(map[string]string{"ATL_TASK": "fix"})
	edit := `{"session_id":"s","cwd":"` + cwd + `","tool_name":"Edit","tool_input":{"file_path":"` + filepath.Join(cwd, "a") + `"}}`
	for _, c := range []struct{ event, in string }{
		{EventSessionStart, `{"session_id":"s","cwd":"` + cwd + `","source":"startup"}`},
		{EventUserPromptSubmit, `{"session_id":"s","cwd":"` + cwd + `"}`},
		{EventPreToolUse, edit},
		{EventStop, `{"session_id":"s","cwd":"` + cwd + `"}`},
		{EventAssistantStart, `{"session_id":"s"}`},
	} {
		var out, errb bytes.Buffer
		if code := run([]string{c.event}, strings.NewReader(c.in), &out, &errb, env); code != 0 || out.Len() != 0 {
			t.Errorf("%s: exit=%d out=%q stderr=%q; want 0, nothing", c.event, code, out.String(), errb.String())
		}
	}
	if _, err := os.Stat(filepath.Dir(p.DB)); !os.IsNotExist(err) {
		t.Errorf("%s: %v; want no database (dir)", filepath.Dir(p.DB), err)
	}
	if b, err := os.ReadFile(p.HookLog()); err != nil || !strings.Contains(string(b), "no atelier database") ||
		strings.Count(string(b), "\n") != 1 {
		t.Errorf("hook.log = %q, %v; want one line, for the PreToolUse", b, err)
	}
}
