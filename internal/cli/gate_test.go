package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestGateArgs: atl gate refuses a bad command line before it opens
// anything.
func TestGateArgs(t *testing.T) {
	setup(t)
	for _, c := range []struct {
		args []string
		msg  string
	}{
		{[]string{"gate"}, "needs a task slug"},
		{[]string{"gate", "a/b", "--task-id", "1"}, "invalid task slug"},
		{[]string{"gate", "..", "--task-id", "1"}, "invalid task slug"},
		{[]string{"gate", "fix"}, "--task-id is required"},
		{[]string{"gate", "fix", "--task-id", "-1"}, "--task-id is required"},
		{[]string{"gate", "fix", "--assistant"}, "--assistant takes no slug"},
		{[]string{"gate", "--assistant", "--task-id", "1"}, "--assistant takes no slug"},
		{[]string{"gate", "--assistant", "--ro-mount", "/x"}, "--assistant takes no slug"},
		{[]string{"gate", "a", "b"}, "accepts between 0 and 1 arg"},
	} {
		if code, _, errs := atl(t, c.args...); code != exitUsage || !strings.Contains(errs, c.msg) {
			t.Errorf("%q: %d %q; want %d with %q", c.args, code, errs, exitUsage, c.msg)
		}
	}
	// A read-only mount the gate is given is checked again.
	if code, _, errs := atl(t, "gate", "fix", "--task-id", "1", "--ro-mount", filepath.Join(os.Getenv("ATL_REPOS"), "api")); code != exitErr ||
		!strings.Contains(errs, "--ro-mount") {
		t.Errorf("--ro-mount of a repo: %d %q", code, errs)
	}
	// A task that is not there: no gate.
	if code, _, errs := atl(t, "gate", "nope", "--task-id", "1"); code != exitErr || !strings.Contains(errs, "task dir") {
		t.Errorf("gate of a missing task: %d %q", code, errs)
	}
}
