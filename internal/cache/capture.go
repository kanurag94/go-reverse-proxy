package cache

import (
	"bytes"
	"maps"
	"net/http"
	"strconv"
	"time"
)

// capture passes the upstream's response through to the client and keeps a copy
// of it, for as long as it may be stored and fits.
type capture struct {
	http.ResponseWriter
	cacheStatus   string                               // added to the response
	checkStorable func(code int, hdr http.Header) bool // whether a response may be stored, or nil if none may
	limit         int64                                // the largest body, in bytes, worth a copy
	flight        *flight                              // released once no copy will be stored, or nil if nobody waits

	code     int
	header   http.Header // the response headers before Cache-Status was added
	storable bool        // the request and the response's headers allow storing it
	copying  bool        // a copy is still being kept
	body     bytes.Buffer
}

// WriteHeader records the response's status and headers, decides whether to keep
// a copy, and sends them on with Cache-Status added. Only the first call is
// recorded, as the final status, because the proxy behind it never sends a 1xx.
func (c *capture) WriteHeader(code int) {
	if c.code == 0 {
		c.code = code
		c.header = c.Header().Clone()
		c.storable = c.checkStorable != nil && c.checkStorable(code, c.header)
		c.copying = c.storable
		if !c.copying {
			c.flight.release() // nothing will be stored, so those waiting need not wait any longer
		}
		c.Header().Add("Cache-Status", c.cacheStatus)
	}
	c.ResponseWriter.WriteHeader(code)
}

// Write sends b to the client and adds it to the copy. The copy is dropped if
// the client did not get b or the copy would grow past limit.
func (c *capture) Write(b []byte) (int, error) {
	c.implicitHeader()
	n, err := c.ResponseWriter.Write(b)
	if c.copying {
		if err != nil || int64(c.body.Len()+n) > c.limit {
			c.stopCopying()
		} else {
			c.body.Write(b[:n])
		}
	}
	return n, err
}

// FlushError sends what has been written so far to the client.
func (c *capture) FlushError() error {
	c.implicitHeader()
	return http.NewResponseController(c.ResponseWriter).Flush()
}

// Unwrap returns the client's writer, for http.ResponseController.
func (c *capture) Unwrap() http.ResponseWriter { return c.ResponseWriter }

// implicitHeader records the 200 that net/http sends when a handler writes a body,
// or nothing at all, without calling WriteHeader.
func (c *capture) implicitHeader() {
	if c.code == 0 {
		c.WriteHeader(http.StatusOK)
	}
}

// stopCopying drops the copy for good and releases the requests waiting on it.
func (c *capture) stopCopying() {
	c.copying, c.body = false, bytes.Buffer{}
	c.flight.release()
}

// response returns the copy as a response fetched by a request sent at
// requestTime, or nil if it may not be stored or is incomplete.
func (c *capture) response(requestTime time.Time) *response {
	if !c.copying || !lengthMatches(c.header, c.body.Len()) {
		return nil
	}
	return newResponse(c.code, c.header, c.body.Bytes(), requestTime)
}

// lengthMatches reports whether a body of n bytes is all that header hdr
// announced. It reports true when hdr has no Content-Length.
func lengthMatches(hdr http.Header, n int) bool {
	cl := hdr.Get("Content-Length")
	return cl == "" || cl == strconv.Itoa(n)
}

// revalidationWriter stands between the upstream and the capture while a stored
// response is revalidated. It holds the upstream's headers back until the status
// shows who answers the client. If useStored says the stored response does,
// because the upstream confirmed it or failed while it may stand in, nothing of
// the upstream's response is passed on. Otherwise all of it is.
type revalidationWriter struct {
	next      *capture
	held      http.Header         // the upstream's headers, left as they were if the stored response answers
	useStored func(code int) bool // whether the stored response answers instead of a response with code
	ignored   http.Header         // headers set after the status when the stored response answers, sent nowhere

	decided    bool
	usedStored bool
	code       int // the upstream's status, once decided
}

// Header returns the header map the upstream writes into. That is the held map
// until the status is known, then the client's, or a map that is sent nowhere if
// the stored response answers.
func (rw *revalidationWriter) Header() http.Header {
	switch {
	case !rw.decided:
		return rw.held
	case rw.usedStored:
		return rw.ignored
	}
	return rw.next.Header()
}

// WriteHeader decides whether the stored response or the upstream's answers the
// client. If the stored one does, the upstream's response goes no further.
// Otherwise the held headers are passed on. Later calls are ignored, as net/http
// ignores them.
func (rw *revalidationWriter) WriteHeader(code int) {
	if rw.decided {
		return
	}
	rw.decided, rw.code = true, code
	if rw.useStored(code) {
		rw.usedStored, rw.ignored = true, make(http.Header)
		return
	}
	maps.Copy(rw.next.Header(), rw.held)
	rw.next.WriteHeader(code)
}

// Write passes b on, unless the stored response answers instead.
func (rw *revalidationWriter) Write(b []byte) (int, error) {
	rw.implicitHeader()
	if rw.usedStored {
		return len(b), nil
	}
	return rw.next.Write(b)
}

// FlushError flushes to the client, unless the stored response answers instead.
func (rw *revalidationWriter) FlushError() error {
	rw.implicitHeader()
	if rw.usedStored {
		return nil
	}
	return rw.next.FlushError()
}

// Unwrap returns the capture, for http.ResponseController.
func (rw *revalidationWriter) Unwrap() http.ResponseWriter { return rw.next }

// implicitHeader decides on a 200, as net/http would, if WriteHeader was not called.
func (rw *revalidationWriter) implicitHeader() {
	if !rw.decided {
		rw.WriteHeader(http.StatusOK)
	}
}
