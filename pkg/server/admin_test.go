package server

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kanurag94/go-reverse-proxy/internal/cache"
)

// freeAddr returns a loopback address nothing listens on, for a config to name.
func freeAddr(t *testing.T) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// getWithin retries url until it answers, since run starts its servers in the background.
func getWithin(t *testing.T, client *http.Client, req *http.Request) *http.Response {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		res, err := client.Do(req)
		if err == nil {
			return res
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
	}
}

func TestAdminServesCacheStats(t *testing.T) {
	public, admin := freeAddr(t), freeAddr(t)
	path := filepath.Join(t.TempDir(), "config.json")
	cfg := `{"admin": {"address": "` + admin + `"},
	 "listeners": [{"name": "public", "address": "` + public + `",
	  "hosts": [{"name": "api", "domains": ["api.local"], "routes": [{"prefix": "/", "upstream": "up"}]}]}],
	 "upstreams": [{"name": "up", "endpoints": ["` + backend(t, "a") + `"], "cache": {"enabled": true}}]}`
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, path) }()
	defer func() { cancel(); <-done }()

	req, _ := http.NewRequest(http.MethodGet, "http://"+public+"/", nil)
	req.Host = "api.local"
	getWithin(t, http.DefaultClient, req).Body.Close()

	stats, _ := http.NewRequest(http.MethodGet, "http://"+admin+"/stats", nil)
	res := getWithin(t, http.DefaultClient, stats)
	defer res.Body.Close()
	var got struct{ Cache cache.Stats }
	if err := json.NewDecoder(res.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if res.Header.Get("Content-Type") != "application/json" || got.Cache.Upstreams["up"]["uri-miss"] != 1 {
		t.Errorf("Content-Type %q, stats %+v; want JSON counting the one miss", res.Header.Get("Content-Type"), got.Cache)
	}
}
