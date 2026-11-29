package cache

import (
	"fmt"
	"time"
)

// cacheID names this cache in Cache-Status headers (RFC 9211).
const cacheID = "go-reverse-proxy"

// lookupResult is what the store holds for a request.
type lookupResult int

// The lookup results, from nothing found to a response that may be served.
const (
	lookupURIMiss    lookupResult = iota // nothing for the key, and the zero value so that nothing is served by mistake
	lookupVaryMiss                       // responses for the key, but none for this variant
	lookupHitForMiss                     // a mark that this variant's last response could not be stored
	lookupStale                          // a response that must be revalidated first
	lookupFresh                          // a response that may be served as is
)

// fwd returns why a request that found l goes to the upstream.
func (l lookupResult) fwd() fwdReason {
	switch l {
	case lookupStale:
		return fwdStale
	case lookupVaryMiss:
		return fwdVaryMiss
	case lookupHitForMiss:
		return fwdHitForMiss
	}
	return fwdURIMiss
}

// fwdReason is why a request goes to the upstream, as Cache-Status's fwd
// parameter names it (RFC 9211 §2.2).
type fwdReason string

// The reasons a request goes to the upstream.
const (
	fwdBypass     fwdReason = "bypass"                       // it may never be served from a cache
	fwdRequest    fwdReason = "request"                      // its client asked for a new response
	fwdURIMiss    fwdReason = "uri-miss"                     // nothing is stored for it
	fwdVaryMiss   fwdReason = "vary-miss"                    // nothing is stored for its variant
	fwdStale      fwdReason = "stale"                        // what is stored must be revalidated
	fwdHitForMiss fwdReason = "uri-miss; detail=uncacheable" // its last response could not be stored
)

// outcome returns what to count for a request forwarded for f.
func (f fwdReason) outcome() outcome {
	if f == fwdHitForMiss {
		return outcomeHitForMiss
	}
	return outcome(f)
}

// outcome is what happened to a request, or to its response, as counted in Stats.
type outcome string

// The outcomes counted in Stats. A forwarded request is counted under the
// outcome of its fwdReason, so most fwdReason values are outcomes too.
const (
	outcomeHit                     outcome = "hit"                    // served fresh from the store
	outcomeStaleWhileRevalidate    outcome = "stale-while-revalidate" // served stale while revalidated in the background
	outcomeRevalidated             outcome = "revalidated"            // served from the store after a 304
	outcomeStaleIfError            outcome = "stale-if-error"         // served stale because the upstream failed
	outcomeHitForMiss              outcome = "uncacheable"            // forwarded without waiting, as its last response could not be stored
	outcomeRevalidatedInBackground outcome = "refresh"                // a background revalidation, not a request
	outcomeStored                  outcome = "stored"                 // a response stored, not a request
	outcomeCoalesced               outcome = "coalesced"              // a request that waited on another's fetch
)

// hitStatus returns the Cache-Status of a response served from the store with
// ttl of freshness left, which is negative when the response is stale.
func hitStatus(ttl time.Duration) string {
	return fmt.Sprintf("%s; hit; ttl=%d", cacheID, int(ttl.Seconds()))
}

// fwdStatus returns the Cache-Status of a request forwarded for reason, with the
// status the upstream answered, or 0 to leave it out.
func fwdStatus(reason fwdReason, upstreamStatus int) string {
	if upstreamStatus == 0 {
		return fmt.Sprintf("%s; fwd=%s", cacheID, reason)
	}
	return fmt.Sprintf("%s; fwd=%s; fwd-status=%d", cacheID, reason, upstreamStatus)
}
