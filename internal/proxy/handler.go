// Package proxy is the reverse proxy's HTTP handler. It forwards each request to
// an upstream, removing hop-by-hop headers and adding forwarding headers, then
// streams the upstream's response back, or tunnels the connection when the
// upstream switches protocols.
package proxy

import "net/http"

// Handler is an http.Handler that forwards requests to an upstream.
type Handler struct {
	upstream http.RoundTripper
}

// New returns a Handler that sends every request through upstream.
func New(upstream http.RoundTripper) *Handler {
	return &Handler{upstream: upstream}
}

// ServeHTTP forwards r to the upstream and writes the upstream's response to w,
// or an error status when there is none.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	out := r.Clone(r.Context())
	out.RequestURI = ""
	removeHopByHopHeaders(out.Header)
	keepTrailersAndUpgrade(out.Header, r.Header)
	addForwardedHeaders(out)

	res, err := h.upstream.RoundTrip(out)
	if err != nil {
		writeError(w, r, err)
		return
	}
	defer res.Body.Close()

	if res.StatusCode == http.StatusSwitchingProtocols {
		switchProtocols(w, r, res)
		return
	}
	writeResponse(w, res)
}

// writeResponse copies res's status, headers, body and trailers to w, with the
// headers rewritten for the client.
func writeResponse(w http.ResponseWriter, res *http.Response) {
	rewriteResponseHeader(w.Header(), res)
	for k := range res.Trailer {
		w.Header().Add("Trailer", k)
	}
	w.WriteHeader(res.StatusCode)
	copyBody(w, res)
	for k, vs := range res.Trailer {
		w.Header()[http.TrailerPrefix+k] = vs
	}
}
