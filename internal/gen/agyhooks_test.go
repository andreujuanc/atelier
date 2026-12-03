package gen

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/andreujuanc/atelier/internal/model"
)

// TestWriteAgyHooks: hooks.json gets atelier's definition (the tool events
// in matcher groups, the others as plain handler lists), keeps everyone
// else's, replaces its own on a re-run (new atl path) and backs up a file
// that is not a JSON object.
func TestWriteAgyHooks(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, ".agents", "hooks.json")
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	mine := `{"lint":{"PostToolUse":[{"matcher":"write_file","hooks":[{"command":"./lint.sh","timeout":10}]}]},"atelier":{"Stop":[]}}`
	if err := os.WriteFile(file, []byte(mine), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WriteAgyHooks(dir, "/old/atl"); err != nil {
		t.Fatal(err)
	}
	if err := WriteAgyHooks(dir, "/opt/my atl/atl"); err != nil {
		t.Fatal(err)
	}
	var got map[string]map[string][]map[string]any
	data, _ := os.ReadFile(file)
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if lint := got["lint"]["PostToolUse"]; len(lint) != 1 || lint[0]["matcher"] != "write_file" {
		t.Errorf("the user's hook was not kept: %s", data)
	}
	if strings.Contains(string(data), "/old/atl") {
		t.Errorf("the old atl path is still there: %s", data)
	}
	at := got["atelier"]
	for _, ev := range []string{"SessionStart", "PreInvocation", "Stop"} {
		h := at[ev]
		want := []map[string]any{{"type": "command", "command": `'/opt/my atl/atl' hook --harness antigravity ` + ev, "timeout": float64(30)}}
		if !reflect.DeepEqual(h, want) {
			t.Errorf("%s: %v", ev, h)
		}
	}
	for ev, matcher := range map[string]string{"PostToolUse": "*", "PreToolUse": "*"} {
		g := at[ev]
		if len(g) != 1 || g[0]["matcher"] != matcher {
			t.Fatalf("%s: %v", ev, g)
		}
		hs := g[0]["hooks"].([]any)
		if len(hs) != 1 || hs[0].(map[string]any)["command"] != AgyHookCommand("/opt/my atl/atl", ev) {
			t.Errorf("%s hooks: %v", ev, hs)
		}
	}
	if len(at) != len(agyHookEvents) {
		t.Errorf("atelier's events: %v", at)
	}

	// Not a JSON object: backed up and replaced.
	if err := os.WriteFile(file, []byte("[1,2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WriteAgyHooks(dir, "/atl"); err != nil {
		t.Fatal(err)
	}
	if bak, _ := os.ReadFile(file + ".bak"); string(bak) != "[1,2" {
		t.Errorf("backup %q", bak)
	}

	// Removal keeps the user's definitions; with only atelier's, the file
	// and the dir go.
	if err := os.WriteFile(file, []byte(mine), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := RemoveAgyHooks(dir); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(file); strings.Contains(string(data), "atelier") || !strings.Contains(string(data), "lint.sh") {
		t.Errorf("after removal: %s", data)
	}
	if err := WriteAgyHooks(dir, "/atl"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(`{"atelier":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := RemoveAgyHooks(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".agents")); !os.IsNotExist(err) {
		t.Errorf(".agents left: %v", err)
	}
	if err := RemoveAgyHooks(dir); err != nil {
		t.Errorf("removal without the file: %v", err)
	}

	// A symlinked .agents is not written through.
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, ".agents")); err != nil {
		t.Fatal(err)
	}
	if err := WriteAgyHooks(dir, "/atl"); err == nil {
		t.Error("wrote through a symlinked .agents")
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Errorf("wrote outside: %v", entries)
	}
}

// TestRemoveAgyHooksLeavesUsersFile: a hooks.json without atelier's
// definition, or one that is not JSON, is the user's: closing the task
// leaves it byte for byte (not re-encoded, not removed).
func TestRemoveAgyHooksLeavesUsersFile(t *testing.T) {
	for _, content := range []string{`{"mine": {"Stop": []}}`, `{not json`} {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, ".agents"), 0o755); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(dir, ".agents", "hooks.json")
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := RemoveAgyHooks(dir); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(file); err != nil || string(got) != content {
			t.Errorf("%s: now %q, %v", content, got, err)
		}
	}
}

// TestInstructionsGenerated: atelier's instructions start with its header
// (IsGenerated); AGENTS.md names the links to the ro repos, CLAUDE.md not,
// and only CLAUDE.md names Claude Code's tools.
func TestInstructionsGenerated(t *testing.T) {
	dir := t.TempDir()
	task := model.Task{Slug: "s", Title: "T"}
	repos := []RepoInfo{{Name: "docs", Mode: model.ModeRO, Path: "/repos/docs"}}
	for _, name := range []string{"CLAUDE.md", AgentsMD} {
		if err := WriteInstructions(dir, name, task, repos); err != nil {
			t.Fatal(err)
		}
	}
	claude, _ := os.ReadFile(filepath.Join(dir, "CLAUDE.md"))
	agents, _ := os.ReadFile(filepath.Join(dir, AgentsMD))
	if !IsGenerated(claude) || !IsGenerated(agents) || IsGenerated([]byte("# mine\n")) {
		t.Error("IsGenerated")
	}
	link := filepath.Join(dir, ROLinksDir, "docs")
	if !strings.Contains(string(agents), link) || strings.Contains(string(claude), ROLinksDir) {
		t.Errorf("links: AGENTS.md\n%s\nCLAUDE.md\n%s", agents, claude)
	}
	// Claude Code's tool names only in CLAUDE.md.
	if strings.Contains(string(agents), "MultiEdit") || strings.Contains(string(agents), "Bash") ||
		!strings.Contains(string(agents), "Not with file editing tools.") || !strings.Contains(string(claude), "Not with the Edit, Write, MultiEdit or NotebookEdit tools.") {
		t.Errorf("tools: AGENTS.md\n%s\nCLAUDE.md\n%s", agents, claude)
	}
}
