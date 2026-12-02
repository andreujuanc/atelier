// Package harness describes the agent CLIs ("harnesses") a task session can
// run in its tmux window: Claude Code and Google's Antigravity CLI. See
// docs/harness.md.
//
// Harness-specific file generation, config dirs and hook input live where
// they always have (internal/gen, internal/app, internal/hook), switched on
// the harness name; the interface here stays small.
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
	// Binary is the command looked for on PATH ("claude", "agy").
	Binary() string
	// Argv is the command line of a window running the harness, resuming
	// the conversation resumeID if not "", with access to the ro repos
	// roPaths.
	Argv(roPaths []string, resumeID string) []string
	// InstructionsFile is the file in the task dir the harness reads its
	// instructions from ("CLAUDE.md", "AGENTS.md").
	InstructionsFile() string
	// WindowPrefix is the prefix of the tmux window names of its sessions
	// ("claude", "agy").
	WindowPrefix() string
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

// Product is harness n's product name: "Claude Code", "Antigravity"
// (aliases accepted); an unknown n as it is.
func Product(n Name) string {
	h, err := Get(string(n))
	if err != nil {
		return string(n)
	}
	switch h.Name() {
	case Claude:
		return "Claude Code"
	case Antigravity:
		return "Antigravity"
	}
	return string(n)
}

// Label is how a person sees harness n: its product name and binary, e.g.
// "Claude Code (claude)", "Antigravity (agy)"; an unknown n as it is.
func Label(n Name) string {
	h, err := Get(string(n))
	if err != nil {
		return string(n)
	}
	return Product(n) + " (" + h.Binary() + ")"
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

func (claude) Name() Name               { return Claude }
func (claude) Binary() string           { return "claude" }
func (claude) InstructionsFile() string { return "CLAUDE.md" }
func (claude) WindowPrefix() string     { return "claude" }

// Argv is ["claude", ("--resume=" + id)?, "--add-dir", p...]. The id is
// joined to --resume, whose value is optional: a separate one that starts
// with "-" (the id comes from a hook, so from the task) would be a claude
// option.
func (claude) Argv(roPaths []string, resumeID string) []string {
	argv := []string{"claude"}
	if resumeID != "" {
		argv = append(argv, "--resume="+resumeID)
	}
	for _, p := range roPaths {
		argv = append(argv, "--add-dir", p)
	}
	return argv
}

// antigravity is Google's Antigravity CLI (agy).
type antigravity struct{}

func (antigravity) Name() Name               { return Antigravity }
func (antigravity) Binary() string           { return "agy" }
func (antigravity) InstructionsFile() string { return "AGENTS.md" }
func (antigravity) WindowPrefix() string     { return "agy" }

// Argv is ["agy", ("--resume", id)?, "--add-dir", p...].
func (antigravity) Argv(roPaths []string, resumeID string) []string {
	argv := []string{"agy"}
	if resumeID != "" {
		argv = append(argv, "--resume", resumeID)
	}
	for _, p := range roPaths {
		argv = append(argv, "--add-dir", p)
	}
	return argv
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
