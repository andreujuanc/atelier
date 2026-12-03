package app

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/andreujuanc/atelier/internal/hook"
)

// TestAgyEndScriptWrapperPID: the window's wrapper runs agy as its child
// (not exec'd) with ATL_AGY_WRAPPER_PID (hook.AgyWrapperEnv) set to its own
// pid, so that agy's hooks tell the window's agy from a nested one.
func TestAgyEndScriptWrapperPID(t *testing.T) {
	if !strings.Contains(agyEndScript, hook.AgyWrapperEnv+"=$$") || !strings.Contains(agyEndScript, "export "+hook.AgyWrapperEnv) {
		t.Fatalf("the script does not export %s", hook.AgyWrapperEnv)
	}
	// "agy": prints the variable and its parent's pid.
	argv := agyEndArgv("/nonexistent/atl", []string{"sh", "-c", `printf '%s %s' "$ATL_AGY_WRAPPER_PID" "$PPID"; exit 3`})
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = []string{"PATH=/usr/bin:/bin", hook.AgyWrapperEnv + "=1"}
	out, err := cmd.Output()
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 3 {
		t.Fatalf("wrapper: %v (output %q)", err, out)
	}
	f := strings.Fields(string(out))
	if len(f) != 2 || f[0] != f[1] || f[0] == "1" {
		t.Errorf("agy saw %s=%q with parent %q; want its parent's pid", hook.AgyWrapperEnv, firstOr(f, 0), firstOr(f, 1))
	}
}

func firstOr(f []string, i int) string {
	if i < len(f) {
		return f[i]
	}
	return ""
}
