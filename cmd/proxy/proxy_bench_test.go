package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kanurag94/go-reverse-proxy/internal/cache"
	"github.com/kanurag94/go-reverse-proxy/internal/router"
	"github.com/kanurag94/go-reverse-proxy/pkg/config"
)

// BenchmarkProxy fetches a 1 KiB response through the proxy over loopback TCP,
// with the upstream's response cached and without.
func BenchmarkProxy(b *testing.B) {
	body := strings.Repeat("x", 1024)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "max-age=3600")
		io.WriteString(w, body)
	}))
	defer upstream.Close()

	for _, cached := range []bool{true, false} {
		name := "cached"
		if !cached {
			name = "uncached"
		}
		b.Run(name, func(b *testing.B) {
			proxy := httptest.NewServer(proxyFor(b, upstream.URL, cached))
			defer proxy.Close()
			// Go's default keeps 2 idle connections, so parallel clients would run out of ports.
			client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 64}}
			defer client.CloseIdleConnections()
			req, _ := http.NewRequest(http.MethodGet, proxy.URL+"/a", nil)
			req.Host = "api.local"
			b.ReportAllocs()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					res, err := client.Do(req)
					if err != nil {
						b.Error(err)
						return
					}
					io.Copy(io.Discard, res.Body)
					res.Body.Close()
				}
			})
		})
	}
}

func proxyFor(b *testing.B, endpoint string, cached bool) http.Handler {
	cacheBlock := ""
	if cached {
		cacheBlock = `, "cache": {"enabled": true}`
	}
	cfg, err := config.Parse([]byte(`{"listeners": [{"name": "public", "address": "127.0.0.1:8080",
	  "hosts": [{"name": "api", "domains": ["api.local"], "routes": [{"prefix": "/", "upstream": "up"}]}]}],
	 "upstreams": [{"name": "up", "endpoints": ["` + endpoint + `"]` + cacheBlock + `}]}`))
	if err != nil {
		b.Fatal(err)
	}
	snap, err := router.Build(cfg, cache.NewStore(cfg.CacheLimits()))
	if err != nil {
		b.Fatal(err)
	}
	h, err := router.NewLive(snap).Handler("public")
	if err != nil {
		b.Fatal(err)
	}
	return h
}
