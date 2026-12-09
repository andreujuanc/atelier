package cli

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"testing"
	"time"
)

// TestCatchHangup: a SIGHUP while catchHangup holds it does not kill the
// process; once stopped, one does (caught, not ignored). The test binary
// runs itself to be the process that gets them.
func TestCatchHangup(t *testing.T) {
	if os.Getenv("CLI_TEST_CATCH_HANGUP") == "1" {
		stop := catchHangup()
		syscall.Kill(os.Getpid(), syscall.SIGHUP)
		time.Sleep(200 * time.Millisecond)
		fmt.Println("survived")
		stop()
		syscall.Kill(os.Getpid(), syscall.SIGHUP)
		time.Sleep(5 * time.Second)
		fmt.Println("survived after stop")
		os.Exit(0)
	}
	if signal.Ignored(syscall.SIGHUP) {
		t.Skip("SIGHUP is ignored (nohup): what the child inherits")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestCatchHangup$")
	cmd.Env = append(os.Environ(), "CLI_TEST_CATCH_HANGUP=1")
	out, err := cmd.Output()
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("child: %v, want killed by SIGHUP after stop\n%s", err, out)
	}
	ws, ok := ee.Sys().(syscall.WaitStatus)
	if string(out) != "survived\n" || !ok || !ws.Signaled() || ws.Signal() != syscall.SIGHUP {
		t.Fatalf("child: %v %q", err, out)
	}
}
