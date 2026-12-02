package hook

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/andreujuanc/atelier/internal/model"
)

// agyRun runs `atl hook --harness antigravity <event>` with stdin.
func agyRun(t *testing.T, event, stdin string, env func(string) string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errb bytes.Buffer
	code = run([]string{"--harness", "antigravity", event}, strings.NewReader(stdin), &out, &errb, env)
	return code, out.String(), errb.String()
}

// agyInput is an Antigravity hook input; tool, if not "", adds a toolCall
// of that tool on path.
func agyInput(event, cid, cwd, tool, path string) string {
	m := map[string]any{"hookEventName": event, "conversationId": cid, "cwd": cwd,
		"transcriptPath": "/home/u/.gemini/antigravity-cli/brain/" + cid + "/.system_generated/logs/transcript.jsonl",
		"workspacePaths": []string{cwd}}
	if tool != "" {
		m["toolCall"] = map[string]any{"id": "t1", "name": tool, "args": map[string]any{"Path": path, "Content": "x"}}
	}
	b, _ := json.Marshal(m)
	return string(b)
}

// agyDecisionOf checks that out is exactly one decision line and returns it.
func agyDecisionOf(t *testing.T, out string) agyDecision {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(out))
	dec.DisallowUnknownFields()
	var d agyDecision
	if err := dec.Decode(&d); err != nil {
		t.Fatalf("stdout is not a decision: %v: %q", err, out)
	}
	if _, err := dec.Token(); err != io.EOF || strings.Count(out, "\n") != 1 {
		t.Fatalf("stdout is not one decision line: %q", out)
	}
	return d
}

// TestAgyHook: Antigravity's events move the session as Claude Code's do;
// PreInvocation records the conversation id of a session that has none
// (a resume reports no SessionStart), SessionStart only records it and
// prints the start context as agy's injectSteps (nothing else: agy reads
// it strictly). Other events print nothing; every one exits 0.
func TestAgyHook(t *testing.T) {
	f := setup(t)
	taskDir := f.p.TaskDir("fix")
	s := f.agySession(t, model.StateIdle, "")
	env := envOf(map[string]string{"ATL_SESSION": itoa(s.ID), "ATL_TASK": "fix"})

	step := func(event, stdin string, wantState model.SessionState, wantCID string) {
		t.Helper()
		code, out, errs := agyRun(t, event, stdin, env)
		if code != 0 || out != "" {
			t.Fatalf("%s: exit %d, stdout %q, stderr %q", event, code, out, errs)
		}
		got := f.get(t, s.ID)
		if got.State != wantState || got.ClaudeSessionID != wantCID {
			t.Fatalf("%s: state %s cid %q, want %s %q", event, got.State, got.ClaudeSessionID, wantState, wantCID)
		}
		if got.TranscriptPath != "" {
			t.Fatalf("%s: agy's transcript recorded: %q", event, got.TranscriptPath)
		}
	}
	step("PreInvocation", agyInput("PreInvocation", "conv-1", taskDir, "", ""), model.StateRunning, "conv-1")
	step("PostToolUse", agyInput("PostToolUse", "conv-1", taskDir, "run_command", ""), model.StateRunning, "conv-1")
	step("Stop", `{"hookEventName":"Stop","conversationId":"conv-1","fullyIdle":true,"terminationReason":"NO_TOOL_CALL"}`, model.StateIdle, "conv-1")
	// A later conversation id does not replace the recorded one.
	step("PreInvocation", agyInput("PreInvocation", "conv-1", taskDir, "", ""), model.StateRunning, "conv-1")
	step("Stop", `{"hookEventName":"Stop","conversationId":"conv-1","fullyIdle":false}`, model.StateIdle, "conv-1")
	if bg := f.get(t, s.ID).Background; !strings.Contains(bg, "Antigravity reports work still running") {
		t.Errorf("background %q", bg)
	}
	step("PostInvocation", agyInput("PostInvocation", "conv-1", taskDir, "", ""), model.StateIdle, "conv-1")
	// atl's own SessionEnd (agy has none), from the window once agy
	// exited 0: the session ends.
	step("SessionEnd", `{"hookEventName":"SessionEnd"}`, model.StateEnded, "conv-1")

	// SessionStart: the id, the state as it was, and the start context.
	s2 := f.agySession(t, model.StateRunning, "")
	env2 := envOf(map[string]string{"ATL_SESSION": itoa(s2.ID), "ATL_TASK": "fix"})
	code, out, errs := agyRun(t, "SessionStart", agyInput("SessionStart", "conv-2", taskDir, "", ""), env2)
	if code != 0 {
		t.Fatalf("SessionStart: exit %d %s", code, errs)
	}
	dec := json.NewDecoder(strings.NewReader(out))
	dec.DisallowUnknownFields()
	var start agyStartOutput
	if err := dec.Decode(&start); err != nil || len(start.InjectSteps) != 1 ||
		!strings.Contains(start.InjectSteps[0].SystemMessage.SystemMessage, "Fix") || strings.Count(out, "\n") != 1 {
		t.Fatalf("SessionStart output %q: %v", out, err)
	}
	var raw map[string]any
	json.Unmarshal([]byte(out), &raw)
	if len(raw) != 1 {
		t.Errorf("SessionStart output has other keys: %q", out)
	}
	if got := f.get(t, s2.ID); got.ClaudeSessionID != "conv-2" || got.State != model.StateRunning {
		t.Errorf("after SessionStart: %+v", got)
	}

	// Malformed input and a bad harness: nothing printed, exit 0.
	for _, c := range []struct{ args []string }{{[]string{"--harness", "antigravity", "Stop"}}, {[]string{"--harness", "gemini", "Stop"}}, {[]string{"--harness"}}} {
		var o, e bytes.Buffer
		if code := run(c.args, strings.NewReader("{nope"), &o, &e, env); code != 0 || o.Len() != 0 {
			t.Errorf("%v: exit %d stdout %q", c.args, code, o.String())
		}
	}
	// But a PreToolUse with a harness atl cannot read gets agy's allow:
	// only agy's hooks name a harness, and no decision blocks the tool.
	for _, args := range [][]string{{"--harness", "gemini", "PreToolUse"}, {"--harness=", "PreToolUse"}} {
		var o, e bytes.Buffer
		if code := run(args, strings.NewReader(agyInput("PreToolUse", "c", taskDir, "write_file", "/x")), &o, &e, env); code != 0 ||
			agyDecisionOf(t, o.String()).Decision != "allow" {
			t.Errorf("%v: exit %d stdout %q", args, code, o.String())
		}
	}
}

// TestAgySessionEndLaunch: atl's SessionEnd for an agy session carries the
// launch (ATL_LAUNCH) like Claude Code's: one from an agy that atl since
// launched again (a resume) leaves the session alone, as it does a session
// atl stopped (an agy it killed).
func TestAgySessionEndLaunch(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	s := f.agySession(t, model.StateIdle, "conv-e")
	old := strconv.FormatInt(f.get(t, s.ID).LaunchSeq, 10)
	if err := f.st.SetSessionLaunch(ctx, s.ID, "@3", "agy-x"); err != nil {
		t.Fatal(err)
	}
	if err := f.st.SetSessionState(ctx, s.ID, model.StateStopped, now); err != nil {
		t.Fatal(err)
	}
	end := func(launch string) {
		t.Helper()
		env := envOf(map[string]string{"ATL_SESSION": itoa(s.ID), "ATL_TASK": "fix", "ATL_LAUNCH": launch})
		if code, out, _ := agyRun(t, "SessionEnd", `{"hookEventName":"SessionEnd"}`, env); code != 0 || out != "" {
			t.Fatalf("SessionEnd: %d %q", code, out)
		}
	}
	end(old)
	if g := f.get(t, s.ID); g.State != model.StateStopped {
		t.Fatalf("SessionEnd of a stopped session: %s", g.State)
	}
	if ok, err := f.st.ClaimStopped(ctx, s.ID, now); !ok || err != nil {
		t.Fatalf("ClaimStopped: %v, %v", ok, err)
	}
	if err := f.st.SetSessionLaunch(ctx, s.ID, "@4", "agy-x"); err != nil {
		t.Fatal(err)
	}
	end(old)
	if g := f.get(t, s.ID); g.State != model.StateIdle {
		t.Fatalf("the old agy's SessionEnd ended the resumed session: %s", g.State)
	}
	end(strconv.FormatInt(f.get(t, s.ID).LaunchSeq, 10))
	if g := f.get(t, s.ID); g.State != model.StateEnded {
		t.Fatalf("the resumed agy's SessionEnd: %s", g.State)
	}
}

// TestAgyNewConversation: a SessionStart (or the PreInvocation next to
// it) with a new conversation id from the session's own agy, between
// turns, moves the session's row to it: no second row, and the row goes on
// being updated. Mid-turn, another conversation's events (a subagent's)
// change nothing and make no row; nor does an agy atl did not launch. An
// id that starts with "-" is not recorded, and through the gate another
// task's id is refused.
func TestAgyNewConversation(t *testing.T) {
	f := setup(t)
	taskDir := f.p.TaskDir("fix")
	s := f.agySession(t, model.StateIdle, "conv-a")
	env := envOf(map[string]string{"ATL_SESSION": itoa(s.ID), "ATL_TASK": "fix"})
	send := func(event, stdin string, env func(string) string) {
		t.Helper()
		if code, _, errs := agyRun(t, event, stdin, env); code != 0 {
			t.Fatalf("%s: exit %d %s", event, code, errs)
		}
	}
	n := countSessions(t, f)
	send("SessionStart", agyInput("SessionStart", "conv-b", taskDir, "", ""), env)
	if g := f.get(t, s.ID); g.ClaudeSessionID != "conv-b" || countSessions(t, f) != n {
		t.Fatalf("SessionStart with a new id: %+v, %d rows (was %d)", g, countSessions(t, f), n)
	}
	send("PreInvocation", agyInput("PreInvocation", "conv-b", taskDir, "", ""), env)
	if g := f.get(t, s.ID); g.State != model.StateRunning {
		t.Fatalf("the row stopped updating: %+v", g)
	}
	send("Stop", agyInput("Stop", "conv-b", taskDir, "", ""), env)
	// A PreInvocation with another id (a conversation resumed in agy).
	send("PreInvocation", agyInput("PreInvocation", "conv-c", taskDir, "", ""), env)
	if g := f.get(t, s.ID); g.ClaudeSessionID != "conv-c" || g.State != model.StateRunning || countSessions(t, f) != n {
		t.Fatalf("PreInvocation with a new id: %+v", g)
	}
	// Mid-turn: another conversation (a subagent's) changes nothing.
	send("SessionStart", agyInput("SessionStart", "conv-sub", taskDir, "", ""), env)
	send("Stop", agyInput("Stop", "conv-sub", taskDir, "", ""), env)
	if g := f.get(t, s.ID); g.ClaudeSessionID != "conv-c" || g.State != model.StateRunning || countSessions(t, f) != n {
		t.Fatalf("a subagent's events moved the row: %+v, %d rows", g, countSessions(t, f))
	}
	send("Stop", agyInput("Stop", "conv-c", taskDir, "", ""), env)
	// An id that looks like an option is not recorded.
	send("SessionStart", agyInput("SessionStart", "-x", taskDir, "", ""), env)
	if g := f.get(t, s.ID); g.ClaudeSessionID != "conv-c" {
		t.Fatalf("id %q recorded", g.ClaudeSessionID)
	}
	// An agy atl did not launch (no ATL_SESSION) in the task dir: no row,
	// but its SessionStart gets the task's context.
	code, out, _ := agyRun(t, "SessionStart", agyInput("SessionStart", "conv-own", taskDir, "", ""), envOf(map[string]string{"ATL_TASK": "fix"}))
	if code != 0 || !strings.HasPrefix(out, `{"injectSteps":`) || countSessions(t, f) != n {
		t.Fatalf("agy atl did not launch: %d %q, %d rows (was %d)", code, out, countSessions(t, f), n)
	}

	// Through the gate: another task's id stays off the row.
	sock := gated(t, f)
	other, err := f.st.GetTaskBySlug(context.Background(), "other")
	if err != nil {
		t.Fatal(err)
	}
	otherSess := &model.Session{TaskID: other.ID, ClaudeSessionID: "conv-other", State: model.StateIdle, LastEventAt: now, Harness: "antigravity"}
	if err := f.st.CreateSession(context.Background(), otherSess); err != nil {
		t.Fatal(err)
	}
	for _, ev := range []string{"SessionStart", "PreInvocation"} {
		send(ev, agyInput(ev, "conv-other", taskDir, "", ""), inContainer(sock, map[string]string{"ATL_SESSION": itoa(s.ID)}))
		if g := f.get(t, s.ID); g.ClaudeSessionID != "conv-c" {
			t.Fatalf("%s through the gate put another task's id on the row: %+v", ev, g)
		}
	}
}

// TestAgyPanic: a panic in an Antigravity hook, next to atl or in a task
// container (the gate's path), still leaves PreToolUse with one decision
// (allow) and exit 0; other events print nothing.
func TestAgyPanic(t *testing.T) {
	f := setup(t)
	taskDir := f.p.TaskDir("fix")
	agyPanic = func() { panic("boom") }
	t.Cleanup(func() { agyPanic = nil })
	for name, env := range map[string]func(string) string{
		"host":      envOf(map[string]string{"ATL_TASK": "fix"}),
		"container": inContainer(filepath.Join(t.TempDir(), "none.sock"), nil),
	} {
		code, out, errs := agyRun(t, "PreToolUse", agyInput("PreToolUse", "c", taskDir, "write_file", "/x"), env)
		if code != 0 || agyDecisionOf(t, out).Decision != "allow" || !strings.Contains(errs, "panic: boom") {
			t.Errorf("%s PreToolUse: %d %q %q", name, code, out, errs)
		}
		if code, out, _ := agyRun(t, "Stop", `{}`, env); code != 0 || out != "" {
			t.Errorf("%s Stop: %d %q", name, code, out)
		}
	}
}

// TestAgyGuard: Antigravity's PreToolUse always prints exactly one
// decision and exits 0: deny for a write into a repo's canonical clone
// (toolCall.args.Path, in any case), allow otherwise, on errors too.
func TestAgyGuard(t *testing.T) {
	f := setup(t)
	taskDir := f.p.TaskDir("fix")
	docs := filepath.Join(f.p.RepoPath("docs"), "README.md")
	env := envOf(map[string]string{"ATL_TASK": "fix"})
	for _, c := range []struct {
		name, stdin string
		deny        bool
	}{
		{"write into ro", agyInput("PreToolUse", "c", taskDir, "write_file", docs), true},
		{"edit into ro", agyInput("PreToolUse", "c", taskDir, "edit_file", docs), true},
		{"relative into ro", agyInput("PreToolUse", "c", f.p.RepoPath("docs"), "write_file", "x.md"), true},
		{"rw clone", agyInput("PreToolUse", "c", taskDir, "write_file", filepath.Join(f.p.RepoPath("api"), "a.go")), true},
		{"lower-case path key", fmt.Sprintf(`{"cwd":%q,"toolCall":{"name":"write_file","args":{"path":%q}}}`, taskDir, docs), true},
		{"second Path key", fmt.Sprintf(`{"cwd":%q,"toolCall":{"name":"write_file","args":{"Path":%q,"Path":"/tmp/x"}}}`, taskDir, docs), true},
		{"truncated", fmt.Sprintf(`{"cwd":%q,"toolCall":{"name":"write_file","args":{"Path":%q,"Content":"aaa`, taskDir, docs), true},
		{"worktree", agyInput("PreToolUse", "c", taskDir, "write_file", filepath.Join(f.p.WorktreePath("fix", "api"), "a.go")), false},
		{"no path", agyInput("PreToolUse", "c", taskDir, "run_command", ""), false},
		{"read into ro", agyInput("PreToolUse", "c", taskDir, "read_file", docs), false},
		{"unknown tool into ro", agyInput("PreToolUse", "c", taskDir, "frobnicate_file", docs), true},
		{"unknown tool, no path", agyInput("PreToolUse", "c", taskDir, "frobnicate", ""), false},
		{"not json", "nope", false},
		{"empty", "", false},
	} {
		code, out, errs := agyRun(t, "PreToolUse", c.stdin, env)
		if code != 0 {
			t.Errorf("%s: exit %d", c.name, code)
		}
		d := agyDecisionOf(t, out)
		if (d.Decision == "deny") != c.deny || (c.deny && !strings.Contains(d.Reason, "atelier: ")) {
			t.Errorf("%s: %+v (stderr %q)", c.name, d, errs)
		}
	}
	// The matcher is "*": tools without a Path, and those that only read,
	// are let through without a line in the hook log.
	before := readLog(t, f.p)
	for _, tool := range []string{"run_command", "read_file", "search_web"} {
		agyRun(t, "PreToolUse", agyInput("PreToolUse", "c", taskDir, tool, ""), env)
	}
	if after := readLog(t, f.p); after != before {
		t.Errorf("hook log grew: %q", strings.TrimPrefix(after, before))
	}
	// Without the database: allow.
	bad := envOf(map[string]string{"ATL_TASK": "fix", "XDG_DATA_HOME": "/nonexistent"})
	t.Setenv("ATL_WORKSPACE", "/nonexistent/ws")
	if code, out, _ := agyRun(t, "PreToolUse", agyInput("PreToolUse", "c", taskDir, "write_file", filepath.Join(taskDir, "a")), bad); code != 0 ||
		agyDecisionOf(t, out).Decision != "allow" {
		t.Errorf("without a database: %d %q", code, out)
	}
}

// TestAgyThroughGate: in a task container the hook goes to the gate with
// its harness, which answers in agy's format; without a gate PreToolUse
// still prints a decision (allow).
func TestAgyThroughGate(t *testing.T) {
	f := setup(t)
	sock := gated(t, f)
	taskDir := f.p.TaskDir("fix")
	s := f.agySession(t, model.StateIdle, "")
	env := map[string]string{"ATL_SESSION": itoa(s.ID)}

	code, out, errs := agyRun(t, "PreInvocation", agyInput("PreInvocation", "conv-g", taskDir, "", ""), inContainer(sock, env))
	if code != 0 || out != "" {
		t.Fatalf("PreInvocation: %d %q %q", code, out, errs)
	}
	if got := f.get(t, s.ID); got.ClaudeSessionID != "conv-g" || got.State != model.StateRunning {
		t.Fatalf("after PreInvocation through the gate: %+v", got)
	}
	docs := filepath.Join(f.p.RepoPath("docs"), "README.md")
	code, out, _ = agyRun(t, "PreToolUse", agyInput("PreToolUse", "conv-g", taskDir, "write_file", docs), inContainer(sock, env))
	if d := agyDecisionOf(t, out); code != 0 || d.Decision != "deny" || !strings.Contains(d.Reason, "read-only repo docs") {
		t.Fatalf("PreToolUse into ro through the gate: %d %+v", code, d)
	}
	code, out, _ = agyRun(t, "PreToolUse", agyInput("PreToolUse", "conv-g", taskDir, "write_file", filepath.Join(taskDir, "n.txt")), inContainer(sock, env))
	if d := agyDecisionOf(t, out); code != 0 || d.Decision != "allow" {
		t.Fatalf("PreToolUse in the task dir through the gate: %d %+v", code, d)
	}
	code, out, _ = agyRun(t, "SessionStart", agyInput("SessionStart", "conv-g", taskDir, "", ""), inContainer(sock, env))
	if code != 0 || !strings.HasPrefix(out, `{"injectSteps":[{"systemMessage":{"systemMessage":"`) {
		t.Fatalf("SessionStart through the gate: %d %q", code, out)
	}

	nogate := inContainer(filepath.Join(t.TempDir(), "none.sock"), env)
	code, out, _ = agyRun(t, "PreToolUse", agyInput("PreToolUse", "conv-g", taskDir, "write_file", docs), nogate)
	if d := agyDecisionOf(t, out); code != 0 || d.Decision != "allow" {
		t.Fatalf("PreToolUse without a gate: %d %+v", code, d)
	}
	if code, out, _ = agyRun(t, "Stop", `{}`, nogate); code != 0 || out != "" {
		t.Fatalf("Stop without a gate: %d %q", code, out)
	}
}

// TestAgySessionEndThroughGate: in a task container, atl's SessionEnd for
// an agy session (from its window's wrapper, atl at /run/atl/bin) goes to
// the gate, which allows the event for the antigravity harness: the
// session ends, and the gate is told (it then ends what the session left
// running).
func TestAgySessionEndThroughGate(t *testing.T) {
	f := setup(t)
	var told []int64
	sock := gatedWith(t, f, func(ts *TaskServer) { ts.OnSessionEnd(func(id int64) { told = append(told, id) }) })
	s := f.agySession(t, model.StateIdle, "conv-g")
	launch := strconv.FormatInt(f.get(t, s.ID).LaunchSeq, 10)
	env := inContainer(sock, map[string]string{"ATL_SESSION": itoa(s.ID), "ATL_LAUNCH": launch})
	if code, out, errs := agyRun(t, "SessionEnd", `{"hookEventName":"SessionEnd"}`, env); code != 0 || out != "" {
		t.Fatalf("SessionEnd: %d %q %q", code, out, errs)
	}
	if g := f.get(t, s.ID); g.State != model.StateEnded {
		t.Fatalf("state %s, want ended", g.State)
	}
	if len(told) != 1 || told[0] != s.ID {
		t.Errorf("gate told %v", told)
	}
}

// TestAgyConversationOfAnotherRow: the session's own agy moving to a
// conversation another row of the same task has (an earlier session's,
// resumed inside agy): two rows never share an id. While that row is live
// the session keeps its own id (the event still applies to it; the hook
// log says why); once it is over (ended, stopped) the id moves from it to
// the session, so that it is not resumed twice.
func TestAgyConversationOfAnotherRow(t *testing.T) {
	f := setup(t)
	taskDir := f.p.TaskDir("fix")
	live := f.agySession(t, model.StateIdle, "conv-live")
	s := f.agySession(t, model.StateIdle, "conv-a")
	env := envOf(map[string]string{"ATL_SESSION": itoa(s.ID), "ATL_TASK": "fix"})
	n := countSessions(t, f)
	for _, ev := range []string{"SessionStart", "PreInvocation"} {
		if code, _, errs := agyRun(t, ev, agyInput(ev, "conv-live", taskDir, "", ""), env); code != 0 {
			t.Fatalf("%s: exit %d %s", ev, code, errs)
		}
		if g := f.get(t, s.ID); g.ClaudeSessionID != "conv-a" {
			t.Fatalf("%s moved the row to a live row's id: %+v", ev, g)
		}
		if g := f.get(t, live.ID); g.ClaudeSessionID != "conv-live" || g.State != model.StateIdle {
			t.Fatalf("%s changed the live row: %+v", ev, g)
		}
	}
	if g := f.get(t, s.ID); g.State != model.StateRunning || countSessions(t, f) != n {
		t.Errorf("the PreInvocation did not apply to the row: %+v, %d rows (was %d)", g, countSessions(t, f), n)
	}
	b, err := os.ReadFile(f.p.HookLog())
	if err != nil || !strings.Contains(string(b), fmt.Sprintf("is live session %d's: session %d keeps its own", live.ID, s.ID)) {
		t.Errorf("hook log %q, %v", b, err)
	}
	if code, _, errs := agyRun(t, "Stop", agyInput("Stop", "conv-a", taskDir, "", ""), env); code != 0 {
		t.Fatalf("Stop: %d %s", code, errs)
	}
	// An ended row's conversation: the id moves.
	for _, st := range []model.SessionState{model.StateEnded, model.StateStopped} {
		old := f.agySession(t, st, "conv-"+string(st))
		if code, _, errs := agyRun(t, "PreInvocation", agyInput("PreInvocation", old.ClaudeSessionID, taskDir, "", ""), env); code != 0 {
			t.Fatalf("PreInvocation: %d %s", code, errs)
		}
		if g := f.get(t, s.ID); g.ClaudeSessionID != old.ClaudeSessionID || g.State != model.StateRunning {
			t.Errorf("%s row's conversation not taken: %+v", st, g)
		}
		if g := f.get(t, old.ID); g.ClaudeSessionID != "" || g.State != st {
			t.Errorf("the %s row kept its id: %+v", st, g)
		}
		if code, _, errs := agyRun(t, "Stop", agyInput("Stop", old.ClaudeSessionID, taskDir, "", ""), env); code != 0 {
			t.Fatalf("Stop: %d %s", code, errs)
		}
	}
}
