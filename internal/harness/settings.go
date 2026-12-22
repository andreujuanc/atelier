package harness

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// Settings are a harness's settings, the keys of its [harnesses.<name>]
// table in atelier.toml (docs/harness.md). They apply when a session
// launches, new or resumed: Model and Args through Harness.Argv, Env added
// to the session's environment (its container's, or its window's with the
// sandbox off). No image rebuild is needed. The zero value is none.
type Settings struct {
	// Model is the model its sessions use, passed as --model=<Model> (""
	// for the harness's own choice).
	Model string `toml:"model,omitempty"`
	// Args are more arguments for its command line, after atl's own and
	// the model's (Harness.Argv).
	Args []string `toml:"args,omitempty"`
	// Env are variables added to its sessions' environment: plain
	// settings, never secrets (CheckSettings).
	Env map[string]string `toml:"env,omitempty"`
}

// Equal reports whether s and o set the same (an empty list or table is
// none).
func (s Settings) Equal(o Settings) bool {
	return s.Model == o.Model && slices.Equal(s.Args, o.Args) && maps.Equal(s.Env, o.Env)
}

// IsZero reports whether s sets nothing.
func (s Settings) IsZero() bool { return s.Equal(Settings{}) }

// withSettings appends s's model and args to argv, a harness's binary
// and atl's own options (Harness.Argv).
func withSettings(argv []string, s Settings) []string {
	if s.Model != "" {
		argv = append(argv, "--model="+s.Model)
	}
	return append(argv, s.Args...)
}

// envName is what CheckSettings takes as a variable's name.
var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// reservedEnv are the variables atl sets itself in a session's
// environment or its container, or that the window and the harness need
// as atl leaves them: Settings.Env may not set them (CheckSettings), nor
// any ATL_* or DOCKER_* variable (the sandbox's docker gate), nor what a
// harness's ContainerEnv sets.
var reservedEnv = []string{"HOME", "PATH", "SHELL", "TERM", "CLAUDE_CONFIG_DIR", "COMPOSE_PROJECT_NAME",
	"GIT_CONFIG_GLOBAL", "WAYLAND_DISPLAY"}

// secretEnv are well-known credentials no harness's LoginEnv has, and
// secretSuffixes the endings of a name that says it holds one:
// Settings.Env may not set them (atelier.toml never holds secrets). The
// suffixes are conservative: MAX_THINKING_TOKENS is a setting.
var (
	secretEnv = []string{"ANTHROPIC_AUTH_TOKEN", "AWS_BEARER_TOKEN_BEDROCK", "AWS_SECRET_ACCESS_KEY",
		"AWS_SESSION_TOKEN", "GOOGLE_API_KEY"}
	secretSuffixes = []string{"_API_KEY", "_AUTH_TOKEN", "_SECRET", "_SECRET_KEY", "_PASSWORD", "_ACCESS_TOKEN"}
)

// hookArgs are the options in a harness's ReservedArgs that would turn
// off the hooks atl gives its sessions (task state, the ro guard): Claude
// Code's --settings, --setting-sources, --bare and --safe-mode.
// CheckSettings says so, rather than that atl runs the sessions itself.
// hookEnv are the variables that do what the last two do.
var (
	hookArgs = []string{"settings", "setting-sources", "bare", "safe-mode"}
	hookEnv  = []string{"CLAUDE_CODE_SIMPLE", "CLAUDE_CODE_SAFE_MODE"}
)

// errHooksOff is why CheckSettings refuses one of hookArgs or hookEnv.
func errHooksOff(h Harness) error {
	return fmt.Errorf("would turn off atl's hooks in %s's sessions (task state, the ro guard)", h.Product())
}

// CheckSettings refuses settings s of harness h that atl will not apply:
// a model that is not one line; an empty argument, or one of
// h.ReservedArgs as an option (one dash or two, as agy takes either; its
// value joined or not; combined short options are not looked into); a
// variable whose name is not one, that atl sets itself (reservedEnv,
// ATL_*, DOCKER_*, a harness's ContainerEnv), that would turn off atl's
// hooks in Claude Code (hookEnv), that is a secret (any
// harness's LoginEnv, secretEnv, secretSuffixes: atelier.toml never holds
// them; atl harness login stores a login, or the environment atl runs in
// has it), or that is one of h's AuthEnv (atl passes those by name from
// its own environment, which a setting would override). Another
// harness's AuthEnv that is not a secret (GOOGLE_CLOUD_LOCATION for
// Claude Code on Vertex AI) is a setting like any other.
// The error, a *SettingError, names the setting (model, args, env.KEY).
func CheckSettings(h Harness, s Settings) error {
	if strings.ContainsFunc(s.Model, unicode.IsControl) {
		return &SettingError{"model", errors.New("one line, no control characters")}
	}
	reserved := h.ReservedArgs()
	for _, a := range s.Args {
		if a == "" || strings.ContainsRune(a, 0) {
			return &SettingError{"args", fmt.Errorf("%q: empty, or has a NUL", a)}
		}
		if !strings.HasPrefix(a, "-") {
			continue
		}
		name, _, _ := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if !slices.Contains(reserved, name) {
			continue
		}
		if name == "model" {
			return &SettingError{"args", fmt.Errorf("%s: set the model with model, not in args", a)}
		}
		if slices.Contains(hookArgs, name) {
			return &SettingError{"args", fmt.Errorf("%s: %w", a, errHooksOff(h))}
		}
		return &SettingError{"args", fmt.Errorf("%s: atl runs %s's sessions itself: interactive, in a new conversation or the session's own on a resume",
			a, h.Product())}
	}
	for _, k := range slices.Sorted(maps.Keys(s.Env)) {
		if err := checkEnv(h, k); err != nil {
			return &SettingError{"env." + k, err}
		}
		if strings.ContainsRune(s.Env[k], 0) {
			return &SettingError{"env." + k, errors.New("the value has a NUL")}
		}
	}
	return nil
}

// SettingError is CheckSettings' refusal of one setting.
type SettingError struct {
	// Setting is the setting refused, as atl harness config names it
	// (and --unset removes it): model, args or env.KEY.
	Setting string
	Err     error
}

func (e *SettingError) Error() string { return e.Setting + ": " + e.Err.Error() }
func (e *SettingError) Unwrap() error { return e.Err }

// checkEnv refuses a variable Settings.Env of harness h may not set
// (CheckSettings).
func checkEnv(h Harness, k string) error {
	if !envName.MatchString(k) {
		return errors.New("not a variable name (letters, digits and _, not starting with a digit)")
	}
	if strings.HasPrefix(k, "ATL_") || strings.HasPrefix(k, "DOCKER_") || slices.Contains(reservedEnv, k) {
		return errors.New("atl sets it itself")
	}
	if h.Name() == Claude && slices.Contains(hookEnv, k) {
		return errHooksOff(h)
	}
	for _, o := range all {
		if _, ok := o.ContainerEnv()[k]; ok {
			return fmt.Errorf("atl sets it itself for %s", o.Product())
		}
		if slices.Contains(o.LoginEnv(), k) {
			return fmt.Errorf("part of %s's login, and atelier.toml never holds secrets: log in with `atl harness login %s`, or set $%s where atl runs",
				o.Product(), o.Name(), k)
		}
	}
	if isSecret(k) {
		return errors.New("a credential, and atelier.toml never holds secrets")
	}
	if slices.Contains(h.AuthEnv(), k) {
		return fmt.Errorf("atl passes it to %s by name from where atl runs: set $%s there", h.Product(), k)
	}
	return nil
}

// isSecret reports whether variable k holds a credential by its name
// (secretEnv, secretSuffixes).
func isSecret(k string) bool {
	if slices.Contains(secretEnv, k) {
		return true
	}
	return slices.ContainsFunc(secretSuffixes, func(suf string) bool { return strings.HasSuffix("_"+k, suf) })
}

// QuoteArgs joins args into one line a POSIX shell would split back into
// them (SplitArgs): each that needs it in single quotes.
func QuoteArgs(args []string) string {
	out := make([]string, len(args))
	for i, a := range args {
		out[i] = quoteArg(a)
	}
	return strings.Join(out, " ")
}

// safeArg matches an argument no shell character quoting.
var safeArg = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

func quoteArg(a string) string {
	if safeArg.MatchString(a) {
		return a
	}
	return "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
}

// SplitArgs splits line into arguments as a POSIX shell would, without
// expanding anything: blanks separate them; single quotes keep what is
// between them as it is; double quotes too, but for a backslash before
// one of \ " $ `; a backslash outside quotes keeps the character after it.
// An unterminated quote, or a backslash at the end, is an error.
func SplitArgs(line string) ([]string, error) {
	var out []string
	var cur strings.Builder
	in := false // an argument is under way (it may be empty: '')
	rs := []rune(line)
	for i := 0; i < len(rs); i++ {
		switch c := rs[i]; {
		case c == ' ' || c == '\t' || c == '\n':
			if in {
				out = append(out, cur.String())
				cur.Reset()
				in = false
			}
		case c == '\\':
			if i+1 == len(rs) {
				return nil, errors.New("a backslash at the end")
			}
			i++
			cur.WriteRune(rs[i])
			in = true
		case c == '\'':
			j := slices.Index(rs[i+1:], '\'')
			if j < 0 {
				return nil, errors.New("an unterminated single quote")
			}
			cur.WriteString(string(rs[i+1 : i+1+j]))
			i += j + 1
			in = true
		case c == '"':
			i++
			for ; i < len(rs) && rs[i] != '"'; i++ {
				if rs[i] == '\\' && i+1 < len(rs) && strings.ContainsRune("\\\"$`", rs[i+1]) {
					i++
				}
				cur.WriteRune(rs[i])
			}
			if i == len(rs) {
				return nil, errors.New("an unterminated double quote")
			}
			in = true
		default:
			cur.WriteRune(c)
			in = true
		}
	}
	if in {
		out = append(out, cur.String())
	}
	return out, nil
}
