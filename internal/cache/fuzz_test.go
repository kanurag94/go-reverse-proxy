package cache

import (
	"net/http"
	"testing"
	"time"
)

// FuzzCacheControl feeds the Cache-Control parser and the decisions built on it
// arbitrary header values: none may panic.
func FuzzCacheControl(f *testing.F) {
	for _, seed := range []string{"max-age=60", `no-cache="Set-Cookie", private`, "s-maxage=99999999999, stale-while-revalidate=30", " , max-age=,,", `max-age="60"`} {
		f.Add(seed)
	}
	p := newPolicy(nil)
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	f.Fuzz(func(t *testing.T, value string) {
		hdr := http.Header{"Cache-Control": {value}, "Vary": {value}, "Etag": {`"v1"`}}
		cc := parseCacheControl(hdr.Values("Cache-Control"))
		lifetime(cc, hdr, now)
		p.storable(http.Header{"Cache-Control": {value}}, http.StatusOK, hdr, now)
		newResponse(http.StatusOK, hdr, nil, now).withinStaleWhileRevalidate(now)
		requestPolicy(&http.Request{Method: http.MethodGet, Header: http.Header{"Cache-Control": {value}, "Pragma": {value}}})
		variantKey(varyNames(hdr), http.Header{"Accept-Encoding": {value}})
	})
}
