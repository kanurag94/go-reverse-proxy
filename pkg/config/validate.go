package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Validate reports the first problem in c, naming where it is. It returns nil
// if c is valid.
func (c *Config) Validate() error {
	if len(c.Listeners) == 0 {
		return errors.New("no listeners")
	}
	if c.Cache != nil {
		if err := checkCache(*c.Cache); err != nil {
			return fmt.Errorf("cache: %w", err)
		}
	}
	upstreams := make(map[string]bool)
	for i, u := range c.Upstreams {
		if err := checkUpstream(u, upstreams); err != nil {
			return fmt.Errorf("upstream %s: %w", label(u.Name, i), err)
		}
		upstreams[u.Name] = true
	}
	names := make(map[string]bool)
	addresses := make(map[string]string) // listener name by socketAddress
	for i, l := range c.Listeners {
		if err := checkListener(l, names, addresses, upstreams); err != nil {
			return fmt.Errorf("listener %s: %w", label(l.Name, i), err)
		}
		names[l.Name] = true
		addresses[socketAddress(l.Address)] = l.Name
	}
	if c.Admin != nil {
		if err := checkAdmin(*c.Admin, addresses); err != nil {
			return fmt.Errorf("admin: %w", err)
		}
	}
	return nil
}

// label returns how an error names the i'th item of a list. It returns the
// item's quoted name, or its index when it has none.
func label(name string, i int) string {
	if name == "" {
		return strconv.Itoa(i)
	}
	return strconv.Quote(name)
}

// checkCache reports a problem with the store's sizes.
func checkCache(c Cache) error {
	switch {
	case c.MaxSize < 0:
		return errors.New("max_size must not be negative")
	case c.MaxResponseSize < 0:
		return errors.New("max_response_size must not be negative")
	}
	return nil
}

// checkUpstream reports a problem with u, given the names of the upstreams
// before it.
func checkUpstream(u Upstream, names map[string]bool) error {
	switch {
	case u.Name == "":
		return errors.New("empty name")
	case names[u.Name]:
		return errors.New("duplicate name")
	case u.LBPolicy != "" && u.LBPolicy != RoundRobin && u.LBPolicy != Failover:
		return fmt.Errorf("unknown lb_policy %q", u.LBPolicy)
	case len(u.Endpoints) == 0:
		return errors.New("no endpoints")
	}
	for i, e := range u.Endpoints {
		if err := checkEndpoint(e, u.H2C); err != nil {
			return fmt.Errorf("endpoint %d: %w", i, err)
		}
	}
	if d := time.Duration(u.DNSRefresh); d != 0 && d < time.Second {
		return errors.New("dns_refresh must be at least 1s")
	}
	if err := checkHealth(u.Health); err != nil {
		return fmt.Errorf("health: %w", err)
	}
	if err := checkTimeouts(u.Timeouts); err != nil {
		return fmt.Errorf("timeouts: %w", err)
	}
	if u.Retries.Attempts < 0 {
		return errors.New("retries: attempts must not be negative")
	}
	if u.TLS != nil && u.TLS.CAFile == "" {
		return errors.New("tls: ca_file is required")
	}
	if u.Cache != nil {
		for i, h := range u.Cache.PrivateHeaders {
			if err := checkHeaderName(h); err != nil {
				return fmt.Errorf("cache: private header %d: %w", i, err)
			}
		}
	}
	return nil
}

// checkEndpoint reports a problem with the endpoint URL raw, which must be
// http:// when the upstream speaks h2c.
func checkEndpoint(raw string, h2c bool) error {
	u, err := url.Parse(raw)
	if err != nil {
		if ue, ok := errors.AsType[*url.Error](err); ok {
			err = ue.Err // url.Error repeats the whole URL, which may contain credentials
		}
		return fmt.Errorf("invalid URL: %w", err)
	}
	switch {
	case u.Scheme != "http" && u.Scheme != "https":
		return errors.New("scheme must be http or https")
	case u.Host == "":
		return errors.New("missing host")
	case u.User != nil:
		return errors.New("must not contain user info")
	case u.Fragment != "":
		return errors.New("must not have a fragment")
	case h2c && u.Scheme != "http":
		return errors.New("h2c: must be http://")
	}
	return nil
}

// checkHealth reports a problem with passive health checking's settings.
func checkHealth(h Health) error {
	switch {
	case h.MaxFailures < 0:
		return errors.New("max_failures must not be negative")
	case h.EjectDuration < 0:
		return errors.New("eject_duration must not be negative")
	}
	return nil
}

// checkTimeouts reports a problem with an upstream's timeouts.
func checkTimeouts(t Timeouts) error {
	switch {
	case t.Connect < 0:
		return errors.New("connect must not be negative")
	case t.ResponseHeader < 0:
		return errors.New("response_header must not be negative")
	}
	return nil
}

// checkListener reports a problem with l, given the names and addresses of the
// listeners before it and the names of the upstreams.
func checkListener(l Listener, names map[string]bool, addresses map[string]string, upstreams map[string]bool) error {
	switch {
	case l.Name == "":
		return errors.New("empty name")
	case names[l.Name]:
		return errors.New("duplicate name")
	}
	if _, _, err := net.SplitHostPort(l.Address); err != nil {
		return fmt.Errorf("address %q: %w", l.Address, err)
	}
	if other, ok := addresses[socketAddress(l.Address)]; ok {
		return fmt.Errorf("address %q already used by listener %q", l.Address, other)
	}
	if err := checkMode(l); err != nil {
		return err
	}
	if err := checkHooks(l.Hooks); err != nil {
		return err
	}
	if len(l.Hosts) == 0 {
		return errors.New("no hosts")
	}
	hostNames := make(map[string]bool)
	domains := make(map[string]string)
	for i, h := range l.Hosts {
		if err := checkHost(h, hostNames, domains, upstreams); err != nil {
			return fmt.Errorf("host %s: %w", label(h.Name, i), err)
		}
		hostNames[h.Name] = true
	}
	return nil
}

// checkMode reports a problem with how l accepts connections: TLS, bump,
// CONNECT and the PROXY protocol.
func checkMode(l Listener) error {
	for i, cert := range l.TLS {
		if cert.CertFile == "" || cert.KeyFile == "" {
			return fmt.Errorf("tls %d: cert_file and key_file are required", i)
		}
	}
	if l.Bump != nil {
		switch {
		case len(l.TLS) > 0:
			return errors.New("bump and tls are mutually exclusive")
		case l.Bump.CADir == "":
			return errors.New("bump: ca_dir is required")
		}
	}
	if l.Connect {
		switch {
		case len(l.TLS) > 0:
			return errors.New("connect and tls are mutually exclusive")
		case l.ProxyProtocol:
			return errors.New("connect and proxy_protocol are mutually exclusive")
		case !loopback(l.Address):
			return errors.New("connect: address must be loopback")
		}
	}
	if l.ProxyProtocol && !loopback(l.Address) {
		return errors.New("proxy_protocol: address must be loopback") // the header is trusted as sent
	}
	return nil
}

// checkHooks reports a problem with a listener's hooks list.
func checkHooks(hooks []Hook) error {
	names := make(map[string]bool)
	for i, h := range hooks {
		switch {
		case h.Name == "":
			return fmt.Errorf("hook %d: empty name", i)
		case names[h.Name]:
			return fmt.Errorf("hook %d: duplicate name %q", i, h.Name)
		}
		names[h.Name] = true
	}
	return nil
}

// checkHost reports a problem with h, given the names of the hosts before it,
// the host each domain before it belongs to, and the names of the upstreams.
func checkHost(h Host, names map[string]bool, domains map[string]string, upstreams map[string]bool) error {
	switch {
	case h.Name == "":
		return errors.New("empty name")
	case names[h.Name]:
		return errors.New("duplicate name")
	case len(h.Domains) == 0:
		return errors.New("no domains")
	}
	for _, d := range h.Domains {
		switch {
		case d == "":
			return errors.New("empty domain")
		case d != strings.ToLower(d):
			return fmt.Errorf("domain %q must be lowercase", d)
		case strings.Contains(d, ":"):
			return fmt.Errorf("domain %q must not have a port", d)
		}
		if other, ok := domains[d]; ok {
			return fmt.Errorf("domain %q already used by host %q", d, other)
		}
		domains[d] = h.Name
	}
	if len(h.Routes) == 0 {
		return errors.New("no routes")
	}
	for i, r := range h.Routes {
		if err := checkRoute(r, h.Routes[:i], upstreams); err != nil {
			return fmt.Errorf("route %q: %w", r.Prefix, err)
		}
	}
	return nil
}

// checkRoute reports a problem with r, given the routes before it in its host,
// which must not leave it unreachable.
func checkRoute(r Route, earlier []Route, upstreams map[string]bool) error {
	switch {
	case !strings.HasPrefix(r.Prefix, "/"):
		return errors.New(`prefix must start with "/"`)
	case r.Prefix != "/" && strings.HasSuffix(r.Prefix, "/"):
		return errors.New(`prefix must not end with "/"`)
	case !upstreams[r.Upstream]:
		return fmt.Errorf("unknown upstream %q", r.Upstream)
	}
	for _, m := range r.Methods {
		switch {
		case m == "":
			return errors.New("empty method")
		case m != strings.ToUpper(m):
			return fmt.Errorf("method %q must be uppercase", m)
		}
	}
	for i, h := range r.Headers {
		if err := checkHeaderName(h.Name); err != nil {
			return fmt.Errorf("header %d: %w", i, err)
		}
	}
	for _, e := range earlier {
		if Covers(e.Prefix, r.Prefix) && acceptsAll(e, r) {
			return fmt.Errorf("unreachable, covered by %q", e.Prefix)
		}
	}
	return nil
}

// acceptsAll reports whether e accepts every request r does. That holds when e
// allows all of r's methods, or any method, and r requires each header e requires.
func acceptsAll(e, r Route) bool {
	if len(e.Methods) > 0 && (len(r.Methods) == 0 || !subset(r.Methods, e.Methods)) {
		return false
	}
	for _, eh := range e.Headers {
		if !slices.ContainsFunc(r.Headers, func(rh HeaderMatch) bool { return rh.implies(eh) }) {
			return false
		}
	}
	return true
}

// subset reports whether every element of a is in b.
func subset(a, b []string) bool {
	return !slices.ContainsFunc(a, func(s string) bool { return !slices.Contains(b, s) })
}

// checkHeaderName reports a problem with a header name. It rejects names that
// could never match a request header, which would silently disable the
// protection they were configured for.
func checkHeaderName(name string) error {
	switch {
	case name == "":
		return errors.New("empty name")
	case strings.ContainsAny(name, " \t:"):
		return fmt.Errorf("invalid name %q", name)
	}
	return nil
}

// checkAdmin reports a problem with a, given the listener name at each socket
// address. The admin endpoint must be on loopback, because its stats name every
// host and upstream, and must not share a listener's address.
func checkAdmin(a Admin, listeners map[string]string) error {
	if _, _, err := net.SplitHostPort(a.Address); err != nil {
		return fmt.Errorf("address %q: %w", a.Address, err)
	}
	if !loopback(a.Address) {
		return errors.New("address must be loopback")
	}
	if l, ok := listeners[socketAddress(a.Address)]; ok {
		return fmt.Errorf("address %q already used by listener %q", a.Address, l)
	}
	return nil
}

// loopback reports whether the host:port addr is on a loopback interface.
func loopback(addr string) bool {
	host, _, _ := net.SplitHostPort(addr)
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

// socketAddress returns the host:port addr with every spelling of "all
// interfaces" written the same way, so two spellings of one socket compare equal.
func socketAddress(addr string) string {
	host, port, _ := net.SplitHostPort(addr)
	switch host {
	case "", "0.0.0.0", "::":
		host = ""
	}
	return net.JoinHostPort(host, port)
}
