package upstream

import (
	"net/http"
	"sync/atomic"
	"time"
)

// Health tunes passive health checking. An endpoint that cannot be reached
// MaxFailures times in a row is skipped for EjectDuration. A zero field takes its
// default.
type Health struct {
	MaxFailures   int
	EjectDuration time.Duration
}

// Defaults for zero Health fields.
const (
	defaultMaxFailures   = 1
	defaultEjectDuration = 10 * time.Second
)

// member is an endpoint in a pool, with its health.
type member struct {
	*Endpoint
	failures     atomic.Int32
	ejectedUntil atomic.Int64 // end of ejection in Unix nanoseconds, healthy once passed
}

// record counts the outcome of an attempt on m and ejects m after MaxFailures
// consecutive failures to reach it. A response, whatever its status, resets the
// count. An error on a request whose context has ended, such as one the client
// cancelled, says nothing about the endpoint and is not counted.
func (p *Pool) record(m *member, r *http.Request, err error) {
	switch {
	case err == nil:
		m.failures.Store(0)
	case r.Context().Err() == nil:
		if m.failures.Add(1) >= int32(p.health.MaxFailures) {
			m.failures.Store(0)
			m.ejectedUntil.Store(p.now().Add(p.health.EjectDuration).UnixNano())
		}
	}
}
