package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/andreujuanc/atelier/internal/model"
)

// TestSessionPrompts: a session set waiting by OpenPrompt goes running only
// once every agent with a prompt open has closed it; ClearPrompts forgets
// them; deleting the task deletes them.
func TestSessionPrompts(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	task := mkTask(t, s, "t", model.StatusActive, 0)
	at := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	mk := func(st model.SessionState) int64 {
		ss := &model.Session{TaskID: task.ID, ClaudeSessionID: "c", TmuxTarget: "@7", Name: "n", State: st}
		if err := s.CreateSession(ctx, ss); err != nil {
			t.Fatal(err)
		}
		return ss.ID
	}
	state := func(id int64) model.SessionState {
		t.Helper()
		g, err := s.GetSession(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return g.State
	}
	open := func(id int64, agent string) {
		t.Helper()
		if err := s.OpenPrompt(ctx, id, agent, at); err != nil {
			t.Fatal(err)
		}
	}
	closeP := func(id int64, agent string, want bool) {
		t.Helper()
		ok, err := s.ClosePrompt(ctx, id, agent, at)
		if err != nil || ok != want {
			t.Fatalf("ClosePrompt(%q) = %v, %v; want %v", agent, ok, err, want)
		}
	}
	prompts := func() int {
		t.Helper()
		var n int
		if err := s.db.QueryRow(`SELECT count(*) FROM session_prompts`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	id := mk(model.StateRunning)
	other := mk(model.StateRunning)
	open(id, "a1")
	open(id, "a1") // twice: still one prompt
	open(id, "")
	open(other, "a1")
	if g, err := s.GetSession(ctx, id); err != nil || g.State != model.StateWaiting || !g.LastEventAt.Equal(at) {
		t.Fatalf("after OpenPrompt: %+v, %v", g, err)
	}
	closeP(id, "a2", false) // an agent without a prompt
	closeP(id, "a1", false) // the main agent's is still open
	if state(id) != model.StateWaiting {
		t.Fatalf("state = %s, want waiting", state(id))
	}
	closeP(id, "", true)
	if state(id) != model.StateRunning || state(other) != model.StateWaiting {
		t.Fatalf("states = %s, %s; want running, waiting", state(id), state(other))
	}
	closeP(id, "", false) // running: nothing to do

	// Waiting without a prompt recorded (a permission Notification).
	if err := s.SetSessionState(ctx, id, model.StateWaiting, at); err != nil {
		t.Fatal(err)
	}
	closeP(id, "a9", true)

	// ClearPrompts forgets only that session's.
	open(id, "a1")
	if err := s.ClearPrompts(ctx, id); err != nil {
		t.Fatal(err)
	}
	if n := prompts(); n != 1 {
		t.Fatalf("%d prompts after ClearPrompts, want 1 (the other session's)", n)
	}
	closeP(id, "a2", true)

	// Unknown session.
	if err := s.OpenPrompt(ctx, 9999, "", at); err == nil {
		t.Error("OpenPrompt(9999): want error")
	}
	if ok, err := s.ClosePrompt(ctx, 9999, "", at); ok || err != nil {
		t.Errorf("ClosePrompt(9999) = %v, %v", ok, err)
	}
	if err := s.ClearPrompts(ctx, 9999); err != nil {
		t.Errorf("ClearPrompts(9999) = %v", err)
	}

	// The prompts go with their session.
	open(id, "a1")
	if err := s.DeleteTask(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	if n := prompts(); n != 0 {
		t.Errorf("%d prompts after DeleteTask, want 0", n)
	}
	if _, err := s.GetSession(ctx, id); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetSession after DeleteTask: %v", err)
	}
}

// TestMigrationV15FromV14: a database from before session_prompts gets the
// table, and a waiting session in it (no prompt recorded) still goes
// running at its next ClosePrompt.
func TestMigrationV15FromV14(t *testing.T) {
	path := filepath.Join(t.TempDir(), "atelier.db")
	makeAtVersion(t, path, 14)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO tasks (id, slug, title, status, branch, port_offset, created_at, updated_at) VALUES (1, 't', 'T', 'active', 'atl/t', 0, 0, 0)`,
		`INSERT INTO sessions (id, task_id, state, created_at, last_event_at) VALUES (1, 1, 'waiting', 0, 0)`,
	} {
		if _, err := db.Exec(q); err != nil {
			db.Close()
			t.Fatal(err)
		}
	}
	db.Close()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if v := 0; s.db.QueryRow("PRAGMA user_version").Scan(&v) != nil || v != len(migrations) || len(migrations) < 15 {
		t.Fatalf("user_version = %d, migrations %d", v, len(migrations))
	}
	ok, err := s.ClosePrompt(context.Background(), 1, "", time.Now())
	if err != nil || !ok {
		t.Fatalf("ClosePrompt = %v, %v", ok, err)
	}
}
