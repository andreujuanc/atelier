package hook

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/andreujuanc/atelier/internal/config"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/store"
)

// TestMain lets tests re-exec the test binary as `atl hook <args>`. The
// tests themselves run without any ATL_* variable of the environment they
// run in (e.g. inside an atelier task, whose ATL_SANDBOX_ID would send the
// hooks to a gate), so neither they nor the processes they start see it.
func TestMain(m *testing.M) {
	switch os.Getenv("ATL_HOOK_TEST_MAIN") {
	case "1":
		os.Exit(Main(strings.Fields(os.Getenv("ATL_HOOK_TEST_ARGS"))))
	case "statusline":
		os.Exit(StatusLineMain(strings.Fields(os.Getenv("ATL_HOOK_TEST_ARGS"))))
	case "noop": // the bare start of a re-exec (see checkLatency)
		os.Exit(0)
	}
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "ATL_") {
			os.Unsetenv(k)
		}
	}
	os.Exit(m.Run())
}

var now = time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

type fixture struct {
	root string
	p    config.Paths
	st   *store.Store
	task *model.Task // slug "fix": api rw, docs ro
}

func setup(t *testing.T) *fixture {
	t.Helper()
	root := t.TempDir()
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	for k, v := range map[string]string{
		"HOME":            root,
		"ATL_WORKSPACE":   "", // never the developer's real workspace
		"ATL_REPOS":       filepath.Join(root, "repos"),
		"ATL_TASKS":       filepath.Join(root, "tasks"),
		"XDG_DATA_HOME":   filepath.Join(root, "data"),
		"XDG_STATE_HOME":  filepath.Join(root, "state"),
		"XDG_CONFIG_HOME": filepath.Join(root, "config"),
		"ATL_SESSION":     "",
		"ATL_TASK":        "",
		// Neither the harness nor agy's credentials or wrapper of an atl task
		// the tests may run in.
		"ATL_HARNESS":         "",
		"GEMINI_API_KEY":      "",
		"AGY_ADC_AUTH":        "",
		"ATL_AGY_WRAPPER_PID": "",
	} {
		t.Setenv(k, v)
	}
	p, err := config.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{
		p.RepoPath("api"), p.RepoPath("docs"), p.RepoPath("docs2"),
		p.WorktreePath("fix", "api"), p.TaskDir("other"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	st, err := store.Open(p.DB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	task := &model.Task{Slug: "fix", Title: "Fix", Status: model.StatusActive, Branch: "atl/fix",
		Repos: []model.TaskRepo{{Name: "api", Mode: model.ModeRW}, {Name: "docs", Mode: model.ModeRO}}}
	if err := st.CreateTask(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	other := &model.Task{Slug: "other", Title: "Other", Status: model.StatusActive, Branch: "atl/other", PortOffset: 100,
		Repos: []model.TaskRepo{{Name: "api", Mode: model.ModeRW}}}
	if err := st.CreateTask(context.Background(), other); err != nil {
		t.Fatal(err)
	}
	return &fixture{root: root, p: p, st: st, task: task}
}

func (f *fixture) session(t *testing.T, st model.SessionState, cid string) *model.Session {
	t.Helper()
	s := &model.Session{TaskID: f.task.ID, ClaudeSessionID: cid, TmuxTarget: "@3", Name: "claude-x", State: st,
		LastEventAt: now.Add(-time.Hour)}
	if err := f.st.CreateSession(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	return s
}

func (f *fixture) get(t *testing.T, id int64) *model.Session {
	t.Helper()
	s, err := f.st.GetSession(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func envOf(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

// A resume claims the session (live again) and then kills its old Claude,
// whose SessionEnd may come after the claim, even after the new launch is
// recorded: it carries its own launch (ATL_LAUNCH) and does not end the
// resumed session. The new Claude's own SessionEnd does.
func TestLateSessionEndOfOldLaunch(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	s := f.session(t, model.StateIdle, "cid")
	old := strconv.FormatInt(f.get(t, s.ID).LaunchSeq, 10) // the launch the old Claude was started for
	end := func(launch string) {
		t.Helper()
		in := Input{SessionID: "cid", Cwd: f.p.TaskDir("fix")}
		env := envOf(map[string]string{"ATL_SESSION": itoa(s.ID), "ATL_TASK": "fix", "ATL_LAUNCH": launch})
		if exit, msg, err := Handle(ctx, EventSessionEnd, in, env, f.st, f.p, now); exit != 0 || msg != "" || err != nil {
			t.Fatalf("Handle = %d, %q, %v", exit, msg, err)
		}
	}
	if err := f.st.SetSessionLaunch(ctx, s.ID, "@3", "claude-x"); err != nil {
		t.Fatal(err)
	}
	if err := f.st.SetSessionState(ctx, s.ID, model.StateStopped, now); err != nil {
		t.Fatal(err)
	}
	if ok, err := f.st.ClaimStopped(ctx, s.ID, now); !ok || err != nil {
		t.Fatalf("ClaimStopped: %v, %v", ok, err)
	}
	resumed := strconv.FormatInt(f.get(t, s.ID).LaunchSeq, 10)
	end(old) // between the claim and the new window's record
	if g := f.get(t, s.ID); g.State != model.StateIdle {
		t.Fatalf("the old Claude's SessionEnd before the launch was recorded: %s", g.State)
	}
	if err := f.st.SetSessionLaunch(ctx, s.ID, "@4", "claude-x"); err != nil {
		t.Fatal(err)
	}
	end(old)
	if g := f.get(t, s.ID); g.State != model.StateIdle {
		t.Fatalf("the old Claude's SessionEnd after the launch was recorded: %s", g.State)
	}
	end(resumed)
	if g := f.get(t, s.ID); g.State != model.StateEnded {
		t.Fatalf("the resumed Claude's SessionEnd: %s", g.State)
	}
}

// TestLateEventsOfOldLaunch: like its SessionEnd, the other events of a
// resumed session's old Claude (finishing its turn while being killed)
// leave the new launch's state alone, prompts included; the resumed
// Claude's own events apply.
func TestLateEventsOfOldLaunch(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	s := f.session(t, model.StateIdle, "cid")
	if err := f.st.SetSessionLaunch(ctx, s.ID, "@3", "claude-x"); err != nil {
		t.Fatal(err)
	}
	old := strconv.FormatInt(f.get(t, s.ID).LaunchSeq-1, 10) // the launch the old Claude was started for
	if err := f.st.SetSessionState(ctx, s.ID, model.StateStopped, now); err != nil {
		t.Fatal(err)
	}
	if ok, err := f.st.ClaimStopped(ctx, s.ID, now); !ok || err != nil {
		t.Fatalf("ClaimStopped: %v, %v", ok, err)
	}
	resumed := strconv.FormatInt(f.get(t, s.ID).LaunchSeq, 10)
	if err := f.st.SetSessionLaunch(ctx, s.ID, "@4", "claude-x"); err != nil {
		t.Fatal(err)
	}
	send := func(launch, event string, in Input) {
		t.Helper()
		in.SessionID, in.Cwd = "cid", f.p.TaskDir("fix")
		env := envOf(map[string]string{"ATL_SESSION": itoa(s.ID), "ATL_TASK": "fix", "ATL_LAUNCH": launch})
		if exit, msg, err := Handle(ctx, event, in, env, f.st, f.p, now); exit != 0 || msg != "" || err != nil {
			t.Fatalf("Handle(%s) = %d, %q, %v", event, exit, msg, err)
		}
	}
	want := func(step string, st model.SessionState) {
		t.Helper()
		if g := f.get(t, s.ID).State; g != st {
			t.Fatalf("%s: state = %s, want %s", step, g, st)
		}
	}
	permission := Input{NotificationType: "permission_prompt", Message: "Claude needs your permission to use Bash"}

	send(old, EventUserPromptSubmit, Input{})
	want("the old Claude's prompt", model.StateIdle)
	send(old, EventNotification, permission)
	want("the old Claude's permission notification", model.StateIdle)
	send(old, EventPermissionRequest, Input{ToolName: "Bash"})
	want("the old Claude's permission request", model.StateIdle)

	send(resumed, EventUserPromptSubmit, Input{})
	want("the resumed Claude's prompt", model.StateRunning)
	send(old, EventStop, Input{})
	want("the old Claude's stop", model.StateRunning)
	send(resumed, EventPermissionRequest, Input{ToolName: "Bash"})
	want("the resumed Claude's permission request", model.StateWaiting)
	send(old, EventPostToolUse, Input{ToolName: "Bash"})
	send(old, EventStop, Input{})
	want("the old Claude's tool and stop", model.StateWaiting)
	send(resumed, EventPostToolUse, Input{ToolName: "Bash"})
	want("the resumed Claude's tool", model.StateRunning)
	send(old, EventNotification, permission)
	want("the old Claude's permission notification, resumed", model.StateRunning)
	send(resumed, EventStop, Input{})
	want("the resumed Claude's stop", model.StateIdle)
}

func TestTransitions(t *testing.T) {
	cases := []struct {
		name    string
		from    model.SessionState
		event   string
		in      Input
		want    model.SessionState
		touched bool
	}{
		{"start from idle (/clear)", model.StateIdle, EventSessionStart, Input{SessionID: "new", Source: "clear"}, model.StateIdle, true},
		{"start resumes stopped", model.StateStopped, EventSessionStart, Input{SessionID: "new", Source: "resume"}, model.StateIdle, true},
		{"start resumes ended", model.StateEnded, EventSessionStart, Input{SessionID: "new", Source: "resume"}, model.StateIdle, true},
		{"compact keeps running", model.StateRunning, EventSessionStart, Input{SessionID: "new", Source: "compact"}, model.StateRunning, true},
		{"compact keeps waiting", model.StateWaiting, EventSessionStart, Input{SessionID: "new", Source: "compact"}, model.StateWaiting, true},
		{"compact keeps idle", model.StateIdle, EventSessionStart, Input{SessionID: "new", Source: "compact"}, model.StateIdle, true},
		{"start after SessionEnd (/clear)", model.StateEnded, EventSessionStart, Input{SessionID: "new", Source: "clear"}, model.StateIdle, true},
		{"prompt", model.StateIdle, EventUserPromptSubmit, Input{}, model.StateRunning, true},
		{"prompt from waiting", model.StateWaiting, EventUserPromptSubmit, Input{}, model.StateRunning, true},
		{"permission typed", model.StateRunning, EventNotification, Input{NotificationType: "permission_prompt", Message: "Claude needs your permission to use Bash"}, model.StateWaiting, true},
		{"permission untyped", model.StateRunning, EventNotification, Input{Message: "Claude needs your PERMISSION to use Bash"}, model.StateWaiting, true},
		{"idle notification typed", model.StateIdle, EventNotification, Input{NotificationType: "idle_prompt", Message: "Claude is waiting for your input"}, model.StateIdle, true},
		{"idle notification untyped", model.StateRunning, EventNotification, Input{Message: "Claude is waiting for your input"}, model.StateRunning, true},
		{"other typed notification mentioning permission", model.StateRunning, EventNotification, Input{NotificationType: "auth_success", Message: "permission granted"}, model.StateRunning, true},
		{"posttool clears waiting", model.StateWaiting, EventPostToolUse, Input{ToolName: "Bash"}, model.StateRunning, true},
		{"posttool leaves running", model.StateRunning, EventPostToolUse, Input{ToolName: "Bash"}, model.StateRunning, true},
		{"posttool leaves idle", model.StateIdle, EventPostToolUse, Input{ToolName: "Bash"}, model.StateIdle, true},
		{"posttool leaves stopped", model.StateStopped, EventPostToolUse, Input{}, model.StateStopped, true},
		{"permission request", model.StateRunning, EventPermissionRequest, Input{ToolName: "Bash", AgentID: "a1"}, model.StateWaiting, true},
		{"posttool failure clears waiting", model.StateWaiting, EventPostToolUseFailure, Input{ToolName: "Bash"}, model.StateRunning, true},
		{"posttool failure leaves idle", model.StateIdle, EventPostToolUseFailure, Input{ToolName: "Bash"}, model.StateIdle, true},
		{"stop", model.StateRunning, EventStop, Input{}, model.StateIdle, true},
		{"stop failure", model.StateRunning, EventStopFailure, Input{}, model.StateIdle, true},
		{"stop failure from waiting", model.StateWaiting, EventStopFailure, Input{}, model.StateIdle, true},
		{"interrupt", model.StateRunning, EventInterrupt, Input{}, model.StateIdle, true},
		{"interrupt at a permission prompt", model.StateWaiting, EventInterrupt, Input{}, model.StateIdle, true},
		{"session end", model.StateIdle, EventSessionEnd, Input{Source: "exit"}, model.StateEnded, true},
		{"session end from running", model.StateRunning, EventSessionEnd, Input{}, model.StateEnded, true},
		// A SessionEnd that comes after atl stopped the session itself (a
		// close stopped its sessions; a restart;
		// Recover) is its Claude being killed: the session stays resumable.
		{"late session end leaves stopped", model.StateStopped, EventSessionEnd, Input{}, model.StateStopped, true},
		// So does any other event: a turn its Claude was finishing when atl
		// stopped the session or closed the task. Only a SessionStart (its
		// resume) makes it live again.
		{"late stop leaves stopped", model.StateStopped, EventStop, Input{}, model.StateStopped, true},
		{"late stop leaves ended", model.StateEnded, EventStop, Input{}, model.StateEnded, true},
		{"late stop failure leaves stopped", model.StateStopped, EventStopFailure, Input{}, model.StateStopped, true},
		{"late interrupt leaves stopped", model.StateStopped, EventInterrupt, Input{}, model.StateStopped, true},
		{"late prompt leaves stopped", model.StateStopped, EventUserPromptSubmit, Input{}, model.StateStopped, true},
		{"late prompt leaves ended", model.StateEnded, EventUserPromptSubmit, Input{}, model.StateEnded, true},
		{"late permission notification leaves stopped", model.StateStopped, EventNotification, Input{NotificationType: "permission_prompt"}, model.StateStopped, true},
		{"late permission notification leaves ended", model.StateEnded, EventNotification, Input{NotificationType: "permission_prompt"}, model.StateEnded, true},
		{"late permission request leaves stopped", model.StateStopped, EventPermissionRequest, Input{ToolName: "Bash"}, model.StateStopped, true},
		{"late permission request leaves ended", model.StateEnded, EventPermissionRequest, Input{ToolName: "Bash"}, model.StateEnded, true},
		{"pretooluse no state change", model.StateRunning, EventPreToolUse, Input{ToolName: "Edit", ToolInput: json.RawMessage(`{"file_path":"x"}`)}, model.StateRunning, false},
		{"unknown event", model.StateRunning, "SubagentStop", Input{}, model.StateRunning, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := setup(t)
			s := f.session(t, c.from, "old")
			c.in.Cwd = f.p.TaskDir("fix")
			env := envOf(map[string]string{"ATL_SESSION": itoa(s.ID), "ATL_TASK": "fix"})
			exit, msg, err := Handle(context.Background(), c.event, c.in, env, f.st, f.p, now)
			if exit != 0 || msg != "" || err != nil {
				t.Fatalf("Handle = %d, %q, %v", exit, msg, err)
			}
			g := f.get(t, s.ID)
			if g.State != c.want {
				t.Errorf("state = %s, want %s", g.State, c.want)
			}
			if got := g.LastEventAt.Equal(now); got != c.touched {
				t.Errorf("last_event_at = %v (touched=%v, want %v)", g.LastEventAt, got, c.touched)
			}
			wantCID := "old"
			if c.event == EventSessionStart {
				wantCID = "new"
			}
			if g.ClaudeSessionID != wantCID || g.TmuxTarget != "@3" || g.Name != "claude-x" {
				t.Errorf("row = %+v", g)
			}
		})
	}
}

// TestPermissionPromptsPerAgent: a permission prompt keeps its session
// waiting while other agents (subagents running in parallel, or the main
// agent) run tools; only a tool call of the agent that asked ends it, and
// a session goes running once no agent has a prompt open. The end of the
// turn or a new prompt forgets the prompts; a compaction does not.
func TestPermissionPromptsPerAgent(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	s := f.session(t, model.StateRunning, "cid")
	env := envOf(map[string]string{"ATL_SESSION": itoa(s.ID), "ATL_TASK": "fix"})
	// send hands Handle the hook input as Claude Code sends it.
	send := func(event, agent, tool, extra string) {
		t.Helper()
		raw := `{"session_id":"cid","hook_event_name":"` + event + `","tool_name":"` + tool + `","tool_input":{"command":"x"}` + extra
		if agent != "" {
			raw += `,"agent_id":"` + agent + `","agent_type":"general-purpose"`
		}
		var in Input
		if err := json.Unmarshal([]byte(raw+"}"), &in); err != nil {
			t.Fatal(err)
		}
		in.Cwd = f.p.TaskDir("fix")
		if exit, msg, err := Handle(ctx, event, in, env, f.st, f.p, now); exit != 0 || msg != "" || err != nil {
			t.Fatalf("Handle(%s) = %d, %q, %v", event, exit, msg, err)
		}
	}
	want := func(step string, st model.SessionState) {
		t.Helper()
		if g := f.get(t, s.ID).State; g != st {
			t.Fatalf("%s: state = %s, want %s", step, g, st)
		}
	}

	send(EventPermissionRequest, "a1", "Bash", `,"permission_suggestions":[]`)
	want("subagent a1 asks", model.StateWaiting)
	send(EventPostToolUse, "a2", "Read", `,"tool_use_id":"t2","tool_response":{}`)
	want("subagent a2 ran a tool", model.StateWaiting)
	send(EventPostToolUse, "", "Grep", `,"tool_use_id":"t3","tool_response":{}`)
	want("the main agent ran a tool", model.StateWaiting)
	send(EventNotification, "", "", `,"notification_type":"permission_prompt","message":"Claude needs your permission to use Bash"`)
	want("the prompt's notification", model.StateWaiting)
	send(EventPermissionRequest, "", "WebFetch", "")
	send(EventPostToolUseFailure, "a1", "Bash", `,"tool_use_id":"t1","error":"exit 1","is_interrupt":false`)
	want("a1's prompt answered, the main agent's open", model.StateWaiting)
	send(EventPostToolUse, "", "WebFetch", `,"tool_use_id":"t4","tool_response":{}`)
	want("every prompt answered", model.StateRunning)

	// A compaction mid-turn keeps the prompts.
	send(EventPermissionRequest, "a1", "Bash", "")
	send(EventSessionStart, "", "", `,"source":"compact"`)
	send(EventPostToolUse, "a2", "Read", "")
	want("after a compaction", model.StateWaiting)

	// The end of the turn forgets them (a prompt denied: no tool call),
	// however it ends.
	for _, end := range []string{EventStop, EventStopFailure, EventInterrupt} {
		send(EventPermissionRequest, "a1", "Bash", "")
		send(end, "", "", "")
		want(end, model.StateIdle)
		send(EventNotification, "", "", `,"notification_type":"permission_prompt"`)
		send(EventPostToolUse, "a2", "Read", "")
		want("a prompt from before the "+end, model.StateRunning)
	}

	// So does a new prompt.
	send(EventPermissionRequest, "a1", "Bash", "")
	send(EventUserPromptSubmit, "", "", "")
	want("prompt", model.StateRunning)
	send(EventNotification, "", "", `,"notification_type":"permission_prompt"`)
	send(EventPostToolUse, "a2", "Read", "")
	want("a prompt from before the user's prompt", model.StateRunning)
}

// TestPermissionPromptLongAgentID: an agent id of any size is kept short,
// and its prompt is still answered by that agent only.
func TestPermissionPromptLongAgentID(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	s := f.session(t, model.StateRunning, "cid")
	env := envOf(map[string]string{"ATL_SESSION": itoa(s.ID), "ATL_TASK": "fix"})
	long := strings.Repeat("a", 1<<20)
	for _, step := range []struct {
		event, agent string
		want         model.SessionState
	}{
		{EventPermissionRequest, long, model.StateWaiting},
		{EventPostToolUse, "", model.StateWaiting},
		{EventPostToolUse, long, model.StateRunning},
		{EventPermissionRequest, long, model.StateWaiting},
	} {
		if _, _, err := Handle(ctx, step.event, Input{SessionID: "cid", AgentID: step.agent}, env, f.st, f.p, now); err != nil {
			t.Fatal(err)
		}
		if g := f.get(t, s.ID).State; g != step.want {
			t.Fatalf("%s: state = %s, want %s", step.event, g, step.want)
		}
	}
	// The open prompt is recorded under the cut id.
	if ok, err := f.st.ClosePrompt(ctx, s.ID, -1, long[:maxID], now); err != nil || !ok {
		t.Errorf("no prompt under the first %d bytes of the id: %v, %v", maxID, ok, err)
	}
}

func itoa(i int64) string { b, _ := json.Marshal(i); return string(b) }

func countSessions(t *testing.T, f *fixture) int {
	t.Helper()
	all, err := f.st.ListSessionsByState(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return len(all)
}

func TestSessionResolution(t *testing.T) {
	ctx := context.Background()

	t.Run("ATL_SESSION of another task falls back to claude id", func(t *testing.T) {
		f := setup(t)
		s := f.session(t, model.StateIdle, "c1")
		other := f.session(t, model.StateIdle, "c2")
		env := envOf(map[string]string{"ATL_SESSION": itoa(s.ID), "ATL_TASK": "other"})
		if _, _, err := Handle(ctx, EventUserPromptSubmit, Input{SessionID: "c2"}, env, f.st, f.p, now); err != nil {
			t.Fatal(err)
		}
		if f.get(t, s.ID).State != model.StateIdle || f.get(t, other.ID).State != model.StateRunning {
			t.Errorf("wrong row updated: %+v / %+v", f.get(t, s.ID), f.get(t, other.ID))
		}
	})

	t.Run("ATL_SESSION missing row and bad value fall back", func(t *testing.T) {
		f := setup(t)
		s := f.session(t, model.StateIdle, "c1")
		for _, v := range []string{"9999", "abc"} {
			env := envOf(map[string]string{"ATL_SESSION": v})
			if _, _, err := Handle(ctx, EventStop, Input{SessionID: "nope"}, env, f.st, f.p, now); err != nil {
				t.Fatal(err)
			}
		}
		if g := f.get(t, s.ID); g.LastEventAt.Equal(now) {
			t.Errorf("unrelated row touched: %+v", g)
		}
	})

	t.Run("claude id", func(t *testing.T) {
		f := setup(t)
		s := f.session(t, model.StateIdle, "c1")
		if _, _, err := Handle(ctx, EventUserPromptSubmit, Input{SessionID: "c1", Cwd: "/elsewhere"}, envOf(nil), f.st, f.p, now); err != nil {
			t.Fatal(err)
		}
		if g := f.get(t, s.ID); g.State != model.StateRunning || !g.LastEventAt.Equal(now) {
			t.Errorf("row = %+v", g)
		}
	})

	t.Run("cwd-derived task creates row on SessionStart", func(t *testing.T) {
		f := setup(t)
		in := Input{SessionID: "fresh", Cwd: filepath.Join(f.p.WorktreePath("fix", "api"), "sub", "dir")}
		if _, _, err := Handle(ctx, EventSessionStart, in, envOf(nil), f.st, f.p, now); err != nil {
			t.Fatal(err)
		}
		s, err := f.st.GetSessionByClaudeID(ctx, "fresh")
		if err != nil {
			t.Fatal(err)
		}
		if s.TaskID != f.task.ID || s.State != model.StateIdle || s.TmuxTarget != "" || !s.LastEventAt.Equal(now) || !s.CreatedAt.Equal(now) {
			t.Errorf("created row = %+v", s)
		}
		// A second SessionStart with the same claude id attaches, not duplicates.
		if _, _, err := Handle(ctx, EventSessionStart, in, envOf(nil), f.st, f.p, now); err != nil {
			t.Fatal(err)
		}
		if n := countSessions(t, f); n != 1 {
			t.Errorf("sessions = %d, want 1", n)
		}
	})

	t.Run("cwd via symlinked tasks dir", func(t *testing.T) {
		f := setup(t)
		link := filepath.Join(f.root, "tlink")
		if err := os.Symlink(f.p.Tasks, link); err != nil {
			t.Fatal(err)
		}
		in := Input{SessionID: "sym", Cwd: filepath.Join(link, "fix")}
		if _, _, err := Handle(ctx, EventSessionStart, in, envOf(nil), f.st, f.p, now); err != nil {
			t.Fatal(err)
		}
		if s, err := f.st.GetSessionByClaudeID(ctx, "sym"); err != nil || s.TaskID != f.task.ID {
			t.Errorf("session = %+v, %v", s, err)
		}
	})

	t.Run("ATL_TASK creates row on SessionStart", func(t *testing.T) {
		f := setup(t)
		in := Input{SessionID: "env", Cwd: "/somewhere/else"}
		if _, _, err := Handle(ctx, EventSessionStart, in, envOf(map[string]string{"ATL_TASK": "other"}), f.st, f.p, now); err != nil {
			t.Fatal(err)
		}
		s, err := f.st.GetSessionByClaudeID(ctx, "env")
		if err != nil {
			t.Fatal(err)
		}
		if task, _ := f.st.GetTaskBySlug(ctx, "other"); s.TaskID != task.ID {
			t.Errorf("row in task %d, want other", s.TaskID)
		}
	})

	t.Run("nested claude does not hijack the parent row", func(t *testing.T) {
		for _, source := range []string{"startup", "", "resume", "clear"} {
			f := setup(t)
			parent := f.session(t, model.StateRunning, "parent")
			env := envOf(map[string]string{"ATL_SESSION": itoa(parent.ID), "ATL_TASK": "fix"})
			cwd := f.p.WorktreePath("fix", "api")
			step := func(event string, in Input) {
				t.Helper()
				in.Cwd = cwd
				if exit, _, err := Handle(ctx, event, in, env, f.st, f.p, now); exit != 0 || err != nil {
					t.Fatalf("%s: %d, %v", event, exit, err)
				}
			}
			parentUntouched := func(what string) {
				t.Helper()
				if g := f.get(t, parent.ID); g.ClaudeSessionID != "parent" || g.State != model.StateRunning ||
					g.LastEventAt.Equal(now) || g.TmuxTarget != "@3" {
					t.Errorf("source %q, %s changed the parent row: %+v", source, what, g)
				}
			}
			child := func() *model.Session {
				t.Helper()
				c, err := f.st.GetSessionByClaudeID(ctx, "child")
				if err != nil {
					t.Fatalf("child row: %v", err)
				}
				return c
			}

			step(EventSessionStart, Input{SessionID: "child", Source: source})
			parentUntouched("child SessionStart")
			if c := child(); c.ID == parent.ID || c.TaskID != f.task.ID || c.TmuxTarget != "" || c.State != model.StateIdle {
				t.Errorf("child row = %+v", c)
			}
			step(EventUserPromptSubmit, Input{SessionID: "child"})
			step(EventNotification, Input{SessionID: "child", NotificationType: "permission_prompt"})
			if c := child(); c.State != model.StateWaiting {
				t.Errorf("child state = %s, want waiting", c.State)
			}
			step(EventPostToolUse, Input{SessionID: "child"})
			step(EventStop, Input{SessionID: "child"})
			parentUntouched("child Stop")
			if c := child(); c.State != model.StateIdle {
				t.Errorf("child state = %s, want idle", c.State)
			}
			step(EventSessionEnd, Input{SessionID: "child"})
			parentUntouched("child SessionEnd")
			if c := child(); c.State != model.StateEnded {
				t.Errorf("child state = %s, want ended", c.State)
			}
			if n := countSessions(t, f); n != 2 {
				t.Errorf("sessions = %d, want 2", n)
			}

			// /clear in the parent (SessionEnd, then SessionStart) still
			// moves the parent row to the new id.
			step(EventStop, Input{SessionID: "parent"})
			step(EventSessionEnd, Input{SessionID: "parent"})
			step(EventSessionStart, Input{SessionID: "parent2", Source: "clear"})
			if g := f.get(t, parent.ID); g.ClaudeSessionID != "parent2" || g.State != model.StateIdle || !g.LastEventAt.Equal(now) {
				t.Errorf("parent after /clear = %+v", g)
			}
			step(EventUserPromptSubmit, Input{SessionID: "parent2"})
			if g := f.get(t, parent.ID); g.State != model.StateRunning {
				t.Errorf("parent after prompt = %+v", g)
			}
			if c := child(); c.State != model.StateEnded {
				t.Errorf("parent event changed the child: %+v", c)
			}
		}
	})

	t.Run("nested event for unknown claude id is ignored", func(t *testing.T) {
		f := setup(t)
		parent := f.session(t, model.StateRunning, "parent")
		env := envOf(map[string]string{"ATL_SESSION": itoa(parent.ID)})
		for _, ev := range []string{EventStop, EventSessionEnd, EventUserPromptSubmit} {
			if _, _, err := Handle(ctx, ev, Input{SessionID: "stranger"}, env, f.st, f.p, now); err != nil {
				t.Fatal(err)
			}
		}
		if g := f.get(t, parent.ID); g.State != model.StateRunning || g.LastEventAt.Equal(now) {
			t.Errorf("parent row changed: %+v", g)
		}
	})

	t.Run("launched session without claude id", func(t *testing.T) {
		f := setup(t)
		s := f.session(t, model.StateIdle, "")
		env := envOf(map[string]string{"ATL_SESSION": itoa(s.ID), "ATL_TASK": "fix"})
		// A non-SessionStart event with no row for its id falls back to ATL_SESSION.
		if _, _, err := Handle(ctx, EventUserPromptSubmit, Input{SessionID: "c1"}, env, f.st, f.p, now); err != nil {
			t.Fatal(err)
		}
		if g := f.get(t, s.ID); g.State != model.StateRunning || g.ClaudeSessionID != "" {
			t.Errorf("row = %+v", g)
		}
		// The first SessionStart (startup) records the id on the launched row.
		if _, _, err := Handle(ctx, EventSessionStart, Input{SessionID: "c1", Source: "startup"}, env, f.st, f.p, now); err != nil {
			t.Fatal(err)
		}
		if g := f.get(t, s.ID); g.ClaudeSessionID != "c1" || g.State != model.StateIdle {
			t.Errorf("row = %+v", g)
		}
		if n := countSessions(t, f); n != 1 {
			t.Errorf("sessions = %d, want 1", n)
		}
	})

	t.Run("ATL_SESSION without claude id prefers the row matching the id", func(t *testing.T) {
		f := setup(t)
		s := f.session(t, model.StateIdle, "")
		other := f.session(t, model.StateIdle, "c9")
		env := envOf(map[string]string{"ATL_SESSION": itoa(s.ID)})
		if _, _, err := Handle(ctx, EventUserPromptSubmit, Input{SessionID: "c9"}, env, f.st, f.p, now); err != nil {
			t.Fatal(err)
		}
		if f.get(t, s.ID).State != model.StateIdle || f.get(t, other.ID).State != model.StateRunning {
			t.Errorf("wrong row updated: %+v / %+v", f.get(t, s.ID), f.get(t, other.ID))
		}
	})

	t.Run("no row created outside tasks or for other events", func(t *testing.T) {
		f := setup(t)
		for _, c := range []struct {
			event string
			in    Input
		}{
			{EventSessionStart, Input{SessionID: "a", Cwd: f.p.RepoPath("api")}},
			{EventSessionStart, Input{SessionID: "b", Cwd: f.p.Tasks}},
			{EventSessionStart, Input{SessionID: "c", Cwd: f.p.TaskDir("unknown-task")}},
			{EventSessionStart, Input{SessionID: "d", Cwd: f.p.Tasks + "x/fix"}},
			{EventUserPromptSubmit, Input{SessionID: "e", Cwd: f.p.TaskDir("fix")}},
			{EventStop, Input{SessionID: "f", Cwd: f.p.TaskDir("fix")}},
		} {
			exit, _, err := Handle(ctx, c.event, c.in, envOf(nil), f.st, f.p, now)
			if exit != 0 || err != nil {
				t.Errorf("%s %+v: %d, %v", c.event, c.in, exit, err)
			}
		}
		if n := countSessions(t, f); n != 0 {
			t.Errorf("sessions = %d, want 0", n)
		}
	})
}

func toolInput(key, path string) json.RawMessage {
	b, _ := json.Marshal(map[string]string{key: path, "content": "x"})
	return b
}

func TestROGuard(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	docs := f.p.RepoPath("docs")
	taskDir := f.p.TaskDir("fix")
	if err := os.Symlink(docs, filepath.Join(taskDir, "docs-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(docs, "new.md"), filepath.Join(taskDir, "dangling")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(docs, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{
		"sublink":  filepath.Join(docs, "sub"),
		"rel-link": "sublink/../y.md", // relative target whose ".." applies after sublink
		"loop1":    "loop2",
		"loop2":    "loop1",
	} {
		if err := os.Symlink(target, filepath.Join(taskDir, link)); err != nil {
			t.Fatal(err)
		}
	}
	// <taskDir>/tilde/~ is a literal "~" directory linking into ro: a
	// "~/a.md" target from that cwd must be checked unexpanded too.
	if err := os.MkdirAll(filepath.Join(taskDir, "tilde"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(docs, filepath.Join(taskDir, "tilde", "~")); err != nil {
		t.Fatal(err)
	}
	taskEnv := envOf(map[string]string{"ATL_TASK": "fix"})
	sep := string(filepath.Separator)

	cases := []struct {
		name    string
		key     string
		path    string
		cwd     string
		env     func(string) string
		block   bool
		wantErr bool
	}{
		{"absolute inside ro", "file_path", filepath.Join(docs, "sub", "a.md"), taskDir, taskEnv, true, false},
		{"ro root itself", "file_path", docs, taskDir, taskEnv, true, false},
		{"non-existent deep path inside ro", "file_path", filepath.Join(docs, "x", "y", "z.go"), taskDir, taskEnv, true, false},
		{"unclean path into ro", "file_path", filepath.Join(f.p.Repos, "api", "..", "docs", "a.md"), taskDir, taskEnv, true, false},
		{"relative via cwd", "file_path", "../../repos/docs/a.md", taskDir, taskEnv, true, false},
		{"symlink into ro", "file_path", filepath.Join(taskDir, "docs-link", "sub", "a.md"), taskDir, taskEnv, true, false},
		{"dangling symlink into ro", "file_path", filepath.Join(taskDir, "dangling"), taskDir, taskEnv, true, false},
		{"dotdot after symlink into ro subdir", "file_path", taskDir + sep + "sublink" + sep + ".." + sep + "x.md", taskDir, taskEnv, true, false},
		{"relative dotdot after symlink", "file_path", "sublink/../x.md", taskDir, taskEnv, true, false},
		{"relative dotdot after symlink, deep", "file_path", "sublink/../new/dir/x.md", taskDir, taskEnv, true, false},
		{"symlink target with dotdot", "file_path", filepath.Join(taskDir, "rel-link"), taskDir, taskEnv, true, false},
		{"missing dir then dotdot then symlink", "file_path", taskDir + sep + "nope" + sep + ".." + sep + "sublink" + sep + "a.md", taskDir, taskEnv, true, false},
		{"dotdot within rw allowed", "file_path", taskDir + sep + "api" + sep + ".." + sep + "api" + sep + "main.go", taskDir, taskEnv, false, false},
		{"symlink loop fails open", "file_path", filepath.Join(taskDir, "loop1", "x"), taskDir, taskEnv, false, true},
		{"notebook_path inside ro", "notebook_path", filepath.Join(docs, "nb.ipynb"), taskDir, taskEnv, true, false},
		{"rw worktree allowed", "file_path", filepath.Join(f.p.WorktreePath("fix", "api"), "main.go"), taskDir, taskEnv, false, false},
		{"relative rw allowed", "file_path", "api/main.go", taskDir, taskEnv, false, false},
		{"rw canonical clone blocked", "file_path", filepath.Join(f.p.RepoPath("api"), "main.go"), taskDir, taskEnv, true, false},
		{"sibling prefix allowed", "file_path", filepath.Join(f.p.RepoPath("docs2"), "a.md"), taskDir, taskEnv, false, false},
		{"task from cwd", "file_path", filepath.Join(docs, "a.md"), filepath.Join(taskDir, "api"), envOf(nil), true, false},
		{"unknown task fails open", "file_path", filepath.Join(docs, "a.md"), "/tmp", envOf(map[string]string{"ATL_TASK": "nope"}), false, true},
		{"task without ro repos", "file_path", filepath.Join(docs, "a.md"), taskDir, envOf(map[string]string{"ATL_TASK": "other"}), false, false},
		{"missing path fails open", "command", "ls", taskDir, taskEnv, false, true},
		{"tilde expands to home", "file_path", "~/repos/docs/a.md", taskDir, taskEnv, true, false},
		{"tilde without cwd still expanded", "file_path", "~/repos/docs", "", taskEnv, true, false},
		{"bare tilde is home, allowed", "file_path", "~", taskDir, taskEnv, false, false},
		{"tilde literal under cwd", "file_path", "~/a.md", filepath.Join(taskDir, "tilde"), taskEnv, true, false},
		{"tilde into rw canonical blocked", "file_path", "~/repos/api/main.go", taskDir, taskEnv, true, false},
		// On a case-insensitive file system these land in the clones.
		{"case-variant repo name into ro", "file_path", filepath.Join(f.p.Repos, "DOCS", "a.md"), taskDir, taskEnv, true, false},
		{"case-variant repos dir into ro", "file_path", filepath.Join(filepath.Dir(f.p.Repos), "REPOS", "docs", "a.md"), taskDir, taskEnv, true, false},
		{"case-variant rw canonical clone blocked", "file_path", filepath.Join(f.p.Repos, "API", "main.go"), taskDir, taskEnv, true, false},
		{"case-variant relative into ro", "file_path", "../../Repos/Docs/a.md", taskDir, taskEnv, true, false},
		{"case-variant sibling prefix allowed", "file_path", filepath.Join(f.p.Repos, "DOCS2", "a.md"), taskDir, taskEnv, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := Input{SessionID: "s", Cwd: c.cwd, ToolName: "Write", ToolInput: toolInput(c.key, c.path)}
			exit, msg, err := Handle(ctx, EventPreToolUse, in, c.env, f.st, f.p, now)
			if c.block {
				want := "is inside read-only repo docs; edit it in a rw repo instead"
				if strings.Contains(strings.ToLower(c.path), "api") {
					want = "is inside the original clone of api; edit the task's worktree " + f.p.WorktreePath("fix", "api") + " instead"
				}
				if exit != 2 || !strings.Contains(msg, want) ||
					!strings.HasPrefix(msg, "atelier: /") || err != nil {
					t.Errorf("want block, got %d %q %v", exit, msg, err)
				}
			} else if exit != 0 || msg != "" {
				t.Errorf("want allow, got %d %q %v", exit, msg, err)
			}
			if (err != nil) != c.wantErr {
				t.Errorf("err = %v, wantErr %v", err, c.wantErr)
			}
		})
	}

	t.Run("every target key checked", func(t *testing.T) {
		ro := filepath.Join(docs, "a.md")
		rw := filepath.Join(f.p.WorktreePath("fix", "api"), "x")
		q := func(s string) string { b, _ := json.Marshal(s); return string(b) }
		for _, c := range []struct {
			input string
			block bool
		}{
			{`{"file_path":` + q(ro) + `,"File_Path":` + q(rw) + `}`, true},
			{`{"File_Path":` + q(ro) + `,"file_path":` + q(rw) + `}`, false},
			{`{"notebook_path":` + q(ro) + `,"file_path":` + q(rw) + `}`, true},
			{`{"file_path":` + q(rw) + `,"notebook_path":` + q(ro) + `}`, true},
			{`{"file_path":` + q(ro) + `,"file_path":` + q(rw) + `}`, false},
			{`{"file_path":` + q(rw) + `,"file_path":` + q(ro) + `}`, true},
			{`{"file_path":7,"notebook_path":` + q(ro) + `}`, true},
		} {
			in := Input{Cwd: taskDir, ToolName: "Write", ToolInput: json.RawMessage(c.input)}
			exit, msg, err := Handle(ctx, EventPreToolUse, in, taskEnv, f.st, f.p, now)
			if c.block && (exit != 2 || !strings.Contains(msg, "inside read-only repo docs")) {
				t.Errorf("%s: want block, got %d %q %v", c.input, exit, msg, err)
			}
			if !c.block && exit != 0 {
				t.Errorf("%s: want allow, got %d %q %v", c.input, exit, msg, err)
			}
		}
	})

	t.Run("task via session row", func(t *testing.T) {
		s := f.session(t, model.StateRunning, "guard-cid")
		for _, env := range []func(string) string{envOf(map[string]string{"ATL_SESSION": itoa(s.ID)}), envOf(nil)} {
			in := Input{SessionID: "guard-cid", Cwd: "/tmp", ToolInput: toolInput("file_path", filepath.Join(docs, "a.md"))}
			if exit, _, err := Handle(ctx, EventPreToolUse, in, env, f.st, f.p, now); exit != 2 || err != nil {
				t.Errorf("exit = %d, %v", exit, err)
			}
		}
		if g := f.get(t, s.ID); g.State != model.StateRunning || g.LastEventAt.Equal(now) {
			t.Errorf("PreToolUse changed the row: %+v", g)
		}
	})

	t.Run("symlinked repos root", func(t *testing.T) {
		// Paths.Repos itself reached through a symlink: compare against the real root too.
		g := setup(t)
		real := filepath.Join(g.root, "real-repos")
		if err := os.Rename(g.p.Repos, real); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(real, g.p.Repos); err != nil {
			t.Fatal(err)
		}
		in := Input{Cwd: g.p.TaskDir("fix"), ToolInput: toolInput("file_path", filepath.Join(real, "docs", "a.md"))}
		if exit, _, err := Handle(ctx, EventPreToolUse, in, envOf(map[string]string{"ATL_TASK": "fix"}), g.st, g.p, now); exit != 2 {
			t.Errorf("exit = %d, %v", exit, err)
		}
	})
}

// TestUnreadableInput covers PreToolUse input that is oversized, truncated
// or malformed: the guard still runs on a recoverable path, and oversized
// input it cannot clear is refused.
func TestUnreadableInput(t *testing.T) {
	f := setup(t)
	old := maxInput
	maxInput = 4096
	t.Cleanup(func() { maxInput = old })
	docs := filepath.Join(f.p.RepoPath("docs"), "a.md")
	rw := filepath.Join(f.p.WorktreePath("fix", "api"), "main.go")
	big := strings.Repeat("x", 10000)
	head := func(path string) string {
		return `{"session_id":"s","cwd":"` + f.p.TaskDir("fix") + `","hook_event_name":"PreToolUse","tool_name":"Write","tool_input":{"file_path":"` + path + `","content":"`
	}
	env := envOf(map[string]string{"ATL_TASK": "fix"})
	for _, c := range []struct {
		name, event, stdin, wantErr string
		want                        int
	}{
		{"oversized write into ro", EventPreToolUse, head(docs) + big + `"}}`, "inside read-only repo docs", 2},
		{"oversized write into rw refused", EventPreToolUse, head(rw) + big + `"}}`, "exceeds 4096 bytes", 2},
		{"oversized without recoverable path refused", EventPreToolUse,
			`{"session_id":"s","tool_name":"Write","tool_input":{"content":"` + big + `","file_path":"` + docs + `"}}`, "exceeds 4096 bytes", 2},
		{"truncated write into ro", EventPreToolUse, head(docs) + "abc", "inside read-only repo docs", 2},
		{"truncated notebook into ro", EventPreToolUse,
			`{"cwd":"/","tool_input":{"notebook_path":"` + docs + `","new_source":"x`, "inside read-only repo docs", 2},
		{"truncated write into rw allowed", EventPreToolUse, head(rw) + "abc", "", 0},
		{"truncated duplicate key, last ro", EventPreToolUse,
			`{"cwd":"/","tool_input":{"file_path":"` + rw + `","file_path":"` + docs + `","content":"x`, "inside read-only repo docs", 2},
		{"truncated duplicate key, last rw", EventPreToolUse,
			`{"cwd":"/","tool_input":{"file_path":"` + docs + `","file_path":"` + rw + `","content":"x`, "", 0},
		{"truncated notebook ro beside rw file_path", EventPreToolUse,
			`{"cwd":"/","tool_input":{"notebook_path":"` + docs + `","file_path":"` + rw + `","new_source":"x`, "inside read-only repo docs", 2},
		{"truncated later tool_input wins", EventPreToolUse,
			`{"cwd":"/","tool_input":{"file_path":"` + docs + `"},"tool_input":{"file_path":"` + rw + `","content":"x`, "", 0},
		{"malformed without path fails open", EventPreToolUse, `{"tool_input":`, "", 0},
		{"wrongly typed fields before the path", EventPreToolUse,
			`{"session_id":5,"cwd":["/"],"tool_name":{},"hook_event_name":null,"tool_input":{"file_path":"` + docs + `","content":"x"}}`,
			"inside read-only repo docs", 2},
		{"truncated after wrongly typed fields", EventPreToolUse,
			`{"session_id":5,"cwd":"/","tool_input":{"file_path":"` + docs + `","content":"x`, "inside read-only repo docs", 2},
		{"truncated after nested values", EventPreToolUse,
			`{"x":{"a":[1,{"b":[]}],"c":{}},"cwd":"/","tool_input":{"edits":[{"old_string":"a","new_string":{"n":[2]}}],"file_path":"` + docs + `","content":"x`,
			"inside read-only repo docs", 2},
		{"truncated after a wrongly typed tool_input", EventPreToolUse,
			`{"cwd":"/","tool_input":"x","tool_input":{"file_path":"` + docs + `","content":"x`, "inside read-only repo docs", 2},
		{"truncated after a tool_input array", EventPreToolUse,
			`{"cwd":"/","tool_input":[{"file_path":"` + rw + `"}],"tool_input":{"file_path":"` + docs + `","content":"x`, "inside read-only repo docs", 2},
		{"oversized Stop ignored", EventStop, `{"session_id":"s","x":"` + big + `"}`, "", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			var outb, errb bytes.Buffer
			code := run([]string{c.event}, strings.NewReader(c.stdin), &outb, &errb, env)
			if outb.Len() != 0 {
				t.Errorf("unexpected stdout %q", outb.String())
			}
			if code != c.want || !strings.Contains(errb.String(), c.wantErr) {
				t.Errorf("exit=%d stderr=%q; want %d with %q", code, errb.String(), c.want, c.wantErr)
			}
			if c.want == 0 && errb.Len() != 0 {
				t.Errorf("unexpected stderr %q", errb.String())
			}
		})
	}
}

// runMain re-execs the test binary as `atl hook <args>`.
func runMain(t *testing.T, args, stdin string) (exit int, stdout, stderr string, wall time.Duration) {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "ATL_HOOK_TEST_MAIN=1", "ATL_HOOK_TEST_ARGS="+args)
	cmd.Stdin = strings.NewReader(stdin)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	start := time.Now()
	err := cmd.Run()
	wall = time.Since(start)
	if ee, ok := err.(*exec.ExitError); ok {
		exit = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return exit, out.String(), errb.String(), wall
}

// latencyLimit bounds the median wall time a re-exec'd hook or status line
// adds to a bare start of the test binary: SPEC's budget for `atl hook`.
// test/hook_latency_test.go holds the built atl to the same budget, with
// process start and every package init counted.
const latencyLimit = 50 * time.Millisecond

// checkLatency fails t if one call of measure (a re-exec of the test
// binary as the hook or status line; it returns the wall time) takes more
// than latencyLimit over a bare re-exec, in median. Each round runs 7
// calls, each next to a bare re-exec, after a warm-up. A loaded machine
// (go test runs packages in parallel) slows process starts and the
// database alike, so a round over the limit is run again, up to 3 rounds:
// a real slowdown fails them all.
func checkLatency(t *testing.T, name string, measure func() time.Duration) {
	t.Helper()
	bare := func() time.Duration {
		cmd := exec.Command(os.Args[0])
		cmd.Env = append(os.Environ(), "ATL_HOOK_TEST_MAIN=noop")
		start := time.Now()
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
		return time.Since(start)
	}
	median := func(d []time.Duration) time.Duration {
		sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
		return d[len(d)/2]
	}
	measure() // warm the page cache
	var excess time.Duration
	for round := 1; round <= 3; round++ {
		var walls, bases []time.Duration
		for i := 0; i < 7; i++ {
			bases = append(bases, bare())
			walls = append(walls, measure())
		}
		m, b := median(walls), median(bases)
		excess = m - b
		t.Logf("%s wall time (re-exec of test binary), round %d: min %v, median %v, max %v; bare start median %v",
			name, round, walls[0], m, walls[len(walls)-1], b)
		if excess <= latencyLimit {
			return
		}
	}
	t.Errorf("%s: median latency over a bare start %v exceeds %v in 3 rounds", name, excess, latencyLimit)
}

func readLog(t *testing.T, p config.Paths) string {
	t.Helper()
	b, err := os.ReadFile(p.HookLog())
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

func TestMainProcess(t *testing.T) {
	f := setup(t)
	s := f.session(t, model.StateIdle, "c-main")
	f.st.Close() // the child opens its own handle

	t.Run("malformed JSON is logged, exit 0", func(t *testing.T) {
		exit, out, _, _ := runMain(t, "Stop", "{not json")
		if exit != 0 || out != "" {
			t.Errorf("exit=%d stdout=%q", exit, out)
		}
		log := readLog(t, f.p)
		if !strings.Contains(log, "event=Stop") || !strings.Contains(log, "decode hook input") {
			t.Errorf("hook.log = %q", log)
		}
		line := strings.SplitN(log, " ", 2)[0]
		if _, err := time.Parse(time.RFC3339, line); err != nil {
			t.Errorf("log line does not start with RFC3339 timestamp: %q", log)
		}
	})

	t.Run("malformed JSON on PreToolUse fails open", func(t *testing.T) {
		if exit, out, _, _ := runMain(t, "PreToolUse", "]]"); exit != 0 || out != "" {
			t.Errorf("exit=%d stdout=%q", exit, out)
		}
	})

	t.Run("missing event is logged", func(t *testing.T) {
		if exit, out, _, _ := runMain(t, "", "{}"); exit != 0 || out != "" {
			t.Errorf("exit=%d stdout=%q", exit, out)
		}
		if !strings.Contains(readLog(t, f.p), "missing event") {
			t.Errorf("hook.log = %q", readLog(t, f.p))
		}
	})

	t.Run("state update, no stdout", func(t *testing.T) {
		exit, out, errOut, _ := runMain(t, "UserPromptSubmit", `{"session_id":"c-main","cwd":"/x","hook_event_name":"UserPromptSubmit","prompt":"hi"}`)
		if exit != 0 || out != "" || errOut != "" {
			t.Errorf("exit=%d stdout=%q stderr=%q", exit, out, errOut)
		}
		st, err := store.Open(f.p.DB)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if g, _ := st.GetSession(context.Background(), s.ID); g.State != model.StateRunning {
			t.Errorf("state = %s", g.State)
		}
	})

	t.Run("ro block prints to stderr, exit 2", func(t *testing.T) {
		in, _ := json.Marshal(Input{SessionID: "c-main", Cwd: f.p.TaskDir("fix"), HookEventName: "PreToolUse",
			ToolName: "Edit", ToolInput: toolInput("file_path", filepath.Join(f.p.RepoPath("docs"), "README.md"))})
		exit, out, errOut, _ := runMain(t, "PreToolUse", string(in))
		if exit != 2 || out != "" || !strings.Contains(errOut, "inside read-only repo docs") {
			t.Errorf("exit=%d stdout=%q stderr=%q", exit, out, errOut)
		}
	})

	t.Run("unset ATL_REPOS is logged, exit 0", func(t *testing.T) {
		t.Setenv("ATL_REPOS", "")
		in, _ := json.Marshal(Input{SessionID: "c-main", Cwd: f.p.TaskDir("fix"), HookEventName: "PreToolUse",
			ToolName: "Edit", ToolInput: toolInput("file_path", filepath.Join(f.p.RepoPath("docs"), "README.md"))})
		if exit, out, _, _ := runMain(t, "PreToolUse", string(in)); exit != 0 || out != "" {
			t.Errorf("exit=%d stdout=%q", exit, out)
		}
		if log := readLog(t, f.p); !strings.Contains(log, "event=PreToolUse session_id=c-main error=ro guard: repos dir not set") {
			t.Errorf("hook.log = %q", log)
		}
	})

	t.Run("large write into ro is blocked", func(t *testing.T) {
		b, _ := json.Marshal(map[string]string{"file_path": filepath.Join(f.p.RepoPath("docs"), "big.txt"),
			"content": strings.Repeat("0123456789abcdef", 1<<17)}) // 2 MiB
		in, _ := json.Marshal(Input{SessionID: "c-main", Cwd: f.p.TaskDir("fix"), HookEventName: "PreToolUse",
			ToolName: "Write", ToolInput: b})
		exit, out, errOut, _ := runMain(t, "PreToolUse", string(in))
		if exit != 2 || out != "" || !strings.Contains(errOut, "inside read-only repo docs") {
			t.Errorf("exit=%d stdout=%q stderr=%q", exit, out, errOut)
		}
	})

	t.Run("ro guard latency", func(t *testing.T) {
		if raceEnabled {
			t.Skip("race-instrumented binaries start too slowly to measure hook latency")
		}
		for _, c := range []struct {
			name, target, wantErr string
			want                  int
		}{
			{"block in ro repo", filepath.Join(f.p.RepoPath("docs"), "README.md"), "inside read-only repo docs", 2},
			{"allow in rw worktree", filepath.Join(f.p.WorktreePath("fix", "api"), "x.go"), "", 0},
		} {
			in, _ := json.Marshal(Input{SessionID: "c-main", Cwd: f.p.TaskDir("fix"), HookEventName: "PreToolUse",
				ToolName: "Edit", ToolInput: toolInput("file_path", c.target)})
			checkLatency(t, "PreToolUse hook, "+c.name, func() time.Duration {
				exit, out, errOut, wall := runMain(t, "PreToolUse", string(in))
				if exit != c.want || out != "" || !strings.Contains(errOut, c.wantErr) || (c.wantErr == "" && errOut != "") {
					t.Fatalf("exit=%d stdout=%q stderr=%q", exit, out, errOut)
				}
				return wall
			})
		}
	})

	t.Run("latency", func(t *testing.T) {
		if raceEnabled {
			t.Skip("race-instrumented binaries start too slowly to measure hook latency")
		}
		in := `{"session_id":"c-main","cwd":"` + f.p.TaskDir("fix") + `","hook_event_name":"SessionStart","source":"startup","transcript_path":"/tmp/t.jsonl"}`
		checkLatency(t, "SessionStart hook", func() time.Duration {
			exit, out, errOut, wall := runMain(t, "SessionStart", in)
			if exit != 0 || errOut != "" || !strings.Contains(sessionStartContext(t, out), "- Slug: fix") {
				t.Fatalf("exit=%d stdout=%q stderr=%q", exit, out, errOut)
			}
			return wall
		})
		if strings.Contains(readLog(t, f.p), "SessionStart") {
			t.Errorf("unexpected errors logged: %s", readLog(t, f.p))
		}
	})
}

// TestROGuardRepoAddedLater: the guard reads the task's repos from the DB
// on every call, so an ro repo added to a running task (atl repo add) is
// protected immediately, with no session restart.
func TestROGuardRepoAddedLater(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	target := filepath.Join(f.p.RepoPath("docs2"), "a.md")
	in := Input{SessionID: "s", Cwd: f.p.TaskDir("fix"), ToolName: "Edit", ToolInput: toolInput("file_path", target)}
	env := envOf(map[string]string{"ATL_TASK": "fix"})
	if exit, msg, err := Handle(ctx, EventPreToolUse, in, env, f.st, f.p, now); exit != 0 || err != nil {
		t.Fatalf("before add: %d %q %v", exit, msg, err)
	}
	if err := f.st.AddTaskRepo(ctx, f.task.ID, model.TaskRepo{Name: "docs2", Mode: model.ModeRO}); err != nil {
		t.Fatal(err)
	}
	exit, msg, err := Handle(ctx, EventPreToolUse, in, env, f.st, f.p, now)
	if exit != 2 || err != nil || !strings.Contains(msg, "inside read-only repo docs2") {
		t.Fatalf("after add: %d %q %v", exit, msg, err)
	}
}

// TestROGuardNoReposDir: without a repos dir (the hook's $ATL_REPOS unset)
// the guard cannot find the clones: it allows the call, with an error for
// hook.log so the guard is not off unnoticed. A task with no repos has
// nothing to guard: allowed, nothing to log.
func TestROGuardNoReposDir(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	p := f.p
	p.Repos = ""
	target := filepath.Join(f.p.RepoPath("docs"), "a.md")
	in := Input{SessionID: "s", Cwd: f.p.TaskDir("fix"), ToolName: "Edit", ToolInput: toolInput("file_path", target)}
	exit, msg, err := Handle(ctx, EventPreToolUse, in, envOf(map[string]string{"ATL_TASK": "fix"}), f.st, p, now)
	if exit != 0 || msg != "" || err == nil || !strings.Contains(err.Error(), "repos dir not set") {
		t.Errorf("repos dir unset: %d %q %v", exit, msg, err)
	}

	empty := &model.Task{Slug: "bare", Title: "Bare", Status: model.StatusActive, Branch: "atl/bare", PortOffset: 200}
	if err := f.st.CreateTask(ctx, empty); err != nil {
		t.Fatal(err)
	}
	in.Cwd = f.p.TaskDir("bare")
	env := envOf(map[string]string{"ATL_TASK": "bare"})
	for _, q := range []config.Paths{p, f.p} {
		if exit, msg, err := Handle(ctx, EventPreToolUse, in, env, f.st, q, now); exit != 0 || msg != "" || err != nil {
			t.Errorf("no repos (repos dir %q): %d %q %v", q.Repos, exit, msg, err)
		}
	}
}

// TestWithinFold: whole components compared with case folding, including
// folds that change the byte length.
func TestWithinFold(t *testing.T) {
	for _, c := range []struct {
		root, path string
		want       bool
	}{
		{"/r/docs", "/r/docs", true},
		{"/r/docs", "/r/docs/a.md", true},
		{"/r/docs", "/R/DOCS/a.md", true},
		{"/r/docs", "/r/Docs", true},
		{"/r/kit", "/r/\u212ait/a", true}, // KELVIN SIGN folds to k (3 bytes vs 1)
		{"/r/\u212ait", "/r/KIT", true},
		{"/r/sub", "/r/\u017fub/a", true}, // LATIN SMALL LETTER LONG S folds to s
		{"/r/docs", "/r/docs2/a.md", false},
		{"/r/docs", "/r/DOCS2", false},
		{"/r/docs", "/r/doc", false},
		{"/r/docs", "/r", false},
		{"/r/docs", "/", false},
		{"/r/docs", "/x/docs/a", false},
		{"/", "/", true},
		{"/", "/a/b", true},
	} {
		if got := withinFold(c.root, c.path); got != c.want {
			t.Errorf("withinFold(%q, %q) = %v, want %v", c.root, c.path, got, c.want)
		}
	}
}

// TestTranscriptPath: SessionStart (every source) stores transcript_path;
// other events fill it only while empty and never overwrite it.
func TestTranscriptPath(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	s := f.session(t, model.StateIdle, "")
	env := envOf(map[string]string{"ATL_SESSION": itoa(s.ID), "ATL_TASK": "fix"})
	cwd := f.p.TaskDir("fix")
	step := func(event string, in Input, want string) {
		t.Helper()
		in.Cwd = cwd
		if _, _, err := Handle(ctx, event, in, env, f.st, f.p, now); err != nil {
			t.Fatalf("%s: %v", event, err)
		}
		if got := f.get(t, s.ID).TranscriptPath; got != want {
			t.Fatalf("after %s %+v: transcript = %q, want %q", event, in, got, want)
		}
	}
	step(EventUserPromptSubmit, Input{}, "")                                               // no path: nothing
	step(EventUserPromptSubmit, Input{TranscriptPath: "/t/early.jsonl"}, "/t/early.jsonl") // fills empty
	step(EventStop, Input{TranscriptPath: "/t/other.jsonl"}, "/t/early.jsonl")             // never overwrites
	step(EventSessionStart, Input{SessionID: "c1", Source: "startup", TranscriptPath: "/t/c1.jsonl"}, "/t/c1.jsonl")
	step(EventNotification, Input{SessionID: "c1", Message: "x", TranscriptPath: "/t/zz.jsonl"}, "/t/c1.jsonl")
	step(EventPostToolUse, Input{SessionID: "c1", TranscriptPath: "/t/zz.jsonl"}, "/t/c1.jsonl")
	step(EventSessionEnd, Input{SessionID: "c1", TranscriptPath: "/t/zz.jsonl"}, "/t/c1.jsonl")
	step(EventSessionStart, Input{SessionID: "c2", Source: "resume", TranscriptPath: "/t/c2.jsonl"}, "/t/c2.jsonl")
	step(EventSessionStart, Input{SessionID: "c3", Source: "compact", TranscriptPath: "/t/c3.jsonl"}, "/t/c3.jsonl")
	step(EventSessionStart, Input{SessionID: "c4", Source: "clear"}, "/t/c3.jsonl") // empty path keeps the old one
	if g := f.get(t, s.ID); g.ClaudeSessionID != "c4" || g.State != model.StateIdle {
		t.Fatalf("row = %+v", g)
	}
	// Every path reported is one of the session's transcript files.
	m, err := f.st.ListSessionTranscripts(ctx, []int64{s.ID})
	if got := strings.Join(m[s.ID], ","); err != nil || len(m[s.ID]) != 6 ||
		!strings.Contains(got, "/t/other.jsonl") || !strings.Contains(got, "/t/zz.jsonl") || !strings.Contains(got, "/t/c3.jsonl") {
		t.Fatalf("session transcripts = %q, %v", got, err)
	}

	// A session row created by SessionStart (claude not launched by atl)
	// gets the path at creation.
	env2 := envOf(map[string]string{"ATL_TASK": "fix"})
	in := Input{SessionID: "fresh", Source: "startup", Cwd: cwd, TranscriptPath: "/t/fresh.jsonl"}
	if _, _, err := Handle(ctx, EventSessionStart, in, env2, f.st, f.p, now); err != nil {
		t.Fatal(err)
	}
	fresh, err := f.st.GetSessionByClaudeID(ctx, "fresh")
	if err != nil || fresh.TranscriptPath != "/t/fresh.jsonl" {
		t.Fatalf("fresh = %+v, %v", fresh, err)
	}
}

// TestStopBackground: a Stop records the background work still in flight
// (what an add's restart would cut off); the next state change clears it.
func TestStopBackground(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	s := f.session(t, model.StateRunning, "cid")
	env := envOf(map[string]string{"ATL_SESSION": itoa(s.ID), "ATL_TASK": "fix"})
	stop := func(raw string) {
		t.Helper()
		var in Input
		if err := json.Unmarshal([]byte(raw), &in); err != nil {
			t.Fatal(err)
		}
		if _, _, err := Handle(ctx, EventStop, in, env, f.st, f.p, now); err != nil {
			t.Fatal(err)
		}
	}
	stop(`{"session_id":"cid","hook_event_name":"Stop","background_tasks":[
		{"id":"a1","type":"subagent","status":"running","description":"Review the diff","agent_type":"general-purpose"},
		{"id":"b2","type":"shell","status":"running","description":"","command":"npm run dev\u001b[2J"},
		{"id":"c3","type":"monitor","status":"pending","description":"Watch CI\nnow"},
		{"id":"d4","type":"dream","status":"running","description":"memory"},
		{"id":"e5","type":"auto-mode scan","status":"running"},
		{"id":"f6","type":"memory save","status":"running"},
		{"id":"g7","type":"subagent","status":"completed","description":"done already"}]}`)
	want := []string{"subagent: Review the diff", "shell: npm run dev [2J", "monitor: Watch CI now"}
	if g := f.get(t, s.ID); g.State != model.StateIdle || g.Background != strings.Join(want, "\n") {
		t.Fatalf("after Stop: %s %q, want idle %q", g.State, g.Background, want)
	}
	// A later Stop reports the current list: the subagent ended.
	stop(`{"session_id":"cid","background_tasks":[{"id":"c3","type":"monitor","status":"running","description":"Watch CI"}]}`)
	if g := f.get(t, s.ID); g.Background != "monitor: Watch CI" {
		t.Fatalf("after second Stop: %q", g.Background)
	}
	// A prompt clears it (the session is running: busy anyway).
	if _, _, err := Handle(ctx, EventUserPromptSubmit, Input{SessionID: "cid"}, env, f.st, f.p, now); err != nil {
		t.Fatal(err)
	}
	if g := f.get(t, s.ID); g.Background != "" {
		t.Fatalf("after a prompt: %q", g.Background)
	}
	// An older Claude Code without the field: nothing in flight known.
	stop(`{"session_id":"cid"}`)
	if g := f.get(t, s.ID); g.State != model.StateIdle || g.Background != "" {
		t.Fatalf("Stop without background_tasks: %s %q", g.State, g.Background)
	}
	// Capped: a container cannot grow the row without bound.
	var many []BackgroundTask
	for i := 0; i < 50; i++ {
		many = append(many, BackgroundTask{Type: "subagent", Status: "running", Description: strings.Repeat("x", 500)})
	}
	got := backgroundLines(many)
	if len(got) != maxBackground || got[len(got)-1] != "… and 31 more" || len([]rune(got[0])) != maxBackgroundLine {
		t.Fatalf("capped: %d lines, last %q, first %d runes", len(got), got[len(got)-1], len([]rune(got[0])))
	}
}

// TestWronglyTypedField: a field of an unexpected type (here a background
// task's id) is logged but does not drop the event's state change; input
// that is not an object, or whose session id is not a string, still
// changes nothing.
func TestWronglyTypedField(t *testing.T) {
	f := setup(t)
	s := f.session(t, model.StateRunning, "cid")
	env := envOf(map[string]string{"ATL_SESSION": itoa(s.ID), "ATL_TASK": "fix"})
	hook := func(event, stdin string) {
		t.Helper()
		var out, errb bytes.Buffer
		if code := run([]string{event}, strings.NewReader(stdin), &out, &errb, env); code != 0 || out.Len() != 0 {
			t.Fatalf("%s: exit %d stdout %q stderr %q", event, code, out.String(), errb.String())
		}
	}
	hook(EventStop, `{"session_id":"cid","background_tasks":[{"id":1,"type":"shell","status":"running","command":"npm run dev"}]}`)
	if g := f.get(t, s.ID); g.State != model.StateIdle || g.Background != "shell: npm run dev" {
		t.Errorf("after Stop: %s %q, want idle with the shell", g.State, g.Background)
	}
	if log := readLog(t, f.p); !strings.Contains(log, "event=Stop") || !strings.Contains(log, "cannot unmarshal number") {
		t.Errorf("type error not logged: %q", log)
	}
	hook(EventUserPromptSubmit, `{"session_id":"cid","message":5}`)
	if g := f.get(t, s.ID); g.State != model.StateRunning {
		t.Errorf("after a prompt: %s, want running", g.State)
	}
	for _, stdin := range []string{`["cid"]`, `{"session_id":7}`, `{"session_id":["cid"]}`} {
		hook(EventStop, stdin)
		if g := f.get(t, s.ID); g.State != model.StateRunning {
			t.Errorf("Stop %s: %s, want still running", stdin, g.State)
		}
	}
}

// TestStrayClaudeRow: a SessionStart of a Claude atl did not launch makes a
// row for it only if it has an id (no later event could find one without);
// once Recover ends that row as stale, the Claude's next prompt (it still
// runs after all) sets it live again.
func TestStrayClaudeRow(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	env := envOf(map[string]string{"ATL_TASK": "fix"})
	cwd := f.p.TaskDir("fix")
	n := countSessions(t, f)
	for _, sid := range []string{"", "-x"} { // none, or one that is ignored
		if _, _, err := Handle(ctx, EventSessionStart, Input{SessionID: sid, Source: "startup", Cwd: cwd}, env, f.st, f.p, now); err != nil {
			t.Fatal(err)
		}
		if got := countSessions(t, f); got != n {
			t.Fatalf("SessionStart with id %q made a row: %d rows, was %d", sid, got, n)
		}
	}
	if _, _, err := Handle(ctx, EventSessionStart, Input{SessionID: "stray", Source: "startup", Cwd: cwd}, env, f.st, f.p, now); err != nil {
		t.Fatal(err)
	}
	s, err := f.st.GetSessionByClaudeID(ctx, "stray")
	if err != nil || s.State != model.StateIdle {
		t.Fatalf("stray row %+v, %v", s, err)
	}
	if n, err := f.st.EndStaleHookSessions(ctx, now.Add(time.Minute), now.Add(time.Minute)); err != nil || n != 1 {
		t.Fatalf("EndStaleHookSessions = %d, %v", n, err)
	}
	if g := f.get(t, s.ID); g.State != model.StateEnded {
		t.Fatalf("after the reaper: %+v", g)
	}
	later := now.Add(48 * time.Hour)
	if _, _, err := Handle(ctx, EventUserPromptSubmit, Input{SessionID: "stray", Cwd: cwd}, env, f.st, f.p, later); err != nil {
		t.Fatal(err)
	}
	if g := f.get(t, s.ID); g.State != model.StateRunning || !g.LastEventAt.Equal(later) {
		t.Fatalf("after a prompt: %+v", g)
	}
}
