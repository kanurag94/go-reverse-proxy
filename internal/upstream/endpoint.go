package upstream

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"strings"
)

// Endpoint is one place an upstream's requests go. Its URL gives the Host header
// and the TLS server name. When addr is set, the endpoint dials it instead of
// resolving the URL's host.
type Endpoint struct {
	url       *url.URL
	addr      string
	transport *http.Transport
}

// NewEndpoint returns an endpoint that sends requests to u through transport.
func NewEndpoint(u *url.URL, transport *http.Transport) *Endpoint {
	return &Endpoint{url: u, transport: transport}
}

// RoundTrip sends a copy of r to e's URL, with e's path and query joined in front
// of r's, and returns the upstream's response.
func (e *Endpoint) RoundTrip(r *http.Request) (*http.Response, error) {
	out := r.Clone(r.Context())
	out.URL.Scheme = e.url.Scheme
	out.URL.Host = e.url.Host
	out.URL.Path = strings.TrimSuffix(e.url.Path, "/") + r.URL.Path
	out.URL.RawPath = strings.TrimSuffix(e.url.EscapedPath(), "/") + r.URL.EscapedPath()
	out.URL.RawQuery = joinQuery(e.url.RawQuery, r.URL.RawQuery)
	out.Host = ""
	return e.transport.RoundTrip(out)
}

// joinQuery returns the raw queries a and b joined with "&", or the non-empty one
// alone if the other is empty.
func joinQuery(a, b string) string {
	if a == "" || b == "" {
		return a + b
	}
	return a + "&" + b
}

// CloseIdleConnections closes the idle connections of e's transport.
func (e *Endpoint) CloseIdleConnections() {
	e.transport.CloseIdleConnections()
}

// withAddress returns a copy of e that connects to ip. It gets a transport of its
// own, so its connections are never shared with another address.
func (e *Endpoint) withAddress(ip string) *Endpoint {
	tr := e.transport.Clone()
	addr := net.JoinHostPort(ip, port(e.url))
	dial := tr.DialContext
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return dial(ctx, network, addr)
	}
	return &Endpoint{url: e.url, addr: addr, transport: tr}
}

// port returns u's port, or the default port of its scheme.
func port(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if u.Scheme == "https" {
		return "443"
	}
	return "80"
}

// key identifies e within a pool by its URL's host and the address it dials.
func (e *Endpoint) key() string { return e.url.Host + "@" + e.addr }
