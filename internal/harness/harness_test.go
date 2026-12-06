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
	cases := []struct {
		h      Harness
		ro     []string
		resume string
		want   []string
	}{
		{c, nil, "", []string{"claude"}},
		{c, []string{"/r/a", "/r/b"}, "", []string{"claude", "--add-dir", "/r/a", "--add-dir", "/r/b"}},
		{c, []string{"/r/a"}, "abc", []string{"claude", "--resume=abc", "--add-dir", "/r/a"}},
		// A stored id that looks like an option stays the value of --resume.
		{c, nil, "--settings=x", []string{"claude", "--resume=--settings=x"}},
		{c, []string{"/r/a"}, "--dangerously-skip-permissions", []string{"claude", "--resume=--dangerously-skip-permissions", "--add-dir", "/r/a"}},
		{a, nil, "", []string{"agy"}},
		{a, []string{"/r/a"}, "", []string{"agy", "--add-dir", "/r/a"}},
		{a, []string{"/r/a", "/r/b"}, "conv-1", []string{"agy", "--resume", "conv-1", "--add-dir", "/r/a", "--add-dir", "/r/b"}},
	}
	for _, k := range cases {
		if got := k.h.Argv(k.ro, k.resume); !reflect.DeepEqual(got, k.want) {
			t.Errorf("%s.Argv(%v, %q) = %v, want %v", k.h.Name(), k.ro, k.resume, got, k.want)
		}
	}
}

func TestSelect(t *testing.T) {
	both := []Name{Claude, Antigravity}
	cases := []struct {
		explicit, preferred string
		available           []Name
		want                Name
		err                 string // substring; "" → success
		choice              bool
	}{
		{"", "", []Name{Claude}, Claude, "", false},
		{"", "", []Name{Antigravity}, Antigravity, "", false},
		{"", "", nil, "", "no agent harness found (looked for: claude, agy)", false},
		{"", "", both, "", "", true},
		{"agy", "", both, Antigravity, "", false},
		{"claude-code", "antigravity", both, Claude, "", false},
		{"", "agy", both, Antigravity, "", false},
		{"", "claude", []Name{Claude}, Claude, "", false},
		// explicit wins over the preference, even when that is missing
		{"claude", "nope", []Name{Claude}, Claude, "", false},
		// not available: an error naming it, no fallback
		{"agy", "", []Name{Claude}, "", "requested harness: agent harness antigravity is not available: agy not found (available: claude)", false},
		{"", "antigravity", []Name{Claude}, "", "harness in atelier.toml", false},
		{"", "claude", nil, "", "available: none", false},
		{"gemini", "", both, "", `unknown agent harness "gemini"`, false},
		{"", "gemini", both, "", `unknown agent harness "gemini"`, false},
	}
	for _, k := range cases {
		h, err := Select(k.explicit, k.preferred, "workspace harness (harness in atelier.toml)", k.available)
		var ce *ChoiceError
		switch {
		case k.choice:
			if !errors.As(err, &ce) || !reflect.DeepEqual(ce.Available, k.available) {
				t.Errorf("Select(%q, %q, %v) = %v, %v; want a ChoiceError", k.explicit, k.preferred, k.available, h, err)
			}
		case k.err != "":
			if err == nil || !strings.Contains(err.Error(), k.err) || errors.As(err, &ce) {
				t.Errorf("Select(%q, %q, %v) = %v, %v; want error %q", k.explicit, k.preferred, k.available, h, err, k.err)
			}
		default:
			if err != nil || h.Name() != k.want {
				t.Errorf("Select(%q, %q, %v) = %v, %v; want %s", k.explicit, k.preferred, k.available, h, err, k.want)
			}
		}
	}
	if _, err := Select("", "", "", nil); !errors.Is(err, ErrNone) {
		t.Errorf("none: %v", err)
	}
	if _, err := Select("agy", "", "", []Name{Claude}); !errors.Is(err, ErrNotAvailable) {
		t.Errorf("not available: %v", err)
	}
}

func TestChoiceErrorText(t *testing.T) {
	msg := (&ChoiceError{Available: []Name{Claude, Antigravity}, Workspace: true}).Error()
	for _, want := range []string{"--harness", `set harness = "<name>" in atelier.toml`, "1. claude", "2. antigravity"} {
		if !strings.Contains(msg, want) {
			t.Errorf("ChoiceError %q lacks %q", msg, want)
		}
	}
	// Without a workspace there is no atelier.toml to set.
	msg = (&ChoiceError{Available: []Name{Claude, Antigravity}}).Error()
	if !strings.Contains(msg, "set $ATL_HARNESS=<name>") || strings.Contains(msg, "atelier.toml") {
		t.Errorf("ChoiceError without a workspace: %q", msg)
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
