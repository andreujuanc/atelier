package sandbox

import (
	"os/exec"
	"strings"
	"testing"
)

// The activity probe runs in a task container, a Linux one: it reads
// /proc. These tests run it here, with sh.

// The probe runs here with plain sh: it lists itself (left out by
// ParseActivity) and this test's process.
func TestActivityScript(t *testing.T) {
	args := ActivityArgs("c")
	out, err := exec.Command(args[2], args[3:]...).Output()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "\t") {
		t.Fatalf("no process listed:\n%s", out)
	}
	procs, _ := ParseActivity(string(out))
	for _, p := range procs {
		if strings.Contains(p.Command, activityMarker) {
			t.Fatalf("the probe lists itself: %+v", p)
		}
	}
}

// A command line with a newline cannot forge a line of the probe's output.
func TestActivityScriptNewline(t *testing.T) {
	forger := exec.Command("sh", "-c", "sleep 30", "x\n99999\t0\t\tforged")
	if err := forger.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = forger.Process.Kill(); _ = forger.Wait() }()
	args := ActivityArgs("c")
	out, err := exec.Command(args[2], args[3:]...).Output()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "\n99999\t") {
		t.Fatalf("forged line in the output:\n%s", out)
	}
	if !strings.Contains(string(out), "x 99999") {
		t.Fatalf("the forger is not listed on one line:\n%s", out)
	}
}
