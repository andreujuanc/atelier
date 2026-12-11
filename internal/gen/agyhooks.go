package gen

import (
	"fmt"
	"os"

	"github.com/andreujuanc/atelier/internal/nofollow"
	"github.com/andreujuanc/atelier/internal/textutil"
)

// Antigravity (agy) reads a workspace's hooks from <taskdir>/.agents/hooks.json:
// a JSON object of named hook definitions, each an object of events (see
// docs/harness.md). atelier owns the definition named AgyHooksName.

const (
	// AgyHooksName names atelier's hook definition in hooks.json.
	AgyHooksName = "atelier"
	// AgyHooksRel is Antigravity's workspace hooks file, relative to the
	// task dir.
	AgyHooksRel = ".agents/hooks.json"
	agyHooksDir = ".agents"
	agyHooksBak = ".agents/hooks.json.bak"
	// agyHookTimeout is each hook's timeout in seconds (agy's default): a
	// PreToolUse that times out blocks the tool call.
	agyHookTimeout = 30
)

// agyHookEvents lists the Antigravity hook events atelier installs, in
// order. Tool events take matcher groups; the others a plain list of
// handlers (agy ignores their matcher).
var agyHookEvents = []struct {
	Name    string
	Matcher string // tool events only
	Tool    bool
}{
	{"SessionStart", "", false},
	{"PreInvocation", "", false},
	{"Stop", "", false},
	{"PostToolUse", "*", true},
	// Every tool: the guard lets those through that only read or name no
	// Path (agyReadOnlyTools in package hook), so that a new tool that
	// writes is guarded too.
	{"PreToolUse", "*", true},
}

// AgyHookCommand returns Antigravity's hook command for event: the
// shell-quoted atlBin followed by " hook --harness antigravity <event>".
func AgyHookCommand(atlBin, event string) string {
	return textutil.ShellQuote(atlBin) + " hook --harness antigravity " + event
}

// AgyHooks returns atelier's hook definition (hooks.json's AgyHooksName
// entry) for atlBin.
func AgyHooks(atlBin string) map[string]any {
	def := map[string]any{}
	for _, ev := range agyHookEvents {
		handler := map[string]any{"type": "command", "command": AgyHookCommand(atlBin, ev.Name), "timeout": agyHookTimeout}
		if ev.Tool {
			def[ev.Name] = []any{map[string]any{"matcher": ev.Matcher, "hooks": []any{handler}}}
		} else {
			def[ev.Name] = []any{handler}
		}
	}
	return def
}

// WriteAgyHooks writes <taskDir>/.agents/hooks.json with atelier's hook
// definition (AgyHooks), creating taskDir if needed.
//
// It is safe to re-run, like WriteSettings: if the file exists and is a
// JSON object, every other definition is kept and atelier's is replaced
// (the atl path stays current). A file that is not a JSON object is backed
// up to hooks.json.bak and replaced. The write is atomic, and the task dir
// is reached through package nofollow: a symlink in place of .agents or
// hooks.json is never followed (one in place of hooks.json is replaced).
func WriteAgyHooks(taskDir, atlBin string) error {
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		return fmt.Errorf("gen: create task dir: %w", err)
	}
	d, err := nofollow.Open(taskDir)
	if err != nil {
		return fmt.Errorf("gen: %w", err)
	}
	defer d.Close()
	if err := d.MkdirAll(agyHooksDir, 0o755); err != nil {
		return fmt.Errorf("gen: create %s: %w", agyHooksDir, err)
	}
	root, err := readJSONObjectFile(d, AgyHooksRel, agyHooksBak, AgyHooksRel, ParseJSONObject)
	if err != nil {
		return err
	}
	root[AgyHooksName] = AgyHooks(atlBin)
	return writeAgyHooksFile(d, root)
}

// writeAgyHooksFile writes root to d's .agents/hooks.json.
func writeAgyHooksFile(d *nofollow.Dir, root map[string]any) error {
	data, err := EncodeJSON(root)
	if err != nil {
		return fmt.Errorf("gen: encode %s: %w", AgyHooksRel, err)
	}
	if err := d.WriteFile(AgyHooksRel, data, 0o644); err != nil {
		return fmt.Errorf("gen: write %s: %w", AgyHooksRel, err)
	}
	return nil
}
