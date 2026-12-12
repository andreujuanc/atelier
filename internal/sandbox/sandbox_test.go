package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"text/template"
	"time"
)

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

func TestFromEnv(t *testing.T) {
	t.Setenv(InEnv, "")
	t.Setenv("ATL_SANDBOX_IMAGE", "")
	// On by default: unset, empty and docker.
	t.Setenv("ATL_SANDBOX", "") // restores the old value after the test
	os.Unsetenv("ATL_SANDBOX")
	if c, err := FromEnv(); err != nil || c == nil || c.Image != DefaultImage {
		t.Errorf("unset: %+v, %v; want on", c, err)
	}
	for _, on := range []string{"", "  ", "docker", " Docker "} {
		t.Setenv("ATL_SANDBOX", on)
		if c, err := FromEnv(); err != nil || c == nil || c.Image != DefaultImage {
			t.Errorf("ATL_SANDBOX=%q: %+v, %v; want on", on, c, err)
		}
	}
	for _, off := range []string{"off", " OFF "} {
		t.Setenv("ATL_SANDBOX", off)
		if c, err := FromEnv(); c != nil || err != nil {
			t.Errorf("ATL_SANDBOX=%q: %v, %v; want off", off, c, err)
		}
	}
	t.Setenv("ATL_SANDBOX", "")
	t.Setenv("ATL_SANDBOX_IMAGE", "dev:1")
	if c, _ := FromEnv(); c == nil || c.Image != "dev:1" {
		t.Errorf("image: %+v", c)
	}
	// A typo, or an old spelling of off, picks no mode: the error names
	// the two values there are.
	for _, bad := range []string{"dokcer", "0", "none", "on"} {
		t.Setenv("ATL_SANDBOX", bad)
		if c, err := FromEnv(); err == nil || c != nil || !strings.Contains(err.Error(), "want docker") ||
			!strings.Contains(err.Error(), "or off") {
			t.Errorf("ATL_SANDBOX=%q: %+v, %v; want an error", bad, c, err)
		}
	}
	// In a task container there is nothing to sandbox.
	t.Setenv("ATL_SANDBOX", "docker")
	t.Setenv(InEnv, "x-123456")
	if c, err := FromEnv(); c != nil || err != nil {
		t.Errorf("inside: %v, %v", c, err)
	}
}

// TestDefaultImage: the default task image is the task layer's image (atl
// image build), and BuildImage is the command that builds it.
func TestDefaultImage(t *testing.T) {
	if DefaultImage != "atelier-task" {
		t.Errorf("DefaultImage = %q", DefaultImage)
	}
	if BuildImage != "atl image build" {
		t.Errorf("BuildImage = %q", BuildImage)
	}
	run := func(_ context.Context, args ...string) (string, error) {
		if args[len(args)-1] == "gone" {
			return "", errors.New("docker image: Error response from daemon: No such image: gone:latest")
		}
		if args[len(args)-1] == "broken" {
			return "", errors.New("docker image: Cannot connect to the Docker daemon")
		}
		return "sha256:x", nil
	}
	for image, want := range map[string]bool{"here": false, "gone": true} {
		if missing, err := ImageMissing(context.Background(), run, image); missing != want || err != nil {
			t.Errorf("ImageMissing(%s) = %v, %v", image, missing, err)
		}
	}
	if missing, err := ImageMissing(context.Background(), run, "broken"); missing || err == nil {
		t.Errorf("ImageMissing without a daemon = %v, %v", missing, err)
	}
}

// IsNoSuch is docker's "No such <kind>" only: a failure to reach the
// daemon that happens to say "no such file or directory" or "no such host"
// is not a missing object.
func TestIsNoSuch(t *testing.T) {
	for _, c := range []struct {
		msg  string
		want bool
	}{
		{"docker image: Error response from daemon: No such image: x", true},
		{"docker inspect: Error: No such object: x", true},
		{"docker inspect: Error response from daemon: No such container: atl-t-abc123", true},
		{"docker inspect: Error response from daemon: atelier gate: No such container: x", true},
		{"docker volume: Error response from daemon: no such volume: x", true},
		{"docker image: failed to connect to the docker API at unix:///var/run/docker.sock; check if the path is correct and if the daemon is running: " +
			"dial unix /var/run/docker.sock: connect: no such file or directory", false},
		{"docker image: error during connect: Get \"http://h:2375/v1.47/images/x/json\": dial tcp: lookup h on 1.2.3.4:53: no such host", false},
		{"docker image: Cannot connect to the Docker daemon at unix:///var/run/docker.sock", false},
		{"docker inspect: no such containers here", false},
	} {
		if got := IsNoSuch(errors.New(c.msg)); got != c.want {
			t.Errorf("IsNoSuch(%q) = %v, want %v", c.msg, got, c.want)
		}
	}
	if IsNoSuch(nil) {
		t.Error("IsNoSuch(nil) = true")
	}
	run := func(context.Context, ...string) (string, error) {
		return "", errors.New("docker image: dial unix /var/run/docker.sock: connect: no such file or directory")
	}
	if missing, err := ImageMissing(context.Background(), run, "x"); missing || err == nil {
		t.Errorf("ImageMissing with the daemon's socket gone = %v, %v", missing, err)
	}
}

func TestIDDiffersPerWorkspace(t *testing.T) {
	a, b := ID("fix-login", "/ws/a/tasks/fix-login"), ID("fix-login", "/ws/b/tasks/fix-login")
	if a == b || !strings.HasPrefix(a, "fix-login-") || ContainerName(a) != "atl-"+a {
		t.Errorf("ids %q %q", a, b)
	}
	// Every task container's name is reserved (see Gate).
	for _, slug := range []string{"fix-login", "x", "a.b_c-1"} {
		if name := ContainerName(ID(slug, "/ws/tasks/"+slug)); !ReservedName(name) || !ReservedName("/"+strings.ToUpper(name)) {
			t.Errorf("%s is not reserved", name)
		}
	}
}

// TestComposeProject: a task's namespace is atl_ and the 6 hex digits of
// its ID; no name is in two tasks' namespaces (a namespace is never a
// prefix of another's), every name in one is in the pattern the gate keeps
// container names of (Namespaced), and neither a namespace's names nor the
// pattern meet atl's task container names (ReservedName, atl-...).
func TestComposeProject(t *testing.T) {
	if got := ComposeProject("fix-login-4a2f21"); got != "atl_4a2f21" {
		t.Errorf("ComposeProject = %q", got)
	}
	// An ID that ID did not make still gets atl_ and 6 hex digits.
	for _, id := range []string{"plain", "x-ABCDEF", "x-abc12", "", "x-"} {
		if ns := ComposeProject(id); !regexp.MustCompile(`^atl_[0-9a-f]{6}$`).MatchString(ns) {
			t.Errorf("ComposeProject(%q) = %q", id, ns)
		}
	}
	var spaces []string
	for i := range 300 {
		slug := fmt.Sprintf("t%d", i%7) // equal slugs in other dirs
		id := ID(slug, fmt.Sprintf("/ws%d/tasks/%s", i, slug))
		ns := ComposeProject(id)
		if ns != "atl_"+id[len(id)-6:] || len(ns) != len("atl_")+6 {
			t.Fatalf("ComposeProject(%q) = %q", id, ns)
		}
		if slices.Contains(spaces, ns) {
			continue // the same hash for two dirs: one namespace
		}
		spaces = append(spaces, ns)
		for _, name := range []string{ns, ns + "_default", ns + "-web-1", "/" + ns + "-db-1", strings.ToUpper(ns) + "_X"} {
			if !Namespaced(name) {
				t.Errorf("%q is not in the namespace pattern", name)
			}
		}
		if Namespaced(ContainerName(id)) || ReservedName(ns+"-db-1") || ReservedName(ns+"-x-"+id[len(id)-6:]) {
			t.Errorf("%s and %s overlap atl's container names", ns, ContainerName(id))
		}
	}
	for _, a := range spaces {
		for _, b := range spaces {
			if a == b {
				continue
			}
			for _, name := range []string{b, b + "_data", b + "-web_default", b + "x"} {
				if InNamespace(a, name) {
					t.Errorf("%q is in %s and %s", name, a, b)
				}
			}
			if strings.HasPrefix(b, a) {
				t.Errorf("%s is a prefix of %s", a, b)
			}
		}
	}
	ns := "atl_4a2f21"
	for name, want := range map[string]bool{
		ns: true, ns + "_data": true, ns + "-api_default": true, ns + "-": true,
		ns + "x": false, "atl_4a2f211": false, "ATL_4A2F21_data": false, "Atl_4a2f21": false,
		"/" + ns: false, " " + ns: false, "shop_data": false, "atl-4a2f21_data": false, "": false,
	} {
		if InNamespace(ns, name) != want {
			t.Errorf("InNamespace(%s, %q) = %v", ns, name, !want)
		}
	}
	for name, want := range map[string]bool{
		"atl_4a2f21": true, "atl_ffffff-x": true, "//ATL_ABCDEF_x": true, "Atl_0a1B2c": true,
		"atl_4a2f211": false, "atl_4a2f2": false, "atl_xyz123-db": false, "atl-4a2f21": false,
		"x-atl_4a2f21": false, "db": false, "testcontainers-ryuk-1": false,
	} {
		if Namespaced(name) != want {
			t.Errorf("Namespaced(%q) = %v", name, !want)
		}
	}
}

func testSpec() Spec {
	return Spec{ID: "t-abc123", Image: "img", User: "1000:1000", Workdir: "/tasks/t",
		Mounts: []Mount{{Src: "/tasks/t", Dst: "/tasks/t"}, {Src: "/run/x", Dst: RunMount, RO: true}},
		Env:    map[string]string{"B": "2", "A": "1"}}
}

func TestSpecRunArgs(t *testing.T) {
	s := testSpec()
	want := []string{"run", "-d", "--init", "--name", "atl-t-abc123", "--label", "atelier.agent=t-abc123",
		"--label", "atelier.spec=" + s.Hash(), "--user", "1000:1000", "--workdir", "/tasks/t",
		"--mount", "type=bind,src=/tasks/t,dst=/tasks/t", "--mount", "type=bind,src=/run/x,dst=/run/atl,readonly",
		"--env", "A=1", "--env", "B=2", "img", "sleep", "infinity"}
	if got := s.RunArgs(); !slices.Equal(got, want) {
		t.Errorf("RunArgs:\n got %q\nwant %q", got, want)
	}
	other := testSpec()
	other.Mounts = append(other.Mounts, Mount{Src: "/repos/docs", Dst: "/repos/docs", RO: true})
	if other.Hash() == s.Hash() {
		t.Error("the hash does not change with the mounts")
	}

	labeled := testSpec()
	labeled.Labels = map[string]string{"z.b": "2", "z.a": "1"}
	got := strings.Join(labeled.RunArgs(), " ")
	if !strings.Contains(got, "--label atelier.spec="+labeled.Hash()+" --label z.a=1 --label z.b=2 --user") {
		t.Errorf("labels not in order in %q", got)
	}
	if labeled.Hash() == s.Hash() {
		t.Error("the hash does not change with the labels")
	}
	relabeled := testSpec()
	relabeled.Labels = map[string]string{"z.b": "3", "z.a": "1"}
	if relabeled.Hash() == labeled.Hash() {
		t.Error("the hash does not change with a label's value")
	}
}

func TestExecArgv(t *testing.T) {
	got := ExecArgv(oldID, "/tasks/t", []string{"ATL_TASK", "TERM"}, []string{"claude", "--resume", "x"})
	want := []string{"docker", "exec", "-it", "--detach-keys", "ctrl-^,ctrl-^,ctrl-^", "-w", "/tasks/t", "-e", "ATL_TASK", "-e", "COLORFGBG", "-e", "COLORTERM",
		"-e", "NO_COLOR", "-e", "TERM", oldID, "sh", "-c", `PATH=/run/atl/bin:$PATH WAYLAND_DISPLAY=atl-copy-relay exec "$@"`, "atl-exec",
		"claude", "--resume", "x"}
	if !slices.Equal(got, want) {
		t.Errorf("ExecArgv:\n got %q\nwant %q", got, want)
	}
}

// windowEnv runs WindowArgv(attach, cmd) with sh, as tmux would, with a
// fake tmux on PATH that logs its arguments to dir/tmux.log and answers
// the contents of dir/attached (exit 1 if there is no such file).
func windowEnv(t *testing.T, attach bool, cmd string) (dir string, run *exec.Cmd) {
	t.Helper()
	dir = t.TempDir()
	fake := "#!/bin/sh\necho \"$*\" >> " + dir + "/tmux.log\nexec cat " + dir + "/attached 2> /dev/null\n"
	if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	argv := WindowArgv(attach, []string{"sh", "-c", cmd})
	run = exec.Command(argv[0], argv[1:]...)
	run.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "TMUX_PANE=%7", "OUT="+dir)
	return dir, run
}

func waitForFile(t *testing.T, path string, within time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}

func TestWindowArgv(t *testing.T) {
	for _, c := range []struct {
		attach bool
		mode   string
	}{{true, "attach"}, {false, "detached"}} {
		got := WindowArgv(c.attach, []string{"docker", "exec", "-it", "x"})
		if !slices.Equal(got[:2], []string{"sh", "-c"}) || !slices.Equal(got[3:], []string{"atl-window", c.mode, "docker", "exec", "-it", "x"}) {
			t.Errorf("WindowArgv(%v) = %q", c.attach, got)
		}
	}
}

// TestWindowScriptWaitsForAttach: with an attach to follow, docker exec
// starts only once the window's tmux session has a client; then at once.
func TestWindowScriptWaitsForAttach(t *testing.T) {
	dir, run := windowEnv(t, true, `touch "$OUT/started"; echo "$@" > "$OUT/args"`)
	if err := os.WriteFile(filepath.Join(dir, "attached"), []byte("0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- run.Wait() }()
	if waitForFile(t, filepath.Join(dir, "started"), 700*time.Millisecond) {
		t.Fatal("started before a client attached")
	}
	if err := os.WriteFile(filepath.Join(dir, "attached"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !waitForFile(t, filepath.Join(dir, "started"), 2*time.Second) {
		t.Fatal("did not start once a client attached")
	}
	if err := <-done; err != nil {
		t.Errorf("exit: %v", err)
	}
	log, _ := os.ReadFile(filepath.Join(dir, "tmux.log"))
	if first, _, _ := strings.Cut(string(log), "\n"); first != "display-message -p -t %7 #{session_attached}" {
		t.Errorf("tmux called with: %q", log)
	}
}

// TestWindowScriptStartsAtOnce: without an attach to follow, or when tmux
// cannot answer, docker exec starts at once; its exit status is the
// window's.
func TestWindowScriptStartsAtOnce(t *testing.T) {
	for _, c := range []struct {
		name   string
		attach bool
		answer bool // the fake tmux answers "0" (else it fails)
	}{{"detached", false, true}, {"attach, tmux fails", true, false}} {
		t.Run(c.name, func(t *testing.T) {
			dir, run := windowEnv(t, c.attach, `exit 3`)
			if c.answer {
				if err := os.WriteFile(filepath.Join(dir, "attached"), []byte("0\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			start := time.Now()
			err := run.Run()
			var ee *exec.ExitError
			if !errors.As(err, &ee) || ee.ExitCode() != 3 {
				t.Errorf("exit: %v", err)
			}
			if d := time.Since(start); d > 700*time.Millisecond {
				t.Errorf("took %v", d)
			}
			log, _ := os.ReadFile(filepath.Join(dir, "tmux.log"))
			if !c.attach && len(log) > 0 {
				t.Errorf("tmux called without an attach to wait for: %q", log)
			}
		})
	}
}

// TestWindowScriptResendsSize: docker exec gets SIGWINCH after its start,
// so that it sends the window's size once more.
func TestWindowScriptResendsSize(t *testing.T) {
	dir, run := windowEnv(t, false, `trap 'echo winch >> "$OUT/winch"' WINCH; i=0; while [ $i -lt 45 ]; do sleep 0.1; i=$((i + 1)); done`)
	if err := run.Run(); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "winch"))
	if n := strings.Count(string(b), "winch"); n != 2 {
		t.Errorf("SIGWINCH %d times in 4.5 s, want 2 (at 1 and 3 s)", n)
	}
}

// script is a Runner answering from a list of (prefix → output, error).
type script struct {
	calls   []string
	answers map[string]struct {
		out string
		err error
	}
}

func (s *script) run(_ context.Context, args ...string) (string, error) {
	call := strings.Join(args, " ")
	s.calls = append(s.calls, call)
	for prefix, a := range s.answers {
		if strings.HasPrefix(call, prefix) {
			return a.out, a.err
		}
	}
	return "", nil
}

func (s *script) answer(prefix, out string, err error) {
	if s.answers == nil {
		s.answers = map[string]struct {
			out string
			err error
		}{}
	}
	s.answers[prefix] = struct {
		out string
		err error
	}{out, err}
}

// agentDaemon is a Runner for Ensure: a daemon with at most the one
// container named atl-<id>.
type agentDaemon struct {
	t       *testing.T
	c       *container // nil: none
	calls   []string
	runErr  error      // what docker run fails with
	winner  *container // the container another atl made when run fails with a name conflict
	rootErr error      // what docker exec fails with
	execs   [][]string // the docker exec calls
	image   string     // the ID of the image the spec names; "": not on the daemon
}

const (
	oldID = "0000000000000000000000000000000000000000000000000000000000000001"
	newID = "0000000000000000000000000000000000000000000000000000000000000002"
	// Image IDs: what atlsContainer was made from, and a rebuild under the same name.
	oldImage = "sha256:0a"
	newImage = "sha256:0b"
)

func (d *agentDaemon) run(_ context.Context, args ...string) (string, error) {
	d.calls = append(d.calls, strings.Join(args, " "))
	switch args[0] {
	case "inspect":
		if d.c == nil {
			return "", errors.New("docker inspect: Error response from daemon: No such container: atl-t-abc123")
		}
		return d.c.inspect(d.t, args), nil
	case "run":
		if d.runErr != nil {
			d.c = d.winner
			return "", d.runErr
		}
		d.c = &container{Id: newID, Image: d.image}
		d.c.State.Running = true
		d.c.Config.Labels = map[string]string{}
		for i, a := range args {
			if a == "--label" {
				k, v, _ := strings.Cut(args[i+1], "=")
				d.c.Config.Labels[k] = v
			}
		}
		return newID, nil
	case "rm":
		if d.c != nil && args[len(args)-1] == d.c.Id {
			d.c = nil
		}
	case "start":
		if d.c != nil && args[len(args)-1] == d.c.Id {
			d.c.State.Running = true
		}
	case "exec":
		d.execs = append(d.execs, args)
		return "", d.rootErr
	case "image":
		return d.image, nil
	}
	return "", nil
}

func (d *agentDaemon) verbs() string {
	var v []string
	for _, c := range d.calls {
		first, _, _ := strings.Cut(c, " ")
		v = append(v, first)
	}
	return strings.Join(v, " ")
}

// atlsContainer is a container atl made for spec from image oldImage, with
// spec label hash.
func atlsContainer(spec Spec, running bool, hash string) *container {
	c := &container{Id: oldID, Image: oldImage}
	c.State.Running = running
	c.Config.Labels = map[string]string{LabelAgent: spec.ID, labelSpec: hash}
	return c
}

func TestEnsure(t *testing.T) {
	spec := testSpec()
	ctx := context.Background()
	var imageOnly []bool // what busy was told, per call
	busy := func(only bool) bool { imageOnly = append(imageOnly, only); return true }
	idle := func(only bool) bool { imageOnly = append(imageOnly, only); return false }

	// The image the spec names is oldImage unless a case says otherwise:
	// newImage when it was rebuilt since the container was made (which
	// atlsContainer's labels, all a container made before atl asked has,
	// do not tell), "" when it is not on the daemon.
	for _, tc := range []struct {
		name      string
		c         *container
		image     string
		busy      func(bool) bool
		want      string
		wantID    string
		wantStale bool
	}{
		{"missing: create", nil, oldImage, idle, "inspect run", newID, false},
		{"running, same spec: nothing", atlsContainer(spec, true, spec.Hash()), oldImage, busy, "inspect image", oldID, false},
		{"stopped, same spec: start", atlsContainer(spec, false, spec.Hash()), oldImage, idle, "inspect image start", oldID, false},
		{"other spec, idle: replace", atlsContainer(spec, true, "old"), oldImage, idle, "inspect rm run", newID, false},
		{"other spec, sessions running: keep", atlsContainer(spec, true, "old"), oldImage, busy, "inspect", oldID, true},
		{"other spec but stopped: replace", atlsContainer(spec, false, "old"), oldImage, busy, "inspect rm run", newID, false},
		{"image rebuilt, idle: replace", atlsContainer(spec, true, spec.Hash()), newImage, idle, "inspect image rm run", newID, false},
		{"image rebuilt, sessions running: keep", atlsContainer(spec, true, spec.Hash()), newImage, busy, "inspect image", oldID, true},
		{"image rebuilt but stopped: replace", atlsContainer(spec, false, spec.Hash()), newImage, busy, "inspect image rm run", newID, false},
		{"image not on the daemon: the spec decides", atlsContainer(spec, true, spec.Hash()), "", idle, "inspect image", oldID, false},
	} {
		d := &agentDaemon{t: t, c: tc.c, image: tc.image}
		// fresh runs right before each docker run, after any docker rm.
		fresh := func() error {
			d.calls = append(d.calls, "fresh")
			return nil
		}
		imageOnly = nil
		id, stale, err := Ensure(ctx, d.run, spec, tc.busy, fresh)
		// busy is told when the image is all that changed.
		for _, only := range imageOnly {
			if only != strings.HasPrefix(tc.name, "image rebuilt") {
				t.Errorf("%s: busy told imageOnly %v", tc.name, only)
			}
		}
		want := strings.ReplaceAll(tc.want, "run", "fresh run")
		if err != nil || stale != tc.wantStale || d.verbs() != want || id != tc.wantID {
			t.Errorf("%s: calls %q stale %v id %.4s… err %v; want %q stale %v id %.4s…", tc.name, d.verbs(), stale, id, err, want, tc.wantStale, tc.wantID)
		}
		// By ID only, once checked.
		for _, c := range d.calls {
			if strings.HasPrefix(c, "rm ") && !strings.HasSuffix(c, " "+oldID) || strings.HasPrefix(c, "start ") && !strings.HasSuffix(c, " "+oldID) {
				t.Errorf("%s: %q", tc.name, c)
			}
		}
	}

	// Two atl at once: the loser of the name race uses the winner's
	// container, if it is atl's.
	conflict := errors.New(`docker run: Conflict. The container name "/atl-t-abc123" is already in use`)
	d := &agentDaemon{t: t, runErr: conflict, winner: atlsContainer(spec, false, spec.Hash())}
	if id, _, err := Ensure(ctx, d.run, spec, idle, nil); err != nil || d.verbs() != "inspect run inspect start" || id != oldID {
		t.Errorf("name race: %q, %q, %v", d.verbs(), id, err)
	}
	d = &agentDaemon{t: t, runErr: conflict, winner: &container{Id: oldID}}
	if id, _, err := Ensure(ctx, d.run, spec, idle, nil); !errors.Is(err, ErrNotAgent) || d.verbs() != "inspect run inspect" || id != "" {
		t.Errorf("name race won by a container not atl's: %q, %q, %v", d.verbs(), id, err)
	}
	// Any other failure is reported.
	d = &agentDaemon{t: t, runErr: errors.New("docker run: pull access denied for img")}
	if _, _, err := Ensure(ctx, d.run, spec, idle, nil); err == nil {
		t.Error("a failed docker run was not reported")
	}
	// A failed fresh stops the creation.
	d = &agentDaemon{t: t}
	if _, _, err := Ensure(ctx, d.run, spec, idle, func() error { return errors.New("no") }); err == nil || d.verbs() != "inspect" {
		t.Errorf("failed fresh: %q, %v", d.verbs(), err)
	}
}

// TestEnsurePriorImage: a container whose spec differs only by the image's
// former name (PriorImages: the shared image a workspace's own replaced)
// is stale for its image alone: busy is told imageOnly, so what runs in it
// is looked at. Without PriorImages the same container is a changed spec.
func TestEnsurePriorImage(t *testing.T) {
	ctx := context.Background()
	spec := testSpec()
	prior := spec
	prior.Image = "atelier-task"
	spec.Image = "atelier-task-ws"
	for _, priors := range [][]string{{"atelier-task"}, nil} {
		spec.PriorImages = priors
		var told []bool
		busy := func(only bool) bool { told = append(told, only); return true }
		d := &agentDaemon{t: t, c: atlsContainer(prior, true, prior.Hash()), image: newImage}
		id, stale, err := Ensure(ctx, d.run, spec, busy, nil)
		if err != nil || !stale || id != oldID || len(told) != 1 || told[0] != (priors != nil) {
			t.Errorf("priors %v: stale %v id %.4s err %v, busy told %v", priors, stale, id, err, told)
		}
	}
}

// TestEnsureKnownImageID: with the image's current ID in the spec
// (Spec.ImageID), Ensure tells a container on an older image by it, without
// asking docker for it again; the ID is not part of the hash.
func TestEnsureKnownImageID(t *testing.T) {
	ctx := context.Background()
	spec := testSpec()
	hash := spec.Hash()
	for _, tc := range []struct {
		name, id  string
		busy      bool
		want      string
		wantStale bool
	}{
		{"same image", oldImage, false, "inspect", false},
		{"image rebuilt, idle: replace", newImage, false, "inspect rm run", false},
		{"image rebuilt, sessions running: keep", newImage, true, "inspect", true},
	} {
		spec.ImageID = tc.id
		if spec.Hash() != hash {
			t.Fatalf("%s: the image ID changed the spec's hash", tc.name)
		}
		// docker would answer the other ID: Ensure must not ask.
		d := &agentDaemon{t: t, c: atlsContainer(spec, true, hash), image: "sha256:asked"}
		_, stale, err := Ensure(ctx, d.run, spec, func(bool) bool { return tc.busy }, nil)
		if err != nil || stale != tc.wantStale || d.verbs() != tc.want {
			t.Errorf("%s: calls %q stale %v err %v; want %q stale %v", tc.name, d.verbs(), stale, err, tc.want, tc.wantStale)
		}
	}
}

// TestEnsureMakesHome: $HOME is the home dir of the user running atl,
// which the image has only when built for that path (atelier's images put
// it in /home/<user>; a host may have it in /var/home/<user>). Ensure runs
// homeScript as root in the container it returns, with the user and the
// mount points: in a new one (removed if that fails, so that the next try
// makes it again); in the winner's of a name race (kept if that fails, it is
// theirs); and in one it reuses, once per process (it may predate makeHome,
// or its creator may have died first), kept if that fails and checked again
// next time. Not in one kept although its spec changed (its mounts are not
// the spec's); in one kept for its image alone.
func TestEnsureMakesHome(t *testing.T) {
	spec := testSpec()
	spec.Env["HOME"] = "/var/home/u"
	spec.Mounts = append(spec.Mounts, Mount{Src: "/var/home/u/ws/t", Dst: "/var/home/u/ws/t"})
	ctx := context.Background()
	idle := func(bool) bool { return false }
	busy := func(bool) bool { return true }
	failed := errors.New("docker exec: chown: not permitted")
	conflict := errors.New(`docker run: Conflict. The container name "/atl-t-abc123" is already in use`)
	wantExec := func(name string, d *agentDaemon, id string) {
		t.Helper()
		want := []string{"exec", "-u", "0", id, "sh", "-c", homeScript, "sh", "1000:1000", "/tasks/t", RunMount, "/var/home/u/ws/t"}
		if len(d.execs) != 1 || !slices.Equal(d.execs[0], want) {
			t.Errorf("%s: docker exec %q, want once %q", name, d.execs, want)
		}
	}

	for _, tc := range []struct {
		name    string
		d       *agentDaemon
		busy    func(bool) bool
		want    string // the calls
		exec    string // the container the home is made in; "" none
		wantErr bool
		kept    bool // the container is there afterwards
	}{
		{"new", &agentDaemon{}, idle, "inspect run exec", newID, false, true},
		{"new, home not made", &agentDaemon{rootErr: failed}, idle, "inspect run exec rm", newID, true, false},
		{"name race", &agentDaemon{runErr: conflict, winner: atlsContainer(spec, true, spec.Hash())}, idle,
			"inspect run inspect exec", oldID, false, true},
		{"name race, home not made", &agentDaemon{runErr: conflict, winner: atlsContainer(spec, false, spec.Hash()), rootErr: failed}, idle,
			"inspect run inspect start exec", oldID, true, true},
		{"reused, running", &agentDaemon{c: atlsContainer(spec, true, spec.Hash())}, busy, "inspect image exec", oldID, false, true},
		{"reused, stopped", &agentDaemon{c: atlsContainer(spec, false, spec.Hash())}, idle, "inspect image start exec", oldID, false, true},
		{"reused, home not made", &agentDaemon{c: atlsContainer(spec, true, spec.Hash()), rootErr: failed}, idle,
			"inspect image exec", oldID, true, true},
		{"kept, predates a change", &agentDaemon{c: atlsContainer(spec, true, "old")}, busy, "inspect", "", false, true},
		{"kept, image rebuilt (its mounts are right)", &agentDaemon{c: atlsContainer(spec, true, spec.Hash()), image: newImage}, busy, "inspect image exec", oldID, false, true},
	} {
		homesMade.Clear()
		d := tc.d
		d.t = t
		id, _, err := Ensure(ctx, d.run, spec, tc.busy, nil)
		if (err != nil) != tc.wantErr || d.verbs() != tc.want || (d.c != nil) != tc.kept {
			t.Errorf("%s: calls %q, err %v, kept %v; want %q, an error %v, kept %v", tc.name, d.verbs(), err, d.c != nil, tc.want, tc.wantErr, tc.kept)
		}
		if tc.wantErr && (id != "" || !strings.Contains(err.Error(), "/var/home/u")) {
			t.Errorf("%s: %.4s…, %v; want no container, and an error that names the home", tc.name, id, err)
		}
		if tc.exec != "" {
			wantExec(tc.name, d, tc.exec)
		} else if len(d.execs) != 0 {
			t.Errorf("%s: docker exec %q", tc.name, d.execs)
		}
		// Once made, not again in this process; if not, again (in a new
		// container if it was removed).
		d.calls, d.execs, d.rootErr = nil, nil, nil
		if _, _, err := Ensure(ctx, d.run, spec, tc.busy, nil); err != nil {
			t.Errorf("%s, again: %v", tc.name, err)
		}
		if again := len(d.execs) != 0; again != tc.wantErr {
			t.Errorf("%s, again: docker exec %q", tc.name, d.execs)
		}
	}

	// Without $HOME in the spec, nothing to make.
	homesMade.Clear()
	d := &agentDaemon{t: t}
	if _, _, err := Ensure(ctx, d.run, testSpec(), idle, nil); err != nil || d.verbs() != "inspect run" {
		t.Errorf("no $HOME: %q, %v", d.verbs(), err)
	}
}

// TestHomeScript runs homeScript with a real sh, in a temp dir that stands
// for the container's file system, chown stubbed (it logs what it is
// given): as root in a container, -O is true of root-owned files; here,
// of the test user's, which the stand-in user 4242 is not.
func TestHomeScript(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	log := filepath.Join(root, "chown.log")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	stub := "#!/bin/sh\necho \"$*\" >> '" + log + "'\n"
	if err := os.WriteFile(filepath.Join(bin, "chown"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, "var", "home", "u")
	in := func(p string) string { return filepath.Join(home, p) }
	script := func(user string, mounts ...string) []string {
		t.Helper()
		os.Remove(log)
		cmd := exec.Command("sh", append([]string{"-c", homeScript, "sh", user}, mounts...)...)
		cmd.Env = append(os.Environ(), "HOME="+home, "PATH="+bin+":"+os.Getenv("PATH"))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("homeScript: %v: %s", err, out)
		}
		b, _ := os.ReadFile(log)
		var got []string
		for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			if l != "" && !slices.Contains(got, l) {
				got = append(got, l)
			}
		}
		slices.Sort(got)
		return got
	}
	chowned := func(paths ...string) []string {
		var out []string
		for _, p := range paths {
			out = append(out, "-h -- 4242:4242 "+p)
		}
		slices.Sort(out)
		return out
	}

	// A mount at or above $HOME: its files are the host's; nothing done.
	if got := script("4242:4242", filepath.Join(root, "var")); len(got) != 0 || fileExists(home) {
		t.Errorf("mount above $HOME: %q, home made %v", got, fileExists(home))
	}
	// A missing $HOME is made, and handed to the user.
	if got, want := script("4242:4242", "/tasks/t"), chowned(home); !slices.Equal(got, want) || !fileExists(home) {
		t.Errorf("missing $HOME: %q, made %v; want %q", got, fileExists(home), want)
	}

	// What docker makes for mounts below $HOME: the directories between are
	// handed to the user, not the mount points, nor what lies in a mount,
	// nor anything through a symlink.
	elsewhere := filepath.Join(root, "elsewhere")
	for _, d := range []string{in("ws/tasks/t"), in("ws/repos/api/.git"), in("m/sub/inner"), filepath.Join(elsewhere, "x", "y"), filepath.Join(root, "other", "z")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(elsewhere, in("link")); err != nil {
		t.Fatal(err)
	}
	mounts := []string{in("ws/tasks/t"), in("ws/repos/api/.git"), in("m"), in("m/sub/inner"), in("link/x/y"), filepath.Join(root, "other", "z"), RunMount}
	want := chowned(home, in("ws"), in("ws/tasks"), in("ws/repos"), in("ws/repos/api"))
	if got := script("4242:4242", mounts...); !slices.Equal(got, want) {
		t.Errorf("chowned:\n got %q\nwant %q", got, want)
	}
	// What is the user's already is left alone.
	if got := script(fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()), mounts...); len(got) != 0 {
		t.Errorf("the user's already: chowned %q", got)
	}
}

func fileExists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// container is a fake daemon's only container, for Runners that answer
// docker inspect --format as Docker does.
type container struct {
	Id     string
	Image  string
	State  struct{ Running bool }
	Config struct{ Labels map[string]string }
}

// inspectFormat answers `docker inspect ... --format F <name>` for c.
func (c *container) inspect(t *testing.T, args []string) string {
	t.Helper()
	f := ""
	for i, a := range args {
		if a == "--format" || a == "-f" {
			f = args[i+1]
		}
	}
	tmpl, err := template.New("f").Funcs(template.FuncMap{"json": func(v any) string {
		b, _ := json.Marshal(v)
		return string(b)
	}}).Parse(f)
	if err != nil {
		t.Fatalf("format %q: %v", f, err)
	}
	var b strings.Builder
	if err := tmpl.Execute(&b, c); err != nil {
		t.Fatalf("format %q: %v", f, err)
	}
	return b.String()
}

// TestEnsureAdoptsOnlyItsOwn: a container that merely has the task
// container's name is not adopted, replaced or removed: only one that
// carries atelier.agent=<id> and no atelier.task label is atl's (a task
// cannot create one through its gate, but a container takes its image's
// labels). Ensure fails with one line that names it.
func TestEnsureAdoptsOnlyItsOwn(t *testing.T) {
	spec := testSpec()
	const cid = "9999999999999999999999999999999999999999999999999999999999999999"
	for name, labels := range map[string]map[string]string{
		"no labels":            {},
		"another task's agent": {LabelAgent: "t-other1", labelSpec: spec.Hash()},
		"a task's container":   {LabelAgent: spec.ID, LabelTask: "t-other1", labelSpec: spec.Hash()},
		"a task's, other spec": {LabelAgent: spec.ID, LabelTask: "t-other1", labelSpec: "old"},
	} {
		c := &container{Id: cid}
		c.State.Running = true
		c.Config.Labels = labels
		var calls []string
		run := func(_ context.Context, args ...string) (string, error) {
			calls = append(calls, args[0])
			if args[0] == "inspect" {
				return c.inspect(t, args), nil
			}
			return "", nil
		}
		got, _, err := Ensure(context.Background(), run, spec, func(bool) bool { return false }, nil)
		if err == nil || got != "" {
			t.Errorf("%s: adopted (%q, %v)", name, got, err)
			continue
		}
		if msg := err.Error(); !strings.Contains(msg, "atl-"+spec.ID) || strings.Contains(msg, "\n") {
			t.Errorf("%s: error %q; want one line naming the container", name, msg)
		}
		if !slices.Equal(calls, []string{"inspect"}) {
			t.Errorf("%s: docker calls %q; want the inspect only (nothing removed or started)", name, calls)
		}
	}
	// Its own: adopted by ID, started if stopped.
	c := &container{Id: cid}
	c.Config.Labels = map[string]string{LabelAgent: spec.ID, labelSpec: spec.Hash()}
	var calls []string
	run := func(_ context.Context, args ...string) (string, error) {
		calls = append(calls, strings.Join(args, " "))
		if args[0] == "inspect" {
			return c.inspect(t, args), nil
		}
		return "", nil
	}
	got, stale, err := Ensure(context.Background(), run, spec, nil, nil)
	if err != nil || stale || got != cid || calls[len(calls)-1] != "start "+cid {
		t.Errorf("own container: %q %v %v, calls %q", got, stale, err, calls)
	}
}

// TestAgents: the task containers of many sandboxes are found in two docker
// calls (ps, then one inspect), checked as Agent checks one; a container
// removed between the two is skipped.
func TestAgents(t *testing.T) {
	const (
		ownID      = "1111111111111111111111111111111111111111111111111111111111111111"
		impostorID = "2222222222222222222222222222222222222222222222222222222222222222"
		strangerID = "3333333333333333333333333333333333333333333333333333333333333333"
	)
	own := &container{Id: ownID, Image: oldImage}
	own.State.Running = true
	own.Config.Labels = map[string]string{LabelAgent: "t-a", labelSpec: "h"}
	impostor := &container{Id: impostorID} // has t-b's name, another sandbox's label
	impostor.Config.Labels = map[string]string{LabelAgent: "t-other"}
	stranger := &container{Id: strangerID} // not one of the sandboxes asked for
	stranger.Config.Labels = map[string]string{LabelAgent: "t-x"}
	byID := map[string]*container{ownID: own, impostorID: impostor, strangerID: stranger}
	ids := []string{"t-a", "t-b", "t-c"} // t-c has no container

	agents := func(gone string) (map[string]AgentContainer, map[string]error, []string, error) {
		var calls []string
		run := func(_ context.Context, args ...string) (string, error) {
			calls = append(calls, strings.Join(args, " "))
			switch args[0] {
			case "ps":
				if !slices.Contains(args, "label="+LabelAgent) {
					t.Fatalf("docker ps not filtered on %s: %q", LabelAgent, args)
				}
				return ownID + " atl-t-a\n" + impostorID + " atl-t-b\n" + strangerID + " atl-t-x", nil
			case "inspect":
				var lines []string
				for _, cid := range args[5:] { // inspect --type container --format F <ids>
					if cid == gone {
						return "", errors.New("docker inspect: Error: No such container: " + cid)
					}
					lines = append(lines, byID[cid].inspect(t, args))
				}
				return strings.Join(lines, "\n"), nil
			}
			return "", fmt.Errorf("unexpected docker %q", args)
		}
		found, bad, err := Agents(context.Background(), run, ids)
		return found, bad, calls, err
	}

	found, bad, calls, err := agents("")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]AgentContainer{"t-a": {ID: ownID, Running: true, Hash: "h", Image: oldImage}}
	if len(calls) != 2 || !strings.HasPrefix(calls[1], "inspect ") || !strings.HasSuffix(calls[1], " "+ownID+" "+impostorID) {
		t.Errorf("docker calls %q; want ps, then one inspect of t-a's and t-b's", calls)
	}
	if len(found) != 1 || found["t-a"] != want["t-a"] {
		t.Errorf("found %+v; want %+v", found, want)
	}
	if len(bad) != 1 || !errors.Is(bad["t-b"], ErrNotAgent) || !strings.Contains(bad["t-b"].Error(), "atl-t-b") {
		t.Errorf("bad %v; want t-b's, not atl's", bad)
	}

	// t-b's is removed after the listing: each is asked alone, t-b's skipped.
	found, bad, calls, err = agents(impostorID)
	if err != nil || len(calls) != 4 || len(found) != 1 || found["t-a"] != want["t-a"] || len(bad) != 0 {
		t.Errorf("after a removal: found %+v, bad %v, err %v, calls %q", found, bad, err, calls)
	}

	// No sandbox: no docker call.
	if found, bad, err := Agents(context.Background(), func(context.Context, ...string) (string, error) {
		t.Fatal("docker called")
		return "", nil
	}, nil); err != nil || len(found) != 0 || len(bad) != 0 {
		t.Errorf("no ids: %v %v %v", found, bad, err)
	}

	// docker fails: the error, nothing found.
	down := errors.New("docker ps: Cannot connect to the Docker daemon")
	if found, _, err := Agents(context.Background(), func(context.Context, ...string) (string, error) {
		return "", down
	}, ids); err != down || found != nil {
		t.Errorf("docker down: %v %v", found, err)
	}
}

// TestCleanup: Cleanup removes atl's task container and what carries the
// task's label: containers, then images, networks and volumes. Of the
// images, each tag in the task's namespace (atl_abc123) and by ID each one
// with no tag, never forced; a tag elsewhere (an image built outside the
// task on the task's has its label) is left.
func TestCleanup(t *testing.T) {
	inspect := "inspect --type container --format {{.Id}} {{.State.Running}} {{.Image}} {{json .Config.Labels}} atl-t-abc123"
	web, untagged := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
	images := web + " atl_abc123-web:latest\n" + web + " myapp:latest\n" + untagged + " <none>:<none>\n" +
		"sha256:" + strings.Repeat("c", 64) + " atl_abc123/tool:1"
	rest := []string{
		"ps -aq --filter label=atelier.task=t-abc123",
		"network ls -q --filter label=atelier.task=t-abc123",
		"volume ls -q --filter label=atelier.task=t-abc123",
		"image ls --no-trunc --filter label=atelier.task=t-abc123 --format {{.ID}} {{.Repository}}:{{.Tag}}",
		"rm -f -v c1 c2",
		"image rm atl_abc123-web:latest",
		"image rm " + untagged,
		"image rm atl_abc123/tool:1",
		"volume rm -f v1",
	}
	for _, tc := range []struct {
		name, out string
		err       error
		want      []string
		wantErr   bool
	}{
		{"atl's container", oldID + ` true sha256:0a {"atelier.agent":"t-abc123","atelier.spec":"x"}`, nil,
			append([]string{inspect, "rm -f " + oldID}, rest...), false},
		{"none", "", errors.New("docker inspect: Error: No such container: atl-t-abc123"), append([]string{inspect}, rest...), false},
		// One that merely has the name is not atl's to remove: left, and reported.
		{"another's of that name", oldID + ` true sha256:0a {"atelier.agent":"t-abc123","atelier.task":"t-other1"}`, nil,
			append([]string{inspect}, rest...), true},
	} {
		s := &script{}
		s.answer("inspect", tc.out, tc.err)
		s.answer("ps", "c1\nc2", nil)
		s.answer("network ls", "", nil)
		s.answer("volume ls", "v1", nil)
		s.answer("image ls", images, nil)
		err := Cleanup(context.Background(), s.run, "t-abc123")
		if (err != nil) != tc.wantErr || tc.wantErr && !errors.Is(err, ErrNotAgent) {
			t.Errorf("%s: Cleanup: %v", tc.name, err)
		}
		if !slices.Equal(s.calls, tc.want) {
			t.Errorf("%s: calls:\n got %q\nwant %q", tc.name, s.calls, tc.want)
		}
	}
	// A failure does not stop the rest, and is reported.
	s := &script{}
	s.answer("inspect", "", errors.New("docker inspect: Error: No such container: atl-t-abc123"))
	s.answer("ps", "", errors.New("docker ps: daemon down"))
	s.answer("volume ls", "v1", nil)
	if err := Cleanup(context.Background(), s.run, "t-abc123"); err == nil || !slices.Contains(s.calls, "volume rm -f v1") {
		t.Errorf("after a failure: err %v, calls %q", err, s.calls)
	}
}

// TestRemoveVolumes: of a task's ledger names, RemoveVolumes removes,
// each inspected just before, only the volumes still there that Docker
// named (its anonymous label, or a full ID for a name) and that carry no
// task's label: never a named volume without the label (a container that
// mounts the user's own volume put it in the ledger), never one with
// another task's label, and the task's own labelled ones are Cleanup's.
// A plain volume rm, never -f: one in use is kept and returned, one gone
// is skipped, and a failure does not stop the others.
func TestRemoveVolumes(t *testing.T) {
	anon, old, inUse, raced := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64), strings.Repeat("d", 64)
	theirs, own := strings.Repeat("e", 64), strings.Repeat("f", 64)
	inspect := "volume inspect --format {{json .Labels}} "
	s := &script{}
	s.answer(inspect+anon, `{"com.docker.volume.anonymous":""}`, nil)
	s.answer(inspect+old, "null", nil) // docker before 23: no label, a full ID
	s.answer(inspect+"pgdata", `{"com.docker.compose.volume":"pgdata"}`, nil)
	s.answer(inspect+"cache", "null", nil)
	s.answer(inspect+theirs, `{"com.docker.volume.anonymous":"","atelier.task":"other-123456"}`, nil)
	s.answer(inspect+own, `{"com.docker.volume.anonymous":"","atelier.task":"t-abc123"}`, nil)
	s.answer(inspect+"gone", "", errors.New("docker volume: Error response from daemon: get gone: no such volume"))
	s.answer(inspect+inUse, `{"com.docker.volume.anonymous":""}`, nil)
	s.answer(inspect+raced, `{"com.docker.volume.anonymous":""}`, nil)
	s.answer("volume rm "+inUse, "", errors.New("docker volume: Error response from daemon: remove "+inUse+": volume is in use - [0123456789ab]"))
	s.answer("volume rm "+raced, "", errors.New("docker volume: Error response from daemon: get "+raced+": no such volume"))
	kept, err := RemoveVolumes(context.Background(), s.run, []string{anon, old, "pgdata", "cache", theirs, own, "gone", inUse, raced})
	if err != nil {
		t.Fatalf("RemoveVolumes: %v", err)
	}
	if !slices.Equal(kept, []string{inUse}) {
		t.Errorf("in use %q", kept)
	}
	want := []string{
		inspect + anon, "volume rm " + anon,
		inspect + old, "volume rm " + old,
		inspect + "pgdata", inspect + "cache", inspect + theirs, inspect + own, inspect + "gone",
		inspect + inUse, "volume rm " + inUse,
		inspect + raced, "volume rm " + raced,
	}
	if !slices.Equal(s.calls, want) {
		t.Errorf("calls:\n got %q\nwant %q", s.calls, want)
	}

	// Docker down: every inspect fails; nothing is removed, each failure
	// is in the error, and the others are still tried.
	down := errors.New("docker volume: Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?")
	s = &script{}
	s.answer("volume", "", down)
	kept, err = RemoveVolumes(context.Background(), s.run, []string{anon, old})
	if err == nil || !strings.Contains(err.Error(), "volume "+anon+": ") || !strings.Contains(err.Error(), "volume "+old+": ") || kept != nil {
		t.Errorf("Docker down: kept %q, err %v", kept, err)
	}
	if want := []string{inspect + anon, inspect + old}; !slices.Equal(s.calls, want) {
		t.Errorf("Docker down: calls %q", s.calls)
	}

	// A removal that fails otherwise is an error; the next is tried.
	s = &script{}
	s.answer(inspect, `{"com.docker.volume.anonymous":""}`, nil)
	s.answer("volume rm "+anon, "", errors.New("docker volume: Error response from daemon: permission denied"))
	if _, err := RemoveVolumes(context.Background(), s.run, []string{anon, old}); err == nil || !strings.Contains(err.Error(), "permission denied") ||
		!slices.Contains(s.calls, "volume rm "+old) {
		t.Errorf("a failed removal: err %v, calls %q", err, s.calls)
	}

	// Cancelled: nothing more is tried.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s = &script{}
	if _, err := RemoveVolumes(ctx, s.run, []string{anon}); !errors.Is(err, context.Canceled) || len(s.calls) != 0 {
		t.Errorf("cancelled: err %v, calls %q", err, s.calls)
	}
}

// TestCleanupImageInUse: an image of the task that a container outside it
// still uses stays, with an error that names those containers and the
// task of each that has a task's label; docker's own error when docker
// cannot say which.
func TestCleanupImageInUse(t *testing.T) {
	conflict := errors.New(`docker image: Error response from daemon: conflict: unable to remove repository reference "atl_abc123-web:latest" (must force) - container 0123456789ab is using its referenced image aaaaaaaaaaaa`)
	for _, tc := range []struct {
		users string
		err   error
		want  string
	}{
		{"other-web shop-4a2f21\nmine", nil, "image atl_abc123-web:latest is still used by container other-web (task shop-4a2f21), container mine"},
		{"", errors.New("docker ps: daemon down"), conflict.Error()},
	} {
		s := &script{}
		s.answer("inspect", "", errors.New("docker inspect: Error: No such container: atl-t-abc123"))
		s.answer("image ls", "sha256:"+strings.Repeat("a", 64)+" atl_abc123-web:latest", nil)
		s.answer("image rm", "", conflict)
		s.answer("ps -a --filter ancestor=atl_abc123-web:latest", tc.users, tc.err)
		if err := Cleanup(context.Background(), s.run, "t-abc123"); err == nil || err.Error() != tc.want {
			t.Errorf("Cleanup = %v; want %s", err, tc.want)
		}
	}
}

func TestInstallBin(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "atl")
	if err := os.WriteFile(src, []byte("v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	run := filepath.Join(dir, "run")
	dst := filepath.Join(run, "bin", "atl")
	if err := InstallBin(src, run); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(dst)
	if err != nil || fi.Mode().Perm()&0o111 == 0 {
		t.Fatalf("installed copy: %v %v", fi, err)
	}
	// Unchanged: the copy is left alone (same inode).
	if err := InstallBin(src, run); err != nil {
		t.Fatal(err)
	}
	if again, _ := os.Stat(dst); !os.SameFile(fi, again) {
		t.Error("an unchanged binary was copied again")
	}
	// Changed: replaced.
	if err := os.WriteFile(src, []byte("version two"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := InstallBin(src, run); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dst); string(b) != "version two" {
		t.Errorf("copy = %q", b)
	}
	// The copy relay's tools are links to it, also put back when something
	// else is in their place.
	links := func() {
		t.Helper()
		for _, name := range []string{"wl-copy", "wl-paste"} {
			path := filepath.Join(run, "bin", name)
			if target, err := os.Readlink(path); err != nil || target != "atl" {
				t.Errorf("%s: link to %q, %v; want a link to atl", name, target, err)
			}
			if b, _ := os.ReadFile(path); string(b) != "version two" {
				t.Errorf("%s reads %q, want the atl copy", name, b)
			}
		}
	}
	links()
	if err := os.Remove(filepath.Join(run, "bin", "wl-copy")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(run, "bin", "wl-copy"), []byte("other"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := InstallBin(src, run); err != nil {
		t.Fatal(err)
	}
	links()
	if entries, _ := os.ReadDir(filepath.Join(run, "bin")); len(entries) != 3 {
		t.Errorf("bin has %d entries, want atl and its two links", len(entries))
	}
}

// Launches in one task, from several atl processes, install the binary at
// once: each gets the copy and its links, and no temp file is left.
func TestInstallBinConcurrent(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "atl")
	if err := os.WriteFile(src, []byte("v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	for round := 0; round < 50; round++ {
		run := filepath.Join(dir, fmt.Sprintf("run-%d", round))
		var wg sync.WaitGroup
		errs := make(chan error, 8)
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := InstallBin(src, run); err != nil {
					errs <- err
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("round %d: %v", round, err)
		}
		entries, _ := os.ReadDir(filepath.Join(run, "bin"))
		if len(entries) != 3 {
			t.Fatalf("round %d: bin has %v, want atl and its two links", round, entries)
		}
	}
}

// TestBuildImagesScript: build-images, executable, builds the base image
// only (the Dockerfile's base stage, from the checkout), with its arguments
// passed on, and names the next step, atl image build (with --base for
// another name than atelier-base). A fake docker records the calls.
func TestBuildImagesScript(t *testing.T) {
	script, err := filepath.Abs(filepath.Join("..", "..", "build-images"))
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(script); err != nil || fi.Mode()&0o111 != 0o111 {
		t.Errorf("build-images is not executable: %v, %v", fi, err)
	}
	bin := t.TempDir()
	log := filepath.Join(bin, "log")
	fake := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + log + "\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	run := func(base string, args ...string) ([]string, string, error) {
		os.Remove(log)
		cmd := exec.Command("sh", append([]string{script}, args...)...)
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "ATL_BASE_IMAGE="+base)
		out, err := cmd.CombinedOutput()
		b, _ := os.ReadFile(log)
		var calls []string
		for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			if l != "" {
				calls = append(calls, l)
			}
		}
		return calls, string(out), err
	}
	calls, out, err := run("", "--no-cache", "--pull")
	if err != nil || len(calls) != 1 || calls[0] != "build --target base -t "+BaseImage+" --no-cache --pull "+root ||
		!strings.Contains(out, "built "+BaseImage+" (base)") || !strings.Contains(out, "next: "+BuildImage+" --agents <list>") || strings.Contains(out, "--base") {
		t.Errorf("default: %q %q %v", calls, out, err)
	}
	calls, out, err = run("mybase")
	if err != nil || len(calls) != 1 || calls[0] != "build --target base -t mybase "+root ||
		!strings.Contains(out, "next: "+BuildImage+" --agents <list> --base mybase") {
		t.Errorf("ATL_BASE_IMAGE=mybase: %q %q %v", calls, out, err)
	}
}

// TestRunning: the running containers of a sandbox are its task container
// and those it created through its gate, by name.
func TestRunning(t *testing.T) {
	s := &script{}
	s.answer("ps --filter label=atelier.agent=t-abc123", "atl-t-abc123\n", nil)
	s.answer("ps --filter label=atelier.task=t-abc123", "t-abc123-db-1\nt-abc123-web-1\n", nil)
	got, err := Running(context.Background(), s.run, "t-abc123")
	if want := []string{"atl-t-abc123", "t-abc123-db-1", "t-abc123-web-1"}; err != nil || !slices.Equal(got, want) {
		t.Fatalf("Running = %q, %v; want %q", got, err, want)
	}
	s.answer("ps --filter label=atelier.agent=t-abc123", "", errors.New("docker ps: daemon down"))
	if _, err := Running(context.Background(), s.run, "t-abc123"); err == nil {
		t.Fatal("Running without a daemon")
	}
}

// TestTagged: what carries each sandbox's atelier.task label, counted by
// kind; an image listed under two tags counts once, by its label.
func TestTagged(t *testing.T) {
	img1, img2 := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
	s := &script{}
	s.answer("ps -a --filter label=atelier.task", "t-abc123\nt-abc123\nu-def456\n", nil)
	s.answer("network ls --filter label=atelier.task", "t-abc123\n", nil)
	s.answer("volume ls --filter label=atelier.task", "u-def456\n", nil)
	s.answer("image ls -q --no-trunc --filter label=atelier.task", img2+"\n"+img1+"\n"+img2+"\n", nil)
	s.answer("image inspect", "t-abc123\nt-abc123\n", nil)
	got, err := Tagged(context.Background(), s.run)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"t-abc123": "2 containers, 1 network, 2 images", "u-def456": "1 container, 1 volume"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Tagged = %q, want %q", got, want)
	}
	if last := s.calls[len(s.calls)-1]; last != `image inspect --format {{index .Config.Labels "atelier.task"}} `+img1+" "+img2 {
		t.Errorf("image inspect call %q", last)
	}
	s.answer("volume ls --filter label=atelier.task", "", errors.New("docker volume: daemon down"))
	if _, err := Tagged(context.Background(), s.run); err == nil {
		t.Fatal("Tagged without a daemon")
	}
}

// SameImage reads both references as dockerd does: the default domain,
// library/ and latest are implied; the domain is in any case.
func TestSameImage(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"postgres", "postgres:latest", true},
		{"postgres", "docker.io/library/postgres:latest", true},
		{"index.docker.io/library/postgres:16", "postgres:16", true},
		{"GHCR.io/andreujuanc/atelier-base:v1", "ghcr.io/andreujuanc/atelier-base:v1", true},
		{"postgres:16", "postgres:15", false},
		{"postgres:16", "postgres", false},
		{"me/postgres", "postgres", false},
		{"postgres@sha256:" + strings.Repeat("a", 64), "postgres", false},
		{"postgres:16@sha256:" + strings.Repeat("a", 64), "postgres:16", true},
		{"postgres:16@sha256:" + strings.Repeat("a", 64), "postgres:16@sha256:" + strings.Repeat("b", 64), false},
		{"Not A Ref", "Not A Ref", false},
		{"", "", false},
	} {
		if got := SameImage(c.a, c.b); got != c.want {
			t.Errorf("SameImage(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}
