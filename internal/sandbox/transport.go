package sandbox

import (
	"container/list"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/andreujuanc/atelier/internal/atomicfile"
)

// A task container reaches its gate in one of two ways (its transport):
//
//   - unix: through the gate's unix sockets in the run dir, which the
//     container has at RunMount. Where Docker runs containers on the host's
//     own kernel (Linux).
//   - tcp: where Docker runs them in a Linux VM (Docker Desktop, OrbStack,
//     Colima on macOS), a unix socket of the host, bind-mounted into a
//     container, is a file there that nothing can connect to. The gate then
//     also listens on a TCP port of the host, takes only connections that
//     open with its secret (a preamble, see readPreamble), and writes port
//     and secret to <runDir>/gate.tcp, which the container reads at
//     RunMount. In the container, `atl relay` (RelayMain, its main
//     command) serves unix sockets of its own in RelayDir and carries each
//     connection to the gate over TCP. The host's unix sockets stay: atl
//     on the host tells and stops a gate by them (Alive, Stop).
//
// $ATL_GATE_TRANSPORT picks one: tcp on macOS, unix elsewhere by default.

// Variables of the gate's transport.
const (
	TransportVar = "ATL_GATE_TRANSPORT" // unix or tcp
	ListenVar    = "ATL_GATE_LISTEN"    // tcp: the address the gate listens on
	GateHostVar  = "ATL_GATE_HOST"      // tcp: the host name or address containers dial
)

// Defaults of the tcp transport: the gate on the host's loopback, which
// Docker Desktop and OrbStack forward host.docker.internal to (Colima
// host.lima.internal: see vmGateHost).
const (
	DefaultListen   = "127.0.0.1:0"
	DefaultGateHost = "host.docker.internal"
)

// Where a container of the tcp transport has its relay's sockets: its own
// directory, not the run dir, which is the host's and read-only.
const (
	RelayDir           = "/run/atl-relay"
	RelaySocket        = RelayDir + "/docker.sock"
	RelayControlSocket = RelayDir + "/atl.sock"
	// inGateTCP is the gate's gate.tcp as a container sees it.
	inGateTCP = RunMount + "/gate.tcp"
)

// Transport is how the containers of a workspace reach their gates. The
// zero value is the unix transport.
type Transport struct {
	TCP    bool
	Listen string // tcp: the gate's address on the host (IP, port 0: any free one)
	Host   string // tcp: what containers dial for it (name or IP)
	// HostVM is the VM Host is the default for, "Colima" say, when it is
	// not $ATL_GATE_HOST's or DefaultGateHost (see TransportFromEnv).
	HostVM string
}

// TransportFromEnv reads $ATL_GATE_TRANSPORT, and for tcp $ATL_GATE_LISTEN
// and $ATL_GATE_HOST. Unset or empty picks the default: tcp on a host that
// is not Linux, where Docker runs containers in a VM (as Companion), unix
// on Linux; for the host, LimaGateHost when the daemon's socket
// (UpstreamSocket) is Colima's or Lima's (vmGateHost), else
// DefaultGateHost. Any other value is an error, as is a listen address
// that is not an IP address and port 0 or a host that is not a host name
// or IP address.
func TransportFromEnv() (Transport, error) {
	tcp := runtime.GOOS != "linux"
	switch v := strings.ToLower(strings.TrimSpace(os.Getenv(TransportVar))); v {
	case "":
	case "unix":
		tcp = false
	case "tcp":
		tcp = true
	default:
		return Transport{}, fmt.Errorf("$%s=%q: want unix or tcp", TransportVar, v)
	}
	if !tcp {
		return Transport{}, nil
	}
	t := Transport{TCP: true, Listen: strings.TrimSpace(os.Getenv(ListenVar)), Host: strings.TrimSpace(os.Getenv(GateHostVar))}
	if t.Listen == "" {
		t.Listen = DefaultListen
	}
	if t.Host == "" {
		if t.Host, t.HostVM = vmGateHost(UpstreamSocket()); t.Host == "" {
			t.Host = DefaultGateHost
		}
	}
	ap, err := netip.ParseAddrPort(t.Listen)
	if err != nil {
		return Transport{}, fmt.Errorf("$%s=%q: want an IP address and port 0, such as %s", ListenVar, t.Listen, DefaultListen)
	}
	// Every gate (one per task) listens on it, each on a port of its own.
	if ap.Port() != 0 {
		return Transport{}, fmt.Errorf("$%s=%q: want port 0: each task's gate listens on a free port of its own (%s)", ListenVar, t.Listen, netip.AddrPortFrom(ap.Addr(), 0))
	}
	if !validGateHost(t.Host) {
		return Transport{}, fmt.Errorf("$%s=%q: want a host name or IP address, such as %s", GateHostVar, t.Host, DefaultGateHost)
	}
	return t, nil
}

// validGateHost reports whether h is an IP address or a DNS name.
func validGateHost(h string) bool {
	if _, err := netip.ParseAddr(h); err == nil {
		return true
	}
	if len(h) > 253 || strings.HasPrefix(h, "-") || strings.HasPrefix(h, ".") || strings.Contains(h, "..") {
		return false
	}
	for _, r := range h {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '.' || r == '_') {
			return false
		}
	}
	return h != ""
}

// String names t for the user: "unix" or "tcp (gate on <listen>,
// containers dial <host>)".
func (t Transport) String() string {
	if !t.TCP {
		return "unix"
	}
	return "tcp (gate on " + t.Listen + ", containers dial " + t.Host + ")"
}

// ident is what t adds to a gate's Ident: nothing for unix (an upgrade
// replaces no gate), the listen address for tcp, so that a gate is
// replaced when either changes.
func (t Transport) ident() string {
	if !t.TCP {
		return ""
	}
	return ", tcp on " + t.Listen
}

// RelayVolume is the named volume a task container of the tcp transport
// has at RelayDir (sandbox id): a tmpfs (see ensureRelayVolume), which
// nested containers mount the relay's Docker socket from
// (Gate.RelayVolume). Its name is in the pattern of ContainerName, never
// in a task's namespace, so no task can create it. Its labels make it the
// task's as well: it holds nothing but the relay's sockets, which are the
// task's to use (and, in its container, to replace) anyway.
func RelayVolume(id string) string { return ContainerName(id) + "-relay" }

// Configure sets spec up for t: the container's environment points atl
// (and Docker clients, if docker) at the gate's sockets, and with tcp the
// container gets the relay (Spec.Relay): a volume at RelayDir (RelayVolume)
// when docker, so that nested containers can mount its Docker socket,
// else a tmpfs of its own. Unix leaves the spec as it always was:
// $DOCKER_HOST, if docker, at InSocket; atl finds the control socket at
// InControlSocket by itself.
func (t Transport) Configure(spec *Spec, docker bool) {
	if spec.Env == nil {
		spec.Env = map[string]string{}
	}
	if !t.TCP {
		if docker {
			spec.Env["DOCKER_HOST"] = "unix://" + InSocket
		}
		return
	}
	r := &Relay{
		// On Linux the name is not there by itself (Docker Desktop and
		// OrbStack have it): the host as the container's default
		// gateway, where a gate on that bridge's address answers.
		HostGateway: runtime.GOOS == "linux" && t.Host == DefaultGateHost,
	}
	if docker {
		r.Volume = RelayVolume(spec.ID)
		spec.Env["DOCKER_HOST"] = "unix://" + RelaySocket
	}
	spec.Relay = r
	spec.Env["ATL_CONTROL_SOCK"] = RelayControlSocket
	spec.Env[GateHostVar] = t.Host
}

// The preamble a connection to a gate's TCP port opens with: the magic (its
// version last), the gate's key in hex, the channel, a newline. Fixed
// length, so the gate reads exactly it and nothing of what follows. The
// gate answers one it takes with preambleAck and the connection's ID,
// before anything else; one it does not, it closes unanswered.
//
// GateProtocol, the version in the magic, is that of all of it: preamble,
// ack and channels. The relay of a container and its gate may be of
// different builds of atl: after an update the task's next session start
// replaces the gate, and the container (whose relay is the atl it was
// made with) only while no session runs in it. A change to the protocol
// is a new version, which is part of a container's spec (Spec.runArgs):
// its container is replaced for one with a relay of the new version.
// Until then the gate must serve the relay of the version before as well:
// with a change, readPreamble takes both and the gate answers each as its
// relay expects. Any other version it refuses, naming it in its log. 3 is
// the first released (1, with no ack, and 2, with no ID in it, never were).
const (
	GateProtocol  = "3" // 2: the ack; 3: the connection's ID in it, chanHangup
	preambleMagic = "ATLGATE" + GateProtocol + " "
	keySize       = 32
	preambleSize  = len(preambleMagic) + 2*keySize + 3
	preambleAck   = '+'
)

// The channels of a gate's TCP port: its Docker API and its control
// socket, each what its unix socket serves; and the hang-up message: its
// preamble is followed by the ID of a connection whose client hung up
// (tcpGate.hangUp), and the gate answers it with preambleAck alone.
const (
	chanDocker  = 'd'
	chanControl = 'c'
	chanHangup  = 'h'
)

// connID is the ID a gate's ack gives a connection to its TCP port, which
// a hang-up message names it by. Random: no relay can name a connection
// it was not given, even one to its own gate.
type connID [16]byte

// preamble is what a connection for channel ch to the gate with key opens with.
func preamble(key []byte, ch byte) []byte {
	b := make([]byte, 0, preambleSize)
	b = append(b, preambleMagic...)
	b = hex.AppendEncode(b, key)
	return append(b, ' ', ch, '\n')
}

// errPreamble is a connection that did not open with the gate's preamble.
var errPreamble = errors.New("bad preamble")

// readPreamble reads the preamble from r, and returns its channel if it
// carries key; the key is compared in constant time. The preamble of
// another version is an error that says so.
func readPreamble(r io.Reader, key []byte) (byte, error) {
	var b [preambleSize]byte
	got, err := io.ReadFull(r, b[:])
	if v := len(preambleMagic) - 2; got > v && string(b[:v]) == preambleMagic[:v] && b[v] != preambleMagic[v] {
		return 0, fmt.Errorf("preamble of version %q, not %q: the relay of a container made by another atl than the gate's, "+
			"replaced at the task's next session start while no session runs in it, or now by `atl restart` of the task",
			b[v], preambleMagic[v])
	}
	if err != nil {
		return 0, err
	}
	want := preamble(key, 0)
	k := len(want) - 3
	ch := b[k+1]
	if subtle.ConstantTimeCompare(b[:k], want[:k]) != 1 || b[k] != ' ' || b[k+2] != '\n' ||
		ch != chanDocker && ch != chanControl && ch != chanHangup {
		return 0, errPreamble
	}
	return ch, nil
}

// gateTCP is <runDir>/gate.tcp: where and with which key the gate's TCP
// port answers. Rewritten by each gate that starts.
type gateTCP struct {
	V    int    `json:"v"`
	Port int    `json:"port"`
	Key  string `json:"key"`
}

func tcpPath(runDir string) string { return filepath.Join(runDir, "gate.tcp") }

// writeGateTCP writes gate.tcp to runDir: the owner's only (the key opens
// the gate), whole or not at all, as a relay may read it at any moment.
func writeGateTCP(runDir string, port int, key []byte) error {
	b, err := json.Marshal(gateTCP{V: 1, Port: port, Key: hex.EncodeToString(key)})
	if err != nil {
		return err
	}
	return atomicfile.Write(tcpPath(runDir), append(b, '\n'), 0o600)
}

// readGateTCP reads a gate.tcp file: the port and key.
func readGateTCP(path string) (int, []byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, nil, err
	}
	var f gateTCP
	if err := json.Unmarshal(b, &f); err != nil || f.V != 1 {
		return 0, nil, fmt.Errorf("%s: unreadable", path)
	}
	key, err := hex.DecodeString(f.Key)
	if err != nil || len(key) != keySize || f.Port <= 0 || f.Port > 65535 {
		return 0, nil, fmt.Errorf("%s: unreadable", path)
	}
	return f.Port, key, nil
}

// handshakeTimeout bounds reading a connection's preamble and writing the
// ack: a relay sends the preamble at once, in the connection's first
// segment. maxHandshakes bounds the connections whose preamble is awaited
// at once: what anyone who can reach the port can make the gate hold. One
// more closes the oldest of them (handshakes.add), not itself: refusing
// the newest let one who connects again as fast as the gate drops them
// keep every relay out, whereas a relay's preamble, at once after its
// connect, is read before that many newer connections push it out. A
// relay retries a connection closed so (relayServer.dial).
const (
	handshakeTimeout = time.Second
	maxHandshakes    = 256
)

// handshakes are the connections whose preamble a gate awaits, oldest
// first, at most maxHandshakes.
type handshakes struct {
	mu    sync.Mutex
	conns list.List // of net.Conn; an element's Value is nil once removed
}

// add takes c in and returns its element, for done. With maxHandshakes
// in already, it removes the oldest and returns its connection too, for
// the caller to close.
func (h *handshakes) add(c net.Conn) (e *list.Element, evicted net.Conn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.conns.Len() >= maxHandshakes {
		old := h.conns.Front()
		evicted = h.conns.Remove(old).(net.Conn)
		old.Value = nil
	}
	return h.conns.PushBack(c), evicted
}

// done removes e; false if add removed it first (its connection is
// closed, or about to be).
func (h *handshakes) done(e *list.Element) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e.Value == nil {
		return false
	}
	h.conns.Remove(e)
	e.Value = nil
	return true
}

// tcpGate is a gate's TCP port: it hands each connection that opens with
// the gate's preamble, without it, to the listener of its channel, which
// the gate serves as it serves its unix socket.
type tcpGate struct {
	l       *net.TCPListener
	key     []byte
	docker  *chanListener
	control *chanListener
	pending handshakes
	refused rateLog

	mu   sync.Mutex
	live map[connID]*gateConn // the connections handed on, until closed
}

// listenTCP listens on addr (Transport.Listen) with a new key and writes
// gate.tcp to runDir.
func listenTCP(addr, runDir string, logf func(string, ...any)) (*tcpGate, error) {
	key := make([]byte, keySize)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("gate TCP port on %s ($%s): %w", addr, ListenVar, err)
	}
	t := &tcpGate{l: l.(*net.TCPListener), key: key, docker: newChanListener(l.Addr()), control: newChanListener(l.Addr()),
		refused: rateLog{logf: logf, every: time.Minute}, live: map[connID]*gateConn{}}
	if err := writeGateTCP(runDir, l.Addr().(*net.TCPAddr).Port, key); err != nil {
		l.Close()
		return nil, err
	}
	return t, nil
}

// serve accepts connections until the port is closed.
func (t *tcpGate) serve() {
	var delay time.Duration
	for {
		conn, err := t.l.AcceptTCP()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			// Out of file descriptors, say: waited out, as net/http does.
			delay = min(max(2*delay, 5*time.Millisecond), time.Second)
			t.refused.printf("fail  accept on the gate's TCP port (retrying in %s): %v", delay, err)
			time.Sleep(delay)
			continue
		}
		delay = 0
		e, old := t.pending.add(conn)
		if old != nil {
			old.Close()
			t.refused.printf("drop  connection to the gate's TCP port from %s: the oldest of %d handshakes under way, for a new one", old.RemoteAddr(), maxHandshakes)
			// Under a flood, before the next accept drops another: the
			// handshakes under way run and read what has come (a relay's
			// preamble), rather than wait while this loop, never blocked
			// with a backlog, drops them one by one.
			runtime.Gosched()
		}
		go func() {
			l, c := t.handshake(conn, e)
			if l == nil || !l.deliver(c) {
				c.Close()
			}
		}()
	}
}

// handshake reads conn's preamble and acks it. It returns the listener of
// its channel and conn as it is handed on (a gateConn, its ID in the ack),
// or no listener and conn to close: it did not carry the key in time, was
// dropped for a newer connection meanwhile, or was a hang-up message,
// which handshake carries out. e is conn's in t.pending.
func (t *tcpGate) handshake(conn *net.TCPConn, e *list.Element) (*chanListener, net.Conn) {
	conn.SetDeadline(time.Now().Add(handshakeTimeout))
	ch, err := readPreamble(conn, t.key)
	var id connID
	if err == nil && ch == chanHangup {
		_, err = io.ReadFull(conn, id[:])
	}
	// Out of pending before the ack: the relay hands a connection it has
	// the ack of to its client, so serve must not close it after.
	if !t.pending.done(e) {
		return nil, conn
	}
	if err != nil {
		t.refused.printf("deny  connection to the gate's TCP port from %s: no valid preamble (%v)", conn.RemoteAddr(), err)
		return nil, conn
	}
	if ch == chanHangup {
		t.hangUp(id)
		conn.Write([]byte{preambleAck})
		return nil, conn
	}
	// In live before the ack: the relay may name it as soon as it has it.
	c := t.register(conn)
	if _, err := c.Write(append([]byte{preambleAck}, c.id[:]...)); err != nil {
		return nil, c
	}
	c.SetDeadline(time.Time{})
	if ch == chanControl {
		return t.control, c
	}
	return t.docker, c
}

// register gives conn a new ID, under which it is in t.live until closed.
func (t *tcpGate) register(conn *net.TCPConn) *gateConn {
	c := &gateConn{TCPConn: conn, gate: t, hup: make(chan struct{})}
	rand.Read(c.id[:])
	t.mu.Lock()
	defer t.mu.Unlock()
	t.live[c.id] = c
	return c
}

// hangUp takes the client of the connection id as gone: a hang-up message.
// A relay sends one when its client hangs up (relayPipe) as it resets its
// connection, because a reset may never get here as one: a port forwarder
// between container and gate (Docker Desktop's, Colima's: user-mode
// networking) ends the container's connection itself and passes on at
// most the end of input, which a client that only stopped sending makes
// too. An ID no connection has (it ended meanwhile) is no error.
func (t *tcpGate) hangUp(id connID) {
	t.mu.Lock()
	c := t.live[id]
	t.mu.Unlock()
	if c != nil {
		c.hangUp()
	}
}

// gateConn is a connection the gate's TCP port handed on, in its gate's
// live under its ID until closed.
type gateConn struct {
	*net.TCPConn
	id      connID
	gate    *tcpGate
	hup     chan struct{} // closed by a hang-up message
	hupOnce sync.Once
	closed  sync.Once
}

// hungUp is closed once the relay has said the client hung up; awaitHangup
// watches it.
func (c *gateConn) hungUp() <-chan struct{} { return c.hup }

// hangUp closes c, its client gone: what is reading it (a Docker request,
// a stream's input) ends, as with a reset; a stream's output waiting for
// a quiet container ends by hup.
func (c *gateConn) hangUp() {
	c.hupOnce.Do(func() { close(c.hup) })
	c.Close()
}

func (c *gateConn) Close() error {
	c.closed.Do(func() {
		c.gate.mu.Lock()
		delete(c.gate.live, c.id)
		c.gate.mu.Unlock()
	})
	return c.TCPConn.Close()
}

// close stops the port: no new connection, and none handed on any more.
func (t *tcpGate) close() {
	t.l.Close()
	t.docker.Close()
	t.control.Close()
}

// chanListener is a net.Listener of the connections handed to it.
type chanListener struct {
	addr  net.Addr
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func newChanListener(addr net.Addr) *chanListener {
	return &chanListener{addr: addr, conns: make(chan net.Conn), done: make(chan struct{})}
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *chanListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *chanListener) Addr() net.Addr { return l.addr }

// deliver hands c to whoever accepts next; false once l is closed.
func (l *chanListener) deliver(c net.Conn) bool {
	select {
	case l.conns <- c:
		return true
	case <-l.done:
		return false
	}
}

// rateLog writes at most one line per every; the lines held back are
// counted in the next one written. Anyone who can reach a TCP port can
// make lines.
type rateLog struct {
	logf  func(string, ...any)
	every time.Duration

	mu   sync.Mutex
	last time.Time
	held int
}

func (r *rateLog) printf(format string, args ...any) {
	if r.logf == nil {
		return
	}
	r.mu.Lock()
	now := time.Now()
	if !r.last.IsZero() && now.Sub(r.last) < r.every {
		r.held++
		r.mu.Unlock()
		return
	}
	held := r.held
	r.last, r.held = now, 0
	r.mu.Unlock()
	if held > 0 {
		format += " (and " + strconv.Itoa(held) + " more since the last line)"
	}
	r.logf(format, args...)
}
