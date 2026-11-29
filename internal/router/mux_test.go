package router_test

import (
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kanurag94/go-reverse-proxy/internal/router"
	"github.com/kanurag94/go-reverse-proxy/pkg/config"
)

func named(name string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, name)
	})
}

func testMux() *router.Mux {
	return router.NewMux([]router.VirtualHost{
		{
			Domains: []string{"api.example.com", "api.internal"},
			Routes: []router.Route{
				{Prefix: "/v1/chat", Handler: named("chat")},
				{Prefix: "/v1", Handler: named("v1")},
				{Prefix: "/", Handler: named("api-root")},
			},
		},
		{
			Domains: []string{"www.example.com"},
			Routes: []router.Route{
				{Prefix: "/static", Handler: named("static")},
				{Prefix: "/admin", Handler: named("admin")},
			},
		},
	})
}

func TestMuxRouting(t *testing.T) {
	tests := []struct {
		host, target string
		wantCode     int
		wantBody     string
	}{
		{"api.example.com", "/v1/chat/completions", 200, "chat"},
		{"api.example.com", "/v1/models", 200, "v1"},
		{"api.example.com", "/v1", 200, "v1"},
		{"api.example.com", "/v10", 200, "api-root"},
		{"api.example.com", "/", 200, "api-root"},
		{"api.internal", "/v1", 200, "v1"},
		{"www.example.com", "/static/app.js", 200, "static"},
		{"www.example.com", "/%61dmin/users", 200, "admin"},
		{"www.example.com", "/other", 404, ""},

		{"API.Example.COM", "/v1", 200, "v1"},
		{"api.example.com:8443", "/v1", 200, "v1"},
		{"api.example.com.", "/v1", 200, "v1"},
		{"API.example.com.:8443", "/v1", 200, "v1"},
		{"unknown.example.com", "/", 404, ""},
		{"", "/", 404, ""},

		{"api.example.com", "/v1/../admin", 400, ""},
		{"api.example.com", "/v1/%2e%2e/admin", 400, ""},
		{"api.example.com", "/v1%2F..%2Fadmin", 400, ""},
		{"api.example.com", "/v1/./models", 400, ""},
		{"api.example.com", "/v1/..", 400, ""},
		{"api.example.com", "/v1/..data", 200, "v1"},
		{"api.example.com", "/v1/.well-known", 200, "v1"},
		{"api.example.com", "/v1/..;/admin", 400, ""},
		{"api.example.com", "/v1/.;x/models", 400, ""},
		{"api.example.com", "/v1/a;b", 200, "v1"},
		{"api.example.com", "a:%2fadmin", 400, ""},
		{"api.example.com", "*", 400, ""},
	}
	mux := testMux()
	for _, tt := range tests {
		t.Run(tt.host+tt.target, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tt.target, nil)
			req.Host = tt.host
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)

			if rec.Code != tt.wantCode {
				t.Fatalf("status = %d, want %d", rec.Code, tt.wantCode)
			}
			if tt.wantBody != "" && rec.Body.String() != tt.wantBody {
				t.Errorf("routed to %q, want %q", rec.Body.String(), tt.wantBody)
			}
		})
	}
}

func TestMuxMatchesMethodsAndHeaders(t *testing.T) {
	m := router.NewMux([]router.VirtualHost{{
		Domains: []string{"api.example.com"},
		Routes: []router.Route{
			{Prefix: "/v1", Methods: []string{"POST"}, Handler: named("writes")},
			{Prefix: "/v1", Headers: []config.HeaderMatch{{Name: "x-canary", Value: "true"}}, Handler: named("canary")},
			{Prefix: "/v1", Headers: []config.HeaderMatch{{Name: "X-Debug"}}, Handler: named("debug")},
			{Prefix: "/", Handler: named("root")},
		},
	}})
	tests := []struct {
		name, method string
		header       http.Header
		want         string
	}{
		{"method matches", http.MethodPost, nil, "writes"},
		{"header value matches", http.MethodGet, http.Header{"X-Canary": {"true"}}, "canary"},
		{"header name in any case", http.MethodGet, http.Header{http.CanonicalHeaderKey("X-CANARY"): {"true"}}, "canary"},
		{"header value differs", http.MethodGet, http.Header{"X-Canary": {"false"}}, "root"},
		{"header present", http.MethodGet, http.Header{"X-Debug": {"anything"}}, "debug"},
		{"no condition met", http.MethodGet, nil, "root"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(tt.method, "http://api.example.com/v1/items", nil)
			maps.Copy(r.Header, tt.header)
			rec := httptest.NewRecorder()
			m.ServeHTTP(rec, r)
			if got := rec.Body.String(); got != tt.want {
				t.Errorf("routed to %q, want %q", got, tt.want)
			}
		})
	}
}

func TestMuxHasDomain(t *testing.T) {
	m := router.NewMux([]router.VirtualHost{{Domains: []string{"api.example.com"}}})
	for host, want := range map[string]bool{"api.example.com": true, "API.example.com.:443": true, "other.example.com": false} {
		if got := m.HasDomain(host); got != want {
			t.Errorf("HasDomain(%q) = %v, want %v", host, got, want)
		}
	}
}
