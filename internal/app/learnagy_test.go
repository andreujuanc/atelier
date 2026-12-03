package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andreujuanc/atelier/internal/learn"
	"github.com/andreujuanc/atelier/internal/model"
)

func readFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "learn", "testdata", "agy", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestLearnExtractsAgy: atl learn reads an Antigravity session's
// conversations (its id and the earlier ones session_transcripts holds)
// from the task's agy dir, or the user's ~/.gemini, with agy's input
// history, next to the task's Claude sessions; each conversation once;
// ids that are not conversation ids and symlinked transcripts are not
// read; new agy prompts change the input hash. atl show titles the
// session from agy's annotations, else its first prompt.
func TestLearnExtractsAgy(t *testing.T) {
	e := newTaskEnv(t)
	home := filepath.Join(e.root, "home")
	t.Setenv("HOME", home)
	ctx := context.Background()
	task := &model.Task{Slug: "agyt", Title: "Agy", Status: model.StatusActive, Branch: "atl/agyt"}
	if err := e.app.Store.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	const (
		conv1   = "11111111-1111-4111-8111-111111111111"
		conv2   = "22222222-2222-4222-8222-222222222222"
		linked  = "44444444-4444-4444-8444-444444444444"
		dirLink = "55555555-5555-4555-8555-555555555555"
		hostID  = "66666666-6666-4666-8666-666666666666"
	)
	agy := e.app.Paths.AgyDir("agyt")
	at := func(root, id string) string {
		return filepath.Join(root, filepath.FromSlash(learn.AgyTranscriptRel(id)))
	}
	writeTestFile(t, at(agy, conv1), readFixture(t, "conversation1.jsonl"))
	writeTestFile(t, at(agy, conv2), readFixture(t, "conversation2.jsonl"))
	writeTestFile(t, filepath.Join(agy, "antigravity-cli", "history.jsonl"), readFixture(t, "history.jsonl"))
	// A transcript that is a symlink to a file of the user's, and a
	// conversation dir that is a symlink to the user's own brain dir.
	secret := filepath.Join(e.root, "secret.jsonl")
	writeTestFile(t, secret, `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","content":"SECRET-OF-THE-USER"}`+"\n")
	if err := os.MkdirAll(filepath.Dir(at(agy, linked)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, at(agy, linked)); err != nil {
		t.Fatal(err)
	}
	userBrain := filepath.Join(home, ".gemini", "antigravity-cli", "brain", "u")
	writeTestFile(t, filepath.Join(userBrain, ".system_generated", "logs", "transcript_full.jsonl"),
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","content":"SECRET-OF-THE-USER too"}`+"\n")
	if err := os.Symlink(userBrain, filepath.Join(agy, "antigravity-cli", "brain", dirLink)); err != nil {
		t.Fatal(err)
	}
	// A session run with the sandbox off: in the user's ~/.gemini.
	writeTestFile(t, at(filepath.Join(home, ".gemini"), hostID),
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-03T09:00:00Z","content":"<USER_REQUEST>\nfrom the host\n</USER_REQUEST>"}`+"\n")
	// A Claude session of the same task.
	claude := filepath.Join(e.app.Paths.ClaudeDir("agyt"), "projects", "p", "c.jsonl")
	writeTestFile(t, claude, `{"type":"user","uuid":"c1","sessionId":"c","origin":{"kind":"human"},"timestamp":"2026-12-01T10:00:00Z","message":{"role":"user","content":"claude prompt"}}`+"\n")

	sessions := []*model.Session{
		{TaskID: task.ID, State: model.StateEnded, Harness: "antigravity", ClaudeSessionID: conv2},
		{TaskID: task.ID, State: model.StateEnded, Harness: "antigravity", ClaudeSessionID: linked},
		{TaskID: task.ID, State: model.StateEnded, Harness: "antigravity", ClaudeSessionID: dirLink},
		{TaskID: task.ID, State: model.StateEnded, Harness: "antigravity", ClaudeSessionID: hostID},
		{TaskID: task.ID, State: model.StateEnded, TranscriptPath: claude},
	}
	for _, s := range sessions {
		if err := e.app.Store.CreateSession(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	// The first row was in conversation 1 before /clear; the second row
	// had it too (read once); ids that are paths are not read.
	for _, add := range []struct {
		s  int
		id string
	}{{0, conv1}, {1, conv1}, {0, "../../../../secret"}, {1, "a/b"}} {
		if err := e.app.Store.AddSessionTranscript(ctx, sessions[add.s].ID, add.id); err != nil {
			t.Fatal(err)
		}
	}

	extract := func() TaskExtract {
		t.Helper()
		exs, err := e.app.LearnExtracts(ctx, "agyt")
		if err != nil || len(exs) != 1 {
			t.Fatalf("%v %+v", err, exs)
		}
		return exs[0]
	}
	ex := extract()
	var texts, kinds []string
	for _, p := range ex.Prompts {
		texts = append(texts, p.Text)
		kinds = append(kinds, p.Kind)
		if p.Session == 0 {
			t.Errorf("no session: %+v", p)
		}
	}
	all := strings.Join(texts, "\n")
	if len(ex.Prompts) != 15 || strings.Contains(all, "SECRET") || ex.Prompts[0].Text != "claude prompt" ||
		ex.Prompts[1].Text != "say hi in one word" || ex.Prompts[1].Session != sessions[0].ID ||
		ex.Prompts[14].Text != "from the host" || ex.Prompts[14].Session != sessions[3].ID {
		t.Fatalf("prompts:\n%s", all)
	}
	if got := strings.Count(strings.Join(kinds, ","), learn.KindRejection); got != 2 {
		t.Errorf("%d rejections: %v", got, kinds)
	}
	warnings := strings.Join(ex.Warnings, "\n")
	for _, w := range []string{`"../../../../secret": not a conversation id`, `"a/b": not a conversation id`,
		"conversation " + linked, "conversation " + dirLink} {
		if !strings.Contains(warnings, w) {
			t.Errorf("no warning %q in:\n%s", w, warnings)
		}
	}

	// A new prompt is new input; the same files are the same.
	if again := extract(); again.InputHash != ex.InputHash {
		t.Error("the same input hashed differently")
	}
	f, err := os.OpenFile(at(agy, conv2), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(`{"step_index":9,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-02T15:00:00Z","content":"<USER_REQUEST>\nno tables please\n</USER_REQUEST>"}` + "\n")
	f.Close()
	if next := extract(); next.InputHash == ex.InputHash || len(next.Prompts) != 16 {
		t.Errorf("after a new agy prompt: %d prompts, hash changed %v", len(next.Prompts), next.InputHash != ex.InputHash)
	}

	// atl show: the first prompt, then agy's title once it has one.
	d, err := e.app.Show(ctx, "agyt")
	if err != nil {
		t.Fatal(err)
	}
	if got := d.SessionTitles[sessions[0].ID]; got != "after clear: reply ok" {
		t.Errorf("title %q", got)
	}
	if _, ok := d.SessionTitles[sessions[1].ID]; ok {
		t.Errorf("a title from a symlinked transcript: %q", d.SessionTitles[sessions[1].ID])
	}
	writeTestFile(t, filepath.Join(agy, "antigravity-cli", "annotations", conv2+".pbtxt"), `title:"Clear \"and\" Reply \303\251"`)
	if d, err = e.app.Show(ctx, "agyt"); err != nil || d.SessionTitles[sessions[0].ID] != `Clear "and" Reply é` {
		t.Errorf("annotated title %q, %v", d.SessionTitles[sessions[0].ID], err)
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
