// Package router routes a request to a handler by its host, then by path
// prefix, method and headers.
package router

import (
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/kanurag94/go-reverse-proxy/pkg/config"
)

// Route sends a request to Handler when its path is under Prefix and its
// method and headers match.
type Route struct {
	Prefix  string
	Methods []string             // allowed methods; empty allows any
	Headers []config.HeaderMatch // matchers that must all match
	Handler http.Handler
}

// VirtualHost holds the routes for a set of domains. Routes are tried in order.
type VirtualHost struct {
	Domains []string
	Routes  []Route
}

// Mux routes a request by its host to a virtual host, then to the first of its
// routes whose prefix covers the path and whose methods and headers match.
type Mux struct {
	routes map[string][]Route // routes keyed by lower-case domain
}

// NewMux returns a Mux that routes each domain of vhosts to its virtual host's routes.
func NewMux(vhosts []VirtualHost) *Mux {
	m := &Mux{routes: make(map[string][]Route)}
	for _, vhost := range vhosts {
		routes := slices.Clone(vhost.Routes)
		for _, domain := range vhost.Domains {
			m.routes[domain] = routes
		}
	}
	return m
}

// ServeHTTP sends r to the handler of the first route that matches it. It
// answers 400 for an invalid path and 404 when no route matches.
func (m *Mux) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !validPath(r.URL) {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	for _, rt := range m.routes[hostname(r.Host)] {
		if rt.matches(r) {
			rt.Handler.ServeHTTP(w, r)
			return
		}
	}
	http.NotFound(w, r)
}

// HasDomain reports whether m routes host (any port and case ignored).
func (m *Mux) HasDomain(host string) bool {
	_, ok := m.routes[hostname(host)]
	return ok
}

// matches reports whether rt's prefix covers r's path and its methods and
// headers match r.
func (rt Route) matches(r *http.Request) bool {
	if !config.Covers(rt.Prefix, r.URL.Path) {
		return false
	}
	if len(rt.Methods) > 0 && !slices.Contains(rt.Methods, r.Method) {
		return false
	}
	for _, match := range rt.Headers {
		if !match.Matches(r.Header) {
			return false
		}
	}
	return true
}

// hostname returns host without its port, in lower case and without a trailing dot.
func hostname(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.TrimSuffix(strings.ToLower(host), ".")
}

// validPath reports whether u's path is absolute and free of dot segments. It
// rejects opaque, relative and dot-segment paths (RFC 3986 §5.2.4), so a
// request cannot escape a route's prefix.
func validPath(u *url.URL) bool {
	if u.Opaque != "" || !strings.HasPrefix(u.Path, "/") {
		return false
	}
	for seg := range strings.SplitSeq(u.Path, "/") {
		seg, _, _ = strings.Cut(seg, ";")
		if seg == "." || seg == ".." {
			return false
		}
	}
	return true
}
