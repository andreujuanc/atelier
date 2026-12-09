package hook

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/andreujuanc/atelier/internal/model"
)

// agySession is fixture.session for a row of an Antigravity session.
func (f *fixture) agySession(t *testing.T, st model.SessionState, cid string) *model.Session {
	t.Helper()
	s := &model.Session{TaskID: f.task.ID, ClaudeSessionID: cid, TmuxTarget: "@3", Name: "agy-x", State: st,
		LastEventAt: now.Add(-time.Hour), Harness: "antigravity"}
	if err := f.st.CreateSession(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	return s
}

// fakeProc makes agyNested read a fake /proc in which the hook (pid 1000)
// runs, through a shell (pid 999, as agy runs hooks with sh -c), under
// the window's agy (pid 50, child of the wrapper, pid 10), or under an agy
// (pid 60) that a tool of the window's agy runs. It returns the variables
// of the hook's environment.
func fakeProc(t *testing.T, nested bool) map[string]string {
	t.Helper()
	root := t.TempDir()
	proc := func(pid int, comm string, ppid int, exe string) {
		d := filepath.Join(root, strconv.Itoa(pid))
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		stat := fmt.Sprintf("%d (%s) S %d 1 1 0 -1 4194560 0 0 0 0\n", pid, comm, ppid)
		if err := os.WriteFile(filepath.Join(d, "stat"), []byte(stat), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(exe, filepath.Join(d, "exe")); err != nil {
			t.Fatal(err)
		}
	}
	proc(10, "sh", 5, "/usr/bin/dash")
	proc(50, "agy", 10, "/opt/agy/antigravity")
	if nested {
		proc(60, "agy", 50, "/opt/agy/antigravity")
		proc(999, "sh", 60, "/usr/bin/dash")
	} else {
		proc(999, "sh", 50, "/usr/bin/dash")
	}
	oldRoot, oldPPid := procRoot, getppid
	procRoot, getppid = root, func() int { return 999 }
	t.Cleanup(func() { procRoot, getppid = oldRoot, oldPPid })
	return map[string]string{AgyWrapperEnv: "10"}
}

// agyEvent is an Antigravity hook input with lastUserInput prompt (none if
// prompt is "-") and, for Stop, fullyIdle idle.
func agyEvent(event, cid, prompt string, idle bool) string {
	m := map[string]any{"hookEventName": event, "conversationId": cid, "cwd": "/w"}
	if prompt != "-" {
		m["lastUserInput"] = prompt
	}
	if event == "Stop" {
		m["fullyIdle"] = idle
		m["terminationReason"] = "NO_TOOL_CALL"
	}
	b, _ := json.Marshal(m)
	return string(b)
}

// TestAgyStateMachine: sequences of agy hook events (as agy 1.5.21 sends
// them) and what they leave in the session rows: agy events never make a
// row, touch only the window's own antigravity row, never for a nested agy
// or a subagent, and move it to another conversation of the user's
// (/clear, /resume) without two rows sharing an id.
func TestAgyStateMachine(t *testing.T) {
	type row struct {
		harness string
		state   model.SessionState
		cid     string
		other   bool // a row of the other task
	}
	type step struct {
		event, cid, prompt string
		idle               bool // Stop's fullyIdle
		nested             bool
		// want, if set, is the window's row after the step: "<state> <cid>"
		want string
	}
	type want struct {
		state model.SessionState
		cid   string
	}
	for _, c := range []struct {
		name  string
		rows  []row // the last one is the window's (ATL_SESSION), unless noEnv
		noEnv bool
		steps []step
		want  []want // every row, in order, after the steps
	}{
		{
			name: "plain turn",
			rows: []row{{"antigravity", model.StateIdle, "p", false}},
			steps: []step{
				{event: "PreInvocation", cid: "p", prompt: "hi", want: "running p"},
				{event: "PostToolUse", cid: "p", prompt: "hi", want: "running p"},
				{event: "Stop", cid: "p", prompt: "hi", idle: true, want: "idle p"},
			},
			want: []want{{model.StateIdle, "p"}},
		},
		{
			// As agy 1.5.21 runs invoke_subagent: the parent's turn ends
			// (fullyIdle false) before the subagent's first invocation.
			name: "subagent",
			rows: []row{{"antigravity", model.StateIdle, "p", false}},
			steps: []step{
				{event: "PreInvocation", cid: "p", prompt: "do it", want: "running p"},
				{event: "PreInvocation", cid: "p", prompt: "do it", want: "running p"},
				{event: "SessionStart", cid: "s", prompt: "", want: "running p"},
				{event: "Stop", cid: "p", prompt: "do it", idle: false, want: "idle p"},
				{event: "PreInvocation", cid: "s", prompt: "", want: "idle p"},
				{event: "PostToolUse", cid: "s", prompt: "", want: "idle p"},
				{event: "Stop", cid: "s", prompt: "", idle: true, want: "idle p"},
				{event: "PreInvocation", cid: "p", prompt: "do it", want: "running p"},
				{event: "Stop", cid: "p", prompt: "do it", idle: true, want: "idle p"},
			},
			want: []want{{model.StateIdle, "p"}},
		},
		{
			name: "subagent, no lastUserInput",
			rows: []row{{"antigravity", model.StateIdle, "p", false}},
			steps: []step{
				{event: "PreInvocation", cid: "p", prompt: "-", want: "running p"},
				{event: "SessionStart", cid: "s", prompt: "-", want: "running p"},
				{event: "Stop", cid: "p", prompt: "-", idle: false, want: "idle p"},
				{event: "PreInvocation", cid: "s", prompt: "-", want: "idle p"},
				{event: "Stop", cid: "s", prompt: "-", idle: true, want: "idle p"},
				{event: "PreInvocation", cid: "p", prompt: "-", want: "running p"},
				{event: "Stop", cid: "p", prompt: "-", idle: true, want: "idle p"},
			},
			want: []want{{model.StateIdle, "p"}},
		},
		{
			// A nested agy (run_command) reports its first turn under the
			// parent's conversation id, then its own; it may outlive the
			// parent's turn (a background command).
			name: "nested agy",
			rows: []row{{"antigravity", model.StateIdle, "p", false}},
			steps: []step{
				{event: "PreInvocation", cid: "p", prompt: "run it", want: "running p"},
				{event: "PreInvocation", cid: "p", prompt: "nested hello", nested: true, want: "running p"},
				{event: "Stop", cid: "p", prompt: "nested hello", idle: true, nested: true, want: "running p"},
				{event: "SessionStart", cid: "n", prompt: "nested hello", nested: true, want: "running p"},
				{event: "Stop", cid: "p", prompt: "run it", idle: true, want: "idle p"},
				{event: "PreInvocation", cid: "n", prompt: "nested hello", nested: true, want: "idle p"},
				{event: "Stop", cid: "n", prompt: "nested hello", idle: true, nested: true, want: "idle p"},
			},
			want: []want{{model.StateIdle, "p"}},
		},
		{
			name: "agy from a Claude session's shell",
			rows: []row{{"claude", model.StateIdle, "claude-sid", false}},
			steps: []step{
				{event: "SessionStart", cid: "a", prompt: "hi", want: "idle claude-sid"},
				{event: "PreInvocation", cid: "a", prompt: "hi", want: "idle claude-sid"},
				{event: "Stop", cid: "a", prompt: "hi", idle: true, want: "idle claude-sid"},
				{event: "SessionEnd", want: "idle claude-sid"},
			},
			want: []want{{model.StateIdle, "claude-sid"}},
		},
		{
			name:  "no window row",
			noEnv: true,
			rows:  []row{{"antigravity", model.StateIdle, "p", false}},
			steps: []step{
				{event: "SessionStart", cid: "a", prompt: "hi"},
				{event: "PreInvocation", cid: "a", prompt: "hi"},
				{event: "PreInvocation", cid: "p", prompt: "hi"},
				{event: "Stop", cid: "p", prompt: "hi", idle: true},
			},
			want: []want{{model.StateIdle, "p"}},
		},
		{
			name: "/clear",
			rows: []row{{"antigravity", model.StateIdle, "p", false}},
			steps: []step{
				{event: "SessionStart", cid: "q", prompt: "after clear", want: "idle q"},
				{event: "PreInvocation", cid: "q", prompt: "after clear", want: "running q"},
				{event: "Stop", cid: "q", prompt: "after clear", idle: true, want: "idle q"},
			},
			want: []want{{model.StateIdle, "q"}},
		},
		{
			name: "/clear after background work",
			rows: []row{{"antigravity", model.StateIdle, "p", false}},
			steps: []step{
				{event: "PreInvocation", cid: "p", prompt: "bg", want: "running p"},
				{event: "Stop", cid: "p", prompt: "bg", idle: false, want: "idle p"},
				{event: "SessionStart", cid: "q", prompt: "after clear", want: "idle q"},
				{event: "PreInvocation", cid: "q", prompt: "after clear", want: "running q"},
			},
			want: []want{{model.StateRunning, "q"}},
		},
		{
			name: "/clear during a turn",
			rows: []row{{"antigravity", model.StateIdle, "p", false}},
			steps: []step{
				{event: "PreInvocation", cid: "p", prompt: "long", want: "running p"},
				{event: "SessionStart", cid: "q", prompt: "new", want: "running q"},
				{event: "PreInvocation", cid: "q", prompt: "new", want: "running q"},
				{event: "Stop", cid: "q", prompt: "new", idle: true, want: "idle q"},
			},
			want: []want{{model.StateIdle, "q"}},
		},
		{
			name: "/resume of the session's own older conversation",
			rows: []row{{"antigravity", model.StateIdle, "p", false}},
			steps: []step{
				{event: "SessionStart", cid: "q", prompt: "new", want: "idle q"},
				{event: "PreInvocation", cid: "q", prompt: "new", want: "running q"},
				{event: "Stop", cid: "q", prompt: "new", idle: true, want: "idle q"},
				{event: "PreInvocation", cid: "p", prompt: "back", want: "running p"},
				{event: "Stop", cid: "p", prompt: "back", idle: true, want: "idle p"},
			},
			want: []want{{model.StateIdle, "p"}},
		},
		{
			name: "/resume of an ended row's conversation",
			rows: []row{{"antigravity", model.StateEnded, "o", false}, {"antigravity", model.StateStopped, "o2", false},
				{"antigravity", model.StateIdle, "p", false}},
			steps: []step{
				{event: "PreInvocation", cid: "o", prompt: "resumed", want: "running o"},
				{event: "Stop", cid: "o", prompt: "resumed", idle: true, want: "idle o"},
				{event: "PreInvocation", cid: "o2", prompt: "resumed", want: "running o2"},
			},
			want: []want{{model.StateEnded, ""}, {model.StateStopped, ""}, {model.StateRunning, "o2"}},
		},
		{
			name: "/resume of a live row's conversation",
			rows: []row{{"antigravity", model.StateIdle, "o", false}, {"antigravity", model.StateIdle, "p", false}},
			steps: []step{
				{event: "PreInvocation", cid: "o", prompt: "resumed", want: "running p"},
				{event: "PostToolUse", cid: "o", prompt: "resumed", want: "running p"},
				{event: "Stop", cid: "o", prompt: "resumed", idle: true, want: "idle p"},
			},
			want: []want{{model.StateIdle, "o"}, {model.StateIdle, "p"}},
		},
		{
			name: "/resume of another task's conversation",
			rows: []row{{"antigravity", model.StateEnded, "x", true}, {"antigravity", model.StateIdle, "p", false}},
			steps: []step{
				{event: "PreInvocation", cid: "x", prompt: "resumed", want: "running p"},
				{event: "Stop", cid: "x", prompt: "resumed", idle: true, want: "idle p"},
			},
			want: []want{{model.StateEnded, "x"}, {model.StateIdle, "p"}},
		},
		{
			name: "fresh session resumes a conversation first",
			rows: []row{{"antigravity", model.StateEnded, "o", false}, {"antigravity", model.StateIdle, "", false}},
			steps: []step{
				{event: "PreInvocation", cid: "o", prompt: "go on", want: "running o"},
				{event: "Stop", cid: "o", prompt: "go on", idle: true, want: "idle o"},
			},
			want: []want{{model.StateEnded, ""}, {model.StateIdle, "o"}},
		},
		{
			name: "fresh session",
			rows: []row{{"antigravity", model.StateIdle, "", false}},
			steps: []step{
				{event: "SessionStart", cid: "c", prompt: "hi", want: "idle c"},
				{event: "PreInvocation", cid: "c", prompt: "hi", want: "running c"},
				{event: "SessionStart", cid: "s", prompt: "", want: "running c"},
				{event: "Stop", cid: "c", prompt: "hi", idle: true, want: "idle c"},
				{event: "SessionEnd", want: "ended c"},
			},
			want: []want{{model.StateEnded, "c"}},
		},
		{
			name: "Stop before the id is recorded",
			rows: []row{{"antigravity", model.StateRunning, "", false}},
			steps: []step{
				{event: "Stop", cid: "c", prompt: "hi", idle: true, want: "idle c"},
			},
			want: []want{{model.StateIdle, "c"}},
		},
		{
			name: "nested agy before the id is recorded",
			rows: []row{{"antigravity", model.StateIdle, "", false}},
			steps: []step{
				{event: "SessionStart", cid: "n", prompt: "x", nested: true, want: "idle "},
				{event: "PreInvocation", cid: "n", prompt: "x", nested: true, want: "idle "},
			},
			want: []want{{model.StateIdle, ""}},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := setup(t)
			ctx := context.Background()
			other, err := f.st.GetTaskBySlug(ctx, "other")
			if err != nil {
				t.Fatal(err)
			}
			var ids []int64
			for _, r := range c.rows {
				task := f.task.ID
				if r.other {
					task = other.ID
				}
				s := &model.Session{TaskID: task, ClaudeSessionID: r.cid, TmuxTarget: "@3", Name: "x", State: r.state,
					LastEventAt: now.Add(-time.Hour), Harness: r.harness}
				if err := f.st.CreateSession(ctx, s); err != nil {
					t.Fatal(err)
				}
				ids = append(ids, s.ID)
			}
			win := ids[len(ids)-1]
			for i, s := range c.steps {
				env := fakeProc(t, s.nested)
				env["ATL_TASK"] = "fix"
				if !c.noEnv {
					env["ATL_SESSION"] = itoa(win)
					env["ATL_LAUNCH"] = strconv.FormatInt(f.get(t, win).LaunchSeq, 10)
				}
				stdin := agyEvent(s.event, s.cid, s.prompt, s.idle)
				if s.event == "SessionEnd" {
					stdin = `{"hookEventName":"SessionEnd"}`
				}
				if code, _, errs := agyRun(t, s.event, stdin, envOf(env)); code != 0 {
					t.Fatalf("step %d %s: exit %d %s", i, s.event, code, errs)
				}
				if s.want != "" {
					g := f.get(t, win)
					if got := fmt.Sprintf("%s %s", g.State, g.ClaudeSessionID); got != s.want {
						t.Fatalf("step %d %s %s: window row %q, want %q", i, s.event, s.cid, got, s.want)
					}
				}
			}
			if n := countSessions(t, f); n != len(c.rows) {
				t.Errorf("%d rows, want %d", n, len(c.rows))
			}
			for i, w := range c.want {
				if g := f.get(t, ids[i]); g.State != w.state || g.ClaudeSessionID != w.cid {
					t.Errorf("row %d: %s %q, want %s %q", i, g.State, g.ClaudeSessionID, w.state, w.cid)
				}
			}
		})
	}
}

// TestAgyNestedProc: agyNested reads the process tree: a hook under the
// window's agy (the wrapper's child), directly or through a shell, is
// not nested; one under another agy (same executable, or named agy) below
// it, or not under the wrapper at all, is. Without the variable, or
// without /proc, it fails open (not nested). /proc/<pid>/stat is parsed
// with a command name holding spaces and parentheses.
func TestAgyNestedProc(t *testing.T) {
	type p struct {
		pid  int
		comm string
		ppid int
		exe  string
	}
	for _, c := range []struct {
		name   string
		procs  []p
		ppid   int
		env    string
		nested bool
	}{
		{"through a shell", []p{{10, "sh", 1, "/bin/sh"}, {50, "agy", 10, "/a/agy"}, {99, "sh", 50, "/bin/sh"}}, 99, "10", false},
		{"directly", []p{{10, "sh", 1, "/bin/sh"}, {50, "agy", 10, "/a/agy"}}, 50, "10", false},
		{"the wrapper itself", []p{{10, "sh", 1, "/bin/sh"}}, 10, "10", false},
		{"odd comm", []p{{10, "sh", 1, "/bin/sh"}, {50, "a) b (c", 10, "/a/x"}, {99, "s h) 1 2", 50, "/bin/sh"}}, 99, "10", false},
		{"nested, through shells", []p{{10, "sh", 1, "/bin/sh"}, {50, "agy", 10, "/a/agy"}, {55, "bash", 50, "/bin/bash"},
			{60, "agy", 55, "/a/agy"}, {99, "sh", 60, "/bin/sh"}}, 99, "10", true},
		{"nested, exec'd", []p{{10, "sh", 1, "/bin/sh"}, {50, "agy", 10, "/a/agy"}, {60, "agy", 50, "/a/agy"}}, 60, "10", true},
		{"nested, other comm", []p{{10, "sh", 1, "/bin/sh"}, {50, "agy", 10, "/a/agy"}, {60, "x", 50, "/a/agy"}}, 60, "10", true},
		{"nested, other exe", []p{{10, "sh", 1, "/bin/sh"}, {50, "agy", 10, "/a/agy"}, {60, "antigravity", 50, "/b/agy"}}, 60, "10", true},
		{"not under the wrapper", []p{{10, "sh", 1, "/bin/sh"}, {70, "agy", 1, "/a/agy"}, {99, "sh", 70, "/bin/sh"}}, 99, "10", true},
		{"no variable", []p{{70, "agy", 1, "/a/agy"}}, 70, "", false},
		{"bad variable", []p{{70, "agy", 1, "/a/agy"}}, 70, "x", false},
		{"no /proc", nil, 99, "10", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			for _, q := range c.procs {
				d := filepath.Join(root, strconv.Itoa(q.pid))
				os.MkdirAll(d, 0o755)
				os.WriteFile(filepath.Join(d, "stat"), []byte(fmt.Sprintf("%d (%s) S %d 1 1 0\n", q.pid, q.comm, q.ppid)), 0o644)
				os.Symlink(q.exe, filepath.Join(d, "exe"))
			}
			oldRoot, oldPPid := procRoot, getppid
			procRoot, getppid = root, func() int { return c.ppid }
			defer func() { procRoot, getppid = oldRoot, oldPPid }()
			if got := agyNested(envOf(map[string]string{AgyWrapperEnv: c.env})); got != c.nested {
				t.Errorf("nested %v, want %v", got, c.nested)
			}
		})
	}
	// The real /proc: this process's parent as the wrapper's child (its
	// own parent the wrapper) is the window's agy; a wrapper that is no
	// ancestor makes it nested.
	if _, err := os.Stat("/proc/self/stat"); err == nil {
		grand, _, err := procStat(os.Getppid())
		if err != nil || grand <= 1 {
			t.Logf("no grandparent process (%d, %v): real /proc not checked", grand, err)
			return
		}
		if agyNested(envOf(map[string]string{AgyWrapperEnv: strconv.Itoa(grand)})) {
			t.Errorf("under the wrapper %d: nested", grand)
		}
		if !agyNested(envOf(map[string]string{AgyWrapperEnv: strconv.Itoa(os.Getpid())})) {
			t.Errorf("not under the wrapper: not nested")
		}
	}
}

// TestAgyNestedThroughGate: in a task container, the hook's answer about
// its agy (ControlRequest.Nested) reaches the gate: a nested agy's events
// leave the window's row alone, the window's agy's move it.
func TestAgyNestedThroughGate(t *testing.T) {
	f := setup(t)
	sock := gated(t, f)
	s := f.agySession(t, model.StateIdle, "p")
	for _, c := range []struct {
		nested bool
		want   model.SessionState
	}{{true, model.StateIdle}, {false, model.StateRunning}} {
		env := fakeProc(t, c.nested)
		env["ATL_SESSION"] = itoa(s.ID)
		if code, out, errs := agyRun(t, "PreInvocation", agyEvent("PreInvocation", "p", "hi", false), inContainer(sock, env)); code != 0 || out != "" {
			t.Fatalf("PreInvocation: %d %q %q", code, out, errs)
		}
		if g := f.get(t, s.ID); g.State != c.want {
			t.Errorf("nested=%v: state %s, want %s", c.nested, g.State, c.want)
		}
	}
}

// TestAgyGuardPaths: agy's write tools name their file by other keys too,
// and agy writes a file: URI's path (percent-decoded): the guard checks
// what agy would write, and refuses a URI it cannot read as a local path.
func TestAgyGuardPaths(t *testing.T) {
	f := setup(t)
	taskDir := f.p.TaskDir("fix")
	docs := f.p.RepoPath("docs")
	// docs's path with its last letter percent-encoded.
	enc := docs[:len(docs)-1] + fmt.Sprintf("%%%02x", docs[len(docs)-1])
	wt := filepath.Join(f.p.WorktreePath("fix", "api"), "a.go")
	env := envOf(map[string]string{"ATL_TASK": "fix"})
	call := func(tool, key, v string) string {
		b, _ := json.Marshal(map[string]any{"hookEventName": "PreToolUse", "conversationId": "c", "cwd": taskDir,
			"toolCall": map[string]any{"name": tool, "args": map[string]any{key: v, "Content": "x"}}})
		return string(b)
	}
	for _, c := range []struct {
		name, stdin string
		deny        bool
		reason      string
	}{
		{"file URI into ro", call("write_file", "Path", "file://"+docs+"/x"), true, "read-only repo docs"},
		{"file URI, percent-encoded", call("write_file", "Path", "file://"+enc+"/x"), true, "read-only repo docs"},
		{"file URI, localhost", call("write_file", "Path", "file://localhost"+docs+"/x"), true, "read-only repo docs"},
		{"file URI, upper-case scheme", call("write_file", "Path", "FILE://"+docs+"/x"), true, "read-only repo docs"},
		{"file URI, one slash", call("write_file", "Path", "file:"+docs+"/x"), true, "read-only repo docs"},
		{"plain path, percent-encoded", call("write_file", "Path", enc+"/x"), true, "read-only repo docs"},
		{"file URI into the worktree", call("write_file", "Path", "file://"+wt), false, ""},
		{"file URI, other host", call("write_file", "Path", "file://example.com"+docs+"/x"), true, "not a file URI of a local absolute path"},
		{"file URI, query", call("write_file", "Path", "file://"+wt+"?x=1"), true, "not a file URI of a local absolute path"},
		{"file URI, relative", call("write_file", "Path", "file:x.go"), true, "not a file URI of a local absolute path"},
		{"http URI", call("write_file", "Path", "http://example.com/x"), true, "is a http: URI"},
		{"bad URI", call("write_file", "Path", "file://%zz/x"), true, "atelier: "},
		{"relative path", call("write_file", "Path", "notes.md"), false, ""},
		{"relative path in ro", fmt.Sprintf(`{"cwd":%q,"toolCall":{"name":"write_file","args":{"Path":"x.md"}}}`, docs), true, "read-only repo docs"},
		{"TargetFile into ro", call("write_to_file", "TargetFile", docs+"/x"), true, "read-only repo docs"},
		{"targetfile into ro", call("replace_file_content", "targetFile", docs+"/x"), true, "read-only repo docs"},
		{"File into ro", call("frob", "File", docs+"/x"), true, "read-only repo docs"},
		{"FilePath into ro", call("frob", "FilePath", docs+"/x"), true, "read-only repo docs"},
		{"AbsolutePath into ro", call("frob", "AbsolutePath", docs+"/x"), true, "read-only repo docs"},
		{"target_file into ro", call("replace_file_content", "target_file", docs+"/x"), true, "read-only repo docs"},
		{"file_path into ro", call("frob", "file_path", docs+"/x"), true, "read-only repo docs"},
		{"Absolute-Path into ro", call("frob", "Absolute-Path", docs+"/x"), true, "read-only repo docs"},
		{"NotebookPath into ro", call("execute_notebook", "NotebookPath", docs+"/x.ipynb"), true, "read-only repo docs"},
		{"notebook_path into ro", call("execute_notebook", "notebook_path", docs+"/x.ipynb"), true, "read-only repo docs"},
		{"target_file in the worktree", call("replace_file_content", "target_file", wt), false, ""},
		{"other snake key", call("write_file", "description_path", docs+"/x"), false, ""},
		{"TargetFile in the worktree", call("write_to_file", "TargetFile", wt), false, ""},
		{"read tool, URI", call("view_file", "AbsolutePath", "file://"+docs+"/x"), false, ""},
		{"read tool, http URI", call("read_url_content", "Path", "http://example.com"), false, ""},
		{"other key", call("write_file", "Description", docs+"/x"), false, ""},
	} {
		code, out, errs := agyRun(t, "PreToolUse", c.stdin, env)
		if code != 0 {
			t.Errorf("%s: exit %d", c.name, code)
		}
		d := agyDecisionOf(t, out)
		if (d.Decision == "deny") != c.deny || (c.deny && !strings.Contains(d.Reason, c.reason)) {
			t.Errorf("%s: %+v (stderr %q)", c.name, d, errs)
		}
	}
	// Through the gate too (the container's landings included).
	sock := gated(t, f)
	code, out, _ := agyRun(t, "PreToolUse", call("write_file", "Path", "file://"+enc+"/y"), inContainer(sock, nil))
	if d := agyDecisionOf(t, out); code != 0 || d.Decision != "deny" || !strings.Contains(d.Reason, "read-only repo docs") {
		t.Errorf("file URI through the gate: %d %+v", code, d)
	}
	// A truncated input with a URI atl cannot read: refused all the same.
	code, out, _ = agyRun(t, "PreToolUse", fmt.Sprintf(`{"cwd":%q,"toolCall":{"name":"write_file","args":{"Path":"ftp://h/x","Content":"aaa`, taskDir), env)
	if d := agyDecisionOf(t, out); code != 0 || d.Decision != "deny" {
		t.Errorf("truncated with a URI: %d %+v", code, d)
	}
	// A truncated input naming its file by target_file: refused too.
	code, out, _ = agyRun(t, "PreToolUse", fmt.Sprintf(`{"cwd":%q,"toolCall":{"name":"replace_file_content","args":{"target_file":%q,"CodeContent":"aaa`, taskDir, docs+"/x"), env)
	if d := agyDecisionOf(t, out); code != 0 || d.Decision != "deny" || !strings.Contains(d.Reason, "read-only repo docs") {
		t.Errorf("truncated with target_file: %d %+v", code, d)
	}
}

// TestAgyKeepsEarlierConversations: a row that moves to another
// conversation (/clear, one resumed from another row) keeps the id it
// leaves in its session_transcripts, for atl learn.
func TestAgyKeepsEarlierConversations(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	old := f.agySession(t, model.StateStopped, "z")
	win := f.agySession(t, model.StateIdle, "p")
	for i, s := range []struct{ event, cid string }{
		{"SessionStart", "q"},  // /clear
		{"PreInvocation", "q"}, // same conversation: nothing to keep
		{"SessionStart", "r"},  // /clear again
		{"PreInvocation", "z"}, // the old row's conversation, resumed inside agy
	} {
		env := fakeProc(t, false)
		env["ATL_TASK"] = "fix"
		env["ATL_SESSION"] = itoa(win.ID)
		env["ATL_LAUNCH"] = strconv.FormatInt(f.get(t, win.ID).LaunchSeq, 10)
		if code, _, errs := agyRun(t, s.event, agyEvent(s.event, s.cid, "typed", true), envOf(env)); code != 0 {
			t.Fatalf("step %d: exit %d %s", i, code, errs)
		}
	}
	got, err := f.st.ListSessionTranscripts(ctx, []int64{old.ID, win.ID})
	if err != nil {
		t.Fatal(err)
	}
	if g := f.get(t, win.ID); g.ClaudeSessionID != "z" || strings.Join(got[win.ID], ",") != "p,q,r" || len(got[old.ID]) != 0 {
		t.Errorf("window row %q, transcripts %v", g.ClaudeSessionID, got)
	}
}
