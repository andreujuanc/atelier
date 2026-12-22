package harness

import (
	"reflect"
	"strings"
	"testing"
)

// TestCheckSettings: what atl applies passes; a model over lines, an empty
// argument, the options that pick the conversation, print or the model,
// or that would turn off atl's hooks (Claude Code's --settings,
// --setting-sources, --bare and --safe-mode; agy may still use its
// --settings) (one dash or two, the value joined or not), a variable that
// would do so too or that atl sets itself,
// a secret (any harness's login, a known credential, a name that says
// so), the harness's own AuthEnv, or no variable name at all is refused,
// naming the setting. Another harness's AuthEnv that is no secret, and
// names that only look close to a secret's, pass.
func TestCheckSettings(t *testing.T) {
	c, a := MustGet(Claude), MustGet(Antigravity)
	for _, k := range []struct {
		h    Harness
		s    Settings
		want string // "" passes
	}{
		{c, Settings{}, ""},
		{c, Settings{Model: "opus", Args: []string{"--verbose", "--append-system-prompt", "be brief", "-x"},
			Env: map[string]string{"DISABLE_TELEMETRY": "1", "_x": ""}}, ""},
		{a, Settings{Model: "gemini-3-pro", Args: []string{"--mode", "plan", "--sandbox"}}, ""},
		{c, Settings{Model: "a\nb"}, "model: one line"},
		{c, Settings{Args: []string{""}}, "args: \"\": empty"},
		{c, Settings{Args: []string{"--model", "x"}}, "args: --model: set the model with model, not in args"},
		{a, Settings{Args: []string{"-model=x"}}, "args: -model=x: set the model with model"},
		{c, Settings{Args: []string{"--resume=x"}}, "args: --resume=x: atl runs Claude Code's sessions itself"},
		{c, Settings{Args: []string{"-c"}}, "args: -c: atl runs Claude Code's sessions itself"},
		{a, Settings{Args: []string{"--r", "x"}}, "args: --r: atl runs Antigravity's sessions itself"}, // agy takes one dash or two
		{c, Settings{Args: []string{"-p"}}, "args: -p"},
		{c, Settings{Args: []string{"--print"}}, "args: --print"},
		{c, Settings{Args: []string{"--fork-session"}}, "args: --fork-session"},
		{c, Settings{Args: []string{"--from-pr=12"}}, "args: --from-pr=12"},
		{c, Settings{Args: []string{"--teleport"}}, "args: --teleport"},
		{c, Settings{Args: []string{"--no-session-persistence"}}, "args: --no-session-persistence"},
		{a, Settings{Args: []string{"-prompt", "x"}}, "args: -prompt"},
		{c, Settings{Args: []string{"-cx"}}, ""}, // combined short options are not looked into
		{c, Settings{Args: []string{"--session-id", "u"}}, "args: --session-id"},
		{a, Settings{Args: []string{"--conversation", "x"}}, "args: --conversation"},
		{a, Settings{Args: []string{"-continue"}}, "args: -continue"},
		// Claude Code's --settings (its disableAllHooks) and
		// --setting-sources (without project) would turn off atl's hooks;
		// agy's --settings is not reserved.
		{c, Settings{Args: []string{"--settings", `{"disableAllHooks":true}`}},
			"args: --settings: would turn off atl's hooks in Claude Code's sessions (task state, the ro guard)"},
		{c, Settings{Args: []string{"--settings={}"}}, "args: --settings={}: would turn off atl's hooks"},
		{c, Settings{Args: []string{"-settings", "x"}}, "args: -settings: would turn off atl's hooks"},
		{c, Settings{Args: []string{"--setting-sources=user"}}, "args: --setting-sources=user: would turn off atl's hooks"},
		{c, Settings{Args: []string{"--setting-sources", "user"}}, "args: --setting-sources: would turn off atl's hooks"},
		{c, Settings{Args: []string{"--bare"}}, "args: --bare: would turn off atl's hooks"},
		{c, Settings{Args: []string{"--safe-mode"}}, "args: --safe-mode: would turn off atl's hooks"},
		{c, Settings{Env: map[string]string{"CLAUDE_CODE_SIMPLE": "1"}}, "env.CLAUDE_CODE_SIMPLE: would turn off atl's hooks"},
		{c, Settings{Env: map[string]string{"CLAUDE_CODE_SAFE_MODE": "1"}}, "env.CLAUDE_CODE_SAFE_MODE: would turn off atl's hooks"},
		{a, Settings{Args: []string{"--settings", "{}"}}, ""},
		{c, Settings{Args: []string{"--append-system-prompt", "settings"}}, ""},
		// A value that happens to be a reserved name is no option.
		{c, Settings{Args: []string{"--append-system-prompt", "resume"}}, ""},
		{c, Settings{Env: map[string]string{"ATL_TASK": "x"}}, "env.ATL_TASK: atl sets it itself"},
		{c, Settings{Env: map[string]string{"HOME": "/x"}}, "env.HOME: atl sets it itself"},
		{c, Settings{Env: map[string]string{"CLAUDE_CONFIG_DIR": "/x"}}, "env.CLAUDE_CONFIG_DIR: atl sets it itself"},
		{a, Settings{Env: map[string]string{"AGY_CLI_DISABLE_AUTO_UPDATE": "false"}}, "env.AGY_CLI_DISABLE_AUTO_UPDATE: atl sets it itself for Antigravity"},
		{c, Settings{Env: map[string]string{"ANTHROPIC_API_KEY": "sk"}},
			"env.ANTHROPIC_API_KEY: part of Claude Code's login, and atelier.toml never holds secrets: log in with `atl harness login claude`, or set $ANTHROPIC_API_KEY where atl runs"},
		// Any harness's: a secret is one whichever table it is in.
		{c, Settings{Env: map[string]string{"GEMINI_API_KEY": "k"}}, "env.GEMINI_API_KEY: part of Antigravity's login"},
		{a, Settings{Env: map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "k"}}, "env.CLAUDE_CODE_OAUTH_TOKEN: part of Claude Code's login"},
		// The harness's own AuthEnv that is no secret: atl passes it from
		// its environment. Another harness's is a setting (Claude Code on
		// Vertex AI).
		{a, Settings{Env: map[string]string{"GOOGLE_CLOUD_LOCATION": "us-east1"}},
			"env.GOOGLE_CLOUD_LOCATION: atl passes it to Antigravity by name from where atl runs: set $GOOGLE_CLOUD_LOCATION there"},
		{c, Settings{Env: map[string]string{"GOOGLE_CLOUD_LOCATION": "us-east1", "CLAUDE_CODE_USE_VERTEX": "1"}}, ""},
		{c, Settings{Env: map[string]string{"DOCKER_CONFIG": "/x"}}, "env.DOCKER_CONFIG: atl sets it itself"},
		{c, Settings{Env: map[string]string{"WAYLAND_DISPLAY": "w"}}, "env.WAYLAND_DISPLAY: atl sets it itself"},
		{c, Settings{Env: map[string]string{"1X": "k"}}, "env.1X: not a variable name"},
		{c, Settings{Env: map[string]string{"A-B": "k"}}, "env.A-B: not a variable name"},
	} {
		err := CheckSettings(k.h, k.s)
		switch {
		case k.want == "" && err != nil:
			t.Errorf("%s %+v: %v", k.h.Name(), k.s, err)
		case k.want != "" && (err == nil || !strings.Contains(err.Error(), k.want)):
			t.Errorf("%s %+v: %v, want %q", k.h.Name(), k.s, err, k.want)
		}
	}
}

// TestSplitArgs: a line splits as a shell would split it, and QuoteArgs
// joins arguments into a line that splits back into them.
func TestSplitArgs(t *testing.T) {
	for line, want := range map[string][]string{
		"":                                  nil,
		"  --verbose   -x ":                 {"--verbose", "-x"},
		`--append-system-prompt 'be brief'`: {"--append-system-prompt", "be brief"},
		`a"b c"d 'e'\ f ''`:                 {"ab cd", "e f", ""},
		`"\"\\\$x\n"`:                       {`"\$x\n`},
		`'it''s'`:                           {"its"},
	} {
		got, err := SplitArgs(line)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("SplitArgs(%q) = %q, %v; want %q", line, got, err, want)
		}
	}
	for _, bad := range []string{`'a`, `"a`, `a\`} {
		if _, err := SplitArgs(bad); err == nil {
			t.Errorf("SplitArgs(%q): no error", bad)
		}
	}
	args := []string{"--verbose", "be brief", "it's", "", "$HOME", "a=b,c:d/e", "tab\there"}
	line := QuoteArgs(args)
	if got, err := SplitArgs(line); err != nil || !reflect.DeepEqual(got, args) {
		t.Errorf("QuoteArgs %q splits into %q, %v", line, got, err)
	}
	if line != `--verbose 'be brief' 'it'\''s' '' '$HOME' a=b,c:d/e 'tab	here'` {
		t.Errorf("QuoteArgs = %s", line)
	}
}

// TestIsSecret: well-known credentials and names ending as a credential's
// do are secrets; settings whose names merely mention tokens or keys are
// not.
func TestIsSecret(t *testing.T) {
	for k, want := range map[string]bool{
		"ANTHROPIC_AUTH_TOKEN":          true,
		"AWS_BEARER_TOKEN_BEDROCK":      true,
		"AWS_SECRET_ACCESS_KEY":         true,
		"AWS_SESSION_TOKEN":             true,
		"GOOGLE_API_KEY":                true,
		"OPENAI_API_KEY":                true,
		"API_KEY":                       true,
		"GITHUB_ACCESS_TOKEN":           true,
		"MY_SECRET":                     true,
		"DJANGO_SECRET_KEY":             true,
		"DB_PASSWORD":                   true,
		"FOO_AUTH_TOKEN":                true,
		"MAX_THINKING_TOKENS":           false,
		"CLAUDE_CODE_MAX_OUTPUT_TOKENS": false,
		"CLAUDE_CODE_USE_VERTEX":        false,
		"ANTHROPIC_MODEL":               false,
		"KEYBOARD_LAYOUT":               false,
		"SECRETARY":                     false,
		"API_KEY_HELPER_TTL_MS":         false,
		"PASSWORDLESS":                  false,
	} {
		if got := isSecret(k); got != want {
			t.Errorf("isSecret(%s) = %v, want %v", k, got, want)
		}
	}
}
