package hook

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"runtime/debug"
	"strings"

	"github.com/andreujuanc/atelier/internal/harness"
)

// `atl hook --harness antigravity <event>` is the hook of Google's
// Antigravity CLI (agy; docs/harness.md). Its input is camelCase JSON
// (conversationId, cwd, hookEventName, toolCall{name,args{Path}},
// fullyIdle), read into an Input; its events map onto atl's:
//
//	SessionStart  → SessionStart (only the conversation id; its context is
//	                printed as {"injectSteps":[{"systemMessage":...}]})
//	PreInvocation → UserPromptSubmit (running), recording the conversation
//	                id if the session has none (a resume reports no
//	                SessionStart); which events reach which session row:
//	                see agyTransition
//	Stop          → Stop (idle)
//	PostToolUse   → PostToolUse
//	PreToolUse    → PreToolUse: the ro guard on toolCall.args' paths
//	                (Path and the like, file: URIs too: agyTargets; every
//	                tool; tools that only read, and those without a path,
//	                are let through without a word)
//	SessionEnd    → SessionEnd: not agy's (it has none) but atl's own,
//	                run by the session's window once agy exited with
//	                status 0 (the user quit it; see app.agyEndArgv), so
//	                that a conversation the user ended is not resumed
//
// agy blocks a tool call whose PreToolUse hook prints anything but a
// decision, exits non-zero or times out. So PreToolUse always prints
// exactly one {"decision":"allow"} or {"decision":"deny","reason":...} and
// exits 0, allowing on errors as Claude Code's guard does (but for an
// input too large to check). Every other event prints nothing but
// SessionStart's context, and exits 0.

// agyEvents maps Antigravity's hook events onto atl's.
var agyEvents = map[string]string{
	"SessionStart":  EventSessionStart,
	"PreInvocation": EventUserPromptSubmit,
	"Stop":          EventStop,
	"PostToolUse":   EventPostToolUse,
	"PreToolUse":    EventPreToolUse,
	"SessionEnd":    EventSessionEnd,
}

// agyReadOnlyTools are agy's tools that only read: a Path of theirs may
// be in a read-only repo (that is what those are for). Any other tool
// with a Path, one this list does not know included, is guarded.
var agyReadOnlyTools = map[string]bool{
	"read_file": true, "view_file": true, "view_file_outline": true, "view_code_item": true,
	"list_dir": true, "list_directory": true, "grep_search": true, "find_by_name": true,
	"codebase_search": true, "view_content_chunk": true, "read_url_content": true, "search_web": true,
}

// runAgy is run for an Antigravity hook (its --harness flag taken off
// args). It always exits 0. A PreToolUse prints one decision, whatever
// happens on the way (no database, no gate, a panic, in a task container
// too): see agyDecision.
func runAgy(args []string, stdin io.Reader, stdout, stderr io.Writer, env func(string) string) (code int) {
	event := firstArg(args)
	if _, ok := agyEvents[event]; !ok {
		return 0 // not one atl installs: nothing to do, nothing to say
	}
	var errb bytes.Buffer
	decided := false
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(&errb, "atl hook: %s: panic: %v\n%s", event, r, debug.Stack())
			if event == "PreToolUse" && !decided {
				writeAgyDecision(stdout, false, "")
			}
		}
		stderr.Write(errb.Bytes())
		code = 0
	}()
	if event != "PreToolUse" {
		runEvent(harness.Antigravity, args, stdin, stdout, &errb, env)
		return 0
	}
	var out bytes.Buffer
	rc := runEvent(harness.Antigravity, args, stdin, &out, &errb, env)
	decided = true
	if isAgyDecision(out.Bytes()) {
		stdout.Write(out.Bytes())
	} else {
		writeAgyDecision(stdout, rc == 2, errb.String())
	}
	return 0
}

// agyPanic, if set (tests only), runs at the start of each Antigravity
// hook's runEvent: a test makes it panic.
var agyPanic func()

// serveAgy is serve for an Antigravity hook: event is agy's name for it.
// It returns 0; a PreToolUse prints its decision (writeAgyDecision).
func (d db) serveAgy(event string, data []byte, readErr error, landings []candidate, nested bool, stdout, stderr io.Writer, env func(string) string) int {
	ev, ok := agyEvents[event]
	if !ok {
		if event == "" {
			logError(d.p, stderr, event, "", errors.New("missing event name (usage: atl hook --harness antigravity <event>)"))
		}
		return 0
	}
	if ev == EventPreToolUse {
		var msg bytes.Buffer
		code := d.agyGuard(data, readErr, landings, &msg, env)
		writeAgyDecision(stdout, code == 2, msg.String())
		return 0
	}
	if readErr != nil {
		logError(d.p, stderr, event, "", fmt.Errorf("read stdin: %w", readErr))
		return 0
	}
	if len(data) > maxInput {
		logError(d.p, stderr, event, "", fmt.Errorf("hook input exceeds %d bytes", maxInput))
		return 0
	}
	in, err := decodeAgy(data)
	if err != nil {
		logError(d.p, stderr, event, "", fmt.Errorf("decode hook input: %w", err))
		return 0
	}
	in.nested = nested
	var out io.Writer
	if ev == EventSessionStart {
		out = stdout
	}
	d.handleMain(out, stderr, env, ev, in)
	return 0
}

// agyGuard runs the ro guard on an Antigravity PreToolUse input, returning
// 2 to deny (the reason written to msg) or 0 to allow, as handleMain and
// guardPartial do for Claude Code's.
func (d db) agyGuard(data []byte, readErr error, landings []candidate, msg io.Writer, env func(string) string) int {
	oversized := len(data) > maxInput
	switch {
	case readErr != nil:
		logError(d.p, msg, EventPreToolUse, "", fmt.Errorf("read stdin: %w", readErr))
	case oversized:
		logError(d.p, msg, EventPreToolUse, "", fmt.Errorf("hook input exceeds %d bytes", maxInput))
	default:
		in, err := decodeAgy(data)
		if err == nil {
			in.landings = landings
			return d.handleMain(nil, msg, env, EventPreToolUse, in)
		}
		logError(d.p, msg, EventPreToolUse, "", fmt.Errorf("decode hook input: %w", err))
	}
	return d.guardPartialWith(partialAgyInput, msg, env, EventPreToolUse, data, oversized, landings)
}

// agyDecision is the output of an Antigravity PreToolUse hook.
type agyDecision struct {
	Decision string `json:"decision"`
	Reason   string `json:"reason,omitempty"`
}

// writeAgyDecision prints the decision of an Antigravity PreToolUse hook:
// deny with reason (what Claude Code gets on stderr), else allow.
func writeAgyDecision(w io.Writer, deny bool, reason string) {
	out := agyDecision{Decision: "allow"}
	if deny {
		out = agyDecision{Decision: "deny", Reason: strings.TrimSpace(reason)}
		if out.Reason == "" {
			out.Reason = "atelier: refused"
		}
	}
	b, _ := json.Marshal(out)
	w.Write(append(b, '\n'))
}

// isAgyDecision reports whether out is exactly one decision object as
// writeAgyDecision prints it.
func isAgyDecision(out []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(out))
	dec.DisallowUnknownFields()
	var d agyDecision
	if dec.Decode(&d) != nil || (d.Decision != "allow" && d.Decision != "deny") {
		return false
	}
	_, err := dec.Token()
	return err == io.EOF
}

// agyStartOutput is the output of an Antigravity SessionStart hook. agy
// parses it strictly: any other key makes it ignore the hook.
type agyStartOutput struct {
	InjectSteps []agyStep `json:"injectSteps"`
}

type agyStep struct {
	SystemMessage struct {
		SystemMessage string `json:"systemMessage"`
	} `json:"systemMessage"`
}

// writeAgyStartOutput writes text to w as one Antigravity SessionStart JSON
// object: a system message injected at the conversation's start.
func writeAgyStartOutput(w io.Writer, text string) error {
	var step agyStep
	step.SystemMessage.SystemMessage = text
	b, err := json.Marshal(agyStartOutput{InjectSteps: []agyStep{step}})
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

// decodeAgy reads an Antigravity hook input (walkAgy); it must be one
// well-formed JSON object.
func decodeAgy(data []byte) (Input, error) {
	in, err := walkAgy(data)
	if err != nil {
		return Input{}, err
	}
	return in, nil
}

// partialAgyInput is partialInput for Antigravity's input: what walkAgy
// recovers from a possibly truncated or malformed one. ok reports whether
// a target path was found.
func partialAgyInput(data []byte) (Input, bool) {
	in, _ := walkAgy(data)
	return in, len(in.paths) > 0 || len(in.badPaths) > 0
}

// agyPathArgs are the keys of a tool call's args that name a file the tool
// may write (agy's own write tools use Path, TargetFile, File, FilePath or
// AbsolutePath, its edit tools target_file too; its notebook tool writes
// cell outputs into NotebookPath), matched as agyPathKey does.
var agyPathArgs = []string{"Path", "TargetFile", "File", "FilePath", "AbsolutePath", "NotebookPath"}

// agyKeySeparators are dropped from an args key before it is compared
// with agyPathArgs.
var agyKeySeparators = strings.NewReplacer("_", "", "-", "")

// agyPathKey reports whether key is one of agyPathArgs, in any case and
// with '_' and '-' ignored: target_file is TargetFile, file-path FilePath.
func agyPathKey(key string) bool {
	key = agyKeySeparators.Replace(key)
	for _, k := range agyPathArgs {
		if strings.EqualFold(key, k) {
			return true
		}
	}
	return false
}

// agyTargets returns the paths a tool call's path argument v may write:
// v itself (relative to the hook's cwd if not absolute) and, if it has
// percent escapes, its decoded form too (adding a form only adds checks).
// agy takes a file: URI as the file at its path, percent-decoded: such a v
// gives that path, if the URI names a local file (no host but localhost,
// no user, query or fragment, an absolute path). bad says why v is refused
// instead: another URI scheme, or a file: URI atl cannot read as a local
// path (it cannot tell where agy writes it).
func agyTargets(v string) (paths []string, bad string) {
	scheme, ok := uriScheme(v)
	if !ok {
		paths = []string{v}
		if strings.Contains(v, "%") {
			if d, err := url.PathUnescape(v); err == nil && d != v {
				paths = append(paths, d)
			}
		}
		return paths, ""
	}
	if !strings.EqualFold(scheme, "file") {
		return nil, fmt.Sprintf("%q is a %s: URI, not a file path", v, scheme)
	}
	u, err := url.Parse(v)
	switch {
	case err != nil:
		return nil, fmt.Sprintf("%q is not a file URI atl can read: %v", v, err)
	case u.Opaque != "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		(u.Host != "" && !strings.EqualFold(u.Host, "localhost")) || !strings.HasPrefix(u.Path, "/"):
		return nil, fmt.Sprintf("%q is not a file URI of a local absolute path", v)
	}
	paths = []string{u.Path}
	if e := u.EscapedPath(); e != u.Path {
		paths = append(paths, e)
	}
	return paths, ""
}

// uriScheme returns the scheme of v if it starts with one (RFC 3986: a
// letter, then letters, digits, "+", "-" or ".", then ":").
func uriScheme(v string) (string, bool) {
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z':
		case i > 0 && ('0' <= c && c <= '9' || c == '+' || c == '-' || c == '.'):
		case i > 0 && c == ':':
			return v[:i], true
		default:
			return "", false
		}
	}
	return "", false
}

// walkAgy reads an Antigravity hook input token by token, as far as it is
// well-formed: conversationId (as SessionID), cwd, hookEventName,
// lastUserInput (hasPrompt, noPrompt), toolCall.name (as ToolName), every path
// argument of toolCall.args
// (agyPathKey: as paths, see agyTargets; a write lands at one of them, or
// in badPaths when atl cannot tell where) and fullyIdle (false: background
// work goes on, noted as one background task). Keys match in any case, as
// Go's encoding/json (and so, likely, agy) match them; of a repeated key
// the last value wins, but every path is kept. The transcript path is left
// out: agy's transcripts are not Claude Code's, and atl reads none of
// them. Large values (a file's content) are skipped without being kept.
func walkAgy(data []byte) (in Input, err error) {
	in.agy = true
	dec := json.NewDecoder(bytes.NewReader(data))
	str := func(dst *string) error {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return err
		}
		_ = json.Unmarshal(raw, dst) // not a string: left as it was
		return nil
	}
	is := func(key, want string) bool { return strings.EqualFold(key, want) }
	var busy *bool
	err = walkObject(dec, func(key string) error {
		switch {
		case is(key, "conversationId"):
			return str(&in.SessionID)
		case is(key, "cwd"):
			return str(&in.Cwd)
		case is(key, "hookEventName"):
			return str(&in.HookEventName)
		case is(key, "lastUserInput"):
			var raw json.RawMessage
			if err := dec.Decode(&raw); err != nil {
				return err
			}
			var s string
			if json.Unmarshal(raw, &s) == nil {
				in.hasPrompt, in.noPrompt = true, s == ""
			}
			return nil
		case is(key, "fullyIdle"):
			var raw json.RawMessage
			if err := dec.Decode(&raw); err != nil {
				return err
			}
			var idle bool
			if json.Unmarshal(raw, &idle) == nil {
				b := !idle
				busy = &b
			}
			return nil
		case is(key, "toolCall"):
			err := walkObject(dec, func(key string) error {
				switch {
				case is(key, "name"):
					return str(&in.ToolName)
				case is(key, "args"):
					err := walkObject(dec, func(key string) error {
						if !agyPathKey(key) {
							return skipValue(dec)
						}
						var raw json.RawMessage
						if err := dec.Decode(&raw); err != nil {
							return err
						}
						var v string
						if json.Unmarshal(raw, &v) == nil && v != "" {
							paths, bad := agyTargets(v)
							in.paths = append(in.paths, paths...)
							if bad != "" {
								in.badPaths = append(in.badPaths, bad)
							}
						}
						return nil
					})
					if errors.Is(err, errNotObject) {
						return nil
					}
					return err
				}
				return skipValue(dec)
			})
			if errors.Is(err, errNotObject) {
				return nil
			}
			return err
		}
		return skipValue(dec)
	})
	if busy != nil && *busy {
		in.BackgroundTasks = []BackgroundTask{{Type: "background", Description: "Antigravity reports work still running"}}
	}
	if err != nil {
		return in, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return in, errors.New("trailing data after the hook input object")
	}
	return in, nil
}
