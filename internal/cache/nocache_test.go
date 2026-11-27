package cache

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// mustAsk answers with cacheControl and an ETag, and with 304 when asked about that ETag.
func mustAsk(cacheControl string, body *string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tag := `"` + *body + `"`
		if r.Header.Get("If-None-Match") == tag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		if cacheControl != "" {
			w.Header().Set("Cache-Control", cacheControl)
		}
		w.Header().Set("ETag", tag)
		io.WriteString(w, *body)
	}
}

func TestStoredButRevalidatedOnEveryUse(t *testing.T) {
	for _, cc := range []string{"no-cache", "max-age=0", ""} {
		t.Run(cc, func(t *testing.T) {
			body := "v1"
			var sent []string
			h, _, calls := setup(t, func(w http.ResponseWriter, r *http.Request) {
				sent = append(sent, r.Header.Get("If-None-Match"))
				mustAsk(cc, &body)(w, r)
			})
			do(h, http.MethodGet, "/a")

			for range 2 {
				rec := do(h, http.MethodGet, "/a")
				if rec.Code != http.StatusOK || rec.Body.String() != "v1" || cacheStatus(rec) != "go-reverse-proxy; fwd=stale; fwd-status=304" {
					t.Fatalf("got %d %q, Cache-Status %q; want the stored v1, confirmed by a 304", rec.Code, rec.Body, cacheStatus(rec))
				}
			}
			if calls.Load() != 3 || sent[1] != `"v1"` || sent[2] != `"v1"` {
				t.Errorf("upstream asked %v in %d calls; want every reuse confirmed with our ETag", sent, calls.Load())
			}
		})
	}
}

func TestAlwaysRevalidatedCopyIsReplacedWhenChanged(t *testing.T) {
	body := "v1"
	h, _, _ := setup(t, mustAsk("no-cache", &body))
	do(h, http.MethodGet, "/a")
	body = "v2"

	changed := do(h, http.MethodGet, "/a")
	confirmed := do(h, http.MethodGet, "/a")
	if changed.Body.String() != "v2" || confirmed.Body.String() != "v2" || cacheStatus(confirmed) != "go-reverse-proxy; fwd=stale; fwd-status=304" {
		t.Errorf("got %q then %q (%q); want v2 from the upstream, then the stored v2 confirmed",
			changed.Body, confirmed.Body, cacheStatus(confirmed))
	}
}

func TestNoLifetimeAndNoValidatorIsNotStored(t *testing.T) {
	for _, cc := range []string{"no-cache", "max-age=0", ""} {
		t.Run(cc, func(t *testing.T) {
			h, _, calls := setup(t, func(w http.ResponseWriter, r *http.Request) {
				if cc != "" {
					w.Header().Set("Cache-Control", cc)
				}
				io.WriteString(w, "hello")
			})
			do(h, http.MethodGet, "/a")
			rec := do(h, http.MethodGet, "/a")
			if calls.Load() != 2 || cacheStatus(rec) != "go-reverse-proxy; fwd=uri-miss; detail=uncacheable" {
				t.Errorf("Cache-Status %q after %d calls; want nothing stored: no way to confirm it later", cacheStatus(rec), calls.Load())
			}
		})
	}
}

func TestNoCacheIsNeverServedStale(t *testing.T) {
	failing := false
	h, _, _ := setup(t, func(w http.ResponseWriter, r *http.Request) {
		if failing {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Cache-Control", "no-cache, stale-while-revalidate=30, stale-if-error=30")
		w.Header().Set("ETag", `"v1"`)
		io.WriteString(w, "v1")
	})
	do(h, http.MethodGet, "/a")
	failing = true

	if rec := do(h, http.MethodGet, "/a"); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("got %d %q (%q); want the 503: no-cache forbids using the copy unconfirmed", rec.Code, rec.Body, cacheStatus(rec))
	}
}

func TestOversizedAlwaysRevalidatedResponseIsNotMarked(t *testing.T) {
	body := strings.Repeat("x", 2000) // over setup's 1 KiB object limit
	h, _, _ := setup(t, mustAsk("no-cache", &body))
	do(h, http.MethodGet, "/a")

	if rec := do(h, http.MethodGet, "/a"); cacheStatus(rec) != "go-reverse-proxy; fwd=uri-miss" {
		t.Errorf("Cache-Status %q; want a plain miss: it may be stored, it was only too big", cacheStatus(rec))
	}
}
