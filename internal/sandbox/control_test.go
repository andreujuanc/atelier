package sandbox

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// falseAtl is an atl whose push and fetch exit 1: false(1), looked up, as
// macOS has no /bin/false (only /usr/bin/false).
var falseAtl = func() string {
	p, err := exec.LookPath("false")
	if err != nil {
		panic(err)
	}
	return p
}()

// controlLab serves a Control for task "t1" on a temp socket. Its atl is a
// shell script that records its argv (one per line) and the
// $ATL_SANDBOX_ID it saw, prints a line to stdout and one to stderr, and
// exits with the status in the file "exit" if there is one.
type controlLab struct {
	dir, sock string
}

func newControlLab(t *testing.T) *controlLab {
	t.Helper()
	dir := t.TempDir()
	atl := filepath.Join(dir, "atl")
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$@\" > " + filepath.Join(dir, "argv") + "\n" +
		"printf '%s' \"${" + InEnv + "-unset}\" > " + filepath.Join(dir, "env") + "\n" +
		"echo \"to stdout: $1\"\n" +
		"echo \"to stderr: $2\" >&2\n" +
		"[ -f " + filepath.Join(dir, "exit") + " ] && exit $(cat " + filepath.Join(dir, "exit") + ")\n" +
		"exit 0\n"
	if err := os.WriteFile(atl, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "atl.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go (&Control{Slug: "t1", TaskID: 7, Atl: atl}).Serve(l)
	return &controlLab{dir: dir, sock: sock}
}

// argv returns what the stand-in atl was run with, and removes the record.
func (l *controlLab) argv(t *testing.T) (string, bool) {
	t.Helper()
	path := filepath.Join(l.dir, "argv")
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	os.Remove(path)
	return strings.Join(strings.Fields(string(data)), " "), true
}

func (l *controlLab) ask(t *testing.T, req ControlRequest) (int, string) {
	t.Helper()
	var out strings.Builder
	code, _, err := Ask(l.sock, req, nil, &out, &out, 0)
	if err != nil {
		t.Fatalf("%+v: %v", req, err)
	}
	return code, out.String()
}

func TestControlRunsPushAndFetchForItsTask(t *testing.T) {
	lab := newControlLab(t)
	t.Setenv(InEnv, "should-not-reach-atl")
	for _, tc := range []struct {
		req  ControlRequest
		argv string
	}{
		// The task is named by id and exact slug.
		{ControlRequest{Op: OpPush}, "push --task-id 7 t1"},
		{ControlRequest{Op: OpPush, Repo: "api"}, "push --task-id 7 t1 --repo api"},
		{ControlRequest{Op: OpPush, Force: true}, "push --task-id 7 t1 --force"},
		{ControlRequest{Op: OpPush, Repo: "my.repo_2", Force: true}, "push --task-id 7 t1 --repo my.repo_2 --force"},
		{ControlRequest{Op: OpFetch}, "fetch --task-id 7 t1"},
		{ControlRequest{Op: OpFetch, Repo: "docs"}, "fetch --task-id 7 t1 --repo docs"},
	} {
		code, out := lab.ask(t, tc.req)
		if code != 0 {
			t.Errorf("%+v: exit %d, output %q", tc.req, code, out)
		}
		if got, ran := lab.argv(t); !ran || got != tc.argv {
			t.Errorf("%+v: atl ran with %q (ran: %v), want %q", tc.req, got, ran, tc.argv)
		}
		for _, want := range []string{"to stdout: " + tc.req.Op + "\n", "to stderr: --task-id\n"} {
			if !strings.Contains(out, want) {
				t.Errorf("%+v: output %q lacks %q", tc.req, out, want)
			}
		}
	}
	if env, _ := os.ReadFile(filepath.Join(lab.dir, "env")); string(env) != "unset" {
		t.Errorf("atl saw %s=%q; it runs where atl runs, not in a task container", InEnv, env)
	}

	// A failure's exit status comes back.
	if err := os.WriteFile(filepath.Join(lab.dir, "exit"), []byte("3"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out := lab.ask(t, ControlRequest{Op: OpPush}); code != 3 || !strings.Contains(out, "to stdout: push") {
		t.Errorf("failing push: exit %d, output %q; want 3 and the output", code, out)
	}
}

func TestControlRefusals(t *testing.T) {
	lab := newControlLab(t)
	for _, req := range []ControlRequest{
		{Op: ""},
		{Op: "gc"},
		{Op: "push t2"},
		{Op: "PUSH"},
		{Op: OpPush, Repo: "--upload-pack=x"},
		{Op: OpPush, Repo: "-f"},
		{Op: OpPush, Repo: "a/b"},
		{Op: OpPush, Repo: `a\b`},
		{Op: OpPush, Repo: ".."},
		{Op: OpPush, Repo: "."},
		{Op: OpFetch, Repo: "../other"},
		{Op: OpFetch, Repo: "a\nb"},
		{Op: OpFetch, Repo: " api"},
		{Op: OpFetch, Force: true},
		// Fields of other operations.
		{Op: OpPush, Event: "Stop"},
		{Op: OpFetch, Author: "user"},
		{Op: OpPush, Env: map[string]string{"ATL_SESSION": "1"}},
		{Op: OpHook, Repo: "api"},
		{Op: OpHook, Event: "Stop", Env: map[string]string{"ATL_TASK": "other"}},
		{Op: OpHook, Event: "Stop", Env: map[string]string{"NO_COLOR": "1"}},
		{Op: OpHook, Event: "Stop now"},
		{Op: OpStatusLine, Env: map[string]string{"ATL_SESSION": "1"}},
		{Op: OpNote, Set: true},
		{Op: OpNotes, Author: "user"},
		{Op: OpStatusLine, Landings: []Landing{{Given: "/a", Path: "/a"}}},
		{Op: OpPush, Args: []string{"--all"}},
		{Op: OpNotes, Args: []string{"notes", "t2"}},
	} {
		code, out := lab.ask(t, req)
		if code != exitRefused || !strings.Contains(out, "atelier gate:") {
			t.Errorf("%+v: exit %d, output %q; want a refusal", req, code, out)
		}
		if got, ran := lab.argv(t); ran {
			t.Errorf("%+v: atl ran with %q", req, got)
		}
	}

	// Requests that are not a ControlRequest: another task's slug, unknown
	// fields, not JSON.
	for _, line := range []string{
		`{"op":"push","slug":"t2"}`,
		`{"op":"push","argv":["--all"]}`,
		`{"op":"push"} {"op":"fetch"}`,
		`push t1`,
		``,
	} {
		conn, err := net.Dial("unix", lab.sock)
		if err != nil {
			t.Fatal(err)
		}
		conn.Write([]byte(line + "\n"))
		dec := json.NewDecoder(conn)
		var out string
		code := -1
		for {
			var r controlReply
			if dec.Decode(&r) != nil {
				break
			}
			out += r.Output + r.Stderr
			if r.Exit != nil {
				code = *r.Exit
				break
			}
		}
		conn.Close()
		if code != exitRefused || !strings.Contains(out, "unreadable request") {
			t.Errorf("%q: exit %d, output %q; want a refusal", line, code, out)
		}
		if got, ran := lab.argv(t); ran {
			t.Errorf("%q: atl ran with %q", line, got)
		}
	}
}

// fakeTask records the task operations it is asked for.
type fakeTask struct {
	mu   sync.Mutex
	reqs []ControlRequest
	body [][]byte
}

func (f *fakeTask) Do(req ControlRequest, body []byte, stdout, stderr io.Writer) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, req)
	f.body = append(f.body, body)
	fmt.Fprintf(stdout, "out %s %d\n", req.Op, len(body))
	fmt.Fprintf(stderr, "err %s\n", req.Event)
	return 5
}

// TestControlTaskOps: task operations reach Task with their body, stdout
// and stderr stay apart, and the exit status names the operation; a gate
// without Task refuses them, and a refusal names none.
func TestControlTaskOps(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "atl.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	task := &fakeTask{}
	go (&Control{Slug: "t1", TaskID: 7, Atl: falseAtl, Task: task}).Serve(l)

	big := bytes.Repeat([]byte("0123456789abcdef"), 1<<20) // 16 MiB, far past the request line
	for _, c := range []struct {
		req  ControlRequest
		body []byte
	}{
		{ControlRequest{Op: OpHook, Event: "PreToolUse", Env: map[string]string{"ATL_SESSION": "3"},
			Landings: []Landing{{Given: "/t/x", Path: "/r/x"}}}, big},
		{ControlRequest{Op: OpHook, Event: "Stop"}, nil},
		{ControlRequest{Op: OpStatusLine, Env: map[string]string{"NO_COLOR": "1"}}, []byte(`{}`)},
		{ControlRequest{Op: OpNote, Author: "assistant"}, []byte("hello")},
		{ControlRequest{Op: OpNotes, Set: true, Clear: true}, nil},
	} {
		var out, errb strings.Builder
		code, ran, err := Ask(sock, c.req, c.body, &out, &errb, 30*time.Second)
		if err != nil || !ran || code != 5 {
			t.Errorf("%s: exit %d, ran %v, %v", c.req.Op, code, ran, err)
		}
		if want := fmt.Sprintf("out %s %d\n", c.req.Op, len(c.body)); out.String() != want {
			t.Errorf("%s: stdout %q, want %q", c.req.Op, out.String(), want)
		}
		if want := "err " + c.req.Event + "\n"; errb.String() != want {
			t.Errorf("%s: stderr %q, want %q", c.req.Op, errb.String(), want)
		}
		got := task.reqs[len(task.reqs)-1]
		if got.Op != c.req.Op || got.Event != c.req.Event || got.Author != c.req.Author || got.Body != int64(len(c.body)) {
			t.Errorf("%s: Task got %+v", c.req.Op, got)
		}
		if !bytes.Equal(task.body[len(task.body)-1], c.body) && len(c.body) > 0 {
			t.Errorf("%s: Task got a body of %d bytes, want %d", c.req.Op, len(task.body[len(task.body)-1]), len(c.body))
		}
	}

	// A body cut short, or over the limit, is refused before Task sees it.
	n := len(task.reqs)
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	conn.Write([]byte(`{"op":"hook","event":"Stop","body":100}` + "\nshort"))
	conn.(*net.UnixConn).CloseWrite()
	reply, _ := io.ReadAll(conn)
	conn.Close()
	if !strings.Contains(string(reply), "cut short") || len(task.reqs) != n {
		t.Errorf("short body: %s (Task called %d times)", reply, len(task.reqs)-n)
	}
	var errb strings.Builder
	code, ran, err := Ask(sock, ControlRequest{Op: OpNote}, make([]byte, 1<<20+1), io.Discard, &errb, 30*time.Second)
	if err != nil || ran || code != exitRefused || !strings.Contains(errb.String(), "too large") || len(task.reqs) != n {
		t.Errorf("oversized note: exit %d, ran %v, %v, %q", code, ran, err, errb.String())
	}

	// Without Task, task operations are refused; push still runs.
	sock2 := filepath.Join(dir, "atl2.sock")
	l2, err := net.Listen("unix", sock2)
	if err != nil {
		t.Fatal(err)
	}
	defer l2.Close()
	go (&Control{Slug: "t1", TaskID: 7, Atl: falseAtl}).Serve(l2)
	if code, ran, err := Ask(sock2, ControlRequest{Op: OpHook, Event: "Stop"}, nil, io.Discard, io.Discard, 0); err != nil || ran || code != exitRefused {
		t.Errorf("hook without Task: exit %d, ran %v, %v", code, ran, err)
	}
	if code, ran, err := Ask(sock2, ControlRequest{Op: OpFetch}, nil, io.Discard, io.Discard, 0); err != nil || !ran || code != 1 {
		t.Errorf("fetch: exit %d, ran %v, %v; want false's 1", code, ran, err)
	}
}

func TestAskNeedsAGate(t *testing.T) {
	if _, _, err := Ask(filepath.Join(t.TempDir(), "none.sock"), ControlRequest{Op: OpPush}, nil, os.Stderr, os.Stderr, 0); err == nil {
		t.Error("no error without a gate")
	}
}

// loudTask answers every request with more output than a socket holds,
// and says on started when it has begun.
type loudTask struct{ started chan struct{} }

func (l loudTask) Do(req ControlRequest, body []byte, stdout, stderr io.Writer) int {
	l.started <- struct{}{}
	chunk := bytes.Repeat([]byte("x"), 4<<10)
	for range 1024 { // 4 MiB, in writes short enough for the write timeout
		stdout.Write(chunk)
	}
	return 0
}

// TestControlTaskClientStopsReading: a client of a task operation that
// stops reading the reply holds the gate for one write timeout at most:
// two such requests with large bodies do not keep the task's next large
// hook input waiting for a slot until it fails.
func TestControlTaskClientStopsReading(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "atl.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	task := loudTask{started: make(chan struct{}, 10)}
	go (&Control{Slug: "t1", TaskID: 7, Task: task, WriteTimeout: 200 * time.Millisecond}).Serve(l)

	body := make([]byte, bigBody+1)
	line, _ := json.Marshal(ControlRequest{Op: OpHook, Event: "Stop", Body: int64(len(body))})
	for range maxBigBodies {
		conn, err := net.Dial("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		conn.Write(append(line, '\n'))
		conn.Write(body) // and never read
		select {
		case <-task.started:
		case <-time.After(5 * time.Second):
			t.Fatal("the request never reached Task")
		}
	}
	code, ran, err := Ask(sock, ControlRequest{Op: OpHook, Event: "Stop"}, body, io.Discard, io.Discard, 5*time.Second)
	if err != nil || !ran || code != 0 {
		t.Errorf("large hook input after clients that stopped reading: exit %d, ran %v, %v", code, ran, err)
	}
}

// closeNotifier is a listener whose connections say on closed when the
// server closes them.
type closeNotifier struct {
	net.Listener
	closed chan struct{}
}

func (l closeNotifier) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return notifyConn{conn, l.closed}, nil
}

type notifyConn struct {
	net.Conn
	closed chan struct{}
}

func (c notifyConn) Close() error {
	c.closed <- struct{}{}
	return c.Conn.Close()
}

// TestControlPushClientStopsReading: a client of a push or fetch that stops
// reading the reply holds the gate for one write timeout at most, however
// much atl prints.
func TestControlPushClientStopsReading(t *testing.T) {
	dir := t.TempDir()
	atl := filepath.Join(dir, "atl")
	if err := os.WriteFile(atl, []byte("#!/bin/sh\nhead -c 4194304 /dev/zero | tr '\\0' x\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", filepath.Join(dir, "atl.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	closed := make(chan struct{}, 4)
	go (&Control{Slug: "t1", TaskID: 7, Atl: atl, WriteTimeout: 200 * time.Millisecond}).Serve(closeNotifier{l, closed})

	for _, op := range []string{OpPush, OpFetch} {
		conn, err := net.Dial("unix", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		fmt.Fprintf(conn, `{"op":%q}`+"\n", op) // and never read
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			t.Errorf("%s: a client that stopped reading still holds the gate", op)
		}
	}
}

// TestControlPushConcurrency: at most maxRemoteRunning pushes and fetches
// run for a task at once; one more is refused at once, without running
// atl, and once one has finished the next runs.
func TestControlPushConcurrency(t *testing.T) {
	dir := t.TempDir()
	atl := filepath.Join(dir, "atl")
	script := "#!/bin/sh\n" +
		": > " + filepath.Join(dir, "running") + ".$$\n" +
		"while [ ! -f " + filepath.Join(dir, "release") + " ]; do sleep 0.05; done\n" +
		"echo done\n"
	if err := os.WriteFile(atl, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "atl.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	// Whatever happens, the held atl processes end with the test.
	t.Cleanup(func() { os.WriteFile(filepath.Join(dir, "release"), nil, 0o644) })
	go (&Control{Slug: "t1", TaskID: 7, Atl: atl}).Serve(l)

	running := func() int {
		m, _ := filepath.Glob(filepath.Join(dir, "running.*"))
		return len(m)
	}
	codes := make(chan int, maxRemoteRunning)
	for i := range maxRemoteRunning {
		op := []string{OpPush, OpFetch}[i%2]
		go func() {
			code, _, _ := Ask(sock, ControlRequest{Op: op}, nil, io.Discard, io.Discard, 0)
			codes <- code
		}()
	}
	deadline := time.Now().Add(10 * time.Second)
	for running() < maxRemoteRunning {
		if time.Now().After(deadline) {
			t.Fatalf("%d running, want %d", running(), maxRemoteRunning)
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, op := range []string{OpPush, OpFetch} {
		var errb bytes.Buffer
		code, ran, err := Ask(sock, ControlRequest{Op: op}, nil, io.Discard, &errb, 5*time.Second)
		if err != nil || code != exitRefused || ran || !strings.Contains(errb.String(), "running already") {
			t.Errorf("one more %s: %d %v %v %q", op, code, ran, err, errb.String())
		}
	}
	if n := running(); n != maxRemoteRunning {
		t.Errorf("%d atl processes ran, want %d", n, maxRemoteRunning)
	}
	if err := os.WriteFile(filepath.Join(dir, "release"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for range maxRemoteRunning {
		if code := <-codes; code != 0 {
			t.Errorf("held request: exit %d", code)
		}
	}
	var out bytes.Buffer
	if code, ran, err := Ask(sock, ControlRequest{Op: OpPush}, nil, &out, io.Discard, 5*time.Second); err != nil || code != 0 || !ran || out.String() != "done\n" {
		t.Errorf("after: %d %v %v %q", code, ran, err, out.String())
	}
}

// TestControlServeConnCap: the control socket serves at most maxConns
// connections at once; one more gets a refusal at once, and once those
// have gone requests are answered again.
func TestControlServeConnCap(t *testing.T) {
	lab := newControlLab(t)
	var held []net.Conn
	for range maxConns {
		conn, err := net.Dial("unix", lab.sock)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		held = append(held, conn) // and send nothing
	}
	var errb bytes.Buffer
	start := time.Now()
	code, ran, err := Ask(lab.sock, ControlRequest{Op: OpPush}, nil, io.Discard, &errb, 5*time.Second)
	if err != nil || code != exitRefused || ran || !strings.Contains(errb.String(), "being answered already") {
		t.Errorf("one more connection: %d %v %v %q", code, ran, err, errb.String())
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("the refusal took %s", d)
	}
	if _, ran := lab.argv(t); ran {
		t.Error("atl ran for a connection over the cap")
	}
	for _, conn := range held {
		conn.Close()
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		code, ran, err := Ask(lab.sock, ControlRequest{Op: OpPush}, nil, io.Discard, io.Discard, 5*time.Second)
		if err == nil && ran && code == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after the connections closed: %d %v %v", code, ran, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// failingListener fails its first Accept with err.
type failingListener struct {
	net.Listener
	once sync.Once
	err  error
}

func (l *failingListener) Accept() (net.Conn, error) {
	var err error
	l.once.Do(func() { err = l.err })
	if err != nil {
		return nil, err
	}
	return l.Listener.Accept()
}

// TestControlServeAcceptRetries: an Accept error other than a closed
// listener (a gate out of file descriptors) does not stop the control
// socket: requests are answered after it.
func TestControlServeAcceptRetries(t *testing.T) {
	lab := newControlLab(t)
	l, err := net.Listen("unix", lab.sock+"2")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	emfile := &net.OpError{Op: "accept", Net: "unix", Err: os.NewSyscallError("accept4", syscall.EMFILE)}
	go (&Control{Slug: "t1", TaskID: 7, Atl: filepath.Join(lab.dir, "atl")}).Serve(&failingListener{Listener: l, err: emfile})
	code, ran, err := Ask(lab.sock+"2", ControlRequest{Op: OpPush}, nil, io.Discard, io.Discard, 5*time.Second)
	if err != nil || !ran || code != 0 {
		t.Errorf("after a failed accept: %d %v %v", code, ran, err)
	}
}
