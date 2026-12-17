package sandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The session scripts run in a task container, a Linux one: they read
// /proc. These tests run them here, with sh.

// Sessions of the session scripts' tests ("7", "17", "8" in their
// comments). The scripts find a session's processes in all of /proc, so
// another run of these tests at the same time (another checkout's go test
// on the same machine) must not share them: they carry this process's PID.
// s17 ends with s7's digits, which the scripts must not take for s7.
var (
	s7  = int64(os.Getpid())*10 + 7
	s17 = s7 + pow10(len(str(s7)))
	s8  = s7 + 1
)

func str(session int64) string { return strconv.FormatInt(session, 10) }

func pow10(n int) int64 {
	p := int64(1)
	for range n {
		p *= 10
	}
	return p
}

// TestKillSessionArgs: the script docker exec runs in the container ends
// every process whose environment has ATL_SESSION=<the session>, children
// included, and nothing else (not session 17 for session 7). It is run
// here with sh, as docker exec would run it in the container.
func TestKillSessionArgs(t *testing.T) {
	args := KillSessionArgs(oldID, s7)
	if !slices.Equal(args[:4], []string{"exec", oldID, "sh", "-c"}) || args[len(args)-1] != str(s7) {
		t.Fatalf("args = %q", args)
	}
	start := func(session string) *exec.Cmd {
		// A session's process with a child (as Claude runs its tools).
		cmd := exec.Command("sh", "-c", "sleep 300 & sleep 300; wait")
		cmd.Env = append(os.Environ(), "ATL_SESSION="+session)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
		return cmd
	}
	mine, other := start(str(s7)), start(str(s17))
	count := func(session string) int {
		n := 0
		dirs, _ := filepath.Glob("/proc/[0-9]*")
		for _, d := range dirs {
			if b, err := os.ReadFile(filepath.Join(d, "environ")); err == nil && slices.Contains(strings.Split(string(b), "\x00"), "ATL_SESSION="+session) {
				if st, err := os.ReadFile(filepath.Join(d, "stat")); err == nil && !strings.Contains(string(st), ") Z ") {
					n++
				}
			}
		}
		return n
	}
	// Each session's sh starts its two sleeps in its own time.
	until(func() bool { return count(str(s7)) >= 3 && count(str(s17)) >= 3 })
	if n := count(str(s7)); n < 3 {
		t.Fatalf("session 7 has %d processes, want its sh and two sleeps", n)
	}
	out, err := exec.Command("sh", append([]string{"-c", args[4]}, args[5:]...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("kill script: %v: %s", err, out)
	}
	if err := mine.Wait(); err == nil {
		t.Error("session 7's process exited normally, want killed")
	}
	until(func() bool { return count(str(s7)) == 0 }) // the kill reaches them in their own time
	if n := count(str(s7)); n != 0 {
		t.Errorf("%d processes of session 7 left", n)
	}
	if n := count(str(s17)); n < 3 || other.ProcessState != nil {
		t.Errorf("session 17 lost processes: %d left", n)
	}
}

// until waits, up to 10 seconds, for cond: what other processes do (start
// children, die of a signal) takes its own time on a loaded machine.
func until(cond func() bool) {
	for deadline := time.Now().Add(10 * time.Second); !cond() && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
}

// aliveProc reports whether process pid runs (is not gone or a zombie).
func aliveProc(pid int) bool {
	st, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	return err == nil && !strings.Contains(string(st), ") Z ")
}

// TestEndSessionCmd: the script that ends what a session left behind once
// its Claude is gone. Here the roots, which docker exec starts in a
// container (parent outside it: PPid 0), are the test's children (the
// script's third argument), and leftovers are processes of the session
// whose parent has exited. While a root of the session runs, nothing of it
// is touched; once its roots are gone, its leftovers end; other sessions
// are never touched; a root that outlives the wait (a /clear) means the
// session goes on.
func TestEndSessionCmd(t *testing.T) {
	cmd := EndSessionCmd(s7)
	if !slices.Equal(cmd[:2], []string{"sh", "-c"}) || !slices.Equal(cmd[3:], []string{"atl-end-session", "end", str(s7)}) {
		t.Fatalf("cmd = %q", cmd[3:])
	}
	env := func(session string) []string { return append(os.Environ(), "ATL_SESSION="+session) }
	root := func(session string) *exec.Cmd { // Claude, say
		c := exec.Command("sleep", "300")
		c.Env = env(session)
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Process.Kill(); c.Wait() })
		return c
	}
	leftover := func(session string) int { // a dev server Claude started in the background
		c := exec.Command("sh", "-c", "sleep 300 > /dev/null 2>&1 & echo $!")
		c.Env = env(session)
		out, err := c.Output()
		if err != nil {
			t.Fatal(err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) })
		return pid
	}
	end := func(session string, wait int) *exec.Cmd {
		c := exec.Command("sh", "-c", cmd[2], "atl-end-session", "end", session, strconv.Itoa(os.Getpid()), strconv.Itoa(wait))
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		return c
	}
	claude7, left7 := root(str(s7)), leftover(str(s7))
	claude17, left17 := root(str(s17)), leftover(str(s17))
	claude8, left8 := root(str(s8)), leftover(str(s8))
	// Each of them runs, with its session in its environment, for the scripts to find.
	until(func() bool {
		for pid, session := range map[int]int64{claude7.Process.Pid: s7, left7: s7, claude17.Process.Pid: s17, left17: s17,
			claude8.Process.Pid: s8, left8: s8} {
			env, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "environ"))
			if err != nil || !aliveProc(pid) || !slices.Contains(strings.Split(string(env), "\x00"), "ATL_SESSION="+str(session)) {
				return false
			}
		}
		return true
	})

	// Session 8 had a /clear: its Claude outlives the wait.
	clear8 := end(str(s8), 2)
	// Session 7 ends: nothing goes while its Claude still runs.
	end7 := end(str(s7), 30)
	time.Sleep(1500 * time.Millisecond)
	if !aliveProc(left7) || claude7.ProcessState != nil {
		t.Fatal("session 7 was touched while its Claude ran")
	}
	claude7.Process.Signal(syscall.SIGTERM) // Claude exits
	claude7.Wait()
	done := make(chan error, 1)
	go func() { done <- end7.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("end script: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the end script did not finish after Claude exited")
	}
	until(func() bool { return !aliveProc(left7) }) // the kill reaches it in its own time
	if aliveProc(left7) {
		t.Error("session 7's background process outlived its Claude")
	}
	if err := clear8.Wait(); err != nil {
		t.Fatalf("end script of session 8: %v", err)
	}
	for name, pid := range map[string]int{"17's Claude": claude17.Process.Pid, "17's leftover": left17,
		"8's Claude": claude8.Process.Pid, "8's leftover": left8} {
		if !aliveProc(pid) {
			t.Errorf("session %s was ended", name)
		}
	}
}
