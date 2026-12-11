package sandbox

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The proxy flushes, and stream hijacks, through a ledgerWriter.
var (
	_ http.Flusher  = (*ledgerWriter)(nil)
	_ http.Hijacker = (*ledgerWriter)(nil)
)

// newLedgerGate is newGate with record as its Ledger, and its log.
func newLedgerGate(t *testing.T, record func(LedgerEvent) error) (*gateClient, *lockedLog) {
	t.Helper()
	logs := &lockedLog{}
	c := newGateWith(t, func(g *Gate) {
		g.Log = log.New(logs, "", 0)
		g.Ledger = record
	})
	return c, logs
}

// ledgerEvents is a Ledger that sends what it records on the channel.
func ledgerEvents() (chan LedgerEvent, func(LedgerEvent) error) {
	ch := make(chan LedgerEvent, 100)
	return ch, func(ev LedgerEvent) error { ch <- ev; return nil }
}

func nextEvent(t *testing.T, ch <-chan LedgerEvent) LedgerEvent {
	t.Helper()
	select {
	case ev := <-ch:
		return ev
	case <-time.After(5 * time.Second):
		t.Fatal("nothing recorded")
		return LedgerEvent{}
	}
}

// waitLog waits until the gate log has want.
func waitLog(t *testing.T, logs *lockedLog, want string) {
	t.Helper()
	for give := time.Now().Add(5 * time.Second); !strings.Contains(logs.String(), want); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(give) {
			t.Fatalf("the log has no %q:\n%s", want, logs.String())
		}
	}
}

// TestGateLedger: a pull that leaves the image records it as pulled, a
// container create the image it runs from and its volumes (named and
// anonymous, not binds) as used, by the IDs the gate looks up. A failed or
// refused pull or create records nothing, nor does a build.
func TestGateLedger(t *testing.T) {
	ch, record := ledgerEvents()
	c, _ := newLedgerGate(t, record)
	start := time.Now()
	if status, out := c.do("POST", "/v1.45/images/create?fromImage=postgres&tag=17", ""); status != http.StatusOK || !strings.Contains(out, "Downloaded") {
		t.Fatalf("pull: %d %s", status, out)
	}
	ev := nextEvent(t, ch)
	if ev.Kind != LedgerPulled || ev.Ref != "docker.io/library/postgres:17" || ev.ImageID != "sha256:p1" ||
		ev.ContainerID != "" || ev.Volumes != nil || ev.At.Before(start) || ev.At.After(time.Now()) {
		t.Errorf("pull recorded %+v", ev)
	}
	digest := "sha256:" + strings.Repeat("b", 64)
	if status, _ := c.do("POST", "/images/create?fromImage=ghcr.io/you/tool@"+digest, ""); status != http.StatusOK {
		t.Fatalf("pull by digest: %d", status)
	}
	if ev := nextEvent(t, ch); ev.Ref != "ghcr.io/you/tool@"+digest || ev.ImageID != "sha256:p2" {
		t.Errorf("pull by digest recorded %+v", ev)
	}

	// Recorded in order: what records nothing is followed by a pull whose
	// event must come next.
	mark := func(what, tag string) {
		t.Helper()
		if status, _ := c.do("POST", "/images/create?fromImage=alpine&tag="+tag, ""); status != http.StatusOK {
			t.Fatalf("pull alpine:%s: %d", tag, status)
		}
		if ev := nextEvent(t, ch); ev.Ref != "docker.io/library/alpine:"+tag {
			t.Errorf("after %s: recorded %+v", what, ev)
		}
	}
	// A pull of a tag the daemon has already: recorded if it succeeds, not
	// if it fails under way.
	c.d.mu.Lock()
	c.d.objects = append(c.d.objects, &object{"images", "sha256:b1", "broken/image:2", map[string]string{}})
	c.d.mu.Unlock()
	if status, _ := c.do("POST", "/images/create?fromImage=localstack/localstack&tag=4", ""); status != http.StatusOK {
		t.Fatalf("pull localstack/localstack:4: %d", status)
	}
	if ev := nextEvent(t, ch); ev.Ref != "docker.io/localstack/localstack:4" || ev.ImageID != "sha256:a1" {
		t.Errorf("pull of a tag there already recorded %+v", ev)
	}
	for _, uri := range []string{
		"/images/create?fromImage=missing/image&tag=1", // 404 before the stream
		"/images/create?fromImage=broken/image&tag=1",  // 200, the error in the stream: no image
		"/images/create?fromImage=broken/image&tag=2",  // the same, with an image of that tag from before
		"/images/create?fromImage=atelier-task&tag=latest",
		"/images/create?fromImage=localhost:5000/x&tag=1",
		"/build?t=atl_abc123-tool",
	} {
		c.do("POST", uri, "")
		mark(uri, "1")
	}

	body := `{"Image":"postgres:17","Volumes":{"/var/lib/postgresql/data":{}},"HostConfig":{` +
		`"Binds":["` + c.root + `:/src","myvol:/data"],"Mounts":[{"Type":"volume","Target":"/cache"},{"Type":"bind","Source":"` + c.root + `","Target":"/b"}]}}`
	status, out := c.do("POST", "/v1.45/containers/create?name=db", body)
	var created struct{ Id string }
	if status != http.StatusCreated || json.Unmarshal([]byte(out), &created) != nil || created.Id == "" {
		t.Fatalf("create: %d %s", status, out)
	}
	ev = nextEvent(t, ch)
	if ev.Kind != LedgerUsed || ev.Ref != "docker.io/library/postgres:17" || ev.ImageID != "sha256:p1" || ev.ContainerID != created.Id ||
		!slices.Equal(ev.Volumes, []string{"myvol", "anon1-2", "anon1-4"}) {
		t.Errorf("create recorded %+v", ev)
	}
	// By ID or a prefix of it: no ref.
	for _, image := range []string{"a5", "sha256:a5"} {
		if status, out := c.do("POST", "/containers/create", `{"Image":"`+image+`"}`); status != http.StatusCreated {
			t.Fatalf("create from %s: %d %s", image, status, out)
		}
		if ev := nextEvent(t, ch); ev.Kind != LedgerUsed || ev.Ref != "" || ev.ImageID != "sha256:a5" || ev.Volumes != nil {
			t.Errorf("create from %s recorded %+v", image, ev)
		}
	}
	// A tag that is no ID: latest.
	if status, _ := c.do("POST", "/containers/create", `{"Image":"ghcr.io/you/tool:1"}`); status != http.StatusCreated {
		t.Fatalf("create from ghcr.io/you/tool:1: %d", status)
	}
	if ev := nextEvent(t, ch); ev.Ref != "ghcr.io/you/tool:1" || ev.ImageID != "sha256:a3" {
		t.Errorf("create from ghcr.io/you/tool:1 recorded %+v", ev)
	}
	for _, body := range []string{
		`{"Image":"missing:1"}`, // the daemon's 404
		`{"Image":"postgres:17","HostConfig":{"Privileged":true}}`,
		`{"Image":"postgres:17","HostConfig":{"Binds":["hostvol:/data"]}}`,
	} {
		if status, _ := c.do("POST", "/containers/create", body); status == http.StatusCreated {
			t.Fatalf("create %s: created", body)
		}
		mark(body, "2")
	}
	// Other creates are not containers.
	c.do("POST", "/volumes/create", `{"Name":"atl_abc123_v"}`)
	mark("volume create", "3")
}

// TestGateLedgerBestEffort: the ledger never holds up or fails a Docker
// call. A Ledger that blocks leaves the replies alone; what does not fit in
// the queue meanwhile is dropped with a log line; a Ledger that
// fails or panics, and a lookup that hangs (until its timeout), are lines
// in the log.
func TestGateLedgerBestEffort(t *testing.T) {
	defer func(q int, l time.Duration) { ledgerQueue, ledgerLookup = q, l }(ledgerQueue, ledgerLookup)
	ledgerQueue = 2

	entered := make(chan LedgerEvent, 10)
	release := make(chan struct{})
	c, logs := newLedgerGate(t, func(ev LedgerEvent) error {
		entered <- ev
		<-release
		return nil
	})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	pull := func(tag string) {
		t.Helper()
		start := time.Now()
		if status, _ := c.do("POST", "/images/create?fromImage=postgres&tag="+tag, ""); status != http.StatusOK {
			t.Fatalf("pull %s: %d", tag, status)
		}
		if took := time.Since(start); took > 2*time.Second {
			t.Errorf("pull %s took %s", tag, took)
		}
	}
	pull("1")
	nextEvent(t, entered) // the ledger goroutine is blocked in it
	pull("2")
	pull("3") // the queue is full
	pull("4") // dropped
	if n := strings.Count(logs.String(), "not recorded"); n != 1 || !strings.Contains(logs.String(), "the queue was full (2 jobs): 1 pulls or creates not recorded") {
		t.Errorf("%d drops logged:\n%s", n, logs.String())
	}
	close(release)
	// Job 2 leaves the queue before pull 5, so that 5 fits in it.
	if ev := nextEvent(t, entered); ev.Ref != "docker.io/library/postgres:2" {
		t.Errorf("recorded %s, want postgres:2", ev.Ref)
	}
	pull("5")
	for _, want := range []string{"3", "5"} {
		if ev := nextEvent(t, entered); ev.Ref != "docker.io/library/postgres:"+want {
			t.Errorf("recorded %s, want postgres:%s", ev.Ref, want)
		}
	}

	c, logs = newLedgerGate(t, func(ev LedgerEvent) error {
		if strings.HasSuffix(ev.Ref, ":1") {
			return errors.New("database is locked")
		}
		panic("boom")
	})
	pull("1")
	pull("2")
	waitLog(t, logs, "fail  ledger: pull of docker.io/library/postgres:1: database is locked")
	waitLog(t, logs, "fail  ledger: pull of docker.io/library/postgres:2: panic: boom")
	pull("3")

	// A short lookup for this gate only (startLedger takes it as a gate
	// starts): the gates above make real lookups, which must not time out
	// under load.
	ledgerLookup = 200 * time.Millisecond
	ch, record := ledgerEvents()
	c, logs = newLedgerGate(t, record)
	hold := make(chan struct{})
	defer close(hold)
	c.d.mu.Lock()
	c.d.imageHold = hold
	c.d.mu.Unlock()
	pull("1")
	waitLog(t, logs, "fail  ledger: pull of docker.io/library/postgres:1: ")
	if !strings.Contains(logs.String(), "deadline exceeded") {
		t.Errorf("a hung lookup is not a timeout:\n%s", logs.String())
	}
	if len(ch) != 0 {
		t.Errorf("recorded %+v", <-ch)
	}
}

// TestGateLedgerStreams: through a ledgerWriter, a pull's progress
// reaches the client as the daemon sends it, and the event comes only once
// the pull is done; attach, which takes over the connection, works as
// without it.
func TestGateLedgerStreams(t *testing.T) {
	ch, record := ledgerEvents()
	c, _ := newLedgerGate(t, record)
	hold := make(chan struct{})
	c.d.mu.Lock()
	c.d.pullHold = hold
	c.d.mu.Unlock()
	// The headers and the first line, both held back without the flushes.
	type started struct {
		body io.ReadCloser
		in   *bufio.Reader
		line string
		err  error
	}
	first := make(chan started, 1)
	go func() {
		req, _ := http.NewRequest("POST", "http://gate/images/create?fromImage=postgres&tag=17", nil)
		resp, err := c.http.Do(req)
		if err != nil {
			first <- started{err: err}
			return
		}
		in := bufio.NewReader(resp.Body)
		line, err := in.ReadString('\n')
		first <- started{resp.Body, in, line, err}
	}()
	var in *bufio.Reader
	select {
	case s := <-first:
		if s.err != nil || !strings.Contains(s.line, "Pulling from") {
			close(hold)
			t.Fatalf("first progress line %q, %v", s.line, s.err)
		}
		defer s.body.Close()
		in = s.in
	case <-time.After(5 * time.Second):
		close(hold)
		t.Fatal("the pull's progress was held back")
	}
	if len(ch) != 0 {
		t.Errorf("recorded before the pull was done: %+v", <-ch)
	}
	close(hold)
	if rest, _ := io.ReadAll(in); !strings.Contains(string(rest), "Downloaded") {
		t.Errorf("rest of the pull %q", rest)
	}
	if ev := nextEvent(t, ch); ev.Kind != LedgerPulled || ev.Ref != "docker.io/library/postgres:17" {
		t.Errorf("recorded %+v", ev)
	}

	// Attach through a ledgerWriter: the connection is taken over.
	d, upstream := newDaemon(t)
	g := &Gate{ID: testID, Root: t.TempDir(), Upstream: upstream}
	sock := filepath.Join(t.TempDir(), "gate.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.ServeHTTP(&ledgerWriter{ResponseWriter: w, keep: true}, r)
	})}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	io.WriteString(conn, "POST /v1.45/containers/mine/attach?stream=1&stdin=1&stdout=1 HTTP/1.1\r\nHost: d\r\n"+
		"Connection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
	fromGate := bufio.NewReader(conn)
	resp, err := http.ReadResponse(fromGate, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("attach: %v %v", resp, err)
	}
	d.mu.Lock()
	container := d.attached[len(d.attached)-1]
	d.mu.Unlock()
	io.WriteString(container, "out\n")
	if line, err := fromGate.ReadString('\n'); line != "out\n" {
		t.Errorf("client got %q, %v", line, err)
	}
	io.WriteString(conn, "in\n")
	if line, err := bufio.NewReader(container).ReadString('\n'); line != "in\n" {
		t.Errorf("container got %q, %v", line, err)
	}
}

// TestGateLedgerNoDocker: the assistant's gate has no ledger, even given one.
func TestGateLedgerNoDocker(t *testing.T) {
	g := &Gate{ID: AssistantID("/a"), NoDocker: true, Upstream: "/nonexistent.sock",
		Ledger: func(LedgerEvent) error { t.Error("recorded"); return nil }}
	g.init()
	if g.ledgerQ != nil {
		t.Error("a NoDocker gate has a ledger queue")
	}
	g.queueLedger(ledgerJob{kind: LedgerPulled, ref: "docker.io/library/alpine:1"})
	g.stopLedger()
}

func TestLedgerRef(t *testing.T) {
	for given, want := range map[string]string{
		"postgres":    "docker.io/library/postgres:latest",
		"postgres:16": "docker.io/library/postgres:16",
		"ghcr.io/a/b@sha256:" + strings.Repeat("c", 64): "ghcr.io/a/b@sha256:" + strings.Repeat("c", 64),
		"abc1":          "", // a prefix of the ID
		"sha256:abc123": "",
		"abc9":          "docker.io/library/abc9:latest", // a name that is no prefix
		"":              "",
		"Bad Name":      "",
	} {
		if got := ledgerRef(given, "sha256:abc123def"); got != want {
			t.Errorf("ledgerRef(%q) = %q, want %q", given, got, want)
		}
	}
}

// TestGateLedgerDropLog: a flood of calls while the queue is full makes two
// log lines, not one per call: the first drop, then, once the queue has
// emptied, how many more went.
func TestGateLedgerDropLog(t *testing.T) {
	defer func(q int) { ledgerQueue = q }(ledgerQueue)
	ledgerQueue = 1
	entered := make(chan LedgerEvent, 10)
	release := make(chan struct{})
	c, logs := newLedgerGate(t, func(ev LedgerEvent) error {
		entered <- ev
		<-release
		return nil
	})
	pull := func(tag string) {
		t.Helper()
		if status, _ := c.do("POST", "/images/create?fromImage=postgres&tag="+tag, ""); status != http.StatusOK {
			t.Fatalf("pull %s: %d", tag, status)
		}
	}
	pull("0")
	nextEvent(t, entered)
	pull("1") // queued
	for i := range 20 {
		pull(fmt.Sprint("x", i))
	}
	if n := strings.Count(logs.String(), "not recorded"); n != 1 {
		t.Errorf("%d lines for 20 drops:\n%s", n, logs.String())
	}
	close(release)
	if ev := nextEvent(t, entered); ev.Ref != "docker.io/library/postgres:1" {
		t.Errorf("recorded %+v", ev)
	}
	waitLog(t, logs, "the queue was full (1 jobs): 19 pulls or creates not recorded")
	if n := strings.Count(logs.String(), "not recorded"); n != 2 {
		t.Errorf("%d lines for 20 drops:\n%s", n, logs.String())
	}
}

// TestGateLedgerStop: stopping the gate waits for a Ledger write under way
// (what it writes to is closed next), but not for long; a lookup it cuts
// short is no failure.
func TestGateLedgerStop(t *testing.T) {
	defer func(w time.Duration) { ledgerStopWait = w }(ledgerStopWait)
	ledgerStopWait = 2 * time.Second
	entered := make(chan LedgerEvent, 10)
	var wrote atomic.Bool
	c, logs := newLedgerGate(t, func(ev LedgerEvent) error {
		entered <- ev
		time.Sleep(300 * time.Millisecond)
		wrote.Store(true)
		return nil
	})
	c.do("POST", "/images/create?fromImage=postgres&tag=1", "")
	nextEvent(t, entered)
	c.g.stopLedger()
	if !wrote.Load() {
		t.Error("stopLedger returned while the write ran")
	}
	if strings.Contains(logs.String(), "not waiting") {
		t.Errorf("log:\n%s", logs.String())
	}

	ledgerStopWait = 100 * time.Millisecond
	release := make(chan struct{})
	defer close(release)
	c, logs = newLedgerGate(t, func(ev LedgerEvent) error {
		entered <- ev
		<-release
		return nil
	})
	c.do("POST", "/images/create?fromImage=postgres&tag=1", "")
	nextEvent(t, entered)
	start := time.Now()
	c.g.stopLedger()
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("stopLedger took %s with a write that hangs", took)
	}
	waitLog(t, logs, "note  ledger: a write still runs")

	ch, record := ledgerEvents()
	c, logs = newLedgerGate(t, record)
	hold := make(chan struct{})
	defer close(hold)
	c.d.mu.Lock()
	c.d.imageHold = hold
	c.d.mu.Unlock()
	c.do("POST", "/images/create?fromImage=postgres&tag=1", "")
	for give := time.Now().Add(5 * time.Second); c.d.saw("GET /images/docker.io/library/postgres:1") == ""; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(give) {
			t.Fatal("no lookup")
		}
	}
	c.g.stopLedger()
	if strings.Contains(logs.String(), "fail") || len(ch) != 0 {
		t.Errorf("a lookup cut short by the stop: log:\n%s", logs.String())
	}
}

// noFlush is a ResponseWriter that cannot flush.
type noFlush struct{ http.ResponseWriter }

// TestLedgerWriter: the writer passes every byte on as it comes, sees an
// error in a pull's stream wherever the writes cut it, and not in a
// message that quotes one; FlushError passes the wrapped writer's on.
func TestLedgerWriter(t *testing.T) {
	stream := `{"status":"Pulling fs layer","id":"a"}` + "\n" + `{"errorDetail":{"message":"unexpected EOF"},"error":"unexpected EOF"}` + "\n"
	for _, size := range []int{1, 2, 3, 5, 13, 14, 40, len(stream)} {
		for _, s := range []string{stream, strings.Replace(stream, `"errorDetail":{"message":"unexpected EOF"},`, "", 1)} {
			rec := httptest.NewRecorder()
			w := &ledgerWriter{ResponseWriter: rec, watch: true}
			for i := 0; i < len(s); i += size {
				w.Write([]byte(s[i:min(i+size, len(s))]))
			}
			if !w.failed || rec.Body.String() != s || w.status != http.StatusOK {
				t.Errorf("writes of %d: failed %v, status %d, passed on %q", size, w.failed, w.status, rec.Body.String())
			}
		}
		ok := `{"status":"said \"error\": and \"errorDetail\": in a message"}` + "\n" + `{"status":"Downloaded"}` + "\n"
		w := &ledgerWriter{ResponseWriter: httptest.NewRecorder(), watch: true}
		for i := 0; i < len(ok); i += size {
			w.Write([]byte(ok[i:min(i+size, len(ok))]))
		}
		if w.failed {
			t.Errorf("writes of %d: an error in a quoted message", size)
		}
	}
	if err := http.NewResponseController(&ledgerWriter{ResponseWriter: httptest.NewRecorder()}).Flush(); err != nil {
		t.Errorf("flush: %v", err)
	}
	if err := http.NewResponseController(&ledgerWriter{ResponseWriter: noFlush{httptest.NewRecorder()}}).Flush(); !errors.Is(err, http.ErrNotSupported) {
		t.Errorf("flush of a writer that cannot: %v", err)
	}
}

// eachLedger runs test on gates without a Ledger, then with one (that
// records nothing): what the gate allows and refuses is the same through
// a ledgerWriter. ledger sets a gate up for the run.
func eachLedger(t *testing.T, test func(t *testing.T, ledger func(*Gate))) {
	for _, on := range []bool{false, true} {
		t.Run(fmt.Sprintf("ledger=%v", on), func(t *testing.T) {
			test(t, func(g *Gate) {
				if on {
					g.Ledger = func(LedgerEvent) error { return nil }
				}
			})
		})
	}
}
