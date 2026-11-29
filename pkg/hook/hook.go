// Package hook is the plugin interface of the proxy, in the style of Envoy's HTTP
// filters. A plugin registers a ConfigFactory under a name; each listener whose
// config lists that name in its hooks gets a FilterFactory from it, which creates
// a Filter for every request.
package hook

import "net/http"

// MaxBufferedBody is the largest body, in bytes, that StopAndBuffer holds. A
// request body over it is answered 413, a response body over it 502.
const MaxBufferedBody = 32 << 20

// Status is what a headers callback returns.
type Status int

const (
	// Continue streams the message's body through the filters as it arrives.
	Continue Status = iota
	// StopAndBuffer holds the message until its whole body has arrived, then
	// passes it to every filter in one body call with endOfStream true. Every
	// filter's headers callback still runs. Any filter returning it buffers the
	// message for all of them, and the chain then sets Content-Length itself. A
	// message without a body (endOfStream was true in the headers callback) gets
	// no body call and keeps its Content-Length.
	StopAndBuffer
)

// ConfigFactory is a registered plugin.
type ConfigFactory interface {
	// Create returns the plugin's FilterFactory for one listener, given the
	// listener's name and the hook's config from the listener's hooks list, as
	// raw JSON (nil if none). It is called when the listener's config is loaded
	// or reloaded. An error rejects that config.
	Create(listener string, config []byte) (FilterFactory, error)
}

// FilterFactory creates the plugin's filters for one listener's config.
type FilterFactory interface {
	// Create returns the filter for one request, or nil to leave the request
	// alone. It is called concurrently, once per request.
	Create(h Handle) Filter
	// OnDestroy is called once, when the config the factory was created for
	// stops being served because a reload replaced or rejected it or the proxy
	// stopped. Requests already in flight may still use its filters.
	OnDestroy()
}

// Filter processes one request and its response. Its methods are never called
// concurrently. Request callbacks run in the order of the listener's hooks list.
// Response callbacks and OnStreamComplete run in reverse order.
type Filter interface {
	// OnRequestHeaders is called with the request headers, which the filter may
	// edit in place. endOfStream is true if the request has no body. A filter
	// that changes the body's length must remove Content-Length here, unless the
	// body is buffered.
	OnRequestHeaders(headers http.Header, endOfStream bool) Status

	// OnRequestBody is called with each chunk of the request body and returns
	// the bytes to pass to the next filter. It may return the chunk, a changed
	// chunk, or nil to pass nothing now and return what it kept in a later call.
	// Chunks may be empty and are valid only during the call. The last call has
	// endOfStream true.
	OnRequestBody(body []byte, endOfStream bool) []byte

	// OnResponseHeaders is called with the response's status and headers, which
	// the filter may edit in place. endOfStream is true if the response has no body.
	OnResponseHeaders(status int, headers http.Header, endOfStream bool) Status

	// OnResponseBody is called with each chunk of the response body, as
	// OnRequestBody is with the request's.
	OnResponseBody(body []byte, endOfStream bool) []byte

	// OnStreamComplete is called last, once the response is done or abandoned,
	// even if the handler panicked.
	OnStreamComplete()
}

// Handle is what a filter can do with its request.
type Handle interface {
	// Request returns the request. Its headers are those OnRequestHeaders sees;
	// its body belongs to the chain, and a filter must not read it.
	Request() *http.Request

	// SendLocalReply answers the client with status, headers and body instead of
	// the upstream. headers and body may be nil. Later filters are skipped. Call
	// it from a headers callback, or from a body callback after StopAndBuffer.
	// It has no effect from a streaming request body callback, after the
	// response headers are sent, or after a first reply.
	SendLocalReply(status int, headers http.Header, body []byte)
}

// PassThroughFilter implements every Filter method by passing the message on
// unchanged. Embed it to implement only the callbacks a filter needs.
type PassThroughFilter struct{}

// OnRequestHeaders returns Continue.
func (PassThroughFilter) OnRequestHeaders(http.Header, bool) Status { return Continue }

// OnRequestBody passes the chunk on unchanged.
func (PassThroughFilter) OnRequestBody(b []byte, _ bool) []byte { return b }

// OnResponseHeaders returns Continue.
func (PassThroughFilter) OnResponseHeaders(int, http.Header, bool) Status { return Continue }

// OnResponseBody passes the chunk on unchanged.
func (PassThroughFilter) OnResponseBody(b []byte, _ bool) []byte { return b }

// OnStreamComplete does nothing.
func (PassThroughFilter) OnStreamComplete() {}
