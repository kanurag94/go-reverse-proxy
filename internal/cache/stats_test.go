package cache

import (
	"maps"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func counts(h *Handler) Counts { return h.store.Stats().Upstreams["api"] }

func wantCounts(t *testing.T, h *Handler, want Counts) {
	t.Helper()
	if got := counts(h); !maps.Equal(got, want) {
		t.Errorf("counts = %v, want %v", got, want)
	}
}

func TestCountsHitsMissesAndRevalidations(t *testing.T) {
	h, clk, _ := setup(t, versioned("hello", map[string]string{"Cache-Control": "max-age=60"}))
	do(h, http.MethodGet, "/a")
	do(h, http.MethodGet, "/a")
	clk.add(60 * time.Second)
	do(h, http.MethodGet, "/a")
	do(h, http.MethodPost, "/a")
	do(h, http.MethodGet, "/a", "Cache-Control", "no-cache")

	wantCounts(t, h, Counts{"uri-miss": 1, "hit": 1, "revalidated": 1, "bypass": 1, "request": 1, "stored": 2})
}

func TestCountsStaleServing(t *testing.T) {
	h, clk, calls := setup(t, cacheableFor("max-age=60, stale-while-revalidate=30"))
	do(h, http.MethodGet, "/a")
	clk.add(70 * time.Second)
	do(h, http.MethodGet, "/a")
	eventually(t, "the background refresh", func() bool { return calls.Load() == 2 && flightFor(h, key) == nil })
	wantCounts(t, h, Counts{"uri-miss": 1, "stored": 2, "stale-while-revalidate": 1, "refresh": 1})

	h, clk, _ = setup(t, failing("max-age=60, stale-if-error=30", false, http.StatusServiceUnavailable))
	do(h, http.MethodGet, "/a")
	clk.add(70 * time.Second)
	do(h, http.MethodGet, "/a")
	wantCounts(t, h, Counts{"uri-miss": 1, "stored": 1, "stale-if-error": 1})
}

func TestCountsUncacheableAndVariants(t *testing.T) {
	h, _, _ := setup(t, notStorable)
	do(h, http.MethodGet, "/a")
	do(h, http.MethodGet, "/a")
	wantCounts(t, h, Counts{"uri-miss": 1, "uncacheable": 1})

	h, _, _ = setup(t, byLanguage)
	do(h, http.MethodGet, "/a", "Accept-Language", "en")
	do(h, http.MethodGet, "/a", "Accept-Language", "fr")
	wantCounts(t, h, Counts{"uri-miss": 1, "vary-miss": 1, "stored": 2})
}

func TestCountsCoalescedRequests(t *testing.T) {
	release := make(chan struct{})
	h, _, _ := setup(t, func(w http.ResponseWriter, r *http.Request) {
		<-release
		cacheable("hello")(w, r)
	})
	const n = 10
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() { do(h, http.MethodGet, "/a") })
	}
	eventually(t, "every request to wait on the first", func() bool { return waiters(h, key) == n-1 })
	close(release)
	waitAll(t, &wg)

	wantCounts(t, h, Counts{"uri-miss": 1, "stored": 1, "coalesced": n - 1, "hit": n - 1})
}

func TestCountsSurviveANewHandler(t *testing.T) {
	h, _, _ := setup(t, cacheable("hello"))
	do(h, http.MethodGet, "/a")
	reloaded := New(h.next, h.store, "api", nil) // what a config reload builds
	reloaded.now = h.now
	do(reloaded, http.MethodGet, "/a")

	wantCounts(t, reloaded, Counts{"uri-miss": 1, "stored": 1, "hit": 1})
}

func TestStatsReportContentsAndEvictions(t *testing.T) {
	s := NewStore(100, 100)
	for _, k := range []string{"a", "b", "c"} {
		set(s, k, stored(strings.Repeat("x", 40)))
	}
	got := s.Stats()
	if got.Entries != 2 || got.Bytes != 82 || got.Evictions != 1 {
		t.Errorf("entries %d, bytes %d, evictions %d; want 2, 82, 1", got.Entries, got.Bytes, got.Evictions)
	}
}

func TestStatsAreCopies(t *testing.T) {
	h, _, _ := setup(t, cacheable("hello"))
	do(h, http.MethodGet, "/a")
	counts(h)["hit"] = 99
	do(h, http.MethodGet, "/a")

	if got := counts(h)["hit"]; got != 1 {
		t.Errorf("hit = %d; want 1: a caller's snapshot must not change the counters", got)
	}
}

func TestCountsAWaiterThatFetchesItself(t *testing.T) {
	release := make(chan struct{})
	h, _, _ := setup(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept-Language") == "en" {
			<-release
		}
		byLanguage(w, r)
	})
	var wg sync.WaitGroup
	wg.Go(func() { do(h, http.MethodGet, "/a", "Accept-Language", "en") })
	eventually(t, "en to lead", func() bool { return flightFor(h, key) != nil })
	wg.Go(func() { do(h, http.MethodGet, "/a", "Accept-Language", "fr") })
	eventually(t, "fr to wait", func() bool { return waiters(h, key) == 1 })
	close(release)
	waitAll(t, &wg)

	wantCounts(t, h, Counts{"uri-miss": 1, "stored": 2, "coalesced": 1, "vary-miss": 1})
}

func TestStatsCountKeysNotVariants(t *testing.T) {
	h, _, _ := setup(t, byLanguage)
	do(h, http.MethodGet, "/a", "Accept-Language", "en")
	do(h, http.MethodGet, "/a", "Accept-Language", "fr")

	if got := h.store.Stats().Entries; got != 1 {
		t.Errorf("entries = %d, want 1: both languages live in the one entry for /a", got)
	}
}

func TestNoLongerStorableLeavesNoEntry(t *testing.T) {
	h, clk, _ := setup(t, versioned("hello", map[string]string{"Cache-Control": "no-store"}))
	do(h, http.MethodGet, "/a")
	clk.add(60 * time.Second)
	do(h, http.MethodGet, "/a") // revalidated: the 304 says no-store

	if st := h.store.Stats(); st.Entries != 0 || st.Bytes != 0 {
		t.Errorf("entries %d, bytes %d; want the key gone", st.Entries, st.Bytes)
	}
}
