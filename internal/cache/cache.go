// Package cache is an HTTP cache for one upstream (RFC 9111). It answers
// requests from stored responses when it may, asks the upstream whether a stale
// one changed, and lets concurrent requests for the same response share one fetch.
package cache

import (
	"context"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// hitForMissFor is how long a variant whose response could not be stored is
// fetched without waiting on other requests for it, like Varnish's hit-for-miss.
const hitForMissFor = 2 * time.Minute

// Handler caches the responses of the handler it wraps, which reaches one upstream.
type Handler struct {
	next     http.Handler
	store    *Store
	flights  *group
	upstream string
	policy   policy
	now      func() time.Time
}

// forward is what is known about a request that goes to the upstream.
type forward struct {
	key      string
	reason   fwdReason // why it is forwarded, for Cache-Status and the counters
	mayStore bool      // whether its response may be stored
	stored   *response // the stored response it may revalidate, or nil
	flight   *flight   // the fetch it leads, if any, released once nothing will be stored
}

// New returns a Handler that caches next's responses in store, under upstream's
// name. Responses to requests carrying any of privateHeaders are stored only when
// the upstream marks them shareable.
func New(next http.Handler, store *Store, upstream string, privateHeaders []string) *Handler {
	return &Handler{
		next:     next,
		store:    store,
		flights:  &group{inflight: make(map[string]*flight)},
		upstream: upstream,
		policy:   newPolicy(privateHeaders),
		now:      time.Now,
	}
}

// ServeHTTP answers r and counts what happened to it.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.count(h.serve(w, r))
}

// serve answers r from the store or from the upstream, and returns what happened.
func (h *Handler) serve(w http.ResponseWriter, r *http.Request) outcome {
	key := h.key(r)
	now := h.now()
	mayUse, mayStore := requestPolicy(r)
	if !mayUse {
		return h.fetch(w, r, forward{key: key, reason: bypassOrRequest(mayStore), mayStore: mayStore}, now)
	}

	stored, found := h.lookup(key, r, now)
	if out, served := h.serveFromStore(w, r, key, stored, found, now); served {
		return out
	}
	if found == lookupHitForMiss {
		// Its last response could not be stored, so waiting on another fetch is no use.
		return h.fetch(w, r, forward{key: key, reason: fwdHitForMiss, mayStore: mayStore}, now)
	}

	f, leader := h.flights.join(key)
	if !leader {
		f.wait(r.Context())
		h.count(outcomeCoalesced)
		now = h.now()
		stored, found = h.lookup(key, r, now)
		if out, served := h.serveFromStore(w, r, key, stored, found, now); served {
			return out
		}
		return h.fetchOrRevalidate(w, r, forward{key: key, reason: found.fwd(), mayStore: mayStore, stored: stored})
	}
	defer f.release()
	return h.fetchOrRevalidate(w, r, forward{key: key, reason: found.fwd(), mayStore: mayStore, stored: stored, flight: f})
}

// key returns the cache key of r: the upstream's name, the host, and the path
// and query. The upstream's name is included so that a reload that moves a route
// never serves another upstream's responses, and the host because one upstream
// can serve several hosts.
func (h *Handler) key(r *http.Request) string {
	return h.upstream + " " + keyHost(r.Host) + r.URL.RequestURI()
}

// keyHost returns host in lowercase and without a trailing dot, so that the
// spellings the router treats as one host share entries. The port is kept,
// because the upstream sees it.
func keyHost(host string) string {
	name, port, err := net.SplitHostPort(host)
	if err != nil {
		return strings.TrimSuffix(strings.ToLower(host), ".")
	}
	return net.JoinHostPort(strings.TrimSuffix(strings.ToLower(name), "."), port)
}

// bypassOrRequest returns why a request that may not use the store is forwarded:
// because it can never be served from a cache, or because its client asked for
// a new response, which may still be stored.
func bypassOrRequest(mayStore bool) fwdReason {
	if mayStore {
		return fwdRequest
	}
	return fwdBypass
}

// lookup returns the response stored for r under key and what was found. It
// returns a nil response unless the result is lookupFresh or lookupStale.
func (h *Handler) lookup(key string, r *http.Request, now time.Time) (*response, lookupResult) {
	e := h.store.get(key)
	if e == nil {
		return nil, lookupURIMiss
	}
	variant := variantKey(e.varyOn, r.Header)
	if until, marked := e.hitForMiss[variant]; marked && now.Before(until) {
		return nil, lookupHitForMiss
	}
	resp := e.variants[variant]
	switch {
	case resp == nil && e.varyOn != nil:
		return nil, lookupVaryMiss
	case resp == nil:
		return nil, lookupURIMiss
	case !resp.fresh(now):
		return resp, lookupStale
	}
	return resp, lookupFresh
}

// serveFromStore answers r with stored if stored is fresh, or if it is stale but
// within its stale-while-revalidate window. In the second case it also starts a
// background revalidation. It returns what happened and true, or an empty
// outcome and false if it did not answer.
func (h *Handler) serveFromStore(w http.ResponseWriter, r *http.Request, key string, stored *response, found lookupResult, now time.Time) (outcome, bool) {
	switch {
	case found == lookupFresh:
		writeStored(w, r, stored, now, hitStatus(stored.ttl(now)))
		return outcomeHit, true
	case found == lookupStale && stored.withinStaleWhileRevalidate(now):
		h.revalidateInBackground(r, key, stored)
		writeStored(w, r, stored, now, hitStatus(stored.ttl(now)))
		return outcomeStaleWhileRevalidate, true
	}
	return "", false
}

// writeStored answers r from stored, setting Age as of now and adding
// cacheStatus. It sends a 304 when stored is a 2xx the client already has, only
// the headers for a HEAD, and the full response otherwise.
func writeStored(w http.ResponseWriter, r *http.Request, stored *response, now time.Time, cacheStatus string) {
	status, header, body := stored.status, stored.header, stored.body
	if stored.status/100 == 2 && notModified(r.Header, stored.header) {
		status, header, body = http.StatusNotModified, notModifiedHeader(stored.header), nil
	}
	if r.Method == http.MethodHead {
		body = nil
	}

	out := w.Header()
	for name, values := range header {
		out[name] = slices.Clone(values) // a later layer may append, which must not change the stored response
	}
	out.Set("Age", strconv.Itoa(int(stored.age(now).Seconds())))
	out.Add("Cache-Status", cacheStatus)
	w.WriteHeader(status)
	if len(body) > 0 {
		w.Write(body)
	}
}

// notModifiedHeader returns the fields of stored that a 304 repeats (RFC 9110 §15.4.5).
func notModifiedHeader(stored http.Header) http.Header {
	hdr := make(http.Header)
	for _, name := range []string{"Cache-Control", "Content-Location", "Date", "ETag", "Expires", "Last-Modified", "Vary"} {
		for _, v := range stored.Values(name) {
			hdr.Add(name, v)
		}
	}
	return hdr
}

// fetchOrRevalidate forwards r to the upstream. It revalidates fw.stored when it
// has a validator or may stand in for an upstream failure, and fetches afresh
// otherwise. It returns what happened.
func (h *Handler) fetchOrRevalidate(w http.ResponseWriter, r *http.Request, fw forward) outcome {
	now := h.now() // taken before forwarding, so an Age counted from it never under-reports
	if fw.stored != nil && (hasValidator(fw.stored.header) || fw.stored.withinStaleIfError(now)) {
		return h.revalidate(w, r, fw, now)
	}
	return h.fetch(w, r, fw, now)
}

// fetch forwards r to the upstream and streams the response to the client,
// keeping a copy to store. It returns what happened.
func (h *Handler) fetch(w http.ResponseWriter, r *http.Request, fw forward, now time.Time) outcome {
	c := h.newCapture(w, r, fw, now)
	h.next.ServeHTTP(c, r)
	return h.storeResponse(c, r, fw, now)
}

// revalidate forwards r to the upstream, made conditional on fw.stored's
// validators when it has any (RFC 9111 §4.3.1). The stored response answers the
// client instead of the upstream's when the upstream says it has not changed, or
// when the upstream fails within the stored response's stale-if-error window.
// After a 304 the freshened response replaces the stored one, or the variant is
// removed if it is no longer storable. Otherwise the upstream's response streams
// to the client and is stored as in fetch. It returns what happened.
func (h *Handler) revalidate(w http.ResponseWriter, r *http.Request, fw forward, now time.Time) outcome {
	cond, conditional := conditionalRequest(r, fw.stored)
	mayServeStaleOnError := fw.stored.withinStaleIfError(now)
	rw := &revalidationWriter{
		next: h.newCapture(w, r, fw, now),
		held: make(http.Header),
		useStored: func(code int) bool {
			return conditional && code == http.StatusNotModified || mayServeStaleOnError && upstreamFailed(code)
		},
	}
	h.next.ServeHTTP(rw, cond)
	rw.implicitHeader() // an upstream that wrote nothing still sent a 200, with the headers it set

	switch {
	case !rw.usedStored:
		return h.storeResponse(rw.next, r, fw, now)
	case rw.code == http.StatusNotModified:
		freshened := fw.stored.freshen(rw.held, now)
		if h.policy.storable(r.Header, freshened.status, freshened.header, now) {
			h.store.update(fw.key, func(e *entry) *entry { return e.withVariant(freshened, r.Header) })
		} else {
			h.store.update(fw.key, func(e *entry) *entry { return e.withoutVariant(r.Header) })
		}
		writeStored(w, r, freshened, now, fwdStatus(fw.reason, http.StatusNotModified))
		return outcomeRevalidated
	default:
		writeStored(w, r, fw.stored, now, fwdStatus(fw.reason, rw.code))
		return outcomeStaleIfError
	}
}

// newCapture returns the writer that passes the upstream's response to w while
// keeping a copy, if fw allows storing it.
func (h *Handler) newCapture(w http.ResponseWriter, r *http.Request, fw forward, now time.Time) *capture {
	c := &capture{
		ResponseWriter: w,
		cacheStatus:    fwdStatus(fw.reason, 0),
		limit:          h.store.objectLimit(),
		flight:         fw.flight,
	}
	if fw.mayStore {
		c.checkStorable = func(code int, hdr http.Header) bool { return h.policy.storable(r.Header, code, hdr, now) }
	}
	return c
}

// storeResponse finishes a forwarded request once its response has been sent. A
// successful unsafe request invalidates what is stored for the key (RFC 9111 §4.4).
// A complete, storable response is stored; one whose headers forbid storing it
// marks its variant hit-for-miss. It returns what happened to the request.
func (h *Handler) storeResponse(c *capture, r *http.Request, fw forward, now time.Time) outcome {
	c.implicitHeader() // an upstream that wrote nothing still sent a 200
	if !isSafe(r.Method) && c.code >= 200 && c.code < 400 {
		h.store.delete(fw.key)
	}
	refusedByHeaders := fw.mayStore && !c.storable && cacheableStatus[c.code]
	if resp := c.response(now); resp != nil {
		h.store.update(fw.key, func(e *entry) *entry { return e.withVariant(resp, r.Header) })
		h.count(outcomeStored)
	} else if refusedByHeaders {
		until := now.Add(hitForMissFor)
		h.store.update(fw.key, func(e *entry) *entry { return e.withHitForMiss(c.header, r.Header, until) })
	}
	return fw.reason.outcome()
}

// revalidateInBackground revalidates stored for later requests, unless a fetch for
// key is already under way or stored has been replaced meanwhile. It outlives r's
// client, and is a GET even for a HEAD, so that what it stores has a body.
func (h *Handler) revalidateInBackground(r *http.Request, key string, stored *response) {
	f, started := h.flights.start(key)
	if !started {
		return
	}
	if current, _ := h.lookup(key, r, h.now()); current != stored {
		f.release()
		return
	}
	bg := r.Clone(context.WithoutCancel(r.Context()))
	bg.Method = http.MethodGet
	go func() {
		defer f.release()
		h.fetchOrRevalidate(discard{make(http.Header)}, bg, forward{key: key, reason: fwdStale, mayStore: true, stored: stored, flight: f})
		h.count(outcomeRevalidatedInBackground)
	}()
}

// count adds one to this upstream's count of out.
func (h *Handler) count(out outcome) {
	h.store.count(h.upstream, out)
}

// isSafe reports whether method leaves the resource unchanged (RFC 9110 §9.2.1).
func isSafe(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
		return true
	}
	return false
}

// discard is the response writer of a background revalidation, which has no
// client to answer.
type discard struct{ header http.Header }

// Header returns the header map the upstream writes into.
func (d discard) Header() http.Header { return d.header }

// Write discards b and reports it all written.
func (discard) Write(b []byte) (int, error) { return len(b), nil }

// WriteHeader does nothing.
func (discard) WriteHeader(int) {}
