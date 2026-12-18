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
// writes as soon as it has read the preamble. relayHangupGrace is how long
// a connection whose client hung up may take to end by itself before the
// gate is told (relayPipe); relayHangupWait how long the relay tries to
// tell it.
const (
	relayDialWait    = 10 * time.Second
	relayAckWait     = 2 * time.Second
	relayHangupGrace = 200 * time.Millisecond
	relayHangupWait  = 3 * time.Second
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
	gate, id, err := r.dial(ch)
	if err != nil {
		r.failed.printf("cannot reach the gate: %v", err)
		return
	}
	defer gate.Close()
	relayPipe(client, gate, func() { r.hangUp(id) })
}

// dial connects to the gate for channel ch, sending the preamble, and
// returns the connection and the ID the gate's ack gave it; it tries
// again, for up to r.wait, while the gate is not there (gate.tcp missing,
// the port closed: it may be restarting, on another port) or does not take
// the connection (no ack: the key of a gate since replaced, or a flood of
// connections pushed it out before its preamble was read).
func (r *relayServer) dial(ch byte) (gate *net.TCPConn, id connID, err error) {
	err = retry(r.wait, func() error {
		gate, id, err = r.dialOnce(ch, connID{})
		return err
	})
	return gate, id, err
}

// hangUp tells the gate that the client of its connection id hung up (see
// tcpGate.hangUp). It tries again, for up to relayHangupWait, as dial
// does: a gate gone meanwhile has ended the connection anyway.
func (r *relayServer) hangUp(id connID) {
	err := retry(relayHangupWait, func() error {
		c, _, err := r.dialOnce(chanHangup, id)
		if err == nil {
			c.Close()
		}
		return err
	})
	if err != nil {
		r.failed.printf("cannot tell the gate a client hung up: %v", err)
	}
}

// retry calls f until it succeeds, waiting longer each time, for up to
// wait; f's last error if it never does.
func retry(wait time.Duration, f func() error) error {
	give := time.Now().Add(wait)
	delay := 50 * time.Millisecond
	for {
		err := f()
		if err == nil || time.Now().Add(delay).After(give) {
			return err
		}
		time.Sleep(delay)
		delay = min(2*delay, time.Second)
	}
}

// dialOnce connects to the gate once and makes the handshake for channel
// ch (handshakeGate).
func (r *relayServer) dialOnce(ch byte, hungUp connID) (*net.TCPConn, connID, error) {
	port, key, err := readGateTCP(r.gateFile)
	if err != nil {
		return nil, connID{}, err
	}
	c, err := net.DialTimeout("tcp", net.JoinHostPort(r.host, strconv.Itoa(port)), 5*time.Second)
	if err != nil {
		return nil, connID{}, err
	}
	tc := c.(*net.TCPConn)
	id, err := handshakeGate(tc, key, ch, hungUp)
	if err != nil {
		tc.Close()
		return nil, connID{}, err
	}
	return tc, id, nil
}

// handshakeGate sends c the preamble for channel ch and reads the gate's
// ack, and in it the connection's ID. A connection is not the gate's to
// carry before it: a port that accepts it and then closes it (the gate, or
// a forwarder in front of it, as Docker Desktop's may be when nothing
// listens behind it) would hand the client an empty answer. For
// chanHangup it sends hungUp after the preamble, and the ack is all.
func handshakeGate(c net.Conn, key []byte, ch byte, hungUp connID) (connID, error) {
	var id connID
	c.SetDeadline(time.Now().Add(relayAckWait))
	msg := preamble(key, ch)
	if ch == chanHangup {
		msg = append(msg, hungUp[:]...)
	}
	if _, err := c.Write(msg); err != nil {
		return id, err
	}
	var ack [1]byte
	if _, err := io.ReadFull(c, ack[:]); err != nil {
		return id, fmt.Errorf("the gate did not take the connection: %w", err)
	}
	if ack[0] != preambleAck {
		return id, fmt.Errorf("the gate answered %q, not its ack %q: is it of another atl than this relay?", ack[0], preambleAck)
	}
	if ch != chanHangup {
		if _, err := io.ReadFull(c, id[:]); err != nil {
			return id, fmt.Errorf("the gate's ack: %w", err)
		}
	}
	return id, c.SetDeadline(time.Time{})
}

// relayPipe copies between client and gate until both ways have ended. A
// side that shuts its sending side has it shut on the other (CloseWrite):
// a docker client that has sent all its input still gets the output. A
// client that hangs up altogether (awaitHangup) has the gate's connection
// reset and hangUp called (the gate's hang-up message), which the gate
// tells from a shut sending side (its own awaitHangup on TCP), as it tells
// them apart on a unix socket: a forwarder in front of the gate may pass
// the reset on as a shut sending side, but not the message. Neither for a
// connection the gate ends by itself within relayHangupGrace, as it does
// any but a stream once the client is done.
func relayPipe(client *net.UnixConn, gate *net.TCPConn, hangUp func()) {
	done := make(chan struct{})
	up := make(chan struct{})
	go func() {
		defer close(up)
		if _, err := io.Copy(gate, client); err == nil {
			gate.CloseWrite()
			if !awaitHangup(client, done) {
				return
			}
		}
		grace := time.NewTimer(relayHangupGrace)
		defer grace.Stop()
		select {
		case <-done:
			return
		case <-grace.C:
		}
		gate.SetLinger(0)
		gate.Close()
		hangUp()
	}()
	io.Copy(client, gate)
	client.CloseWrite()
	close(done)
	<-up
}
