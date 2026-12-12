package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// The kinds of a LedgerEvent (the store's LedgerPulled and LedgerUsed).
const (
	LedgerPulled = "pulled" // the task pulled an image
	LedgerUsed   = "used"   // the task created a container
)

// LedgerEvent is what a task's gate records in the ledger
// (docs/resources.md): Docker cannot label a pulled image, and an anonymous
// volume has no label, so the gate notes which task pulled an image, and
// which image and volumes a container the task created uses. Built images
// are not recorded: they carry the task's label.
type LedgerEvent struct {
	Kind        string   // LedgerPulled | LedgerUsed
	Ref         string   // the reference the task named, normalised (see parseImageRef); "" for a create by ID
	ImageID     string   // full ID, resolved by the gate
	ContainerID string   // used only
	Volumes     []string // used only: names of the container's Type volume mounts
	At          time.Time
}

// The ledger's limits: at most ledgerQueue jobs wait (more are dropped), a
// job's lookup takes at most ledgerLookup, a stopping gate waits at most
// ledgerStopWait for the job under way (its Ledger write: the task
// server's takes at most 2s), and the drops while the queue stays full
// make one log line per ledgerDropLog. Variables for the tests.
var (
	ledgerQueue    = 64
	ledgerLookup   = 5 * time.Second
	ledgerStopWait = 3 * time.Second
	ledgerDropLog  = time.Minute
)

// ledgerHead is how much of a reply's body a ledgerWriter keeps: a
// container create's answer is a short JSON object.
const ledgerHead = 4 << 10

// ledgerJob is a Docker call the ledger records, as the gate saw it reply:
// a pull of ref (normalised), or the create of container.
type ledgerJob struct {
	kind      string
	ref       string
	container string
	at        time.Time
}

func (j ledgerJob) String() string {
	if j.kind == LedgerPulled {
		return "pull of " + j.ref
	}
	return "create of container " + j.container
}

// startLedger starts the gate's ledger goroutine (from init, with a
// Ledger): it runs the queued jobs one at a time, until stopLedger. The
// ledger is best effort: a job is queued once the reply is written, never
// waits for room (queueLedger), and is not retried, so the ledger never
// refuses, delays or changes a Docker call.
func (g *Gate) startLedger() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	lookup, wait := ledgerLookup, ledgerStopWait
	g.ledgerCtx = ctx
	g.ledgerQ = make(chan ledgerJob, ledgerQueue)
	g.ledgerStop = func() {
		cancel()
		select {
		case <-done:
		case <-time.After(wait):
			g.logf("note  ledger: a write still runs %s after the gate stopped; not waiting for it", wait)
		}
	}
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return // what is queued is dropped
			case j := <-g.ledgerQ:
				if ctx.Err() != nil {
					return
				}
				g.runLedger(ctx, lookup, j)
				if len(g.ledgerQ) == 0 {
					g.logDrops(true)
				}
			}
		}
	}()
}

// stopLedger ends the ledger goroutine, if any: queued jobs are dropped, a
// lookup under way is cancelled, and a Ledger write under way is waited
// for (at most ledgerStopWait), so that what it writes to can be closed.
func (g *Gate) stopLedger() {
	g.init()
	if g.ledgerStop != nil {
		g.ledgerStop()
	}
}

// queueLedger queues j for the ledger goroutine, or drops it if the queue
// is full (see logDrops). Without a ledger it does nothing.
func (g *Gate) queueLedger(j ledgerJob) {
	if g.ledgerQ == nil || g.ledgerCtx.Err() != nil {
		return
	}
	j.at = time.Now()
	select {
	case g.ledgerQ <- j:
	default:
		g.dropMu.Lock()
		g.dropped++
		g.dropMu.Unlock()
		g.logDrops(false)
	}
}

// logDrops logs the jobs dropped since its last line: at most once per
// ledgerDropLog while drops go on, and (drained) once the queue has
// emptied, so a flood of calls makes a few lines, not one per call.
func (g *Gate) logDrops(drained bool) {
	g.dropMu.Lock()
	n := g.dropped
	if n == 0 || !drained && !g.droppedLog.IsZero() && time.Since(g.droppedLog) < ledgerDropLog {
		g.dropMu.Unlock()
		return
	}
	g.dropped, g.droppedLog = 0, time.Now()
	g.dropMu.Unlock()
	g.logf("note  ledger: the queue was full (%d jobs): %d pulls or creates not recorded", cap(g.ledgerQ), n)
}

// runLedger resolves j with the gate's own lookups, which take at most
// lookup, and records it (Gate.Ledger). A failure, a panic included, is a
// line in the log; a lookup cut short by stopLedger is none.
func (g *Gate) runLedger(ctx context.Context, lookup time.Duration, j ledgerJob) {
	defer func() {
		if r := recover(); r != nil {
			g.logf("fail  ledger: %s: panic: %v", j, r)
		}
	}()
	lctx, cancel := context.WithTimeout(ctx, lookup)
	ev, ok, err := g.resolveLedger(lctx, j)
	cancel()
	if ctx.Err() != nil {
		return // stopped
	}
	if err == nil && ok {
		err = g.Ledger(ev)
	}
	if err != nil {
		g.logf("fail  ledger: %s: %v", j, err)
	}
}

// resolveLedger turns j into its event: the ID of the image pulled, or the
// image and volume mounts of the container created; false if there is
// nothing to record (a pull that left no image: it failed).
func (g *Gate) resolveLedger(ctx context.Context, j ledgerJob) (LedgerEvent, bool, error) {
	ev := LedgerEvent{Kind: j.kind, At: j.at}
	switch j.kind {
	case LedgerPulled:
		// The ref passed parseImageRef: nothing in it to escape.
		status, out, err := g.callCtx(ctx, "GET", "/images/"+j.ref+"/json", nil)
		switch {
		case err != nil:
			return ev, false, err
		case status == http.StatusNotFound:
			return ev, false, nil
		case status != http.StatusOK:
			return ev, false, fmt.Errorf("image inspect: status %d", status)
		}
		var img struct{ Id string }
		if err := json.Unmarshal(out, &img); err != nil {
			return ev, false, fmt.Errorf("image inspect: %v", err)
		}
		if img.Id == "" {
			return ev, false, fmt.Errorf("image inspect: no ID")
		}
		ev.Ref, ev.ImageID = j.ref, img.Id
	case LedgerUsed:
		status, out, err := g.callCtx(ctx, "GET", "/containers/"+url.PathEscape(j.container)+"/json", nil)
		switch {
		case err != nil:
			return ev, false, err
		case status == http.StatusNotFound:
			return ev, false, fmt.Errorf("container gone before it was looked up")
		case status != http.StatusOK:
			return ev, false, fmt.Errorf("container inspect: status %d", status)
		}
		var c struct {
			Id, Image string
			Config    struct{ Image string }
			Mounts    []struct{ Type, Name string }
		}
		if err := json.Unmarshal(out, &c); err != nil {
			return ev, false, fmt.Errorf("container inspect: %v", err)
		}
		ev.ContainerID, ev.ImageID = c.Id, c.Image
		if ev.ContainerID == "" {
			ev.ContainerID = j.container
		}
		ev.Ref = ledgerRef(c.Config.Image, c.Image)
		for _, m := range c.Mounts {
			if m.Type == "volume" && m.Name != "" {
				ev.Volumes = append(ev.Volumes, m.Name)
			}
		}
		if ev.ImageID == "" && ev.Ref == "" && len(ev.Volumes) == 0 {
			return ev, false, fmt.Errorf("container inspect: no image")
		}
	default:
		return ev, false, fmt.Errorf("unknown kind %q", j.kind)
	}
	return ev, true, nil
}

// ledgerRef is the ref a container was created from (its Config.Image,
// what the task named), normalised as parseImageRef reads it (latest when
// it names no tag or digest): "" when it named the image by its ID, or a
// prefix of it, or is no reference.
func ledgerRef(given, imageID string) string {
	hex := strings.TrimPrefix(given, "sha256:")
	if hex != "" && strings.Trim(hex, "0123456789abcdef") == "" && strings.HasPrefix(strings.TrimPrefix(imageID, "sha256:"), hex) {
		return ""
	}
	r, err := parseImageRef(given)
	if err != nil {
		return ""
	}
	if r.tag == "" && r.digest == "" {
		r.tag = "latest"
	}
	return r.String()
}

// LedgerRef is the ref a ledger row records for a container made from
// given (its Config.Image) that runs image imageID, as the gate records it
// (ledgerRef): for the one-off seeding of the ledger, which finds the
// containers on the daemon.
func LedgerRef(given, imageID string) string { return ledgerRef(given, imageID) }

// forwardLedger is forward for a call the ledger records: with a ledger,
// through lw (which wraps w), which then holds what it saw of the reply;
// false without one.
func (g *Gate) forwardLedger(w http.ResponseWriter, r *http.Request, body any, lw *ledgerWriter) bool {
	if g.ledgerQ == nil {
		g.forward(w, r, body)
		return false
	}
	lw.ResponseWriter = w
	g.forward(lw, r, body)
	return true
}

// streamErrors are how an error starts in the stream of a pull (a
// jsonmessage, as dockerd encodes it: no space before the value). A quote
// inside a message is escaped, so neither is ever part of one.
var streamErrors = [][]byte{[]byte(`"errorDetail":`), []byte(`"error":`)}

// ledgerWriter is the ResponseWriter of a call the ledger records: it notes
// the status, with keep the first ledgerHead bytes of the body, and with
// watch whether the body (a pull's progress stream) carries an error, and
// passes everything on unchanged, as it comes. Flush, FlushError and
// Hijack (and Unwrap, for http.ResponseController, which the reverse proxy
// flushes and switches protocols with) reach the writer it wraps, so
// streams work as without it.
type ledgerWriter struct {
	http.ResponseWriter
	status int
	keep   bool
	head   []byte
	watch  bool
	failed bool   // watch: an error went by
	tail   []byte // watch: the last bytes written, for an error split between writes
}

func (w *ledgerWriter) WriteHeader(status int) {
	if w.status == 0 && status >= 200 { // not an informational (1xx) header
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *ledgerWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.keep && len(w.head) < ledgerHead {
		w.head = append(w.head, b[:min(len(b), ledgerHead-len(w.head))]...)
	}
	if w.watch && !w.failed {
		w.scan(b)
	}
	return w.ResponseWriter.Write(b)
}

// scan looks for an error in b, and across the end of the previous write
// and the start of b.
func (w *ledgerWriter) scan(b []byte) {
	longest := 0
	for _, e := range streamErrors {
		longest = max(longest, len(e))
	}
	seam := append(w.tail, b[:min(len(b), longest-1)]...)
	for _, e := range streamErrors {
		if bytes.Contains(seam, e) || bytes.Contains(b, e) {
			w.failed = true
			return
		}
	}
	if len(seam) > longest-1 {
		seam = seam[len(seam)-(longest-1):]
	}
	if len(b) >= longest-1 {
		seam = b[len(b)-(longest-1):]
	}
	w.tail = append(w.tail[:0], seam...)
}

func (w *ledgerWriter) Flush() { w.FlushError() }

func (w *ledgerWriter) FlushError() error {
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *ledgerWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

func (w *ledgerWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
