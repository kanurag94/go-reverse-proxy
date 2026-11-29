package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sync/atomic"
	"time"

	"github.com/kanurag94/go-reverse-proxy/internal/cache"
	"github.com/kanurag94/go-reverse-proxy/internal/filterchain"
	"github.com/kanurag94/go-reverse-proxy/internal/proxy"
	"github.com/kanurag94/go-reverse-proxy/internal/router"
	"github.com/kanurag94/go-reverse-proxy/internal/upstream"
	"github.com/kanurag94/go-reverse-proxy/pkg/config"
)

// snapshot is one config, assembled into the handlers that serve it.
type snapshot struct {
	listeners map[string]listener
	pools     []*upstream.Pool
	chains    []*filterchain.Chain
	stop      context.CancelFunc // ends the snapshot's DNS lookups
}

// listener is one listener's part of a snapshot.
type listener struct {
	socket  socketConfig
	mux     *router.Mux
	handler http.Handler // the mux behind the listener's plugin filters
}

// socketConfig holds the listener settings read once, when its socket is
// opened. A reload may not change them.
type socketConfig struct {
	address       string
	certs         []config.Cert
	bumpDir       string
	connect       bool
	proxyProtocol bool
}

// equal reports whether a and b open the same socket.
func (a socketConfig) equal(b socketConfig) bool {
	return a.address == b.address && slices.Equal(a.certs, b.certs) && a.bumpDir == b.bumpDir &&
		a.connect == b.connect && a.proxyProtocol == b.proxyProtocol
}

// buildSnapshot validates cfg and assembles it, with one transport per upstream.
// store holds the cached responses. Passing the same store to every build
// keeps the cache across reloads.
func buildSnapshot(cfg *config.Config, store *cache.Store) (*snapshot, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	ctx, stop := context.WithCancel(context.Background())
	s := &snapshot{listeners: make(map[string]listener), stop: stop}
	handlers := make(map[string]http.Handler)
	for _, u := range cfg.Upstreams {
		h, pool, err := newUpstreamHandler(ctx, u, store)
		if err != nil {
			s.release()
			return nil, fmt.Errorf("upstream %q: %w", u.Name, err)
		}
		s.pools = append(s.pools, pool)
		handlers[u.Name] = h
	}
	for _, l := range cfg.Listeners {
		li, chain, err := newListener(l, handlers)
		if err != nil {
			s.release()
			return nil, fmt.Errorf("listener %q: %w", l.Name, err)
		}
		s.chains = append(s.chains, chain)
		s.listeners[l.Name] = li
	}
	return s, nil
}

// newUpstreamHandler returns the handler that forwards to upstream u, through the
// cache if u has it enabled, and the pool of u's endpoints.
func newUpstreamHandler(ctx context.Context, u config.Upstream, store *cache.Store) (http.Handler, *upstream.Pool, error) {
	timeouts := upstream.Timeouts{
		Connect:        time.Duration(u.Timeouts.Connect),
		ResponseHeader: time.Duration(u.Timeouts.ResponseHeader),
	}
	transport, err := upstream.NewTransport(timeouts, u.CAFile(), u.H2C)
	if err != nil {
		return nil, nil, fmt.Errorf("tls: %w", err)
	}
	endpoints := make([]*upstream.Endpoint, 0, len(u.Endpoints))
	for _, raw := range u.Endpoints {
		ep, _ := url.Parse(raw) // validated
		endpoints = append(endpoints, upstream.NewEndpoint(ep, transport))
	}
	health := upstream.Health{
		MaxFailures:   u.Health.MaxFailures,
		EjectDuration: time.Duration(u.Health.EjectDuration),
	}
	pool := upstream.NewPool(endpoints, u.LBPolicy, health, u.Retries.Attempts)
	if refresh := time.Duration(u.DNSRefresh); refresh > 0 {
		pool.FollowDNS(ctx, net.DefaultResolver, refresh)
	}
	var h http.Handler = proxy.New(pool)
	if u.CacheEnabled() {
		h = cache.New(h, store, u.Name, u.Cache.PrivateHeaders)
	}
	return h, pool, nil
}

// newListener assembles listener l, routing to the upstream handlers, and returns
// it with its plugin chain.
func newListener(l config.Listener, handlers map[string]http.Handler) (listener, *filterchain.Chain, error) {
	vhosts := make([]router.VirtualHost, 0, len(l.Hosts))
	for _, h := range l.Hosts {
		routes := make([]router.Route, 0, len(h.Routes))
		for _, r := range h.Routes {
			routes = append(routes, router.Route{
				Prefix:  r.Prefix,
				Methods: r.Methods,
				Headers: r.Headers,
				Handler: handlers[r.Upstream],
			})
		}
		vhosts = append(vhosts, router.VirtualHost{Domains: h.Domains, Routes: routes})
	}
	chain, err := filterchain.Load(l.Name, l.Hooks)
	if err != nil {
		return listener{}, nil, err
	}
	mux := router.NewMux(vhosts)
	return listener{
		socket: socketConfig{
			address:       l.Address,
			certs:         l.TLS,
			bumpDir:       l.BumpCADir(),
			connect:       l.Connect,
			proxyProtocol: l.ProxyProtocol,
		},
		mux:     mux,
		handler: chain.Handler(mux),
	}, chain, nil
}

// release ends a snapshot that will serve no new requests. It stops its DNS
// lookups, closes its idle upstream connections and destroys its plugin factories.
// Connections still serving a request are left to finish.
func (s *snapshot) release() {
	s.stop()
	for _, p := range s.pools {
		p.CloseIdleConnections()
	}
	for _, c := range s.chains {
		c.Close()
	}
}

// opensSameSockets reports whether a and b have the same listeners, opened the same way.
func opensSameSockets(a, b *snapshot) bool {
	if len(a.listeners) != len(b.listeners) {
		return false
	}
	for name, la := range a.listeners {
		lb, ok := b.listeners[name]
		if !ok || !la.socket.equal(lb.socket) {
			return false
		}
	}
	return true
}

// live serves the current snapshot. A request finishes on the snapshot it began on.
type live struct {
	current atomic.Pointer[snapshot]
}

// newLive returns a live serving s until the next swap.
func newLive(s *snapshot) *live {
	l := &live{}
	l.current.Store(s)
	return l
}

// handler returns the handler of listener name, which serves each request with
// whatever snapshot is current.
func (l *live) handler(name string) (http.Handler, error) {
	if _, ok := l.current.Load().listeners[name]; !ok {
		return nil, fmt.Errorf("unknown listener %q", name)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		l.current.Load().listeners[name].handler.ServeHTTP(w, r)
	}), nil
}

// hasDomain reports whether listener's current config routes host. Bumping asks
// before minting a certificate, so a reload that adds or removes a domain applies at once.
func (l *live) hasDomain(listener, host string) bool {
	li, ok := l.current.Load().listeners[listener]
	return ok && li.mux.HasDomain(host)
}

// swap makes next current and releases the old snapshot. If next changes what
// is read only when a socket is opened, swap instead releases next and returns
// an error. Only the config watcher calls it, so the check and the swap need no
// lock.
func (l *live) swap(next *snapshot) error {
	if !opensSameSockets(l.current.Load(), next) {
		next.release()
		return errors.New("listener changes need a restart")
	}
	l.current.Swap(next).release()
	return nil
}

// close releases the current snapshot. Call it after every server has shut down.
func (l *live) close() { l.current.Load().release() }
