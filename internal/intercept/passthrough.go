package intercept

import (
	"io"
	"log/slog"
	"net"
	"sync"
	"time"
)

// passThrough sends c's bytes, its ClientHello included, to dst and dst's bytes
// back to c, then logs the connection and closes c. It logs a warning instead
// when dst is empty, the dial fails, or dst is this proxy.
func (l *Listener) passThrough(c net.Conn, dst, sni string) {
	defer c.Close()
	log := slog.With("mode", "passthrough", "client", c.RemoteAddr().String(), "sni", sni, "destination", dst)
	if dst == "" {
		log.Warn("connection", "err", "no destination: no SNI, and no front end named one")
		return
	}
	upstream, err := l.dial(l.ctx, "tcp", dst)
	if err != nil {
		log.Warn("connection", "err", err)
		return
	}
	if upstream.RemoteAddr().String() == c.LocalAddr().String() {
		upstream.Close()
		log.Warn("connection", "err", "the destination is this proxy") // it would dial itself until out of descriptors
		return
	}
	start := time.Now()
	toUpstream, toClient := pipe(c, upstream)
	log.Info("connection", "bytes_to_upstream", toUpstream, "bytes_to_client", toClient, "duration", time.Since(start))
}

// pipe copies bytes both ways between client and upstream. When either side
// finishes it closes both, so the other copy ends too (as Envoy's tcp_proxy
// does). It returns once both copies have ended, with the bytes each direction
// carried.
func pipe(client, upstream net.Conn) (toUpstream, toClient int64) {
	var once sync.Once
	closeBoth := func() { once.Do(func() { client.Close(); upstream.Close() }) }
	var wg sync.WaitGroup
	wg.Go(func() { toUpstream, _ = io.Copy(upstream, client); closeBoth() })
	wg.Go(func() { toClient, _ = io.Copy(client, upstream); closeBoth() })
	wg.Wait()
	return toUpstream, toClient
}
