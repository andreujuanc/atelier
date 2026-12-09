package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andreujuanc/atelier/internal/workspace"
)

// TestHookWorkspaceFlag: `atl -w ws hook <event>` and the like, run by
// cobra (the binary's fast path, `atl hook ...` as hook.Main gets it, is
// hook.TestHookWorkspaceArg's), apply the workspace -w names, as
// $ATL_WORKSPACE does, and give hook.Main the event, not "-w"; so does
// `atl -w ws statusline`. The variable is restored after the run.
func TestHookWorkspaceFlag(t *testing.T) {
	root := setup(t)
	stdin, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	oldStdin := os.Stdin
	os.Stdin = stdin
	t.Cleanup(func() { os.Stdin = oldStdin })
	own := os.Getenv(workspace.Var)
	other := filepath.Join(root, "other")
	for _, tc := range []struct {
		args []string
		want string // in other's hook.log
	}{
		{[]string{"-w", other, "hook"}, "event=- session_id=- error=missing event name"},
		{[]string{"--workspace=" + other, "hook"}, "event=- session_id=- error=missing event name"},
		{[]string{"hook", "-w", other}, "event=- session_id=- error=missing event name"},
		{[]string{"hook", "-w" + other}, "event=- session_id=- error=missing event name"},
		{[]string{"-w", other, "hook", "SessionStart"}, "event=SessionStart session_id=- error=decode hook input"},
		{[]string{"--workspace", other, "statusline"}, "event=statusline session_id=- error=decode status line input"},
	} {
		if err := os.RemoveAll(other); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(other, 0o755); err != nil {
			t.Fatal(err)
		}
		code, out, errs := atl(t, tc.args...)
		if code != 0 || out != "" || errs != "" {
			t.Errorf("%v: %d %q %q", tc.args, code, out, errs)
		}
		b, err := os.ReadFile(filepath.Join(other, "state", "hook.log"))
		if err != nil || !strings.Contains(string(b), tc.want) {
			t.Errorf("%v: hook log %q, %v; want %q", tc.args, b, err, tc.want)
		}
		if got := os.Getenv(workspace.Var); got != own {
			t.Errorf("%v: $%s after the run = %q, want %q", tc.args, workspace.Var, got, own)
		}
	}
	if b, err := os.ReadFile(filepath.Join(own, "state", "hook.log")); err == nil {
		t.Errorf("own workspace's hook log: %q", b)
	}
	// A -w without its value: logged (in the own workspace, no other
	// given), exit 0 as for any bad hook argument, never a blocking 2.
	if code, out, errs := atl(t, "hook", "SessionStart", "-w"); code != 0 || out != "" || errs != "" {
		t.Errorf("hook -w without a value: %d %q %q", code, out, errs)
	}
	if b, err := os.ReadFile(filepath.Join(own, "state", "hook.log")); err != nil || !strings.Contains(string(b), "event=SessionStart session_id=- error=-w needs a value") {
		t.Errorf("hook -w without a value: own hook log %q, %v", b, err)
	}
}

// TestHookCmdExitCode: run by cobra, atl hook exits with hook.Main's code,
// a blocking 2 included, and adds nothing to the hook's own stderr (no
// "atl: exit status 2"). An AssistantGuard whose input does not decode is
// refused.
func TestHookCmdExitCode(t *testing.T) {
	setup(t)
	stdin, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	stderr, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	defer stderr.Close()
	oldStdin, oldStderr := os.Stdin, os.Stderr
	os.Stdin, os.Stderr = stdin, stderr
	t.Cleanup(func() { os.Stdin, os.Stderr = oldStdin, oldStderr })
	code, out, errs := atl(t, "--workspace", os.Getenv(workspace.Var), "hook", "AssistantGuard")
	b, err := os.ReadFile(stderr.Name())
	if err != nil {
		t.Fatal(err)
	}
	if code != 2 || out != "" || errs != "" || !strings.Contains(string(b), "is not allowed (cannot decode the hook input)") {
		t.Errorf("hook AssistantGuard: %d %q %q; hook's stderr %q", code, out, errs, b)
	}
}
