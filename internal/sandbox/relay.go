package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

// relayDialWait is how long the relay tries to reach the gate for one
// connection: a gate being replaced (atl upgraded) is back within it.
// relayAckWait is how long one try waits for the gate's ack, which it
// writes as soon as it has read the preamble.
const (
	relayDialWait = 10 * time.Second
	relayAckWait  = 2 * time.Second
)

// RelayMain is `atl relay`, the main command of a container of the tcp
// transport (Spec.Relay): it serves, in RelayDir, the gate's control socket
// and, but in the assistant's container, its Docker socket, and carries
// each connection to the gate's TCP port (see Transport). It runs until
// SIGTERM or SIGINT (docker stop), and keeps running when it cannot serve:
// the container is the task's sandbox whatever becomes of the relay, and
// stops with it; its log (docker logs) says why.
func RelayMain(args []string, stderr io.Writer) int {
	logger := log.New(stderr, "atl relay: ", log.LstdFlags)
	if len(args) > 0 {
		logger.Printf("takes no arguments")
		return 2
	}
	if !Inside() {
		logger.Printf("runs in a task container only, as its main command")
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	r := &relayServer{gateFile: inGateTCP, host: os.Getenv(GateHostVar), dir: RelayDir, docker: !InAssistant(),
		wait: relayDialWait, failed: rateLog{logf: logger.Printf, every: 10 * time.Second}}
	if err := r.run(ctx); err != nil {
		logger.Printf("%v: atl and Docker in this container cannot reach the gate", err)
		<-ctx.Done()
	}
	return 0
}

// relayServer is the relay of one container.
type relayServer struct {
	gateFile string        // the gate's gate.tcp (inGateTCP), read for each connection
	host     string        // what to dial for the gate ($ATL_GATE_HOST)
	dir      string        // where its sockets go (RelayDir)
	docker   bool          // serve the Docker socket too
	wait     time.Duration // relayDialWait
	failed   rateLog       // connections it could not carry
}

// run serves until ctx ends; an error if it cannot serve at all.
func (r *relayServer) run(ctx context.Context) error {
	if r.host == "" {
		return fmt.Errorf("$%s is not set", GateHostVar)
	}
	socks := map[string]byte{filepath.Base(RelayControlSocket): chanControl}
	if r.docker {
		socks[filepath.Base(RelaySocket)] = chanDocker
	}
	var ls []*net.UnixListener
	defer func() {
		for _, l := range ls {
			l.Close()
		}
	}()
	for name, ch := range socks {
		path := filepath.Join(r.dir, name)
		if c, err := net.DialTimeout("unix", path, time.Second); err == nil {
			c.Close()
			return fmt.Errorf("another relay serves %s", path)
		}
		os.Remove(path) // a dead relay's: the volume outlives a container's stop
		l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
		if err != nil {
			return err
		}
		ls = append(ls, l)
		// Anyone in the container, and in a nested one it is mounted
		// into, as the gate's own sockets: the dir decides.
		if err := os.Chmod(path, 0o666); err != nil {
			return err
		}
		go r.serve(l, ch)
	}
	<-ctx.Done()
	return nil
}

// serve accepts connections on l, for channel ch, until l is closed.
func (r *relayServer) serve(l *net.UnixListener, ch byte) {
	var delay time.Duration
	for {
		c, err := l.AcceptUnix()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			delay = min(max(2*delay, 5*time.Millisecond), time.Second)
			r.failed.printf("accept on %s (retrying in %s): %v", l.Addr(), delay, err)
			time.Sleep(delay)
			continue
		}
		delay = 0
		go r.carry(c, ch)
	}
}

// carry takes client's connection to the gate.
func (r *relayServer) carry(client *net.UnixConn, ch byte) {
	defer client.Close()
	gate, err := r.dial(ch)
	if err != nil {
		r.failed.printf("cannot reach the gate: %v", err)
		return
	}
	defer gate.Close()
	relayPipe(client, gate)
}

// dial connects to the gate for channel ch, sending the preamble; it tries
// again, for up to r.wait, while the gate is not there (gate.tcp missing,
// the port closed: it may be restarting, on another port) or does not take
// the connection (no ack: the key of a gate since replaced, or a flood of
// connections pushed it out before its preamble was read).
func (r *relayServer) dial(ch byte) (*net.TCPConn, error) {
	give := time.Now().Add(r.wait)
	delay := 50 * time.Millisecond
	for {
		c, err := r.dialOnce(ch)
		if err == nil {
			return c, nil
		}
		if time.Now().Add(delay).After(give) {
			return nil, err
		}
		time.Sleep(delay)
		delay = min(2*delay, time.Second)
	}
}

func (r *relayServer) dialOnce(ch byte) (*net.TCPConn, error) {
	port, key, err := readGateTCP(r.gateFile)
	if err != nil {
		return nil, err
	}
	c, err := net.DialTimeout("tcp", net.JoinHostPort(r.host, strconv.Itoa(port)), 5*time.Second)
	if err != nil {
		return nil, err
	}
	tc := c.(*net.TCPConn)
	if err := handshakeGate(tc, key, ch); err != nil {
		tc.Close()
		return nil, err
	}
	return tc, nil
}

// handshakeGate sends c the preamble for channel ch and reads the gate's
// ack. A connection is not the gate's to carry before it: a port that
// accepts it and then closes it (the gate, or a forwarder in front of it,
// as Docker Desktop's may be when nothing listens behind it) would hand
// the client an empty answer.
func handshakeGate(c net.Conn, key []byte, ch byte) error {
	c.SetDeadline(time.Now().Add(relayAckWait))
	if _, err := c.Write(preamble(key, ch)); err != nil {
		return err
	}
	var ack [1]byte
	if _, err := io.ReadFull(c, ack[:]); err != nil {
		return fmt.Errorf("the gate did not take the connection: %w", err)
	}
	if ack[0] != preambleAck {
		return fmt.Errorf("the gate answered %q, not its ack %q: is it of another atl than this relay?", ack[0], preambleAck)
	}
	return c.SetDeadline(time.Time{})
}

// relayPipe copies between client and gate until both ways have ended. A
// side that shuts its sending side has it shut on the other (CloseWrite):
// a docker client that has sent all its input still gets the output. A
// client that hangs up altogether (awaitHangup) has the gate's connection
// reset, which the gate tells from a shut sending side (its own
// awaitHangup on TCP), as it tells them apart on a unix socket.
func relayPipe(client *net.UnixConn, gate *net.TCPConn) {
	done := make(chan struct{})
	up := make(chan struct{})
	go func() {
		defer close(up)
		if _, err := io.Copy(gate, client); err != nil {
			hangUp(gate)
			return
		}
		gate.CloseWrite()
		if awaitHangup(client, done) {
			hangUp(gate)
		}
	}()
	io.Copy(client, gate)
	client.CloseWrite()
	close(done)
	<-up
}

// hangUp closes c with a reset, not a FIN: the peer learns the other end
// is gone, not only done sending.
func hangUp(c *net.TCPConn) {
	c.SetLinger(0)
	c.Close()
}
