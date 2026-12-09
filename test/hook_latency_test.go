package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/andreujuanc/atelier/internal/config"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/store"
)

// hookBudget is SPEC's limit for `atl hook`: the whole call, process start
// and package inits included.
const hookBudget = 50 * time.Millisecond

// TestHookLatency builds atl and holds `atl hook` to SPEC's budget in
// absolute wall time: the ro guard (PreToolUse, which blocks here) and
// SessionStart, against a database with a task with an ro repo. Unlike the
// re-exec checks of internal/hook, it counts the start of the real binary,
// with the init of every package cmd/atl links. Skipped under -short (it
// runs go build).
func TestHookLatency(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping atl build in -short mode")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go not installed")
	}
	if _, err := os.ReadFile("../cmd/atl/main.go"); err != nil { // tracked by the test cache
		t.Fatal(err)
	}
	atl := filepath.Join(t.TempDir(), "atl")
	build := exec.Command("go", "build", "-o", atl, "./cmd/atl")
	build.Dir = ".."
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}

	root := t.TempDir()
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	// atl's own variables of the environment the test runs in (e.g.
	// ATL_SANDBOX_ID inside a task container, which sends hooks to a gate)
	// stay out; only these count.
	vars := map[string]string{
		"HOME":            root,
		"ATL_REPOS":       filepath.Join(root, "repos"),
		"ATL_TASKS":       filepath.Join(root, "tasks"),
		"XDG_DATA_HOME":   filepath.Join(root, "data"),
		"XDG_STATE_HOME":  filepath.Join(root, "state"),
		"XDG_CONFIG_HOME": filepath.Join(root, "config"),
	}
	var env []string
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); !strings.HasPrefix(k, "ATL_") && vars[k] == "" {
			env = append(env, kv)
		}
	}
	for k, v := range vars {
		env = append(env, k+"="+v)
		t.Setenv(k, v)
	}
	for _, k := range []string{"ATL_WORKSPACE", "ATL_SESSION", "ATL_TASK", "ATL_SANDBOX_ID"} {
		t.Setenv(k, "")
	}

	p, err := config.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{p.RepoPath("api"), p.RepoPath("docs"), p.WorktreePath("fix", "api")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	st, err := store.Open(p.DB)
	if err != nil {
		t.Fatal(err)
	}
	task := &model.Task{Slug: "fix", Title: "Fix", Status: model.StatusActive, Branch: "atl/fix",
		Repos: []model.TaskRepo{{Name: "api", Mode: model.ModeRW}, {Name: "docs", Mode: model.ModeRO}}}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateSession(ctx, &model.Session{TaskID: task.ID, ClaudeSessionID: "c1", TmuxTarget: "@1",
		Name: "claude-x", State: model.StateIdle, LastEventAt: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	st.Close() // atl opens its own handle

	input := func(in map[string]any) string {
		in["session_id"], in["cwd"] = "c1", p.TaskDir("fix")
		b, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	for _, c := range []struct {
		name, event, stdin string
		ok                 func(exit int, stdout, stderr string) bool
	}{
		{"PreToolUse into an ro repo", "PreToolUse", input(map[string]any{"hook_event_name": "PreToolUse", "tool_name": "Edit",
			"tool_input": map[string]string{"file_path": filepath.Join(p.RepoPath("docs"), "README.md")}}),
			func(exit int, stdout, stderr string) bool {
				return exit == 2 && stdout == "" && strings.Contains(stderr, "inside read-only repo docs")
			}},
		{"SessionStart", "SessionStart", input(map[string]any{"hook_event_name": "SessionStart", "source": "startup"}),
			func(exit int, stdout, stderr string) bool {
				return exit == 0 && stderr == "" && strings.Contains(stdout, "Slug: fix")
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			call := func() time.Duration {
				cmd := exec.Command(atl, "hook", c.event)
				cmd.Dir = root // no workspace of the checkout's cwd
				cmd.Env = env
				cmd.Stdin = strings.NewReader(c.stdin)
				var out, errb bytes.Buffer
				cmd.Stdout, cmd.Stderr = &out, &errb
				start := time.Now()
				err := cmd.Run()
				wall := time.Since(start)
				exit := 0
				if ee, ok := err.(*exec.ExitError); ok {
					exit = ee.ExitCode()
				} else if err != nil {
					t.Fatal(err)
				}
				if !c.ok(exit, out.String(), errb.String()) {
					t.Fatalf("atl hook %s: exit=%d stdout=%q stderr=%q", c.event, exit, out.String(), errb.String())
				}
				return wall
			}
			call() // warm the page cache
			// A loaded machine (go test runs packages in parallel) slows
			// process starts: a round over the budget is run again, up to
			// 3 rounds, so only a real slowdown fails them all.
			var median time.Duration
			for round := 1; round <= 3; round++ {
				var walls []time.Duration
				for i := 0; i < 7; i++ {
					walls = append(walls, call())
				}
				sort.Slice(walls, func(i, j int) bool { return walls[i] < walls[j] })
				median = walls[len(walls)/2]
				t.Logf("atl hook %s wall time, round %d: min %v, median %v, max %v", c.event, round, walls[0], median, walls[len(walls)-1])
				if median <= hookBudget {
					return
				}
			}
			t.Errorf("atl hook %s: median wall time %v exceeds %v in 3 rounds", c.event, median, hookBudget)
		})
	}
	if b, err := os.ReadFile(p.HookLog()); err == nil && len(b) > 0 {
		t.Errorf("hook.log: %s", b)
	}
}
