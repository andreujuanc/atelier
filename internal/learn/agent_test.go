package learn

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/andreujuanc/atelier/internal/harness"
)

// TestLearner: Claude Code keeps its calls, models and cache keys; agy
// gets its own models ("": none passed), the same efforts, no budget, its
// prompt on stdin, and cache keys of its own.
func TestLearner(t *testing.T) {
	cfg := Defaults()
	c := cfg.Learner(harness.Claude)
	if c.PrecleanModel != "haiku" || c.AnalyseModel != "haiku" || c.ModelName(c.PrecleanModel) != "haiku" {
		t.Errorf("claude: %+v", c)
	}
	if got, want := c.PrecleanCall().Argv, PrecleanArgs("haiku", "low", 0.25); !slices.Equal(got, want) {
		t.Errorf("claude pre-clean argv %q", got)
	}
	if got, want := c.AnalyseCall().Argv, AnalyseArgs("haiku", "medium", 0.25); !slices.Equal(got, want) {
		t.Errorf("claude analyse argv %q", got)
	}
	if in := []byte(`{"x":1}`); string(c.PrecleanCall().Stdin(in)) != string(in) {
		t.Error("claude's stdin is not the input")
	}
	if c.CacheKey("h") != CacheKey("h", "haiku", "low") {
		t.Error("claude's cache key changed")
	}
	if cfg.Learner("").Agent != harness.Claude {
		t.Error("no agent: not Claude")
	}

	a := cfg.Learner(harness.Antigravity)
	argv := a.PrecleanCall().Argv
	if argv[0] != "agy" || slices.Contains(argv, "--model") || slices.Contains(argv, "--dangerously-skip-permissions") ||
		slices.Contains(argv, "-p") || slices.Contains(argv, "--max-budget-usd") {
		t.Errorf("agy argv %q", argv)
	}
	for _, pair := range [][2]string{{"--output-format", "json"}, {"--json-schema", PrecleanSchema}, {"--settings", AgySettings}, {"--effort", "low"}} {
		if i := slices.Index(argv, pair[0]); i < 0 || i+1 >= len(argv) || argv[i+1] != pair[1] {
			t.Errorf("agy argv lacks %s %s: %q", pair[0], pair[1], argv)
		}
	}
	if !slices.Contains(argv, "--disable-slash-commands") {
		t.Errorf("agy argv %q", argv)
	}
	var s map[string]any
	if json.Unmarshal([]byte(AgySettings), &s) != nil || s["toolPermission"] != "strict" || s["agentMode"] != "" {
		t.Errorf("settings %s", AgySettings)
	}
	if got := a.AnalyseCall().Argv; !slices.Contains(got, AnalyseSchema) || !slices.Contains(got, "medium") {
		t.Errorf("agy analyse argv %q", got)
	}
	in := string(a.PrecleanCall().Stdin([]byte(`{"task":{}}`)))
	if !strings.HasPrefix(in, precleanPromptV2) || !strings.HasSuffix(in, "to the end of this message:\n{\"task\":{}}\n") {
		t.Errorf("agy stdin:\n%s", in)
	}
	if !strings.HasPrefix(string(a.AnalyseCall().Stdin(nil)), analysePromptV1) {
		t.Error("agy analyse stdin has not its prompt")
	}
	if a.ModelName("") != "agy's default model" || a.ModelName("gemini-3-flash") != "agy gemini-3-flash" {
		t.Errorf("names %q %q", a.ModelName(""), a.ModelName("gemini-3-flash"))
	}
	if a.CacheKey("h") == c.CacheKey("h") {
		t.Error("agy and claude share cache keys")
	}
	cfg.AgyPrecleanModel, cfg.AgyAnalyseModel = "gemini-3-flash", "gemini-3-pro"
	a2 := cfg.Learner(harness.Antigravity)
	if a2.CacheKey("h") == a.CacheKey("h") {
		t.Error("the agy model is not in the cache key")
	}
	if got := a2.PrecleanCall().Argv; !slices.Contains(got, "gemini-3-flash") || !slices.Contains(a2.AnalyseCall().Argv, "gemini-3-pro") {
		t.Errorf("agy models not passed: %q", got)
	}
}

// TestReadAgy: agy's JSON result, in the forms readAgy takes, and plain
// stdout; its errors.
func TestReadAgy(t *testing.T) {
	occ := `{"occurrences":[{"source":{"type":"note","index":0},"quote":"write no prose","text":"No prose","strength":"strong","polarity":"reinforce"}]}`
	str := func(s string) string { b, _ := json.Marshal(s); return string(b) }
	call := Defaults().Learner(harness.Antigravity).PrecleanCall()
	for name, out := range map[string]string{
		"response":            `{"conversation_id":"c1","status":"SUCCESS","response":` + str("Here:\n```json\n"+occ+"\n```") + `,"usage":{"input_tokens":10},"num_turns":1}`,
		"result":              `{"status":"SUCCESS","result":` + str(occ) + `}`,
		"text":                `{"conversation_id":"c1","text":` + str(occ) + `}`,
		"structured":          `{"status":"SUCCESS","response":"done","structured_output":` + occ + `}`,
		"structured string":   `{"status":"SUCCESS","structured_output":` + str(occ) + `}`,
		"response object":     `{"status":"SUCCESS","response":` + occ + `}`,
		"warnings before":     "agy: warning: something\n" + `{"status":"SUCCESS","response":` + str(occ) + "}\n",
		"pretty":              "{\n  \"status\": \"SUCCESS\",\n  \"response\": " + str(occ) + "\n}\n",
		"plain text":          "Sure.\n" + occ + "\n",
		"plain answer object": occ,
	} {
		res, err := call.ParsePreclean([]byte(out))
		if err != nil || len(res.Occurrences) != 1 || res.Occurrences[0].Quote != "write no prose" || res.CostUSD != 0 {
			t.Errorf("%s: %+v %v", name, res, err)
		}
	}
	res, _ := call.ParsePreclean([]byte(`{"status":"SUCCESS","response":` + str(occ) + `,"usage":{"total_tokens":7}}`))
	if string(res.Usage) != `{"total_tokens":7}` {
		t.Errorf("usage %s", res.Usage)
	}
	for name, c := range map[string]struct{ out, err string }{
		// What agy 1.x prints when it cannot log in (seen).
		"login": {`{"conversation_id":"","status":"ERROR","response":"","error":"authentication failed or timed out","duration_seconds":0,"num_turns":0,"usage":{"input_tokens":0},"finished_reason":"error"}`,
			"agy: authentication failed or timed out"},
		"timeout":     {`{"status":"SUCCESS","response":"{\"occ","finished_reason":"print_timeout"}`, "agy: the turn ended early (print_timeout)"},
		"is_error":    {`{"is_error":true,"result":"Rate limited"}`, "agy: Rate limited"},
		"bare error":  {`{"status":"ERROR"}`, "agy: status ERROR"},
		"error only":  {`{"error":"quota exceeded"}`, "agy: quota exceeded"},
		"no answer":   {`{"status":"SUCCESS","response":""}`, "no answer in agy's output"},
		"prose":       {`{"status":"SUCCESS","response":"I found nothing."}`, `no {"occurrences": [...]} in the answer: I found nothing.`},
		"plain prose": {"I found nothing.\n", `no {"occurrences": [...]} in the answer`},
		"empty":       {"", `no {"occurrences": [...]} in the answer`},
	} {
		_, err := call.ParsePreclean([]byte(c.out))
		if err == nil || !strings.Contains(err.Error(), c.err) {
			t.Errorf("%s: %v, want %q", name, err, c.err)
		}
		var re *ResultError
		if strings.HasPrefix(c.err, "agy: ") != errors.As(err, &re) {
			t.Errorf("%s: %v: result error %v", name, err, re)
		}
	}
	ans, cost, err := Defaults().Learner(harness.Antigravity).AnalyseCall().ParseAnalyse(
		[]byte(`{"status":"SUCCESS","response":` + str(`{"assignments":[{"index":0,"new":"np"}],"new_learnings":[{"label":"np","text":"No prose"}]}`) + `}`))
	if err != nil || cost != 0 || len(ans.Assignments) != 1 || len(ans.NewLearnings) != 1 {
		t.Errorf("analyse: %+v %v %v", ans, cost, err)
	}
	// Claude's errors are result errors too.
	if _, err := (Call{}).ParsePreclean([]byte(`{"type":"result","is_error":true,"result":"Not logged in"}`)); !errors.As(err, new(*ResultError)) || err.Error() != "claude: Not logged in" {
		t.Errorf("claude: %v", err)
	}
}
