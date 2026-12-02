package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/andreujuanc/atelier/internal/model"
)

// TestMigrationHarness: sessions from before the harness column ran Claude
// Code; a new session records its harness ("" is claude).
func TestMigrationHarness(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "atelier.db")
	makeAtVersion(t, path, 11)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO tasks (id, slug, title, status, branch, port_offset, created_at, updated_at)
		VALUES (1, 'one', 'One', 'active', 'atl/one', 0, 1000, 1000)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO sessions (id, task_id, claude_session_id, state, created_at, last_event_at)
		VALUES (1, 1, 'cid', 'stopped', 1000, 1000)`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if v := rawVersion(t, path); v != len(migrations) {
		t.Fatalf("user_version %d, want %d", v, len(migrations))
	}
	old, err := s.GetSession(ctx, 1)
	if err != nil || old.Harness != "claude" || old.ClaudeSessionID != "cid" {
		t.Fatalf("old session %+v, %v", old, err)
	}
	agy := &model.Session{TaskID: 1, State: model.StateIdle, Harness: "antigravity"}
	if err := s.CreateNamedSession(ctx, agy, func(id int64) string { return "agy-x" }); err != nil {
		t.Fatal(err)
	}
	none := &model.Session{TaskID: 1, State: model.StateIdle}
	if err := s.CreateSession(ctx, none); err != nil || none.Harness != model.DefaultHarness {
		t.Fatalf("CreateSession: %+v, %v", none, err)
	}
	ss, err := s.ListSessions(ctx, 1)
	if err != nil || len(ss) != 3 || ss[1].Harness != "antigravity" || ss[1].Name != "agy-x" || ss[2].Harness != "claude" {
		t.Fatalf("sessions %+v, %v", ss, err)
	}
}
