package learn

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"

	"github.com/andreujuanc/atelier/internal/harness"
)

// The analysis agent (docs/learning.md, "Analysis agent"): pre-clean and
// Analyse go to one headless agent CLI, Claude Code (`claude -p`,
// PrecleanArgs, AnalyseArgs) or Antigravity (agy, agyArgs). Which one
// internal/app chooses as `atl token` does; Learner holds the [learn]
// settings for it, Call one kind of call.

// Learner is the analysis agent and what [learn] sets for it
// (Config.Learner).
type Learner struct {
	Agent harness.Name
	// The models: claude's (preclean_model, analyse_model), or agy's
	// (agy_preclean_model, agy_analyse_model; "": agy's default, no
	// --model). The efforts go to either.
	PrecleanModel, PrecleanEffort string
	AnalyseModel, AnalyseEffort   string
	MaxCallUSD                    float64 // claude only (--max-budget-usd)
}

// Learner is c's settings for agent, the analysis agent: Claude Code
// unless agent is Antigravity.
func (c Config) Learner(agent harness.Name) Learner {
	l := Learner{Agent: agent, PrecleanModel: c.PrecleanModel, PrecleanEffort: c.PrecleanEffort,
		AnalyseModel: c.AnalyseModel, AnalyseEffort: c.AnalyseEffort, MaxCallUSD: c.MaxCallUSD}
	if agent == harness.Antigravity {
		l.PrecleanModel, l.AnalyseModel = c.AgyPrecleanModel, c.AgyAnalyseModel
	} else {
		l.Agent = harness.Claude
	}
	return l
}

func (l Learner) agy() bool { return l.Agent == harness.Antigravity }

// Call is one kind of learner call (pre-clean, Analyse) of a Learner: its
// command line, what goes in on stdin (Stdin) and how its stdout is read
// (ParsePreclean, ParseAnalyse).
type Call struct {
	Argv []string
	read envelopeReader
	// prompt is the system prompt when the agent has no flag for it
	// (agy): it goes first on stdin.
	prompt string
}

// PrecleanCall is l's pre-clean call.
func (l Learner) PrecleanCall() Call {
	if l.agy() {
		return Call{Argv: agyArgs(l.PrecleanModel, l.PrecleanEffort, PrecleanSchema), read: readAgy, prompt: precleanPromptV2}
	}
	return Call{Argv: PrecleanArgs(l.PrecleanModel, l.PrecleanEffort, l.MaxCallUSD), read: readClaude}
}

// AnalyseCall is l's Analyse call.
func (l Learner) AnalyseCall() Call {
	if l.agy() {
		return Call{Argv: agyArgs(l.AnalyseModel, l.AnalyseEffort, AnalyseSchema), read: readAgy, prompt: analysePromptV1}
	}
	return Call{Argv: AnalyseArgs(l.AnalyseModel, l.AnalyseEffort, l.MaxCallUSD), read: readClaude}
}

// Stdin is what the call reads on stdin for input (PrecleanInput,
// AnalyseInput): input itself for claude, whose system prompt is a flag;
// for agy, which has none, the system prompt, then input (agyStdin).
func (c Call) Stdin(input []byte) []byte {
	if c.prompt == "" {
		return input
	}
	return agyStdin(c.prompt, input)
}

func (c Call) reader() envelopeReader {
	if c.read == nil {
		return readClaude
	}
	return c.read
}

// ParsePreclean reads the stdout of a pre-clean call, in the call's
// agent's output format (see parsePreclean); a zero Call reads claude's.
func (c Call) ParsePreclean(stdout []byte) (PrecleanResult, error) {
	return parsePreclean(c.reader(), stdout)
}

// ParseAnalyse reads the stdout of an Analyse call, in the call's agent's
// output format (see parseAnalyse); a zero Call reads claude's.
func (c Call) ParseAnalyse(stdout []byte) (AnalyseAnswer, float64, error) {
	return parseAnalyse(c.reader(), stdout)
}

// CacheKey is the pre-clean CacheKey of an extract's inputHash with l:
// claude's model as it is (so the keys of earlier runs hold), agy's
// marked as agy's (and agyCallVersion), so that a change of agent runs
// pre-clean again.
func (l Learner) CacheKey(inputHash string) string {
	m := l.PrecleanModel
	if l.agy() {
		m = string(harness.Antigravity) + "/" + agyCallVersion + ":" + m
	}
	return CacheKey(inputHash, m, l.PrecleanEffort)
}

// ModelName names model for a message: claude's as it is; agy's prefixed
// "agy", or "agy's default model" for "".
func (l Learner) ModelName(model string) string {
	switch {
	case !l.agy():
		return model
	case model == "":
		return "agy's default model"
	}
	return "agy " + model
}

// agyCallVersion names the form of agy's calls (agyArgs, agyStdin), in
// the pre-clean CacheKey of agy: a change of them runs pre-clean again.
const agyCallVersion = "agy-v1"

// AgySettings are the settings of a learner's agy (--settings, for this
// run only): the Default agent mode, not Auto (which reads files outside
// the workspace unasked), and strict tool permissions, so that every tool
// call needs an approval that a headless run (print mode) cannot get: it
// is skipped. The learner works in an empty dir and gets its input on
// stdin; it needs no tool.
const AgySettings = `{"agentMode":"","toolPermission":"strict"}`

// agyArgs is the agy command of a learner call with model ("": agy's
// default, no --model), effort and the JSON schema of its answer: print
// mode (the prompt on stdin, agyStdin) with JSON output, AgySettings, no
// slash commands or skills. Never --dangerously-skip-permissions.
func agyArgs(model, effort, schema string) []string {
	argv := []string{"agy", "--output-format", "json", "--json-schema", schema,
		"--settings", AgySettings, "--disable-slash-commands"}
	if model != "" {
		argv = append(argv, "--model", model)
	}
	return append(argv, "--effort", effort)
}

// agyStdin is the prompt of an agy learner call, on stdin (agy reads its
// prompt there when -p has none; the command line would bound its size):
// agy has no system prompt flag, so the system prompt comes first and the
// input (the "user message" it speaks of) after it.
func agyStdin(prompt string, input []byte) []byte {
	var b bytes.Buffer
	b.WriteString(prompt)
	b.WriteString("\n\nThe input (the user message spoken of above) is the JSON object that follows, to the end of this message:\n")
	b.Write(input)
	b.WriteByte('\n')
	return b.Bytes()
}

// agyEnvelopeKeys are keys of agy's JSON result: an object of stdout with
// one of them is taken for it (readAgy).
var agyEnvelopeKeys = []string{"status", "response", "result", "structured_output", "error", "finished_reason", "conversation_id", "is_error"}

// agyTextKeys are where readAgy looks for the answer's text, in order.
var agyTextKeys = []string{"response", "result", "text", "output", "content"}

// readAgy reads the stdout of `agy --output-format json` (agyArgs).
//
// UNVERIFIED: written with no successful agy run at hand. What is known,
// from agy 1.x with a failed login:
//
//	{"conversation_id":"","status":"ERROR","response":"","error":"authentication failed or timed out",
//	 "duration_seconds":0,"num_turns":0,"usage":{...},"finished_reason":"error"}
//
// and from agy's changelog: status SUCCESS when the run succeeds,
// finished_reason only for a turn that ended early (print_timeout,
// interrupted, error), --json-schema enforcing a structured output.
// Assumed: the answer is the structured_output (an object, or JSON in a
// string) or else the text of "response" (or "result", "text", "output",
// "content"), where decodeAnswer finds the JSON object as in claude's.
// Tolerated: no such object (another output format): all of stdout is the
// answer's text. Status ERROR, is_error, or a finished_reason is a
// *ResultError of "agy". agy gives no cost: 0; its usage is kept.
func readAgy(stdout []byte) (envelope, error) {
	m, ok := lastAgyObject(stdout)
	if !ok {
		return envelope{text: string(stdout)}, nil
	}
	str := func(k string) string {
		var s string
		if json.Unmarshal(m[k], &s) != nil {
			return ""
		}
		return s
	}
	env := envelope{usage: m["usage"]}
	var isErr bool
	_ = json.Unmarshal(m["is_error"], &isErr)
	status, reason := str("status"), str("finished_reason")
	if strings.EqualFold(status, "error") || isErr || reason != "" {
		text := str("error")
		if text == "" && reason == "" {
			text = firstNonEmpty(str("result"), str("response"))
		}
		if reason != "" && reason != "error" {
			text = strings.TrimSpace("the turn ended early (" + reason + ") " + text)
		}
		if text == "" {
			text = "an error"
			if status != "" {
				text = "status " + status
			}
		}
		return env, &ResultError{"agy", clip(text, maxErrorText)}
	}
	if raw := m["structured_output"]; len(raw) > 0 && string(raw) != "null" {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			raw = json.RawMessage(s) // JSON in a string
		}
		env.structured = raw
		return env, nil
	}
	for _, k := range agyTextKeys {
		raw := m[k]
		if s := str(k); strings.TrimSpace(s) != "" {
			env.text = s
			return env, nil
		}
		if t := bytes.TrimSpace(raw); len(t) > 0 && t[0] == '{' {
			env.structured = raw // the answer as an object
			return env, nil
		}
	}
	if e := str("error"); e != "" {
		return env, &ResultError{"agy", clip(e, maxErrorText)}
	}
	return env, errors.New("no answer in agy's output")
}

// lastAgyObject is the last JSON object in stdout that starts a line and
// has one of agyEnvelopeKeys (it may span lines: pretty-printed).
func lastAgyObject(stdout []byte) (map[string]json.RawMessage, bool) {
	lines := bytes.SplitAfter(stdout, []byte("\n"))
	offset := len(stdout)
	for i := len(lines) - 1; i >= 0; i-- {
		offset -= len(lines[i])
		if t := bytes.TrimSpace(lines[i]); len(t) == 0 || t[0] != '{' {
			continue
		}
		var m map[string]json.RawMessage
		if json.NewDecoder(bytes.NewReader(stdout[offset:])).Decode(&m) != nil {
			continue
		}
		for _, k := range agyEnvelopeKeys {
			if _, ok := m[k]; ok {
				return m, true
			}
		}
	}
	return nil, false
}
