// Package harness describes the agent CLIs ("harnesses") a task session can
// run in its tmux window: Claude Code and Google's Antigravity CLI. See
// docs/harness.md.
//
// A Harness says what callers elsewhere need to treat every harness alike
// (list them, label them, build them into the task image, pass their
// credentials and settings into a container, ask their version), so that
// they iterate All instead of naming each one. Harness-specific file
// generation, config dirs and hook input still live where they always have
// (internal/gen, internal/app, internal/hook), switched on the harness
// name: they need atl's paths and state, which this package must not know.
package harness

import (
	"fmt"
	"strings"
)

// Name names a harness: Claude or Antigravity.
type Name string

const (
	Claude      Name = "claude"
	Antigravity Name = "antigravity"
)

// Harness is one agent CLI.
type Harness interface {
	Name() Name
	// Product is its product name, as a person knows it ("Claude Code",
	// "Antigravity").
	Product() string
	// Binary is the command looked for on PATH ("claude", "agy").
	Binary() string
	// Argv is the command line of a window running the harness, resuming
	// the conversation resumeID if not "", with access to the ro repos
	// roPaths and the settings s (its model and args; s.Env is the
	// caller's to add to the environment). atl's own options come first,
	// each complete (none left open for more values: claude's variadic
	// --add-dir is joined to its value), then the model's, then s.Args:
	// nothing in Args can be taken as the value of one of atl's options,
	// nor stop the option parsing before them.
	Argv(s Settings, roPaths []string, resumeID string) []string
	// ReservedArgs are the options Settings.Args may not have (CheckSettings),
	// without their dashes: those that pick or fork the conversation, or
	// keep it from being saved (atl resumes a session's own), that run a
	// prompt and exit (a session is interactive), that would turn off
	// atl's hooks (hookArgs), and the model's (Settings.Model sets it). A
	// fresh slice each call.
	ReservedArgs() []string
	// InstructionsFile is the file in the task dir the harness reads its
	// instructions from ("CLAUDE.md", "AGENTS.md").
	InstructionsFile() string
	// WindowPrefix is the prefix of the tmux window names of its sessions
	// ("claude", "agy").
	WindowPrefix() string
	// BuildArg is the build argument of the task layer
	// (internal/image's task.Dockerfile) that installs it when "1" and
	// leaves it out when "0" ("INSTALL_CLAUDE", "INSTALL_ANTIGRAVITY").
	BuildArg() string
	// VersionArgv is the command line that prints its installed version
	// on its first line (Binary, then the arguments).
	VersionArgv() []string
	// AuthEnv are the variables that authenticate it in a task
	// container, passed there by name from atl's environment. A fresh
	// slice each call.
	AuthEnv() []string
	// LoginEnv are those of AuthEnv any one of which, set, logs it in on
	// its own (the others only go with one of them). A fresh slice each
	// call.
	LoginEnv() []string
	// ContainerEnv is the fixed environment it needs in a container
	// atl makes (a task's, a login's, the learner's); nil for none. A
	// fresh map each call.
	ContainerEnv() map[string]string
}

var all = []Harness{claude{}, antigravity{}}

// aliases maps every accepted input name onto its harness name.
var aliases = map[string]Name{
	"claude":      Claude,
	"claude-code": Claude,
	"antigravity": Antigravity,
	"agy":         Antigravity,
}

// All returns every harness, in a stable order: claude, antigravity.
func All() []Harness {
	return append([]Harness(nil), all...)
}

// names returns the names of every harness, in All's order.
func names() []Name {
	out := make([]Name, len(all))
	for i, h := range all {
		out[i] = h.Name()
	}
	return out
}

// Get returns the harness name names, accepting aliases (claude-code,
// agy) and any case; an unknown name is an error listing the known ones.
func Get(name string) (Harness, error) {
	n, ok := aliases[strings.ToLower(strings.TrimSpace(name))]
	if ok {
		for _, h := range all {
			if h.Name() == n {
				return h, nil
			}
		}
	}
	return nil, fmt.Errorf("unknown agent harness %q (known: %s)", name, joinNames(names()))
}

// MustGet is Get for a name that is known to be a harness (one of the
// Name constants): code that needs a particular harness's description
// (its AuthEnv, say) without an error to handle. Any other name panics.
func MustGet(n Name) Harness {
	h, err := Get(string(n))
	if err != nil {
		panic(err)
	}
	return h
}

// Product is harness n's product name (Harness.Product; aliases
// accepted); an unknown n as it is.
func Product(n Name) string {
	h, err := Get(string(n))
	if err != nil {
		return string(n)
	}
	return h.Product()
}

// Label is how a person sees harness n: its product name and binary, e.g.
// "Claude Code (claude)", "Antigravity (agy)"; an unknown n as it is.
func Label(n Name) string {
	h, err := Get(string(n))
	if err != nil {
		return string(n)
	}
	return h.Product() + " (" + h.Binary() + ")"
}

func joinNames(ns []Name) string {
	s := make([]string, len(ns))
	for i, n := range ns {
		s[i] = string(n)
	}
	return strings.Join(s, ", ")
}

// claude is Claude Code.
type claude struct{}

func (claude) Name() Name                      { return Claude }
func (claude) Product() string                 { return "Claude Code" }
func (claude) Binary() string                  { return "claude" }
func (claude) InstructionsFile() string        { return "CLAUDE.md" }
func (claude) WindowPrefix() string            { return "claude" }
func (claude) BuildArg() string                { return "INSTALL_CLAUDE" }
func (claude) VersionArgv() []string           { return []string{"claude", "--version"} }
func (claude) ContainerEnv() map[string]string { return nil }

// AuthEnv is a token from `claude setup-token` (what `atl harness login
// claude` stores is passed as the first), or an API key. Either logs it in
// (LoginEnv).
func (claude) AuthEnv() []string  { return []string{"CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_API_KEY"} }
func (claude) LoginEnv() []string { return claude{}.AuthEnv() }

// Argv is ["claude", ("--resume=" + id)?, ("--add-dir=" + p)...,
// ("--model=" + s.Model)?, s.Args...]. The id is joined to --resume, whose
// value is optional: a separate one that starts with "-" (the id comes
// from a hook, so from the task) would be a claude option. Each ro repo is
// joined to its --add-dir, which takes any number of values: separate, it
// would take the arguments after it up to the next option too (an arg
// that is not one).
func (claude) Argv(s Settings, roPaths []string, resumeID string) []string {
	argv := []string{"claude"}
	if resumeID != "" {
		argv = append(argv, "--resume="+resumeID)
	}
	for _, p := range roPaths {
		argv = append(argv, "--add-dir="+p)
	}
	return withSettings(argv, s)
}

// ReservedArgs: --resume, --continue (-r, -c), --session-id, --from-pr
// and --teleport pick the conversation, --fork-session forks it,
// --no-session-persistence keeps it from being saved, --print (-p) runs a
// prompt and exits; --settings (its disableAllHooks), --setting-sources
// (without project), --bare and --safe-mode would turn off atl's hooks in
// the task's .claude/settings.json (hookArgs); --model is Settings.Model's.
func (claude) ReservedArgs() []string {
	return []string{"resume", "r", "continue", "c", "session-id", "from-pr", "teleport", "fork-session",
		"no-session-persistence", "print", "p", "settings", "setting-sources", "bare", "safe-mode", "model"}
}

// antigravity is Google's Antigravity CLI (agy).
type antigravity struct{}

func (antigravity) Name() Name               { return Antigravity }
func (antigravity) Product() string          { return "Antigravity" }
func (antigravity) Binary() string           { return "agy" }
func (antigravity) InstructionsFile() string { return "AGENTS.md" }
func (antigravity) WindowPrefix() string     { return "agy" }
func (antigravity) BuildArg() string         { return "INSTALL_ANTIGRAVITY" }
func (antigravity) VersionArgv() []string    { return []string{"agy", "--version"} }

// AuthEnv is a Gemini API key, or Google Application Default Credentials
// (AGY_ADC_AUTH) with their project and location and, for credentials
// from a file, its path (the file itself must be in a [sandbox] mount).
// Those that go with ADC are passed whatever is set, but authenticate
// nothing without $AGY_ADC_AUTH: only the key and AGY_ADC_AUTH are
// LoginEnv. With neither, agy uses the login `atl harness login
// antigravity` stored, else asks for a Google login in its window.
func (antigravity) AuthEnv() []string {
	return []string{"GEMINI_API_KEY", "AGY_ADC_AUTH", "GOOGLE_CLOUD_QUOTA_PROJECT", "GOOGLE_CLOUD_LOCATION",
		"GOOGLE_APPLICATION_CREDENTIALS"}
}
func (antigravity) LoginEnv() []string { return []string{"GEMINI_API_KEY", "AGY_ADC_AUTH"} }

// ContainerEnv is no self-update (the image provides agy), and its login
// in a file in its config dir (a container has no keyring).
func (antigravity) ContainerEnv() map[string]string {
	return map[string]string{
		"AGY_CLI_DISABLE_AUTO_UPDATE":      "true",
		"AGY_CLI_FORCE_FILE_TOKEN_STORAGE": "true",
	}
}

// Argv is ["agy", ("--resume", id)?, ("--add-dir", p)...,
// ("--model=" + s.Model)?, s.Args...]. agy's options take one value each,
// the next argument whatever it is: atl's are complete as they are. agy
// (1.5.25) refuses any positional argument (a prompt goes with -p or -i),
// so its args must all be options and their values.
func (antigravity) Argv(s Settings, roPaths []string, resumeID string) []string {
	argv := []string{"agy"}
	if resumeID != "" {
		argv = append(argv, "--resume", resumeID)
	}
	for _, p := range roPaths {
		argv = append(argv, "--add-dir", p)
	}
	return withSettings(argv, s)
}

// ReservedArgs: --resume, --conversation (-r) and --continue (-c) pick
// the conversation, --print (--prompt, -p) runs a prompt and exits;
// --model is Settings.Model's. agy takes an option with one dash or two.
func (antigravity) ReservedArgs() []string {
	return []string{"resume", "conversation", "r", "continue", "c", "print", "prompt", "p", "model"}
}

// EnvVar is the workspace preference (atelier.toml's harness) as atl's
// environment has it.
const EnvVar = "ATL_HARNESS"

// Of returns the harness a session row names (its harness column): ""
// for a row from before there was a choice, which ran Claude Code
// (model.DefaultHarness).
func Of(name string) (Harness, error) {
	if name == "" {
		return claude{}, nil
	}
	return Get(name)
}

// WindowName is the tmux window name of session id of harness name (as Of
// takes it): <prefix>-<id>, an unknown harness getting Claude Code's
// prefix.
func WindowName(name string, id int64) string {
	prefix := claude{}.WindowPrefix()
	if h, err := Of(name); err == nil {
		prefix = h.WindowPrefix()
	}
	return fmt.Sprintf("%s-%d", prefix, id)
}
