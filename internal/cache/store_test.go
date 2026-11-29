package cache

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// stored returns an entry holding one response with body, which does not vary.
func stored(body string) *entry {
	return (*entry)(nil).withVariant(&response{status: http.StatusOK, header: http.Header{}, body: []byte(body)}, http.Header{})
}

// set makes e key's entry in s.
func set(s *Store, key string, e *entry) {
	s.update(key, func(*entry) *entry { return e })
}

func TestEntrySize(t *testing.T) {
	resp := &response{header: http.Header{"Content-Type": {"text/plain"}}, body: []byte("hello")}
	e := (*entry)(nil).withVariant(resp, http.Header{})
	if got, want := e.size("key"), int64(len("key")+len("hello")+len("Content-Type")+len("text/plain")); got != want {
		t.Errorf("size = %d, want %d", got, want)
	}
}

func TestStoreGetUpdate(t *testing.T) {
	s := NewStore(1000, 1000)
	e := stored("hello")
	set(s, "a", e)
	if got := s.get("a"); got != e {
		t.Errorf("get(a) = %v, want the stored entry", got)
	}
	if got := s.get("missing"); got != nil {
		t.Errorf("get(missing) = %v, want nil", got)
	}
}

func TestStoreUpdateSeesTheCurrentEntry(t *testing.T) {
	s := NewStore(1000, 1000)
	first := stored("first")
	set(s, "a", first)
	var seen *entry
	s.update("a", func(old *entry) *entry { seen = old; return nil })

	if seen != first || s.get("a") != nil || s.used != 0 {
		t.Errorf("change saw %v, then present %v, used %d; want the current entry, then none", seen, s.get("a") != nil, s.used)
	}
}

func TestStoreEvictsLeastRecentlyUsed(t *testing.T) {
	s := NewStore(303, 303) // room for three 101-byte entries (1-byte key + 100-byte body)
	body := strings.Repeat("x", 100)
	for _, k := range []string{"a", "b", "c"} {
		set(s, k, stored(body))
	}
	s.get("a")
	set(s, "d", stored(body))

	for k, want := range map[string]bool{"a": true, "b": false, "c": true, "d": true} {
		if got := s.get(k) != nil; got != want {
			t.Errorf("%s present = %v, want %v", k, got, want)
		}
	}
	if s.used != 303 || s.evictions != 1 {
		t.Errorf("used = %d, evictions = %d; want 303, 1", s.used, s.evictions)
	}
}

func TestStoreReplaceUpdatesSize(t *testing.T) {
	s := NewStore(1000, 1000)
	set(s, "a", stored(strings.Repeat("x", 100)))
	set(s, "a", stored(strings.Repeat("x", 50)))
	if s.used != 51 || s.lru.Len() != 1 || s.evictions != 0 {
		t.Errorf("used = %d, entries = %d, evictions = %d; want 51, 1, 0", s.used, s.lru.Len(), s.evictions)
	}
}

func TestStoreDropsAnEntryLargerThanTheStore(t *testing.T) {
	s := NewStore(100, 100)
	set(s, "small", stored("x"))
	set(s, "big", stored("old"))
	set(s, "big", stored(strings.Repeat("x", 200)))

	if s.get("big") != nil || s.get("small") == nil {
		t.Error("an entry larger than the store must leave its key empty and evict nothing")
	}
}

func TestStoreObjectLimitCappedByTotal(t *testing.T) {
	if got := NewStore(100, 1000).objectLimit(); got != 100 {
		t.Errorf("objectLimit = %d, want 100: no response may be larger than the whole store", got)
	}
}

func TestStoreDelete(t *testing.T) {
	s := NewStore(1000, 1000)
	set(s, "a", stored("hello"))
	s.delete("a")
	s.delete("missing")
	if s.get("a") != nil || s.used != 0 {
		t.Errorf("after delete: present = %v, used = %d", s.get("a") != nil, s.used)
	}
}

func TestStoreConcurrentUse(t *testing.T) {
	s := NewStore(2000, 500)
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for i := range 1000 {
				key := strconv.Itoa((g*7 + i) % 20)
				switch i % 3 {
				case 0:
					set(s, key, stored(strings.Repeat("x", i%300)))
				case 1:
					if e := s.get(key); e != nil {
						_ = len(e.variants)
					}
				case 2:
					s.delete(key)
				}
			}
		})
	}
	wg.Wait()

	var sum int64
	for el := s.lru.Front(); el != nil; el = el.Next() {
		sum += el.Value.(*item).size
	}
	if sum != s.used || s.used > s.max || len(s.entries) != s.lru.Len() {
		t.Errorf("inconsistent store: sum %d, used %d, max %d, map %d, list %d",
			sum, s.used, s.max, len(s.entries), s.lru.Len())
	}
}

func TestWithoutVariantOnNoEntry(t *testing.T) {
	if got := (*entry)(nil).withoutVariant(http.Header{}); got != nil {
		t.Errorf("withoutVariant on no entry = %v, want nil: there is nothing to keep", got)
	}
}

func TestEntrySizeCountsVariantKeys(t *testing.T) {
	resp := &response{header: http.Header{"Vary": {"Accept-Language"}}, body: []byte("hello")}
	req := http.Header{"Accept-Language": {"fr"}}
	e := (*entry)(nil).withVariant(resp, req)
	want := int64(len("key")) + int64(len("Accept-Language")) + int64(len(variantKey(e.varyOn, req))) + resp.size()
	if got := e.size("key"); got != want {
		t.Errorf("size = %d, want %d", got, want)
	}
}

func TestStoreResizeEvictsToFit(t *testing.T) {
	s := NewStore(1000, 1000)
	set(s, "a", stored(strings.Repeat("a", 300)))
	set(s, "b", stored(strings.Repeat("b", 300)))
	s.Resize(400, 100)
	if s.get("a") != nil || s.get("b") == nil || s.used > 400 {
		t.Errorf("after shrinking: a present %v, b present %v, used %d; want only b", s.get("a") != nil, s.get("b") != nil, s.used)
	}
	if got := s.objectLimit(); got != 100 {
		t.Errorf("objectLimit = %d, want 100", got)
	}
	if got := s.Stats().Evictions; got != 1 {
		t.Errorf("evictions = %d, want 1", got)
	}
}
