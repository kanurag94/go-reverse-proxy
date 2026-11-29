// Package filterchain runs requests through plugin filters. It loads a
// listener's plugins and calls their filters around each request. The first
// status a handler writes is taken as final, so the proxy never forwards a 1xx
// response.
package filterchain

import (
	"bytes"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"sync"

	"github.com/kanurag94/go-reverse-proxy/pkg/hook"
)

// New wraps next so that each request passes through a filter from each
// factory. It returns next when there are no factories. Most callers use
// Chain.Handler. New is for factories that are already created.
func New(next http.Handler, factories ...hook.FilterFactory) http.Handler {
	if len(factories) == 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s := newStream(w, r, factories)
		if s == nil {
			next.ServeHTTP(w, r)
			return
		}
		s.serve(next)
	})
}

// stream holds one request's filters and implements hook.Handle.
type stream struct {
	w           http.ResponseWriter
	r           *http.Request
	filters     []hook.Filter
	mu          sync.Mutex // serializes filter calls across the handler and transport goroutines
	replied     bool       // a filter sent a local reply
	headersSent bool       // the response headers went to the client
	streaming   bool       // a streaming request body callback is running on the transport's goroutine
}

// newStream creates a filter for r from each factory. It returns nil when
// every factory skipped the request.
func newStream(w http.ResponseWriter, r *http.Request, factories []hook.FilterFactory) *stream {
	s := &stream{w: w, r: r}
	for _, factory := range factories {
		if filter := factory.Create(s); filter != nil {
			s.filters = append(s.filters, filter)
		}
	}
	if len(s.filters) == 0 {
		return nil
	}
	return s
}

// serve passes the request through the filters to next, and next's response
// back through them in reverse, unless a filter replies first.
func (s *stream) serve(next http.Handler) {
	defer s.complete() // runs even if next panics to abort the response
	noBody := s.r.Body == nil || s.r.Body == http.NoBody
	buffer := s.requestHeaders(noBody)
	if s.replied {
		return
	}
	switch {
	case noBody:
	case buffer:
		if !s.bufferRequest() {
			return
		}
	default:
		s.streamRequest()
	}
	rw := &responseWriter{ResponseWriter: s.w, s: s}
	next.ServeHTTP(rw, s.r)
	rw.finish()
}

// requestHeaders passes the request headers through the filters in order,
// stopping at the first that replies. It reports whether any filter asked for
// the body to be buffered.
func (s *stream) requestHeaders(endOfStream bool) (buffer bool) {
	for _, filter := range s.filters {
		var filterStatus hook.Status
		s.call(func() { filterStatus = filter.OnRequestHeaders(s.r.Header, endOfStream) })
		if s.replied {
			return false
		}
		buffer = buffer || filterStatus == hook.StopAndBuffer
	}
	return buffer
}

// bufferRequest reads the whole body, passes it through the filters in one call
// and forwards the result with its length. It returns false if the request was
// answered instead, either by a filter, with 400 when the body cannot be read,
// or with 413 when it exceeds hook.MaxBufferedBody.
func (s *stream) bufferRequest() bool {
	body, err := io.ReadAll(io.LimitReader(s.r.Body, hook.MaxBufferedBody+1))
	switch {
	case err != nil:
		s.SendLocalReply(http.StatusBadRequest, nil, nil)
		return false
	case len(body) > hook.MaxBufferedBody:
		s.SendLocalReply(http.StatusRequestEntityTooLarge, nil, nil)
		return false
	}
	for _, filter := range s.filters {
		s.call(func() { body = filter.OnRequestBody(body, true) })
		if s.replied {
			return false
		}
	}
	s.r.Body = io.NopCloser(bytes.NewReader(body))
	s.r.ContentLength, s.r.TransferEncoding = int64(len(body)), nil
	s.r.Header.Set("Content-Length", strconv.Itoa(len(body)))
	return true
}

// streamRequest makes the request body pass through the filters as next reads it.
func (s *stream) streamRequest() {
	if s.r.Header.Get("Content-Length") == "" {
		// A filter dropped Content-Length to change the body's length, so the
		// body is sent chunked.
		s.r.ContentLength = -1
	}
	s.r.Body = &requestBody{ReadCloser: s.r.Body, s: s}
}

// complete tells the filters, in reverse, that the stream has ended.
func (s *stream) complete() {
	for _, filter := range slices.Backward(s.filters) {
		s.call(filter.OnStreamComplete)
	}
}

// call runs fn holding s's lock. It serializes filter calls, because the
// request body is read on the transport's goroutine while the handler's runs.
func (s *stream) call(fn func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn()
}

// Request returns the request the filters see.
func (s *stream) Request() *http.Request { return s.r }

// SendLocalReply answers the client with status, headers and body in place of
// the upstream. It does nothing once a reply or the response headers were sent,
// or while a streaming request body callback runs.
func (s *stream) SendLocalReply(status int, headers http.Header, body []byte) {
	// Check streaming first. A streaming body callback runs on the transport's
	// goroutine while the handler may be writing the response, so replied and
	// headersSent are not safe to read there.
	if s.streaming || s.replied || s.headersSent {
		return
	}
	s.replied = true
	hdr := s.w.Header()
	clear(hdr)
	maps.Copy(hdr, headers)
	s.w.WriteHeader(status)
	s.w.Write(body)
}

// requestBody passes the request body through the filters in order.
type requestBody struct {
	io.ReadCloser
	s       *stream
	pending []byte
	eof     bool
}

// Read reads from the underlying body and returns what the filters made of it.
// At the end of the body it calls the filters once more with endOfStream set.
func (b *requestBody) Read(p []byte) (int, error) {
	for len(b.pending) == 0 {
		if b.eof {
			return 0, io.EOF
		}
		n, err := b.ReadCloser.Read(p)
		if n > 0 {
			b.pending = append(b.pending, b.filterBody(p[:n], false)...)
		}
		if err == io.EOF {
			b.eof = true
			b.pending = append(b.pending, b.filterBody(nil, true)...)
		} else if err != nil {
			return 0, err
		}
	}
	n := copy(p, b.pending)
	b.pending = b.pending[n:]
	return n, nil
}

// filterBody passes chunk through the filters in order and returns the result.
func (b *requestBody) filterBody(chunk []byte, endOfStream bool) []byte {
	for _, filter := range b.s.filters {
		b.s.call(func() {
			b.s.streaming = true
			chunk = filter.OnRequestBody(chunk, endOfStream)
			b.s.streaming = false
		})
	}
	return chunk
}

// responseWriter passes the response through the filters in reverse. A stale
// Content-Length cannot corrupt the response, because net/http rejects writes
// past it and closes the connection when fewer bytes arrive.
type responseWriter struct {
	http.ResponseWriter
	s           *stream
	wroteHeader bool
	noBody      bool
	buffering   bool
	tooLarge    bool
	status      int
	buffered    []byte
}

// WriteHeader passes the response headers through the filters, then sends them
// unless a filter replied or asked for the body to be buffered. Only the first
// call has an effect.
func (w *responseWriter) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	w.noBody = w.Header().Get("Content-Length") == "0" || bodyless(w.s.r.Method, status)
	for _, filter := range slices.Backward(w.s.filters) {
		var filterStatus hook.Status
		w.s.call(func() { filterStatus = filter.OnResponseHeaders(status, w.Header(), w.noBody) })
		if w.s.replied {
			return
		}
		w.buffering = w.buffering || filterStatus == hook.StopAndBuffer
	}
	if w.buffering {
		w.status = status
		return
	}
	w.s.headersSent = true
	w.ResponseWriter.WriteHeader(status)
}

// Write passes b through the filters and sends the result. It buffers b instead
// when a filter asked for the body to be buffered, and discards it once a filter
// has replied. It reports len(b) written unless the client write fails.
func (w *responseWriter) Write(b []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	switch {
	case w.s.replied:
	case w.buffering:
		if len(w.buffered)+len(b) > hook.MaxBufferedBody {
			w.tooLarge = true
		} else if !w.tooLarge {
			w.buffered = append(w.buffered, b...)
		}
	default:
		if _, err := w.ResponseWriter.Write(w.filterBody(b, false)); err != nil {
			return 0, err
		}
	}
	return len(b), nil
}

// filterBody passes chunk through the filters in reverse and returns the result.
func (w *responseWriter) filterBody(chunk []byte, endOfStream bool) []byte {
	for _, filter := range slices.Backward(w.s.filters) {
		w.s.call(func() { chunk = filter.OnResponseBody(chunk, endOfStream) })
	}
	return chunk
}

// finish ends the response once next returns. It sends the buffered body, or
// calls the filters with endOfStream set and sends what they return.
func (w *responseWriter) finish() {
	w.WriteHeader(http.StatusOK)
	switch {
	case w.s.replied:
	case w.buffering:
		w.sendBuffered()
	case !w.noBody:
		if tail := w.filterBody(nil, true); len(tail) > 0 {
			w.ResponseWriter.Write(tail)
		}
	}
}

// sendBuffered passes the buffered body through the filters in one call and sends
// the response with its new length, unless a filter replies. It answers 502 when
// the body exceeded hook.MaxBufferedBody.
func (w *responseWriter) sendBuffered() {
	if w.tooLarge {
		w.s.SendLocalReply(http.StatusBadGateway, nil, nil)
		return
	}
	body := w.buffered
	if !w.noBody { // a response without a body keeps the Content-Length it has, if any
		body = w.filterBody(body, true)
		if w.s.replied {
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	}
	w.s.headersSent = true
	w.ResponseWriter.WriteHeader(w.status)
	w.ResponseWriter.Write(body)
}

// bodyless reports whether a response with status, to a request with method,
// has no body (RFC 9110 §6.4.1, §9.3.2).
func bodyless(method string, status int) bool {
	return method == http.MethodHead || status == http.StatusNoContent || status == http.StatusNotModified || status < 200
}

// FlushError flushes the response, except while it is held for buffering. A
// flush before any header was written sends the headers through the filters first.
func (w *responseWriter) FlushError() error {
	w.WriteHeader(http.StatusOK)
	if w.buffering {
		return nil
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

// Unwrap lets http.ResponseController reach Flush and Hijack.
func (w *responseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
