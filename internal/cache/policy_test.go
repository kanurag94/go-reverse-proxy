package cache

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func hdr(kv ...string) http.Header {
	h := http.Header{}
	for i := 0; i < len(kv); i += 2 {
		h.Add(kv[i], kv[i+1])
	}
	return h
}

func TestParseCacheControl(t *testing.T) {
	d := func(seconds int) *time.Duration { v := time.Duration(seconds) * time.Second; return &v }
	tests := []struct {
		lines []string
		want  cacheControl
	}{
		{[]string{"max-age=60"}, cacheControl{maxAge: d(60)}},
		{[]string{"Max-Age=60, Public"}, cacheControl{maxAge: d(60), public: true}},
		{[]string{`private="Set-Cookie", no-cache`}, cacheControl{private: true, noCache: true}},
		{[]string{"no-store", "max-age=5"}, cacheControl{noStore: true, maxAge: d(5)}},
		{[]string{" , max-age=5,, "}, cacheControl{maxAge: d(5)}},
		{[]string{"s-maxage=7, must-revalidate, proxy-revalidate"}, cacheControl{sMaxAge: d(7), mustRevalidate: true, proxyRevalidate: true}},
		{[]string{"stale-while-revalidate=30, stale-if-error=60"}, cacheControl{staleWhileRevalidate: d(30), staleIfError: d(60)}},
		{[]string{"max-age=soon"}, cacheControl{maxAge: d(0)}}, // present, invalid: counts as 0
		{[]string{"immutable, x-custom=1"}, cacheControl{}},
	}
	for _, tt := range tests {
		if got := parseCacheControl(tt.lines); !equalCacheControl(got, tt.want) {
			t.Errorf("parseCacheControl(%q) = %+v, want %+v", tt.lines, got, tt.want)
		}
	}

	if !parseCacheControl([]string{`no-cache="a, b"`}).noCache {
		t.Error(`no-cache="a, b" lost no-cache; a quoted comma must not hide the directive`)
	}
}

// equalCacheControl compares two parsed headers by value, durations included.
func equalCacheControl(a, b cacheControl) bool {
	same := func(x, y *time.Duration) bool { return x == nil && y == nil || x != nil && y != nil && *x == *y }
	return a.noStore == b.noStore && a.noCache == b.noCache && a.private == b.private && a.public == b.public &&
		a.mustRevalidate == b.mustRevalidate && a.proxyRevalidate == b.proxyRevalidate &&
		same(a.maxAge, b.maxAge) && same(a.sMaxAge, b.sMaxAge) &&
		same(a.staleWhileRevalidate, b.staleWhileRevalidate) && same(a.staleIfError, b.staleIfError)
}

func TestRequestPolicy(t *testing.T) {
	tests := []struct {
		name       string
		method     string
		h          http.Header
		use, store bool
	}{
		{"plain GET", http.MethodGet, nil, true, true},
		{"HEAD", http.MethodHead, nil, true, false},
		{"POST", http.MethodPost, nil, false, false},
		{"range", http.MethodGet, hdr("Range", "bytes=0-9"), false, false},
		{"if-none-match", http.MethodGet, hdr("If-None-Match", `"v1"`), true, true},
		{"if-modified-since", http.MethodGet, hdr("If-Modified-Since", "Tue, 24 Nov 2026 10:00:00 GMT"), true, true},
		{"if-match", http.MethodGet, hdr("If-Match", `"v1"`), false, false},
		{"if-unmodified-since", http.MethodGet, hdr("If-Unmodified-Since", "Tue, 24 Nov 2026 10:00:00 GMT"), false, false},
		{"if-range", http.MethodGet, hdr("If-Range", `"v1"`), false, false},
		{"upgrade", http.MethodGet, hdr("Upgrade", "websocket"), false, false},
		{"no-store", http.MethodGet, hdr("Cache-Control", "no-store"), false, false},
		{"no-cache", http.MethodGet, hdr("Cache-Control", "no-cache"), false, true},
		{"max-age=0", http.MethodGet, hdr("Cache-Control", "max-age=0"), false, true},
		{"max-age=00", http.MethodGet, hdr("Cache-Control", "max-age=00"), false, true},
		{"invalid max-age counts as 0", http.MethodGet, hdr("Cache-Control", "max-age=abc"), false, true},
		{"pragma no-cache", http.MethodGet, hdr("Pragma", "no-cache"), false, true},
		{"cache-control wins over pragma", http.MethodGet, hdr("Cache-Control", "max-age=60", "Pragma", "no-cache"), true, true},
		{"any cache-control wins over pragma", http.MethodGet, hdr("Cache-Control", "x-unknown", "Pragma", "no-cache"), true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(tt.method, "/", nil)
			if tt.h != nil {
				r.Header = tt.h
			}
			if mayUse, mayStore := requestPolicy(r); mayUse != tt.use || mayStore != tt.store {
				t.Errorf("mayUse, mayStore = %v, %v; want %v, %v", mayUse, mayStore, tt.use, tt.store)
			}
		})
	}
}

func TestStorable(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	date := now.Format(http.TimeFormat)
	in2m := now.Add(2 * time.Minute).Format(http.TimeFormat)
	auth := hdr("Authorization", "Bearer t")
	apiKey := hdr("X-Api-Key", "k")
	p := newPolicy([]string{"x-api-key"})

	tests := []struct {
		name   string
		req    http.Header
		status int
		res    http.Header
		want   bool
	}{
		{"max-age", nil, 200, hdr("Cache-Control", "max-age=60"), true},
		{"s-maxage wins", nil, 200, hdr("Cache-Control", "max-age=60, s-maxage=30"), true},
		{"expires minus date", nil, 200, hdr("Expires", in2m, "Date", date), true},
		{"expires without date", nil, 200, hdr("Expires", in2m), true},
		{"max-age beats expires", nil, 200, hdr("Cache-Control", "max-age=10", "Expires", in2m), true},
		{"age is subtracted", nil, 200, hdr("Cache-Control", "max-age=60", "Age", "20"), true},
		{"already stale", nil, 200, hdr("Cache-Control", "max-age=60", "Age", "70"), false},
		{"max-age=0", nil, 200, hdr("Cache-Control", "max-age=0"), false},
		{"huge max-age is capped", nil, 200, hdr("Cache-Control", "max-age=99999999999"), true},
		{"invalid max-age", nil, 200, hdr("Cache-Control", "max-age=soon"), false},
		{"negative max-age", nil, 200, hdr("Cache-Control", "max-age=-1"), false},
		{"invalid expires", nil, 200, hdr("Expires", "0"), false},
		{"no explicit lifetime", nil, 200, hdr("Last-Modified", date), true},
		{"no-cache with etag", nil, 200, hdr("Cache-Control", "no-cache", "ETag", `"v1"`), true},
		{"max-age=0 with etag", nil, 200, hdr("Cache-Control", "max-age=0", "ETag", `"v1"`), true},
		{"already stale with etag", nil, 200, hdr("Cache-Control", "max-age=60", "Age", "70", "ETag", `"v1"`), true},
		{"no-store with etag", nil, 200, hdr("Cache-Control", "no-store", "ETag", `"v1"`), false},
		{"private with etag", nil, 200, hdr("Cache-Control", "private", "ETag", `"v1"`), false},

		{"no-store", nil, 200, hdr("Cache-Control", "no-store, max-age=60"), false},
		{"private", nil, 200, hdr("Cache-Control", "private, max-age=60"), false},
		{"private with fields", nil, 200, hdr("Cache-Control", `private="X-User", max-age=60`), false},
		{"no-cache", nil, 200, hdr("Cache-Control", "no-cache, max-age=60"), false},
		{"set-cookie", nil, 200, hdr("Cache-Control", "max-age=60", "Set-Cookie", "id=1"), false},
		{"vary star", nil, 200, hdr("Cache-Control", "max-age=60", "Vary", "*"), false},
		{"vary header", nil, 200, hdr("Cache-Control", "max-age=60", "Vary", "Accept-Encoding"), true},
		{"trailers", nil, 200, hdr("Cache-Control", "max-age=60", "Trailer", "X-Checksum"), false},

		{"404 is cacheable", nil, 404, hdr("Cache-Control", "max-age=60"), true},
		{"500 is not", nil, 500, hdr("Cache-Control", "max-age=60"), false},
		{"206 is not", nil, 206, hdr("Cache-Control", "max-age=60"), false},

		{"authorization", auth, 200, hdr("Cache-Control", "max-age=60"), false},
		{"authorization + public", auth, 200, hdr("Cache-Control", "public, max-age=60"), true},
		{"authorization + s-maxage", auth, 200, hdr("Cache-Control", "s-maxage=10"), true},
		{"authorization + must-revalidate", auth, 200, hdr("Cache-Control", "must-revalidate, max-age=60"), true},
		{"cookie", hdr("Cookie", "session=1"), 200, hdr("Cache-Control", "max-age=60"), false},
		{"configured x-api-key", apiKey, 200, hdr("Cache-Control", "max-age=60"), false},
		{"x-api-key + public", apiKey, 200, hdr("Cache-Control", "public, max-age=60"), true},
		{"unconfigured header is no credential", hdr("X-Trace", "1"), 200, hdr("Cache-Control", "max-age=60"), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := tt.req
			if req == nil {
				req = http.Header{}
			}
			if got := p.storable(req, tt.status, tt.res, now); got != tt.want {
				t.Errorf("storable = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestLifetime(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	date := now.Format(http.TimeFormat)
	in2m := now.Add(2 * time.Minute).Format(http.TimeFormat)
	tests := []struct {
		name string
		res  http.Header
		want time.Duration
	}{
		{"max-age", hdr("Cache-Control", "max-age=60"), 60 * time.Second},
		{"s-maxage wins", hdr("Cache-Control", "max-age=60, s-maxage=30"), 30 * time.Second},
		{"expires minus date", hdr("Expires", in2m, "Date", date), 2 * time.Minute},
		{"expires without date", hdr("Expires", in2m), 2 * time.Minute},
		{"max-age beats expires", hdr("Cache-Control", "max-age=10", "Expires", in2m), 10 * time.Second},
		{"invalid max-age beats expires", hdr("Cache-Control", "max-age=abc", "Expires", in2m), 0},
		{"age is not subtracted", hdr("Cache-Control", "max-age=60", "Age", "20"), 60 * time.Second},
		{"huge max-age is capped", hdr("Cache-Control", "max-age=99999999999"), 2147483648 * time.Second},
		{"negative max-age", hdr("Cache-Control", "max-age=-1"), 0},
		{"invalid expires", hdr("Expires", "0"), 0},
		{"no explicit lifetime", hdr("Last-Modified", date), 0},
		{"no-cache is never fresh", hdr("Cache-Control", "no-cache, max-age=60"), 0},
	}
	for _, tt := range tests {
		if got := lifetime(parseCacheControl(tt.res.Values("Cache-Control")), tt.res, now); got != tt.want {
			t.Errorf("%s: lifetime = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestAgeValue(t *testing.T) {
	for in, want := range map[string]time.Duration{"": 0, "30": 30 * time.Second, "soon": 0, "-5": 0} {
		if got := ageValue(hdr("Age", in)); got != want {
			t.Errorf("Age %q: got %v, want %v", in, got, want)
		}
	}
}

func TestQuotedDirectiveValues(t *testing.T) {
	if cc := parseCacheControl([]string{`max-age="60"`}); cc.maxAge == nil || *cc.maxAge != 60*time.Second {
		t.Errorf(`max-age="60" parsed as %v, want 60s`, cc.maxAge)
	}
}

func TestLookupResultForwardReasons(t *testing.T) {
	for found, want := range map[lookupResult]fwdReason{
		lookupStale: fwdStale, lookupURIMiss: fwdURIMiss, lookupVaryMiss: fwdVaryMiss, lookupHitForMiss: fwdHitForMiss,
	} {
		if got := found.fwd(); got != want {
			t.Errorf("%d.fwd() = %q, want %q", found, got, want)
		}
	}
}
