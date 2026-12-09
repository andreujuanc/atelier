package store

import (
	"context"
	"errors"
	"fmt"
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
	if ok, err := s.MoveClaudeSessionID(ctx, other.ID, 9999, "x", at); !errors.Is(err, ErrNotFound) || ok {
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

// TestEndStaleHookSessions: only live Claude Code rows that atl never named
// or launched (the hooks made them) are ended, when they had no event since
// the cutoff or have no Claude id.
func TestEndStaleHookSessions(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	task := mkTask(t, s, "t", model.StatusActive, 0)
	cutoff := time.UnixMilli(5_000_000)
	old, recent := cutoff.Add(-time.Second), cutoff.Add(time.Second)
	mk := func(h string, st model.SessionState, cid, name string, last time.Time) *model.Session {
		t.Helper()
		ss := &model.Session{TaskID: task.ID, ClaudeSessionID: cid, State: st, Harness: h, Name: name, LastEventAt: last}
		if err := s.CreateSession(ctx, ss); err != nil {
			t.Fatal(err)
		}
		return ss
	}
	stale := mk("claude", model.StateIdle, "c1", "", old)
	staleRunning := mk("claude", model.StateRunning, "c2", "", old)
	noID := mk("claude", model.StateWaiting, "", "", recent)
	fresh := mk("claude", model.StateIdle, "c3", "", recent)
	named := mk("claude", model.StateIdle, "c4", "claude-9", old)
	targeted := mk("claude", model.StateIdle, "c5", "", old)
	if err := s.SetSessionLaunch(ctx, targeted.ID, "@1", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSessionState(ctx, targeted.ID, model.StateIdle, old); err != nil {
		t.Fatal(err)
	}
	claimed := mk("claude", model.StateStopped, "c6", "", old)
	if ok, err := s.ClaimStopped(ctx, claimed.ID, old); err != nil || !ok {
		t.Fatalf("claim: %v, %v", ok, err)
	}
	agy := mk("antigravity", model.StateIdle, "c7", "", old)
	stopped := mk("claude", model.StateStopped, "c8", "", old)
	at := time.UnixMilli(9_000_000)
	n, err := s.EndStaleHookSessions(ctx, cutoff, at)
	if err != nil || n != 3 {
		t.Fatalf("ended %d, %v; want 3", n, err)
	}
	for _, c := range []struct {
		ss   *model.Session
		want model.SessionState
	}{{stale, model.StateEnded}, {staleRunning, model.StateEnded}, {noID, model.StateEnded},
		{fresh, model.StateIdle}, {named, model.StateIdle}, {targeted, model.StateIdle},
		{claimed, model.StateIdle}, {agy, model.StateIdle}, {stopped, model.StateStopped}} {
		g, _ := s.GetSession(ctx, c.ss.ID)
		if g.State != c.want {
			t.Errorf("session %d (%s %q %q): %s, want %s", c.ss.ID, c.ss.Harness, c.ss.ClaudeSessionID, c.ss.Name, g.State, c.want)
		}
		if c.want == model.StateEnded && !g.LastEventAt.Equal(at) {
			t.Errorf("session %d: last_event_at %v, want %v", c.ss.ID, g.LastEventAt, at)
		}
	}
}

// TestEndExtraHookSessions: all but the newest keep live hook-made Claude
// rows of the task are ended; other tasks' rows and atl's own are not.
func TestEndExtraHookSessions(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	task := mkTask(t, s, "t", model.StatusActive, 0)
	other := mkTask(t, s, "o", model.StatusActive, 0)
	mk := func(taskID int64, name string, last int64) *model.Session {
		t.Helper()
		ss := &model.Session{TaskID: taskID, ClaudeSessionID: fmt.Sprint("c", last), State: model.StateIdle,
			Name: name, LastEventAt: time.UnixMilli(last)}
		if err := s.CreateSession(ctx, ss); err != nil {
			t.Fatal(err)
		}
		return ss
	}
	var rows []*model.Session
	for _, last := range []int64{5000, 1000, 4000, 2000, 3000} {
		rows = append(rows, mk(task.ID, "", last))
	}
	tie := mk(task.ID, "", 1000) // same time as rows[1], a later id: newer
	mine := mk(task.ID, "claude-1", 1)
	theirs := mk(other.ID, "", 1)
	n, err := s.EndExtraHookSessions(ctx, task.ID, 3, time.Time{})
	if err != nil || n != 3 {
		t.Fatalf("ended %d, %v; want 3", n, err)
	}
	for _, c := range []struct {
		ss   *model.Session
		want model.SessionState
	}{{rows[0], model.StateIdle}, {rows[2], model.StateIdle}, {rows[4], model.StateIdle},
		{rows[3], model.StateEnded}, {tie, model.StateEnded}, {rows[1], model.StateEnded},
		{mine, model.StateIdle}, {theirs, model.StateIdle}} {
		if g, _ := s.GetSession(ctx, c.ss.ID); g.State != c.want {
			t.Errorf("session %d (task %d, %q, %v): %s, want %s", c.ss.ID, c.ss.TaskID, c.ss.Name, c.ss.LastEventAt, g.State, c.want)
		}
	}
	if n, err := s.EndExtraHookSessions(ctx, task.ID, 3, time.Time{}); err != nil || n != 0 {
		t.Fatalf("again: ended %d, %v", n, err)
	}
}
