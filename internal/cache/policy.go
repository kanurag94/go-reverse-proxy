package cache

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// cacheableStatus holds the only statuses this cache stores, which are those
// that RFC 9110 §15.1 makes cacheable by default.
var cacheableStatus = map[int]bool{
	200: true, 203: true, 204: true, 300: true, 301: true, 308: true,
	404: true, 405: true, 410: true, 414: true, 501: true,
}

// policy decides what a shared cache may store. privateHeaders are the request
// headers that identify a user. Responses to requests carrying them are private
// unless the upstream marks them shareable.
type policy struct {
	privateHeaders []string
}

// newPolicy returns the policy for a cache that also treats the request headers
// extra as identifying a user, besides Authorization and Cookie.
func newPolicy(extra []string) policy {
	private := make([]string, 0, 2+len(extra))
	private = append(private, "Authorization", "Cookie")
	for _, name := range extra {
		private = append(private, http.CanonicalHeaderKey(name))
	}
	return policy{privateHeaders: private}
}

// requestPolicy returns whether a stored response may answer r, and whether the
// response to r may be stored. A HEAD may be answered from a stored GET, but its
// own response has no body to store.
func requestPolicy(r *http.Request) (mayUse, mayStore bool) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead || r.Header.Get("Upgrade") != "" || r.Header.Get("Range") != "" {
		return false, false
	}
	for _, precondition := range []string{"If-Match", "If-Unmodified-Since", "If-Range"} {
		if r.Header.Get(precondition) != "" {
			return false, false // they guard writes and ranges, so the upstream decides
		}
	}
	mayStore = r.Method == http.MethodGet
	cc := requestCacheControl(r.Header)
	switch {
	case cc.noStore:
		return false, false
	case cc.noCache || cc.maxAge != nil && *cc.maxAge == 0:
		return false, mayStore // the client wants a new response, which may still be stored
	}
	return true, mayStore
}

// storable reports whether a shared cache may store a response with status and
// header hdr to a request with header req (RFC 9111 §3). Nothing may forbid it,
// and it must either arrive with freshness left or have a validator to revalidate
// it with.
func (p policy) storable(req http.Header, status int, hdr http.Header, now time.Time) bool {
	cc := parseCacheControl(hdr.Values("Cache-Control"))
	if !cacheableStatus[status] || cc.noStore || cc.private || len(hdr.Values("Set-Cookie")) > 0 ||
		len(hdr.Values("Trailer")) > 0 || slices.Contains(varyNames(hdr), "*") {
		return false
	}
	if p.identifiesUser(req) && !cc.public && cc.sMaxAge == nil && !cc.mustRevalidate {
		return false // RFC 9111 §3.5: never share one user's response with another
	}
	return lifetime(cc, hdr, now) > ageValue(hdr) || hasValidator(hdr)
}

// identifiesUser reports whether a request with header req carries any of the
// headers that identify a user.
func (p policy) identifiesUser(req http.Header) bool {
	return slices.ContainsFunc(p.privateHeaders, func(name string) bool { return len(req.Values(name)) > 0 })
}

// lifetime returns the freshness lifetime of a response with header hdr and
// Cache-Control cc (RFC 9111 §4.2.1). It uses s-maxage, else max-age, else
// Expires minus Date, and returns 0 when none is usable. A no-cache response
// gets 0, so that it is revalidated on every use.
func lifetime(cc cacheControl, hdr http.Header, now time.Time) time.Duration {
	switch {
	case cc.noCache:
		return 0
	case cc.sMaxAge != nil:
		return *cc.sMaxAge
	case cc.maxAge != nil:
		return *cc.maxAge
	}
	expires, err := http.ParseTime(hdr.Get("Expires"))
	if err != nil {
		return 0 // absent, or invalid, which RFC 9111 §5.3 says means already expired
	}
	date, err := http.ParseTime(hdr.Get("Date"))
	if err != nil {
		date = now
	}
	return expires.Sub(date)
}

// ageValue returns the Age a response with header hdr arrived with (RFC 9111 §5.1).
func ageValue(hdr http.Header) time.Duration {
	return deltaSeconds(hdr.Get("Age"))
}

// hasValidator reports whether a response with header hdr can be revalidated.
func hasValidator(hdr http.Header) bool {
	return hdr.Get("ETag") != "" || hdr.Get("Last-Modified") != ""
}

// conditionalRequest returns a copy of r that asks the upstream whether stored
// changed (RFC 9111 §4.3.1), and true. It returns r itself and false when stored
// is nil or has no validator to ask with.
func conditionalRequest(r *http.Request, stored *response) (cond *http.Request, ok bool) {
	if stored == nil || !hasValidator(stored.header) {
		return r, false
	}
	cond = r.Clone(r.Context())
	cond.Header.Del("If-None-Match") // the client's would outrank our If-Modified-Since
	if etag := stored.header.Get("ETag"); etag != "" {
		cond.Header.Set("If-None-Match", etag)
	}
	if modified := stored.header.Get("Last-Modified"); modified != "" {
		cond.Header.Set("If-Modified-Since", modified)
	}
	return cond, true
}

// notModified reports whether a client sending req already has the response with
// header stored. It checks If-None-Match, and If-Modified-Since only when the
// request has no If-None-Match (RFC 9110 §13.1.2, §13.1.3, §13.2.2).
func notModified(req, stored http.Header) bool {
	if tags := req.Values("If-None-Match"); len(tags) > 0 {
		return anyTagMatches(tags, stored.Get("ETag"))
	}
	since, errSince := http.ParseTime(req.Get("If-Modified-Since"))
	modified, errModified := http.ParseTime(stored.Get("Last-Modified"))
	return errSince == nil && errModified == nil && !modified.After(since)
}

// anyTagMatches reports whether If-None-Match values name etag, or are "*".
func anyTagMatches(lines []string, etag string) bool {
	for _, line := range lines {
		for tag := range strings.SplitSeq(line, ",") {
			tag = strings.TrimSpace(tag)
			if tag == "*" || etag != "" && weakMatch(tag, etag) {
				return true
			}
		}
	}
	return false
}

// weakMatch reports whether two entity tags match by weak comparison, which
// ignores any "W/" prefix (RFC 9110 §8.8.3.2).
func weakMatch(a, b string) bool {
	return strings.TrimPrefix(a, "W/") == strings.TrimPrefix(b, "W/")
}

// staleWindow returns window, cc's stale-while-revalidate or stale-if-error
// value (RFC 5861). It returns 0 when window is nil or cc forbids serving the
// response stale at all (RFC 9111 §4.2.4), which s-maxage does because it implies
// proxy-revalidate.
func staleWindow(cc cacheControl, window *time.Duration) time.Duration {
	if window == nil || cc.noCache || cc.mustRevalidate || cc.proxyRevalidate || cc.sMaxAge != nil {
		return 0
	}
	return *window
}

// upstreamFailed reports whether code says the upstream could not answer (RFC 5861 §4).
func upstreamFailed(code int) bool {
	switch code {
	case http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// cacheControl is a parsed Cache-Control header. Requests and responses use the
// same struct; each side reads only the directives that apply to it. A directive
// present with an invalid value counts as present with 0.
type cacheControl struct {
	noStore, noCache, private, public, mustRevalidate, proxyRevalidate bool
	maxAge, sMaxAge, staleWhileRevalidate, staleIfError                *time.Duration
}

// parseCacheControl parses the lines of a Cache-Control header, ignoring
// directives it does not know.
func parseCacheControl(lines []string) cacheControl {
	var cc cacheControl
	for _, line := range lines {
		for part := range strings.SplitSeq(line, ",") {
			name, value, _ := strings.Cut(strings.TrimSpace(part), "=")
			value = strings.Trim(value, `"`)
			switch strings.ToLower(name) {
			case "no-store":
				cc.noStore = true
			case "no-cache":
				cc.noCache = true
			case "private":
				cc.private = true
			case "public":
				cc.public = true
			case "must-revalidate":
				cc.mustRevalidate = true
			case "proxy-revalidate":
				cc.proxyRevalidate = true
			case "max-age":
				cc.maxAge = seconds(value)
			case "s-maxage":
				cc.sMaxAge = seconds(value)
			case "stale-while-revalidate":
				cc.staleWhileRevalidate = seconds(value)
			case "stale-if-error":
				cc.staleIfError = seconds(value)
			}
		}
	}
	return cc
}

// requestCacheControl returns a request's Cache-Control. An HTTP/1.0 client that
// sent none may send Pragma: no-cache instead, which means the same (RFC 9111 §5.4).
func requestCacheControl(req http.Header) cacheControl {
	if lines := req.Values("Cache-Control"); len(lines) > 0 {
		return parseCacheControl(lines)
	}
	return cacheControl{noCache: parseCacheControl(req.Values("Pragma")).noCache}
}

// seconds returns a directive's value as a duration, which is 0 if the value is
// not a count of seconds.
func seconds(value string) *time.Duration {
	d := deltaSeconds(value)
	return &d
}

// deltaSeconds parses a count of seconds, capped at 2^31 (RFC 9111 §1.2.2).
// It returns 0 for an empty value or one with anything but digits.
func deltaSeconds(v string) time.Duration {
	if v == "" || strings.Trim(v, "0123456789") != "" {
		return 0
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n > 1<<31 {
		n = 1 << 31 // only digits, so err can only be overflow
	}
	return time.Duration(n) * time.Second
}

// varyNames returns the request headers a response with header hdr varies on,
// canonicalized, sorted and without repeats. It returns nil if hdr names none.
func varyNames(hdr http.Header) []string {
	var names []string
	for _, line := range hdr.Values("Vary") {
		for name := range strings.SplitSeq(line, ",") {
			if name = strings.TrimSpace(name); name != "" {
				names = append(names, http.CanonicalHeaderKey(name))
			}
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}
