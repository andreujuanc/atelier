package sandbox

import (
	"bufio"
	"bytes"
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestTransportFromEnv: tcp by default where Docker runs in a VM (not
// Linux), unix on Linux; either asked for by name; anything else, a listen
// address that is not an IP and port 0, or a host that is no host name, is
// an error.
func TestTransportFromEnv(t *testing.T) {
	t.Setenv("DOCKER_HOST", "unix:///nonexistent/docker.sock") // no VM's: DefaultGateHost
	defaultTransport := Transport{}
	if runtime.GOOS != "linux" {
		defaultTransport = Transport{TCP: true, Listen: DefaultListen, Host: DefaultGateHost}
	}
	for _, tc := range []struct {
		transport, listen, host string
		want                    Transport
		err                     string
	}{
		{"", "", "", defaultTransport, ""},
		{"unix", "", "", Transport{}, ""},
		{" UNIX ", "10.0.0.1:1", "x", Transport{}, ""}, // the tcp settings are not read
		{"tcp", "", "", Transport{TCP: true, Listen: DefaultListen, Host: DefaultGateHost}, ""},
		{"tcp", "172.17.0.1:0", "host.lima.internal", Transport{TCP: true, Listen: "172.17.0.1:0", Host: "host.lima.internal"}, ""},
		{"tcp", "[::1]:0", "192.168.5.2", Transport{TCP: true, Listen: "[::1]:0", Host: "192.168.5.2"}, ""},
		{"vsock", "", "", Transport{}, "ATL_GATE_TRANSPORT"},
		{"tcp", "localhost:0", "", Transport{}, "ATL_GATE_LISTEN"},
		{"tcp", "127.0.0.1", "", Transport{}, "ATL_GATE_LISTEN"},
		{"tcp", "127.0.0.1:7000", "", Transport{}, "want port 0"}, // every gate would take it
		{"tcp", "", "host docker", Transport{}, "ATL_GATE_HOST"},
		{"tcp", "", "-x", Transport{}, "ATL_GATE_HOST"},
	} {
		t.Setenv(TransportVar, tc.transport)
		t.Setenv(ListenVar, tc.listen)
		t.Setenv(GateHostVar, tc.host)
		got, err := TransportFromEnv()
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%q %q %q: %v, %v; want an error about $%s", tc.transport, tc.listen, tc.host, got, err, tc.err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("%q %q %q: %+v, %v; want %+v", tc.transport, tc.listen, tc.host, got, err, tc.want)
		}
	}
}

// TestTransportFromEnvColima: with a Colima daemon, tcp's host is Colima's
// name for the host unless $ATL_GATE_HOST names one; unix is unix.
func TestTransportFromEnvColima(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("COLIMA_HOME", "")
	sock := filepath.Join(home, ".colima", "default", "docker.sock")
	must(t, os.MkdirAll(filepath.Dir(sock), 0o755))
	must(t, os.WriteFile(sock, nil, 0o600))
	t.Setenv("DOCKER_HOST", "unix://"+sock)
	t.Setenv(ListenVar, "")
	for _, tc := range []struct {
		transport, host string
		want            Transport
	}{
		{"tcp", "", Transport{TCP: true, Listen: DefaultListen, Host: LimaGateHost, HostVM: "Colima"}},
		{"tcp", "192.168.5.2", Transport{TCP: true, Listen: DefaultListen, Host: "192.168.5.2"}}, // $ATL_GATE_HOST wins
		{"tcp", DefaultGateHost, Transport{TCP: true, Listen: DefaultListen, Host: DefaultGateHost}},
		{"unix", "", Transport{}},
	} {
		t.Setenv(TransportVar, tc.transport)
		t.Setenv(GateHostVar, tc.host)
		if got, err := TransportFromEnv(); err != nil || got != tc.want {
			t.Errorf("%q %q: %+v, %v; want %+v", tc.transport, tc.host, got, err, tc.want)
		}
	}
}

// TestPreamble: the gate takes the preamble of its own key for any
// channel, and nothing else: another key, another channel, a short one;
// one of another version (a relay of another atl) says so.
func TestPreamble(t *testing.T) {
	key, other := bytes.Repeat([]byte{7}, keySize), bytes.Repeat([]byte{8}, keySize)
	for _, ch := range []byte{chanDocker, chanControl, chanHangup} {
		p := preamble(key, ch)
		if len(p) != preambleSize {
			t.Fatalf("preamble is %d bytes, want %d", len(p), preambleSize)
		}
		r := bytes.NewReader(append(p, "GET / HTTP/1.1\r\n"...))
		if got, err := readPreamble(r, key); got != ch || err != nil {
			t.Errorf("channel %c: %c, %v", ch, got, err)
		}
		if r.Len() != len("GET / HTTP/1.1\r\n") {
			t.Errorf("channel %c: read %d bytes past the preamble", ch, len("GET / HTTP/1.1\r\n")-r.Len())
		}
	}
	bad := map[string][]byte{
		"other key":     preamble(other, chanDocker),
		"other channel": preamble(key, 'x'),
		"short":         preamble(key, chanDocker)[:preambleSize-1],
		"no newline":    append(preamble(key, chanDocker)[:preambleSize-1], ' '),
	}
	for name, p := range bad {
		if ch, err := readPreamble(bytes.NewReader(p), key); err == nil {
			t.Errorf("%s: taken, channel %c", name, ch)
		}
	}
	// Another version, of any length, is named: 1 is a relay from before
	// the ack, which would take a closed connection for the gate's; 2 one
	// from before the connection's ID in it, which would take the ID for
	// the stream's first bytes.
	for p, want := range map[string]string{
		"ATLGATE1 " + strings.Repeat("07", keySize) + " d\n": `version '1', not '3'`,
		"ATLGATE2 " + strings.Repeat("07", keySize) + " d\n": `version '2', not '3'`,
		"ATLGATE4 short": `version '4', not '3'`,
	} {
		if _, err := readPreamble(strings.NewReader(p), key); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v; want an error with %q", p, err, want)
		}
	}
}

// TestGateTCPFile: gate.tcp is the owner's only, and reads back; a file
// that is not one is an error.
func TestGateTCPFile(t *testing.T) {
	dir := t.TempDir()
	key := bytes.Repeat([]byte{1}, keySize)
	if err := writeGateTCP(dir, 4242, key); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(tcpPath(dir)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("gate.tcp: %v %v; want 0600", fi.Mode(), err)
	}
	if port, k, err := readGateTCP(tcpPath(dir)); port != 4242 || !bytes.Equal(k, key) || err != nil {
		t.Errorf("read back: %d %x %v", port, k, err)
	}
	for _, s := range []string{`{}`, `{"v":2,"port":1,"key":"` + strings.Repeat("01", keySize) + `"}`,
		`{"v":1,"port":0,"key":"` + strings.Repeat("01", keySize) + `"}`, `{"v":1,"port":1,"key":"0101"}`, `nope`} {
		os.WriteFile(tcpPath(dir), []byte(s), 0o600)
		if _, _, err := readGateTCP(tcpPath(dir)); err == nil {
			t.Errorf("%s: read", s)
		}
	}
}

// tcpLab is a gate served on the tcp transport, in front of a fake daemon
// and a fakeTask, with a relay in front of it as a container has one.
type tcpLab struct {
	d       *daemon
	task    *fakeTask
	runDir  string
	relay   string       // the relay's dir
	r       *relayServer // the relay
	stopped chan error
	stop    func()
}

// newTCPLab starts the gate and the relay.
func newTCPLab(t *testing.T) *tcpLab { return newTCPLabVia(t, false) }

// newTCPLabVia starts the gate and the relay, with forwarder (slirp) between
// them, as user-mode networking has one: the relay reads a gate.tcp of its
// own, with the forwarder's port and the gate's key, so the lab's gate
// must not be restarted.
func newTCPLabVia(t *testing.T, forwarder bool) *tcpLab {
	t.Helper()
	dir, err := os.MkdirTemp("", "tcp") // short: socket paths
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
	gateFile := tcpPath(l.runDir)
	if forwarder {
		port, key, err := readGateTCP(gateFile)
		if err != nil {
			t.Fatal(err)
		}
		fwd := filepath.Join(dir, "fwd")
		if err := os.Mkdir(fwd, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := writeGateTCP(fwd, slirp(t, net.JoinHostPort("127.0.0.1", strconv.Itoa(port))), key); err != nil {
			t.Fatal(err)
		}
		gateFile = tcpPath(fwd)
	}
	r := &relayServer{gateFile: gateFile, host: "127.0.0.1", dir: l.relay, docker: true, wait: 3 * time.Second}
	l.r = r
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := r.run(ctx); err != nil {
			t.Errorf("relay: %v", err)
		}
	}()
	t.Cleanup(func() { cancel(); <-done })
	until(func() bool {
		return fileExists(filepath.Join(l.relay, "docker.sock")) && fileExists(filepath.Join(l.relay, "atl.sock"))
	})
	return l
}

// startGate serves the lab's gate (anew) on its run dir.
func (l *tcpLab) startGate(t *testing.T, upstream string) {
	t.Helper()
	g := &Gate{ID: testID, Root: t.TempDir(), Upstream: upstream, TCPListen: "127.0.0.1:0", RelayVolume: RelayVolume(testID)}
	ctx, cancel := context.WithCancel(context.Background())
	l.stopped = make(chan error, 1)
	stopped := l.stopped
	go func() { stopped <- Serve(ctx, g, &Control{Slug: "t1", TaskID: 1, Task: l.task}, l.runDir) }()
	l.stop = func() {
		cancel()
		if err := <-stopped; err != nil {
			t.Errorf("Serve: %v", err)
		}
	}
	t.Cleanup(func() {
		select {
		case <-ctx.Done():
		default:
			l.stop()
		}
	})
	until(func() bool { return Alive(l.runDir) })
	if !Alive(l.runDir) {
		t.Fatal("the gate did not come up")
	}
}

// docker is an HTTP client of the relay's Docker socket.
func (l *tcpLab) docker() *http.Client {
	sock := filepath.Join(l.relay, "docker.sock")
	return &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}}
}

// attach opens an attach stream to the container "mine" on the Docker
// socket sock (the relay's, or one of the test's): the client's end, a
// reader of it past the answer, and the daemon's end.
func (l *tcpLab) attach(t *testing.T, sock string) (client *net.UnixConn, in *bufio.Reader, container net.Conn) {
	t.Helper()
	l.d.mu.Lock()
	n := len(l.d.attached)
	l.d.mu.Unlock()
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	io.WriteString(conn, "POST /v1.45/containers/mine/attach?stream=1&stdout=1 HTTP/1.1\r\nHost: d\r\n"+
		"Connection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
	in = bufio.NewReader(conn)
	resp, err := http.ReadResponse(in, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("attach: %v %v", resp, err)
	}
	until(func() bool { l.d.mu.Lock(); defer l.d.mu.Unlock(); return len(l.d.attached) > n })
	l.d.mu.Lock()
	defer l.d.mu.Unlock()
	return conn.(*net.UnixConn), in, l.d.attached[len(l.d.attached)-1]
}

// released reports whether the gate let go of container, the daemon's end
// of a stream, within wait, and after how long; nothing is written there,
// which would end the stream all the same.
func released(container net.Conn, wait time.Duration) (bool, time.Duration) {
	start := time.Now()
	done := make(chan struct{})
	defer time.AfterFunc(wait, func() { close(done) }).Stop()
	return awaitHangup(container, done), time.Since(start)
}

// slirp is a port forwarder to target as user-mode networking makes one
// (libslirp, gvproxy, vpnkit: Colima, Docker Desktop): it ends each
// connection itself, opens one of its own to target, and passes on an
// end of input, or a reset, of either as an end of input (a FIN) only. It
// returns its port.
func slirp(t *testing.T, target string) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	t.Cleanup(func() {
		ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			c.Close()
		}
	})
	// pipe copies src to dst, then shuts dst's sending side, whatever
	// ended the copy; src is read to its end first, so that closing it
	// later sends no reset (unread data would).
	pipe := func(dst, src *net.TCPConn) {
		io.Copy(dst, src)
		io.Copy(io.Discard, src)
		dst.CloseWrite()
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				in := c.(*net.TCPConn)
				out, err := net.Dial("tcp", target)
				if err != nil {
					in.Close()
					return
				}
				mu.Lock()
				conns = append(conns, in, out)
				mu.Unlock()
				var wg sync.WaitGroup
				wg.Add(2)
				go func() { defer wg.Done(); pipe(out.(*net.TCPConn), in) }()
				go func() { defer wg.Done(); pipe(in, out.(*net.TCPConn)) }()
				wg.Wait()
				in.Close()
				out.Close()
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

// TestServeTCP: a gate on the tcp transport writes gate.tcp (the owner's
// only) and answers both channels through a relay, as on its sockets:
// Docker requests reach the daemon, control requests its Task. A
// connection with its key gets the ack and its ID, then the channel's
// answers; one without gets nothing and is closed. Stopped, it removes
// gate.tcp.
func TestServeTCP(t *testing.T) {
	l := newTCPLab(t)
	if fi, err := os.Stat(tcpPath(l.runDir)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("gate.tcp: %v %v", fi, err)
	}

	resp, err := l.docker().Get("http://docker/v1.45/containers/json")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || l.d.saw("GET /v1.45/containers/json") == "" {
		t.Errorf("docker ps through the relay: %d; the daemon saw %q", resp.StatusCode, l.d.requests)
	}

	var stdout, stderr bytes.Buffer
	code, ran, err := Ask(filepath.Join(l.relay, "atl.sock"), ControlRequest{Op: OpNote}, []byte("a note"), &stdout, &stderr, 5*time.Second)
	if code != 5 || !ran || err != nil || stdout.String() != "out note 6\n" || len(l.task.reqs) != 1 || string(l.task.body[0]) != "a note" {
		t.Errorf("note through the relay: %d %v %v %q %q; task got %+v", code, ran, err, stdout.String(), stderr.String(), l.task.reqs)
	}

	// With the key: the ack, then what the channel answers.
	port, key, err := readGateTCP(tcpPath(l.runDir))
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	conn.Write(append(preamble(key, chanDocker), "GET /_ping HTTP/1.1\r\nHost: d\r\n\r\n"...))
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	in := bufio.NewReader(conn)
	if ack, err := in.ReadByte(); ack != preambleAck || err != nil {
		t.Errorf("a connection with the key: %q, %v; want the ack first", ack, err)
	}
	if _, err := io.ReadFull(in, make([]byte, len(connID{}))); err != nil {
		t.Errorf("a connection with the key: %v; want its ID after the ack", err)
	}
	if resp, err := http.ReadResponse(in, nil); err != nil || resp.StatusCode != http.StatusOK {
		t.Errorf("a connection with the key, after the ack: %v %v", resp, err)
	}
	conn.Close()

	// Without the key, or with it but of another version (a relay of
	// another atl: 2 never shipped): closed, unanswered; the gate goes on.
	refused := func(what string, p []byte) {
		t.Helper()
		conn, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		conn.Write(append(p, "GET /_ping HTTP/1.1\r\nHost: d\r\n\r\n"...))
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		// Closed with the request unread: a reset, or the end.
		if b, err := io.ReadAll(conn); len(b) != 0 || errors.Is(err, os.ErrDeadlineExceeded) {
			t.Errorf("a connection %s got %q, %v; want it closed", what, b, err)
		}
	}
	refused("of version 2", append([]byte("ATLGATE2 "), preamble(key, chanDocker)[len(preambleMagic):]...))
	key[0] ^= 1
	refused("with another key", preamble(key, chanDocker))
	if code, _, err := Ask(filepath.Join(l.relay, "atl.sock"), ControlRequest{Op: OpNote}, nil, io.Discard, io.Discard, 5*time.Second); code != 5 || err != nil {
		t.Errorf("after a refused connection: %d %v", code, err)
	}

	l.stop()
	if fileExists(tcpPath(l.runDir)) {
		t.Error("a stopped gate left gate.tcp")
	}
}

// TestRelayFollowsTheGate: a gate replaced (another port, another key) is
// reached by the next connection; a connection made while no gate runs
// waits for one, up to the relay's wait.
func TestRelayFollowsTheGate(t *testing.T) {
	l := newTCPLab(t)
	note := func() error {
		code, _, err := Ask(filepath.Join(l.relay, "atl.sock"), ControlRequest{Op: OpNote}, nil, io.Discard, io.Discard, 10*time.Second)
		if err == nil && code != 5 {
			err = errors.New("exit " + strconv.Itoa(code))
		}
		return err
	}
	if err := note(); err != nil {
		t.Fatal(err)
	}
	port1, _, _ := readGateTCP(tcpPath(l.runDir))
	_, upstream := newDaemon(t)
	l.stop()
	asked := make(chan error, 1)
	go func() { asked <- note() }()
	time.Sleep(300 * time.Millisecond) // the relay is trying meanwhile
	l.startGate(t, upstream)
	if err := <-asked; err != nil {
		t.Errorf("a note while the gate restarts: %v", err)
	}
	if port2, _, _ := readGateTCP(tcpPath(l.runDir)); port2 == port1 {
		t.Logf("the new gate has the old port %d (free again): fine, but the key differs", port1)
	}
	if err := note(); err != nil {
		t.Errorf("a note to the new gate: %v", err)
	}

	// No gate at all: the client's connection is closed after the wait.
	l.stop()
	start := time.Now()
	if err := note(); err == nil || time.Since(start) < 2*time.Second {
		t.Errorf("no gate: %v after %s; want an error after the relay's wait", err, time.Since(start))
	}
}

// TestRelayAttachEndsWithTheClient is TestGateAttachEndsWithTheClient
// through the relay and the gate's TCP port, directly and through a
// forwarder that passes a reset on as an end of input (slirp): a client
// that only stops sending (docker run without -i) still gets what the
// container prints; one that hangs up, at once or once it has stopped
// sending, ends the stream of a quiet container, within a second or so.
func TestRelayAttachEndsWithTheClient(t *testing.T) {
	for _, fwd := range []bool{false, true} {
		t.Run(map[bool]string{false: "direct", true: "forwarder"}[fwd], func(t *testing.T) {
			l := newTCPLabVia(t, fwd)
			sock := filepath.Join(l.relay, "docker.sock")

			client, in, container := l.attach(t, sock)
			client.CloseWrite()
			time.Sleep(3 * hangupCheck) // past the relay's grace, and the gate's checks
			io.WriteString(container, "late\n")
			client.SetReadDeadline(time.Now().Add(5 * time.Second))
			if line, err := in.ReadString('\n'); line != "late\n" {
				t.Errorf("after the client stopped sending, it got %q, %v; want the container's output", line, err)
			}
			// The daemon saw the end of the client's input.
			container.SetReadDeadline(time.Now().Add(5 * time.Second))
			if b, err := io.ReadAll(container); len(b) != 0 || err != nil {
				t.Errorf("the daemon's side read %q, %v; want the end of input", b, err)
			}
			container.Close()
			if b, err := io.ReadAll(in); len(b) != 0 || err != nil {
				t.Errorf("after the container: %q, %v; want the end of the stream", b, err)
			}

			for _, stoppedFirst := range []bool{false, true} {
				client, _, container := l.attach(t, sock)
				if stoppedFirst {
					client.CloseWrite()
					time.Sleep(3 * hangupCheck)
				}
				client.Close()
				if ok, took := released(container, 5*time.Second); !ok || took > 2*time.Second {
					t.Errorf("a client that hung up (having stopped sending first: %v): the gate let go of the stream: %v, after %s; want it within 2s",
						stoppedFirst, ok, took)
				}
			}
		})
	}
}

// TestRelayHangupThroughAForwarder: a forwarder that passes the relay's
// reset on as an end of input (slirp, as Colima's and Docker Desktop's
// do) hides a client's hang-up from the gate: with the reset alone (the
// relay before its hang-up message) the stream of a quiet container
// outlives its client; the relay's message ends it.
func TestRelayHangupThroughAForwarder(t *testing.T) {
	l := newTCPLabVia(t, true)

	// The relay before the message: a client's hang-up resets the gate's
	// connection, nothing more.
	old := filepath.Join(filepath.Dir(l.relay), "old.sock")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: old, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	piped := make(chan error, 1)
	go func() {
		c, err := ln.AcceptUnix()
		if err != nil {
			piped <- err
			return
		}
		defer c.Close()
		gate, _, err := l.r.dial(chanDocker)
		if err != nil {
			piped <- err
			return
		}
		defer gate.Close()
		relayPipe(c, gate, func() {})
		piped <- nil
	}()
	client, _, container := l.attach(t, old)
	client.Close()
	if ok, _ := released(container, relayHangupGrace+4*hangupCheck); ok {
		t.Error("with the reset alone, the gate let go of the stream: the forwarder passed the reset on")
	}
	container.Close() // the stream ends as when the container exits
	if err := <-piped; err != nil {
		t.Fatal(err)
	}

	client, _, container = l.attach(t, filepath.Join(l.relay, "docker.sock"))
	client.Close()
	ok, took := released(container, 5*time.Second)
	if !ok || took > 2*time.Second {
		t.Errorf("with the hang-up message, the gate let go of the stream: %v, after %s; want it within 2s", ok, took)
	}
	t.Logf("the gate let go of the stream %s after its client hung up", took)
}

// TestTCPHangup: a hang-up message with the gate's key and a connection's
// ID hangs that connection up: awaitHangup reports it, the connection is
// closed and out of the gate's live ones. One with another key, or
// without a whole ID, is refused unanswered; one with an ID no connection
// has (one that ended, too) is acked and does nothing. A connection
// closed otherwise leaves live as well.
func TestTCPHangup(t *testing.T) {
	tg, err := listenTCP("127.0.0.1:0", t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	go tg.serve()
	t.Cleanup(tg.close)
	addr := tg.l.Addr().String()
	open := func() (relay net.Conn, id connID, gate *gateConn) {
		t.Helper()
		relay, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { relay.Close() })
		if id, err = handshakeGate(relay, tg.key, chanDocker, connID{}); err != nil {
			t.Fatal(err)
		}
		c, err := tg.docker.Accept()
		if err != nil {
			t.Fatal(err)
		}
		return relay, id, c.(*gateConn)
	}
	hangUp := func(key []byte, id connID) error {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_, err = handshakeGate(c, key, chanHangup, id)
		return err
	}
	live := func() int {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		return len(tg.live)
	}

	relay, id, gate := open()
	done := make(chan struct{})
	defer close(done)
	watched := make(chan bool, 1)
	go func() { watched <- awaitHangup(gate, done) }()
	other := slices.Clone(tg.key)
	other[0] ^= 1
	if err := hangUp(other, id); err == nil {
		t.Error("a hang-up message with another key was taken")
	}
	unknown := id
	unknown[0] ^= 1
	if err := hangUp(tg.key, unknown); err != nil {
		t.Errorf("a hang-up message for no connection: %v; want it acked", err)
	}
	short, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer short.Close()
	short.Write(append(preamble(tg.key, chanHangup), id[:len(id)-1]...))
	short.SetReadDeadline(time.Now().Add(5 * time.Second))
	if b, err := io.ReadAll(short); len(b) != 0 || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("a hang-up message without a whole ID got %q, %v; want it closed unanswered", b, err)
	}
	select {
	case <-watched:
		t.Fatal("the connection was hung up by a message with another key, ID, or none")
	case <-time.After(2 * hangupCheck):
	}
	if n := live(); n != 1 {
		t.Errorf("%d live connections; want 1", n)
	}

	if err := hangUp(tg.key, id); err != nil {
		t.Fatalf("a hang-up message for the connection: %v", err)
	}
	select {
	case ok := <-watched:
		if !ok {
			t.Error("awaitHangup: false after the hang-up message")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the hang-up message did not reach awaitHangup")
	}
	relay.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := relay.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("the relay's side after the hang-up message: %v; want it closed", err)
	}
	if n := live(); n != 0 {
		t.Errorf("%d live connections after the hang-up; want none", n)
	}
	if err := hangUp(tg.key, id); err != nil {
		t.Errorf("a second hang-up message: %v; want it acked", err)
	}

	_, _, gate = open()
	if n := live(); n != 1 {
		t.Errorf("%d live connections; want 1", n)
	}
	gate.Close()
	if n := live(); n != 0 {
		t.Errorf("%d live connections after a close; want none", n)
	}
}

// TestTCPHandshakeCap: past maxHandshakes connections that send no
// preamble, one more closes the oldest at once, not itself; a relay's
// connection meanwhile gets through at once, pushing another out. An idle
// connection is closed after handshakeTimeout.
func TestTCPHandshakeCap(t *testing.T) {
	l := newTCPLab(t)
	port, _, err := readGateTCP(tcpPath(l.runDir))
	if err != nil {
		t.Fatal(err)
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	var idle []net.Conn
	t.Cleanup(func() {
		for _, c := range idle {
			c.Close()
		}
	})
	start := time.Now()
	for range maxHandshakes {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		idle = append(idle, c)
	}
	time.Sleep(100 * time.Millisecond) // all accepted
	closed := func(c net.Conn, within time.Duration) error {
		c.SetReadDeadline(time.Now().Add(within))
		_, err := c.Read(make([]byte, 1))
		if err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
			return fmt.Errorf("open after %s (%v)", within, err)
		}
		return nil
	}
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := closed(idle[0], 500*time.Millisecond); err != nil {
		t.Errorf("the oldest once one more came: %v; want it closed at once", err)
	}
	if err := closed(c, 100*time.Millisecond); err == nil {
		t.Error("one more connection was closed; want it taken in")
	}
	if time.Since(start) >= handshakeTimeout {
		t.Skip("slow machine: the idle connections may have timed out already")
	}

	// A note through the relay while all are held: it gets through at
	// once, its connection pushing the next oldest out.
	code, _, err := Ask(filepath.Join(l.relay, "atl.sock"), ControlRequest{Op: OpNote}, nil, io.Discard, io.Discard, 10*time.Second)
	if code != 5 || err != nil {
		t.Errorf("a note while the handshakes are all held: %d %v", code, err)
	}
	if time.Since(start) < handshakeTimeout {
		if err := closed(idle[1], 100*time.Millisecond); err != nil {
			t.Errorf("the next oldest once the relay connected: %v; want it closed", err)
		}
	}
	if err := closed(c, 5*time.Second); err != nil {
		t.Errorf("an idle connection: %v; want it closed after %s", err, handshakeTimeout)
	}
}

// TestHandshakes: past maxHandshakes, add hands back the oldest
// connection, whose done then says it was dropped; the others' done takes
// them out, once, making room without dropping any.
func TestHandshakes(t *testing.T) {
	var h handshakes
	conns := make([]net.Conn, maxHandshakes+2)
	es := make([]*list.Element, len(conns))
	for i := range conns {
		conns[i], _ = net.Pipe()
	}
	for i := range maxHandshakes {
		var old net.Conn
		if es[i], old = h.add(conns[i]); old != nil {
			t.Fatalf("add %d dropped %v", i, old)
		}
	}
	if _, old := h.add(conns[maxHandshakes]); old != conns[0] {
		t.Errorf("one more dropped %v, want the oldest", old)
	}
	if h.done(es[0]) {
		t.Error("done of the dropped one: true")
	}
	if !h.done(es[1]) || h.done(es[1]) {
		t.Error("done of one under way: want true once")
	}
	if _, old := h.add(conns[maxHandshakes+1]); old != nil {
		t.Errorf("an add after a done dropped %v", old)
	}
}

// TestTCPHandshakeFlood: more clients than maxHandshakes that each hold a
// connection that sends nothing, and make another as soon as the gate
// drops it, do not keep a relay out: its requests get through, each well
// within the relay's wait.
func TestTCPHandshakeFlood(t *testing.T) {
	l := newTCPLab(t)
	port, _, err := readGateTCP(tcpPath(l.runDir))
	if err != nil {
		t.Fatal(err)
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var dropped atomic.Int64
	flood := func() {
		defer wg.Done()
		stopped := func() bool {
			select {
			case <-stop:
				return true
			default:
				return false
			}
		}
		buf := make([]byte, 1)
		for !stopped() {
			c, err := net.DialTimeout("tcp", addr, time.Second)
			if err != nil {
				time.Sleep(10 * time.Millisecond)
				continue
			}
			// Held, sending nothing, until the gate drops it.
			for !stopped() {
				c.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
				if _, err := c.Read(buf); !errors.Is(err, os.ErrDeadlineExceeded) {
					dropped.Add(1)
					break
				}
			}
			c.Close()
		}
	}
	for range 2*maxHandshakes + 88 {
		wg.Add(1)
		go flood()
	}
	defer func() { close(stop); wg.Wait() }()
	until(func() bool { return dropped.Load() >= maxHandshakes }) // the gate is full, and dropping
	if dropped.Load() < maxHandshakes {
		t.Fatalf("the gate dropped %d connections; want it held full", dropped.Load())
	}

	before := dropped.Load()
	for i := range 3 {
		start := time.Now()
		code, _, err := Ask(filepath.Join(l.relay, "atl.sock"), ControlRequest{Op: OpNote}, nil, io.Discard, io.Discard, relayDialWait+5*time.Second)
		took := time.Since(start)
		t.Logf("note %d: %s", i, took)
		if code != 5 || err != nil || took >= relayDialWait {
			t.Errorf("note %d during the flood: exit %d, %v after %s; want it through within %s", i, code, err, took, relayDialWait)
		}
	}
	t.Logf("the gate dropped %d connections during the notes", dropped.Load()-before)
}

// TestRelayHandshake: the relay takes a connection once the gate acks its
// preamble, with the connection's ID; one closed before, answered with
// anything else (a gate of another atl) or without a whole ID, is an
// error that says so. A hang-up message sends the ID after the preamble,
// and the ack alone answers it. A gate that acks keeps the connection
// until the relay closes it, as a real one does: net.Pipe's SetDeadline,
// which ends the handshake, fails once the other end is closed.
func TestRelayHandshake(t *testing.T) {
	key := bytes.Repeat([]byte{7}, keySize)
	id := connID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	for answer, want := range map[string]string{
		"+" + string(id[:]): "", "": "did not take the connection", "x": "another atl", "+" + string(id[:3]): "the gate's ack",
	} {
		relay, gate := net.Pipe()
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer gate.Close()
			if ch, err := readPreamble(gate, key); ch != chanControl || err != nil {
				t.Errorf("the gate read %c, %v", ch, err)
			}
			io.WriteString(gate, answer)
			if want == "" {
				io.Copy(io.Discard, gate)
			}
		}()
		got, err := handshakeGate(relay, key, chanControl, connID{})
		if want == "" && (err != nil || got != id) || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("answer %q: %x, %v; want %q", answer, got, err, want)
		}
		relay.Close()
		<-done
	}

	relay, gate := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer gate.Close()
		var got connID
		if ch, err := readPreamble(gate, key); ch != chanHangup || err != nil {
			t.Errorf("the gate read %c, %v", ch, err)
		} else if _, err := io.ReadFull(gate, got[:]); got != id || err != nil {
			t.Errorf("the gate read the ID %x, %v; want %x", got, err, id)
		}
		io.WriteString(gate, "+")
		io.Copy(io.Discard, gate)
	}()
	if _, err := handshakeGate(relay, key, chanHangup, id); err != nil {
		t.Errorf("a hang-up message: %v", err)
	}
	relay.Close()
	<-done
}

// TestRelayRefusesASecond: a relay does not take the sockets of one that
// serves them.
func TestRelayRefusesASecond(t *testing.T) {
	l := newTCPLab(t)
	r := &relayServer{gateFile: tcpPath(l.runDir), host: "127.0.0.1", dir: l.relay, docker: true, wait: time.Second}
	if err := r.run(context.Background()); err == nil || !strings.Contains(err.Error(), "another relay") {
		t.Errorf("a second relay: %v", err)
	}
	if code, _, err := Ask(filepath.Join(l.relay, "atl.sock"), ControlRequest{Op: OpNote}, nil, io.Discard, io.Discard, 5*time.Second); code != 5 || err != nil {
		t.Errorf("the first relay after a second tried: %d %v", code, err)
	}
}

// TestGateRelaysDockerSocketMounts: with a relay volume (tcp transport),
// a mount of the Docker socket (its usual paths, InSocket, RelaySocket),
// bind or Binds entry, becomes a mount of the relay's socket in that
// volume, read-only as asked; other mounts stay. The request goes at API
// 1.45 at least, which subpaths need; a daemon older than that refuses
// it, before anything reaches it.
func TestGateRelaysDockerSocketMounts(t *testing.T) {
	vol := RelayVolume(testID)
	c := newGateWith(t, func(g *Gate) { g.RelayVolume = vol })
	work := filepath.Join(c.root, "repo")
	if err := os.Mkdir(work, 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{"Image":"testcontainers/ryuk","HostConfig":{
		"Binds":["` + work + `:/app","/var/run/docker.sock:/var/run/docker.sock:ro,z","` + RelaySocket + `:/r.sock"],
		"Mounts":[{"Type":"bind","Source":"` + InSocket + `","Target":"/m.sock","BindOptions":{"Propagation":"rprivate"}},{"Type":"tmpfs","Target":"/t"}]}}`
	type mount struct {
		Type, Source, Target string
		ReadOnly             bool
		VolumeOptions        *struct {
			Subpath string
			NoCopy  bool
		}
		BindOptions any
	}
	created := func(path string) (binds []string, mounts []mount) {
		t.Helper()
		var got struct {
			HostConfig struct {
				Binds  []string
				Mounts []mount
			}
		}
		if err := json.Unmarshal([]byte(c.d.body("POST "+path)), &got); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		return got.HostConfig.Binds, got.HostConfig.Mounts
	}
	relayed := func(target string, ro bool) mount {
		return mount{Type: "volume", Source: vol, Target: target, ReadOnly: ro, VolumeOptions: &struct {
			Subpath string
			NoCopy  bool
		}{"docker.sock", true}}
	}
	same := func(a, b mount) bool {
		return a.Type == b.Type && a.Source == b.Source && a.Target == b.Target && a.ReadOnly == b.ReadOnly && a.BindOptions == nil &&
			(a.VolumeOptions == nil) == (b.VolumeOptions == nil) && (a.VolumeOptions == nil || *a.VolumeOptions == *b.VolumeOptions)
	}

	if status, out := c.do("POST", "/v1.41/containers/create", body); status != http.StatusCreated {
		t.Fatalf("create: %d %s", status, out)
	}
	if c.d.saw("POST /v1.41/containers/create") != "" || c.d.saw("POST /v1.45/containers/create") == "" {
		t.Errorf("the daemon saw %q; want the create at API 1.45", c.d.requests)
	}
	binds, mounts := created("/v1.45/containers/create")
	want := []mount{relayed("/m.sock", false), {Type: "tmpfs", Target: "/t"}, relayed("/var/run/docker.sock", true), relayed("/r.sock", false)}
	if !slices.Equal(binds, []string{work + ":/app"}) || len(mounts) != len(want) {
		t.Fatalf("binds %q, mounts %+v; want the socket's moved to mounts", binds, mounts)
	}
	for i := range want {
		if !same(mounts[i], want[i]) {
			t.Errorf("mount %d: %+v; want %+v", i, mounts[i], want[i])
		}
	}

	// A later version, or none, is left as it is.
	for _, path := range []string{"/v1.47/containers/create", "/containers/create"} {
		if status, out := c.do("POST", path, body); status != http.StatusCreated || c.d.saw("POST "+path) == "" {
			t.Errorf("%s: %d %s, the daemon saw %q", path, status, out, c.d.requests)
		}
	}
	// Nothing to relay: the version is the client's.
	if status, out := c.do("POST", "/v1.41/containers/create", `{"Image":"x"}`); status != http.StatusCreated || c.d.saw("POST /v1.41/containers/create") == "" {
		t.Errorf("a create without the socket: %d %s", status, out)
	}

	// A daemon before Docker 26 cannot mount a subpath: refused, once it
	// says so (the gate asks again after an error, not after an answer).
	c = newGateWith(t, func(g *Gate) { g.RelayVolume = vol })
	c.d.api = "1.44"
	status, out := c.do("POST", "/containers/create", `{"Image":"x","HostConfig":{"Binds":["/var/run/docker.sock:/s"]}}`)
	if status != http.StatusForbidden || !strings.Contains(out, "Docker Engine 26") || !strings.Contains(out, "1.44") {
		t.Errorf("an old daemon: %d %s", status, out)
	}
	if c.d.saw("POST /containers/create") != "" {
		t.Error("the refused create reached the daemon")
	}
}

// TestRelaySpec: the tcp transport gives a task container the relay as its
// main command, its volume at RelayDir and the relay's sockets in its
// environment (on Linux, the gate host's name too); the assistant's a
// tmpfs and no Docker. Unix leaves the command line as it always was.
func TestRelaySpec(t *testing.T) {
	base := func() Spec {
		return Spec{ID: "t-abc123", Image: "img", User: "1000:1001", Env: map[string]string{"HOME": "/home/u"}}
	}
	unix := base()
	Transport{}.Configure(&unix, true)
	legacy := base()
	legacy.Env["DOCKER_HOST"] = "unix://" + InSocket
	if !slices.Equal(unix.RunArgs(), legacy.RunArgs()) || unix.Relay != nil || strings.Contains(strings.Join(unix.RunArgs(), " "), labelRelay) {
		t.Errorf("unix: %q", unix.RunArgs())
	}
	// What it always was: no container made by an earlier atl is stale.
	if h := unix.Hash(); h != "1abfe4836a77e063" {
		t.Errorf("unix: Hash %s; want 1abfe4836a77e063", h)
	}

	tcp := Transport{TCP: true, Listen: DefaultListen, Host: DefaultGateHost}
	task := base()
	tcp.Configure(&task, true)
	args := strings.Join(task.RunArgs(), " ")
	for _, want := range []string{
		"--env ATL_CONTROL_SOCK=" + RelayControlSocket, "--env DOCKER_HOST=unix://" + RelaySocket, "--env ATL_GATE_HOST=host.docker.internal",
		"--mount type=volume,src=atl-t-abc123-relay,dst=" + RelayDir, " img " + InBin + " relay",
		"--label atelier.relay=" + GateProtocol,
	} {
		if !strings.Contains(args, want) {
			t.Errorf("task: %s; want %q", args, want)
		}
	}
	if strings.Contains(args, "sleep") || strings.Contains(args, "--add-host host.docker.internal:host-gateway") != (runtime.GOOS == "linux") {
		t.Errorf("task: %s", args)
	}
	if task.Hash() == unix.Hash() {
		t.Error("the transport does not change the spec's hash")
	}

	assistant := base()
	tcp.Configure(&assistant, false)
	args = strings.Join(assistant.RunArgs(), " ")
	if !strings.Contains(args, "--tmpfs "+RelayDir+":mode=0700,uid=1000,gid=1001") || strings.Contains(args, "DOCKER_HOST") ||
		!strings.Contains(args, "--env ATL_CONTROL_SOCK="+RelayControlSocket) || !strings.Contains(args, "--label atelier.relay="+GateProtocol) {
		t.Errorf("assistant: %s", args)
	}

	// Another gate host: no host-gateway mapping.
	other := base()
	Transport{TCP: true, Listen: "172.17.0.1:0", Host: "172.17.0.1"}.Configure(&other, true)
	if args := strings.Join(other.RunArgs(), " "); strings.Contains(args, "--add-host") || !strings.Contains(args, "ATL_GATE_HOST=172.17.0.1") {
		t.Errorf("gate host by address: %s", args)
	}
}

// TestEnsureRelayProtocol: a container of the tcp transport whose relay
// speaks another version of the gate's protocol (its spec was hashed with
// that one), or from before the version was part of the spec, is stale as
// for any other change of its spec: replaced while no session runs in it,
// kept while one does. The new one's label names this version (Agent).
func TestEnsureRelayProtocol(t *testing.T) {
	ctx := context.Background()
	spec := Spec{ID: "t-abc123", Image: "img", User: "1000:1001"}
	Transport{TCP: true, Listen: DefaultListen, Host: DefaultGateHost}.Configure(&spec, false)
	// hashOf is spec's hash with a relay of version v; "": none named.
	hashOf := func(v string) string {
		var args []string
		for _, a := range spec.runArgs("") {
			if a == labelRelay+"="+GateProtocol {
				if v == "" {
					args = args[:len(args)-1] // its --label
					continue
				}
				a = labelRelay + "=" + v
			}
			args = append(args, a)
		}
		return shortHash(strings.Join(args, "\x00"), 16)
	}
	if hashOf(GateProtocol) != spec.Hash() {
		t.Fatalf("hashOf(%s) is not the spec's hash", GateProtocol)
	}
	for _, v := range []string{"2", "4", ""} {
		for _, busy := range []bool{false, true} {
			d := &agentDaemon{t: t, c: atlsContainer(spec, true, hashOf(v)), image: oldImage}
			id, stale, err := Ensure(ctx, d.run, spec, func(bool) bool { return busy }, nil)
			want, wantID := "inspect rm run", newID
			if busy {
				want, wantID = "inspect", oldID
			}
			if err != nil || stale != busy || d.verbs() != want || id != wantID {
				t.Errorf("relay %q, busy %v: calls %q stale %v id %.4s… err %v; want %q", v, busy, d.verbs(), stale, id, err, want)
			}
			if c, err := Agent(ctx, d.run, spec.ID); err != nil || c.Relay != map[bool]string{false: GateProtocol, true: ""}[busy] {
				t.Errorf("relay %q, busy %v: the container's relay %q, %v", v, busy, c.Relay, err)
			}
		}
	}
}

// TestEnsureRelayVolume: a new container of the tcp transport gets its
// relay volume first, a tmpfs of the user's labelled as atl's and the
// task's; one there is kept with the same options, replaced with others,
// and one that is not atl's is an error and left alone.
func TestEnsureRelayVolume(t *testing.T) {
	spec := Spec{ID: "t-abc123", Image: "img", User: "1000:1001"}
	Transport{TCP: true, Listen: DefaultListen, Host: DefaultGateHost}.Configure(&spec, true)
	inspect := "volume inspect --format {{json .Labels}} {{json .Options}} atl-t-abc123-relay"
	create := "volume create --driver local --label atelier.agent=t-abc123 --label atelier.task=t-abc123 " +
		"--opt device=tmpfs --opt o=mode=0700,uid=1000,gid=1001 --opt type=tmpfs atl-t-abc123-relay"
	labels := `{"atelier.agent":"t-abc123","atelier.task":"t-abc123"}`
	opts := `{"device":"tmpfs","o":"mode=0700,uid=1000,gid=1001","type":"tmpfs"}`
	for _, tc := range []struct {
		name, out string
		err       error
		rm        error
		want      []string
		wantErr   string
	}{
		{"none", "", errors.New("docker volume: Error response from daemon: get atl-t-abc123-relay: no such volume"), nil, []string{inspect, create}, ""},
		{"atl's", labels + " " + opts, nil, nil, []string{inspect}, ""},
		{"another user's", labels + ` {"device":"tmpfs","o":"mode=0700,uid=501,gid=20","type":"tmpfs"}`, nil, nil,
			[]string{inspect, "volume rm atl-t-abc123-relay", create}, ""},
		{"another user's, in use", labels + " {}", nil, errors.New("docker volume: Error response from daemon: remove atl-t-abc123-relay: volume is in use - [abc]"),
			[]string{inspect, "volume rm atl-t-abc123-relay"}, "still in use"},
		{"not atl's", `{"atelier.task":"t-abc123"} ` + opts, nil, nil, []string{inspect}, "not atl's"},
	} {
		s := &script{}
		s.answer("volume inspect", tc.out, tc.err)
		s.answer("volume rm", "", tc.rm)
		err := spec.ensureRelayVolume(context.Background(), s.run)
		if (err != nil) != (tc.wantErr != "") || err != nil && !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("%s: %v; want %q", tc.name, err, tc.wantErr)
		}
		if tc.name == "not atl's" && !errors.Is(err, ErrNotAgent) {
			t.Errorf("%s: %v; want ErrNotAgent", tc.name, err)
		}
		if !slices.Equal(s.calls, tc.want) {
			t.Errorf("%s: calls\n got %q\nwant %q", tc.name, s.calls, tc.want)
		}
	}
	// No relay volume (unix, the assistant): no call.
	s := &script{}
	if err := (Spec{ID: "t-abc123"}).ensureRelayVolume(context.Background(), s.run); err != nil || len(s.calls) != 0 {
		t.Errorf("unix: %v %q", err, s.calls)
	}
}
