package harness

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestGetAliases(t *testing.T) {
	for in, want := range map[string]Name{
		"claude": Claude, "claude-code": Claude, "Claude": Claude,
		"antigravity": Antigravity, "agy": Antigravity, " AGY ": Antigravity,
	} {
		h, err := Get(in)
		if err != nil || h.Name() != want {
			t.Errorf("Get(%q) = %v, %v; want %s", in, h, err, want)
		}
	}
	for _, in := range []string{"", "gemini", "codex", "claude code"} {
		if _, err := Get(in); err == nil || !strings.Contains(err.Error(), "known: claude, antigravity") {
			t.Errorf("Get(%q) = %v", in, err)
		}
	}
}

func TestAll(t *testing.T) {
	var got []Name
	for _, h := range All() {
		got = append(got, h.Name())
	}
	if !reflect.DeepEqual(got, []Name{Claude, Antigravity}) || !reflect.DeepEqual(names(), got) {
		t.Fatalf("All = %v, names = %v", got, names())
	}
	c, a := All()[0], All()[1]
	if c.Binary() != "claude" || c.InstructionsFile() != "CLAUDE.md" || c.WindowPrefix() != "claude" {
		t.Errorf("claude: %s %s %s", c.Binary(), c.InstructionsFile(), c.WindowPrefix())
	}
	if a.Binary() != "agy" || a.InstructionsFile() != "AGENTS.md" || a.WindowPrefix() != "agy" {
		t.Errorf("antigravity: %s %s %s", a.Binary(), a.InstructionsFile(), a.WindowPrefix())
	}
}

func TestArgv(t *testing.T) {
	c, _ := Get("claude")
	a, _ := Get("agy")
	none := Settings{}
	set := Settings{Model: "opus", Args: []string{"--verbose", "a prompt"}, Env: map[string]string{"X": "1"}}
	cases := []struct {
		h      Harness
		s      Settings
		ro     []string
		resume string
		want   []string
	}{
		{c, none, nil, "", []string{"claude"}},
		{c, none, []string{"/r/a", "/r/b"}, "", []string{"claude", "--add-dir=/r/a", "--add-dir=/r/b"}},
		{c, none, []string{"/r/a"}, "abc", []string{"claude", "--resume=abc", "--add-dir=/r/a"}},
		// A stored id that looks like an option stays the value of --resume.
		{c, none, nil, "--settings=x", []string{"claude", "--resume=--settings=x"}},
		{c, none, []string{"/r/a"}, "--dangerously-skip-permissions", []string{"claude", "--resume=--dangerously-skip-permissions", "--add-dir=/r/a"}},
		// Settings: atl's own options first, then the model, then args
		// (env is not on the command line).
		{c, set, []string{"/r/a"}, "", []string{"claude", "--add-dir=/r/a", "--model=opus", "--verbose", "a prompt"}},
		{c, set, []string{"/r/a"}, "abc", []string{"claude", "--resume=abc", "--add-dir=/r/a", "--model=opus", "--verbose", "a prompt"}},
		{c, Settings{Args: []string{"--x"}}, nil, "", []string{"claude", "--x"}},
		{a, none, nil, "", []string{"agy"}},
		{a, none, []string{"/r/a"}, "", []string{"agy", "--add-dir", "/r/a"}},
		{a, none, []string{"/r/a", "/r/b"}, "conv-1", []string{"agy", "--resume", "conv-1", "--add-dir", "/r/a", "--add-dir", "/r/b"}},
		{a, set, []string{"/r/a"}, "conv-1", []string{"agy", "--resume", "conv-1", "--add-dir", "/r/a", "--model=opus", "--verbose", "a prompt"}},
		{a, Settings{Model: "gemini-3-pro"}, nil, "", []string{"agy", "--model=gemini-3-pro"}},
	}
	for _, k := range cases {
		if got := k.h.Argv(k.s, k.ro, k.resume); !reflect.DeepEqual(got, k.want) {
			t.Errorf("%s.Argv(%+v, %v, %q) = %v, want %v", k.h.Name(), k.s, k.ro, k.resume, got, k.want)
		}
	}
}

func TestSelect(t *testing.T) {
	both := []Name{Claude, Antigravity}
	noLogin := errors.New("run atl harness login")
	agyOut := map[Name]error{Antigravity: noLogin}
	cases := []struct {
		explicit, preferred string
		installed           []Name
		notLoggedIn         map[Name]error
		ask                 bool
		want                Name
		err                 string // substring; "" → success
		choice              *ChoiceError
	}{
		{installed: []Name{Claude}, want: Claude},
		{installed: []Name{Antigravity}, want: Antigravity},
		{err: "no agent harness found (looked for: claude, agy)"},
		{installed: both, choice: &ChoiceError{Available: both}},
		{explicit: "agy", installed: both, want: Antigravity},
		{explicit: "claude-code", preferred: "antigravity", installed: both, want: Claude},
		{preferred: "agy", installed: both, want: Antigravity},
		{preferred: "claude", installed: []Name{Claude}, want: Claude},
		// explicit wins over the preference, even when that is missing
		{explicit: "claude", preferred: "nope", installed: []Name{Claude}, want: Claude},
		// not available: an error naming it, no fallback
		{explicit: "agy", installed: []Name{Claude}, err: "requested harness: agent harness antigravity is not available: agy not found (available: claude)"},
		{preferred: "antigravity", installed: []Name{Claude}, err: "harness in atelier.toml"},
		{preferred: "claude", err: "available: none"},
		{explicit: "gemini", installed: both, err: `unknown agent harness "gemini"`},
		{preferred: "gemini", installed: both, err: `unknown agent harness "gemini"`},

		// Ready is installed and logged in: one ready is taken without
		// asking, the other shown as not ready.
		{installed: both, notLoggedIn: agyOut, want: Claude},
		{installed: both, notLoggedIn: agyOut, ask: true, want: Claude},
		{explicit: "agy", installed: both, notLoggedIn: agyOut, err: "requested harness: agent harness antigravity is not logged in: run atl harness login"},
		{preferred: "agy", installed: both, notLoggedIn: agyOut, err: "(harness in atelier.toml): agent harness antigravity is not logged in"},
		{installed: both, notLoggedIn: map[Name]error{Claude: noLogin, Antigravity: noLogin},
			err: "no agent harness is ready (installed, but not logged in): claude: run atl harness login; antigravity: run atl harness login"},
		{installed: []Name{Claude}, notLoggedIn: map[Name]error{Claude: noLogin}, ask: true, err: "claude: run atl harness login"},

		// A caller that asks gets the choice even with a default, which it
		// preselects; without one, none is preselected.
		{preferred: "agy", installed: both, ask: true, choice: &ChoiceError{Available: both, Default: Antigravity}},
		{installed: both, ask: true, choice: &ChoiceError{Available: both}},
		{preferred: "claude", installed: []Name{Claude}, ask: true, want: Claude},
		{preferred: "claude", installed: []Name{Claude, Antigravity}, notLoggedIn: agyOut, ask: true, want: Claude},
		{installed: []Name{Claude}, ask: true, want: Claude},
		{explicit: "agy", installed: both, ask: true, want: Antigravity},

		// A default merely not ready does not block a caller that asks: the
		// choice, even of one, nothing preselected, the default among Unready.
		// Nobody to ask, an explicit choice, an unknown name or none ready
		// stay errors.
		{preferred: "agy", installed: both, notLoggedIn: agyOut, ask: true,
			choice: &ChoiceError{Available: []Name{Claude}, Unready: []Unready{{Antigravity, WhyNotLoggedIn}}, Unavailable: Antigravity}},
		{preferred: "antigravity", installed: []Name{Claude}, ask: true,
			choice: &ChoiceError{Available: []Name{Claude}, Unready: []Unready{{Antigravity, WhyNotInstalled}}, Unavailable: Antigravity}},
		{preferred: "gemini", installed: both, ask: true, err: `unknown agent harness "gemini"`},
		{preferred: "claude", installed: []Name{Claude}, notLoggedIn: map[Name]error{Claude: noLogin}, ask: true, err: "claude is not logged in: run atl harness login"},
		{explicit: "agy", installed: both, notLoggedIn: agyOut, ask: true, err: "requested harness: agent harness antigravity is not logged in"},
	}
	for _, k := range cases {
		o := Options{Explicit: k.explicit, Preferred: k.preferred, PreferredWhat: "workspace harness (harness in atelier.toml)",
			Installed: k.installed, NotLoggedIn: k.notLoggedIn, Ask: k.ask}
		h, err := Select(o)
		var ce *ChoiceError
		switch {
		case k.choice != nil:
			if !errors.As(err, &ce) || !reflect.DeepEqual(ce, k.choice) {
				t.Errorf("Select(%+v) = %v, %#v; want %#v", o, h, err, k.choice)
			}
		case k.err != "":
			if err == nil || !strings.Contains(err.Error(), k.err) || errors.As(err, &ce) {
				t.Errorf("Select(%+v) = %v, %v; want error %q", o, h, err, k.err)
			}
		default:
			if err != nil || h.Name() != k.want {
				t.Errorf("Select(%+v) = %v, %v; want %s", o, h, err, k.want)
			}
		}
	}
	if _, err := Select(Options{}); !errors.Is(err, ErrNone) {
		t.Errorf("none: %v", err)
	}
	if _, err := Select(Options{Explicit: "agy", Installed: []Name{Claude}}); !errors.Is(err, ErrNotAvailable) {
		t.Errorf("not available: %v", err)
	}
	_, err := Select(Options{Explicit: "agy", Installed: both, NotLoggedIn: agyOut})
	if !errors.Is(err, ErrNotLoggedIn) || !errors.Is(err, noLogin) {
		t.Errorf("not logged in: %v", err)
	}
	if _, err := Select(Options{Installed: []Name{Antigravity}, NotLoggedIn: agyOut}); !errors.Is(err, ErrNotLoggedIn) {
		t.Errorf("none logged in: %v", err)
	}
}

func TestChoiceErrorText(t *testing.T) {
	msg := (&ChoiceError{Available: []Name{Claude, Antigravity}, Workspace: true, Atl: "atl -w me"}).Error()
	for _, want := range []string{"several agent harnesses are ready (claude, antigravity)", "--harness", "set a default with `atl -w me harness default <name>`", "1. claude", "2. antigravity"} {
		if !strings.Contains(msg, want) {
			t.Errorf("ChoiceError %q lacks %q", msg, want)
		}
	}
	// Without a workspace there is no default to set but $ATL_HARNESS.
	msg = (&ChoiceError{Available: []Name{Claude, Antigravity}}).Error()
	if !strings.Contains(msg, "set $ATL_HARNESS=<name>") || strings.Contains(msg, "harness default") {
		t.Errorf("ChoiceError without a workspace: %q", msg)
	}
	// A default not ready is named.
	msg = (&ChoiceError{Available: []Name{Claude}, Unavailable: Antigravity}).Error()
	if !strings.Contains(msg, "the default agent harness antigravity is not ready") || !strings.Contains(msg, "1. claude") {
		t.Errorf("ChoiceError with an unavailable default: %q", msg)
	}
}

func TestLabel(t *testing.T) {
	for n, want := range map[Name]string{Claude: "Claude Code (claude)", Antigravity: "Antigravity (agy)", "agy": "Antigravity (agy)", "x": "x"} {
		if got := Label(n); got != want {
			t.Errorf("Label(%q) = %q, want %q", n, got, want)
		}
	}
}

func TestProduct(t *testing.T) {
	for n, want := range map[Name]string{Claude: "Claude Code", Antigravity: "Antigravity", "claude-code": "Claude Code", "AGY": "Antigravity", "x": "x"} {
		if got := Product(n); got != want {
			t.Errorf("Product(%q) = %q, want %q", n, got, want)
		}
	}
}

func TestOfAndWindowName(t *testing.T) {
	for name, want := range map[string]Name{"": Claude, "claude": Claude, "antigravity": Antigravity} {
		if h, err := Of(name); err != nil || h.Name() != want {
			t.Errorf("Of(%q) = %v, %v; want %s", name, h, err, want)
		}
	}
	if _, err := Of("gemini"); err == nil {
		t.Error(`Of("gemini"): no error`)
	}
	for name, want := range map[string]string{"": "claude-7", "claude": "claude-7", "antigravity": "agy-7", "gemini": "claude-7"} {
		if got := WindowName(name, 7); got != want {
			t.Errorf("WindowName(%q, 7) = %q, want %q", name, got, want)
		}
	}
}

// TestDescriptors pins what callers outside the package build on: the
// task layer's build arguments, the version probe and the variables
// passed into containers (internal/image, internal/app).
func TestDescriptors(t *testing.T) {
	cases := []struct {
		n                 Name
		product, buildArg string
		version           []string
		auth, login       []string
		env               map[string]string
	}{
		{Claude, "Claude Code", "INSTALL_CLAUDE", []string{"claude", "--version"},
			[]string{"CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_API_KEY"}, []string{"CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_API_KEY"}, nil},
		{Antigravity, "Antigravity", "INSTALL_ANTIGRAVITY", []string{"agy", "--version"},
			[]string{"GEMINI_API_KEY", "AGY_ADC_AUTH", "GOOGLE_CLOUD_QUOTA_PROJECT", "GOOGLE_CLOUD_LOCATION", "GOOGLE_APPLICATION_CREDENTIALS"},
			[]string{"GEMINI_API_KEY", "AGY_ADC_AUTH"},
			map[string]string{"AGY_CLI_DISABLE_AUTO_UPDATE": "true", "AGY_CLI_FORCE_FILE_TOKEN_STORAGE": "true"}},
	}
	for _, k := range cases {
		h := MustGet(k.n)
		if h.Product() != k.product || h.BuildArg() != k.buildArg || !reflect.DeepEqual(h.VersionArgv(), k.version) ||
			!reflect.DeepEqual(h.AuthEnv(), k.auth) || !reflect.DeepEqual(h.LoginEnv(), k.login) || !reflect.DeepEqual(h.ContainerEnv(), k.env) {
			t.Errorf("%s: %q %q %v %v %v %v", k.n, h.Product(), h.BuildArg(), h.VersionArgv(), h.AuthEnv(), h.LoginEnv(), h.ContainerEnv())
		}
		if h.VersionArgv()[0] != h.Binary() {
			t.Errorf("%s: VersionArgv %v does not run %s", k.n, h.VersionArgv(), h.Binary())
		}
		for _, v := range h.LoginEnv() {
			if !slices.Contains(h.AuthEnv(), v) {
				t.Errorf("%s: LoginEnv %s is not in AuthEnv", k.n, v)
			}
		}
		// Fresh each call: a caller changing its copy changes nothing here.
		h.AuthEnv()[0] = "x"
		if env := h.ContainerEnv(); env != nil {
			env["x"] = "y"
		}
		if h.AuthEnv()[0] == "x" || h.ContainerEnv()["x"] != "" {
			t.Errorf("%s: AuthEnv or ContainerEnv is shared", k.n)
		}
	}
}

func TestMustGet(t *testing.T) {
	if MustGet("agy").Name() != Antigravity {
		t.Error(`MustGet("agy") is not antigravity`)
	}
	defer func() {
		if recover() == nil {
			t.Error(`MustGet("gemini") did not panic`)
		}
	}()
	MustGet("gemini")
}
