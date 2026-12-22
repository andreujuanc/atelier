package gen

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/andreujuanc/atelier/internal/config"
	"github.com/andreujuanc/atelier/internal/nofollow"
	"github.com/andreujuanc/atelier/internal/textutil"
	"github.com/andreujuanc/atelier/internal/version"
)

// hookEvents lists the Claude Code hook events atelier installs, in order.
// Since, if set, is the first Claude Code version that has the event:
// atelier installs it only for a version known to have it, as an older one
// stops at a settings warning at every start.
var hookEvents = []struct {
	Name    string
	Matcher string
	Since   string
}{
	{Name: "SessionStart"},
	{Name: "UserPromptSubmit"},
	{Name: "Notification"},
	{Name: "Stop"},
	{Name: "StopFailure"},
	{Name: "Interrupt", Since: "2.1.335"},
	{Name: "SessionEnd"},
	{Name: "PreToolUse", Matcher: "Edit|Write|MultiEdit|NotebookEdit"},
	{Name: "PostToolUse"},
	{Name: "PostToolUseFailure"},
	{Name: "PermissionRequest"},
}

// hasEvent reports whether Claude Code claudeVersion ("" unknown) is known
// to have a hook event that came with version since ("" for one every
// supported version has).
func hasEvent(claudeVersion, since string) bool {
	if since == "" {
		return true
	}
	v, ok := version.Parse("v" + claudeVersion)
	first, _ := version.Parse("v" + since)
	return ok && !v.Less(first)
}

// HookCommand returns the hook command for event: the shell-quoted atlBin
// followed by " hook <event>".
func HookCommand(atlBin, event string) string {
	return textutil.ShellQuote(atlBin) + " hook " + event
}

// StatusLineCommand returns atelier's Claude Code status line command: the
// shell-quoted atlBin followed by " statusline".
func StatusLineCommand(atlBin string) string {
	return textutil.ShellQuote(atlBin) + " statusline"
}

// WriteSettings writes <taskDir>/.claude/settings.json with atelier's hooks
// and status line ("statusLine": {"type":"command","command":"<atl> statusline"}).
//
// It is safe to re-run: if the file exists and is valid JSON, every other
// top-level key and every non-atelier hook entry is kept, and existing
// atelier entries are replaced (so there are never duplicates and the atl
// path stays current). A statusLine atelier did not write is left alone;
// atelier's own is updated in place (other keys in it, e.g. padding, are
// kept). If the user's global Claude Code settings define a statusLine
// (see globalStatusLine), atelier's own is not added and an existing one is
// removed, since project settings would override the user's. A file that
// is not a valid settings object is backed up to settings.json.bak and
// replaced. The write is atomic.
//
// claudeVersion is the version of the Claude Code that will read the file
// ("2.1.335"; "" unknown): an event it is not known to have (hookEvents) is
// left out, an entry of atelier's for it removed.
//
// The task dir is the task's to write (a sandboxed task's container has it
// mounted), so it is accessed through package nofollow: a symlink in place
// of .claude, settings.json or settings.json.bak is never followed. A
// settings.json that is a symlink or not a regular file is not read: it is
// replaced as if it were missing.
func WriteSettings(taskDir, atlBin, claudeVersion string) error {
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		return fmt.Errorf("gen: create task dir: %w", err)
	}
	d, err := nofollow.Open(taskDir)
	if err != nil {
		return fmt.Errorf("gen: %w", err)
	}
	defer d.Close()
	root, err := loadSettings(d)
	if err != nil {
		return err
	}
	hooks, _ := root["hooks"].(map[string]any)
	if hooks == nil {
		hooks = map[string]any{}
	}
	for _, ev := range hookEvents {
		if hasEvent(claudeVersion, ev.Since) {
			setAtelierHook(hooks, ev.Name, ev.Matcher, ev.Name, atlBin)
			continue
		}
		groups, _ := hooks[ev.Name].([]any)
		if groups = removeAtelierHooks(groups, ev.Name, atlBin); len(groups) > 0 {
			hooks[ev.Name] = groups
		} else {
			delete(hooks, ev.Name)
		}
	}
	root["hooks"] = hooks
	setStatusLine(root, atlBin, globalStatusLine(config.ClaudeUserSettings()))
	return saveSettings(d, root)
}

// setStatusLine sets root's statusLine to atelier's command unless it holds
// one atelier did not write (see isAtelierStatusLine), which is kept. If
// deferToGlobal is set (the user has a global statusLine), atelier's own
// entry is removed instead of added.
func setStatusLine(root map[string]any, atlBin string, deferToGlobal bool) {
	entry := map[string]any{}
	if cur, ok := root["statusLine"]; ok {
		if !isAtelierStatusLine(cur, atlBin) {
			return
		}
		entry = cur.(map[string]any)
	}
	if deferToGlobal {
		delete(root, "statusLine")
		return
	}
	entry["type"] = "command"
	entry["command"] = StatusLineCommand(atlBin)
	root["statusLine"] = entry
}

// maxGlobalSettings caps how much of the user's global settings file
// globalStatusLine reads; a larger file counts as having no statusLine.
const maxGlobalSettings = 4 << 20

// globalStatusLine reports whether the Claude Code settings file at path
// (the user's global ~/.claude/settings.json) defines a non-null
// statusLine. A missing, unreadable, oversized or unparsable file counts
// as not defining one; errors are deliberately not reported.
func globalStatusLine(path string) bool {
	if path == "" {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxGlobalSettings+1))
	if err != nil || len(data) > maxGlobalSettings {
		return false
	}
	var root map[string]json.RawMessage
	if json.Unmarshal(data, &root) != nil {
		return false
	}
	v, ok := root["statusLine"]
	return ok && string(bytes.TrimSpace(v)) != "null"
}

// isAtelierStatusLine reports whether v is a statusLine object written by
// atelier: a "command" that is "<binary> statusline" with an atl binary (as
// for hook commands, see isAtelierCommand).
func isAtelierStatusLine(v any, atlBin string) bool {
	m, ok := v.(map[string]any)
	if !ok {
		return false
	}
	if typ, ok := m["type"]; ok && typ != "command" {
		return false
	}
	cmd, ok := m["command"].(string)
	return ok && isAtlInvocation(cmd, atlBin, "statusline")
}

// setAtelierHook replaces atelier's `hook <cmdEvent>` entries under the
// Claude Code hook event `event` with one fresh group (with matcher, if
// non-empty), keeping every other entry.
func setAtelierHook(hooks map[string]any, event, matcher, cmdEvent, atlBin string) {
	groups, _ := hooks[event].([]any)
	groups = removeAtelierHooks(groups, cmdEvent, atlBin)
	group := map[string]any{}
	if matcher != "" {
		group["matcher"] = matcher
	}
	group["hooks"] = []any{map[string]any{"type": "command", "command": HookCommand(atlBin, cmdEvent)}}
	hooks[event] = append(groups, group)
}

// settingsRel and settingsBakRel are where loadSettings and saveSettings
// keep the settings, relative to the dir they are given.
const (
	settingsRel    = ".claude/settings.json"
	settingsBakRel = ".claude/settings.json.bak"
)

// maxSettings caps how much of a settings file loadSettings reads; a larger
// file is replaced as if it were not there.
const maxSettings = 4 << 20

// loadSettings creates .claude in d and returns the parsed contents of its
// settings.json ({} if the file is missing or empty). A file that is not a
// valid settings object is backed up to settings.json.bak and treated as
// empty; one that is a symlink, not a regular file, or larger than
// maxSettings is not read and treated as missing.
func loadSettings(d *nofollow.Dir) (map[string]any, error) {
	if err := d.MkdirAll(".claude", 0o755); err != nil {
		return nil, fmt.Errorf("gen: create .claude: %w", err)
	}
	return readJSONObjectFile(d, settingsRel, settingsBakRel, "settings", parseSettings)
}

// readJSONObjectFile returns d's file rel decoded by parse, or {} if the
// file is missing or empty. A file parse rejects is backed up to bak and
// treated as empty; one that is a symlink, not a regular file, or larger
// than maxSettings is not read and treated as missing. what names the file
// in errors.
func readJSONObjectFile(d *nofollow.Dir, rel, bak, what string, parse func([]byte) (map[string]any, error)) (map[string]any, error) {
	data, err := d.ReadFile(rel, maxSettings)
	switch {
	case errors.Is(err, os.ErrNotExist) || errors.Is(err, nofollow.ErrSymlink) ||
		errors.Is(err, nofollow.ErrNotRegular) || errors.Is(err, nofollow.ErrTooLarge):
	case err != nil:
		return nil, fmt.Errorf("gen: read %s: %w", what, err)
	case len(bytes.TrimSpace(data)) == 0:
	default:
		root, err := parse(data)
		if err == nil {
			return root, nil
		}
		if err := d.WriteFile(bak, data, 0o644); err != nil {
			return nil, fmt.Errorf("gen: back up invalid %s: %w", what, err)
		}
	}
	return map[string]any{}, nil
}

// saveSettings writes root as indented JSON to d's .claude/settings.json
// atomically.
func saveSettings(d *nofollow.Dir, root map[string]any) error {
	data, err := EncodeJSON(root)
	if err != nil {
		return fmt.Errorf("gen: encode settings: %w", err)
	}
	if err := d.WriteFile(settingsRel, data, 0o644); err != nil {
		return fmt.Errorf("gen: write settings: %w", err)
	}
	return nil
}

// parseSettings decodes a settings file, requiring a JSON object whose
// "hooks" (if present and not null) is an object of arrays; a null event
// list is dropped. Numbers are kept verbatim.
func parseSettings(data []byte) (map[string]any, error) {
	root, err := ParseJSONObject(data)
	if err != nil {
		return nil, err
	}
	if h, ok := root["hooks"]; ok && h != nil {
		hm, ok := h.(map[string]any)
		if !ok {
			return nil, errors.New(`"hooks" is not an object`)
		}
		for ev, v := range hm {
			switch v.(type) {
			case nil:
				delete(hm, ev) // null: no hooks for the event
			case []any:
			default:
				return nil, fmt.Errorf("hooks.%s is not an array", ev)
			}
		}
	}
	return root, nil
}

// removeAtelierHooks drops atelier's hook entries from an event's matcher
// groups, dropping groups left with no hooks. Everything else is kept as is.
func removeAtelierHooks(groups []any, event, atlBin string) []any {
	out := groups[:0:0]
	for _, g := range groups {
		gm, ok := g.(map[string]any)
		if !ok {
			out = append(out, g)
			continue
		}
		hs, ok := gm["hooks"].([]any)
		if !ok {
			out = append(out, g)
			continue
		}
		kept := hs[:0:0]
		for _, h := range hs {
			if hm, ok := h.(map[string]any); ok {
				if cmd, ok := hm["command"].(string); ok && isAtelierCommand(cmd, event, atlBin) {
					continue
				}
			}
			kept = append(kept, h)
		}
		if len(kept) == 0 && len(hs) > 0 {
			continue
		}
		gm["hooks"] = kept
		out = append(out, gm)
	}
	return out
}

// isAtelierCommand reports whether cmd is an atelier hook command for event:
// "<binary> hook <event>" (nothing else) where the binary word is atlBin (quoted
// or not) or a path whose basename is an atl binary name (see isAtlName),
// so entries written by a renamed or moved binary are recognised too.
func isAtelierCommand(cmd, event, atlBin string) bool {
	return isAtlInvocation(cmd, atlBin, "hook", event)
}

// isAtlInvocation reports whether cmd is "<binary> <args...>" (nothing
// else) where the binary word is atlBin (quoted or not) or a path whose
// basename is an atl binary name (see isAtlName).
func isAtlInvocation(cmd, atlBin string, args ...string) bool {
	cmd = strings.TrimSpace(cmd)
	raw, word := firstWord(cmd)
	if raw == "" || !slices.Equal(strings.Fields(cmd[len(raw):]), args) {
		return false
	}
	return raw == textutil.ShellQuote(atlBin) || word == atlBin || isAtlName(filepath.Base(word))
}

// isAtlName reports whether a binary basename looks like atelier's CLI:
// "atl", or "atl" followed by a non-letter (atl-dev, atl_old, atl2, atl.bak).
// Names like "atlas" are not matched.
func isAtlName(base string) bool {
	if !strings.HasPrefix(base, "atl") {
		return false
	}
	if len(base) == 3 {
		return true
	}
	c := base[3]
	return !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z')
}

// firstWord returns the first shell word of s, both raw and with quoting
// removed (single quotes, double quotes and backslash escapes).
func firstWord(s string) (raw, word string) {
	var b strings.Builder
	i := 0
loop:
	for i < len(s) {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n':
			break loop
		case c == '\'':
			j := strings.IndexByte(s[i+1:], '\'')
			if j < 0 {
				b.WriteString(s[i+1:])
				i = len(s)
				break loop
			}
			b.WriteString(s[i+1 : i+1+j])
			i += j + 2
		case c == '"':
			i++
			for i < len(s) && s[i] != '"' {
				if s[i] == '\\' && i+1 < len(s) && strings.IndexByte("\"\\$`", s[i+1]) >= 0 {
					i++
				}
				b.WriteByte(s[i])
				i++
			}
			i++
		case c == '\\' && i+1 < len(s):
			b.WriteByte(s[i+1])
			i += 2
		default:
			b.WriteByte(c)
			i++
		}
	}
	if i > len(s) {
		i = len(s)
	}
	return s[:i], b.String()
}
