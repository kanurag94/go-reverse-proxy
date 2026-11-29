package cache

import (
	"context"
	"sync"
	"sync/atomic"
)

// group lets concurrent requests for one key share a single upstream fetch.
type group struct {
	mu       sync.Mutex
	inflight map[string]*flight
}

// flight is one upstream fetch that other requests for the same key wait on.
type flight struct {
	group   *group
	key     string
	done    chan struct{}
	once    sync.Once
	waiters atomic.Int32 // how many requests wait on it, read only by tests
}

// join returns the flight under way for key and false. If there is none, it
// starts one and returns it and true, and the caller leads it and must release it.
func (g *group) join(key string) (f *flight, leader bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if f, ok := g.inflight[key]; ok {
		f.waiters.Add(1)
		return f, false
	}
	return g.add(key), true
}

// start starts a flight for key and returns it and true. If one is already under
// way, it returns nil and false.
func (g *group) start(key string) (f *flight, started bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, ok := g.inflight[key]; ok {
		return nil, false
	}
	return g.add(key), true
}

// add records and returns a new flight for key. The caller must hold g.mu.
func (g *group) add(key string) *flight {
	f := &flight{group: g, key: key, done: make(chan struct{})}
	g.inflight[key] = f
	return f
}

// release ends the flight and lets its waiters go. It does nothing on a nil
// flight or after the first call.
func (f *flight) release() {
	if f == nil {
		return
	}
	f.once.Do(func() {
		f.group.mu.Lock()
		delete(f.group.inflight, f.key)
		f.group.mu.Unlock()
		close(f.done)
	})
}

// wait blocks until the flight ends or ctx, the waiting request's context, is done.
func (f *flight) wait(ctx context.Context) {
	select {
	case <-f.done:
	case <-ctx.Done():
	}
}
