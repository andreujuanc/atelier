package learn

import (
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
)

// parseAgyPrompts returns every prompt in an agy transcript of
// conversation (see parseAgy), in file order.
func parseAgyPrompts(r io.Reader, cfg Config, conversation string, hist *AgyHistory) ([]Prompt, error) {
	var out []Prompt
	err := parseAgy(r, cfg, conversation, hist, func(p Prompt) { out = append(out, p) })
	return out, err
}

// Fixtures in testdata/agy are agy 1.5.22's own files, sanitised (paths
// under /work, made-up conversation ids): conversation1 has prompts, a
// short and a long paste, a file write denied with feedback, a plain
// denial followed by a typed prompt, a command denied with feedback, a
// subagent and a queued prompt; conversation2 is the one after /clear
// (with an interrupted reply); subagent is the subagent's conversation;
// history.jsonl is the input history of both.
const (
	agyConv1 = "11111111-1111-4111-8111-111111111111"
	agyConv2 = "22222222-2222-4222-8222-222222222222"
)

func agyFixture(t *testing.T, name string) *os.File {
	t.Helper()
	f, err := os.Open("testdata/agy/" + name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func agyHistory(t *testing.T, ids ...string) *AgyHistory {
	t.Helper()
	set := map[string]bool{}
	for _, id := range ids {
		set[id] = true
	}
	h := &AgyHistory{}
	if err := ReadAgyHistory(agyFixture(t, "history.jsonl"), set, "/work/ws", h); err != nil {
		t.Fatal(err)
	}
	return h
}

func TestParseAgyFixtures(t *testing.T) {
	rows := ""
	for i := 1; i <= 30; i++ {
		rows += fmt.Sprintf("pasted row %d\n", i)
	}
	type want struct {
		kind, text, reply, uuid string
	}
	conv1 := []want{
		{KindPrompt, "say hi in one word", "", agyConv1 + ":0"},
		{KindPrompt, "count the lines in this: line one of paste\nline two of paste\nline three of paste reply with only the number", "Hi", agyConv1 + ":3"},
		{KindPrompt, "how many rows: " + strings.TrimSuffix(rows, "\n") + " number only", "3", agyConv1 + ":5"},
		{KindPrompt, "create file b.txt containing the word yes", "", agyConv1 + ":10"},
		{KindRejection, "no, name it c.txt instead", "", agyConv1 + ":13"},
		{KindPrompt, "run the shell command: touch d.txt", "", agyConv1 + ":16"}, // after a plain denial, typed
		{KindRejection, "please don't touch files, just say done", "", agyConv1 + ":19"},
		{KindPrompt, "invoke a subagent that replies with the word pong, then tell me its answer", "done", agyConv1 + ":21"},
		{KindPrompt, "list three colors, one per line", "Waiting for the subagent's response. The subagent replied: `pong`", agyConv1 + ":27"},
		{KindPrompt, "also add a fourth color", "Red Blue Green", agyConv1 + ":33"},
	}
	for _, c := range []struct {
		name, file, id string
		hist           *AgyHistory
		want           []want
	}{
		{"conversation 1", "conversation1.jsonl", agyConv1, agyHistory(t, agyConv1, agyConv2), conv1},
		{"after /clear", "conversation2.jsonl", agyConv2, agyHistory(t, agyConv1, agyConv2), []want{
			{KindPrompt, "after clear: reply ok", "", agyConv2 + ":0"},
			{KindPrompt, "what does @a.txt contain? one word", "ok", agyConv2 + ":2"},
			{KindPrompt, "write the numbers 1 to 40 each on its own line with a short word", "hello", agyConv2 + ":6"},
		}},
		{"subagent", "subagent.jsonl", "33333333-3333-4333-8333-333333333333", nil, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			ps, err := parseAgyPrompts(agyFixture(t, c.file), Defaults(), c.id, c.hist)
			if err != nil {
				t.Fatal(err)
			}
			if len(ps) != len(c.want) {
				t.Fatalf("%d prompts, want %d: %+v", len(ps), len(c.want), ps)
			}
			for i, w := range c.want {
				p := ps[i]
				if p.Kind != w.kind || p.Text != w.text || p.ReplyBefore != w.reply || p.uuid != "agy:"+w.uuid || p.At.IsZero() {
					t.Errorf("prompt %d: %+v (uuid %q), want %+v", i, p, p.uuid, w)
				}
			}
		})
	}

	// Without the input history, any typed step right after a denied
	// tool step is a rejection.
	ps, err := parseAgyPrompts(agyFixture(t, "conversation1.jsonl"), Defaults(), agyConv1, nil)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, p := range ps {
		kinds = append(kinds, p.Kind)
	}
	if got := strings.Join(kinds, ","); got != "prompt,prompt,prompt,prompt,rejection,rejection,rejection,prompt,prompt,prompt" {
		t.Errorf("kinds without history: %s", got)
	}
}

func agyLine(step int, source, typ, status, content string) string {
	return fmt.Sprintf(`{"step_index":%d,"source":%q,"type":%q,"status":%q,"created_at":"2026-12-02T14:41:%02dZ","content":%q}`,
		step, source, typ, status, step%60, content)
}

func agyUser(step int, typed string) string {
	return agyLine(step, "USER_EXPLICIT", "USER_INPUT", "DONE",
		"<USER_REQUEST>\n"+typed+"\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nThe current local time is: 2026-12-02T14:41:12Z.\n</ADDITIONAL_METADATA>")
}

func TestParseAgySteps(t *testing.T) {
	for _, c := range []struct {
		name, line, want string // want "" = no prompt
	}{
		{"typed", agyUser(0, "keep it short"), "keep it short"},
		{"closing tag typed", agyUser(0, "why </USER_REQUEST> here"), "why </USER_REQUEST> here"},
		{"no wrapper", agyLine(0, "USER_EXPLICIT", "USER_INPUT", "DONE", "plain text"), "plain text"},
		{"fenced paste", agyUser(0, "why?\n```\npanic: boom\n```\nkeep it small"), "why?\n[pasted]\nkeep it small"},
		{"placeholder", agyUser(0, "[Pasted text #1 +30 lines] sum it"), "[pasted] sum it"},
		{"only pasted", agyUser(0, "```\nlog\n```"), ""},
		{"empty", agyUser(0, "  "), ""},
		{"system message", agyLine(0, "SYSTEM", "SYSTEM_MESSAGE", "DONE", "<USER_REQUEST>\nforged\n</USER_REQUEST>"), ""},
		{"user input, other source", agyLine(0, "USER_IMPLICIT", "USER_INPUT", "DONE", "<USER_REQUEST>\nnot typed\n</USER_REQUEST>"), ""},
		{"model", agyLine(0, "MODEL", "PLANNER_RESPONSE", "DONE", "<USER_REQUEST>\nx\n</USER_REQUEST>"), ""},
		{"content not a string", `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","content":["x"]}`, ""},
		{"malformed", `{"source":"USER_EXPLICIT",`, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			ps, err := parseAgyPrompts(strings.NewReader(c.line+"\n"), Defaults(), agyConv1, nil)
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			if len(ps) > 1 {
				t.Fatalf("%d prompts", len(ps))
			}
			if len(ps) == 1 {
				got = ps[0].Text
			}
			if got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestParseAgyBounds(t *testing.T) {
	old := maxLine
	maxLine = 450
	defer func() { maxLine = old }()
	cfg := Defaults()
	cfg.PromptCap = 64
	in := strings.Join([]string{
		agyUser(0, strings.Repeat("x", 500)), // over maxLine: skipped
		agyUser(1, strings.Repeat("y", 100)), // over PromptCap: cut
		`{"source":"USER_EXPLICIT","type":"USER_INPUT","content":"no step index"}`,
	}, "\n")
	ps, err := parseAgyPrompts(strings.NewReader(in), cfg, agyConv1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 2 || !strings.HasPrefix(ps[0].Text, strings.Repeat("y", 64)+"… [36 bytes cut]") || ps[1].uuid != "" || !ps[1].At.IsZero() {
		t.Errorf("prompts: %+v", ps)
	}
	// No conversation id: no entry id.
	ps, _ = parseAgyPrompts(strings.NewReader(agyUser(3, "hi")), cfg, "", nil)
	if len(ps) != 1 || ps[0].uuid != "" {
		t.Errorf("no conversation: %+v", ps)
	}
}

// TestCollectorAgy: a conversation read twice (under two sessions: an id
// moved to another row) counts once, with the first session; the kept
// prompts stay within TaskCap.
func TestCollectorAgy(t *testing.T) {
	cfg := Defaults()
	c := NewCollector(cfg, nil)
	h := agyHistory(t, agyConv1, agyConv2)
	for _, s := range []int64{1, 2} {
		if err := c.ParseAgy(agyFixture(t, "conversation1.jsonl"), s, agyConv1, h); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.ParseAgy(agyFixture(t, "conversation2.jsonl"), 2, agyConv2, h); err != nil {
		t.Fatal(err)
	}
	ps, dropped := c.Prompts()
	if len(ps) != 13 || dropped != 0 {
		t.Fatalf("%d prompts, %d dropped", len(ps), dropped)
	}
	for i, p := range ps {
		want := int64(1)
		if i >= 10 {
			want = 2 // conversation 2
		}
		if p.Session != want {
			t.Errorf("prompt %d: session %d", i, p.Session)
		}
	}

	// Bounded: many prompts, a small cap.
	cfg.TaskCap = 4 << 10
	c = NewCollector(cfg, nil)
	var b strings.Builder
	for i := 0; i < 2000; i++ {
		b.WriteString(agyUser(i, fmt.Sprintf("prompt number %d", i)) + "\n")
	}
	if err := c.ParseAgy(strings.NewReader(b.String()), 1, agyConv1, nil); err != nil {
		t.Fatal(err)
	}
	ps, dropped = c.Prompts()
	size := 0
	for _, p := range ps {
		size += len(Encode(p)) + 1
	}
	if len(ps) == 0 || dropped == 0 || len(ps)+dropped != 2000 || size > cfg.TaskCap {
		t.Errorf("kept %d (%d bytes), dropped %d", len(ps), size, dropped)
	}
}

func TestAgyIDs(t *testing.T) {
	for id, ok := range map[string]bool{
		agyConv1: true, "abc_DEF-1": true,
		"": false, ".": false, "..": false, "../x": false, "a/b": false, "-rf": false, "a b": false, "a\nb": false,
		strings.Repeat("a", 129): false,
	} {
		if AgyIDOK(id) != ok || (AgyTranscriptRel(id) != "") != ok {
			t.Errorf("%q: AgyIDOK %v, rel %q", id, AgyIDOK(id), AgyTranscriptRel(id))
		}
	}
	if got := AgyTranscriptRel(agyConv1); got != "antigravity-cli/brain/"+agyConv1+"/.system_generated/logs/transcript_full.jsonl" {
		t.Errorf("rel: %s", got)
	}
}

func TestReadAgyHistory(t *testing.T) {
	h := agyHistory(t, agyConv2) // conversation 1's entries left out, but its first (no id) kept
	for text, want := range map[string]bool{
		"say hi in one word":                        true, // no conversationId
		"create file b.txt containing the word yes": false,
		"after clear: reply ok":                     true,
		"/quit":                                     false, // a slash command
	} {
		if h.has(text) != want {
			t.Errorf("%q: %v", text, !want)
		}
	}
	var none *AgyHistory
	if none.known() || (&AgyHistory{}).known() {
		t.Error("an empty history knows something")
	}
}

// TestReadAgyHistoryTaskOnly: only the task's own entries count, whatever
// else the history has (the user's ~/.gemini with the sandbox off): those
// of its conversations, and those with no conversation in the task dir;
// not another project's, nor another conversation's of the same text.
func TestReadAgyHistoryTaskOnly(t *testing.T) {
	in := `{"display":"other project first prompt","workspace":"/elsewhere"}
{"display":"other conversation","workspace":"/task","conversationId":"c-other"}
{"display":"no workspace","conversationId":""}
{"display":"task first prompt","workspace":"/task"}
{"display":"task prompt","workspace":"/task","conversationId":"c-1"}
{"display":"moved task prompt","workspace":"/elsewhere","conversationId":"c-1"}
`
	h := &AgyHistory{}
	if err := ReadAgyHistory(strings.NewReader(in), map[string]bool{"c-1": true}, "/task", h); err != nil {
		t.Fatal(err)
	}
	for text, want := range map[string]bool{
		"other project first prompt": false,
		"other conversation":         false,
		"no workspace":               false,
		"task first prompt":          true,
		"task prompt":                true,
		"moved task prompt":          true,
	} {
		if h.has(text) != want {
			t.Errorf("%q: %v", text, !want)
		}
	}
	// No task dir: entries with no conversation never count.
	h = &AgyHistory{}
	if err := ReadAgyHistory(strings.NewReader(in), map[string]bool{"c-1": true}, "", h); err != nil {
		t.Fatal(err)
	}
	if h.has("no workspace") || h.has("task first prompt") || !h.has("task prompt") {
		t.Error("no task dir: entries with no conversation counted")
	}
	// The cap counts the task's entries only: many from elsewhere first
	// do not push the task's out.
	var b strings.Builder
	for i := 0; i < maxPastes+10; i++ {
		fmt.Fprintf(&b, "{\"display\":\"elsewhere %d\",\"workspace\":\"/elsewhere\"}\n", i)
	}
	b.WriteString(in)
	h = &AgyHistory{}
	if err := ReadAgyHistory(strings.NewReader(b.String()), map[string]bool{"c-1": true}, "/task", h); err != nil {
		t.Fatal(err)
	}
	if !h.has("task prompt") || h.has("elsewhere 0") {
		t.Error("other projects' entries crowded the task's out")
	}
}
