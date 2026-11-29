package server

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kanurag94/go-reverse-proxy/pkg/config"
	"github.com/kanurag94/go-reverse-proxy/pkg/hook"
)

func backend(t *testing.T, body string) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, body) }))
	t.Cleanup(srv.Close)
	return srv.URL
}

func configFor(endpoint string) string {
	return `{"listeners": [{"name": "public", "address": "127.0.0.1:8080",
	  "hosts": [{"name": "api", "domains": ["api.local"], "routes": [{"prefix": "/", "upstream": "up"}]}]}],
	 "upstreams": [{"name": "up", "endpoints": ["` + endpoint + `"]}]}`
}

// newTestServer returns a server for the config in content, not listening.
func newTestServer(t *testing.T, content string) *server {
	cfg, err := config.Parse([]byte(content))
	if err != nil {
		t.Fatal(err)
	}
	s, err := newServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// body returns what s's listener "public" answers to GET http://api.local/.
func body(t *testing.T, s *server) string {
	h, err := s.live.handler("public")
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://api.local/", nil))
	return rec.Body.String()
}

func TestReloadAppliesNewConfig(t *testing.T) {
	s := newTestServer(t, configFor(backend(t, "old")))
	if err := s.reload([]byte(configFor(backend(t, "new")))); err != nil {
		t.Fatal(err)
	}
	if got := body(t, s); got != "new" {
		t.Errorf("body = %q, want the new upstream", got)
	}
}

func TestReloadKeepsOldConfigOnError(t *testing.T) {
	s := newTestServer(t, configFor(backend(t, "old")))
	if err := s.reload([]byte(`{"listeners": [`)); err == nil {
		t.Fatal("broken config was accepted")
	}
	if got := body(t, s); got != "old" {
		t.Errorf("body = %q, want the old upstream still serving", got)
	}
}

func TestShutdownFinishesInFlightRequest(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		io.WriteString(w, "done")
	})}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ln)

	got := make(chan string, 1)
	go func() {
		res, err := http.Get("http://" + ln.Addr().String())
		if err != nil {
			got <- err.Error()
			return
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		got <- string(b)
	}()
	<-started
	done := make(chan error, 1)
	go func() { done <- (&server{servers: []*http.Server{srv}}).shutdown(5 * time.Second) }()
	for { // release the handler only once shutdown has stopped accepting connections
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			break
		}
		c.Close()
		time.Sleep(10 * time.Millisecond)
	}
	close(release)

	if b := <-got; b != "done" {
		t.Errorf("in-flight request got %q, want it to finish", b)
	}
	if err := <-done; err != nil {
		t.Errorf("shutdown: %v", err)
	}
}

// lifetime counts a plugin's factories as the proxy creates and destroys them.
type lifetime struct{ created, destroyed atomic.Int32 }

func (l *lifetime) Create(string, []byte) (hook.FilterFactory, error) {
	l.created.Add(1)
	return lifetimeFactory{l}, nil
}

type lifetimeFactory struct{ l *lifetime }

func (lifetimeFactory) Create(hook.Handle) hook.Filter { return nil }
func (f lifetimeFactory) OnDestroy()                   { f.l.destroyed.Add(1) }

var plugins atomic.Int32

func TestShutdownDestroysPluginFactories(t *testing.T) {
	p := &lifetime{}
	name := fmt.Sprintf("lifetime-%d", plugins.Add(1)) // the registry outlives one run of a test
	hook.Register(name, p)
	path := filepath.Join(t.TempDir(), "config.json")
	cfg := `{"listeners": [{"name": "public", "address": "127.0.0.1:0", "hooks": [{"name": "` + name + `"}],
	  "hosts": [{"name": "api", "domains": ["api.local"], "routes": [{"prefix": "/", "upstream": "up"}]}]}],
	 "upstreams": [{"name": "up", "endpoints": ["` + backend(t, "a") + `"]}]}`
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, path) }()
	for deadline := time.Now().Add(5 * time.Second); p.created.Load() == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the plugin was never created")
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("run did not return after the context ended")
	}
	if got := p.destroyed.Load(); got != 1 {
		t.Errorf("destroyed %d factories at shutdown, want 1", got)
	}
}

func TestFailedListenerStopsEverythingStarted(t *testing.T) {
	p := &lifetime{}
	name := fmt.Sprintf("lifetime-%d", plugins.Add(1))
	hook.Register(name, p)
	first := freeAddr(t)
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	path := filepath.Join(t.TempDir(), "config.json")
	cfg := `{"listeners": [
	   {"name": "first", "address": "` + first + `", "hooks": [{"name": "` + name + `"}],
	    "hosts": [{"name": "api", "domains": ["api.local"], "routes": [{"prefix": "/", "upstream": "up"}]}]},
	   {"name": "second", "address": "` + taken.Addr().String() + `",
	    "hosts": [{"name": "api", "domains": ["api.local"], "routes": [{"prefix": "/", "upstream": "up"}]}]}],
	 "upstreams": [{"name": "up", "endpoints": ["` + backend(t, "a") + `"]}]}`
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := Run(context.Background(), path); err == nil {
		t.Fatal("Run started although the second listener's address is taken")
	}
	if ln, err := net.Listen("tcp", first); err != nil {
		t.Errorf("the first listener still holds %s: %v", first, err)
	} else {
		ln.Close()
	}
	if got := p.destroyed.Load(); got != 1 {
		t.Errorf("destroyed %d factories, want 1", got)
	}
}

func TestRunReportsAnUnusableConfig(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	missingCert := `{"listeners": [{"name": "public", "address": "127.0.0.1:0", "tls": [{"cert_file": "missing.crt", "key_file": "missing.key"}],
	  "hosts": [{"name": "api", "domains": ["api.local"], "routes": [{"prefix": "/", "upstream": "up"}]}]}],
	 "upstreams": [{"name": "up", "endpoints": ["http://127.0.0.1:1"]}]}`
	for name, path := range map[string]string{
		"no file":      filepath.Join(dir, "absent.json"),
		"invalid":      write("invalid.json", `{"listeners": []}`),
		"missing cert": write("cert.json", missingCert),
	} {
		if err := Run(context.Background(), path); err == nil {
			t.Errorf("%s: Run started; want an error", name)
		}
	}
}

func withAdmin(content, address string) string {
	return `{"admin": {"address": "` + address + `"},` + content[1:]
}

func withCache(content string, maxSize int) string {
	return `{"cache": {"max_size": ` + fmt.Sprint(maxSize) + `},` + content[1:]
}

func TestReloadRejectsAdminChange(t *testing.T) {
	endpoint := backend(t, "old")
	s := newTestServer(t, withAdmin(configFor(endpoint), "127.0.0.1:9901"))
	for name, content := range map[string]string{
		"moved":   withAdmin(configFor(backend(t, "new")), "127.0.0.1:9902"),
		"removed": configFor(backend(t, "new")),
	} {
		if err := s.reload([]byte(content)); err == nil {
			t.Errorf("%s: reload accepted an admin change", name)
		}
	}
	if got := body(t, s); got != "old" {
		t.Errorf("body = %q, want the old upstream still serving", got)
	}
}

func TestReloadResizesCache(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Cache-Control", "max-age=60")
		io.WriteString(w, strings.Repeat("x", 2048))
	}))
	t.Cleanup(srv.Close)
	cached := strings.Replace(configFor(srv.URL), `"]}]}`, `"], "cache": {"enabled": true}}]}`, 1)
	s := newTestServer(t, withCache(cached, 1<<20))
	if err := s.reload([]byte(withCache(cached, 1<<10))); err != nil {
		t.Fatal(err)
	}
	body(t, s)
	body(t, s)
	if got := calls.Load(); got != 2 {
		t.Errorf("upstream called %d times, want 2 (a 2 KiB response does not fit a 1 KiB cache)", got)
	}
}

func TestRunConfigServesUntilCancelled(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := ln.Addr().String()
	ln.Close()
	cfg, err := config.Parse([]byte(strings.Replace(configFor(backend(t, "hello")), "127.0.0.1:8080", address, 1)))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- RunConfig(ctx, cfg) }()

	req, _ := http.NewRequest(http.MethodGet, "http://"+address+"/", nil)
	req.Host = "api.local"
	var res *http.Response
	for range 100 {
		if res, err = http.DefaultClient.Do(req); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if string(got) != "hello" {
		t.Errorf("body = %q, want hello", got)
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("RunConfig = %v, want nil after cancel", err)
	}
}

func TestRunConfigRejectsInvalidConfig(t *testing.T) {
	if err := RunConfig(context.Background(), &config.Config{}); err == nil {
		t.Error("RunConfig started with no listeners; want an error")
	}
}
