package sandbox

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// A relay moves to a new atl by itself. The container's main command runs
// the atl at InBin that was there when the container started; an update of
// atl installs a new one there (InstallBin: another file, renamed in) and
// replaces the gate, whose handshake the old relay's may not be. So before
// it tries to reach the gate, the relay compares InBin with the file it
// runs (update), and once they differ it execs the new one in its place
// (handOver): the same process, so the container's init keeps its child
// and the container keeps running. Its listening sockets and the clients
// it accepted but had not carried yet go across as open file descriptors,
// which the new relay takes over (takeHandover): a client never finds the
// socket missing or refusing, and the one whose connection set it off is
// served by the new relay. The connections it carries end: they were to
// the gate an update replaces, whose connections end anyway.

// relayHandoverVar is the environment variable a relay hands over in:
// relayHandover, as JSON.
const relayHandoverVar = "ATL_RELAY_HANDOVER"

// relayHandoverVersion is the version of relayHandover a relay hands over.
// It execs a new atl only if `<atl> relay --adopts <version>` exits 0: one
// older than the handover (a downgrade) would not take over the sockets,
// and one that does not run here at all would leave the container without
// its relay.
const relayHandoverVersion = 1

// relayAdoptsWait bounds `atl relay --adopts`.
const relayAdoptsWait = 10 * time.Second

// adoptsArgs answers `atl relay --adopts <version>`: ok if args are that,
// with the exit status (0: a relay of this atl takes over a handover of
// that version).
func adoptsArgs(args []string) (code int, ok bool) {
	if len(args) != 2 || args[0] != "--adopts" {
		return 0, false
	}
	if args[1] != strconv.Itoa(relayHandoverVersion) {
		return 1, true
	}
	return 0, true
}

// binID tells an atl binary from another: a new one is another file
// (InstallBin renames it in), or the same one rewritten (size, time).
type binID struct {
	Dev, Ino    uint64
	Size, Mtime int64
}

func statBin(path string) (binID, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return binID{}, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || !fi.Mode().IsRegular() {
		return binID{}, fmt.Errorf("%s: not a regular file", path)
	}
	return binID{Dev: uint64(st.Dev), Ino: uint64(st.Ino), Size: fi.Size(), Mtime: fi.ModTime().UnixNano()}, nil
}

// relayUpdates is what update knows: the binary the relay runs, and the
// last one it could not move to, not tried again.
type relayUpdates struct {
	mu      sync.Mutex
	self    binID
	refused binID
}

// startedFrom is the binary r runs: the one its predecessor exec'd, as it
// saw r.bin (compared the same way, so no difference of the two ways to
// stat it can have the relay exec itself again and again); else its own
// executable, which InBin may no longer be.
func (r *relayServer) startedFrom(h *relayHandover) binID {
	if h != nil {
		return h.Bin
	}
	if id, err := statBin("/proc/self/exe"); err == nil {
		return id
	}
	id, _ := statBin(r.bin)
	return id
}

// update moves the relay to the atl at r.bin if that is no longer the
// binary it runs and it adopts this relay's handover; it returns only if
// the relay stays. A binary that does not, or cannot be exec'd, is logged
// and not tried again until it changes. One update at a time: the others
// wait, their clients in r.pending, which handOver hands over too.
func (r *relayServer) update() {
	if r.bin == "" {
		return
	}
	u := &r.updates
	u.mu.Lock()
	defer u.mu.Unlock()
	bin, err := statBin(r.bin)
	if err != nil || bin == u.self || bin == u.refused {
		return
	}
	if err := adopts(r.bin); err != nil {
		r.log("stays on this atl: the one now at %s cannot take over from it: %v", r.bin, err)
		u.refused = bin
		return
	}
	// Changed meanwhile (InstallBin sets the times of the file it renamed
	// in): the next connection tries that.
	if again, err := statBin(r.bin); err != nil || again != bin {
		return
	}
	r.log("moves to the new atl at %s", r.bin)
	err = r.handOver(bin)
	r.log("stays on this atl: %v", err)
	u.refused = bin
}

// adopts runs `<bin> relay --adopts <relayHandoverVersion>`.
func adopts(bin string) error {
	ctx, cancel := context.WithTimeout(context.Background(), relayAdoptsWait)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "relay", "--adopts", strconv.Itoa(relayHandoverVersion)).CombinedOutput()
	if err != nil {
		if s := strings.TrimSpace(string(out)); s != "" {
			err = fmt.Errorf("%w: %s", err, s)
		}
		return err
	}
	return nil
}

// relayHandover is what a relay hands the one it execs, as file
// descriptors left open across the exec.
type relayHandover struct {
	Bin   binID          `json:"bin"`   // the binary exec'd, as update saw it
	Socks map[string]int `json:"socks"` // its listening sockets: path → fd
	Conns []handedConn   `json:"conns"` // clients accepted, not yet carried
}

type handedConn struct {
	Ch byte `json:"ch"` // its channel (chanControl, chanDocker)
	FD int  `json:"fd"`
}

// handOver execs bin (r.bin, whose binID it is) as `atl relay`, handing it
// r's sockets and the clients in r.pending; it returns only if that
// fails. The accept loops are held first (pause): what they accept after
// would be lost.
func (r *relayServer) handOver(bin binID) error {
	r.pause()
	defer r.resume()
	r.mu.Lock()
	defer r.mu.Unlock()
	h := relayHandover{Bin: bin, Socks: map[string]int{}}
	// Copies of the descriptors (File), which only the exec keeps open:
	// r's own close with it.
	var files []*os.File
	defer func() {
		for _, f := range files {
			f.Close()
		}
	}()
	inherit := func(c interface{ File() (*os.File, error) }) (int, error) {
		f, err := c.File()
		if err != nil {
			return 0, err
		}
		files = append(files, f)
		return inheritable(f)
	}
	for path, l := range r.ls {
		fd, err := inherit(l)
		if err != nil {
			return fmt.Errorf("hand over %s: %w", path, err)
		}
		h.Socks[path] = fd
	}
	for c, ch := range r.pending {
		fd, err := inherit(c)
		if err != nil {
			return fmt.Errorf("hand over a client: %w", err)
		}
		h.Conns = append(h.Conns, handedConn{Ch: ch, FD: fd})
	}
	b, err := json.Marshal(h)
	if err != nil {
		return err
	}
	env := []string{relayHandoverVar + "=" + string(b)}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, relayHandoverVar+"=") {
			env = append(env, kv)
		}
	}
	// The command line of the container's main command: ParseActivity
	// knows it.
	return fmt.Errorf("exec %s: %w", r.bin, syscall.Exec(r.bin, []string{r.bin, "relay"}, env))
}

// inheritable clears f's close-on-exec flag and returns its descriptor.
func inheritable(f *os.File) (int, error) {
	rc, err := f.SyscallConn()
	if err != nil {
		return 0, err
	}
	var fd int
	var ferr error
	if err := rc.Control(func(p uintptr) {
		fd = int(p)
		_, ferr = unix.FcntlInt(p, unix.F_SETFD, 0)
	}); err != nil {
		return 0, err
	}
	return fd, ferr
}

// pause holds the accept loops (serve) until resume: each wakes on a
// deadline past and waits in park, having put what it accepted in
// r.pending.
func (r *relayServer) pause() {
	r.mu.Lock()
	r.paused = make(chan struct{})
	r.parked.Add(len(r.ls))
	ls := r.ls
	r.mu.Unlock()
	for _, l := range ls {
		l.SetDeadline(time.Unix(1, 0))
	}
	r.parked.Wait()
}

// park waits, in an accept loop, for resume; false if no pause holds the
// loops.
func (r *relayServer) park() bool {
	r.mu.Lock()
	paused := r.paused
	r.mu.Unlock()
	if paused == nil {
		return false
	}
	r.parked.Done()
	<-paused
	return true
}

func (r *relayServer) resume() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, l := range r.ls {
		l.SetDeadline(time.Time{})
	}
	close(r.paused)
	r.paused = nil
}

// takeHandover reads, and removes from the environment, the handover of
// the relay that exec'd this one; nil if none.
func takeHandover(logf func(string, ...any)) *relayHandover {
	v, ok := os.LookupEnv(relayHandoverVar)
	if !ok {
		return nil
	}
	os.Unsetenv(relayHandoverVar)
	var h relayHandover
	if err := json.Unmarshal([]byte(v), &h); err != nil {
		logf("$%s unreadable (%v): making the sockets anew", relayHandoverVar, err)
		return nil
	}
	return &h
}

// inheritedFile is the descriptor fd handed over; nil for one of stdin,
// stdout or stderr, which no relay hands over.
func inheritedFile(fd int, name string) *os.File {
	if fd <= 2 {
		return nil
	}
	return os.NewFile(uintptr(fd), name)
}

// listener is the socket at path handed over, if it is one listening
// there (nil otherwise: run makes it anew); the descriptor is closed
// either way.
func (h *relayHandover) listener(path string, logf func(string, ...any)) *net.UnixListener {
	if h == nil {
		return nil
	}
	fd, ok := h.Socks[path]
	if !ok {
		return nil
	}
	delete(h.Socks, path)
	f := inheritedFile(fd, path)
	if f == nil {
		logf("%s: handed over as descriptor %d: making it anew", path, fd)
		return nil
	}
	defer f.Close()
	l, err := net.FileListener(f)
	if err != nil {
		logf("%s: handed over: %v: making it anew", path, err)
		return nil
	}
	ul, ok := l.(*net.UnixListener)
	if !ok || ul.Addr().String() != path {
		logf("%s: handed over a socket listening on %s: making it anew", path, l.Addr())
		l.Close()
		return nil
	}
	// As one it made: the socket file goes with it.
	ul.SetUnlinkOnClose(true)
	return ul
}

// adoptedConn is a client handed over, of channel ch.
type adoptedConn struct {
	*net.UnixConn
	ch byte
}

// conns are the clients handed over that are connections of a unix
// socket, on a channel a relay serves; the others are closed.
func (h *relayHandover) conns(logf func(string, ...any)) []adoptedConn {
	if h == nil {
		return nil
	}
	var cs []adoptedConn
	for _, hc := range h.Conns {
		f := inheritedFile(hc.FD, "client")
		if f == nil {
			continue
		}
		c, err := net.FileConn(f)
		f.Close()
		if err != nil {
			logf("a client handed over: %v", err)
			continue
		}
		uc, ok := c.(*net.UnixConn)
		if !ok || hc.Ch != chanControl && hc.Ch != chanDocker {
			logf("a client handed over is not one: %s, channel %q", c.LocalAddr(), hc.Ch)
			c.Close()
			continue
		}
		cs = append(cs, adoptedConn{uc, hc.Ch})
	}
	h.Conns = nil
	return cs
}

// closeRest closes what listener and conns did not take: sockets of a
// relay that served more than this one does, or all of it when run fails.
func (h *relayHandover) closeRest() {
	if h == nil {
		return
	}
	for _, fd := range h.Socks {
		if f := inheritedFile(fd, "socket"); f != nil {
			f.Close()
		}
	}
	for _, hc := range h.Conns {
		if f := inheritedFile(hc.FD, "client"); f != nil {
			f.Close()
		}
	}
	h.Socks, h.Conns = nil, nil
}
