package gen

import (
	"bytes"
	"errors"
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
	root := map[string]any{}
	data, err := d.ReadFile(AgyHooksRel, maxSettings)
	switch {
	case errors.Is(err, os.ErrNotExist) || errors.Is(err, nofollow.ErrSymlink) ||
		errors.Is(err, nofollow.ErrNotRegular) || errors.Is(err, nofollow.ErrTooLarge):
	case err != nil:
		return fmt.Errorf("gen: read %s: %w", AgyHooksRel, err)
	case len(bytes.TrimSpace(data)) == 0:
	default:
		if root, err = ParseJSONObject(data); err != nil {
			if err := d.WriteFile(agyHooksBak, data, 0o644); err != nil {
				return fmt.Errorf("gen: back up invalid %s: %w", AgyHooksRel, err)
			}
			root = map[string]any{}
		}
	}
	root[AgyHooksName] = AgyHooks(atlBin)
	return writeAgyHooksFile(d, root)
}

// RemoveAgyHooks removes atelier's hook definition from
// <taskDir>/.agents/hooks.json: the file when nothing else is left in it,
// then .agents if that is empty. A file without atelier's definition (or
// not a JSON object) is the user's: left exactly as it is. A missing file
// or dir is no error.
func RemoveAgyHooks(taskDir string) error {
	d, err := nofollow.Open(taskDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("gen: %w", err)
	}
	defer d.Close()
	data, err := d.ReadFile(AgyHooksRel, maxSettings)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case errors.Is(err, nofollow.ErrSymlink) || errors.Is(err, nofollow.ErrNotRegular) || errors.Is(err, nofollow.ErrTooLarge):
		// Not a file atelier wrote: left alone.
	case err != nil:
		return fmt.Errorf("gen: read %s: %w", AgyHooksRel, err)
	default:
		root, perr := ParseJSONObject(data)
		if _, ours := root[AgyHooksName]; perr != nil || !ours {
			// No definition of atelier's in it: the user's, left as it is
			// (not re-encoded).
			return nil
		}
		delete(root, AgyHooksName)
		if len(root) == 0 {
			if err := d.Remove(AgyHooksRel); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("gen: %w", err)
			}
		} else if err := writeAgyHooksFile(d, root); err != nil {
			return err
		}
	}
	d.Remove(agyHooksBak)
	d.Remove(agyHooksDir) // only if empty
	return nil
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
