// Package intercept decides, per TCP connection, whether to bump its TLS or pass
// its bytes through to where it was going.
package intercept

import (
	"context"
	"crypto/tls"
	"log/slog"
	"net"
	"slices"
	"time"

	"github.com/kanurag94/go-reverse-proxy/internal/bump"
)

// Listener reads each connection's ClientHello and bumps the ones for configured
// names that offer HTTP. Accept returns those as TLS server connections
// presenting a minted leaf. The rest pass through to where they were going.
// Connections come from a socket (NewListener) or from a front end calling
// Handle (New). With a nil CA nothing
// is bumped, so every connection passes through. A client that sends nothing
// within helloTimeout is passed through too, for a protocol where the server
// speaks first, provided its destination is known.
type Listener struct {
	ln        net.Listener // nil when connections arrive only through Handle
	bumps     func(name string) bool
	tlsConfig *tls.Config // nil when nothing is bumped
	bumped    chan net.Conn
	ctx       context.Context
	cancel    context.CancelFunc
	dial      dialFunc
	timeout   time.Duration // how long a client may take to send its ClientHello
}

// New returns a Listener with no socket of its own. A front end feeds it
// connections through Handle. It bumps the names bumps reports with leaves
// signed by ca.
func New(ca *bump.CA, bumps func(name string) bool) *Listener {
	return newListener(nil, ca, bumps, defaultDial)
}

// NewListener returns a Listener that accepts ln's connections and handles each
// one, bumping the names bumps reports with leaves signed by ca.
func NewListener(ln net.Listener, ca *bump.CA, bumps func(name string) bool) *Listener {
	return newListener(ln, ca, bumps, defaultDial)
}

// dialFunc opens a passthrough connection to its destination.
type dialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// defaultDial dials a passthrough destination over TCP.
var defaultDial = (&net.Dialer{Timeout: 5 * time.Second}).DialContext

// newListener returns a Listener that passes connections through with dial, and
// starts accepting from ln unless it is nil.
func newListener(ln net.Listener, ca *bump.CA, bumps func(name string) bool, dial dialFunc) *Listener {
	ctx, cancel := context.WithCancel(context.Background())
	l := &Listener{ln: ln, bumps: bumps, bumped: make(chan net.Conn), ctx: ctx, cancel: cancel, dial: dial, timeout: helloTimeout}
	if ca != nil {
		l.tlsConfig = ca.TLSConfig(bumps)
	}
	if ln != nil {
		go l.acceptLoop()
	}
	return l
}

// acceptLoop handles each connection ln accepts until ln fails or is closed,
// then stops Accept.
func (l *Listener) acceptLoop() {
	for {
		c, err := l.ln.Accept()
		if err != nil {
			l.cancel()
			return
		}
		go l.Handle(c, "")
	}
}

// Handle intercepts conn, which a front end (CONNECT or a transparent redirect)
// knows was headed for dst. A bumped conn comes out of Accept, and any other
// passes through to dst. An empty dst lets Handle work out the destination
// itself. It returns once conn is closed. Logs and requests name
// conn.RemoteAddr() as the client, so a front end that knows the original source
// wraps conn to report it.
func (l *Listener) Handle(conn net.Conn, dst string) {
	clientHello, replay, err := peekClientHello(conn, l.timeout)
	if err != nil {
		conn.Close()
		return
	}
	if !l.shouldBump(clientHello) {
		l.passThrough(replay, l.destination(conn, dst, clientHello.sni), clientHello.sni)
		return
	}
	l.bump(replay, clientHello.sni)
}

// shouldBump reports whether to bump a client that sent clientHello. It does
// when l has a CA, the SNI is a configured name, and the client offers HTTP (no
// ALPN at all means HTTP/1.1).
func (l *Listener) shouldBump(clientHello clientHello) bool {
	offersHTTP := len(clientHello.alpn) == 0 ||
		slices.ContainsFunc(clientHello.alpn, func(p string) bool { return slices.Contains(bump.NextProtos, p) })
	return l.tlsConfig != nil && clientHello.sni != "" && offersHTTP && l.bumps(clientHello.sni)
}

// bump hands conn to Accept as a TLS server connection and returns once it is
// closed. If the Listener closes first, it closes conn.
func (l *Listener) bump(conn *replayConn, sni string) {
	slog.Info("connection", "mode", "bump", "client", conn.RemoteAddr().String(), "sni", sni)
	select {
	case l.bumped <- tls.Server(conn, l.tlsConfig):
		<-conn.done
	case <-l.ctx.Done():
		conn.Close()
	}
}

// redirected is a connection that knows where its client was going, such as one
// whose PROXY protocol header said so.
type redirected interface{ Destination() string }

// destination returns where to pass c through to, the first of:
//   - dst, named by a front end;
//   - where c says its client was going;
//   - the SNI on this listener's port, since the client resolved that name to us.
//
// It returns "" when there is none.
func (l *Listener) destination(c net.Conn, dst, sni string) string {
	if dst != "" {
		return dst
	}
	if r, ok := c.(redirected); ok && r.Destination() != "" {
		return r.Destination()
	}
	if sni == "" {
		return ""
	}
	_, port, _ := net.SplitHostPort(l.Addr().String())
	return net.JoinHostPort(sni, port)
}

// Accept returns the next bumped connection, before its TLS handshake. Once the
// Listener is closed it returns net.ErrClosed.
func (l *Listener) Accept() (net.Conn, error) {
	select {
	case c := <-l.bumped:
		return c, nil
	case <-l.ctx.Done():
		return nil, net.ErrClosed
	}
}

// Close stops Accept and closes the socket, if any.
func (l *Listener) Close() error {
	l.cancel()
	if l.ln == nil {
		return nil
	}
	return l.ln.Close()
}

// Addr returns the socket's address, or an empty TCP address when there is no
// socket.
func (l *Listener) Addr() net.Addr {
	if l.ln == nil {
		return &net.TCPAddr{}
	}
	return l.ln.Addr()
}
