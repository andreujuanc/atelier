package hook

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/andreujuanc/atelier/internal/config"
)

// TestWorkspaceArg: workspaceArg takes every spelling of the workspace
// flag off the arguments, the last one winning, up to "--", and keeps the
// rest (--harness and its value, the event) in order; a -w without its
// value is an error, the rest still without it.
func TestWorkspaceArg(t *testing.T) {
	for _, tc := range []struct {
		args, rest []string
		ws         string
		err        bool
	}{
		{[]string{"SessionStart"}, []string{"SessionStart"}, "", false},
		{[]string{"-w", "a", "SessionStart"}, []string{"SessionStart"}, "a", false},
		{[]string{"-wa", "SessionStart"}, []string{"SessionStart"}, "a", false},
		{[]string{"-w=a", "SessionStart"}, []string{"SessionStart"}, "a", false},
		{[]string{"--workspace", "a", "SessionStart"}, []string{"SessionStart"}, "a", false},
		{[]string{"--workspace=a", "SessionStart"}, []string{"SessionStart"}, "a", false},
		{[]string{"-w", "a", "--harness", "antigravity", "-w", "b", "PreToolUse"}, []string{"--harness", "antigravity", "PreToolUse"}, "b", false},
		{[]string{"--harness=antigravity", "PreToolUse", "--workspace=/x/y"}, []string{"--harness=antigravity", "PreToolUse"}, "/x/y", false},
		{[]string{"-w", "a", "--", "-w", "b"}, []string{"--", "-w", "b"}, "a", false},
		{[]string{"--workspace="}, nil, "", false},
		{[]string{"-w"}, nil, "", true},
		{[]string{"PreToolUse", "--workspace"}, []string{"PreToolUse"}, "", true},
	} {
		ws, rest, err := workspaceArg(tc.args)
		if !slices.Equal(rest, tc.rest) || ws != tc.ws || (err != nil) != tc.err {
			t.Errorf("%q: %q, %q, %v; want %q, %q, error %v", tc.args, ws, rest, err, tc.ws, tc.rest, tc.err)
		}
	}
}

// TestSetWorkspace: setWorkspace sets $ATL_WORKSPACE, and its undo
// restores it, set or unset; an empty value changes nothing.
func TestSetWorkspace(t *testing.T) {
	t.Setenv("ATL_WORKSPACE", "before")
	undo := setWorkspace("a")
	if got := os.Getenv("ATL_WORKSPACE"); got != "a" {
		t.Errorf("$ATL_WORKSPACE = %q, want a", got)
	}
	undo()
	if got := os.Getenv("ATL_WORKSPACE"); got != "before" {
		t.Errorf("after undo: $ATL_WORKSPACE = %q, want before", got)
	}
	setWorkspace("")()
	if got := os.Getenv("ATL_WORKSPACE"); got != "before" {
		t.Errorf("empty value: $ATL_WORKSPACE = %q, want before", got)
	}
	os.Unsetenv("ATL_WORKSPACE")
	setWorkspace("a")()
	if v, ok := os.LookupEnv("ATL_WORKSPACE"); ok {
		t.Errorf("undo set $ATL_WORKSPACE=%q, want it unset", v)
	}
}

// TestHookWorkspaceArg: `atl hook -w ws <event>` and `atl statusline -w
// ws`, which main.go's fast path hands to Main and StatusLineMain as they
// are (and cobra, for `atl -w ws hook <event>`, too), run in the workspace
// -w names, by path or by name, with the event after the flag, not "-w";
// $ATL_WORKSPACE is restored after the run. A -w without its value is
// logged where the hook would log without it and exits 0, printing
// nothing but agy's allow for agy's PreToolUse: never a blocking exit.
func TestHookWorkspaceArg(t *testing.T) {
	root := t.TempDir()
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	hookEnv(t, root)
	t.Chdir(root) // in no workspace: the XDG paths
	xdg, err := config.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(root, "ws", "other")
	otherLog := filepath.Join(other, "state", "hook.log")
	env := envOf(nil)
	for _, tc := range []struct {
		args []string
		out  string
		want string // in other's hook.log
	}{
		{[]string{"-w", other}, "", "event=- session_id=- error=missing event name"},
		{[]string{"-w" + other, "SessionStart"}, "", "event=SessionStart session_id=- error=decode hook input"},
		{[]string{"--workspace", "other", "Stop"}, "", "event=Stop session_id=- error=decode hook input"},
		{[]string{"SessionStart", "--workspace=other"}, "", "event=SessionStart session_id=- error=decode hook input"},
		{[]string{"-w", other, "--harness", "antigravity", "Stop"}, "", "event=Stop session_id=- error=decode hook input"},
		{[]string{"statusline", "-w", other}, "", "event=statusline session_id=- error=decode status line input"},
		{[]string{"statusline", "--workspace=other"}, "", "event=statusline session_id=- error=decode status line input"},
	} {
		if err := os.RemoveAll(other); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(other, 0o755); err != nil {
			t.Fatal(err)
		}
		var out, errb bytes.Buffer
		var code int
		if tc.args[0] == "statusline" {
			code = statusLineArgs(tc.args[1:], strings.NewReader(""), &out, &errb, env)
		} else {
			code = run(tc.args, strings.NewReader(""), &out, &errb, env)
		}
		if code != 0 || out.String() != tc.out || errb.Len() != 0 {
			t.Errorf("%q: exit=%d out=%q stderr=%q; want 0, %q", tc.args, code, out.String(), errb.String(), tc.out)
		}
		if b, err := os.ReadFile(otherLog); err != nil || !strings.Contains(string(b), tc.want) {
			t.Errorf("%q: hook log %q, %v; want %q", tc.args, b, err, tc.want)
		}
		if v, ok := os.LookupEnv("ATL_WORKSPACE"); !ok || v != "" {
			t.Errorf("%q: $ATL_WORKSPACE = %q (set %v) after the run; want it restored to empty", tc.args, v, ok)
		}
	}
	if b, err := os.ReadFile(xdg.HookLog()); err == nil {
		t.Errorf("XDG hook log: %q; want none", b)
	}

	// A -w without its value.
	allow := `{"decision":"allow"}`
	for _, tc := range []struct {
		args []string
		out  string
		want string // in the XDG hook.log
	}{
		{[]string{"PreToolUse", "-w"}, "", "event=PreToolUse session_id=- error=-w needs a value"},
		{[]string{"-w", other, "SessionStart", "--workspace"}, "", "event=SessionStart session_id=- error=--workspace needs a value"},
		{[]string{"--harness", "antigravity", "PreToolUse", "-w"}, allow, "event=PreToolUse session_id=- error=-w needs a value"},
		{[]string{"statusline", "-w"}, "", "event=statusline session_id=- error=-w needs a value"},
	} {
		if err := os.RemoveAll(xdg.StateDir); err != nil {
			t.Fatal(err)
		}
		var out, errb bytes.Buffer
		var code int
		if tc.args[0] == "statusline" {
			code = statusLineArgs(tc.args[1:], strings.NewReader("{}"), &out, &errb, env)
		} else {
			code = run(tc.args, strings.NewReader("{}"), &out, &errb, env)
		}
		if code != 0 || strings.TrimSpace(out.String()) != tc.out || errb.Len() != 0 {
			t.Errorf("%q: exit=%d out=%q stderr=%q; want 0, %q", tc.args, code, out.String(), errb.String(), tc.out)
		}
		if b, err := os.ReadFile(xdg.HookLog()); err != nil || !strings.Contains(string(b), tc.want) {
			t.Errorf("%q: XDG hook log %q, %v; want %q", tc.args, b, err, tc.want)
		}
	}
}
