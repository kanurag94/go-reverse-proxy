// Package accesslog logs one line per request with what was asked, what was
// answered, how long it took and whether it finished. It takes the first status a handler
// writes as final, because the proxy never sends a 1xx. CONNECT requests are not
// logged here, but the requests inside a tunnel are.
package accesslog

import (
	"bufio"
	"log/slog"
	"net"
	"net/http"
	"time"
)

// New returns a handler that serves requests with next and logs each one once it
// is done, including one whose handler panicked.
func New(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w}
		aborted := true
		defer func() { logRequest(r, sw, time.Since(start), aborted) }()
		next.ServeHTTP(sw, r)
		aborted = false
	})
}

// logRequest logs r with the answer sw recorded and the time it took. aborted
// reports whether the handler panicked to abandon the response.
func logRequest(r *http.Request, sw *statusWriter, duration time.Duration, aborted bool) {
	status := sw.status
	if status == 0 {
		status = http.StatusOK // what net/http sends when the handler sets none
	}
	args := []any{"method", r.Method, "host", r.Host, "path", r.URL.EscapedPath(),
		"status", status, "bytes", sw.bytes, "duration", duration, "aborted", aborted}
	if r.TLS != nil {
		args = append(args, "sni", r.TLS.ServerName, "alpn", r.TLS.NegotiatedProtocol)
	}
	slog.InfoContext(r.Context(), "request", args...)
}

// statusWriter records the status and the number of body bytes a handler writes.
type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

// WriteHeader records the first status written and passes it on.
func (sw *statusWriter) WriteHeader(code int) {
	if sw.status == 0 {
		sw.status = code
	}
	sw.ResponseWriter.WriteHeader(code)
}

// Write passes b on and counts the bytes written.
func (sw *statusWriter) Write(b []byte) (int, error) {
	n, err := sw.ResponseWriter.Write(b)
	sw.bytes += int64(n)
	return n, err
}

// Unwrap returns the wrapped ResponseWriter, so http.ResponseController can reach it.
func (sw *statusWriter) Unwrap() http.ResponseWriter { return sw.ResponseWriter }

// Hijack hands the connection to the handler. A handler that hijacks without
// writing a status is switching protocols, so 101 is recorded.
func (sw *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, brw, err := http.NewResponseController(sw.ResponseWriter).Hijack()
	if err == nil && sw.status == 0 {
		sw.status = http.StatusSwitchingProtocols
	}
	return conn, brw, err
}
