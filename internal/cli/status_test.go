package cli

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andreujuanc/atelier/internal/sandbox"
)

// TestStatusAsks: atl status shows what a close deletes, a line per rw repo
// with its counts, on stderr; work it would lose needs --force, and off a
// terminal the confirmation needs --yes. On one, a no keeps the task (exit
// 1) and a yes closes it.
func TestStatusAsks(t *testing.T) {
	root := setup(t)
	old := promptable
	t.Cleanup(func() { promptable = old })
	tty := false
	promptable = func(io.Reader, io.Writer) bool { return tty }
	status := func(input string, args ...string) (int, string, string) {
		t.Helper()
		var out, errb bytes.Buffer
		code := runIn(context.Background(), append([]string{"status"}, args...), strings.NewReader(input), &out, &errb)
		return code, out.String(), errb.String()
	}
	if code, _, errs := atl(t, "new", "fix", "--repo", "api", "--no-fetch"); code != 0 {
		t.Fatalf("new: %d %s", code, errs)
	}
	if code, out, errs := status("", "fix", "review"); code != 0 || out != "fix\treview\n" || errs != "" {
		t.Fatalf("review: %d %q %q", code, out, errs)
	}
	if err := os.WriteFile(filepath.Join(root, "tasks", "fix", "api", "wip.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	code, _, errs := status("", "fix", "done", "--yes")
	if code != 1 || !strings.Contains(errs, "\napi  1 uncommitted file\n") || !strings.Contains(errs, "pass --force") {
		t.Fatalf("lost work: %d %q", code, errs)
	}
	if code, _, errs := status("", "fix", "done", "--force"); code != 1 || !strings.Contains(errs, "stdin is not a terminal: pass --yes") {
		t.Fatalf("off a terminal: %d %q", code, errs)
	}
	tty = true
	code, _, errs = status("n\n", "fix", "done", "--force")
	if code != 1 || !strings.Contains(errs, `Close "fix" as done? [y/N] `) || !strings.Contains(errs, "task fix stays review") {
		t.Fatalf("declined: %d %q", code, errs)
	}
	if code, out, errs := status("y\n", "fix", "done", "--force"); code != 0 || out != "fix\tdone\n" {
		t.Fatalf("confirmed: %d %q %q", code, out, errs)
	}
	if _, err := os.Stat(filepath.Join(root, "tasks", "fix")); !os.IsNotExist(err) {
		t.Fatalf("task dir after the close: %v", err)
	}
}

// TestStatusHostAssistant: the assistant run with the sandbox off (no gate:
// it runs atl itself, ATL_ASSISTANT set) changes no task's status either:
// atl status is refused, and so is a session in a backlog task.
func TestStatusHostAssistant(t *testing.T) {
	setup(t)
	if code, _, errs := atl(t, "new", "later", "--repo", "api", "--no-fetch", "--backlog"); code != 0 {
		t.Fatalf("new: %d %s", code, errs)
	}
	t.Setenv(sandbox.AssistantEnv, "1")
	for _, args := range [][]string{{"status", "later", "active", "--yes"}, {"session", "later"}} {
		if code, _, errs := atl(t, args...); code != 1 || !strings.Contains(errs, "the assistant changes no task's status") {
			t.Errorf("%q: %d %s", args, code, errs)
		}
	}
	if _, out, _ := atl(t, "ls", "--status", "backlog"); !strings.Contains(out, "later") {
		t.Errorf("the task left backlog:\n%s", out)
	}
}
