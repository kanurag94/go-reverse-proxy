// Package upstream sends requests to the endpoints of one upstream cluster. It
// balances load over them, ejects the ones it cannot reach (passive health
// checking), retries a failed attempt on another endpoint when that is safe, and
// can follow DNS so that every address a hostname resolves to is an endpoint.
package upstream

import (
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"time"

	"github.com/kanurag94/go-reverse-proxy/pkg/config"
)

// Pool spreads requests over one upstream's endpoints, skipping those that recently
// could not be reached. With config.Failover it uses the first healthy endpoint in
// order, and any other policy rotates over the healthy ones. An attempt that
// cannot reach its endpoint is retried on another, up to attempts in all, when
// that is safe.
type Pool struct {
	configured []*Endpoint
	members    atomic.Pointer[[]*member] // replaced whole when DNS changes
	failover   bool
	health     Health
	attempts   int
	next       atomic.Uint64
	now        func() time.Time
}

// NewPool returns a pool over endpoints. Zero fields of health, and attempts of
// zero or less, take their defaults.
func NewPool(endpoints []*Endpoint, policy config.LBPolicy, health Health, attempts int) *Pool {
	if health.MaxFailures <= 0 {
		health.MaxFailures = defaultMaxFailures
	}
	if health.EjectDuration <= 0 {
		health.EjectDuration = defaultEjectDuration
	}
	if attempts <= 0 {
		attempts = defaultAttempts
	}
	p := &Pool{configured: endpoints, failover: policy == config.Failover, health: health, attempts: attempts, now: time.Now}
	p.Update(endpoints)
	return p
}

// RoundTrip sends r to an endpoint and returns its response, whatever the status.
// When the endpoint cannot be reached it tries another, each endpoint at most once
// and up to the pool's attempts in all, while retrying is safe. It returns the last
// attempt's error when no attempt got a response.
func (p *Pool) RoundTrip(r *http.Request) (*http.Response, error) {
	body := newSharedBody(r.Body)
	members := *p.members.Load() // one list for the whole request, even if DNS changes it
	attempts := min(p.attempts, len(members))
	tried := make(map[*member]bool, attempts)
	for attempt := 1; ; attempt++ {
		m := p.pick(members, tried)
		tried[m] = true
		current := body.forAttempt()
		res, sent, err := p.try(m, r, current)
		if err == nil {
			current.win()
			return res, nil
		}
		if attempt == attempts || !retryable(r, body, sent) {
			if body != nil {
				body.client.Close()
			}
			return nil, err
		}
		slog.WarnContext(r.Context(), "retrying upstream request",
			"method", r.Method, "path", r.URL.EscapedPath(), "endpoint", m.url.Host, "err", err)
	}
}

// try sends r to m, with body in place of r's own, and records the outcome in m's
// health. It returns m's response or error, and whether the upstream may have
// seen the request.
func (p *Pool) try(m *member, r *http.Request, body *attemptBody) (res *http.Response, sent bool, err error) {
	var wroteHeaders atomic.Bool
	attempt := r.WithContext(httptrace.WithClientTrace(r.Context(), &httptrace.ClientTrace{
		// Once the headers are written, the upstream may have seen the request.
		WroteHeaders: func() { wroteHeaders.Store(true) },
	}))
	if body != nil {
		attempt.Body = body
	}
	res, err = m.RoundTrip(attempt)
	p.record(m, r, err)
	return res, wroteHeaders.Load(), err
}

// pick chooses among the healthy endpoints this request has not tried yet. If none
// is healthy, it chooses among all untried ones, because trying an ejected
// endpoint is better than failing without an attempt.
func (p *Pool) pick(members []*member, tried map[*member]bool) *member {
	now := p.now().UnixNano()
	healthy, untried := make([]*member, 0, len(members)), make([]*member, 0, len(members))
	for _, m := range members {
		if tried[m] {
			continue
		}
		untried = append(untried, m)
		if m.ejectedUntil.Load() <= now {
			healthy = append(healthy, m)
		}
	}
	if len(healthy) == 0 {
		healthy = untried
	}
	if p.failover {
		return healthy[0]
	}
	return healthy[(p.next.Add(1)-1)%uint64(len(healthy))]
}

// Update replaces the pool's endpoints. An endpoint the pool already has keeps
// its member, and so its health. Dropped endpoints have their idle connections
// closed.
func (p *Pool) Update(endpoints []*Endpoint) {
	old := make(map[string]*member)
	if current := p.members.Load(); current != nil {
		for _, m := range *current {
			old[m.key()] = m
		}
	}
	members := make([]*member, len(endpoints))
	for i, e := range endpoints {
		if m, ok := old[e.key()]; ok {
			members[i] = m
			delete(old, e.key())
		} else {
			members[i] = &member{Endpoint: e}
		}
	}
	p.members.Store(&members)
	for _, m := range old {
		m.CloseIdleConnections()
	}
}

// CloseIdleConnections closes the idle connections of the configured endpoints
// and of every member.
func (p *Pool) CloseIdleConnections() {
	for _, e := range p.configured { // with DNS, members are per-address copies on transports of their own
		e.CloseIdleConnections()
	}
	for _, m := range *p.members.Load() {
		m.CloseIdleConnections()
	}
}
