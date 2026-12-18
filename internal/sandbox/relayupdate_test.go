package sandbox

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// relayChild is the test binary as `atl relay` (see TestMain): a relay of
// both sockets in $RELAY_DIR for the gate of $RELAY_GATE_FILE, on the
// loopback, that moves to the atl at $RELAY_BIN.
func relayChild() int {
	if len(os.Args) < 2 || os.Args[1] != "relay" {
		return 2
	}
	if code, ok := adoptsArgs(os.Args[2:]); ok {
		return code
	}
	r := &relayServer{gateFile: os.Getenv("RELAY_GATE_FILE"), host: "127.0.0.1", dir: os.Getenv("RELAY_DIR"), docker: true,
		bin: os.Getenv("RELAY_BIN"), wait: 3 * time.Second, logf: log.New(os.Stderr, "", 0).Printf}
	r.main()
	return 0
}

// newGateLab is a tcpLab without its relay: the gate, and the relay's dir.
func newGateLab(t *testing.T) *tcpLab {
	t.Helper()
	dir, err := os.MkdirTemp("", "rl") // short: socket paths
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	l := &tcpLab{runDir: filepath.Join(dir, "run"), relay: filepath.Join(dir, "relay"), task: &fakeTask{}}
	if err := os.Mkdir(l.relay, 0o700); err != nil {
		t.Fatal(err)
	}
	var upstream string
	l.d, upstream = newDaemon(t)
	l.startGate(t, upstream)
	return l
}

// installTestAtl installs the test binary, with modification time mtime,
// in runDir as InstallBin does for atl; it returns the installed file.
func installTestAtl(t *testing.T, runDir string, mtime time.Time) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "atl")
	in, err := os.Open(exe)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.OpenFile(src, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, in); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(src, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	if err := InstallBin(src, runDir); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(runDir, "bin", "atl")
}

// relayProc is a relay in a process of its own (relayChild), started from
// bin, which it moves to when it changes.
type relayProc struct {
	cmd    *exec.Cmd
	log    syncBuffer
	exited chan struct{}
}

func startRelayProc(t *testing.T, l *tcpLab, bin string) *relayProc {
	t.Helper()
	p := &relayProc{exited: make(chan struct{})}
	p.cmd = exec.Command(bin, "relay")
	p.cmd.Env = append(os.Environ(), "ATL_SANDBOX_TEST_RELAY=1", "RELAY_DIR="+l.relay,
		"RELAY_GATE_FILE="+tcpPath(l.runDir), "RELAY_BIN="+bin)
	p.cmd.Stderr = &p.log
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { p.cmd.Wait(); close(p.exited) }()
	t.Cleanup(func() {
		p.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-p.exited:
		case <-time.After(5 * time.Second):
			p.cmd.Process.Kill()
			<-p.exited
		}
		if t.Failed() {
			t.Logf("the relay's log:\n%s", p.log.String())
		}
	})
	until(func() bool {
		return fileExists(filepath.Join(l.relay, "docker.sock")) && fileExists(filepath.Join(l.relay, "atl.sock"))
	})
	return p
}

// runs reports whether p still runs, the binary at bin.
func (p *relayProc) runs(bin string) error {
	select {
	case <-p.exited:
		return fmt.Errorf("the relay exited: %v", p.cmd.ProcessState)
	default:
	}
	exe, err := os.Stat("/proc/" + strconv.Itoa(p.cmd.Process.Pid) + "/exe")
	if err != nil {
		return err
	}
	if fi, err := os.Stat(bin); err != nil || !os.SameFile(exe, fi) {
		return fmt.Errorf("the relay does not run %s (%v)", bin, err)
	}
	return nil
}

func note(sock string) error {
	code, _, err := Ask(sock, ControlRequest{Op: OpNote}, nil, io.Discard, io.Discard, 10*time.Second)
	if err == nil && code != 5 {
		err = errors.New("exit " + strconv.Itoa(code))
	}
	return err
}

// TestRelayMovesToANewAtl: a relay execs the atl installed after it
// started, in the same process, once a client connects; the client is
// served, by the new relay, and so is the Docker socket. Clients that
// connect meanwhile always find the sockets there and listening.
func TestRelayMovesToANewAtl(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("execs a Linux relay")
	}
	l := newGateLab(t)
	inst := filepath.Join(filepath.Dir(l.runDir), "inst")
	bin := installTestAtl(t, inst, time.Unix(1e9, 0))
	p := startRelayProc(t, l, bin)
	ctl := filepath.Join(l.relay, "atl.sock")
	if err := note(ctl); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(p.log.String(), "moves") {
		t.Errorf("the relay moved without a new atl:\n%s", p.log.String())
	}

	installTestAtl(t, inst, time.Unix(2e9, 0))
	if err := note(ctl); err != nil {
		t.Fatalf("the note that finds a new atl: %v", err)
	}
	if err := p.runs(bin); err != nil {
		t.Fatal(err)
	}
	if log := p.log.String(); !strings.Contains(log, "took over 2 sockets and 1 clients") {
		t.Errorf("the new relay did not get the client that set the move off:\n%s", log)
	}
	resp, err := l.docker().Get("http://docker/v1.45/containers/json")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("docker ps through the new relay: %d", resp.StatusCode)
	}

	// Again, with clients connecting all along.
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	var failed []error
	for _, sock := range []string{ctl, filepath.Join(l.relay, "docker.sock")} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				c, err := net.Dial("unix", sock)
				if err != nil {
					mu.Lock()
					failed = append(failed, err)
					mu.Unlock()
					continue
				}
				c.Close()
				time.Sleep(time.Millisecond)
			}
		}()
	}
	time.Sleep(50 * time.Millisecond)
	installTestAtl(t, inst, time.Unix(3e9, 0))
	err = note(ctl)
	time.Sleep(50 * time.Millisecond)
	close(stop)
	wg.Wait()
	if err != nil {
		t.Errorf("a note while clients connect: %v", err)
	}
	if len(failed) > 0 {
		t.Errorf("%d connections failed while the relay moved, the first: %v", len(failed), failed[0])
	}
	if err := p.runs(bin); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(p.log.String(), "took over"); n != 2 {
		t.Errorf("%d moves; want 2:\n%s", n, p.log.String())
	}
}

// TestRelayStaysOnAnAtlItCannotRun: a new atl that does not run (not
// executable) leaves the relay as it was, serving; it is tried once, not
// for every client. The next one it moves to.
func TestRelayStaysOnAnAtlItCannotRun(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("execs a Linux relay")
	}
	l := newGateLab(t)
	inst := filepath.Join(filepath.Dir(l.runDir), "inst")
	bin := installTestAtl(t, inst, time.Unix(1e9, 0))
	p := startRelayProc(t, l, bin)
	ctl := filepath.Join(l.relay, "atl.sock")
	if err := note(ctl); err != nil {
		t.Fatal(err)
	}
	old, err := os.Stat("/proc/" + strconv.Itoa(p.cmd.Process.Pid) + "/exe")
	if err != nil {
		t.Fatal(err)
	}

	tmp := bin + ".tmp"
	if err := os.WriteFile(tmp, []byte("not atl\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, bin); err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		if err := note(ctl); err != nil {
			t.Fatalf("note %d after a bad atl: %v", i, err)
		}
	}
	if exe, err := os.Stat("/proc/" + strconv.Itoa(p.cmd.Process.Pid) + "/exe"); err != nil || !os.SameFile(exe, old) {
		t.Errorf("the relay no longer runs the atl it started from: %v", err)
	}
	if n := strings.Count(p.log.String(), "stays on this atl"); n != 1 {
		t.Errorf("%d tries of the bad atl; want 1:\n%s", n, p.log.String())
	}

	installTestAtl(t, inst, time.Unix(2e9, 0))
	if err := note(ctl); err != nil {
		t.Fatal(err)
	}
	if err := p.runs(bin); err != nil {
		t.Fatal(err)
	}
}

// TestRelayTakesOverItsSockets: a relay takes over the sockets handed to
// it that listen where its own would, and makes the others anew, closing
// what it was handed; a client handed over is served.
func TestRelayTakesOverItsSockets(t *testing.T) {
	l := newGateLab(t)
	ctl, docker := filepath.Join(l.relay, "atl.sock"), filepath.Join(l.relay, "docker.sock")
	other := filepath.Join(l.relay, "other.sock")
	listen := func(path string) *net.UnixListener {
		ul, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		return ul
	}
	// fd is a descriptor of c of its own, for the relay to take; c is closed.
	fd := func(c interface {
		File() (*os.File, error)
		Close() error
	}) int {
		f, err := c.File()
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		n, err := syscall.Dup(int(f.Fd()))
		if err != nil {
			t.Fatal(err)
		}
		if ul, ok := c.(*net.UnixListener); ok {
			ul.SetUnlinkOnClose(false)
		}
		c.Close()
		return n
	}
	dl := listen(docker)
	client, err := net.Dial("unix", docker)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	accepted, err := dl.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	h := relayHandover{Socks: map[string]int{docker: fd(dl), ctl: fd(listen(other))}, Conns: []handedConn{{Ch: chanDocker, FD: fd(accepted)}}}
	b, _ := json.Marshal(h)
	t.Setenv(relayHandoverVar, string(b))

	var logged syncBuffer
	r := &relayServer{gateFile: tcpPath(l.runDir), host: "127.0.0.1", dir: l.relay, docker: true, wait: 3 * time.Second,
		logf: func(f string, a ...any) { fmt.Fprintf(&logged, f+"\n", a...) }}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("relay: %v", err)
		}
	}()

	client.SetDeadline(time.Now().Add(10 * time.Second))
	io.WriteString(client, "GET /v1.45/containers/json HTTP/1.0\r\nHost: d\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(client), nil)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Errorf("the client handed over: %v %v", resp, err)
	}
	if err := note(ctl); err != nil {
		t.Errorf("the control socket made anew: %v", err)
	}
	resp, err = l.docker().Get("http://docker/v1.45/containers/json")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("the Docker socket taken over: %d", resp.StatusCode)
	}
	if _, ok := os.LookupEnv(relayHandoverVar); ok {
		t.Errorf("$%s is still set", relayHandoverVar)
	}
	if c, err := net.Dial("unix", other); err == nil {
		c.Close()
		t.Errorf("the socket handed over for %s still listens on %s", ctl, other)
	}
	if log := logged.String(); !strings.Contains(log, "listening on "+other) || !strings.Contains(log, "took over 1 sockets and 1 clients") {
		t.Errorf("log:\n%s", log)
	}
}

func TestAdoptsArgs(t *testing.T) {
	for args, want := range map[string]int{"--adopts 1": 0, "--adopts 2": 1, "--adopts": -1, "": -1, "-x 1": -1} {
		code, ok := adoptsArgs(strings.Fields(args))
		if !ok {
			code = -1
		}
		if code != want {
			t.Errorf("%q: %d; want %d", args, code, want)
		}
	}
}
