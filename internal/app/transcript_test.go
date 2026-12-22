package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/andreujuanc/atelier/internal/config"
	"github.com/andreujuanc/atelier/internal/learn"
	"github.com/andreujuanc/atelier/internal/model"
)

// TestTranscriptReadIsConfined: the gate recorded a transcript path inside
// the task's Claude dir, then the task changed what is there. atl show,
// atl transcript and the picker must not read another file through it, nor
// hang on a FIFO; a recorded path elsewhere is not read at all.
func TestTranscriptReadIsConfined(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	task := &model.Task{Slug: "boxed", Title: "Boxed", Status: model.StatusActive, Branch: "atl/boxed"}
	if err := e.app.Store.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	// The user's own transcript, which no task may read.
	userProj := filepath.Join(config.ClaudeConfigDir(), "projects", "-x")
	secret := filepath.Join(userProj, "user-session.jsonl")
	writeTestFile(t, secret, `{"type":"user","message":{"content":"SECRET-OF-THE-USER"}}`+"\n")
	outside := filepath.Join(e.root, "elsewhere.jsonl")
	writeTestFile(t, outside, `{"type":"user","message":{"content":"SECRET-OF-THE-USER elsewhere"}}`+"\n")

	proj := filepath.Join(e.app.Paths.ClaudeDir("boxed"), "projects", "p")
	path := filepath.Join(proj, "s.jsonl")
	writeTestFile(t, path, `{"type":"user","message":{"content":"the task's own prompt"}}`+"\n")
	s := &model.Session{TaskID: task.ID, State: model.StateIdle, TranscriptPath: path}
	if err := e.app.Store.CreateSession(ctx, s); err != nil {
		t.Fatal(err)
	}
	if turns, err := e.app.Transcript(ctx, "boxed", s.ID, 0); err != nil || len(turns) != 1 || turns[0].Text != "the task's own prompt" {
		t.Fatalf("own transcript: %+v, %v", turns, err)
	}

	read := func(what string) {
		t.Helper()
		done := make(chan string, 1)
		go func() {
			var got []string
			if turns, err := e.app.Transcript(ctx, "boxed", s.ID, 0); err == nil {
				for _, tr := range turns {
					got = append(got, tr.Text)
				}
			}
			if d, err := e.app.Show(ctx, "boxed"); err == nil {
				got = append(got, d.SessionTitles[s.ID])
			}
			done <- strings.Join(got, " | ")
		}()
		select {
		case got := <-done:
			if strings.Contains(got, "SECRET") {
				t.Errorf("%s: read %q", what, got)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: reading the transcript blocked", what)
		}
	}

	os.Remove(path)
	if err := os.Symlink(secret, path); err != nil {
		t.Fatal(err)
	}
	read("the transcript swapped for a symlink to the user's")

	os.Remove(path)
	if err := syscall.Mkfifo(path, 0o644); err != nil {
		t.Fatal(err)
	}
	read("the transcript swapped for a FIFO")

	os.RemoveAll(proj)
	if err := os.Symlink(userProj, proj); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(userProj, "s.jsonl"), `{"type":"user","message":{"content":"SECRET-OF-THE-USER too"}}`+"\n")
	read("a directory on the way swapped for a symlink")

	if err := e.app.Store.SetTranscriptPath(ctx, s.ID, outside); err != nil {
		t.Fatal(err)
	}
	read("a recorded path outside the Claude dirs")
	if _, err := e.app.Transcript(ctx, "boxed", s.ID, 0); err == nil || !strings.Contains(err.Error(), "not read") {
		t.Errorf("a path outside the Claude dirs: %v", err)
	}

	// Its ".." may have stayed in the task's dir as the gate resolved
	// them (after a symlink): as written, they lead to the user's.
	rel, err := filepath.Rel(e.app.Paths.ClaudeDir("boxed"), secret)
	if err != nil {
		t.Fatal(err)
	}
	dotdot := filepath.Join(e.app.Paths.ClaudeDir("boxed"), "projects") + "/../" + rel
	if filepath.Clean(dotdot) != secret {
		t.Fatalf("test setup: %s cleans to %s", dotdot, filepath.Clean(dotdot))
	}
	if err := e.app.Store.SetTranscriptPath(ctx, s.ID, dotdot); err != nil {
		t.Fatal(err)
	}
	read("a recorded path that is not clean")
}

// claudeRoot, the match openTranscript reads by and atl learn finds the
// input history by, takes a path below the task's Claude dir or the
// user's (as configured or resolved), and nothing else.
func TestClaudeRoot(t *testing.T) {
	e := newTaskEnv(t)
	task := &model.Task{Slug: "boxed"}
	taskDir := e.app.Paths.ClaudeDir(task.Slug)
	userReal := filepath.Join(e.root, "user-claude")
	userLink := filepath.Join(e.root, "user-claude-link")
	for _, d := range []string{taskDir, userReal} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(userReal, userLink); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", userLink)

	for _, c := range []struct {
		path      string
		root, rel string // root "" when not matched
	}{
		{filepath.Join(taskDir, "projects", "p", "s.jsonl"), taskDir, "projects/p/s.jsonl"},
		{filepath.Join(taskDir, "history.jsonl"), taskDir, "history.jsonl"},
		{filepath.Join(userLink, "projects", "s.jsonl"), userLink, "projects/s.jsonl"},
		{filepath.Join(userReal, "projects", "s.jsonl"), userLink, "projects/s.jsonl"}, // the resolved dir
		{taskDir + "/a/../b.jsonl", taskDir, "b.jsonl"},                                // lexical: openTranscript refuses it as unclean
		{taskDir, "", ""},
		{userReal, "", ""},
		{taskDir + "/../x.jsonl", "", ""},
		{taskDir + "/..", "", ""},
		{taskDir + "x/s.jsonl", "", ""}, // a sibling sharing the prefix
		{userReal + "x/s.jsonl", "", ""},
		{filepath.Join(e.root, "elsewhere.jsonl"), "", ""},
		{"projects/s.jsonl", "", ""}, // relative
		{"", "", ""},
	} {
		root, rel, ok := e.app.claudeRoot(task, c.path)
		if ok != (c.root != "") || root != c.root || rel != c.rel {
			t.Errorf("claudeRoot(%q) = %q, %q, %v; want %q, %q", c.path, root, rel, ok, c.root, c.rel)
		}
	}

	// With no user dir known, only the task's counts.
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("HOME", "")
	if root, _, ok := e.app.claudeRoot(task, filepath.Join(taskDir, "s.jsonl")); !ok || root != taskDir {
		t.Errorf("no user dir: task's path: %q, %v", root, ok)
	}
	if _, _, ok := e.app.claudeRoot(task, filepath.Join(userReal, "s.jsonl")); ok {
		t.Error("no user dir: the former user's path matched")
	}
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestParseTranscript(t *testing.T) {
	f, err := os.Open(filepath.Join("testdata", "transcript.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	turns, err := parseTranscript(f, 0)
	if err != nil {
		t.Fatal(err)
	}
	ts := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	bash := "[tool: Bash] " + firstChars("grep -rn login src/ | head -n 50 && echo this is a very long command that goes on and on past eighty characters", 80)
	if !strings.HasSuffix(bash, "…") || len([]rune(bash)) != len("[tool: Bash] ")+81 {
		t.Fatalf("bash summary %q", bash)
	}
	shell := firstChars("go test ./... -run TestParseTranscript -count=1 && echo the shell command is long enough to be truncated at eighty", 80)
	if !strings.HasSuffix(shell, "…") {
		t.Fatalf("shell summary %q", shell)
	}
	want := []Turn{
		{"user", "Fix the login bug", ts("2026-05-01T10:00:01Z")},
		{"assistant", "Let me look at the code.\n" + bash + "\n[tool: Edit] /w/src/login.go\nFixed the nil check in login.go.", ts("2026-05-01T10:00:02Z")},
		{"user", "Thanks.\nNow add a test.\nAnd run it.", time.Time{}},
		{"assistant", "Test added and passing.\n[tool: TodoWrite]", ts("2026-05-01T10:01:04Z")},
		{"system", "[conversation compacted]", ts("2026-05-01T10:01:06.5Z")},
		{"user", "[command: /clear]\n[command]\n[shell: " + shell + "]\n[background task notification]", ts("2026-05-01T10:01:06.6Z")},
		{"assistant", "Noted.", ts("2026-05-01T10:01:06.99Z")},
		{"user", "Ship it", ts("2026-05-01T10:01:07Z")},
	}
	if len(turns) != len(want) {
		t.Fatalf("got %d turns: %+v", len(turns), turns)
	}
	for i := range want {
		if turns[i].Role != want[i].Role || turns[i].Text != want[i].Text || !turns[i].Time.Equal(want[i].Time) {
			t.Errorf("turn %d = %+v\nwant %+v", i, turns[i], want[i])
		}
	}
}

func TestParseTranscriptCapsTurns(t *testing.T) {
	long := strings.Repeat("é", maxTurnRunes+5)
	in := `{"type":"user","message":{"content":"` + long + `"}}` + "\n" +
		`{"type":"assistant","message":{"content":[{"type":"text","text":"` + strings.Repeat("a", maxTurnRunes-2) + `"}]}}` + "\n" +
		`{"type":"assistant","message":{"content":[{"type":"text","text":"bcd"}]}}` + "\n" +
		`{"type":"user","message":{"content":"` + strings.Repeat("x", maxTurnRunes) + `"}}` + "\n"
	turns, err := parseTranscript(strings.NewReader(in), 0)
	if err != nil || len(turns) != 3 {
		t.Fatalf("turns = %d, %v", len(turns), err)
	}
	if want := strings.Repeat("é", maxTurnRunes) + "… (5 more chars)"; turns[0].Text != want {
		t.Errorf("user turn = %q", turns[0].Text)
	}
	// The cap applies to the collapsed turn ("a…a" + "\n" + "bcd").
	if want := strings.Repeat("a", maxTurnRunes-2) + "\nb… (2 more chars)"; turns[1].Text != want {
		t.Errorf("assistant turn = %q", turns[1].Text)
	}
	if turns[2].Text != strings.Repeat("x", maxTurnRunes) {
		t.Error("turn of exactly the cap was truncated")
	}
}

// lineReader yields n lines of what line returns for each index, without
// holding more than one at a time: a transcript the size of n lines.
type lineReader struct {
	n, i int
	line func(i int) []byte
	cur  []byte
}

func (r *lineReader) Read(p []byte) (int, error) {
	for len(r.cur) == 0 {
		if r.i >= r.n {
			return 0, io.EOF
		}
		r.cur = r.line(r.i)
		r.i++
	}
	n := copy(p, r.cur)
	r.cur = r.cur[n:]
	return n, nil
}

// repeatReader is s repeated n times, then end.
type repeatReader struct {
	s   []byte
	n   int
	off int
}

func (r *repeatReader) Read(p []byte) (int, error) {
	if r.n == 0 {
		return 0, io.EOF
	}
	k := copy(p, r.s[r.off:])
	r.off += k
	if r.off == len(r.s) {
		r.off, r.n = 0, r.n-1
	}
	return k, nil
}

// allocated returns how many bytes f allocates.
func allocated(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// TestParseTranscriptBoundsMemory: the task writes its transcripts, so
// reading one must not take memory in proportion to it. A line over the
// line bound is skipped (it is read past, not held), the lines around it
// still count; and a turn collapsed from many entries is not built whole
// before it is capped.
func TestParseTranscriptBoundsMemory(t *testing.T) {
	defer func(n int) { maxTranscriptLine = n }(maxTranscriptLine)
	maxTranscriptLine = 1 << 20

	// One 64 MiB line (an image, say) between two user turns.
	huge := io.MultiReader(
		strings.NewReader(`{"type":"user","message":{"content":"before"}}`+"\n"),
		strings.NewReader(`{"type":"assistant","message":{"content":[{"type":"text","text":"`),
		&repeatReader{s: []byte(strings.Repeat("A", 4096)), n: 64 << 8},
		strings.NewReader(`"}]}}`+"\n"+`{"type":"user","message":{"content":"after"}}`+"\n"))
	var turns []Turn
	var err error
	if n := allocated(func() { turns, err = parseTranscript(huge, 0) }); n > 16<<20 {
		t.Errorf("a 64 MiB line took %d MiB", n>>20)
	}
	if err != nil || len(turns) != 1 || turns[0].Text != "before\nafter" {
		var texts []string
		for _, tr := range turns {
			texts = append(texts, firstChars(tr.Text, 20))
		}
		t.Errorf("turns around the long line: %q, %v; want the two user lines as one turn", texts, err)
	}

	// 3000 assistant entries of 1000 chars: one turn of 3 MB before the cap.
	text := strings.Repeat("b", 1000)
	many := &lineReader{n: 3000, line: func(int) []byte {
		return []byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"` + text + `"}]}}` + "\n")
	}}
	if n := allocated(func() { turns, err = parseTranscript(many, 0) }); n > 64<<20 {
		t.Errorf("3000 entries of one turn took %d MiB", n>>20)
	}
	if want := 3000*1001 - 1 - maxTurnRunes; err != nil || len(turns) != 1 || !strings.HasSuffix(turns[0].Text, fmt.Sprintf("… (%d more chars)", want)) {
		t.Errorf("collapsed turn: %d turns, %v", len(turns), err)
	}
}

// TestParseTranscriptSameAsWhole: the streaming parse gives what parsing
// the transcript whole gave (wholeTranscript, the parse before it streamed),
// for the sample transcript and for collapsed, capped turns of several
// byte widths; and keeping only the last turns gives the same last turns.
func TestParseTranscriptSameAsWhole(t *testing.T) {
	sample, err := os.ReadFile(filepath.Join("testdata", "transcript.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	b.Write(sample)
	for i := 0; i < 40; i++ {
		role := []string{"user", "assistant"}[i/7%2]
		text := strings.Repeat([]string{"x", "é", "語", "🙂"}[i%4], 400+i*37)
		if role == "user" {
			fmt.Fprintf(&b, `{"type":"user","timestamp":"2026-05-01T10:0%d:00Z","message":{"content":%q}}`+"\n", i%10, text)
		} else {
			fmt.Fprintf(&b, `{"type":"assistant","message":{"content":[{"type":"text","text":%q},{"type":"tool_use","name":"Bash","input":{"command":"ls"}}]}}`+"\n", text)
		}
		if i%9 == 0 {
			b.WriteString("not json\n\n")
		}
	}
	b.WriteString(`{"type":"user","message":{"content":"no newline at the end"}}`)
	in := b.String()
	want := wholeTranscript(t, in)
	got, err := parseTranscript(strings.NewReader(in), 0)
	if err != nil || len(got) != len(want) || len(want) < 10 {
		t.Fatalf("got %d turns (%v), want %d", len(got), err, len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("turn %d = %+v\nwant %+v", i, got[i], want[i])
		}
	}
	for _, keep := range []int{1, 3, len(want), len(want) + 5} {
		tail, err := parseTranscript(strings.NewReader(in), keep)
		w := want[max(0, len(want)-keep):]
		if err != nil || len(tail) != len(w) {
			t.Fatalf("keep %d: %d turns, %v", keep, len(tail), err)
		}
		for i := range w {
			if tail[i] != w[i] {
				t.Errorf("keep %d: turn %d = %+v\nwant %+v", keep, i, tail[i], w[i])
			}
		}
	}
}

// wholeTranscript is parseTranscript as it was: every line read whole,
// turns collapsed whole, then capped.
func wholeTranscript(t *testing.T, in string) []Turn {
	t.Helper()
	var turns []Turn
	for _, line := range strings.SplitAfter(in, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if role, text, at, ok := parseEntry([]byte(line)); ok {
			if n := len(turns); n > 0 && turns[n-1].Role == role {
				turns[n-1].Text += "\n" + text
			} else {
				turns = append(turns, Turn{Role: role, Text: text, Time: at})
			}
		}
	}
	for i := range turns {
		if r := []rune(turns[i].Text); len(r) > maxTurnRunes {
			turns[i].Text = string(r[:maxTurnRunes]) + fmt.Sprintf("… (%d more chars)", len(r)-maxTurnRunes)
		}
	}
	return turns
}

func TestTranscript(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	task := &model.Task{Slug: "tr", Title: "Tr", Status: model.StatusActive, Branch: "atl/tr"}
	if err := e.app.Store.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if _, err := e.app.Transcript(ctx, "tr", 0, 0); err == nil || !strings.Contains(err.Error(), "no session with a recorded transcript") {
		t.Fatalf("no sessions: %v", err)
	}
	// Transcripts are read from a Claude config dir: the user's here.
	proj := filepath.Join(config.ClaudeConfigDir(), "projects", "tr")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join("testdata", "transcript.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := filepath.Join(proj, "fixture.jsonl")
	if err := os.WriteFile(fixture, data, 0o644); err != nil {
		t.Fatal(err)
	}
	short := filepath.Join(proj, "short.jsonl")
	if err := os.WriteFile(short, []byte(`{"type":"user","message":{"content":"hi"}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 5, 1, 9, 0, 0, 0, time.UTC)
	mk := func(path string, off time.Duration) *model.Session {
		s := &model.Session{TaskID: task.ID, State: model.StateIdle, TranscriptPath: path, CreatedAt: at.Add(off)}
		if err := e.app.Store.CreateSession(ctx, s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	s1 := mk(fixture, 0)
	s2 := mk(short, time.Minute)
	none := mk("", 2*time.Minute) // most recent, but no transcript: skipped by default
	gone := mk(filepath.Join(proj, "gone.jsonl"), -time.Minute)

	turns, err := e.app.Transcript(ctx, "tr", 0, 0)
	if err != nil || len(turns) != 1 || turns[0].Text != "hi" {
		t.Fatalf("default = %+v, %v", turns, err)
	}
	turns, err = e.app.Transcript(ctx, "tr", s1.ID, 2)
	if err != nil || len(turns) != 2 || turns[0].Role != "assistant" || turns[1].Text != "Ship it" {
		t.Fatalf("tail 2 = %+v, %v", turns, err)
	}
	if turns, err = e.app.Transcript(ctx, "tr", s1.ID, 0); err != nil || len(turns) != 8 {
		t.Fatalf("all = %d, %v", len(turns), err)
	}
	if turns, err = e.app.Transcript(ctx, "tr", s1.ID, 99); err != nil || len(turns) != 8 {
		t.Fatalf("tail 99 = %d, %v", len(turns), err)
	}
	_ = s2
	if _, err := e.app.Transcript(ctx, "tr", none.ID, 0); err == nil || !strings.Contains(err.Error(), "no recorded transcript") {
		t.Fatalf("session without path: %v", err)
	}
	if _, err := e.app.Transcript(ctx, "tr", gone.ID, 0); err == nil || !strings.Contains(err.Error(), "no such file") {
		t.Fatalf("missing file: %v", err)
	}
	if _, err := e.app.Transcript(ctx, "tr", 12345, 0); err == nil || !strings.Contains(err.Error(), "has no session 12345") {
		t.Fatalf("unknown session: %v", err)
	}
}

// TestTranscriptAgy: atl transcript reads an Antigravity session's
// conversation (by its id, from the task's agy dir) as turns of what was
// typed and the model's replies and tool calls; by default it picks the
// newest session with a conversation or transcript recorded, of either
// harness; ids that are not conversation ids and symlinked conversation
// dirs are not read.
func TestTranscriptAgy(t *testing.T) {
	e := newTaskEnv(t)
	home := filepath.Join(e.root, "home")
	t.Setenv("HOME", home)
	ctx := context.Background()
	task := &model.Task{Slug: "agytr", Title: "Agy", Status: model.StatusActive, Branch: "atl/agytr"}
	if err := e.app.Store.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	const (
		conv    = "11111111-1111-4111-8111-111111111111"
		dirLink = "55555555-5555-4555-8555-555555555555"
	)
	agy := e.app.Paths.AgyDir("agytr")
	writeTestFile(t, filepath.Join(agy, filepath.FromSlash(learn.AgyTranscriptRel(conv))), readFixture(t, "conversation1.jsonl"))
	// A conversation dir that is a symlink to the user's own brain dir.
	userBrain := filepath.Join(home, ".gemini", "antigravity-cli", "brain", "u")
	writeTestFile(t, filepath.Join(userBrain, ".system_generated", "logs", "transcript_full.jsonl"),
		`{"source":"USER_EXPLICIT","type":"USER_INPUT","content":"SECRET-OF-THE-USER"}`+"\n")
	if err := os.Symlink(userBrain, filepath.Join(agy, "antigravity-cli", "brain", dirLink)); err != nil {
		t.Fatal(err)
	}
	claude := filepath.Join(e.app.Paths.ClaudeDir("agytr"), "projects", "p", "c.jsonl")
	writeTestFile(t, claude, `{"type":"user","message":{"content":"claude prompt"}}`+"\n")

	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	mk := func(s model.Session, off time.Duration) *model.Session {
		s.TaskID, s.State, s.CreatedAt = task.ID, model.StateIdle, at.Add(off)
		if err := e.app.Store.CreateSession(ctx, &s); err != nil {
			t.Fatal(err)
		}
		return &s
	}
	older := mk(model.Session{TranscriptPath: claude}, 0)
	agyS := mk(model.Session{Harness: "antigravity", ClaudeSessionID: conv}, time.Minute)
	noID := mk(model.Session{Harness: "antigravity"}, 2*time.Minute) // newest, but no conversation: skipped by default
	linked := mk(model.Session{Harness: "antigravity", ClaudeSessionID: dirLink}, -2*time.Minute)
	pathID := mk(model.Session{Harness: "antigravity", ClaudeSessionID: "../../secret"}, -3*time.Minute)

	// The default is the agy session, not the older Claude one.
	turns, err := e.app.Transcript(ctx, "agytr", 0, 0)
	if err != nil || len(turns) != 18 {
		t.Fatalf("default = %d turns %+v, %v", len(turns), turns, err)
	}
	if turns[0].Role != "user" || turns[0].Text != "say hi in one word" ||
		!turns[0].Time.Equal(time.Date(2026, 12, 2, 14, 41, 12, 0, time.UTC)) ||
		turns[1].Role != "assistant" || turns[1].Text != "Hi" {
		t.Fatalf("first turns = %+v", turns[:2])
	}
	var all []string
	for i, tr := range turns {
		if want := []string{"user", "assistant"}[i%2]; tr.Role != want {
			t.Errorf("turn %d role %q, want %q", i, tr.Role, want)
		}
		all = append(all, tr.Text)
	}
	joined := strings.Join(all, "\n")
	for _, want := range []string{"[tool: write_file] /work/ws/b.txt", "[tool: run_command] touch d.txt",
		"[tool: invoke_subagent] Reply with only the single word: pong\nWaiting for the subagent's response."} {
		if !strings.Contains(joined, want) {
			t.Errorf("no %q in:\n%s", want, joined)
		}
	}
	for _, not := range []string{"USER_REQUEST", "ADDITIONAL_METADATA", "Created At", "API error", "SYSTEM_MESSAGE"} {
		if strings.Contains(joined, not) {
			t.Errorf("%q in:\n%s", not, joined)
		}
	}

	turns, err = e.app.Transcript(ctx, "agytr", agyS.ID, 2)
	if err != nil || len(turns) != 2 || turns[0].Text != "also add a fourth color" || turns[1].Text != "Red\nBlue\nGreen\nYellow" {
		t.Fatalf("tail 2 = %+v, %v", turns, err)
	}
	if turns, err = e.app.Transcript(ctx, "agytr", older.ID, 0); err != nil || len(turns) != 1 || turns[0].Text != "claude prompt" {
		t.Fatalf("claude session = %+v, %v", turns, err)
	}
	if _, err := e.app.Transcript(ctx, "agytr", noID.ID, 0); err == nil || !strings.Contains(err.Error(), "no recorded conversation") {
		t.Fatalf("agy session without an id: %v", err)
	}
	turns, err = e.app.Transcript(ctx, "agytr", linked.ID, 0)
	if err == nil || fmt.Sprint(turns) != "[]" {
		t.Fatalf("symlinked conversation dir: %+v, %v", turns, err)
	}
	if _, err := e.app.Transcript(ctx, "agytr", pathID.ID, 0); err == nil || !strings.Contains(err.Error(), "not a conversation id") {
		t.Fatalf("id that is a path: %v", err)
	}
}

// readTranscriptInfoAt is readTranscriptInfo of the file at path.
func readTranscriptInfoAt(path string) (transcriptInfo, error) {
	f, err := os.Open(path)
	if err != nil {
		return transcriptInfo{}, err
	}
	defer f.Close()
	return readTranscriptInfo(f)
}

func TestReadTranscriptInfo(t *testing.T) {
	info, err := readTranscriptInfoAt(filepath.Join("testdata", "transcript.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	want := transcriptInfo{Title: "Login fix", FirstPrompt: "Fix the login bug", LastPrompt: "Ship it"}
	if info != want {
		t.Fatalf("info = %+v, want %+v", info, want)
	}

	dir := t.TempDir()
	write := func(name string, lines ...string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	user := func(text string) string {
		b, _ := json.Marshal(text)
		return `{"type":"user","message":{"role":"user","content":` + string(b) + `}}`
	}

	// A custom title (/rename) beats generated ones, even newer ones; the
	// newest of each kind wins. Text is sanitised to one line.
	p := write("titles.jsonl",
		`{"type":"summary","summary":"old summary","leafUuid":"x"}`,
		`{"type":"ai-title","aiTitle":"first ai title","sessionId":"s"}`,
		user("first\nprompt\u001b[2J here"),
		`{"type":"custom-title","customTitle":"my name","sessionId":"s"}`,
		`{"type":"custom-title","customTitle":"my\tnewer\u202ename","sessionId":"s"}`,
		`{"type":"custom-title","customTitle":"   ","sessionId":"s"}`,
		`{"type":"ai-title","aiTitle":"later ai title","sessionId":"s"}`,
		user("[Request interrupted by user]"),
		user("last one"),
		user("<command-name>/clear</command-name>"),
	)
	info, err = readTranscriptInfoAt(p)
	if err != nil {
		t.Fatal(err)
	}
	want = transcriptInfo{Title: "my newer name", FirstPrompt: "first prompt [2J here", LastPrompt: "last one"}
	if info != want {
		t.Fatalf("info = %+v, want %+v", info, want)
	}

	// Generated titles only: the newest wins.
	p = write("ai.jsonl", `{"type":"summary","summary":"a summary"}`, `{"type":"ai-title","aiTitle":"the ai title"}`, user("hi"))
	if info, _ := readTranscriptInfoAt(p); info.Title != "the ai title" || info.FirstPrompt != "hi" || info.LastPrompt != "hi" {
		t.Fatalf("ai info = %+v", info)
	}
	// Nothing usable.
	p = write("empty.jsonl", "not json", `{"type":"assistant","message":{"content":"x"}}`)
	if info, err := readTranscriptInfoAt(p); err != nil || info != (transcriptInfo{}) {
		t.Fatalf("empty info = %+v, %v", info, err)
	}
	// Long texts are capped.
	p = write("long.jsonl", `{"type":"ai-title","aiTitle":"`+strings.Repeat("t", 500)+`"}`, user(strings.Repeat("p", 500)))
	if info, _ := readTranscriptInfoAt(p); len([]rune(info.Title)) != maxTitleRunes+1 || len([]rune(info.LastPrompt)) != maxPromptRunes+1 {
		t.Fatalf("caps: %d %d", len([]rune(info.Title)), len([]rune(info.LastPrompt)))
	}

	// A large file is read at its head and tail only.
	var lines []string
	lines = append(lines, user("the very first prompt"))
	filler := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"` + strings.Repeat("x", 1000) + `"}]}}`
	for i := 0; i < 2500; i++ {
		lines = append(lines, filler)
		if i == 1250 {
			lines = append(lines, user("lost in the middle"), `{"type":"custom-title","customTitle":"middle title"}`)
		}
	}
	lines = append(lines, `{"type":"ai-title","aiTitle":"tail title"}`, user("the last prompt"))
	p = write("big.jsonl", lines...)
	if fi, _ := os.Stat(p); fi.Size() <= 2*transcriptWindow {
		t.Fatalf("big transcript only %d bytes", fi.Size())
	}
	info, err = readTranscriptInfoAt(p)
	if err != nil {
		t.Fatal(err)
	}
	if want := (transcriptInfo{Title: "tail title", FirstPrompt: "the very first prompt", LastPrompt: "the last prompt"}); info != want {
		t.Fatalf("big info = %+v, want %+v", info, want)
	}

	if _, err := readTranscriptInfoAt(filepath.Join(dir, "missing.jsonl")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing transcript: %v", err)
	}
}

// shrunkFile is a transcript that was cut short after it was stat'ed:
// Stat still reports size, but only what the Reader holds is there.
type shrunkFile struct {
	*bytes.Reader
	size int64
}

func (f shrunkFile) Stat() (fs.FileInfo, error) { return shrunkInfo(f.size), nil }

type shrunkInfo int64

func (s shrunkInfo) Name() string       { return "shrunk.jsonl" }
func (s shrunkInfo) Size() int64        { return int64(s) }
func (s shrunkInfo) Mode() fs.FileMode  { return 0o644 }
func (s shrunkInfo) ModTime() time.Time { return time.Time{} }
func (s shrunkInfo) IsDir() bool        { return false }
func (s shrunkInfo) Sys() any           { return nil }

// A large transcript cut short between its stat and the read of its tail
// still gives its last line, even one not ended by a newline yet: only
// the bytes read are scanned, not the rest of the buffer.
func TestReadTranscriptInfoShrunk(t *testing.T) {
	filler := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"` + strings.Repeat("x", 1000) + `"}]}}` + "\n"
	var b strings.Builder
	b.WriteString(`{"type":"user","message":{"role":"user","content":"first"}}` + "\n")
	for b.Len() < 3*transcriptWindow {
		b.WriteString(filler)
	}
	b.WriteString(`{"type":"user","message":{"role":"user","content":"last"}}`) // no newline yet
	data := []byte(b.String())
	info, err := readTranscriptInfo(shrunkFile{bytes.NewReader(data), int64(len(data)) + 4096})
	if err != nil {
		t.Fatal(err)
	}
	if want := (transcriptInfo{FirstPrompt: "first", LastPrompt: "last"}); info != want {
		t.Fatalf("info = %+v, want %+v", info, want)
	}
}

func TestPbtxtTitle(t *testing.T) {
	for in, want := range map[string]string{
		`title:"Replying With Ok"`:           "Replying With Ok",
		"other: 1\ntitle: \"Two\\nLines\"\n": "Two Lines",
		`title:"unterminated`:                "",
		`subtitle:"x"`:                       "",
		`title: 3`:                           "",
		`title:"esc \x1b[31m red"`:           "esc [31m red",
		`title:"a\"b" extra:"c"`:             `a"b`,
	} {
		if got := pbtxtTitle(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

// A task can make its transcripts and input histories endless (a sparse
// file): atl learn and atl transcript stop reading them once their context
// is done, and at maxTranscriptRead, with what atl learn read before kept.
func TestTranscriptReadBounds(t *testing.T) {
	const conv = "11111111-1111-4111-8111-111111111111"
	old := maxTranscriptRead
	t.Cleanup(func() { maxTranscriptRead = old })
	e := newTaskEnv(t)
	t.Setenv("HOME", filepath.Join(e.root, "home"))
	ctx := context.Background()
	for _, slug := range []string{"claude", "claude-history", "agy", "agy-history"} {
		task := &model.Task{Slug: slug, Title: slug, Status: model.StatusActive, Branch: "atl/" + slug}
		if err := e.app.Store.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		root := e.app.Paths.ClaudeDir(slug)
		s := &model.Session{TaskID: task.ID, State: model.StateEnded, TranscriptPath: filepath.Join(root, "projects", "p", "c.jsonl")}
		transcript, history := s.TranscriptPath, filepath.Join(root, "history.jsonl")
		line := `{"type":"user","origin":{"kind":"human"},"message":{"role":"user","content":"typed"}}`
		if strings.HasPrefix(slug, "agy") {
			root = e.app.Paths.AgyDir(slug)
			s = &model.Session{TaskID: task.ID, State: model.StateEnded, Harness: "antigravity", ClaudeSessionID: conv}
			transcript, history = filepath.Join(root, filepath.FromSlash(learn.AgyTranscriptRel(conv))), filepath.Join(root, filepath.FromSlash(learn.AgyHistoryRel))
			line = `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","content":"typed"}`
		}
		if err := e.app.Store.CreateSession(ctx, s); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, transcript, line+"\n")
		writeTestFile(t, history, "{}\n")
		endless := transcript
		if strings.HasSuffix(slug, "-history") {
			endless = history
		}
		if err := os.Truncate(endless, 1<<40); err != nil {
			t.Skip("no sparse files here:", err)
		}

		t.Run(slug, func(t *testing.T) {
			reads := map[string]func(ctx context.Context) error{
				"learn": func(ctx context.Context) error { _, err := e.app.LearnExtracts(ctx, slug); return err },
			}
			if endless == transcript {
				reads["transcript"] = func(ctx context.Context) error { _, err := e.app.Transcript(ctx, slug, 0, 0); return err }
			}
			maxTranscriptRead = 1 << 50
			for what, read := range reads {
				ctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
				done := make(chan error, 1)
				go func() { done <- read(ctx) }()
				select {
				case err := <-done:
					if !errors.Is(err, context.DeadlineExceeded) {
						t.Errorf("%s with its context done: %v", what, err)
					}
				case <-time.After(10 * time.Second):
					t.Fatalf("%s reads on with its context done", what)
				}
				cancel()
			}

			maxTranscriptRead = 1 << 20
			exs, err := e.app.LearnExtracts(ctx, slug)
			if err != nil {
				t.Fatal(err)
			}
			if ex := exs[0]; len(ex.Prompts) != 1 || ex.Prompts[0].Text != "typed" || len(ex.Warnings) != 1 ||
				!strings.HasSuffix(ex.Warnings[0], ": larger than 4 GiB; the rest is not read") {
				t.Errorf("past the cap: prompts %+v, warnings %q", ex.Prompts, ex.Warnings)
			}
			if read := reads["transcript"]; read != nil {
				if err := read(ctx); !errors.Is(err, errTranscriptTooLarge) {
					t.Errorf("transcript past the cap: %v", err)
				}
			}
		})
	}

	// A file of exactly the cap is read whole.
	maxTranscriptRead = 4
	if b, err := io.ReadAll(readBounded(ctx, strings.NewReader("1234"))); string(b) != "1234" || err != nil {
		t.Errorf("a file of the cap's size: %q, %v", b, err)
	}
	if b, err := io.ReadAll(readBounded(ctx, strings.NewReader("12345"))); string(b) != "1234" || !errors.Is(err, errTranscriptTooLarge) {
		t.Errorf("a byte over the cap: %q, %v", b, err)
	}
}
