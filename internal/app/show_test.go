package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/andreujuanc/atelier/internal/config"
	"github.com/andreujuanc/atelier/internal/model"
)

func TestShow(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	e.addRepo(t, "api", "main")
	e.addRepo(t, "lib", "main")
	e.addRepo(t, "docs", "main")
	task, err := e.app.NewTask(ctx, NewTaskOpts{Title: "show me",
		Repos: []RepoArg{{"api", model.ModeRW}, {"lib", model.ModeRW}, {"docs", model.ModeRO}}})
	if err != nil {
		t.Fatal(err)
	}
	api := e.app.Paths.WorktreePath(task.Slug, "api")
	commitIn(t, api, "a.txt", "a\n")
	commitIn(t, api, "b.txt", "b\n")
	if err := os.WriteFile(filepath.Join(api, "untracked"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(e.app.Paths.WorktreePath(task.Slug, "lib")); err != nil {
		t.Fatal(err)
	}
	sess := &model.Session{TaskID: task.ID, State: model.StateIdle, TranscriptPath: "/t/x.jsonl"}
	if err := e.app.Store.CreateSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	if _, err := e.app.AppendNote(ctx, task.Slug, "first", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := e.app.AppendNote(ctx, task.Slug, "second", model.AuthorAssistant); err != nil {
		t.Fatal(err)
	}
	today := time.Now().Format("2006-01-02")
	wantNotes := "- " + today + " [user] first\n- " + today + " [assistant] second"

	d, err := e.app.Show(ctx, task.Slug)
	if err != nil {
		t.Fatal(err)
	}
	if d.Task.ID != task.ID || d.TaskDir != e.app.Paths.TaskDir(task.Slug) || len(d.Repos) != 3 {
		t.Fatalf("detail = %+v", d)
	}
	ra, rl, rd := d.Repos[0], d.Repos[1], d.Repos[2]
	if ra.Name != "api" || ra.Path != api || !ra.Dirty || ra.Ahead != 2 || ra.Unpushed != 2 || ra.Pushed || ra.Err != "" {
		t.Fatalf("api = %+v", ra)
	}
	if ra.LastCommit == nil || ra.LastCommit.SHA != git(t, api, "rev-parse", "HEAD") ||
		ra.LastCommit.Subject != "add b.txt" || time.Since(ra.LastCommit.Date) > time.Hour {
		t.Fatalf("api last commit = %+v", ra.LastCommit)
	}
	if rl.Name != "lib" || rl.Err != "missing" || rl.LastCommit != nil {
		t.Fatalf("lib = %+v", rl)
	}
	if rd.Name != "docs" || rd.Mode != model.ModeRO || rd.Path != e.canonical("docs") || rd.Dirty ||
		rd.Ahead != 0 || rd.Unpushed != 0 || rd.Pushed || rd.Err != "" || rd.LastCommit == nil || rd.LastCommit.Subject != "add README" {
		t.Fatalf("docs = %+v", rd)
	}
	if len(d.Sessions) != 1 || d.Sessions[0].TranscriptPath != "/t/x.jsonl" {
		t.Fatalf("sessions = %+v", d.Sessions)
	}
	if d.Notes != wantNotes {
		t.Fatalf("notes = %q, want %q", d.Notes, wantNotes)
	}

	// Pushed: the remote-tracking ref appears after a push to the bare
	// origin (from a separate clone) and a fetch; no network on Show.
	other := filepath.Join(e.root, "other-api")
	git(t, e.root, "clone", "-q", e.origin("api"), other)
	git(t, other, "fetch", "-q", api, task.Branch+":"+task.Branch)
	git(t, other, "push", "-q", "origin", task.Branch)
	if d, _ = e.app.Show(ctx, task.Slug); d.Repos[0].Pushed {
		t.Fatal("pushed before fetch")
	}
	git(t, e.canonical("api"), "fetch", "-q", "origin")
	if d, _ = e.app.Show(ctx, task.Slug); !d.Repos[0].Pushed || d.Repos[0].Unpushed != 0 || d.Repos[0].Ahead != 2 {
		t.Fatalf("not pushed after fetch: %+v", d.Repos[0])
	}
	// Unpushed counts commits made after the push.
	commitIn(t, api, "c.txt", "c\n")
	if d, _ = e.app.Show(ctx, task.Slug); !d.Repos[0].Pushed || d.Repos[0].Unpushed != 1 || d.Repos[0].Ahead != 3 ||
		d.Repos[0].Err != "" {
		t.Fatalf("after a new commit: %+v", d.Repos[0])
	}

	// Get carries the notes text (TUI details pane).
	v, err := e.app.Get(ctx, task.Slug)
	if err != nil || v.Notes != wantNotes {
		t.Fatalf("Get notes = %+v, %v", v, err)
	}

	if _, err := e.app.Show(ctx, "nope"); err == nil {
		t.Fatal("Show of unknown task succeeded")
	}
}

func TestNotesApp(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	task := &model.Task{Slug: "closed", Title: "Closed", Status: model.StatusDone, Branch: "atl/closed"}
	if err := e.app.Store.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	today := time.Now().Format("2006-01-02")
	line, err := e.app.AppendNote(ctx, "clo", "  note on a closed task \n", "")
	if err != nil || line != "- "+today+" [user] note on a closed task" {
		t.Fatalf("AppendNote = %q, %v", line, err)
	}
	for _, c := range []struct{ body, author string }{{"   ", "user"}, {"\x1b", "user"}, {"x", "bot"}} {
		if _, err := e.app.AppendNote(ctx, "closed", c.body, c.author); err == nil {
			t.Errorf("AppendNote(%q, %q) succeeded", c.body, c.author)
		}
	}
	if _, err := e.app.AppendNote(ctx, "missing", "x", "user"); err == nil {
		t.Error("AppendNote on unknown task succeeded")
	}
	tk, text, err := e.app.Notes(ctx, "closed")
	if err != nil || tk.ID != task.ID || text != line {
		t.Fatalf("Notes = %+v %q, %v", tk, text, err)
	}
	// SetNotes is a compare-and-set; ReplaceNotes is not
	if _, err := e.app.SetNotes(ctx, "closed", "mine", "something else"); !errors.Is(err, model.ErrNotesConflict) {
		t.Fatalf("SetNotes with a stale base = %v", err)
	}
	if saved, err := e.app.SetNotes(ctx, "closed", "mine\n", line); err != nil || saved != "mine" {
		t.Fatalf("SetNotes = %q, %v", saved, err)
	}
	if saved, err := e.app.ReplaceNotes(ctx, "closed", "theirs"); err != nil || saved != "theirs" {
		t.Fatalf("ReplaceNotes = %q, %v", saved, err)
	}
	if _, err := e.app.SetNotes(ctx, "missing", "x", ""); err == nil {
		t.Error("SetNotes on unknown task succeeded")
	}
	v, err := e.app.Get(ctx, "closed")
	if err != nil || v.Notes != "theirs" {
		t.Fatalf("Get = %+v, %v", v, err)
	}
	// who wrote each line: the TUI editor (SetNotes) and atl notes on the
	// host (ReplaceNotes) are the user, the assistant's gate
	// (ReplaceNotesKept) the assistant
	if _, err := e.app.SetNotes(ctx, "closed", "mine\ntheirs", "theirs"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.app.ReplaceNotesKept(ctx, "closed", "mine\ntheirs\nkept"); err != nil {
		t.Fatal(err)
	}
	blame, err := e.app.Store.NotesBlame(ctx, task.ID)
	var got []string
	for _, b := range blame {
		got = append(got, b.Author+" "+b.Text)
	}
	if want := "user mine|user theirs|assistant kept"; err != nil || strings.Join(got, "|") != want {
		t.Fatalf("NotesBlame = %q, %v; want %q", got, err, want)
	}
}

// TestReplaceNotesKeptHistory: the assistant's gate keeps in the notes
// history only the notes it replaces: not those a set leaves as they are
// (the same text, as stored) or refuses (too large).
func TestReplaceNotesKeptHistory(t *testing.T) {
	e := newTaskEnv(t)
	ctx := context.Background()
	task := &model.Task{Slug: "alpha", Title: "Alpha", Status: model.StatusDone, Branch: "atl/alpha"}
	if err := e.app.Store.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if _, err := e.app.ReplaceNotes(ctx, "alpha", "same"); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"same", "same \n\n"} {
		if out, err := e.app.ReplaceNotesKept(ctx, "alpha", text); err != nil || out != "same" {
			t.Fatalf("ReplaceNotesKept(%q) = %q, %v", text, out, err)
		}
	}
	if _, err := e.app.ReplaceNotesKept(ctx, "alpha", strings.Repeat("x", model.MaxNotesLen+1)); !errors.Is(err, model.ErrNotesTooLarge) {
		t.Fatalf("ReplaceNotesKept(too large) = %v", err)
	}
	if _, err := os.Stat(e.app.NotesHistory("alpha")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("history after no-op and refused sets: %v", err)
	}
	if out, err := e.app.ReplaceNotesKept(ctx, "alpha", "other"); err != nil || out != "other" {
		t.Fatalf("ReplaceNotesKept(other) = %q, %v", out, err)
	}
	b, err := os.ReadFile(e.app.NotesHistory("alpha"))
	if err != nil {
		t.Fatal(err)
	}
	if n := len(notesEntry.FindAllIndex(b, -1)); n != 1 || !strings.Contains(string(b), "\nsame\n") {
		t.Fatalf("history has %d entries, want 1 keeping %q:\n%s", n, "same", b)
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

// TestNotesHistoryCap: the notes history a task keeps of what the
// assistant replaced stays under 1 MiB: the oldest entries go first, whole,
// and the newest is always there.
func TestNotesHistoryCap(t *testing.T) {
	a := &App{Paths: config.Paths{StateDir: t.TempDir()}}
	body := strings.Repeat("x", 60<<10) // near model.MaxNotesLen
	for i := 0; i < 40; i++ {
		if err := a.keepNotes("alpha", fmt.Sprintf("version %d\n## not a heading\n%s\n", i, body)); err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(a.NotesHistory("alpha"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if len(s) > maxNotesHistory || len(s) < maxNotesHistory-(62<<10) || !strings.HasPrefix(s, "## ") ||
		!strings.Contains(s, "version 39\n") || strings.Contains(s, "version 0\n") {
		t.Errorf("history: %d bytes, starts %q, newest kept %v, oldest gone %v", len(s), s[:min(len(s), 80)],
			strings.Contains(s, "version 39\n"), !strings.Contains(s, "version 0\n"))
	}
	if n := strings.Count(s, " — before the assistant replaced or cleared them\n"); n != strings.Count(s, "version ") {
		t.Errorf("%d headings for %d entries: one cut in the middle", n, strings.Count(s, "version "))
	}
}

// TestNotesHistoryConcurrent: concurrent keepNotes calls (each atl notes
// --set is its own process) each add their entry: none is lost to another's
// rename, and no temp file is left behind.
func TestNotesHistoryConcurrent(t *testing.T) {
	a := &App{Paths: config.Paths{StateDir: t.TempDir()}}
	const n = 16
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		go func() { errs <- a.keepNotes("alpha", fmt.Sprintf("version %d", i)) }()
	}
	for i := 0; i < n; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(a.NotesHistory("alpha"))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		if !strings.Contains(string(b), fmt.Sprintf("\n\nversion %d\n\n", i)) {
			t.Errorf("entry %d lost:\n%s", i, b)
		}
	}
	ents, err := os.ReadDir(filepath.Dir(a.NotesHistory("alpha")))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	if strings.Join(names, " ") != "alpha.md alpha.md.lock" {
		t.Errorf("notes-history holds %q, want the history and its lock", names)
	}
	if fi, err := os.Stat(a.NotesHistory("alpha")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("history mode: %v, %v", fi.Mode(), err)
	}
}

// TestNotesHistoryWriteFails: when the new history cannot be written (here:
// its directory is read-only, so no temp file can be made), keepNotes fails
// and the old history is left as it was, never emptied or cut short.
func TestNotesHistoryWriteFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may write to any directory")
	}
	a := &App{Paths: config.Paths{StateDir: t.TempDir()}}
	for i := 0; i < 3; i++ {
		if err := a.keepNotes("alpha", fmt.Sprintf("version %d", i)); err != nil {
			t.Fatal(err)
		}
	}
	path := a.NotesHistory("alpha")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(path)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	if err := a.keepNotes("alpha", "version 3"); err == nil {
		t.Error("keepNotes succeeded in a read-only directory")
	}
	if after, err := os.ReadFile(path); err != nil || string(after) != string(before) {
		t.Errorf("history changed:\n%s\nwant:\n%s (%v)", after, before, err)
	}
}
