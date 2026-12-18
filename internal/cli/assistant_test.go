package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAssistantArgs(t *testing.T) {
	root := setup(t)
	for _, a := range [][]string{{"assistant", "alpha"}, {"assistant", "a", "b"}} {
		if code, _, errs := atl(t, a...); code != exitUsage || !strings.Contains(errs, "unknown command") {
			t.Errorf("%q: %d %q", a, code, errs)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "ws", "data", "assistant")); err == nil {
		t.Error("assistant dir created for a refused command line")
	}
	if code, out, _ := atl(t, "--help"); code != 0 || !strings.Contains(out, "assistant") {
		t.Errorf("help lacks assistant: %d\n%s", code, out)
	}
	if code, out, _ := atl(t, "assistant", "--help"); code != 0 || strings.Contains(out, "[task]") {
		t.Errorf("assistant help still takes a task: %d\n%s", code, out)
	}
}
