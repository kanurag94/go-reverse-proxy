package upstream

import (
	"io"
	"net/http"
	"sync"
	"sync/atomic"
)

// defaultAttempts is how many attempts a request gets when none is configured,
// which is the first attempt and one retry.
const defaultAttempts = 2

// retryable reports whether r may be sent again after an attempt failed. It never
// may once the client has left. A request with a body may be retried only while
// the upstream has seen none of it. One without a body may be retried if it was
// not sent, or after it was sent if the method is idempotent.
func retryable(r *http.Request, body *sharedBody, sent bool) bool {
	switch {
	case r.Context().Err() != nil:
		return false
	case body != nil:
		return !sent && body.bytesRead.Load() == 0
	default:
		return !sent || idempotent(r.Method)
	}
}

// idempotent reports whether method is idempotent (RFC 9110 §9.2.2).
func idempotent(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace, http.MethodPut, http.MethodDelete:
		return true
	}
	return false
}

// sharedBody is a request body that every attempt of the request reads in turn,
// each through an attemptBody of its own. It counts the bytes read, because a body
// nobody has read can still be sent again.
type sharedBody struct {
	client    io.ReadCloser
	bytesRead atomic.Int64
}

// newSharedBody returns a sharedBody around body, or nil if there is no body.
func newSharedBody(body io.ReadCloser) *sharedBody {
	if body == nil || body == http.NoBody {
		return nil
	}
	return &sharedBody{client: body}
}

// Read reads from the client's body and counts the bytes read.
func (b *sharedBody) Read(p []byte) (int, error) {
	n, err := b.client.Read(p)
	b.bytesRead.Add(int64(n))
	return n, err
}

// forAttempt returns the body one attempt sends, or nil if the request has none.
func (b *sharedBody) forAttempt() *attemptBody {
	if b == nil {
		return nil
	}
	return &attemptBody{sharedBody: b}
}

// attemptBody is one attempt's view of a sharedBody. A transport closes the body
// it sent once it is done with it, as http.RoundTripper requires. For a failed
// attempt, that Close leaves the client's body open for the next attempt. For the
// attempt that got the response, it closes the client's body.
type attemptBody struct {
	*sharedBody
	mu     sync.Mutex
	closed bool // the attempt's transport is done with the body
	won    bool // the attempt got the response
}

// Close notes that the attempt's transport is done with the body, and closes the
// client's body if this attempt got the response.
func (a *attemptBody) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.closed = true
	if a.won {
		return a.client.Close()
	}
	return nil
}

// win marks a's attempt as the one that got the response. The client's body is
// then closed when a's transport is done with it, or at once if it already is.
// win does nothing on a nil a.
func (a *attemptBody) win() {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.won = true
	if a.closed {
		a.client.Close()
	}
}
