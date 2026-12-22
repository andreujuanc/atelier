package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/andreujuanc/atelier/internal/config"
	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/learn"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/nofollow"
	"github.com/andreujuanc/atelier/internal/textutil"
)

// Turn is one condensed conversation turn of a session's transcript (a
// Claude Code transcript or an Antigravity conversation's).
type Turn struct {
	Role string    // "user", "assistant" or "system" (a compaction marker)
	Text string    // text blocks joined by newlines; tool calls as "[tool: Name] ..." lines
	Time time.Time // the entry's timestamp (first entry of a collapsed turn); zero if absent
}

// Transcript returns the last tail turns (all if tail <= 0) of a task
// session's conversation: its Claude Code transcript, or for an
// Antigravity session the transcript of its current agy conversation
// (agyTurns; not those it had before a /clear). sessionID 0 picks the
// most recent session (by created_at, then id) with one recorded
// (hasTranscript).
func (a *App) Transcript(ctx context.Context, ref string, sessionID int64, tail int) ([]Turn, error) {
	t, err := a.Store.ResolveTask(ctx, ref)
	if err != nil {
		return nil, err
	}
	sessions, err := a.Store.ListSessions(ctx, t.ID)
	if err != nil {
		return nil, err
	}
	var sess *model.Session
	for i := len(sessions) - 1; i >= 0; i-- {
		s := &sessions[i]
		if (sessionID != 0 && s.ID == sessionID) || (sessionID == 0 && hasTranscript(*s)) {
			sess = s
			break
		}
	}
	switch {
	case sess == nil && sessionID != 0:
		return nil, fmt.Errorf("task %s has no session %d", t.Slug, sessionID)
	case sess == nil:
		return nil, fmt.Errorf("task %s has no session with a recorded transcript", t.Slug)
	case sess.Harness == string(harness.Antigravity):
		return a.agyTurns(ctx, t, *sess, tail)
	case sess.TranscriptPath == "":
		return nil, fmt.Errorf("session %d of task %s has no recorded transcript", sess.ID, t.Slug)
	}
	f, err := a.openTranscript(t, sess.TranscriptPath)
	if err != nil {
		return nil, fmt.Errorf("session %d transcript: %w", sess.ID, err)
	}
	defer f.Close()
	turns, err := parseTranscript(readBounded(ctx, f), tail)
	if err != nil {
		return nil, fmt.Errorf("session %d transcript %s: %w", sess.ID, sess.TranscriptPath, err)
	}
	return turns, nil
}

// hasTranscript reports whether session s has a conversation recorded
// that Transcript reads: a transcript path, or for an Antigravity session
// (which records none) a conversation id.
func hasTranscript(s model.Session) bool {
	if s.Harness == string(harness.Antigravity) {
		return s.ClaudeSessionID != ""
	}
	return s.TranscriptPath != ""
}

// agyTurns is Transcript of Antigravity session s of t: the last tail
// turns of the transcript of its conversation (openAgyTranscript), read
// with parseAgyEntry.
func (a *App) agyTurns(ctx context.Context, t *model.Task, s model.Session, tail int) ([]Turn, error) {
	if s.ClaudeSessionID == "" {
		return nil, fmt.Errorf("session %d of task %s has no recorded conversation", s.ID, t.Slug)
	}
	f, _, err := a.openAgyTranscript(t, s.ClaudeSessionID)
	if err != nil {
		return nil, fmt.Errorf("session %d transcript: %w", s.ID, err)
	}
	defer f.Close()
	turns, err := parseTurns(readBounded(ctx, f), tail, parseAgyEntry)
	if err != nil {
		return nil, fmt.Errorf("session %d transcript of conversation %s: %w", s.ID, s.ClaudeSessionID, err)
	}
	return turns, nil
}

// openTranscript opens a session's recorded transcript for reading. The
// path came from a hook, so from the task, and the gate's check of it when
// it was recorded says nothing about what is there now: the task can swap
// the file, or a directory on the way, for a symlink or a FIFO since. So it
// is opened only in the task's own Claude dir or the user's (where sessions
// run with the sandbox off keep theirs), through package nofollow: no
// symlink is followed, only a regular file is read, and nothing blocks. A
// path elsewhere is not read at all.
func (a *App) openTranscript(t *model.Task, path string) (*os.File, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("%q is not an absolute path; not read", path)
	}
	if path != filepath.Clean(path) {
		// Its ".." were checked after the symlinks before them: cleaned,
		// they could lead out of the dir it was checked in.
		return nil, fmt.Errorf("%q is not a clean path; not read", path)
	}
	root, rel, ok := a.claudeRoot(t, path)
	if !ok {
		return nil, fmt.Errorf("%s is neither in the task's Claude dir nor in yours; not read", path)
	}
	return openUnder(root, rel)
}

// claudeRoot returns the Claude dir path is below, the task's or the
// user's (the dirs openTranscript reads in), and path relative to it; ok
// is false if neither. A dir counts as written and as resolved (its
// symlinks followed: the dir itself is not the task's to swap); path is
// taken lexically, as given.
func (a *App) claudeRoot(t *model.Task, path string) (root, rel string, ok bool) {
	for _, root := range []string{a.Paths.ClaudeDir(t.Slug), config.ClaudeConfigDir()} {
		if root == "" {
			continue
		}
		forms := []string{root}
		if real, err := filepath.EvalSymlinks(root); err == nil && real != root {
			forms = append(forms, real)
		}
		for _, form := range forms {
			rel, err := filepath.Rel(form, path)
			if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return root, rel, true
			}
		}
	}
	return "", "", false
}

// openUnder opens rel (slash-separated) in a Claude or agy config dir root
// through package nofollow: no symlink below root is followed, only a
// regular file is read, and nothing blocks. Root itself is resolved first
// (it is not the task's to swap).
func openUnder(root, rel string) (*os.File, error) {
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		real = root
	}
	d, err := nofollow.Open(real)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	return d.OpenFile(rel)
}

// maxTranscriptRead bounds what is read of one transcript or input
// history: far above a real one's size, but the task writes the file and
// can make it, sparse, as large as it likes. A var so tests can change it.
var maxTranscriptRead int64 = 4 << 30

// errTranscriptTooLarge ends a read at maxTranscriptRead.
var errTranscriptTooLarge = errors.New("larger than 4 GiB; the rest is not read")

// boundedReader is what readBounded returns.
type boundedReader struct {
	ctx  context.Context
	r    io.Reader
	left int64
}

// readBounded is r, a whole transcript or input history to read, ending in
// ctx's error once ctx is done, and in errTranscriptTooLarge past
// maxTranscriptRead bytes.
func readBounded(ctx context.Context, r io.Reader) io.Reader {
	return &boundedReader{ctx: ctx, r: r, left: maxTranscriptRead}
}

func (b *boundedReader) Read(p []byte) (int, error) {
	if err := b.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := b.r.Read(p)
	if int64(n) > b.left {
		n, err = int(b.left), errTranscriptTooLarge
	}
	b.left -= int64(n)
	return n, err
}

// transcriptInfo is readTranscriptInfo of a session's transcript, opened
// with openTranscript.
func (a *App) transcriptInfo(t *model.Task, path string) (transcriptInfo, error) {
	f, err := a.openTranscript(t, path)
	if err != nil {
		return transcriptInfo{}, err
	}
	defer f.Close()
	return readTranscriptInfo(f)
}

// transcriptEntry is the part of a Claude Code transcript JSONL line used.
type transcriptEntry struct {
	Type             string `json:"type"`
	IsMeta           bool   `json:"isMeta"`
	IsSidechain      bool   `json:"isSidechain"`
	IsCompactSummary bool   `json:"isCompactSummary"`
	Timestamp        string `json:"timestamp"`
	Message          *struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

type transcriptBlock struct {
	Type  string          `json:"type"`
	Text  string          `json:"text"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

// maxTranscriptLine bounds one line of a transcript that is parsed: far
// above Claude Code's longest entries (a pasted image, a large tool result
// run to several MB). A longer line is read past and skipped like a
// malformed one. A var so tests can lower it.
var maxTranscriptLine = 32 << 20

// parseTranscript condenses a Claude Code transcript (JSONL, one object
// per line) into user/assistant turns, keeping only the last keep turns
// (all if keep <= 0) as it goes:
//   - only entries with type "user" or "assistant" and a message whose
//     content is a string or an array of blocks are used; isMeta and
//     sidechain (subagent) entries are skipped;
//   - text blocks are the turn's text; an assistant entry with no text but
//     tool_use blocks becomes one "[tool: Name] <summary>" line per call;
//     user entries without text (tool results) are skipped; other blocks
//     (thinking, images) are ignored;
//   - user entries Claude Code injects are condensed: a compaction summary
//     (isCompactSummary) becomes a "system" turn "[conversation compacted]";
//     <task-notification> text becomes "[background task notification]";
//     slash-command text (<command-name>, <command-message>,
//     <local-command-...>) becomes "[command: /name]" (or "[command]");
//     <bash-input> becomes "[shell: <first 80 chars>]" and
//     <bash-stdout>/<bash-stderr> output is dropped;
//   - consecutive entries of the same role are collapsed into one turn;
//   - each turn's text is capped at maxTurnRunes runes;
//   - malformed lines are ignored, and so are lines longer than
//     maxTranscriptLine.
//
// The task writes its transcripts, so the file is read as a stream: it
// holds one line (at most maxTranscriptLine bytes) and the turns, each
// kept to its cap as it is collapsed. Only read errors are returned.
func parseTranscript(r io.Reader, keep int) ([]Turn, error) {
	return parseTurns(r, keep, parseEntry)
}

// parseTurns is parseTranscript with entry as the reader of one line (its
// role, text and time; ok false to skip it): collapsing, caps and bounds
// are parseTranscript's.
func parseTurns(r io.Reader, keep int, entry func(line []byte) (role, text string, at time.Time, ok bool)) ([]Turn, error) {
	br := bufio.NewReaderSize(r, 64<<10)
	var turns []turnText
	var buf []byte
	for {
		line, tooLong, err := textutil.ReadLine(br, buf[:0], maxTranscriptLine)
		buf = line
		if !tooLong && len(bytes.TrimSpace(line)) > 0 {
			if role, text, at, ok := entry(line); ok {
				if n := len(turns); n > 0 && turns[n-1].Role == role {
					turns[n-1].add("\n")
					turns[n-1].add(text)
				} else {
					if keep > 0 && len(turns) >= 2*keep {
						turns = append(turns[:0], turns[len(turns)-keep+1:]...)
					}
					turns = append(turns, turnText{Turn: Turn{Role: role, Time: at}})
					turns[len(turns)-1].add(text)
				}
			}
		}
		if err != nil {
			if keep > 0 && len(turns) > keep {
				turns = turns[len(turns)-keep:]
			}
			out := make([]Turn, len(turns))
			for i, t := range turns {
				out[i] = t.turn()
			}
			if errors.Is(err, io.EOF) {
				err = nil
			}
			return out, err
		}
	}
}

// maxTurnRunes caps the text of one condensed turn.
const maxTurnRunes = 3000

// turnText is a turn being collapsed: Text holds at most its first
// maxTurnRunes runes, runes counts them all.
type turnText struct {
	Turn
	runes int
}

func (t *turnText) add(s string) {
	n := utf8.RuneCountInString(s)
	if room := maxTurnRunes - t.runes; room > 0 {
		if n <= room {
			t.Text += s
		} else {
			cut := 0
			for i := range s {
				if room == 0 {
					cut = i
					break
				}
				room--
			}
			t.Text += s[:cut]
		}
	}
	t.runes += n
}

// turn is the turn with its text capped at maxTurnRunes runes and
// "… (N more chars)" appended if it was longer.
func (t turnText) turn() Turn {
	if t.runes > maxTurnRunes {
		t.Text += fmt.Sprintf("… (%d more chars)", t.runes-maxTurnRunes)
	}
	return t.Turn
}

func parseEntry(line []byte) (role, text string, at time.Time, ok bool) {
	var e transcriptEntry
	if json.Unmarshal(line, &e) != nil || e.Message == nil || e.IsMeta || e.IsSidechain {
		return "", "", at, false
	}
	if e.Type != "user" && e.Type != "assistant" {
		return "", "", at, false
	}
	if e.Timestamp != "" {
		if ts, err := time.Parse(time.RFC3339Nano, e.Timestamp); err == nil {
			at = ts
		}
	}
	if e.IsCompactSummary {
		return "system", "[conversation compacted]", at, true
	}
	var texts, tools []string
	var s string
	var blocks []transcriptBlock
	switch {
	case json.Unmarshal(e.Message.Content, &s) == nil:
		texts = append(texts, s)
	case json.Unmarshal(e.Message.Content, &blocks) == nil:
		for _, b := range blocks {
			switch b.Type {
			case "text":
				texts = append(texts, b.Text)
			case "tool_use":
				tools = append(tools, toolLine(b))
			}
		}
	default:
		return "", "", at, false
	}
	if e.Type == "user" {
		for i, t := range texts {
			texts[i] = injectedUserText(t)
		}
	}
	text = strings.TrimSpace(strings.Join(nonEmpty(texts), "\n"))
	if text == "" {
		if e.Type != "assistant" || len(tools) == 0 {
			return "", "", at, false
		}
		text = strings.Join(tools, "\n")
	}
	return e.Type, text, at, true
}

// agyEntry is the part of an agy transcript line (a step) parseAgyEntry
// uses.
type agyEntry struct {
	Source    string `json:"source"` // USER_EXPLICIT, MODEL, SYSTEM
	Type      string `json:"type"`   // USER_INPUT, PLANNER_RESPONSE, GENERIC, ...
	CreatedAt string `json:"created_at"`
	Content   string `json:"content"`
	ToolCalls []struct {
		Name string          `json:"name"`
		Args json.RawMessage `json:"args"`
	} `json:"tool_calls"`
}

// agyToolKeys are the arguments of an agy tool call toolSummary shows, in
// order of preference.
var agyToolKeys = []string{"CommandLine", "AbsolutePath", "Path", "TargetFile", "SearchPath", "Pattern", "Query", "Url", "Prompt", "Message"}

// parseAgyEntry is parseEntry for a line (a step) of an agy transcript:
//   - a USER_EXPLICIT USER_INPUT step is a user turn of what the user
//     typed (learn.AgyUserText: without agy's own blocks);
//   - a MODEL PLANNER_RESPONSE step is an assistant turn of its text, then
//     one "[tool: name] <summary>" line per tool call;
//   - other steps (tool results, system messages, errors) are skipped, as
//     are steps with no text.
func parseAgyEntry(line []byte) (role, text string, at time.Time, ok bool) {
	var e agyEntry
	if json.Unmarshal(line, &e) != nil {
		return "", "", at, false
	}
	var parts []string
	switch {
	case e.Source == "USER_EXPLICIT" && e.Type == "USER_INPUT":
		role = "user"
		parts = append(parts, learn.AgyUserText(e.Content))
	case e.Source == "MODEL" && e.Type == "PLANNER_RESPONSE":
		role = "assistant"
		parts = append(parts, e.Content)
		for _, c := range e.ToolCalls {
			parts = append(parts, toolSummary(c.Name, c.Args, agyToolKeys))
		}
	default:
		return "", "", at, false
	}
	text = strings.Join(nonEmpty(parts), "\n")
	if text == "" {
		return "", "", at, false
	}
	if ts, err := time.Parse(time.RFC3339Nano, e.CreatedAt); err == nil {
		at = ts
	}
	return role, text, at, true
}

// injectedUserText condenses user text that Claude Code injects rather
// than the human typing it (see parseTranscript); other text is returned
// unchanged, and "" means drop it.
func injectedUserText(s string) string {
	t := strings.TrimSpace(s)
	switch {
	case strings.HasPrefix(t, "<task-notification>"):
		return "[background task notification]"
	case strings.HasPrefix(t, "<command-name>"), strings.HasPrefix(t, "<command-message>"),
		strings.HasPrefix(t, "<local-command-"):
		if name := oneLine(between(t, "<command-name>", "</command-name>")); name != "" {
			return "[command: " + firstChars(name, 80) + "]"
		}
		return "[command]"
	case strings.HasPrefix(t, "<bash-input>"):
		return "[shell: " + firstChars(oneLine(between(t, "<bash-input>", "</bash-input>")), 80) + "]"
	case strings.HasPrefix(t, "<bash-stdout>"), strings.HasPrefix(t, "<bash-stderr>"):
		return ""
	}
	return s
}

// between returns the text after the first open tag up to the following
// close tag (or the end of s); "" if open is absent.
func between(s, open, close string) string {
	i := strings.Index(s, open)
	if i < 0 {
		return ""
	}
	s = s[i+len(open):]
	if j := strings.Index(s, close); j >= 0 {
		s = s[:j]
	}
	return s
}

func nonEmpty(ss []string) []string {
	var out []string
	for _, s := range ss {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// toolLine summarises a tool_use block as "[tool: Name] <first 80 chars of
// its command, file path, pattern, ...>".
func toolLine(b transcriptBlock) string {
	return toolSummary(b.Name, b.Input, []string{"command", "file_path", "notebook_path", "path", "pattern", "url", "query", "description", "prompt"})
}

// toolSummary summarises a tool call as "[tool: name] <first 80 chars of
// the first of keys in its input (a JSON object) with a non-blank string
// value>".
func toolSummary(name string, input json.RawMessage, keys []string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		name = "?"
	}
	line := "[tool: " + name + "]"
	var in map[string]any
	if json.Unmarshal(input, &in) == nil {
		for _, k := range keys {
			if v, ok := in[k].(string); ok && strings.TrimSpace(v) != "" {
				line += " " + firstChars(oneLine(v), 80)
				break
			}
		}
	}
	return line
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// cleanLine is oneLine after turning control and format characters (ESC,
// bidi overrides, ...) into spaces: transcript text safe to show on one line.
func cleanLine(s string) string {
	return oneLine(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, s))
}

func firstChars(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// transcriptInfo is what the session picker shows from a transcript.
type transcriptInfo struct {
	// Title is Claude Code's own title for the conversation: the newest
	// custom title (/rename), else the newest generated one ("ai-title" or
	// an older "summary" entry); "" if none was seen.
	Title       string
	FirstPrompt string // the first real user prompt seen, one line
	LastPrompt  string // the last real user prompt seen, one line
}

// transcriptWindow caps how much of a transcript readTranscriptInfo scans:
// a file larger than twice this is read only at its head and tail.
const transcriptWindow = 1 << 20

// Display caps (runes) for transcript-derived one-line texts.
const (
	maxTitleRunes  = 120
	maxPromptRunes = 200
)

// transcriptFile is what readTranscriptInfo reads: an *os.File.
type transcriptFile interface {
	io.Reader
	io.ReaderAt
	Stat() (fs.FileInfo, error)
}

// readTranscriptInfo reads a session's title and first/last user prompts
// from its Claude Code transcript f (see transcriptInfo). Large files are
// scanned only in their first and last transcriptWindow bytes (the first
// prompt is at the head, the last prompt and the newest titles near the
// tail), so a title or prompt in the middle of a huge file may be missed.
func readTranscriptInfo(f transcriptFile) (transcriptInfo, error) {
	var info transcriptInfo
	chunks, err := transcriptChunks(f)
	if err != nil {
		return info, err
	}
	var custom, generated string
	eachLine(chunks, func(line []byte) {
		var e struct {
			Type        string `json:"type"`
			CustomTitle string `json:"customTitle"`
			AITitle     string `json:"aiTitle"`
			Summary     string `json:"summary"`
		}
		if json.Unmarshal(line, &e) != nil {
			return
		}
		switch e.Type {
		case "custom-title":
			if t := cleanLine(e.CustomTitle); t != "" {
				custom = t
			}
		case "ai-title":
			if t := cleanLine(e.AITitle); t != "" {
				generated = t
			}
		case "summary":
			if t := cleanLine(e.Summary); t != "" {
				generated = t
			}
		case "user":
			if role, text, _, ok := parseEntry(line); ok && role == "user" {
				info.addPrompt(userPrompt(text))
			}
		}
	})
	info.Title = custom
	if info.Title == "" {
		info.Title = generated
	}
	info.cap()
	return info, nil
}

// addPrompt records p, a user prompt on one line ("" none), as the first
// prompt if there is none yet, and as the last.
func (info *transcriptInfo) addPrompt(p string) {
	if p == "" {
		return
	}
	if info.FirstPrompt == "" {
		info.FirstPrompt = p
	}
	info.LastPrompt = p
}

// cap cuts the title and prompts to their display caps.
func (info *transcriptInfo) cap() {
	info.Title = firstChars(info.Title, maxTitleRunes)
	info.FirstPrompt = firstChars(info.FirstPrompt, maxPromptRunes)
	info.LastPrompt = firstChars(info.LastPrompt, maxPromptRunes)
}

// transcriptChunks reads f whole if it is at most twice transcriptWindow,
// else only its first and last transcriptWindow bytes, each cut to whole
// lines.
func transcriptChunks(f transcriptFile) ([][]byte, error) {
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	size := fi.Size()
	if size <= 2*transcriptWindow {
		b, err := io.ReadAll(io.LimitReader(f, 2*transcriptWindow))
		if err != nil {
			return nil, err
		}
		return [][]byte{b}, nil
	}
	head := make([]byte, transcriptWindow)
	if _, err := io.ReadFull(f, head); err != nil {
		return nil, err
	}
	if i := bytes.LastIndexByte(head, '\n'); i >= 0 {
		head = head[:i+1] // drop the partial last line
	}
	tail := make([]byte, transcriptWindow)
	n, err := f.ReadAt(tail, size-transcriptWindow) // short if the file shrank since
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	tail = tail[:n]
	if i := bytes.IndexByte(tail, '\n'); i >= 0 {
		tail = tail[i+1:] // drop the partial first line
	}
	return [][]byte{head, tail}, nil
}

// eachLine calls fn with each non-blank line of chunks, in order.
func eachLine(chunks [][]byte, fn func(line []byte)) {
	for _, c := range chunks {
		for len(c) > 0 {
			line := c
			if i := bytes.IndexByte(c, '\n'); i >= 0 {
				line, c = c[:i], c[i+1:]
			} else {
				c = nil
			}
			if len(bytes.TrimSpace(line)) > 0 {
				fn(line)
			}
		}
	}
}

// userPrompt returns the text the human typed in a condensed user turn, on
// one line: lines that are only a bracketed marker ("[command: /clear]",
// "[Request interrupted by user]", ...) are dropped; "" if nothing is left.
func userPrompt(text string) string {
	var keep []string
	for _, l := range strings.Split(text, "\n") {
		l = strings.TrimSpace(l)
		if l == "" || (strings.HasPrefix(l, "[") && strings.HasSuffix(l, "]")) {
			continue
		}
		keep = append(keep, l)
	}
	return cleanLine(strings.Join(keep, " "))
}

// sessionTranscriptInfo is the transcriptInfo of session s of t: of its
// recorded transcript, or for an Antigravity session of its conversation's
// (agyTranscriptInfo); empty if it has none recorded.
func (a *App) sessionTranscriptInfo(t *model.Task, s model.Session) (transcriptInfo, error) {
	if s.Harness == string(harness.Antigravity) {
		if s.ClaudeSessionID == "" {
			return transcriptInfo{}, nil
		}
		return a.agyTranscriptInfo(t, s.ClaudeSessionID)
	}
	if s.TranscriptPath == "" {
		return transcriptInfo{}, nil
	}
	return a.transcriptInfo(t, s.TranscriptPath)
}

// agyRoots are the agy config dirs an Antigravity session's files may be
// in: the task's own (Paths.AgyDir) and the user's ~/.gemini (sessions
// run with the sandbox off), as openTranscript's Claude dirs.
func (a *App) agyRoots(t *model.Task) []string {
	return []string{a.Paths.AgyDir(t.Slug), userAgyDir()}
}

// openAgyTranscript opens the transcript of agy conversation id
// (learn.AgyTranscriptRel) of a session of t, in the first of agyRoots
// that has one, and returns that root. The id came from a hook, so from
// the task, and the task writes its agy dir: an id that is not
// learn.AgyIDOK (a path, "..") is refused, and the file is opened through
// package nofollow (openUnder).
func (a *App) openAgyTranscript(t *model.Task, id string) (*os.File, string, error) {
	rel := learn.AgyTranscriptRel(id)
	if rel == "" {
		return nil, "", fmt.Errorf("%q is not a conversation id; not read", id)
	}
	for _, root := range a.agyRoots(t) {
		if root == "" {
			continue
		}
		f, err := openUnder(root, rel)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		return f, root, err
	}
	return nil, "", fmt.Errorf("no transcript of conversation %s in the task's agy dir or yours: %w", id, fs.ErrNotExist)
}

// agyTranscriptInfo is the transcriptInfo of agy conversation id of a
// session of t: its prompts from its transcript (readAgyTranscriptInfo),
// its title from agy's annotations (agyTitle) in the same dir.
func (a *App) agyTranscriptInfo(t *model.Task, id string) (transcriptInfo, error) {
	f, root, err := a.openAgyTranscript(t, id)
	if err != nil {
		return transcriptInfo{}, err
	}
	defer f.Close()
	info, err := readAgyTranscriptInfo(f)
	if err != nil {
		return info, err
	}
	info.Title = firstChars(a.agyTitle(root, id), maxTitleRunes)
	return info, nil
}

// readAgyTranscriptInfo reads the first and last user prompts of an agy
// transcript (USER_EXPLICIT USER_INPUT steps, their typed text: see
// learn.AgyUserText), scanned as readTranscriptInfo scans a Claude Code
// transcript. agy writes no title in it.
func readAgyTranscriptInfo(f transcriptFile) (transcriptInfo, error) {
	var info transcriptInfo
	chunks, err := transcriptChunks(f)
	if err != nil {
		return info, err
	}
	eachLine(chunks, func(line []byte) {
		var s struct {
			Source  string `json:"source"`
			Type    string `json:"type"`
			Content string `json:"content"`
		}
		if json.Unmarshal(line, &s) == nil && s.Source == "USER_EXPLICIT" && s.Type == "USER_INPUT" {
			info.addPrompt(userPrompt(learn.AgyUserText(s.Content)))
		}
	})
	info.cap()
	return info, nil
}

// maxAgyAnnotation bounds the annotations file agyTitle reads.
const maxAgyAnnotation = 64 << 10

// agyTitle returns the title agy gave conversation id: the title field of
// its annotations (antigravity-cli/annotations/<id>.pbtxt, protobuf text,
// `title:"..."`) in agy config dir root, read through package nofollow, on
// one line; "" if there is none or it cannot be read. agy writes it some
// time into a conversation; closing a task removes it.
func (a *App) agyTitle(root, id string) string {
	if !learn.AgyIDOK(id) {
		return ""
	}
	f, err := openUnder(root, "antigravity-cli/annotations/"+id+".pbtxt")
	if err != nil {
		return ""
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxAgyAnnotation))
	if err != nil {
		return ""
	}
	return pbtxtTitle(string(b))
}

// pbtxtTitle returns the first top-level `title: "..."` string field of
// protobuf text s, unescaped (C escapes, as Go's), on one line; "" if none.
func pbtxtTitle(s string) string {
	for _, l := range strings.Split(s, "\n") {
		l = strings.TrimSpace(l)
		rest, ok := strings.CutPrefix(l, "title:")
		if !ok {
			continue
		}
		rest = strings.TrimSpace(rest)
		if !strings.HasPrefix(rest, `"`) {
			continue
		}
		// The quoted string ends at the first unescaped quote.
		end := -1
		for i := 1; i < len(rest); i++ {
			if rest[i] == '\\' {
				i++
				continue
			}
			if rest[i] == '"' {
				end = i
				break
			}
		}
		if end < 0 {
			continue
		}
		if t, err := strconv.Unquote(rest[:end+1]); err == nil {
			return cleanLine(t)
		}
	}
	return ""
}
