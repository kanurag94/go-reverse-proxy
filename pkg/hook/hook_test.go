package hook_test

import (
	"net/http"
	"testing"

	"github.com/kanurag94/go-reverse-proxy/pkg/hook"
)

func TestPassThroughFilterChangesNothing(t *testing.T) {
	var f hook.Filter = hook.PassThroughFilter{}
	h := http.Header{"X-A": {"1"}}
	if f.OnRequestHeaders(h, false) != hook.Continue || f.OnResponseHeaders(200, h, false) != hook.Continue {
		t.Error("headers callbacks did not continue")
	}
	if string(f.OnRequestBody([]byte("req"), true)) != "req" || string(f.OnResponseBody([]byte("res"), true)) != "res" {
		t.Error("body callbacks changed the body")
	}
	if h.Get("X-A") != "1" || len(h) != 1 {
		t.Errorf("headers = %v, want them untouched", h)
	}
	f.OnStreamComplete()
}
