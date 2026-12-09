package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
