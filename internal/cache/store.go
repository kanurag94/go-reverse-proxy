package cache

import (
	"container/list"
	"sync"
)

// Store holds cache entries in memory, up to a total size in bytes, evicting the
// least recently used first. One Store is shared by every Handler and outlives
// config reloads.
type Store struct {
	mu        sync.Mutex
	max       int64 // the most bytes all entries may take together
	maxObject int64 // the largest response body, in bytes, worth keeping a copy of
	used      int64
	entries   map[string]*list.Element // by key, each element holding an *item
	lru       *list.List               // front is the most recently used
	evictions uint64

	statsMu sync.Mutex
	counts  map[string]Counts // by upstream
}

// item is one key's place in the store.
type item struct {
	key   string
	entry *entry
	size  int64
}

// NewStore returns a Store that holds up to maxBytes, keeping no response whose
// body is larger than maxObjectBytes.
func NewStore(maxBytes, maxObjectBytes int64) *Store {
	return &Store{
		max:       maxBytes,
		maxObject: min(maxObjectBytes, maxBytes),
		entries:   make(map[string]*list.Element),
		lru:       list.New(),
		counts:    make(map[string]Counts),
	}
}

// get returns key's entry and marks it recently used. It returns nil if key has
// no entry. The entry may be read after get returns, because entries are never
// modified once stored.
func (s *Store) get(key string) *entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	el, ok := s.entries[key]
	if !ok {
		return nil
	}
	s.lru.MoveToFront(el)
	return el.Value.(*item).entry
}

// update replaces key's entry with what change returns when given the current
// entry, or nil if there is none. It then evicts the least recently used entries
// until everything fits.
// A nil result removes the key, and so does one larger than the whole store.
// change runs under the store's lock and must not modify the entry it is given.
func (s *Store) update(key string, change func(old *entry) *entry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var old *entry
	el, ok := s.entries[key]
	if ok {
		old = el.Value.(*item).entry
		s.remove(el)
	}
	e := change(old)
	if e == nil {
		return
	}
	size := e.size(key)
	if size > s.max {
		return
	}
	s.entries[key] = s.lru.PushFront(&item{key: key, entry: e, size: size})
	s.used += size
	s.evict() // stops before the new item, which fits on its own
}

// Resize changes the store's sizes, as NewStore takes them, and evicts the least
// recently used entries until the rest fit.
func (s *Store) Resize(maxBytes, maxObjectBytes int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.max, s.maxObject = maxBytes, min(maxObjectBytes, maxBytes)
	s.evict()
}

// delete removes key's entry, if any.
func (s *Store) delete(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if el, ok := s.entries[key]; ok {
		s.remove(el)
	}
}

// objectLimit returns the largest response body, in bytes, worth keeping a copy of.
func (s *Store) objectLimit() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.maxObject
}

// evict removes the least recently used entries until the rest fit. The caller
// must hold s.mu.
func (s *Store) evict() {
	for s.used > s.max {
		s.remove(s.lru.Back())
		s.evictions++
	}
}

// remove takes el out of the store. The caller must hold s.mu.
func (s *Store) remove(el *list.Element) {
	it := s.lru.Remove(el).(*item)
	delete(s.entries, it.key)
	s.used -= it.size
}
