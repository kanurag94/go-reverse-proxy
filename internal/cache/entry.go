package cache

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"
)

// entry is what the cache holds for one key (RFC 9111 §2). It holds the stored
// responses, one per variant when they vary, and the variants whose last response
// was uncacheable. An entry is never modified once stored. Changes build a new one.
type entry struct {
	varyOn     []string             // request headers the responses vary on, sorted; nil if they don't
	variants   map[string]*response // by variantKey
	hitForMiss map[string]time.Time // by variantKey, the time until which that variant is fetched without waiting on others
}

// withVariant returns a copy of e that stores resp for requests like req. If resp
// varies on other headers than e's responses do, e's responses are dropped.
func (e *entry) withVariant(resp *response, req http.Header) *entry {
	varyOn := varyNames(resp.header)
	n := e.copyFor(varyOn)
	variant := variantKey(varyOn, req)
	n.variants[variant] = resp
	delete(n.hitForMiss, variant)
	return n
}

// withHitForMiss returns a copy of e that marks the variant of requests like req
// hit-for-miss until until, in place of any response stored for it. hdr is the
// header of the uncacheable response, whose Vary names the variant.
func (e *entry) withHitForMiss(hdr, req http.Header, until time.Time) *entry {
	varyOn := varyNames(hdr)
	n := e.copyFor(varyOn)
	variant := variantKey(varyOn, req)
	n.hitForMiss[variant] = until
	delete(n.variants, variant)
	return n
}

// withoutVariant returns a copy of e with nothing stored for requests like req,
// or nil if nothing would be left, so that the store drops the key.
func (e *entry) withoutVariant(req http.Header) *entry {
	if e == nil {
		return nil
	}
	n := e.copyFor(e.varyOn)
	variant := variantKey(e.varyOn, req)
	delete(n.variants, variant)
	delete(n.hitForMiss, variant)
	if len(n.variants) == 0 && len(n.hitForMiss) == 0 {
		return nil
	}
	return n
}

// copyFor returns a new entry for responses that vary on varyOn. It keeps e's
// variants and hit-for-miss marks if they vary the same way, and starts empty
// otherwise. e may be nil.
func (e *entry) copyFor(varyOn []string) *entry {
	n := &entry{varyOn: varyOn, variants: make(map[string]*response), hitForMiss: make(map[string]time.Time)}
	if e != nil && slices.Equal(e.varyOn, varyOn) {
		maps.Copy(n.variants, e.variants)
		maps.Copy(n.hitForMiss, e.hitForMiss)
	}
	return n
}

// size returns an estimate of the bytes e and its key take.
func (e *entry) size(key string) int64 {
	n := int64(len(key))
	for _, name := range e.varyOn {
		n += int64(len(name))
	}
	for variant, resp := range e.variants {
		n += int64(len(variant)) + resp.size()
	}
	for variant := range e.hitForMiss {
		n += int64(len(variant))
	}
	return n
}

// variantKey returns the name of the variant that a request with header req
// selects, given the request headers varyOn that responses vary on. It returns ""
// when varyOn is empty.
func variantKey(varyOn []string, req http.Header) string {
	var b strings.Builder
	for _, name := range varyOn {
		values := req.Values(name)
		if name == "Accept-Encoding" {
			values = codings(values)
		}
		fmt.Fprintf(&b, "%s=%q\n", name, values)
	}
	return b.String()
}

// codings returns the content codings an Accept-Encoding header lists, lowercase
// and sorted, so that "gzip, br" and "br,gzip" select the same variant. Codings
// are case-insensitive and their order carries no preference (RFC 9110 §12.5.3).
func codings(lines []string) []string {
	var list []string
	for _, line := range lines {
		for coding := range strings.SplitSeq(line, ",") {
			if coding = strings.ToLower(strings.ReplaceAll(coding, " ", "")); coding != "" {
				list = append(list, coding)
			}
		}
	}
	slices.Sort(list)
	return list
}

// response is one stored response, with the quantities of RFC 9111 §4.2.3 that
// its age is computed from.
type response struct {
	status      int
	header      http.Header
	body        []byte
	requestTime time.Time     // when the request that fetched or last revalidated it was sent
	ageValue    time.Duration // its Age header then
	lifetime    time.Duration // its freshness lifetime (§4.2.1)

	staleWhileRevalidate time.Duration // how long past its lifetime it may be served while revalidated (RFC 5861 §3)
	staleIfError         time.Duration // how long past its lifetime it may stand in for an upstream failure (§4)
}

// newResponse returns the response with status, header hdr and body, fetched
// or revalidated by a request sent at requestTime.
func newResponse(status int, hdr http.Header, body []byte, requestTime time.Time) *response {
	cc := parseCacheControl(hdr.Values("Cache-Control"))
	return &response{
		status:               status,
		header:               hdr,
		body:                 body,
		requestTime:          requestTime,
		ageValue:             ageValue(hdr),
		lifetime:             lifetime(cc, hdr, requestTime),
		staleWhileRevalidate: staleWindow(cc, cc.staleWhileRevalidate),
		staleIfError:         staleWindow(cc, cc.staleIfError),
	}
}

// age returns how old resp is at now. It is the Age resp had when fetched plus
// the time since its request was sent, which never under-reports (RFC 9111 §4.2.3).
func (resp *response) age(now time.Time) time.Duration {
	return resp.ageValue + now.Sub(resp.requestTime)
}

// fresh reports whether resp may still be served without asking the upstream.
func (resp *response) fresh(now time.Time) bool {
	return resp.age(now) < resp.lifetime
}

// ttl returns how long resp stays fresh after now. It is negative once resp is stale.
func (resp *response) ttl(now time.Time) time.Duration {
	return resp.lifetime - resp.age(now)
}

// staleFor returns how long past its lifetime resp is at now.
func (resp *response) staleFor(now time.Time) time.Duration {
	return resp.age(now) - resp.lifetime
}

// withinStaleWhileRevalidate reports whether resp, stale at now, may still be
// served while it is revalidated in the background.
func (resp *response) withinStaleWhileRevalidate(now time.Time) bool {
	return resp.staleFor(now) < resp.staleWhileRevalidate
}

// withinStaleIfError reports whether resp, stale at now, may still be served
// when the upstream fails.
func (resp *response) withinStaleIfError(now time.Time) bool {
	return resp.staleFor(now) < resp.staleIfError
}

// freshen returns resp as revalidated at now by a 304 with header header304
// (RFC 9111 §4.3.4). The 304's fields replace resp's, except Content-Length,
// which describes the 304 itself. The age restarts from the 304's Age.
func (resp *response) freshen(header304 http.Header, now time.Time) *response {
	hdr := resp.header.Clone()
	hdr.Del("Age")
	for name, values := range header304 {
		if name != "Content-Length" {
			hdr[name] = slices.Clone(values)
		}
	}
	return newResponse(resp.status, hdr, resp.body, now)
}

// size returns an estimate of the bytes resp takes.
func (resp *response) size() int64 {
	n := len(resp.body)
	for name, values := range resp.header {
		n += len(name)
		for _, v := range values {
			n += len(v)
		}
	}
	return int64(n)
}
