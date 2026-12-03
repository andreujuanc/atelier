package store

import (
	"context"
	"testing"
	"time"

	"github.com/andreujuanc/atelier/internal/model"
)

// TestMoveClaudeSessionID: the id moves from a session that is over to
// another, in one go; not from a live one, nor from one without it, nor to
// a session that does not exist (the other row then keeps it).
func TestMoveClaudeSessionID(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	task := mkTask(t, s, "t", model.StatusActive, 0)
	at := time.UnixMilli(5_000_000)
	mk := func(st model.SessionState, cid string) *model.Session {
		t.Helper()
		ss := &model.Session{TaskID: task.ID, ClaudeSessionID: cid, State: st, Harness: "antigravity"}
		if err := s.CreateSession(ctx, ss); err != nil {
			t.Fatal(err)
		}
		return ss
	}
	get := func(id int64) *model.Session {
		t.Helper()
		ss, err := s.GetSession(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return ss
	}
	to := mk(model.StateIdle, "mine")
	for _, st := range []model.SessionState{model.StateEnded, model.StateStopped} {
		from := mk(st, "c-"+string(st))
		ok, err := s.MoveClaudeSessionID(ctx, from.ID, to.ID, from.ClaudeSessionID, at)
		if err != nil || !ok {
			t.Fatalf("%s: %v, %v", st, ok, err)
		}
		if g := get(from.ID); g.ClaudeSessionID != "" || g.State != st {
			t.Errorf("%s: from row %+v", st, g)
		}
		if g := get(to.ID); g.ClaudeSessionID != from.ClaudeSessionID || g.State != model.StateIdle || !g.LastEventAt.Equal(at) {
			t.Errorf("%s: to row %+v", st, g)
		}
	}
	for _, st := range []model.SessionState{model.StateRunning, model.StateWaiting, model.StateIdle} {
		from := mk(st, "live-"+string(st))
		if ok, err := s.MoveClaudeSessionID(ctx, from.ID, to.ID, from.ClaudeSessionID, at); err != nil || ok {
			t.Errorf("%s: moved from a live row: %v, %v", st, ok, err)
		}
		if g := get(from.ID); g.ClaudeSessionID != from.ClaudeSessionID {
			t.Errorf("%s: live row lost its id: %+v", st, g)
		}
	}
	other := mk(model.StateEnded, "x")
	if ok, err := s.MoveClaudeSessionID(ctx, other.ID, to.ID, "y", at); err != nil || ok {
		t.Errorf("moved an id the row does not have: %v, %v", ok, err)
	}
	if ok, err := s.MoveClaudeSessionID(ctx, other.ID, 9999, "x", at); err == nil || ok {
		t.Errorf("moved to a missing row: %v, %v", ok, err)
	}
	if g := get(other.ID); g.ClaudeSessionID != "x" {
		t.Errorf("a failed move cleared the id: %+v", g)
	}
}

// TestEndHookAgySessions: only live Antigravity rows that atl never named
// or launched (an earlier atl's hooks made them) are ended.
func TestEndHookAgySessions(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	task := mkTask(t, s, "t", model.StatusActive, 0)
	mk := func(h string, st model.SessionState, name string) *model.Session {
		t.Helper()
		ss := &model.Session{TaskID: task.ID, ClaudeSessionID: "c", State: st, Harness: h, Name: name}
		if err := s.CreateSession(ctx, ss); err != nil {
			t.Fatal(err)
		}
		return ss
	}
	orphan := mk("antigravity", model.StateIdle, "")
	orphanRunning := mk("antigravity", model.StateRunning, "")
	named := mk("antigravity", model.StateIdle, "agy-9")
	launched := mk("antigravity", model.StateIdle, "")
	if err := s.SetSessionLaunch(ctx, launched.ID, "@1", ""); err != nil {
		t.Fatal(err)
	}
	claude := mk("claude", model.StateIdle, "")
	stopped := mk("antigravity", model.StateStopped, "")
	n, err := s.EndHookAgySessions(ctx, time.Time{})
	if err != nil || n != 2 {
		t.Fatalf("ended %d, %v; want 2", n, err)
	}
	for _, c := range []struct {
		ss   *model.Session
		want model.SessionState
	}{{orphan, model.StateEnded}, {orphanRunning, model.StateEnded}, {named, model.StateIdle},
		{launched, model.StateIdle}, {claude, model.StateIdle}, {stopped, model.StateStopped}} {
		if g, _ := s.GetSession(ctx, c.ss.ID); g.State != c.want {
			t.Errorf("session %d (%s %q): %s, want %s", c.ss.ID, c.ss.Harness, c.ss.Name, g.State, c.want)
		}
	}
}
