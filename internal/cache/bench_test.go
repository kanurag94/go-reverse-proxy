package cache

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var kib = strings.Repeat("x", 1024)

// benchHandler caches next's responses in a store large enough to never evict.
func benchHandler(next http.HandlerFunc) *Handler {
	return New(next, NewStore(1<<30, 1<<20), "api", nil)
}

func serve(h http.Handler, target string) {
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, target, nil))
}

// BenchmarkHit serves a stored 1 KiB response from every core at once.
func BenchmarkHit(b *testing.B) {
	h := benchHandler(cacheable(kib))
	serve(h, "/a")
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			serve(h, "/a")
		}
	})
}

// BenchmarkMiss fetches and stores a new 1 KiB response each time.
func BenchmarkMiss(b *testing.B) {
	h := benchHandler(cacheable(kib))
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		serve(h, fmt.Sprintf("/a/%d", i))
	}
}

// BenchmarkRevalidation serves a stored response that the upstream confirms with a 304 every time.
func BenchmarkRevalidation(b *testing.B) {
	body := kib
	h := benchHandler(mustAsk("no-cache", &body))
	serve(h, "/a")
	b.ReportAllocs()
	for b.Loop() {
		serve(h, "/a")
	}
}

// BenchmarkVariants serves hits spread over 8 languages of one URL.
func BenchmarkVariants(b *testing.B) {
	h := benchHandler(byLanguage)
	langs := []string{"en", "fr", "de", "es", "it", "pt", "nl", "ja"}
	for _, l := range langs {
		h.ServeHTTP(httptest.NewRecorder(), withLanguage(l))
	}
	b.ReportAllocs()
	var n atomic.Int64
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			h.ServeHTTP(httptest.NewRecorder(), withLanguage(langs[n.Add(1)%int64(len(langs))]))
		}
	})
}

func withLanguage(lang string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/a", nil)
	r.Header.Set("Accept-Language", lang)
	return r
}

// BenchmarkStoreGet reads 1000 hot keys from every core at once: the cost of the store's one lock.
func BenchmarkStoreGet(b *testing.B) {
	s := NewStore(1<<30, 1<<20)
	keys := make([]string, 1000)
	for i := range keys {
		keys[i] = fmt.Sprintf("api example.com/%d", i)
		s.put(keys[i], &entry{body: []byte(kib)})
	}
	var n atomic.Int64
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			s.get(keys[n.Add(1)%int64(len(keys))])
		}
	})
}

// BenchmarkThunderingHerd sends 100 requests at once for a URL not yet stored,
// to an upstream that takes 10ms, and reports how many reach it.
func BenchmarkThunderingHerd(b *testing.B) {
	for _, cached := range []bool{true, false} {
		b.Run(fmt.Sprintf("cached=%v", cached), func(b *testing.B) {
			var calls atomic.Int64
			upstream := func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				time.Sleep(10 * time.Millisecond)
				cacheable(kib)(w, r)
			}
			h := benchHandler(upstream)
			var target http.Handler = h
			if !cached {
				target = http.HandlerFunc(upstream) // no cache at all: every request goes upstream
			}
			const herd = 100
			for i := 0; b.Loop(); i++ {
				var wg sync.WaitGroup
				for range herd {
					wg.Go(func() { serve(target, fmt.Sprintf("/a/%d", i)) })
				}
				wg.Wait()
			}
			b.ReportMetric(float64(calls.Load())/float64(b.N), "upstream-calls/herd")
		})
	}
}
