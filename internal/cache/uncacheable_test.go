package cache

import (
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// notStorable answers with no-store, so nothing it sends can be kept.
func notStorable(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	io.WriteString(w, "fresh every time")
}

func TestUncacheableIsRemembered(t *testing.T) {
	h, _, calls := setup(t, notStorable)
	first := do(h, http.MethodGet, "/a")
	second := do(h, http.MethodGet, "/a")

	if cacheStatus(first) != "go-reverse-proxy; fwd=uri-miss" || cacheStatus(second) != "go-reverse-proxy; fwd=uri-miss; detail=uncacheable" {
		t.Errorf("Cache-Status %q then %q; want a plain miss, then one marked uncacheable", cacheStatus(first), cacheStatus(second))
	}
	if second.Body.String() != "fresh every time" || calls.Load() != 2 {
		t.Errorf("got %q after %d calls; want the upstream's answer every time", second.Body, calls.Load())
	}
}

func TestUncacheableRequestsDoNotWait(t *testing.T) {
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var n atomic.Int32
	h, _, calls := setup(t, func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) > 1 {
			<-release // held before any header: a waiter would wait for all of it
		}
		notStorable(w, r)
	})
	do(h, http.MethodGet, "/a")

	const concurrent = 10
	var wg sync.WaitGroup
	for range concurrent {
		wg.Go(func() { do(h, http.MethodGet, "/a") })
	}
	eventually(t, "every request to reach the upstream at once", func() bool { return calls.Load() == 1+concurrent })
	unblock()
	waitAll(t, &wg)
}

func TestUncacheableMarkExpires(t *testing.T) {
	h, clk, _ := setup(t, notStorable)
	do(h, http.MethodGet, "/a")
	clk.add(2 * time.Minute)

	if rec := do(h, http.MethodGet, "/a"); cacheStatus(rec) != "go-reverse-proxy; fwd=uri-miss" {
		t.Errorf("Cache-Status %q; want a plain miss: after 2 minutes we try caching again", cacheStatus(rec))
	}
}

func TestCacheableAgainReplacesTheMark(t *testing.T) {
	storable := false
	h, _, calls := setup(t, func(w http.ResponseWriter, r *http.Request) {
		if storable {
			cacheable("now cacheable")(w, r)
			return
		}
		notStorable(w, r)
	})
	do(h, http.MethodGet, "/a")
	storable = true
	do(h, http.MethodGet, "/a")

	hit := do(h, http.MethodGet, "/a")
	if hit.Body.String() != "now cacheable" || calls.Load() != 2 || cacheStatus(hit) != "go-reverse-proxy; hit; ttl=60" {
		t.Errorf("got %q after %d calls, Cache-Status %q; want the response stored once it allows it", hit.Body, calls.Load(), cacheStatus(hit))
	}
}

func TestUpstreamFailureIsNotRemembered(t *testing.T) {
	h, clk, _ := setup(t, failing("max-age=60", false, http.StatusServiceUnavailable))
	do(h, http.MethodGet, "/a")
	clk.add(70 * time.Second)
	do(h, http.MethodGet, "/a") // 503: a passing failure, not a verdict on the resource

	if rec := do(h, http.MethodGet, "/a"); cacheStatus(rec) != "go-reverse-proxy; fwd=stale" {
		t.Errorf("Cache-Status %q; want the stale copy kept, not replaced by an uncacheable mark", cacheStatus(rec))
	}
}

func TestHeadDoesNotMark(t *testing.T) {
	h, _, _ := setup(t, notStorable)
	do(h, http.MethodHead, "/a")

	if rec := do(h, http.MethodGet, "/a"); cacheStatus(rec) != "go-reverse-proxy; fwd=uri-miss" {
		t.Errorf("Cache-Status %q; want a plain miss: a HEAD is never stored, so it says nothing", cacheStatus(rec))
	}
}

func TestOversizedResponseIsNotMarked(t *testing.T) {
	h, _, _ := setup(t, cacheable(strings.Repeat("x", 2000))) // over setup's 1 KiB object limit
	do(h, http.MethodGet, "/a")

	if rec := do(h, http.MethodGet, "/a"); cacheStatus(rec) != "go-reverse-proxy; fwd=uri-miss" {
		t.Errorf("Cache-Status %q; want a plain miss: only the response's own headers make it uncacheable", cacheStatus(rec))
	}
}

func TestHitForMissReplacesTheStoredResponse(t *testing.T) {
	storable := true
	h, clk, _ := setup(t, func(w http.ResponseWriter, r *http.Request) {
		if storable {
			w.Header().Set("ETag", `"v1"`)
			cacheable("old")(w, r)
			return
		}
		notStorable(w, r)
	})
	do(h, http.MethodGet, "/a")
	clk.add(60 * time.Second)
	storable = false
	do(h, http.MethodGet, "/a") // the resource is now uncacheable
	clk.add(hitForMissFor)

	if rec := do(h, http.MethodGet, "/a"); cacheStatus(rec) != "go-reverse-proxy; fwd=uri-miss" {
		t.Errorf("Cache-Status %q; want a miss once the mark expires, not the old response back", cacheStatus(rec))
	}
}
