package cache

import "maps"

// Stats is a snapshot of the store and of what the cache layers using it did.
type Stats struct {
	Entries   int               `json:"entries"` // vary indexes and uncacheable marks included
	Bytes     int64             `json:"bytes"`
	Evictions uint64            `json:"evictions"` // removed to make room
	Upstreams map[string]Counts `json:"upstreams"`
}

// Counts are an upstream's requests by outcome, named as in Cache-Status, plus
// "stored" (responses stored) and "coalesced" (requests that waited on another's fetch).
type Counts map[string]uint64

// count adds one to upstream's outcome.
func (s *Store) count(upstream, outcome string) {
	s.statsMu.Lock()
	defer s.statsMu.Unlock()
	c := s.counts[upstream]
	if c == nil {
		c = make(Counts)
		s.counts[upstream] = c
	}
	c[outcome]++
}

// Stats returns a copy of the store's figures, safe to keep and change.
func (s *Store) Stats() Stats {
	s.mu.Lock()
	st := Stats{Entries: len(s.items), Bytes: s.used, Evictions: s.evictions}
	s.mu.Unlock()

	s.statsMu.Lock()
	defer s.statsMu.Unlock()
	st.Upstreams = make(map[string]Counts, len(s.counts))
	for u, c := range s.counts {
		st.Upstreams[u] = maps.Clone(c)
	}
	return st
}
