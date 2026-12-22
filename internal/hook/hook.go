// Package hook implements `atl hook <event>`: the Claude Code hook handler
// that tracks session state in the database and enforces read-only repos.
//
// The hook never writes to stdout, with exactly two exceptions: a
// SessionStart inside a task prints one JSON object
// {"hookSpecificOutput":{"hookEventName":"SessionStart","additionalContext":...}}
// carrying fresh task context (see context.go), and the assistant's
// AssistantStart (its SessionStart) prints one carrying the "User
// preferences" section, if any (see assistant.go). Errors go to hook.log.
// `atl hook --harness antigravity <event>` is the same handler for
// Antigravity's hooks, in its formats: its PreToolUse always prints one
// decision, its SessionStart the context as injectSteps (see agy.go).
//
// This path must stay fast (<50ms): no cobra, one DB open, no tmux calls.
// In a sandboxed task's container it opens nothing: the input goes to the
// task's gate, which handles it with an open database, limited to that task
// (see gate.go).
package hook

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
	"runtime/debug"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/andreujuanc/atelier/internal/config"
	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/store"
	"github.com/andreujuanc/atelier/internal/textutil"
	"github.com/andreujuanc/atelier/internal/workspace"
)

// Input is the JSON Claude Code passes to a hook on stdin (fields used by atelier).
type Input struct {
	SessionID        string          `json:"session_id"`
	Cwd              string          `json:"cwd"`
	HookEventName    string          `json:"hook_event_name"`
	Source           string          `json:"source"`            // SessionStart
	Message          string          `json:"message"`           // Notification
	NotificationType string          `json:"notification_type"` // Notification: permission_prompt | idle_prompt | ...
	ToolName         string          `json:"tool_name"`
	ToolInput        json.RawMessage `json:"tool_input"`      // file_path / notebook_path
	TranscriptPath   string          `json:"transcript_path"` // every event: the session's transcript JSONL
	AgentID          string          `json:"agent_id"`        // tool events: the subagent making the call ("" for the main agent)
	// BackgroundTasks (Stop) is the background work Claude still has in
	// flight as it goes idle (absent from older Claude Code versions).
	BackgroundTasks []BackgroundTask `json:"background_tasks"`

	// landings are where the tool targets land as the task container
	// resolves them (PreToolUse through a sandboxed task's gate): the ro
	// guard checks them besides its own resolution.
	landings []candidate

	// agy marks the input of an Antigravity hook (see agy.go); paths are
	// its tool call's target paths (toolCall.args.Path and the like, see
	// agyTargets), which the ro guard checks besides tool_input's, and
	// badPaths why some path argument cannot be checked (the guard then
	// refuses a tool that may write).
	agy      bool
	paths    []string
	badPaths []string
	// nested (Antigravity) marks an event from an agy other than the one
	// the session's window runs (one a tool of it started: see agyNested).
	// It changes no session row.
	nested bool
	// hasPrompt says an Antigravity event has a lastUserInput, and noPrompt
	// that it is "": so it is in a subagent's conversation, which the
	// agent and not the user drives (see agyTransition).
	hasPrompt, noPrompt bool
}

// maxHookSessions is how many live rows for Claudes atl did not launch a
// sandboxed task keeps: a SessionStart through its gate that makes another
// ends the oldest (Store.EndExtraHookSessions).
const maxHookSessions = 16

// db is the database a hook works on, and how much of it it may touch.
type db struct {
	st *store.Store // nil: opened per event from p.DB
	p  config.Paths
	// scope is 0 for atl running next to the sessions: any task's rows. A
	// sandboxed task's gate sets it to the task's id: whatever the event or
	// its environment say, only that task and its sessions are read or
	// written (see TaskServer).
	scope int64
	// claudeDir is, with scope, the task's own Claude config dir: the only
	// place a transcript path from the task may point into (see
	// transcriptIn), since atl reads that file later where it runs.
	claudeDir string
	// ended, if set, is told each session a SessionEnd is for, whether it
	// set it ended or not (see TaskServer.OnSessionEnd).
	ended func(session int64)
	// roMounts are, with scope, the host paths the task has read-only
	// ($ATL_SANDBOX_MOUNTS): its session context names them.
	roMounts []string
}

// Hook event names handled by atelier.
const (
	EventSessionStart     = "SessionStart"
	EventUserPromptSubmit = "UserPromptSubmit"
	EventNotification     = "Notification"
	EventStop             = "Stop"
	EventSessionEnd       = "SessionEnd"
	EventPreToolUse       = "PreToolUse"
	EventPostToolUse      = "PostToolUse"
	// EventPermissionRequest comes as a permission prompt is about to be
	// shown (its hook prints nothing: any decision would answer the
	// prompt); EventPostToolUseFailure after a tool call that failed.
	EventPermissionRequest  = "PermissionRequest"
	EventPostToolUseFailure = "PostToolUseFailure"
	// EventStopFailure and EventInterrupt come in place of Stop when a
	// turn ends on an API error, or by the user (Esc, also at a permission
	// prompt). Neither has background_tasks.
	EventStopFailure = "StopFailure"
	EventInterrupt   = "Interrupt"
	// EventAssistantGuard is the atelier assistant's PreToolUse guard (see
	// assistant.go); it never opens the database.
	EventAssistantGuard = "AssistantGuard"
	// EventAssistantStart is the atelier assistant's SessionStart (see
	// assistant.go): it opens the database as the other hooks do
	// (openStore: never creates it, but may migrate it) and reads only
	// the injection snapshot; it writes no session state.
	EventAssistantStart = "AssistantStart"
)

func knownEvent(e string) bool {
	switch e {
	case EventSessionStart, EventUserPromptSubmit, EventNotification, EventStop,
		EventSessionEnd, EventPreToolUse, EventPostToolUse,
		EventPermissionRequest, EventPostToolUseFailure, EventStopFailure, EventInterrupt:
		return true
	}
	return false
}

// maxInput caps the hook JSON read from stdin. It is far above anything
// Claude Code sends (a Write of a very large file); a var so tests can
// lower it.
var maxInput = 64 << 20

const (
	hookTimeout = 10 * time.Second
	// dbBusyTimeout bounds how long a hook waits on a locked database, so a
	// stuck writer cannot stall Claude Code.
	dbBusyTimeout = 500 * time.Millisecond
)

// Main runs `atl hook <args...>`: args[0] is the event name, after an
// optional --harness flag (harnessArg); -w/--workspace flags anywhere
// before a "--" set $ATL_WORKSPACE for the run (workspaceArg). It reads the
// hook JSON from stdin and returns the process exit code: 2 only when the
// ro guard blocks a tool call, 0 otherwise. Errors are appended to
// Paths.HookLog(). The only stdout output is the SessionStart task context
// JSON (one object, only for a session resolved to a task).
//
// In a task container (sandbox.InEnv set) it opens nothing: the task's gate
// handles the event (see viaGate and TaskServer).
func Main(args []string) int {
	return run(args, os.Stdin, os.Stdout, os.Stderr, os.Getenv)
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer, env func(string) string) int {
	wsName, args, wsErr := workspaceArg(args)
	if wsErr == nil {
		defer setWorkspace(wsName)()
	}
	h, args, err := harnessArg(args)
	if err == nil && wsErr != nil {
		err = wsErr
	}
	if err != nil {
		// A bad --harness (no harness to answer in the format of) or a -w
		// without its value: log, and print nothing, but for a PreToolUse
		// of Antigravity or of no known harness: only Antigravity's hooks
		// name a harness, and agy blocks the tool call of a PreToolUse
		// that prints no decision, so it gets agy's allow. Never exit 2,
		// which blocks Claude Code's tool call.
		var p config.Paths
		if env(sandbox.InEnv) == "" {
			var ws *workspace.Applied
			p, ws, _ = workspace.HookPaths()
			defer ws.Undo()
		}
		logError(p, stderr, firstArg(args), "", err)
		if h != harness.Claude && firstArg(args) == EventPreToolUse {
			writeAgyDecision(stdout, false, "")
		}
		return 0
	}
	if h == harness.Antigravity {
		return runAgy(args, stdin, stdout, stderr, env)
	}
	return runEvent(h, args, stdin, stdout, stderr, env)
}

func firstArg(args []string) string {
	if len(args) > 0 {
		return args[0]
	}
	return ""
}

// harnessArg takes a leading "--harness <name>" (or "--harness=<name>")
// off args: the agent harness whose hook this is (docs/harness.md); Claude
// Code without one.
func harnessArg(args []string) (harness.Name, []string, error) {
	var name string
	switch {
	case len(args) > 0 && args[0] == "--harness":
		if len(args) < 2 {
			return "", nil, errors.New("--harness needs a value (usage: atl hook [--harness <name>] <event>)")
		}
		name, args = args[1], args[2:]
	case len(args) > 0 && strings.HasPrefix(args[0], "--harness="):
		name, args = strings.TrimPrefix(args[0], "--harness="), args[1:]
	default:
		return harness.Claude, args, nil
	}
	h, err := harness.Get(name)
	if err != nil {
		return "", args, err
	}
	return h.Name(), args, nil
}

// runEvent is run for a hook of harness h, its flag taken off args.
func runEvent(h harness.Name, args []string, stdin io.Reader, stdout, stderr io.Writer, env func(string) string) (code int) {
	event := firstArg(args)
	if h == harness.Antigravity && agyPanic != nil {
		agyPanic()
	}
	// Not for PreToolUse (the guard checks every agy) nor for atl's own
	// SessionEnd (the window's wrapper runs it).
	nested := h == harness.Antigravity && event != EventPreToolUse && event != EventSessionEnd && agyNested(env)
	if env(sandbox.InEnv) != "" {
		return viaGate(h, event, nested, stdin, stdout, stderr, env)
	}
	var p config.Paths
	defer func() {
		if r := recover(); r != nil {
			logError(p, stderr, event, "", fmt.Errorf("panic: %v\n%s", r, debug.Stack()))
			code = 0
			if event == EventAssistantGuard {
				code = assistantRefuse(stderr, "", "internal error")
			}
		}
	}()

	p, ws, err := workspace.HookPaths()
	defer ws.Undo()
	if err != nil {
		logError(p, stderr, event, "", err)
		if event == EventAssistantGuard {
			return assistantRefuse(stderr, "", "cannot resolve atelier paths")
		}
		return 0
	}
	if event == EventAssistantGuard {
		return assistantGuardMain(p, stdin, stderr)
	}
	if event == EventAssistantStart {
		return assistantStartMain(p, stdin, stdout, stderr)
	}
	if event == "" {
		return db{p: p}.serve(event, nil, nil, nil, stdout, stderr, env)
	}
	data, err := io.ReadAll(io.LimitReader(stdin, int64(maxInput)+1))
	return db{p: p}.serveHarness(h, event, data, err, nil, nested, stdout, stderr, env)
}

// serveHarness is serve for a hook of harness h: Antigravity's go to
// serveAgy (nested: see Input.nested).
func (d db) serveHarness(h harness.Name, event string, data []byte, readErr error, landings []candidate, nested bool, stdout, stderr io.Writer, env func(string) string) int {
	if h == harness.Antigravity {
		return d.serveAgy(event, data, readErr, landings, nested, stdout, stderr, env)
	}
	return d.serve(event, data, readErr, landings, stdout, stderr, env)
}

// serve handles one hook event whose input is data; readErr says reading it
// failed after those bytes. landings come from a task container (see
// Input.landings). It returns the exit code.
func (d db) serve(event string, data []byte, readErr error, landings []candidate, stdout, stderr io.Writer, env func(string) string) int {
	if event == "" {
		logError(d.p, stderr, event, "", errors.New("missing event name (usage: atl hook <event>)"))
		return 0
	}
	if readErr != nil {
		logError(d.p, stderr, event, "", fmt.Errorf("read stdin: %w", readErr))
		if event == EventPreToolUse && len(data) > 0 {
			return d.guardPartial(stderr, env, event, data, false, landings)
		}
		return 0
	}
	if len(data) > maxInput {
		logError(d.p, stderr, event, "", fmt.Errorf("hook input exceeds %d bytes", maxInput))
		if event == EventPreToolUse {
			return d.guardPartial(stderr, env, event, data, true, landings)
		}
		return 0
	}
	var in Input
	if err := json.Unmarshal(data, &in); err != nil {
		logError(d.p, stderr, event, "", fmt.Errorf("decode hook input: %w", err))
		if event == EventPreToolUse {
			return d.guardPartial(stderr, env, event, data, false, landings)
		}
		if !typeErrorOnly(err, data) {
			return 0
		}
		// The rest of the input decoded: a field of an unexpected type
		// (left empty) must not cost the session its state change.
	}
	if !knownEvent(event) {
		return 0
	}
	in.landings = landings
	return d.handleMain(stdout, stderr, env, event, in)
}

// typeErrorOnly reports whether err, from json.Unmarshal of data into an
// Input, only says that some field had an unexpected type (json.Unmarshal
// then decodes the others), data is a JSON object, and its session_id, if
// any, is a string: the session can still be told apart.
func typeErrorOnly(err error, data []byte) bool {
	var te *json.UnmarshalTypeError
	if !errors.As(err, &te) {
		return false
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(data, &obj) != nil || obj == nil {
		return false
	}
	var sid string
	raw, ok := obj["session_id"]
	return !ok || json.Unmarshal(raw, &sid) == nil
}

// handleMain opens the store (unless d has one) and runs d.handle, mapping its
// result to the process exit code. For a SessionStart resolved to a task it
// then writes the task context JSON to stdout (stdout is nil for callers
// that must never print it). Without a database there is no task: it does
// nothing (a PreToolUse is allowed, and logged).
func (d db) handleMain(stdout, stderr io.Writer, env func(string) string, event string, in Input) int {
	if d.st == nil {
		st, err := openStore(d.p)
		if errors.Is(err, errNoDB) {
			if event == EventPreToolUse {
				logError(d.p, stderr, event, in.SessionID, fmt.Errorf("ro guard: %w; allowing", err))
			}
			return 0
		}
		if err != nil {
			logError(d.p, stderr, event, in.SessionID, err)
			return 0
		}
		defer st.Close()
		d.st = st
	}
	ctx, cancel := context.WithTimeout(context.Background(), hookTimeout)
	defer cancel()

	now := time.Now()
	exit, msg, taskID, err := d.handle(ctx, event, in, env, now)
	if err != nil {
		logError(d.p, stderr, event, in.SessionID, err)
	}
	if event == EventSessionStart && taskID != 0 && stdout != nil {
		sandboxed := d.scope != 0 || env(sandbox.InEnv) != ""
		write := writeStartOutput
		if in.agy {
			write = writeAgyStartOutput
		}
		if err := writeSessionContext(ctx, stdout, write, d.st, d.p, taskID, env(envContextVar), sandboxed, d.roMounts, now); err != nil {
			logError(d.p, stderr, event, in.SessionID, fmt.Errorf("session context: %w", err))
		}
	}
	if exit == 2 {
		fmt.Fprintln(stderr, msg)
		return 2
	}
	return 0
}

// errNoDB is openStore's error when there is no database.
var errNoDB = errors.New("no atelier database")

// openStore opens the database at p.DB for a hook, which never creates
// one: an error wrapping errNoDB when there is none. Hooks run in every
// session of a task directory, also one whose Claude was started outside
// any workspace (no $ATL_WORKSPACE, see workspace.HookPaths): they must
// not leave a stray, migrated database in the XDG data dir.
func openStore(p config.Paths) (*store.Store, error) {
	if _, err := os.Stat(p.DB); errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w at %s (is $%s set?)", errNoDB, p.DB, workspace.Var)
	}
	return store.OpenWithTimeout(p.DB, dbBusyTimeout)
}

// guardPartial runs the ro guard on PreToolUse input that could not be
// read or decoded in full (truncated, oversized or malformed), using
// whatever fields a streaming decode recovers from its prefix. If a target
// path is recovered the guard decides, but an oversized input it allows is
// still refused (exit 2: the guard cannot see the whole call). Without a
// target an oversized input is refused (exit 2: the guard cannot see where
// the write goes) and any other undecodable input fails open.
func (d db) guardPartial(stderr io.Writer, env func(string) string, event string, data []byte, oversized bool, landings []candidate) int {
	return d.guardPartialWith(partialInput, stderr, env, event, data, oversized, landings)
}

// guardPartialWith is guardPartial with partial recovering the input's
// fields (partialInput; partialAgyInput for Antigravity's).
func (d db) guardPartialWith(partial func([]byte) (Input, bool), stderr io.Writer, env func(string) string, event string, data []byte, oversized bool, landings []candidate) int {
	in, ok := partial(data)
	if ok {
		in.landings = landings
		code := d.handleMain(nil, stderr, env, event, in)
		if code == 2 || !oversized {
			return code
		}
	} else if !oversized {
		return 0
	}
	return refuseOversized(stderr, in.ToolName)
}

// refuseOversized prints the refusal of a PreToolUse whose input is too
// large for the ro guard and returns exit code 2.
func refuseOversized(stderr io.Writer, tool string) int {
	fmt.Fprintf(stderr, "atelier: hook input exceeds %d bytes; refusing the %s tool call because the read-only repo guard cannot inspect it\n",
		maxInput, textutil.OrDash(tool))
	return 2
}

// partialInput recovers session_id, cwd, tool_name and tool_input's
// file_path/notebook_path from a possibly truncated or malformed hook JSON
// object by decoding it token by token and stopping at the first syntax
// error (a value of the wrong type is ignored, as json.Unmarshal does).
// Other values (e.g. a huge "content" string) are skipped without being
// kept. As with json.Unmarshal, a duplicate key's last value wins (as far
// as the input could be read). ok reports whether a target path was found.
func partialInput(data []byte) (in Input, ok bool) {
	dec := json.NewDecoder(bytes.NewReader(data))
	str := func(dst *string) error {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return err
		}
		_ = json.Unmarshal(raw, dst) // not a string: left as it was
		return nil
	}
	var targets map[string]string
	_ = walkObject(dec, func(key string) error {
		switch key {
		case "session_id":
			return str(&in.SessionID)
		case "cwd":
			return str(&in.Cwd)
		case "tool_name":
			return str(&in.ToolName)
		case "hook_event_name":
			return str(&in.HookEventName)
		case "tool_input":
			targets = map[string]string{} // a later tool_input replaces an earlier one
			err := walkObject(dec, func(key string) error {
				if key != "file_path" && key != "notebook_path" {
					return skipValue(dec)
				}
				var raw json.RawMessage
				if err := dec.Decode(&raw); err != nil {
					return err
				}
				delete(targets, key)
				var v string
				if json.Unmarshal(raw, &v) == nil && v != "" {
					targets[key] = v
				}
				return nil
			})
			if errors.Is(err, errNotObject) {
				return nil // a value of the wrong type: no targets, as json.Unmarshal leaves it
			}
			return err
		}
		return skipValue(dec)
	})
	if len(targets) == 0 {
		return in, false
	}
	in.ToolInput, _ = json.Marshal(targets)
	return in, true
}

// errNotObject is walkObject's error for a value that is not an object,
// which it has consumed.
var errNotObject = errors.New("not a JSON object")

// walkObject reads a JSON object from dec, calling field for each key with
// the decoder positioned at its value (field must consume the value). Any
// other value is consumed and errNotObject returned.
func walkObject(dec *json.Decoder, field func(key string) error) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		if err := skipRest(dec, tok); err != nil {
			return err
		}
		return errNotObject
	}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		key, ok := tok.(string)
		if !ok {
			return errors.New("object key is not a string")
		}
		if err := field(key); err != nil {
			return err
		}
	}
	_, err = dec.Token()
	return err
}

// skipValue consumes one JSON value from dec.
func skipValue(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	return skipRest(dec, tok)
}

// skipRest consumes the rest of the JSON value whose first token, tok, was
// read from dec.
func skipRest(dec *json.Decoder, tok json.Token) error {
	depth := 0
	for {
		if d, ok := tok.(json.Delim); ok {
			switch d {
			case '{', '[':
				depth++
			default:
				depth--
			}
		}
		if depth == 0 {
			return nil
		}
		var err error
		if tok, err = dec.Token(); err != nil {
			return err
		}
	}
}

// logError appends one line to the hook log. If the log cannot be written
// the error goes to stderr instead (never stdout).
func logError(p config.Paths, stderr io.Writer, event, sid string, err error) {
	line := fmt.Sprintf("%s event=%s session_id=%s error=%s\n", time.Now().Format(time.RFC3339),
		logField(textutil.OrDash(event)), logField(textutil.OrDash(sid)), logField(err.Error()))
	if p.StateDir != "" {
		if mkErr := p.EnsureStateDir(); mkErr == nil {
			f, ferr := os.OpenFile(p.HookLog(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
			if ferr == nil {
				_, werr := f.WriteString(line)
				if cerr := f.Close(); werr == nil && cerr == nil {
					return
				}
			}
		}
	}
	fmt.Fprint(stderr, "atl hook: "+line)
}

// logField escapes s for one field of a hook log line. The event name,
// session id and error text can carry the hook input (in a sandboxed task,
// from the task: a tool name, a path), so none may add lines or put
// terminal controls in a log a person reads with cat or tail: newline,
// carriage return and tab become \n, \r and \t; any other control
// character (C0, DEL, C1) \xNN; the bidi controls and the line and
// paragraph separators \uNNNN. Nor may one be huge: s is cut to
// maxLogField bytes.
func logField(s string) string {
	if len(s) > maxLogField {
		s = s[:maxLogField] + "…"
	}
	var b strings.Builder
	for _, r := range s { // invalid UTF-8 reads as U+FFFD
		switch {
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case unicode.IsControl(r): // only C0, DEL and C1: all below 0x100
			fmt.Fprintf(&b, `\x%02x`, r)
		case unicode.Is(unicode.Bidi_Control, r), r == '\u2028', r == '\u2029':
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Limits of what the hooks keep of the ids and paths in their input: a
// sandboxed task's container sends it, so it must not grow the database or
// the hook log without bound. Real ids are UUIDs, or shorter.
const (
	maxID         = 256
	maxTranscript = 4096     // PATH_MAX
	maxLogField   = 8 * 1024 // a panic's stack fits
)

// Handle is the testable core of `atl hook`. It returns the exit code (2
// only for an ro-guard block), the stderr message for exit 2, and an error
// to log (which never changes the exit code from 0).
func Handle(ctx context.Context, event string, in Input, env func(string) string, st *store.Store,
	p config.Paths, now time.Time) (exit int, msg string, err error) {
	exit, msg, _, err = db{st: st, p: p}.handle(ctx, event, in, env, now)
	return exit, msg, err
}

// handle is Handle that also returns the id of the task the event's
// session was resolved to (0 if none, or for events that do not resolve a
// session).
func (d db) handle(ctx context.Context, event string, in Input, env func(string) string, now time.Time) (exit int, msg string, taskID int64, err error) {
	switch event {
	case EventPreToolUse:
		exit, msg, err = d.guard(ctx, in, env)
		return exit, msg, 0, err
	case EventSessionStart, EventUserPromptSubmit, EventNotification, EventStop,
		EventSessionEnd, EventPostToolUse, EventPermissionRequest, EventPostToolUseFailure,
		EventStopFailure, EventInterrupt:
		taskID, err = d.transition(ctx, event, in, env, now)
		return 0, "", taskID, err
	default:
		return 0, "", 0, nil
	}
}

// transition applies event to its session's row and returns the session's
// task id (0 if the event matched no session or task).
func (d db) transition(ctx context.Context, event string, in Input, env func(string) string, now time.Time) (int64, error) {
	if in.agy {
		return d.agyTransition(ctx, event, in, env, now)
	}
	st := d.st
	if !claudeIDOK(in.SessionID) {
		logError(d.p, io.Discard, event, in.SessionID,
			fmt.Errorf("claude session id ignored: it has a control character, starts with \"-\" or is over %d bytes", maxID))
		in.SessionID = ""
	}
	if len(in.AgentID) > maxID {
		in.AgentID = in.AgentID[:maxID] // not "", the main agent; the same for a prompt's opening and closing
	}
	if event == EventSessionStart && d.scope != 0 {
		// A Claude session id is how the hooks and the status line of every
		// task find a session row (GetSessionByClaudeID): a sandboxed task
		// must not put another task's id on a row of its own.
		taken, err := st.ClaudeIDInOtherTask(ctx, in.SessionID, d.scope)
		if err != nil {
			return 0, err
		}
		if taken {
			return 0, fmt.Errorf("claude session id %q belongs to another task's session; ignored", in.SessionID)
		}
	}
	if d.scope != 0 && in.TranscriptPath != "" {
		if err := transcriptIn(d.claudeDir, in.TranscriptPath); err != nil {
			logError(d.p, io.Discard, event, in.SessionID, fmt.Errorf("transcript path ignored: %w", err))
			in.TranscriptPath = ""
		}
	}
	sess, err := d.findSession(ctx, event, in, env)
	if err != nil {
		return 0, err
	}
	if sess == nil {
		if event != EventSessionStart || in.SessionID == "" {
			// Not a session atelier knows about; or one without an id,
			// whose row no later event could find (nor end).
			return 0, nil
		}
		task, err := d.findTask(ctx, in, env)
		if err != nil || task == nil {
			return 0, err
		}
		// A Claude atl did not launch: its row has no name and no window
		// (Recover ends it once stale: Store.EndStaleHookSessions).
		if err := st.CreateSession(ctx, &model.Session{TaskID: task.ID, ClaudeSessionID: in.SessionID,
			State: model.StateIdle, CreatedAt: now, LastEventAt: now, TranscriptPath: in.TranscriptPath, Harness: string(harness.Claude)}); err != nil {
			return task.ID, err
		}
		if d.scope != 0 {
			// The task can start any number of them: only the latest few stay live.
			if _, err := st.EndExtraHookSessions(ctx, task.ID, maxHookSessions, now); err != nil {
				return task.ID, err
			}
		}
		return task.ID, nil
	}
	if err := transitionState(ctx, event, in, sess.ID, envLaunch(env, sess.ID), st, now); err != nil {
		return sess.TaskID, err
	}
	if event == EventSessionEnd && d.ended != nil {
		d.ended(sess.ID)
	}
	return sess.TaskID, recordTranscript(ctx, event, in, sess, st)
}

// claudeIDOK reports whether id can be stored as a Claude session id: it
// has no control character (atl shows it), does not start with "-"
// (resuming runs `claude --resume <id>`, where it would be an option) and
// is at most maxID bytes.
func claudeIDOK(id string) bool {
	return len(id) <= maxID && !strings.HasPrefix(id, "-") && strings.IndexFunc(id, unicode.IsControl) < 0
}

// recordTranscript stores the event's transcript path: SessionStart (any
// source: /clear, resume and compaction may start a new file) overwrites,
// other events only fill an empty one, and add another path to the
// session's transcript files (session_transcripts, which setting
// transcript_path also adds to). At most one statement, and none when the
// row already has the value.
func recordTranscript(ctx context.Context, event string, in Input, sess *model.Session, st *store.Store) error {
	if in.TranscriptPath == "" || in.TranscriptPath == sess.TranscriptPath {
		return nil
	}
	if event == EventSessionStart {
		return st.SetTranscriptPath(ctx, sess.ID, in.TranscriptPath)
	}
	if sess.TranscriptPath != "" {
		return st.AddSessionTranscript(ctx, sess.ID, in.TranscriptPath)
	}
	return st.SetTranscriptPathIfEmpty(ctx, sess.ID, in.TranscriptPath)
}

// transcriptIn returns nil if path, with its symlinks resolved here (where
// the gate runs, at the same paths as in the task container), lies inside
// dir (resolved too); else why not. A task reports its transcript path
// itself, and atl reads that file later (atl show, atl transcript, the
// picker), so a path elsewhere could make it read another task's or the
// user's files.
func transcriptIn(dir, path string) error {
	if dir == "" {
		return errors.New("the task has no Claude config dir")
	}
	if len(path) > maxTranscript {
		return fmt.Errorf("longer than %d bytes", maxTranscript)
	}
	if path != filepath.Clean(path) {
		// Its ".." are resolved below after the symlinks before them, and
		// lexically where atl reads it: they may land in different places.
		return fmt.Errorf("%q is not a clean path", path)
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return fmt.Errorf("the task's Claude config dir: %w", err)
	}
	real, err := resolvePath(path)
	if err != nil {
		return fmt.Errorf("%q: %w", path, err)
	}
	if rel, ok := within(root, real); !ok || rel == "" {
		return fmt.Errorf("%q is not inside the task's Claude config dir %s", path, dir)
	}
	return nil
}

// transitionState applies event's state change to session id; launch is
// the session's launch the event's Claude was started at (envLaunch).
//
// Only a SessionStart (a resume) makes a session atl stopped or ended live
// again. Every other event changes the state of a live session at launch
// only (store.SetLiveState): one atl stopped, ended or launched again
// since gets it late, from its old Claude (still finishing a turn, or
// being killed), and keeps its state; the event only bumps last_event_at.
// A row the hooks made (a Claude atl did not launch) is the exception:
// Recover ends it while its Claude may still run, whose next event sets
// it live again.
//
// A session is waiting while one of its agents (the main one, or one of
// its subagents, which run at the same time) has a permission prompt open:
// from its PermissionRequest until that agent runs a tool again (its
// PostToolUse or PostToolUseFailure); a tool another agent runs meanwhile
// leaves it waiting. A prompt denied with no later tool call of its agent
// is forgotten at the end of the turn or the next prompt. A waiting set by
// a permission Notification alone (from a Claude Code without the
// PermissionRequest hook) ends at any tool call, as no prompt is recorded.
func transitionState(ctx context.Context, event string, in Input, id, launch int64, st *store.Store, now time.Time) error {
	// touchUnless bumps last_event_at when the event changed nothing.
	touchUnless := func(ok bool, err error) error {
		if err != nil || ok {
			return err
		}
		return st.TouchSession(ctx, id, now)
	}
	if endsTurn(event, in) {
		if err := st.ClearPrompts(ctx, id, launch); err != nil {
			return err
		}
	}
	switch event {
	case EventSessionStart:
		if in.Source == "compact" || in.agy {
			// Antigravity's comes at the first prompt of a new
			// conversation, next to its first PreInvocation: only the id.
			// Auto-compaction can happen mid-turn: the session keeps
			// running, only its id may change.
			if in.SessionID == "" {
				return st.TouchSession(ctx, id, now)
			}
			return st.SetClaudeSessionID(ctx, id, in.SessionID, now)
		}
		if in.SessionID == "" {
			return st.SetSessionState(ctx, id, model.StateIdle, now)
		}
		return st.SetClaudeSession(ctx, id, in.SessionID, now)
	case EventUserPromptSubmit:
		return touchUnless(st.SetLiveState(ctx, id, launch, model.StateRunning, "", now))
	case EventNotification:
		if isPermissionPrompt(in) {
			return touchUnless(st.SetLiveState(ctx, id, launch, model.StateWaiting, "", now))
		}
		return st.TouchSession(ctx, id, now)
	case EventPermissionRequest:
		return touchUnless(st.OpenPrompt(ctx, id, launch, in.AgentID, now))
	case EventPostToolUse, EventPostToolUseFailure:
		return touchUnless(st.ClosePrompt(ctx, id, launch, in.AgentID, now))
	case EventStop, EventStopFailure, EventInterrupt:
		bg := strings.Join(backgroundLines(in.BackgroundTasks), "\n")
		return touchUnless(st.SetLiveState(ctx, id, launch, model.StateIdle, bg, now))
	case EventSessionEnd:
		// Only a live session ends: one atl stopped or ended itself gets this
		// from its Claude being killed, and stays as atl left it (resumable).
		return touchUnless(st.EndLive(ctx, id, launch, now))
	}
	return nil
}

// endsTurn reports whether event ends a session's turn or starts a new one,
// so that no permission prompt of it can still be open. Antigravity has
// none (no PermissionRequest).
func endsTurn(event string, in Input) bool {
	if in.agy {
		return false
	}
	switch event {
	case EventUserPromptSubmit, EventStop, EventStopFailure, EventInterrupt, EventSessionEnd:
		return true
	case EventSessionStart:
		return in.Source != "compact"
	}
	return false
}

// isPermissionPrompt reports whether a Notification asks the user for a
// permission decision (the only notification that means "waiting").
func isPermissionPrompt(in Input) bool {
	if in.NotificationType != "" {
		return in.NotificationType == "permission_prompt"
	}
	return strings.Contains(strings.ToLower(in.Message), "permission")
}

// findSession resolves the session row for a Claude Code hook event (an
// Antigravity one goes to agyTransition; the ro guard only takes the
// task of what this returns). It returns nil, nil if nothing matches.
//
// ATL_SESSION (the row atl launched this Claude process for; it must exist,
// be a Claude Code row, and belong to the ATL_TASK task if that is set) is
// used when its claude_session_id is empty, equals the event's session id,
// or the event carries none. Because the variable is inherited, a nested
// `claude` run from inside the session also sees it (and a `claude` run
// from an Antigravity session's shell, whose row it never touches), so on
// an id mismatch it is trusted only for a SessionStart that legitimately
// changes the id: source compact (which can happen mid-turn), or
// clear/resume while the row is not mid-turn (a real /clear or /resume
// ends the session first; a nested `claude --resume` runs during the
// parent's turn). Otherwise — a nested process's startup, or any other
// event from it — the row is looked up by claude session id instead (a
// Claude Code row only), and the parent row is never touched (a nested
// SessionStart then creates its own row). The ATL_SESSION row with an
// empty claude id is also only a fallback for non-SessionStart events when
// no row has the event's id.
//
// With a scope, both lookups only ever return a row of the scope's task.
func (d db) findSession(ctx context.Context, event string, in Input, env func(string) string) (*model.Session, error) {
	envSess, err := d.envSession(ctx, env)
	if err != nil {
		return nil, err
	}
	if in.agy {
		return envSess, nil // the guard's task
	}
	if envSess != nil && envSess.Harness == string(harness.Antigravity) {
		envSess = nil // a claude run from an agy session's shell
	}
	if envSess != nil {
		switch {
		case in.SessionID == "" || envSess.ClaudeSessionID == in.SessionID:
			return envSess, nil
		case envSess.ClaudeSessionID == "":
			if event == EventSessionStart {
				return envSess, nil // first start of a session atl launched
			}
		case event == EventSessionStart && idChangingSource(in.Source) &&
			(in.Source == "compact" || !midTurn(envSess.State)):
			return envSess, nil
		default:
			envSess = nil // another (nested) Claude process: not this row
		}
	}
	sess, err := d.sessionByClaudeID(ctx, in.SessionID)
	if errors.Is(err, store.ErrNotFound) {
		return envSess, nil
	}
	if err == nil && sess.Harness == string(harness.Antigravity) {
		return envSess, nil
	}
	return sess, err
}

// sessionByClaudeID is Store.GetSessionByClaudeID within d's scope.
func (d db) sessionByClaudeID(ctx context.Context, cid string) (*model.Session, error) {
	if d.scope != 0 {
		return d.st.GetSessionByClaudeIDInTask(ctx, cid, d.scope)
	}
	return d.st.GetSessionByClaudeID(ctx, cid)
}

// midTurn reports whether a session in state s is in the middle of a turn.
func midTurn(s model.SessionState) bool {
	return s == model.StateRunning || s == model.StateWaiting
}

// idChangingSource reports whether a SessionStart source means the same
// Claude process continues under a new session id.
func idChangingSource(source string) bool {
	switch source {
	case "clear", "resume", "compact":
		return true
	}
	return false
}

// envLaunch returns $ATL_LAUNCH, the LaunchSeq of session id at which atl
// started the hook's Claude, if atl started it for id (its $ATL_SESSION);
// else -1 (unknown: a Claude started before atl passed it, or not by atl).
func envLaunch(env func(string) string, id int64) int64 {
	if s, err := strconv.ParseInt(env("ATL_SESSION"), 10, 64); err != nil || s != id {
		return -1
	}
	n, err := strconv.ParseInt(env("ATL_LAUNCH"), 10, 64)
	if err != nil || n < 0 {
		return -1
	}
	return n
}

// envSession returns the ATL_SESSION row if it is set, parses, exists and
// belongs to the ATL_TASK task (when set; with a scope, to the scope's task
// whatever ATL_TASK says); nil, nil otherwise.
func (d db) envSession(ctx context.Context, env func(string) string) (*model.Session, error) {
	v := env("ATL_SESSION")
	if v == "" {
		return nil, nil
	}
	id, perr := strconv.ParseInt(v, 10, 64)
	if perr != nil {
		return nil, nil
	}
	sess, err := d.st.GetSession(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if d.scope != 0 {
		if sess.TaskID != d.scope {
			return nil, nil
		}
		return sess, nil
	}
	if belongs, err := sessionInEnvTask(ctx, sess, env, d.st); err != nil || !belongs {
		return nil, err
	}
	return sess, nil
}

func sessionInEnvTask(ctx context.Context, sess *model.Session, env func(string) string, st *store.Store) (bool, error) {
	slug := env("ATL_TASK")
	if slug == "" {
		return true, nil
	}
	task, err := st.GetTaskBySlug(ctx, slug)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return task.ID == sess.TaskID, nil
}

// findTask resolves the task from ATL_TASK, else from cwd being inside
// Paths.Tasks/<slug>. It returns nil, nil if neither matches. With a scope
// it is always the scope's task (nil if that is gone).
func (d db) findTask(ctx context.Context, in Input, env func(string) string) (*model.Task, error) {
	if d.scope != 0 {
		return d.scopeTask(ctx)
	}
	return resolveTask(in.Cwd, env, d.p, func(slug string) (*model.Task, error) { return d.st.GetTaskBySlug(ctx, slug) })
}

// scopeTask returns the scope's task, or nil, nil if it is gone.
func (d db) scopeTask(ctx context.Context) (*model.Task, error) {
	t, err := d.st.GetTask(ctx, d.scope)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	return t, err
}

// resolveTask is the task resolution order shared by the hook and `atl
// statusline`: the ATL_TASK slug if get finds it, else the slug of cwd
// under Paths.Tasks. get returns store.ErrNotFound for a missing slug; the
// zero T and a nil error mean no match. Any other error is returned as is.
func resolveTask[T any](cwd string, env func(string) string, p config.Paths, get func(slug string) (T, error)) (T, error) {
	var zero T
	if slug := env("ATL_TASK"); slug != "" {
		t, err := get(slug)
		if err == nil || !errors.Is(err, store.ErrNotFound) {
			return t, err
		}
	}
	slug := slugFromCwd(cwd, p)
	if slug == "" {
		return zero, nil
	}
	t, err := get(slug)
	if errors.Is(err, store.ErrNotFound) {
		return zero, nil
	}
	return t, err
}

// slugFromCwd returns <slug> if cwd is Tasks/<slug> or below, else "".
func slugFromCwd(cwd string, p config.Paths) string {
	if cwd == "" || p.Tasks == "" || !filepath.IsAbs(cwd) {
		return ""
	}
	for _, c := range []string{realPath(filepath.Clean(cwd)), filepath.Clean(cwd)} {
		for _, root := range []string{realPath(p.Tasks), filepath.Clean(p.Tasks)} {
			if rel, ok := within(root, c); ok && rel != "" {
				return strings.SplitN(rel, string(filepath.Separator), 2)[0]
			}
		}
	}
	return ""
}

// realPath returns EvalSymlinks(path), or path if that fails.
func realPath(path string) string {
	if r, err := filepath.EvalSymlinks(path); err == nil {
		return r
	}
	return path
}

// within reports whether path is root or inside it (component-wise), and
// returns path relative to root ("" for root itself). Both must be clean.
func within(root, path string) (string, bool) {
	if path == root {
		return "", true
	}
	prefix := root
	if !strings.HasSuffix(prefix, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}
	if strings.HasPrefix(path, prefix) {
		return path[len(prefix):], true
	}
	return "", false
}

// BackgroundTask is one entry of a Stop hook's background_tasks: work that
// runs on in the session's Claude process after its turn ended (a
// background subagent or workflow, a background shell, a monitor, ...).
// Claude Code lists running and pending work only.
type BackgroundTask struct {
	ID          string `json:"id"`
	Type        string `json:"type"` // subagent, workflow, shell, monitor, MCP task, teammate, cloud session, ...
	Status      string `json:"status"`
	Description string `json:"description"`
	AgentType   string `json:"agent_type"` // subagent
	Command     string `json:"command"`    // shell
	Name        string `json:"name"`       // workflow
}

// Limits of what backgroundLines keeps: a sandboxed task's container
// sends the hook input, so it must not grow a session row without bound.
const (
	maxBackground     = 20
	maxBackgroundLine = 160
)

// backgroundLines describes, one line each, the background work of tasks
// that a restart of the session would cut off. Claude Code's own
// housekeeping (a dream, an auto-mode scan, a memory save) is left out: it
// ends without starting a turn, so no Stop would report it gone, and losing
// it loses nothing of the user's. So is work no longer running or pending.
// Each line is "<type>: <what>", without control characters, at most
// maxBackgroundLine runes; at most maxBackground lines, the last one
// saying how many more there are.
func backgroundLines(tasks []BackgroundTask) []string {
	var out []string
	for _, t := range tasks {
		switch t.Type {
		case "dream", "auto-mode scan", "auto_mode_scan", "memory save", "post_turn_memory":
			continue
		}
		switch t.Status {
		case "", "running", "pending":
		default:
			continue
		}
		what := t.Description
		if what == "" {
			what = firstNonEmpty(t.Command, t.Name, t.AgentType, t.ID)
		}
		typ := t.Type
		if typ == "" {
			typ = "task"
		}
		out = append(out, clip(oneLine(typ+": "+what), maxBackgroundLine))
	}
	if len(out) > maxBackground {
		out = append(out[:maxBackground-1], fmt.Sprintf("… and %d more", len(out)-maxBackground+1))
	}
	return out
}

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}

// clip cuts s to at most n runes, the last one an ellipsis when cut.
func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
