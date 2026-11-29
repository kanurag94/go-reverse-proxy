// Package config defines the proxy's configuration, in which listeners route
// hosts and paths to upstreams. Load and Parse read a Config from JSON,
// rejecting unknown fields, and an embedder can also build one in Go. Validate
// checks it either way.
package config

import (
	"encoding/json"
	"fmt"
	"time"
)

// Config is the proxy's whole configuration.
type Config struct {
	Admin     *Admin     `json:"admin"`     // the admin endpoint, or nil for none
	Cache     *Cache     `json:"cache"`     // sizes of the response store, or nil for the defaults
	Listeners []Listener `json:"listeners"` // at least one is required
	Upstreams []Upstream `json:"upstreams"`
}

// Admin serves the proxy's own endpoints, such as GET /stats. Changing it needs
// a restart, so a reload that does is rejected.
type Admin struct {
	Address string `json:"address"` // host:port on a loopback interface, not used by any listener
}

// Cache sizes the one response store that all cached upstreams share. A zero
// or omitted field takes its default. A reload applies new sizes.
type Cache struct {
	MaxSize         int64 `json:"max_size"`          // total bytes of all stored responses (default 64 MiB)
	MaxResponseSize int64 `json:"max_response_size"` // most bytes of one stored response (default 1 MiB)
}

// Listener accepts connections on Address and routes its Hosts. It terminates
// TLS when it has certificates, or bumps TLS with certificates it mints. A
// reload may change its hooks and hosts. Changing how its socket is opened
// (Address, TLS, Bump, Connect or ProxyProtocol) needs a restart.
type Listener struct {
	Name    string `json:"name"`    // unique among the listeners
	Address string `json:"address"` // host:port, unique among the listeners
	TLS     []Cert `json:"tls"`     // certificates to terminate TLS with, picked by SNI with the first as fallback
	Bump    *Bump  `json:"bump"`    // terminates TLS with minted certificates instead, so TLS must be empty
	Connect bool   `json:"connect"` // accept HTTP CONNECT, as a forward proxy does, on a loopback address
	// ProxyProtocol means each connection starts with a PROXY protocol v2 header
	// from a local redirector, naming the client and where it was going. The
	// header is trusted as sent, so Address must be loopback.
	ProxyProtocol bool   `json:"proxy_protocol"`
	Hooks         []Hook `json:"hooks"` // plugins to run on each request, in order
	Hosts         []Host `json:"hosts"` // at least one is required
}

// Hook names a registered plugin to run on a listener's requests.
type Hook struct {
	Name   string          `json:"name"`   // the name the plugin was registered under, unique among the listener's hooks
	Config json.RawMessage `json:"config"` // the plugin's own settings, passed to it unparsed
}

// Bump terminates TLS with certificates minted on the fly for the listener's
// domains, signed by the CA in CADir, which is created there on first start.
type Bump struct {
	CADir string `json:"ca_dir"` // required
}

// Cert is a certificate and its key, as PEM files.
type Cert struct {
	CertFile string `json:"cert_file"`
	KeyFile  string `json:"key_file"`
}

// Host routes the requests for its Domains. Its Routes are tried in order, and
// the first that matches wins.
type Host struct {
	Name    string   `json:"name"`    // unique among the listener's hosts
	Domains []string `json:"domains"` // lowercase, without a port, each in one host of the listener only
	Routes  []Route  `json:"routes"`  // at least one is required
}

// Route sends the requests that match it to the upstream named Upstream.
// Validate rejects a route that an earlier route of its host always matches
// first.
type Route struct {
	Prefix   string        `json:"prefix"`   // a path prefix matched on segment boundaries, such as "/v1"
	Methods  []string      `json:"methods"`  // uppercase, or empty for any method
	Headers  []HeaderMatch `json:"headers"`  // conditions that must all match
	Upstream string        `json:"upstream"` // the name of an upstream in the config
}

// HeaderMatch requires the request header Name. A non-empty Value must equal
// one of the header's values. An empty Value requires only that the header is
// present. Names are case-insensitive and values are case-sensitive.
type HeaderMatch struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// Upstream is a named set of endpoints and how to reach them. Zero or omitted
// settings take their defaults.
type Upstream struct {
	Name      string   `json:"name"`      // unique among the upstreams
	LBPolicy  LBPolicy `json:"lb_policy"` // how a request picks an endpoint (default round_robin)
	Endpoints []string `json:"endpoints"` // http:// or https:// URLs, without user info or a fragment
	Health    Health   `json:"health"`
	Timeouts  Timeouts `json:"timeouts"`
	Retries   Retries  `json:"retries"`
	H2C       bool     `json:"h2c"` // speak HTTP/2 without TLS to the endpoints, which must be http://
	// DNSRefresh, when set, makes each address an endpoint's hostname resolves
	// to an endpoint of its own, and resolves the names again this often. It
	// must be at least 1s.
	DNSRefresh Duration       `json:"dns_refresh"`
	TLS        *UpstreamTLS   `json:"tls"`   // custom roots to verify the endpoints with, or nil for the system's
	Cache      *UpstreamCache `json:"cache"` // nil leaves caching off
}

// LBPolicy is how a request picks one of an upstream's endpoints.
type LBPolicy string

// The load-balancing policies.
const (
	RoundRobin LBPolicy = "round_robin" // each request takes the next healthy endpoint
	Failover   LBPolicy = "failover"    // each request takes the first healthy endpoint, in the order listed
)

// Health tunes passive health checking (outlier detection). An endpoint that
// fails MaxFailures times in a row is skipped for EjectDuration.
type Health struct {
	MaxFailures   int      `json:"max_failures"`   // consecutive failures to reach an endpoint before it is skipped (default 1)
	EjectDuration Duration `json:"eject_duration"` // how long it is skipped (default 10s)
}

// Timeouts bound the upstream's connections.
type Timeouts struct {
	Connect        Duration `json:"connect"`         // for establishing the TCP connection (default 5s)
	ResponseHeader Duration `json:"response_header"` // from the request being fully written until the response headers arrive (default 30s)
}

// Retries caps how many endpoints one request may try when they cannot be
// reached. Each endpoint is tried at most once, and a request is sent again
// only when that is safe.
type Retries struct {
	Attempts int `json:"attempts"` // tries per request, the first included (default 2, and 1 turns retries off)
}

// UpstreamTLS verifies the endpoints against the PEM roots in CAFile instead of
// the system's.
type UpstreamTLS struct {
	CAFile string `json:"ca_file"` // required
}

// UpstreamCache turns caching on for an upstream.
type UpstreamCache struct {
	Enabled bool `json:"enabled"`
	// PrivateHeaders are request headers that identify a user, besides
	// Authorization and Cookie. A response to a request with one is stored only
	// when the upstream marks it shareable with public, s-maxage or
	// must-revalidate (RFC 9111 §3.5).
	PrivateHeaders []string `json:"private_headers"`
}

// Duration is a time.Duration written in JSON as a string such as "10s" or "1m30s".
type Duration time.Duration

// UnmarshalJSON reads d from a string such as "10s".
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf(`duration %s must be a string like "10s"`, b)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration %q", s)
	}
	*d = Duration(v)
	return nil
}

// MarshalJSON writes d as a string such as "10s", which UnmarshalJSON reads back.
func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

// Defaults for the Cache fields, in bytes.
const (
	defaultCacheSize    = 64 << 20 // 64 MiB
	defaultResponseSize = 1 << 20  // 1 MiB
)

// CacheLimits returns the response store's sizes in bytes, with the defaults for
// any not set.
func (c *Config) CacheLimits() (maxSize, maxResponseSize int64) {
	maxSize, maxResponseSize = defaultCacheSize, defaultResponseSize
	if c.Cache != nil {
		if c.Cache.MaxSize > 0 {
			maxSize = c.Cache.MaxSize
		}
		if c.Cache.MaxResponseSize > 0 {
			maxResponseSize = c.Cache.MaxResponseSize
		}
	}
	return maxSize, maxResponseSize
}

// CacheEnabled reports whether u's responses are cached. Caching is off unless
// u.Cache.Enabled is set.
func (u Upstream) CacheEnabled() bool {
	return u.Cache != nil && u.Cache.Enabled
}

// CAFile returns the file of roots u's endpoints are verified against, or "" for
// the system's.
func (u Upstream) CAFile() string {
	if u.TLS == nil {
		return ""
	}
	return u.TLS.CAFile
}

// BumpCADir returns the directory of the CA l bumps with, or "" if l does not bump.
func (l Listener) BumpCADir() string {
	if l.Bump == nil {
		return ""
	}
	return l.Bump.CADir
}
