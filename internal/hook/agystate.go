package hook

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/store"
)

// agyTransition is transition for an Antigravity event. agy runs its hooks
// per conversation, and more than one conversation reports through the
// same hooks: the window's agy moving to another one (/clear, a
// conversation resumed inside agy), its subagents (invoke_subagent: their
// own conversation, from the same agy process, during the parent's turn
// or right after its Stop) and any agy that a tool of it runs (a nested
// one, with the window's ATL_SESSION inherited). So:
//
//   - an agy event never creates a row (a nested agy's or a subagent's
//     would never end: agy has no SessionEnd), and only ever touches the
//     window's own row (ATL_SESSION, which must be an antigravity row: an
//     agy run from a Claude session's shell leaves it alone); without one
//     the event changes nothing (a SessionStart still gets the task's
//     context);
//   - an event of a nested agy (Input.nested, see agyNested) changes
//     nothing;
//   - an event with the row's conversation id, or none (atl's SessionEnd),
//     applies to the row; so does any event while the row has no id yet,
//     recording its id (a resumed conversation reports no SessionStart);
//   - an event with another id is a subagent's when it has no user input
//     (lastUserInput "": the agent drives that conversation): it changes
//     nothing. agy 1.5.21 ends the parent's turn (Stop, fullyIdle false)
//     before the subagent's first PreInvocation, so the row's state cannot
//     tell; without the field (another agy version), it is a subagent's
//     while the row is mid-turn or its last Stop said work goes on in the
//     background. Otherwise it is the window's agy in another conversation
//     of the user's (/clear, /resume, even one the turn was interrupted
//     for): the row takes its id (agyTakeID) and the event applies.
//
// PreInvocation sets the row running, Stop idle, atl's SessionEnd ends it;
// SessionStart only records the id.
func (d db) agyTransition(ctx context.Context, event string, in Input, env func(string) string, now time.Time) (int64, error) {
	if !claudeIDOK(in.SessionID) {
		logError(d.p, io.Discard, event, in.SessionID,
			fmt.Errorf("conversation id ignored: it has a control character, starts with \"-\" or is over %d bytes", maxID))
		in.SessionID = ""
	}
	sess, err := d.envSession(ctx, env)
	if err != nil {
		return 0, err
	}
	if sess == nil || sess.Harness != string(harness.Antigravity) || in.nested {
		if event != EventSessionStart {
			return 0, nil
		}
		if sess != nil {
			return sess.TaskID, nil
		}
		task, err := d.findTask(ctx, in, env)
		if err != nil || task == nil {
			return 0, err
		}
		return task.ID, nil
	}
	if in.SessionID != "" && in.SessionID != sess.ClaudeSessionID {
		if sess.ClaudeSessionID != "" && agySubagent(sess, in) {
			return sess.TaskID, nil
		}
		if err := d.agyTakeID(ctx, event, sess, in.SessionID, now); err != nil {
			logError(d.p, io.Discard, event, in.SessionID, err)
		}
	}
	in.SessionID = "" // recorded (or refused) above: only the state is left
	if err := transitionState(ctx, event, in, sess.ID, envLaunch(env, sess.ID), d.st, now); err != nil {
		return sess.TaskID, err
	}
	if event == EventSessionEnd && d.ended != nil {
		d.ended(sess.ID)
	}
	return sess.TaskID, nil
}

// agySubagent reports whether an event of the window's agy with another
// conversation id than its row sess's is a subagent's (see agyTransition).
func agySubagent(sess *model.Session, in Input) bool {
	if in.hasPrompt {
		return in.noPrompt
	}
	return midTurn(sess.State) || sess.Background != ""
}

// agyTakeID records cid as the conversation id of the window's row sess
// (none yet, or another: /clear, /resume inside agy), leaving its state
// alone. Two rows never share an id (each would resume it), so:
//
//   - an id another task's row has is refused (a sandboxed task cannot put
//     another task's id on a row of its own; sandbox off, two tasks' rows
//     would resume the same conversation);
//   - an id another row of the task has (an earlier session's conversation
//     resumed inside agy) is taken from that row if it is over (stopped or
//     ended: it is not resumed again as well), and refused while that row
//     is live (it runs the conversation too).
//
// The id the row leaves is kept in its session_transcripts (agyKeepID),
// so atl learn still reads that conversation (an id taken from another
// row is read through the row that has it now). A refusal leaves the row its id and is returned as an
// error (for the hook log), logged for a PreInvocation and a SessionStart
// only (once a turn).
func (d db) agyTakeID(ctx context.Context, event string, sess *model.Session, cid string, now time.Time) error {
	quiet := event != EventSessionStart && event != EventUserPromptSubmit
	refuse := func(err error) error {
		if quiet {
			return nil
		}
		return err
	}
	taken, err := d.st.ClaudeIDInOtherTask(ctx, cid, sess.TaskID)
	if err != nil {
		return err
	}
	if taken {
		return refuse(fmt.Errorf("conversation id %q belongs to another task's session: session %d keeps its own (%q)",
			cid, sess.ID, sess.ClaudeSessionID))
	}
	other, err := d.st.GetSessionByClaudeIDInTask(ctx, cid, sess.TaskID)
	if errors.Is(err, store.ErrNotFound) {
		if err := d.st.SetClaudeSessionID(ctx, sess.ID, cid, now); err != nil {
			return err
		}
		return d.agyKeepID(ctx, sess.ID, sess.ClaudeSessionID)
	}
	if err != nil {
		return err
	}
	if !other.State.Live() {
		moved, err := d.st.MoveClaudeSessionID(ctx, other.ID, sess.ID, cid, now)
		if err != nil {
			return err
		}
		if moved {
			return d.agyKeepID(ctx, sess.ID, sess.ClaudeSessionID)
		}
	}
	return refuse(fmt.Errorf("conversation id is live session %d's: session %d keeps its own (%q)",
		other.ID, sess.ID, sess.ClaudeSessionID))
}

// agyKeepID records cid, a conversation id session id had (none if ""),
// among its transcripts (session_transcripts): for an Antigravity row
// the table holds conversation ids, not paths (atl learn finds each
// one's transcript in the agy config dir).
func (d db) agyKeepID(ctx context.Context, id int64, cid string) error {
	if cid == "" {
		return nil
	}
	return d.st.AddSessionTranscript(ctx, id, cid)
}
