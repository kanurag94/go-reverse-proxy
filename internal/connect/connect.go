// Package connect turns a listener into a proxy for HTTPS_PROXY clients. Each
// CONNECT tunnel goes to an intercepting listener, which bumps it when its host
// is configured and passes it through otherwise.
package connect

import (
	"bufio"
	"net"
	"net/http"
	"sync"

	"github.com/kanurag94/go-reverse-proxy/internal/intercept"
)

// Handler hands CONNECT tunnels to tunnels and serves every other request, plain
// or from a bumped tunnel, with next. It removes any Proxy-Authorization the
// client sent, and gives a request from a bumped tunnel its tunnel's
// Proxy-Authorization instead.
func Handler(next http.Handler, tunnels *intercept.Listener) http.Handler {
	var tunnelAuth sync.Map // client address -> its tunnel's Proxy-Authorization
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			handleConnect(w, r, tunnels, &tunnelAuth)
			return
		}
		r.Header.Del("Proxy-Authorization")
		if auth, ok := tunnelAuth.Load(r.RemoteAddr); ok {
			r.Header.Set("Proxy-Authorization", auth.(string))
		}
		next.ServeHTTP(w, r)
	})
}

// handleConnect answers a CONNECT request and hands the connection to tunnels,
// keeping the tunnel's Proxy-Authorization, if any, until the connection closes.
// It answers 505 when the connection cannot be hijacked, as with HTTP/2.
func handleConnect(w http.ResponseWriter, r *http.Request, tunnels *intercept.Listener, tunnelAuth *sync.Map) {
	conn, brw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		http.Error(w, "CONNECT needs HTTP/1.1", http.StatusHTTPVersionNotSupported)
		return
	}
	brw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
	if brw.Flush() != nil {
		conn.Close()
		return
	}
	if auth := r.Header.Get("Proxy-Authorization"); auth != "" {
		client := conn.RemoteAddr().String()
		tunnelAuth.Store(client, auth)
		defer tunnelAuth.Delete(client)
	}
	tunnels.Handle(&bufferedConn{Conn: conn, r: brw.Reader}, r.Host)
}

// bufferedConn is a hijacked connection whose reads start with what was already
// buffered.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

// Read reads the buffered bytes, then from the Conn.
func (c *bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }
