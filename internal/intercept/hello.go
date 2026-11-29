package intercept

import (
	"bytes"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/kanurag94/go-reverse-proxy/internal/bump"
)

// clientHello is what the bump decision needs from a ClientHello.
type clientHello struct {
	sni  string   // lowercase, without a trailing dot
	alpn []string // in the client's order
}

var errProbed = errors.New("intercept: ClientHello read") // returned by GetConfigForClient to stop the probe handshake

// helloTimeout is how long a client may take to send its ClientHello. A client
// that sends nothing at all in that time is taken for a protocol where the server
// speaks first, such as SMTP, SSH or MySQL, because a TLS client always speaks
// first.
const helloTimeout = 10 * time.Second

// peekClientHello reads conn's ClientHello without answering it. crypto/tls
// parses the ClientHello on a view of conn that keeps what it reads and refuses
// writes, and the handshake stops there, so the client sees nothing. The
// returned conn replays the kept bytes first, so whatever handles the connection
// next, our own handshake or a passthrough, sees it from its first byte. Data
// that is not TLS, and a client that sends nothing within timeout, give an empty
// clientHello. It returns an error if the read fails or a ClientHello is begun
// but not complete within timeout.
func peekClientHello(conn net.Conn, timeout time.Duration) (clientHello, *replayConn, error) {
	conn.SetReadDeadline(time.Now().Add(timeout))
	first := make([]byte, 1)
	if _, err := io.ReadFull(conn, first); err != nil {
		conn.SetReadDeadline(time.Time{})
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return clientHello{}, newReplayConn(conn, nil), nil // the server speaks first
		}
		return clientHello{}, nil, err
	}

	var hello clientHello
	var isTLS bool
	rec := &recorder{Conn: conn, src: io.MultiReader(bytes.NewReader(first), conn)}
	conn.SetReadDeadline(time.Now().Add(timeout))
	err := tls.Server(rec, &tls.Config{GetConfigForClient: func(ch *tls.ClientHelloInfo) (*tls.Config, error) {
		hello = clientHello{sni: bump.ServerName(ch.ServerName), alpn: slices.Clone(ch.SupportedProtos)}
		isTLS = true
		return nil, errProbed
	}}).Handshake()
	conn.SetReadDeadline(time.Time{})
	var notTLS tls.RecordHeaderError
	if !isTLS && !errors.As(err, &notTLS) {
		return clientHello{}, nil, err // a ClientHello not complete within timeout, or the client left
	}
	return hello, newReplayConn(conn, rec.buf.Bytes()), nil
}

// recorder is the view of a Conn that the probe handshake uses. It reads from
// src, which is the Conn with the bytes already read in front, and keeps a copy
// of what it returns. It refuses writes, so the probe handshake can neither
// answer the client nor send it an alert.
type recorder struct {
	net.Conn
	src io.Reader
	buf bytes.Buffer
}

// Read reads from src and keeps a copy of what it returns.
func (r *recorder) Read(p []byte) (int, error) {
	n, err := r.src.Read(p)
	r.buf.Write(p[:n])
	return n, err
}

// Write refuses every write with an error.
func (r *recorder) Write([]byte) (int, error) {
	return 0, errors.New("intercept: the probe writes nothing")
}

// replayConn reads the bytes the probe kept, then the rest of its Conn.
type replayConn struct {
	net.Conn
	r    io.Reader
	done chan struct{} // closed on Close, so a bumped connection's Handle can return
	once sync.Once
}

// newReplayConn returns a replayConn that reads kept, then the rest of conn.
func newReplayConn(conn net.Conn, kept []byte) *replayConn {
	return &replayConn{Conn: conn, r: io.MultiReader(bytes.NewReader(kept), conn), done: make(chan struct{})}
}

// Read reads the kept bytes, then from the Conn.
func (c *replayConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// Close closes done and the Conn, returning the Conn's error.
func (c *replayConn) Close() error {
	c.once.Do(func() { close(c.done) })
	return c.Conn.Close()
}
