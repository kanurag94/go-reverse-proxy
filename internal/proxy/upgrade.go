package proxy

import (
	"fmt"
	"io"
	"net/http"
	"strings"
)

// switchProtocols hands the client's connection over to the protocol the upstream
// switched to, then copies bytes both ways until either side ends. It sends an
// error status instead when the upstream switched to a protocol the client did
// not ask for, or when the client's connection cannot be hijacked.
func switchProtocols(w http.ResponseWriter, r *http.Request, res *http.Response) {
	upstreamConn, ok := res.Body.(io.ReadWriteCloser) // what Transport gives for a 101
	requested, switched := upgradeType(r.Header), upgradeType(res.Header)
	if !ok || switched == "" || !strings.EqualFold(switched, requested) {
		writeError(w, r, fmt.Errorf("upstream switched to %q, client asked for %q", switched, requested))
		return
	}
	defer upstreamConn.Close()
	conn, brw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		writeError(w, r, err)
		return
	}
	defer conn.Close()

	hdr := make(http.Header)
	rewriteResponseHeader(hdr, res)
	hdr.Set("Connection", "Upgrade")
	hdr.Set("Upgrade", switched)
	brw.WriteString("HTTP/1.1 101 Switching Protocols\r\n")
	hdr.Write(brw)
	brw.WriteString("\r\n")
	if brw.Flush() != nil {
		return
	}
	// Read from brw rather than conn, so bytes the server already buffered from
	// the client are not lost.
	tunnel(struct {
		io.Reader
		io.Writer
	}{brw, conn}, upstreamConn)
}

// tunnel copies bytes both ways between the client and the upstream, and returns
// when either side ends.
func tunnel(client, upstreamConn io.ReadWriter) {
	done := make(chan struct{}, 2)
	go func() { io.Copy(upstreamConn, client); done <- struct{}{} }()
	go func() { io.Copy(client, upstreamConn); done <- struct{}{} }()
	<-done // the caller's deferred Closes end the other copy
}

// upgradeType returns the protocol hdr asks to switch to, or "" if none (RFC 9110 §7.8).
func upgradeType(hdr http.Header) string {
	if !hasToken(hdr["Connection"], "upgrade") {
		return ""
	}
	return hdr.Get("Upgrade")
}
