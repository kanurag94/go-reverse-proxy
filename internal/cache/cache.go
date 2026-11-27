// Package cache stores shareable upstream responses in memory (RFC 9111) and
// serves repeats from it, letting one request fetch for all its concurrent twins.
package cache

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

const name = "go-reverse-proxy" // our identifier in Cache-Status (RFC 9211)

// uncacheableFor is how long a URL whose response could not be stored is fetched
// without waiting on other requests for it, as Varnish's hit-for-miss does.
const uncacheableFor = 2 * time.Minute

const uncacheable = "uri-miss; detail=uncacheable" // the Cache-Status reason while the mark lasts

// Handler serves cached responses for one upstream, and fetches through next otherwise.
type Handler struct {
	next     http.Handler
	store    *Store
	flights  *group
	upstream string
	policy   policy
	now      func() time.Time
}

// New caches next's responses in store under upstream's name. Responses to
// requests carrying any of privateHeaders are stored only when marked shareable.
func New(next http.Handler, store *Store, upstream string, privateHeaders []string) *Handler {
	return &Handler{
		next: next, store: store, flights: &group{inflight: make(map[string]*flight)},
		upstream: upstream, policy: newPolicy(privateHeaders), now: time.Now,
	}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key := h.key(r)
	use, store := requestPolicy(r)
	if !use {
		reason := "bypass"
		if store {
			reason = "request"
		}
		h.count(h.fetch(w, r, key, reason, store, nil, nil))
		return
	}

	// 1. A fresh copy is stored, or a stale one we may serve while it is refreshed: serve it.
	served, stale, reason := h.serveFresh(w, r, key)
	if served {
		return
	}

	// 2. Its last response could not be stored: waiting on another request is no use.
	if reason == uncacheable {
		h.count(h.fetch(w, r, key, reason, store, nil, nil))
		return
	}

	// 3. Another request is already fetching it: wait for that, then look again.
	f, leader := h.flights.join(key)
	if !leader {
		f.wait(r.Context())
		h.count("coalesced")
		if served, stale, reason = h.serveFresh(w, r, key); !served {
			h.count(h.fetch(w, r, key, reason, store, stale, nil))
		}
		return
	}

	// 4. Fetch it ourselves; requests that arrive meanwhile wait for us.
	release := func() { h.flights.release(key, f) }
	defer release() // after fetch has stored the response, and also if the upstream aborts
	h.count(h.fetch(w, r, key, reason, store, stale, release))
}

// count adds one to this upstream's outcome in the store's stats.
func (h *Handler) count(outcome string) {
	h.store.count(h.upstream, outcome)
}

// serveFresh answers from the store if it holds a fresh copy for r, or a stale
// one that may be served while it is refreshed in the background. Otherwise it
// returns the stale copy, if any, and the Cache-Status reason it could not.
func (h *Handler) serveFresh(w http.ResponseWriter, r *http.Request, key string) (served bool, stale *entry, reason string) {
	now := h.now()
	e, reason := h.lookup(key, r, now)
	switch {
	case reason == "":
		h.count("hit")
	case reason == "stale" && e.staleFor(now) < whileRevalidate(e.header):
		h.count("stale-while-revalidate")
		h.refreshInBackground(r, key, e)
	default:
		return false, e, reason
	}
	serveHit(w, r, e, now)
	return true, nil, ""
}

// refreshInBackground fetches key again for later requests, unless a fetch for it
// is already under way. It outlives r's client, and is a GET even for a HEAD, so
// that what it stores has a body.
func (h *Handler) refreshInBackground(r *http.Request, key string, stale *entry) {
	f, started := h.flights.start(key)
	if !started {
		return
	}
	if e, _ := h.find(key, r.Header); e != stale { // refreshed between our lookup and now
		h.flights.release(key, f)
		return
	}
	bg := r.Clone(context.WithoutCancel(r.Context()))
	bg.Method = http.MethodGet
	go func() {
		defer h.flights.release(key, f)
		h.fetch(discard{make(http.Header)}, bg, key, "stale", true, stale, nil)
		h.count("refresh")
	}()
}

// discard takes a background refresh's response: nobody waits for it.
type discard struct{ header http.Header }

func (d discard) Header() http.Header       { return d.header }
func (discard) Write(b []byte) (int, error) { return len(b), nil }
func (discard) WriteHeader(int)             {}

// fetch forwards r upstream, streaming the response to the client while keeping
// a copy, and stores it if it may. With a stale copy that has validators it asks
// only whether that copy changed, and the copy answers the client instead when
// the upstream says it has not, or fails while the copy may cover for it.
// onGiveUp is told once nothing will be stored. It returns the outcome to count.
func (h *Handler) fetch(w http.ResponseWriter, r *http.Request, key, reason string, store bool, stale *entry, onGiveUp func()) (outcome string) {
	now := h.now() // before forwarding: an Age counted from here never under-reports
	c := &capture{ResponseWriter: w, cacheStatus: name + "; fwd=" + reason, limit: h.store.maxObject, onGiveUp: onGiveUp}
	if store {
		c.freshness = func(code int, hdr http.Header) (time.Duration, bool) {
			return h.policy.freshFor(r.Header, code, hdr, now)
		}
	}
	out, asked := r, conditional(r, stale)
	if asked != nil {
		out = asked
	}
	onError := stale != nil && stale.staleFor(now) < ifError(stale.header)
	if asked != nil || onError {
		c.pending = make(http.Header)
		c.standsIn = func(code int) bool {
			return asked != nil && code == http.StatusNotModified || onError && failed(code)
		}
	}
	h.next.ServeHTTP(c, out)
	if c.stoodIn {
		if c.code == http.StatusNotModified {
			h.refresh(w, r, key, stale, c.header, now)
			return "revalidated"
		}
		writeEntry(w, r, stale, now, fmt.Sprintf("%s; fwd=stale; fwd-status=%d", name, c.code))
		return "stale-if-error"
	}
	c.implicitHeader() // a handler that wrote nothing still sent a response

	if !isSafe(r.Method) && c.code >= 200 && c.code < 400 {
		h.store.delete(key) // RFC 9111 §4.4: a successful unsafe request may have changed the resource
	}
	if e := c.entry(now, r.Header); e != nil {
		h.put(key, e)
		h.count("stored")
	} else if c.refused && cacheableStatus[c.code] {
		// It could have been stored, but its headers forbid it: remember that.
		h.put(key, &entry{uncacheable: true, storedAt: now, vary: varyValues(varyNames(c.header), r.Header)})
	}
	if reason == uncacheable {
		return "uncacheable"
	}
	return reason
}

// refresh serves stale as the 304 that revalidated it describes it, and keeps it
// for as long as that 304 allows (RFC 9111 §4.3.4).
func (h *Handler) refresh(w http.ResponseWriter, r *http.Request, key string, stale *entry, notModified http.Header, now time.Time) {
	e := stale.updated(notModified, now)
	var keep bool
	e.freshFor, keep = h.policy.freshFor(r.Header, e.status, e.header, now)
	if keep {
		h.put(key, e)
	} else {
		h.drop(key, r.Header)
	}
	writeEntry(w, r, e, now, name+"; fwd=stale; fwd-status=304")
}

// conditional returns r asking the upstream only whether e changed (RFC 9111 §4.3.1),
// or nil when there is no e or it has no validator to ask with.
func conditional(r *http.Request, e *entry) *http.Request {
	if e == nil {
		return nil
	}
	etag, modified := e.header.Get("ETag"), e.header.Get("Last-Modified")
	if etag == "" && modified == "" {
		return nil
	}
	c := r.Clone(r.Context())
	c.Header.Del("If-None-Match") // the client's would outrank our If-Modified-Since
	if etag != "" {
		c.Header.Set("If-None-Match", etag)
	}
	if modified != "" {
		c.Header.Set("If-Modified-Since", modified)
	}
	return c
}

// put stores e for key. A response that varies is stored as its variant of key,
// found through an index at key naming the request headers it varies on.
func (h *Handler) put(key string, e *entry) {
	if len(e.vary) == 0 {
		h.store.put(key, e)
		return
	}
	names := slices.Sorted(maps.Keys(e.vary))
	index := h.store.get(key)
	if index == nil || !slices.Equal(index.varyOn, names) {
		index = &entry{varyOn: names, generation: h.store.generations.Add(1)}
		h.store.put(key, index)
	}
	h.store.put(variantKey(key, index, e.vary), e)
}

// find returns the entry stored for a request with header req under key,
// following key's index to the request's variant when its responses vary.
func (h *Handler) find(key string, req http.Header) (e *entry, varies bool) {
	e = h.store.get(key)
	if e == nil || e.varyOn == nil {
		return e, false
	}
	return h.store.get(variantKey(key, e, varyValues(e.varyOn, req))), true
}

// drop removes what is stored for a request with header req under key.
func (h *Handler) drop(key string, req http.Header) {
	if index := h.store.get(key); index != nil && index.varyOn != nil {
		key = variantKey(key, index, varyValues(index.varyOn, req))
	}
	h.store.delete(key)
}

// variantKey names key's variant for the request values in vary. The index's
// generation is part of it: once an index is gone, its variants are never found
// again, even by a new index for the same headers.
func variantKey(key string, index *entry, vary http.Header) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n%d", key, index.generation)
	for _, name := range slices.Sorted(maps.Keys(vary)) {
		fmt.Fprintf(&b, "\n%s=%q", name, vary[name])
	}
	return b.String()
}

// key names a response by upstream, so a reload that moves a route never serves
// another upstream's content, and by host, since one upstream can serve several.
func (h *Handler) key(r *http.Request) string {
	return h.upstream + " " + r.Host + r.URL.RequestURI()
}

// lookup returns the entry stored for r and, unless it is fresh, the Cache-Status
// reason not to serve it: a stale entry is returned, to revalidate.
func (h *Handler) lookup(key string, r *http.Request, now time.Time) (*entry, string) {
	e, varies := h.find(key, r.Header)
	switch {
	case e == nil && varies:
		return nil, "vary-miss"
	case e == nil:
		return nil, "uri-miss"
	case e.uncacheable && now.Sub(e.storedAt) < uncacheableFor:
		return nil, uncacheable
	case e.uncacheable:
		return nil, "uri-miss"
	case now.Sub(e.storedAt) >= e.freshFor:
		return e, "stale"
	}
	return e, ""
}

// staleFor is how long past fresh e is at now.
func (e *entry) staleFor(now time.Time) time.Duration {
	return now.Sub(e.storedAt) - e.freshFor
}

// updated returns a copy of e as revalidated at now by a 304 with header h: h's
// fields replace e's, except Content-Length, which is the 304's own (RFC 9111 §3.2).
// The age restarts from the 304's.
func (e *entry) updated(h http.Header, now time.Time) *entry {
	u := *e
	u.header = e.header.Clone()
	u.header.Del("Age")
	for k, vs := range h {
		if k != "Content-Length" {
			u.header[k] = slices.Clone(vs)
		}
	}
	u.storedAt, u.initialAge = now, initialAge(h)
	return &u
}

// varyValues records the request's values of the headers named in Vary.
func varyValues(names []string, req http.Header) http.Header {
	if len(names) == 0 {
		return nil
	}
	v := make(http.Header, len(names))
	for _, n := range names {
		v[n] = slices.Clone(req[n])
	}
	return v
}

func isSafe(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
		return true
	}
	return false
}

func serveHit(w http.ResponseWriter, r *http.Request, e *entry, now time.Time) {
	ttl := e.freshFor - now.Sub(e.storedAt)
	writeEntry(w, r, e, now, fmt.Sprintf("%s; hit; ttl=%d", name, int(ttl.Seconds())))
}

// notModifiedFields are the stored fields a 304 repeats (RFC 9110 §15.4.5).
var notModifiedFields = []string{"Cache-Control", "Content-Location", "Date", "Etag", "Expires", "Last-Modified", "Vary"}

// writeEntry answers r from e, with its Age at now and cacheStatus.
func writeEntry(w http.ResponseWriter, r *http.Request, e *entry, now time.Time, cacheStatus string) {
	status, header, body := e.status, e.header, e.body
	if e.status/100 == 2 && unchanged(r.Header, e.header) {
		// The client already has this version: tell it so, without the body.
		status, header, body = http.StatusNotModified, only(e.header, notModifiedFields), nil
	}
	if r.Method == http.MethodHead {
		body = nil
	}

	h := w.Header()
	for k, vs := range header {
		h[k] = slices.Clone(vs) // a later layer may append; never share the stored slices
	}
	h.Set("Age", strconv.Itoa(int((e.initialAge + now.Sub(e.storedAt)).Seconds())))
	h.Add("Cache-Status", cacheStatus)
	w.WriteHeader(status)
	if len(body) > 0 {
		w.Write(body)
	}
}

// only returns the fields of h named in names.
func only(h http.Header, names []string) http.Header {
	kept := make(http.Header)
	for _, n := range names {
		if vs, ok := h[n]; ok {
			kept[n] = vs
		}
	}
	return kept
}
