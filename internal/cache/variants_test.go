package cache

import (
	"net/http"
	"testing"
	"time"
)

// byLanguage varies on Accept-Language and answers in it, with an ETag naming it.
func byLanguage(w http.ResponseWriter, r *http.Request) {
	lang := r.Header.Get("Accept-Language")
	if r.Header.Get("If-None-Match") == `"`+lang+`"` {
		w.Header().Set("Cache-Control", "max-age=60")
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Vary", "Accept-Language")
	w.Header().Set("ETag", `"`+lang+`"`)
	cacheable("lang="+lang)(w, r)
}

func TestVariantsAreKeptSideBySide(t *testing.T) {
	h, _, calls := setup(t, byLanguage)
	do(h, http.MethodGet, "/a", "Accept-Language", "en")
	do(h, http.MethodGet, "/a", "Accept-Language", "fr")
	do(h, http.MethodGet, "/a")

	for _, lang := range []string{"en", "fr", ""} {
		var kv []string
		if lang != "" {
			kv = []string{"Accept-Language", lang}
		}
		rec := do(h, http.MethodGet, "/a", kv...)
		if rec.Body.String() != "lang="+lang || cacheStatus(rec) != "go-reverse-proxy; hit; ttl=60" {
			t.Errorf("%q: got %q, Cache-Status %q; want its own copy from the store", lang, rec.Body, cacheStatus(rec))
		}
	}
	if calls.Load() != 3 {
		t.Errorf("upstream called %d times; want 3, once per variant", calls.Load())
	}
}

func TestVaryOnSeveralHeaders(t *testing.T) {
	h, _, calls := setup(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Vary", "Accept-Language, Accept-Encoding")
		cacheable(r.Header.Get("Accept-Language")+"/"+r.Header.Get("Accept-Encoding"))(w, r)
	})
	combos := [][]string{
		{"Accept-Language", "en", "Accept-Encoding", "gzip"},
		{"Accept-Language", "en", "Accept-Encoding", "br"},
		{"Accept-Language", "fr", "Accept-Encoding", "gzip"},
	}
	for _, kv := range combos {
		do(h, http.MethodGet, "/a", kv...)
	}
	for _, kv := range combos {
		if rec := do(h, http.MethodGet, "/a", kv...); rec.Body.String() != kv[1]+"/"+kv[3] {
			t.Errorf("%v: got %q", kv, rec.Body)
		}
	}
	if calls.Load() != 3 {
		t.Errorf("upstream called %d times; want 3, once per combination", calls.Load())
	}
}

func TestVariantsAreRevalidatedSeparately(t *testing.T) {
	var sent []string
	h, clk, _ := setup(t, func(w http.ResponseWriter, r *http.Request) {
		sent = append(sent, r.Header.Get("If-None-Match"))
		byLanguage(w, r)
	})
	do(h, http.MethodGet, "/a", "Accept-Language", "en")
	do(h, http.MethodGet, "/a", "Accept-Language", "fr")
	clk.add(60 * time.Second)

	fr := do(h, http.MethodGet, "/a", "Accept-Language", "fr")
	frAgain := do(h, http.MethodGet, "/a", "Accept-Language", "fr")
	en := do(h, http.MethodGet, "/a", "Accept-Language", "en")
	if sent[2] != `"fr"` || fr.Body.String() != "lang=fr" || cacheStatus(frAgain) != "go-reverse-proxy; hit; ttl=60" {
		t.Errorf("revalidated with %q, got %q, then Cache-Status %q; want fr's own validator, its body, then a hit",
			sent[2], fr.Body, cacheStatus(frAgain))
	}
	if cacheStatus(en) != "go-reverse-proxy; fwd=stale; fwd-status=304" {
		t.Errorf("en Cache-Status %q; want en still stale on its own, then revalidated", cacheStatus(en))
	}
}

func TestResponseThatStopsVaryingReplacesItsVariants(t *testing.T) {
	varies := true
	h, clk, calls := setup(t, func(w http.ResponseWriter, r *http.Request) {
		if varies {
			byLanguage(w, r)
			return
		}
		cacheable("one for all")(w, r)
	})
	do(h, http.MethodGet, "/a", "Accept-Language", "en")
	do(h, http.MethodGet, "/a", "Accept-Language", "fr")
	clk.add(60 * time.Second)
	varies = false
	do(h, http.MethodGet, "/a", "Accept-Language", "en")

	rec := do(h, http.MethodGet, "/a", "Accept-Language", "fr")
	if rec.Body.String() != "one for all" || calls.Load() != 3 {
		t.Errorf("fr got %q after %d calls; want the one response that no longer varies", rec.Body, calls.Load())
	}
}

func TestInvalidationRemovesEveryVariant(t *testing.T) {
	h, _, calls := setup(t, byLanguage)
	do(h, http.MethodGet, "/a", "Accept-Language", "en")
	do(h, http.MethodGet, "/a", "Accept-Language", "fr")
	do(h, http.MethodPost, "/a")

	en := do(h, http.MethodGet, "/a", "Accept-Language", "en")
	fr := do(h, http.MethodGet, "/a", "Accept-Language", "fr")
	if cacheStatus(en) != "go-reverse-proxy; fwd=uri-miss" || cacheStatus(fr) != "go-reverse-proxy; fwd=vary-miss" || calls.Load() != 5 {
		t.Errorf("Cache-Status %q, %q after %d calls; want both fetched again after the POST",
			cacheStatus(en), cacheStatus(fr), calls.Load())
	}
}

func TestVariantNoLongerStorableIsDroppedAlone(t *testing.T) {
	h, clk, _ := setup(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") != "" {
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusNotModified)
			return
		}
		byLanguage(w, r)
	})
	do(h, http.MethodGet, "/a", "Accept-Language", "en")
	clk.add(60 * time.Second)
	do(h, http.MethodGet, "/a", "Accept-Language", "fr") // a fresh copy for fr
	do(h, http.MethodGet, "/a", "Accept-Language", "en") // en revalidated: no longer storable

	en := do(h, http.MethodGet, "/a", "Accept-Language", "en")
	fr := do(h, http.MethodGet, "/a", "Accept-Language", "fr")
	if cacheStatus(en) != "go-reverse-proxy; fwd=vary-miss" || cacheStatus(fr) != "go-reverse-proxy; hit; ttl=60" {
		t.Errorf("Cache-Status %q for en, %q for fr; want only en's copy gone", cacheStatus(en), cacheStatus(fr))
	}
}

func TestUncacheableVariantDoesNotHideOthers(t *testing.T) {
	h, _, _ := setup(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Vary", "Cookie")
		cacheable("hello")(w, r) // with a Cookie it is one user's, so not stored
	})
	do(h, http.MethodGet, "/a")
	do(h, http.MethodGet, "/a", "Cookie", "session=1")

	anon := do(h, http.MethodGet, "/a")
	user := do(h, http.MethodGet, "/a", "Cookie", "session=1")
	if cacheStatus(anon) != "go-reverse-proxy; hit; ttl=60" || cacheStatus(user) != "go-reverse-proxy; fwd=uri-miss; detail=uncacheable" {
		t.Errorf("Cache-Status %q for the shared copy, %q for the user's; want a hit, and only the user's marked",
			cacheStatus(anon), cacheStatus(user))
	}
}

func TestChangedVaryReplacesTheIndex(t *testing.T) {
	on := "Accept-Language"
	h, clk, calls := setup(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Vary", on)
		cacheable("by "+on)(w, r)
	})
	do(h, http.MethodGet, "/a", "Accept-Language", "en", "Accept-Encoding", "gzip")
	clk.add(60 * time.Second)
	on = "Accept-Encoding"
	do(h, http.MethodGet, "/a", "Accept-Language", "en", "Accept-Encoding", "gzip")

	rec := do(h, http.MethodGet, "/a", "Accept-Language", "fr", "Accept-Encoding", "gzip")
	if rec.Body.String() != "by Accept-Encoding" || calls.Load() != 2 {
		t.Errorf("got %q after %d calls; want the copy for gzip: the language no longer matters", rec.Body, calls.Load())
	}
}

func TestVariantIsRefreshedInBackground(t *testing.T) {
	h, clk, calls := setup(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Vary", "Accept-Language")
		cacheableFor("max-age=60, stale-while-revalidate=30")(w, r)
	})
	do(h, http.MethodGet, "/a", "Accept-Language", "en")
	clk.add(70 * time.Second)
	do(h, http.MethodGet, "/a", "Accept-Language", "en")

	eventually(t, "the variant to be refreshed", func() bool {
		return cacheStatus(do(h, http.MethodGet, "/a", "Accept-Language", "en")) == "go-reverse-proxy; hit; ttl=60"
	})
	if calls.Load() != 2 {
		t.Errorf("upstream called %d times; want 2", calls.Load())
	}
}

func TestVaryOrderDoesNotMatter(t *testing.T) {
	order := "Accept-Language, Accept-Encoding"
	h, _, calls := setup(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Vary", order)
		cacheable(r.Header.Get("Accept-Language"))(w, r)
	})
	do(h, http.MethodGet, "/a", "Accept-Language", "en")
	order = "accept-encoding,accept-language"
	do(h, http.MethodGet, "/a", "Accept-Language", "fr")

	if rec := do(h, http.MethodGet, "/a", "Accept-Language", "en"); rec.Body.String() != "en" || calls.Load() != 2 {
		t.Errorf("got %q after %d calls; want en still stored: the same headers in another order", rec.Body, calls.Load())
	}
}

func TestChangedVaryDropsTheOldVariants(t *testing.T) {
	on := "Accept-Language"
	h, clk, _ := setup(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Vary", on)
		cacheable("by "+on)(w, r)
	})
	do(h, http.MethodGet, "/a", "Accept-Language", "en")
	do(h, http.MethodGet, "/a", "Accept-Language", "fr")
	clk.add(60 * time.Second)
	on = "Accept-Encoding"
	do(h, http.MethodGet, "/a", "Accept-Language", "en")

	if e := h.store.get(key); len(e.variants) != 1 {
		t.Errorf("%d variants stored; want 1: copies that vary on the old headers can never be found again", len(e.variants))
	}
}

func TestAcceptEncodingSpellingsShareAVariant(t *testing.T) {
	h, _, calls := setup(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Vary", "Accept-Encoding")
		cacheable("encoded")(w, r)
	})
	for _, ae := range []string{"gzip, br", "br,gzip", "BR, GZIP"} {
		do(h, http.MethodGet, "/a", "Accept-Encoding", ae)
	}
	do(h, http.MethodGet, "/a", "Accept-Encoding", "gzip")

	if calls.Load() != 2 {
		t.Errorf("upstream called %d times; want 2: the same encodings in any order or case are one variant, gzip alone another", calls.Load())
	}
}
