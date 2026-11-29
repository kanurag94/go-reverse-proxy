package filterchain_test

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/kanurag94/go-reverse-proxy/internal/filterchain"
	"github.com/kanurag94/go-reverse-proxy/pkg/config"
	"github.com/kanurag94/go-reverse-proxy/pkg/hook"
)

// countingPlugin creates factories that count how many are destroyed, and fails
// for config "fail".
type countingPlugin struct{ destroyed *atomic.Int32 }

func (p countingPlugin) Create(listener string, cfg []byte) (hook.FilterFactory, error) {
	if string(cfg) == "fail" {
		return nil, errors.New("bad config")
	}
	return countingFactory(p), nil
}

type countingFactory countingPlugin

func (countingFactory) Create(hook.Handle) hook.Filter { return marker{} }
func (f countingFactory) OnDestroy()                   { f.destroyed.Add(1) }

// marker adds a response header, so a test can see that it ran.
type marker struct{ hook.PassThroughFilter }

func (marker) OnResponseHeaders(status int, h http.Header, endOfStream bool) hook.Status {
	h.Set("X-Resp", "added")
	return hook.Continue
}

var registered atomic.Int32

// register registers a counting plugin under a fresh name and returns the name.
func register(destroyed *atomic.Int32) string {
	name := fmt.Sprintf("counting-%d", registered.Add(1)) // the registry outlives one test
	hook.Register(name, countingPlugin{destroyed})
	return name
}

func TestLoadRunsTheConfiguredHooks(t *testing.T) {
	var destroyed atomic.Int32
	chain, err := filterchain.Load("public", []config.Hook{{Name: register(&destroyed)}})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	chain.Handler(http.NotFoundHandler()).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	chain.Close()

	if rec.Header().Get("X-Resp") != "added" || destroyed.Load() != 1 {
		t.Errorf("header %q, destroyed %d; want the hook's filter to run, then its factory destroyed",
			rec.Header().Get("X-Resp"), destroyed.Load())
	}
}

func TestLoadFailureDestroysWhatItCreated(t *testing.T) {
	var destroyed atomic.Int32
	name := register(&destroyed)
	for _, tt := range []struct {
		hooks []config.Hook
		want  string
	}{
		{[]config.Hook{{Name: name}, {Name: "never-registered"}}, `hook 1 "never-registered": not registered`},
		{[]config.Hook{{Name: name}, {Name: name, Config: []byte("fail")}}, `hook 1 "` + name + `": bad config`},
	} {
		destroyed.Store(0)
		if _, err := filterchain.Load("public", tt.hooks); err == nil || err.Error() != tt.want || destroyed.Load() != 1 {
			t.Errorf("err %v, destroyed %d; want %q and the first factory destroyed", err, destroyed.Load(), tt.want)
		}
	}
}
