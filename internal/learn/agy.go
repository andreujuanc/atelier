package learn

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Antigravity (agy) keeps one transcript per conversation, a JSONL file of
// steps in its config dir (AgyTranscriptRel), and an input history
// (AgyHistoryRel) of what was submitted at its input. See
// docs/learning.md, "Antigravity sessions".

// AgyHistoryRel is agy's input history, relative to its config dir
// (~/.gemini).
const AgyHistoryRel = "antigravity-cli/history.jsonl"

// agyIDRE is what a conversation id must look like to be read: agy's are
// UUIDs. Nothing that could leave the brain dir ("/", "..", ".") or be an
// option.
var agyIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

// AgyIDOK reports whether id can name an agy conversation's files.
func AgyIDOK(id string) bool { return agyIDRE.MatchString(id) }

// AgyTranscriptRel returns the transcript of agy conversation id relative
// to agy's config dir (slash-separated), "" if id is not AgyIDOK.
func AgyTranscriptRel(id string) string {
	if !AgyIDOK(id) {
		return ""
	}
	return "antigravity-cli/brain/" + id + "/.system_generated/logs/transcript_full.jsonl"
}

// agyStep is the part of an agy transcript line used.
type agyStep struct {
	StepIndex *int64 `json:"step_index"`
	Source    string `json:"source"` // USER_EXPLICIT, MODEL, SYSTEM
	Type      string `json:"type"`   // USER_INPUT, PLANNER_RESPONSE, GENERIC, SYSTEM_MESSAGE, ERROR_MESSAGE, ...
	Status    string `json:"status"` // DONE, ERROR, CANCELED, ...
	CreatedAt string `json:"created_at"`
	Content   string `json:"content"`
	Error     string `json:"error"`
}

// agyDenied is in the error of a tool step the user denied (agy 1.5).
const agyDenied = "user denied permission"

// AgyHistory is what agy's input history has: the prompts submitted at
// its input (not slash commands), as hashes. A rejection's feedback is
// not in it. A nil or empty *AgyHistory knows nothing.
type AgyHistory struct {
	typed map[[sha256.Size]byte]struct{}
}

// known reports whether h has any entry.
func (h *AgyHistory) known() bool { return h != nil && len(h.typed) > 0 }

func (h *AgyHistory) has(text string) bool {
	_, ok := h.typed[sha256.Sum256([]byte(strings.TrimSpace(text)))]
	return ok
}

// ReadAgyHistory reads agy's history.jsonl (one {display, timestamp,
// workspace, conversationId, type} per line; no conversationId on a new
// conversation's first prompt; type "slash_command" for a command) and
// adds to into the prompts of the task's own conversations only: those
// whose conversationId is in ids, and those with no conversationId whose
// workspace (agy's working dir) is workspace, the task dir (none when it
// is ""). The history may be the user's own ~/.gemini one (sandbox off),
// with every other project's prompts: those never count. At most
// maxPastes are kept. Malformed and over-long lines are skipped; only read
// errors are returned, with what was read kept.
func ReadAgyHistory(r io.Reader, ids map[string]bool, workspace string, into *AgyHistory) error {
	br := bufio.NewReaderSize(r, 64<<10)
	var buf []byte
	for {
		line, tooLong, err := readLine(br, buf[:0], maxLine)
		buf = line
		if !tooLong && len(into.typed) < maxPastes {
			var h struct {
				Display        string `json:"display"`
				ConversationID string `json:"conversationId"`
				Workspace      string `json:"workspace"`
				Type           string `json:"type"`
			}
			if json.Unmarshal(line, &h) == nil && h.Type == "" && strings.TrimSpace(h.Display) != "" &&
				((h.ConversationID != "" && ids[h.ConversationID]) || (h.ConversationID == "" && workspace != "" && h.Workspace == workspace)) {
				if into.typed == nil {
					into.typed = map[[sha256.Size]byte]struct{}{}
				}
				into.typed[sha256.Sum256([]byte(strings.TrimSpace(h.Display)))] = struct{}{}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = nil
			}
			return err
		}
	}
}

// ParseAgyPrompts returns every prompt in an agy transcript of
// conversation (see parseAgy), in file order. Tests use it; atl learn
// uses a Collector.
func ParseAgyPrompts(r io.Reader, cfg Config, conversation string, hist *AgyHistory) ([]Prompt, error) {
	var out []Prompt
	err := parseAgy(r, cfg, conversation, hist, func(p Prompt) { out = append(out, p) })
	return out, err
}

// ParseAgy adds what the user typed in the agy transcript of conversation
// (an id) of session (see parseAgy). On a read error, what was read before
// it is kept.
func (c *Collector) ParseAgy(r io.Reader, session int64, conversation string, hist *AgyHistory) error {
	return parseAgy(r, c.cfg, conversation, hist, func(p Prompt) {
		p.Session = session
		c.add(p)
	})
}

// parseAgy reads an agy transcript (JSONL, one step per line) and calls
// emit with each thing the user typed in it, in file order, with the end
// of the model's reply before it:
//   - only steps of source USER_EXPLICIT and type USER_INPUT were typed
//     (system messages, a subagent's or another conversation's messages,
//     hook context, errors and the model's steps are not); slash commands
//     are not in the transcript;
//   - agy wraps the typed text: "<USER_REQUEST>\n...\n</USER_REQUEST>"
//     then its own blocks (<ADDITIONAL_METADATA>, <USER_SETTINGS_CHANGE>,
//     ...); only the request is kept (up to its last closing tag: agy
//     does not escape one the user typed). A step with no wrapper is
//     kept whole;
//   - pastes: agy writes pasted text expanded, unmarked, in the transcript
//     and the history alike, so fenced blocks (```) and Claude Code's
//     placeholders become "[pasted]" and other pasted text reads as typed;
//   - a typed step right after a tool step the user denied (status
//     CANCELED, or ERROR with agyDenied) is the feedback typed with the
//     denial (KindRejection) unless the input history has it (a prompt
//     typed after an interrupt); with no history known, it counts as one;
//   - the reply is the text of MODEL PLANNER_RESPONSE steps (not their
//     tool calls).
//
// The entry id (Collector de-duplicates by it) is conversation and the
// step's index; none without either. Malformed lines and lines longer
// than maxLine are skipped; only read errors are returned.
func parseAgy(r io.Reader, cfg Config, conversation string, hist *AgyHistory, emit func(Prompt)) error {
	br := bufio.NewReaderSize(r, 64<<10)
	reply := tail{max: cfg.ReplySnippet}
	denied := false
	var buf []byte
	for {
		line, tooLong, err := readLine(br, buf[:0], maxLine)
		buf = line
		if !tooLong && len(bytes.TrimSpace(line)) > 0 {
			var s agyStep
			if json.Unmarshal(line, &s) == nil {
				switch {
				case s.Source == "USER_EXPLICIT" && s.Type == "USER_INPUT":
					raw := AgyUserText(s.Content)
					if text := agyHumanText(raw); keepable(text) {
						kind := KindPrompt
						if denied && !(hist.known() && hist.has(raw)) {
							kind = KindRejection
						}
						p := Prompt{Kind: kind, Text: capBytes(text, cfg.PromptCap), ReplyBefore: reply.String()}
						if conversation != "" && s.StepIndex != nil {
							p.uuid = "agy:" + conversation + ":" + strconv.FormatInt(*s.StepIndex, 10)
						}
						if ts, err := time.Parse(time.RFC3339Nano, s.CreatedAt); err == nil {
							p.At = ts.UTC()
						}
						emit(p)
						reply.reset()
					}
				case s.Source == "MODEL" && s.Type == "PLANNER_RESPONSE":
					reply.add(s.Content)
				}
				denied = s.Source == "MODEL" && s.Type == "GENERIC" &&
					(s.Status == "CANCELED" || (s.Status == "ERROR" && strings.Contains(s.Error, agyDenied)))
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = nil
			}
			return err
		}
	}
}

const (
	agyRequestOpen  = "<USER_REQUEST>"
	agyRequestClose = "</USER_REQUEST>"
)

// AgyUserText returns what the user typed in the content of an agy
// USER_INPUT step: the text of its <USER_REQUEST> (see parseAgy), else
// the content, trimmed.
func AgyUserText(content string) string {
	s := strings.TrimSpace(content)
	rest, ok := strings.CutPrefix(s, agyRequestOpen)
	if !ok {
		return s
	}
	if i := strings.LastIndex(rest, agyRequestClose); i >= 0 {
		rest = rest[:i]
	}
	return strings.TrimSpace(rest)
}

// agyHumanText is the typed text t made as a Claude prompt's with no
// input history: pasted blocks and placeholders "[pasted]".
func agyHumanText(t string) string {
	return strings.TrimSpace(placeholderRE.ReplaceAllString(dropFences(t), pastedMark))
}
