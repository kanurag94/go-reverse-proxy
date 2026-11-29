package config_test

import (
	"strings"
	"testing"
	"time"

	"github.com/kanurag94/go-reverse-proxy/pkg/config"
)

func validConfig() *config.Config {
	return &config.Config{
		Cache: &config.Cache{MaxSize: 1 << 20, MaxResponseSize: 1 << 16},
		Listeners: []config.Listener{{
			Name:    "public",
			Address: ":8443",
			TLS:     []config.Cert{{CertFile: "api.crt", KeyFile: "api.key"}},
			Hosts: []config.Host{{
				Name:    "api",
				Domains: []string{"api.example.com"},
				Routes: []config.Route{
					{Prefix: "/v1", Upstream: "api-v1"},
					{Prefix: "/", Upstream: "api"},
				},
			}},
		}},
		Upstreams: []config.Upstream{
			{Name: "api", Endpoints: []string{"http://127.0.0.1:9001"},
				Cache: &config.UpstreamCache{Enabled: true, PrivateHeaders: []string{"X-Api-Key"}}},
			{Name: "api-v1", LBPolicy: "failover", Endpoints: []string{
				"http://127.0.0.1:9002",
				"https://backup.example.com/base?k=v",
			}},
		},
	}
}

func listener(c *config.Config) *config.Listener { return &c.Listeners[0] }
func host(c *config.Config) *config.Host         { return &c.Listeners[0].Hosts[0] }
func upstream(c *config.Config) *config.Upstream { return &c.Upstreams[0] }

func TestValidateOK(t *testing.T) {
	if err := validConfig().Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestValidatePrefixIsSegmentAware(t *testing.T) {
	c := validConfig()
	host(c).Routes = []config.Route{
		{Prefix: "/v1", Upstream: "api"},
		{Prefix: "/v10", Upstream: "api"},
		{Prefix: "/", Upstream: "api"},
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("/v1 must not cover /v10: %v", err)
	}
}

func TestValidateErrors(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(c *config.Config)
		want   string
	}{
		{"no listeners", func(c *config.Config) { c.Listeners = nil }, "no listeners"},
		{"listener without name", func(c *config.Config) { listener(c).Name = "" }, "listener 0: empty name"},
		{"duplicate listener name", func(c *config.Config) {
			second := *listener(c)
			second.Address = ":9000"
			c.Listeners = append(c.Listeners, second)
		}, `listener "public": duplicate name`},
		{"address without port", func(c *config.Config) { listener(c).Address = "8443" }, `listener "public": address "8443"`},
		{"duplicate address", func(c *config.Config) {
			second := *listener(c)
			second.Name = "other"
			c.Listeners = append(c.Listeners, second)
		}, `listener "other": address ":8443" already used by listener "public"`},
		{"same address spelled differently", func(c *config.Config) {
			second := *listener(c)
			second.Name, second.Address = "other", "0.0.0.0:8443"
			c.Listeners = append(c.Listeners, second)
		}, `listener "other": address "0.0.0.0:8443" already used by listener "public"`},
		{"cert without key", func(c *config.Config) { listener(c).TLS[0].KeyFile = "" }, `listener "public": tls 0: cert_file and key_file are required`},
		{"bump with tls", func(c *config.Config) { listener(c).Bump = &config.Bump{CADir: "ca"} }, `listener "public": bump and tls are mutually exclusive`},
		{"bump without ca_dir", func(c *config.Config) { listener(c).TLS, listener(c).Bump = nil, &config.Bump{} }, `listener "public": bump: ca_dir is required`},
		{"no hosts", func(c *config.Config) { listener(c).Hosts = nil }, `listener "public": no hosts`},
		{"connect on a public address", func(c *config.Config) {
			listener(c).TLS, listener(c).Connect, listener(c).Address = nil, true, "0.0.0.0:8080"
		}, `listener "public": connect: address must be loopback`},
		{"connect with tls", func(c *config.Config) { listener(c).Connect, listener(c).Address = true, "127.0.0.1:8080" },
			`listener "public": connect and tls are mutually exclusive`},
		{"proxy_protocol on a public address", func(c *config.Config) {
			listener(c).ProxyProtocol, listener(c).Address = true, "0.0.0.0:8080"
		}, `listener "public": proxy_protocol: address must be loopback`},
		{"proxy_protocol with connect", func(c *config.Config) {
			listener(c).TLS, listener(c).Connect, listener(c).ProxyProtocol, listener(c).Address = nil, true, true, "127.0.0.1:8080"
		}, `listener "public": connect and proxy_protocol are mutually exclusive`},
		{"dns refresh too often", func(c *config.Config) { upstream(c).DNSRefresh = config.Duration(100 * time.Millisecond) },
			`upstream "api": dns_refresh must be at least 1s`},
		{"h2c with an https endpoint", func(c *config.Config) { c.Upstreams[1].H2C = true },
			`upstream "api-v1": endpoint 1: h2c: must be http://`},
		{"admin address without port", func(c *config.Config) { c.Admin = &config.Admin{Address: "9901"} }, `admin: address "9901"`},
		{"admin on a public address", func(c *config.Config) { c.Admin = &config.Admin{Address: "0.0.0.0:9901"} },
			`admin: address must be loopback`},
		{"admin on a listener's address", func(c *config.Config) {
			listener(c).Address = "127.0.0.1:9901"
			c.Admin = &config.Admin{Address: "127.0.0.1:9901"}
		}, `admin: address "127.0.0.1:9901" already used by listener "public"`},
		{"hook without name", func(c *config.Config) { listener(c).Hooks = []config.Hook{{}} }, `listener "public": hook 0: empty name`},
		{"hook listed twice", func(c *config.Config) { listener(c).Hooks = []config.Hook{{Name: "x"}, {Name: "x"}} }, `listener "public": hook 1: duplicate name "x"`},

		{"host without name", func(c *config.Config) { host(c).Name = "" }, `listener "public": host 0: empty name`},
		{"duplicate host name", func(c *config.Config) {
			second := *host(c)
			second.Domains = []string{"other.example.com"}
			listener(c).Hosts = append(listener(c).Hosts, second)
		}, `host "api": duplicate name`},
		{"no domains", func(c *config.Config) { host(c).Domains = nil }, `host "api": no domains`},
		{"empty domain", func(c *config.Config) { host(c).Domains = []string{""} }, `host "api": empty domain`},
		{"uppercase domain", func(c *config.Config) { host(c).Domains = []string{"API.example.com"} }, `domain "API.example.com" must be lowercase`},
		{"domain with port", func(c *config.Config) { host(c).Domains = []string{"api.example.com:443"} }, `domain "api.example.com:443" must not have a port`},
		{"domain in two hosts", func(c *config.Config) {
			second := *host(c)
			second.Name = "api2"
			listener(c).Hosts = append(listener(c).Hosts, second)
		}, `host "api2": domain "api.example.com" already used by host "api"`},
		{"no routes", func(c *config.Config) { host(c).Routes = nil }, `host "api": no routes`},

		{"prefix without leading slash", func(c *config.Config) { host(c).Routes[0].Prefix = "v1" }, `route "v1": prefix must start with "/"`},
		{"prefix with trailing slash", func(c *config.Config) { host(c).Routes[0].Prefix = "/v1/" }, `route "/v1/": prefix must not end with "/"`},
		{"route after catch-all", func(c *config.Config) {
			host(c).Routes = []config.Route{{Prefix: "/", Upstream: "api"}, {Prefix: "/v1", Upstream: "api"}}
		}, `route "/v1": unreachable, covered by "/"`},
		{"route after parent", func(c *config.Config) {
			host(c).Routes = []config.Route{{Prefix: "/v1", Upstream: "api"}, {Prefix: "/v1/chat", Upstream: "api"}}
		}, `route "/v1/chat": unreachable, covered by "/v1"`},
		{"duplicate prefix", func(c *config.Config) {
			host(c).Routes = []config.Route{{Prefix: "/v1", Upstream: "api"}, {Prefix: "/v1", Upstream: "api"}}
		}, `route "/v1": unreachable, covered by "/v1"`},
		{"unknown upstream", func(c *config.Config) { host(c).Routes[0].Upstream = "nope" }, `route "/v1": unknown upstream "nope"`},
		{"lowercase method", func(c *config.Config) { host(c).Routes[0].Methods = []string{"post"} },
			`route "/v1": method "post" must be uppercase`},
		{"empty method", func(c *config.Config) { host(c).Routes[0].Methods = []string{""} },
			`route "/v1": empty method`},
		{"header match without name", func(c *config.Config) { host(c).Routes[0].Headers = []config.HeaderMatch{{}} },
			`route "/v1": header 0: empty name`},
		{"broader methods hide a route", func(c *config.Config) {
			host(c).Routes = []config.Route{{Prefix: "/v1", Methods: []string{"GET", "POST"}, Upstream: "api"},
				{Prefix: "/v1/x", Methods: []string{"GET"}, Upstream: "api"}}
		}, `route "/v1/x": unreachable, covered by "/v1"`},
		{"header presence hides a value", func(c *config.Config) {
			host(c).Routes = []config.Route{{Prefix: "/v1", Headers: []config.HeaderMatch{{Name: "X-Canary"}}, Upstream: "api"},
				{Prefix: "/v1", Headers: []config.HeaderMatch{{Name: "X-Canary", Value: "true"}}, Upstream: "api"}}
		}, `route "/v1": unreachable, covered by "/v1"`},
		{"header presence hides a value in another case", func(c *config.Config) {
			host(c).Routes = []config.Route{{Prefix: "/v1", Headers: []config.HeaderMatch{{Name: "x-canary"}}, Upstream: "api"},
				{Prefix: "/v1", Headers: []config.HeaderMatch{{Name: "X-Canary", Value: "true"}}, Upstream: "api"}}
		}, `route "/v1": unreachable, covered by "/v1"`},

		{"upstream without name", func(c *config.Config) { upstream(c).Name = "" }, "upstream 0: empty name"},
		{"duplicate upstream name", func(c *config.Config) { c.Upstreams[1].Name = "api" }, `upstream "api": duplicate name`},
		{"unknown lb_policy", func(c *config.Config) { upstream(c).LBPolicy = "random" }, `upstream "api": unknown lb_policy "random"`},
		{"no endpoints", func(c *config.Config) { upstream(c).Endpoints = nil }, `upstream "api": no endpoints`},
		{"upstream tls without ca_file", func(c *config.Config) { upstream(c).TLS = &config.UpstreamTLS{} }, `upstream "api": tls: ca_file is required`},
		{"endpoint not a URL", func(c *config.Config) { upstream(c).Endpoints = []string{"http://[::1"} }, `upstream "api": endpoint 0: invalid URL`},
		{"endpoint bad scheme", func(c *config.Config) { upstream(c).Endpoints = []string{"ftp://h"} }, "endpoint 0: scheme must be http or https"},
		{"endpoint without host", func(c *config.Config) { upstream(c).Endpoints = []string{"http:///path"} }, "endpoint 0: missing host"},
		{"endpoint with user info", func(c *config.Config) { upstream(c).Endpoints = []string{"http://u:secret@h"} }, "endpoint 0: must not contain user info"},
		{"endpoint with fragment", func(c *config.Config) { upstream(c).Endpoints = []string{"http://h/#x"} }, "endpoint 0: must not have a fragment"},
		{"negative cache size", func(c *config.Config) { c.Cache.MaxSize = -1 }, "cache: max_size must not be negative"},
		{"negative response size", func(c *config.Config) { c.Cache.MaxResponseSize = -1 }, "cache: max_response_size must not be negative"},
		{"empty private header", func(c *config.Config) { upstream(c).Cache.PrivateHeaders = []string{""} },
			`upstream "api": cache: private header 0: empty name`},
		{"private header with space", func(c *config.Config) { upstream(c).Cache.PrivateHeaders = []string{"X Api"} },
			`private header 0: invalid name "X Api"`},
		{"private header with colon", func(c *config.Config) { upstream(c).Cache.PrivateHeaders = []string{"X-Api-Key:"} },
			`private header 0: invalid name "X-Api-Key:"`},
		{"negative limit failures", func(c *config.Config) { upstream(c).Health.MaxFailures = -1 },
			`upstream "api": health: max_failures must not be negative`},
		{"negative eject duration", func(c *config.Config) { upstream(c).Health.EjectDuration = config.Duration(-time.Second) },
			"health: eject_duration must not be negative"},
		{"negative connect timeout", func(c *config.Config) { upstream(c).Timeouts.Connect = config.Duration(-time.Second) },
			"timeouts: connect must not be negative"},
		{"negative header timeout", func(c *config.Config) { upstream(c).Timeouts.ResponseHeader = config.Duration(-time.Second) },
			"timeouts: response_header must not be negative"},
		{"negative attempts", func(c *config.Config) { upstream(c).Retries.Attempts = -1 },
			`upstream "api": retries: attempts must not be negative`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := validConfig()
			tt.mutate(c)
			err := c.Validate()
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tt.want)
			}
			if strings.Contains(err.Error(), "secret") {
				t.Fatalf("error leaks a credential: %v", err)
			}
		})
	}
}

func TestCacheLimits(t *testing.T) {
	tests := []struct {
		name                  string
		cache                 *config.Cache
		wantMax, wantResponse int64
	}{
		{"no cache block", nil, 64 << 20, 1 << 20},
		{"max_size only", &config.Cache{MaxSize: 100}, 100, 1 << 20},
		{"max_response_size only", &config.Cache{MaxResponseSize: 50}, 64 << 20, 50},
		{"both", &config.Cache{MaxSize: 100, MaxResponseSize: 50}, 100, 50},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			limit, response := (&config.Config{Cache: tt.cache}).CacheLimits()
			if limit != tt.wantMax || response != tt.wantResponse {
				t.Errorf("CacheLimits() = %d, %d; want %d, %d", limit, response, tt.wantMax, tt.wantResponse)
			}
		})
	}
}

func TestCacheEnabled(t *testing.T) {
	tests := []struct {
		name  string
		cache *config.UpstreamCache
		want  bool
	}{
		{"no cache block", nil, false},
		{"enabled false", &config.UpstreamCache{PrivateHeaders: []string{"X-Api-Key"}}, false},
		{"enabled true", &config.UpstreamCache{Enabled: true}, true},
	}
	for _, tt := range tests {
		if got := (config.Upstream{Cache: tt.cache}).CacheEnabled(); got != tt.want {
			t.Errorf("%s: CacheEnabled() = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestValidateConditionedRoutesStayReachable(t *testing.T) {
	for name, routes := range map[string][]config.Route{
		"method then catch-all": {{Prefix: "/v1", Methods: []string{"POST"}, Upstream: "api"}, {Prefix: "/v1", Upstream: "api"}},
		"different header values": {{Prefix: "/v1", Headers: []config.HeaderMatch{{Name: "X-Canary", Value: "true"}}, Upstream: "api"},
			{Prefix: "/v1", Headers: []config.HeaderMatch{{Name: "X-Canary", Value: "false"}}, Upstream: "api"}},
		"narrower methods first": {{Prefix: "/v1", Methods: []string{"GET"}, Upstream: "api"},
			{Prefix: "/v1", Methods: []string{"GET", "POST"}, Upstream: "api"}},
	} {
		c := validConfig()
		host(c).Routes = routes
		if err := c.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
