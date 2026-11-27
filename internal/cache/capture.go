package cache

import (
	"bytes"
	"maps"
	"net/http"
	"strconv"
	"time"
)

// capture passes a response through to the client and keeps a copy of it
// for the store, for as long as the response can still be stored.
type capture struct {
	http.ResponseWriter
	cacheStatus string
	freshness   func(code int, h http.Header) (time.Duration, bool) // nil: never store
	onGiveUp    func()                                              // called once the response cannot be stored
	limit       int64

	// While a stale copy may answer the client instead, pending holds the
	// response headers until the status shows who answers. When standsIn says
	// the copy does (our own 304, or an upstream failure it may cover), nothing
	// of the response reaches the client.
	pending  http.Header
	standsIn func(code int) bool
	stoodIn  bool

	code    int
	header  http.Header   // the response headers before ours were added
	fresh   time.Duration // how long the copy stays fresh
	keep    bool          // false once the response cannot be stored
	refused bool          // its own headers said it may not be stored
	body    bytes.Buffer
}

func (c *capture) Header() http.Header {
	if c.pending != nil {
		return c.pending
	}
	return c.ResponseWriter.Header()
}

func (c *capture) WriteHeader(code int) {
	if c.pending != nil {
		h := c.pending
		c.pending = nil
		if c.standsIn(code) {
			c.code, c.header, c.stoodIn = code, h, true
			return
		}
		maps.Copy(c.ResponseWriter.Header(), h)
	}
	if c.stoodIn {
		return
	}
	if c.code == 0 {
		c.code = code
		c.header = c.Header().Clone()
		if c.freshness != nil {
			c.fresh, c.keep = c.freshness(code, c.header)
			c.refused = !c.keep
		}
		if !c.keep {
			c.giveUp()
		}
		c.Header().Add("Cache-Status", c.cacheStatus)
	}
	c.ResponseWriter.WriteHeader(code)
}

// implicitHeader sends the 200 that net/http would, if WriteHeader has not been called.
func (c *capture) implicitHeader() {
	if c.code == 0 {
		c.WriteHeader(http.StatusOK)
	}
}

func (c *capture) Write(b []byte) (int, error) {
	c.implicitHeader()
	if c.stoodIn {
		return len(b), nil // the stale copy answers; nothing of this reaches the client
	}
	n, err := c.ResponseWriter.Write(b)
	if c.keep {
		if err != nil || int64(c.body.Len()+n) > c.limit {
			c.giveUp() // the client did not get it all, or it is too big
		} else {
			c.body.Write(b[:n])
		}
	}
	return n, err
}

// giveUp drops the copy for good and tells anyone waiting on this response.
func (c *capture) giveUp() {
	c.keep, c.body = false, bytes.Buffer{}
	if c.onGiveUp != nil {
		c.onGiveUp()
	}
}

// FlushError makes a flush before the first write still pass through WriteHeader.
func (c *capture) FlushError() error {
	c.implicitHeader()
	if c.stoodIn {
		return nil
	}
	return http.NewResponseController(c.ResponseWriter).Flush()
}

func (c *capture) Unwrap() http.ResponseWriter { return c.ResponseWriter }

// entry returns the captured response ready to store, or nil if it must not be.
// req is the request it answered, whose Vary values the entry keeps.
func (c *capture) entry(now time.Time, req http.Header) *entry {
	if !c.keep || !lengthMatches(c.header, c.body.Len()) {
		return nil
	}
	return &entry{
		status: c.code, header: c.header, body: c.body.Bytes(),
		storedAt: now, freshFor: c.fresh, initialAge: initialAge(c.header),
		vary: varyValues(varyNames(c.header), req),
	}
}

func lengthMatches(h http.Header, n int) bool {
	cl := h.Get("Content-Length")
	return cl == "" || cl == strconv.Itoa(n)
}
