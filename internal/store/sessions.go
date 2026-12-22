package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/andreujuanc/atelier/internal/model"
)

const sessionCols = `id, task_id, claude_session_id, tmux_target, name, state, created_at, last_event_at, transcript_path, background, launch_seq, harness`

// liveState is the condition on sessions that a session is live
// (model.SessionState.Live: running, waiting, idle). It is the WHERE of the
// partial index sessions_live (migration v16) word for word: SQLite uses
// that index only for a query whose WHERE has this very term, so a query
// for the live sessions uses liveState (prefixed with the table's alias in
// a join), not its own spelling of it. Should the live states ever change,
// the index needs a new migration (TestLiveStateIsIndexWhere).
var liveState = inSet("state", model.AllSessionStates, model.SessionState.Live)

// overState is the condition on sessions that a session is over (not live:
// stopped, ended).
var overState = inSet("state", model.AllSessionStates, func(st model.SessionState) bool { return !st.Live() })

func scanSession(sc scanner) (*model.Session, error) {
	var ss model.Session
	var state string
	var created, last int64
	if err := sc.Scan(&ss.ID, &ss.TaskID, &ss.ClaudeSessionID, &ss.TmuxTarget, &ss.Name,
		&state, &created, &last, &ss.TranscriptPath, &ss.Background, &ss.LaunchSeq, &ss.Harness); err != nil {
		return nil, err
	}
	ss.State = model.SessionState(state)
	ss.CreatedAt = msTime(created)
	ss.LastEventAt = msTime(last)
	return &ss, nil
}

func (s *Store) querySessions(ctx context.Context, query string, args ...any) ([]model.Session, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Session
	for rows.Next() {
		ss, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *ss)
	}
	return out, rows.Err()
}

func (s *Store) getSession(ctx context.Context, desc, where string, args ...any) (*model.Session, error) {
	ss, err := scanSession(s.db.QueryRowContext(ctx, `SELECT `+sessionCols+` FROM sessions WHERE `+where, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("session %s: %w", desc, ErrNotFound)
	}
	return ss, err
}

// CreateSession inserts sess, setting sess.ID and filling zero
// CreatedAt/LastEventAt with now.
func (s *Store) CreateSession(ctx context.Context, sess *model.Session) error {
	return insertSession(ctx, s.db, sess)
}

// CreateNamedSession is CreateSession for a session atl is about to launch
// a window for: in the same transaction the row is named name(id) (and
// sess.Name set), so that it is known as atl's launch from the start (see
// ListUnrecordedLaunches).
func (s *Store) CreateNamedSession(ctx context.Context, sess *model.Session, name func(id int64) string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	cp := *sess
	if err := insertSession(ctx, tx, &cp); err != nil {
		return err
	}
	cp.Name = name(cp.ID)
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET name = ? WHERE id = ?`, cp.Name, cp.ID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	*sess = cp
	return nil
}

func insertSession(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, sess *model.Session) error {
	if !sess.State.Valid() {
		return fmt.Errorf("store: invalid session state %q", sess.State)
	}
	created, last := normTime(sess.CreatedAt), normTime(sess.LastEventAt)
	harness := sess.Harness
	if harness == "" {
		harness = model.DefaultHarness
	}
	res, err := db.ExecContext(ctx, `INSERT INTO sessions
		(task_id, claude_session_id, tmux_target, name, state, created_at, last_event_at, transcript_path, harness)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sess.TaskID, sess.ClaudeSessionID, sess.TmuxTarget, sess.Name, string(sess.State),
		toMS(created), toMS(last), sess.TranscriptPath, harness)
	if err != nil {
		return fmt.Errorf("store: insert session for task %d: %w", sess.TaskID, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return err
	}
	sess.ID, sess.CreatedAt, sess.LastEventAt, sess.Harness = id, created, last, harness
	return nil
}

// GetSession returns the session with the given id.
func (s *Store) GetSession(ctx context.Context, id int64) (*model.Session, error) {
	return s.getSession(ctx, fmt.Sprint(id), "id = ?", id)
}

// GetSessionByClaudeID returns the most recent (highest id) session with the
// given Claude session id. An empty cid never matches.
func (s *Store) GetSessionByClaudeID(ctx context.Context, cid string) (*model.Session, error) {
	if cid == "" {
		return nil, fmt.Errorf("session with empty claude id: %w", ErrNotFound)
	}
	return s.getSession(ctx, fmt.Sprintf("claude id %q", cid),
		"claude_session_id = ? ORDER BY id DESC LIMIT 1", cid)
}

// GetSessionByClaudeIDInTask is GetSessionByClaudeID among task taskID's
// sessions only: rows of other tasks never match.
func (s *Store) GetSessionByClaudeIDInTask(ctx context.Context, cid string, taskID int64) (*model.Session, error) {
	if cid == "" {
		return nil, fmt.Errorf("session with empty claude id: %w", ErrNotFound)
	}
	return s.getSession(ctx, fmt.Sprintf("claude id %q in task %d", cid, taskID),
		"claude_session_id = ? AND task_id = ? ORDER BY id DESC LIMIT 1", cid, taskID)
}

// ClaudeIDInOtherTask reports whether a session of a task other than taskID
// has Claude session id cid ("" never matches).
func (s *Store) ClaudeIDInOtherTask(ctx context.Context, cid string, taskID int64) (bool, error) {
	if cid == "" {
		return false, nil
	}
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE claude_session_id = ? AND task_id != ? LIMIT 1`,
		cid, taskID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// ListSessions returns a task's sessions ordered by created_at asc.
func (s *Store) ListSessions(ctx context.Context, taskID int64) ([]model.Session, error) {
	return s.querySessions(ctx, `SELECT `+sessionCols+` FROM sessions WHERE task_id = ?
		ORDER BY created_at, id`, taskID)
}

// ListSessionsByTask returns the sessions of the tasks taskIDs by task id,
// each task's ordered as ListSessions orders them: one query for what would
// be one ListSessions per task.
func (s *Store) ListSessionsByTask(ctx context.Context, taskIDs []int64) (map[int64][]model.Session, error) {
	ids, err := json.Marshal(taskIDs)
	if err != nil {
		return nil, err
	}
	ss, err := s.querySessions(ctx, `SELECT `+sessionCols+` FROM sessions
		WHERE task_id IN (SELECT value FROM json_each(?)) ORDER BY created_at, id`, string(ids))
	if err != nil {
		return nil, err
	}
	out := map[int64][]model.Session{}
	for _, sess := range ss {
		out[sess.TaskID] = append(out[sess.TaskID], sess)
	}
	return out, nil
}

// ListSessionsByState returns sessions in any of the given states (all
// sessions if none given), ordered by created_at asc.
func (s *Store) ListSessionsByState(ctx context.Context, states ...model.SessionState) ([]model.Session, error) {
	where := "1"
	var args []any
	if len(states) > 0 {
		for _, st := range states {
			if !st.Valid() {
				return nil, fmt.Errorf("store: invalid session state %q", st)
			}
			args = append(args, string(st))
		}
		where = "state IN (" + placeholders(len(states)) + ")"
	}
	return s.querySessions(ctx, `SELECT `+sessionCols+` FROM sessions WHERE `+where+
		` ORDER BY created_at, id`, args...)
}

// UpdateSession writes sess's mutable fields (claude_session_id, tmux_target,
// name, state, last_event_at). A zero LastEventAt is replaced with now.
func (s *Store) UpdateSession(ctx context.Context, sess *model.Session) error {
	if !sess.State.Valid() {
		return fmt.Errorf("store: invalid session state %q", sess.State)
	}
	last := normTime(sess.LastEventAt)
	if err := s.execOne(ctx, "session", sess.ID, `UPDATE sessions SET claude_session_id = ?, tmux_target = ?,
		name = ?, state = ?, last_event_at = ?, background = '' WHERE id = ?`,
		sess.ClaudeSessionID, sess.TmuxTarget, sess.Name, string(sess.State), toMS(last), sess.ID); err != nil {
		return err
	}
	sess.LastEventAt = last
	return nil
}

// Every state change clears a session's background (see
// model.Session.Background), except SetLiveState, which sets it.

// SetSessionState sets a session's state and last_event_at (now if at is zero).
func (s *Store) SetSessionState(ctx context.Context, id int64, st model.SessionState, at time.Time) error {
	if !st.Valid() {
		return fmt.Errorf("store: invalid session state %q", st)
	}
	return s.execOne(ctx, "session", id, `UPDATE sessions SET state = ?, last_event_at = ?, background = '' WHERE id = ?`,
		string(st), toMS(normTime(at)), id)
}

// atLaunch is the condition (two arguments, both the launch) that a
// session is still at launch, the LaunchSeq the Claude (or Antigravity)
// sending an event was started at ($ATL_LAUNCH), if launch is not
// negative. The record of that launch's window (SetSessionLaunch) bumps it
// to launch+1; a session launched again since (claimed for a resume, which
// bumps it further) is not at launch: the event is its old Claude's,
// coming late.
const atLaunch = `(? < 0 OR launch_seq <= ? + 1)`

// liveAtLaunch is the condition (two arguments, both the launch) that a
// session is live (running, waiting, idle) and still at launch (atLaunch).
// A session atl itself stopped or ended is not: only a SessionStart (its
// resume) makes it live again.
var liveAtLaunch = liveState + ` AND ` + atLaunch

// hookStateChange is the condition (two arguments, both the launch) of the
// state changes the hooks make (SetLiveState, OpenPrompt): liveAtLaunch,
// or a row the hooks made (hookMadeClaude), which no launch of atl's can
// be late from and which Recover ends while its Claude may still run
// (EndStaleHookSessions): that Claude's next event sets it live again.
var hookStateChange = `((` + liveAtLaunch + `) OR (` + hookMadeClaude + `))`

// SetLiveState sets a live session's state to st, which must be live, and
// last_event_at (now if at is zero), reporting whether it did, with the
// background work its Claude still has in flight, one per line ("": none;
// only a Stop, to idle, reports any). A session that is not live or not at
// launch (liveAtLaunch) is left as it is: the event is late, from a Claude
// atl stopped, ended or launched again since; except a row the hooks made
// (see hookStateChange). An unknown id is not an error.
func (s *Store) SetLiveState(ctx context.Context, id, launch int64, st model.SessionState, background string, at time.Time) (bool, error) {
	if !st.Live() {
		return false, fmt.Errorf("store: %q is not a live session state", st)
	}
	return s.changed(ctx, `UPDATE sessions SET state = ?, last_event_at = ?, background = ?
		WHERE id = ? AND `+hookStateChange, string(st), toMS(normTime(at)), background, id, launch, launch)
}

// Launch identifies one launch of a live session's window, as observed by
// ListLaunchedLive: the recorded tmux target plus the session's launch
// sequence number (bumped by ClaimStopped and SetSessionLaunch). Window ids
// are reused after a tmux server restart, so the target alone does not
// identify a launch.
type Launch struct {
	ID     int64
	Target string
	Seq    int64
}

// launchedLiveQuery is ListLaunchedLive's query.
var launchedLiveQuery = `SELECT id, tmux_target, launch_seq FROM sessions
	WHERE ` + liveState + ` AND tmux_target != '' ORDER BY id`

// ListLaunchedLive returns every live session (running, waiting, idle) that
// has a recorded tmux target, with the launch it was observed at.
func (s *Store) ListLaunchedLive(ctx context.Context) ([]Launch, error) {
	rows, err := s.db.QueryContext(ctx, launchedLiveQuery)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Launch
	for rows.Next() {
		var l Launch
		if err := rows.Scan(&l.ID, &l.Target, &l.Seq); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// MarkStoppedIfLaunch sets the session to stopped (last_event_at = at, now if
// zero) only if it is still live and still at the launch l (same non-empty
// tmux target and launch sequence number). A session relaunched since l was
// observed — even into a window that reuses the old window id — or ended
// meanwhile is left alone. It reports whether the row changed.
func (s *Store) MarkStoppedIfLaunch(ctx context.Context, l Launch, at time.Time) (bool, error) {
	return s.changed(ctx, `UPDATE sessions SET state = 'stopped', last_event_at = ?, background = ''
		WHERE id = ? AND `+liveState+` AND tmux_target != ''
		AND tmux_target = ? AND launch_seq = ?`, toMS(normTime(at)), l.ID, l.Target, l.Seq)
}

// Unrecorded is a live session whose window atl launched, or was about to,
// without recording it (see ListUnrecordedLaunches).
type Unrecorded struct {
	ID, TaskID int64
	Slug       string // its task's
	Name       string // its window name ("" before a resume of a row the hooks made)
	Seq        int64  // its launch sequence number
}

// unrecordedLaunchesQuery is ListUnrecordedLaunches's query.
var unrecordedLaunchesQuery = `SELECT s.id, s.task_id, t.slug, s.name, s.launch_seq
	FROM sessions s JOIN tasks t ON t.id = s.task_id
	WHERE s.` + liveState + ` AND s.tmux_target = ''
	AND (s.name != '' OR s.launch_seq > 0) ORDER BY s.id`

// ListUnrecordedLaunches returns the live sessions (running, waiting, idle)
// that atl made or claimed for a launch (they have a window name, or a
// launch sequence number past 0) and whose window it has not recorded (an
// empty tmux target): a launch under way, or one whose atl died before it
// recorded the window. A row the hooks made for a Claude atl did not launch
// has neither.
func (s *Store) ListUnrecordedLaunches(ctx context.Context) ([]Unrecorded, error) {
	rows, err := s.db.QueryContext(ctx, unrecordedLaunchesQuery)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Unrecorded
	for rows.Next() {
		var u Unrecorded
		if err := rows.Scan(&u.ID, &u.TaskID, &u.Slug, &u.Name, &u.Seq); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// MarkStoppedIfUnrecorded sets the session to stopped (last_event_at = at,
// now if zero) only if it is still live, still has no tmux target and is
// still at launch sequence u.Seq: a launch recorded since u was observed is
// left alone. It reports whether the row changed.
func (s *Store) MarkStoppedIfUnrecorded(ctx context.Context, u Unrecorded, at time.Time) (bool, error) {
	return s.changed(ctx, `UPDATE sessions SET state = 'stopped', last_event_at = ?, background = ''
		WHERE id = ? AND `+liveState+` AND tmux_target = '' AND launch_seq = ?`,
		toMS(normTime(at)), u.ID, u.Seq)
}

// ClaimStopped atomically moves a stopped session to idle (last_event_at =
// at, now if zero), clears its tmux_target and bumps its launch sequence,
// reporting whether this caller won the claim. Only the winner may launch a
// window for the session. The target is cleared because the old window is
// gone and a live row with an empty target is one Recover leaves alone while
// its window is launched; the launcher records the new window with
// SetSessionLaunch. It is ClaimFrom(ctx, id, StateStopped, at).
func (s *Store) ClaimStopped(ctx context.Context, id int64, at time.Time) (bool, error) {
	return s.ClaimFrom(ctx, id, model.StateStopped, at)
}

// ClaimFrom is the resume claim for a session the caller saw in state from,
// which must be stopped or ended (a past session): like ClaimStopped, it
// atomically moves the session to idle, clears its tmux_target and bumps its
// launch sequence, but only if the session is still in state from (the
// caller checks it has a Claude session id; only a hook clears one, of a
// session that is over: SetClaudeSession, MoveClaudeSessionID). It reports whether this caller won; only the
// winner may launch `claude --resume` for it.
func (s *Store) ClaimFrom(ctx context.Context, id int64, from model.SessionState, at time.Time) (bool, error) {
	if from != model.StateStopped && from != model.StateEnded {
		return false, fmt.Errorf("store: cannot claim a session for resume from state %q", from)
	}
	return s.changed(ctx, `UPDATE sessions SET state = 'idle', tmux_target = '', launch_seq = launch_seq + 1,
		last_event_at = ?, background = '' WHERE id = ? AND state = ?`, toMS(normTime(at)), id, string(from))
}

// SetSessionLaunch records the tmux window and name of a launched session and
// bumps its launch sequence, leaving every other column (state,
// claude_session_id, ...) untouched.
func (s *Store) SetSessionLaunch(ctx context.Context, id int64, tmuxTarget, name string) error {
	return s.execOne(ctx, "session", id, `UPDATE sessions SET tmux_target = ?, name = ?,
		launch_seq = launch_seq + 1 WHERE id = ?`, tmuxTarget, name, id)
}

// AdoptLaunch records, for a session the caller has just claimed for a
// resume (ClaimFrom), the tmux window and name of the Claude still running
// from its last launch, which it adopts rather than launching one: the
// claim's bump of the launch sequence is undone, back to that launch's
// record, so that Claude's $ATL_LAUNCH stays current (see EndLive).
//
// The session must still have the empty tmux_target the claim left (nothing
// records a window between the claim and its launch or adoption), so the
// claim's bump is undone at most once: a second call (or one for a session
// with a window recorded) changes nothing and is an error.
func (s *Store) AdoptLaunch(ctx context.Context, id int64, tmuxTarget, name string) error {
	ok, err := s.changed(ctx, `UPDATE sessions SET tmux_target = ?, name = ?,
		launch_seq = launch_seq - 1 WHERE id = ? AND tmux_target = ''`, tmuxTarget, name, id)
	if err == nil && !ok {
		err = fmt.Errorf("session %d: not found or not freshly claimed", id)
	}
	return err
}

// changed runs a conditional UPDATE and reports whether it changed a row.
func (s *Store) changed(ctx context.Context, query string, args ...any) (bool, error) {
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// SetClaudeSession records the Claude session id reported by a SessionStart
// hook and sets state to idle and last_event_at (now if at is zero), leaving
// every other column untouched. It works from any state (resume of a stopped
// or ended session). Another session of the task that is over (stopped or
// ended) loses that id, in the same transaction: the conversation was
// resumed in this one (/resume), and must not be offered for a second
// resume. A live one keeps it.
func (s *Store) SetClaudeSession(ctx context.Context, id int64, claudeSessionID string, at time.Time) error {
	return s.takeClaudeID(ctx, id, claudeSessionID, `UPDATE sessions SET claude_session_id = ?, state = 'idle',
		last_event_at = ?, background = '' WHERE id = ?`, claudeSessionID, toMS(normTime(at)), id)
}

// SetClaudeSessionID records a new Claude session id (e.g. after
// auto-compaction) and sets last_event_at (now if at is zero), leaving state
// and every other column untouched. Other sessions lose the id as with
// SetClaudeSession.
func (s *Store) SetClaudeSessionID(ctx context.Context, id int64, claudeSessionID string, at time.Time) error {
	return s.takeClaudeID(ctx, id, claudeSessionID, `UPDATE sessions SET claude_session_id = ?, last_event_at = ? WHERE id = ?`,
		claudeSessionID, toMS(normTime(at)), id)
}

// takeClaudeID runs update, which gives session id the Claude session id
// cid, after clearing cid from the other sessions of its task that are
// over, in one transaction.
func (s *Store) takeClaudeID(ctx context.Context, id int64, cid, update string, args ...any) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET claude_session_id = ''
		WHERE claude_session_id = ? AND claude_session_id != '' AND id != ?
		AND task_id = (SELECT task_id FROM sessions WHERE id = ?) AND `+overState, cid, id, id); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, update, args...)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return fmt.Errorf("session %d: %w", id, ErrNotFound)
	}
	return tx.Commit()
}

// MoveClaudeSessionID moves the Claude session id (an Antigravity
// conversation id) cid from session from, which must still have it and be
// over (stopped or ended: no longer running it), to session to
// (last_event_at = at, now if zero; its state and every other column
// untouched), in one transaction: two rows never share an id. It reports
// whether it moved it; it does not when from no longer has cid or is live
// again (a resume claimed it meanwhile).
func (s *Store) MoveClaudeSessionID(ctx context.Context, from, to int64, cid string, at time.Time) (bool, error) {
	if cid == "" || from == to {
		return false, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE sessions SET claude_session_id = ''
		WHERE id = ? AND claude_session_id = ? AND `+overState, from, cid)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	res, err = tx.ExecContext(ctx, `UPDATE sessions SET claude_session_id = ?, last_event_at = ? WHERE id = ?`,
		cid, toMS(normTime(at)), to)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		if err == nil {
			err = fmt.Errorf("session %d: %w", to, ErrNotFound)
		}
		return false, err
	}
	return true, tx.Commit()
}

// endHookAgyQuery is EndHookAgySessions's statement (one argument: at).
var endHookAgyQuery = `UPDATE sessions SET state = 'ended', last_event_at = ?, background = ''
	WHERE harness = 'antigravity' AND ` + liveState + `
	AND tmux_target = '' AND name = '' AND launch_seq = 0`

// EndHookAgySessions ends (last_event_at = at, now if zero) the live
// Antigravity sessions no atl window ever ran: rows an earlier atl's agy
// hooks made (for a subagent's conversation, or a nested agy's) and that
// nothing ends (agy has no SessionEnd). atl names every row it launches
// (CreateNamedSession), and a resume names it too, so such a row has no
// name, no window and launch sequence 0. Hooks make no such row any more.
// It returns how many it ended.
func (s *Store) EndHookAgySessions(ctx context.Context, at time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, endHookAgyQuery, toMS(normTime(at)))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// hookMadeClaude is the condition on sessions for a Claude Code row the
// hooks made, for a Claude atl did not launch (a nested `claude -p`, one
// started by hand in the task dir): atl names every row it launches
// (CreateNamedSession) and a resume names it too, so such a row has no
// name, no window and launch sequence 0.
const hookMadeClaude = `harness = 'claude' AND tmux_target = '' AND name = '' AND launch_seq = 0`

// hookClaudeRow is the condition on sessions for a live row the hooks made
// (hookMadeClaude).
var hookClaudeRow = liveState + ` AND ` + hookMadeClaude

// endStaleHookQuery is EndStaleHookSessions's statement (two arguments: at,
// before).
var endStaleHookQuery = `UPDATE sessions SET state = 'ended', last_event_at = ?, background = ''
	WHERE ` + hookClaudeRow + ` AND (last_event_at < ? OR claude_session_id = '')`

// EndStaleHookSessions ends (last_event_at = at, now if zero) the live
// Claude Code rows the hooks made (see hookClaudeRow) that had no event
// since before, or that have no Claude session id (no later event can find
// them): no window tells whether their Claude still runs, and one killed
// without a SessionEnd would leave them live for good. A Claude that still
// runs sets its row live again at its next prompt. It returns how many it
// ended.
func (s *Store) EndStaleHookSessions(ctx context.Context, before, at time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, endStaleHookQuery, toMS(normTime(at)), toMS(before))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// EndExtraHookSessions ends (last_event_at = at, now if zero) the live
// Claude Code rows the hooks made (see hookClaudeRow) in task taskID but
// the keep most recent (by last event, then id), and returns how many it
// ended. It bounds how many such rows a sandboxed task can keep live.
func (s *Store) EndExtraHookSessions(ctx context.Context, taskID int64, keep int, at time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE sessions SET state = 'ended', last_event_at = ?, background = ''
		WHERE id IN (SELECT id FROM sessions WHERE task_id = ? AND `+hookClaudeRow+`
			ORDER BY last_event_at DESC, id DESC LIMIT -1 OFFSET ?)`,
		toMS(normTime(at)), taskID, max(keep, 0))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// EndLive sets a live session (running, waiting, idle) ended (last_event_at
// = at, now if zero), reporting whether it did. A session atl itself
// stopped or ended is left as it is: a SessionEnd from its Claude being
// killed then must not make it unresumable. launch, if not negative, is
// the LaunchSeq the ending Claude was started at: a session launched again
// since (claimed for a resume, which bumps it past launch+1) is left as it
// is too, as that is its old Claude ending late. The same guard as
// SetLiveState's (liveAtLaunch).
func (s *Store) EndLive(ctx context.Context, id, launch int64, at time.Time) (bool, error) {
	return s.changed(ctx, `UPDATE sessions SET state = 'ended', last_event_at = ?, background = ''
		WHERE id = ? AND `+liveAtLaunch, toMS(normTime(at)), id, launch, launch)
}

// SetStateIf moves a session from state from to state to (last_event_at =
// at, now if zero) only if it is currently in from, reporting whether the
// row changed. An unknown id is not an error.
func (s *Store) SetStateIf(ctx context.Context, id int64, from, to model.SessionState, at time.Time) (bool, error) {
	if !from.Valid() || !to.Valid() {
		return false, fmt.Errorf("store: invalid session state transition %q -> %q", from, to)
	}
	return s.changed(ctx, `UPDATE sessions SET state = ?, last_event_at = ?, background = '' WHERE id = ? AND state = ?`,
		string(to), toMS(normTime(at)), id, string(from))
}

// TouchSession sets a session's last_event_at (now if at is zero) only.
func (s *Store) TouchSession(ctx context.Context, id int64, at time.Time) error {
	return s.execOne(ctx, "session", id, `UPDATE sessions SET last_event_at = ? WHERE id = ?`,
		toMS(normTime(at)), id)
}

// OpenPrompt records that agent ("" for the main agent, else a subagent's
// id) of session id has a permission prompt open, and sets the session
// waiting (last_event_at = at, now if zero), reporting whether it did. The
// prompt is recorded first, so a ClosePrompt of another agent running at
// the same time cannot set the session running in between. A session that
// is not live or not at launch (see SetLiveState) is left as it is and
// gets no prompt. An unknown id is not an error.
func (s *Store) OpenPrompt(ctx context.Context, id, launch int64, agent string, at time.Time) (bool, error) {
	if _, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO session_prompts (session_id, agent_id)
		SELECT ?, ? WHERE EXISTS (SELECT 1 FROM sessions WHERE id = ? AND `+hookStateChange+`)`,
		id, agent, id, launch, launch); err != nil {
		return false, err
	}
	return s.SetLiveState(ctx, id, launch, model.StateWaiting, "", at)
}

// ClosePrompt records that agent of session id ran a tool, so its
// permission prompt, if it had one open, is answered; then, if no agent
// of the session still has one open, it moves the session from waiting
// to running (last_event_at = at, now if zero), reporting whether it did.
// A waiting session without any prompt recorded (set waiting by a
// Notification alone) is moved too. A session no longer at launch (see
// atLaunch) is left as it is, its prompts too: the tool ran in its old
// Claude. An unknown id is not an error.
func (s *Store) ClosePrompt(ctx context.Context, id, launch int64, agent string, at time.Time) (bool, error) {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM session_prompts WHERE session_id = ? AND agent_id = ?
		AND EXISTS (SELECT 1 FROM sessions WHERE id = ? AND `+atLaunch+`)`,
		id, agent, id, launch, launch); err != nil {
		return false, err
	}
	return s.changed(ctx, `UPDATE sessions SET state = 'running', last_event_at = ?, background = ''
		WHERE id = ? AND state = 'waiting' AND `+atLaunch+`
		AND NOT EXISTS (SELECT 1 FROM session_prompts WHERE session_id = ?)`,
		toMS(normTime(at)), id, launch, launch, id)
}

// ClearPrompts forgets every permission prompt recorded open in session id
// (see OpenPrompt): its turn ended or a new one started; unless it is no
// longer at launch (see atLaunch), as then that happened in its old Claude.
func (s *Store) ClearPrompts(ctx context.Context, id, launch int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM session_prompts WHERE session_id = ?
		AND EXISTS (SELECT 1 FROM sessions WHERE id = ? AND `+atLaunch+`)`, id, id, launch, launch)
	return err
}

// SetTranscriptPath records the Claude Code transcript file of a session
// (reported by every SessionStart hook), leaving every other column
// untouched.
func (s *Store) SetTranscriptPath(ctx context.Context, id int64, path string) error {
	return s.execOne(ctx, "session", id, `UPDATE sessions SET transcript_path = ? WHERE id = ?`, path, id)
}

// SetTranscriptPathIfEmpty records a session's transcript file only if none
// is recorded yet (hooks other than SessionStart fill a gap but never
// overwrite). An unknown id is not an error.
func (s *Store) SetTranscriptPathIfEmpty(ctx context.Context, id int64, path string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET transcript_path = ?
		WHERE id = ? AND transcript_path = ''`, path, id)
	return err
}

// AddSessionTranscript records path as one of session id's transcript files
// (session_transcripts) without changing transcript_path: a path a hook
// reports that is not the latest. Nothing past maxSessionTranscripts, and
// an unknown id is not an error. Its first_seen is the row's last_event_at,
// as the v8 triggers'. An Antigravity row records there the conversation
// ids it had before its current one (no paths: its transcripts are found
// by id in the agy config dir).
func (s *Store) AddSessionTranscript(ctx context.Context, id int64, path string) error {
	if path == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO session_transcripts (session_id, path, first_seen)
		SELECT id, ?, last_event_at FROM sessions WHERE id = ?
		AND (SELECT count(*) FROM session_transcripts WHERE session_id = ?) < ?`,
		path, id, id, maxSessionTranscripts)
	return err
}

// ListSessionTranscripts returns, by session id, every transcript file the
// sessions sessionIDs have had, oldest first (transcript_path among them).
func (s *Store) ListSessionTranscripts(ctx context.Context, sessionIDs []int64) (map[int64][]string, error) {
	ids, err := json.Marshal(sessionIDs)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT session_id, path FROM session_transcripts
		WHERE session_id IN (SELECT value FROM json_each(?)) ORDER BY first_seen, path`, string(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64][]string{}
	for rows.Next() {
		var id int64
		var path string
		if err := rows.Scan(&id, &path); err != nil {
			return nil, err
		}
		out[id] = append(out[id], path)
	}
	return out, rows.Err()
}
