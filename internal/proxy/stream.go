package proxy

import (
	"io"
	"mime"
	"net/http"
	"sync"
)

// copyBufferSize is the size of the buffer a response body is copied through.
const copyBufferSize = 32 << 10

// copyBuffers holds the buffers copyBody uses, so that a busy proxy does not
// allocate one for every response.
var copyBuffers = sync.Pool{New: func() any { return new([copyBufferSize]byte) }}

// copyBody copies res's body to w, flushing after each write when
// flushEachWrite says so. It stops when the client goes away. If reading the
// body fails, it aborts the response.
func copyBody(w http.ResponseWriter, res *http.Response) {
	rc := http.NewResponseController(w)
	flush := flushEachWrite(res)
	if flush {
		rc.Flush() // send the headers now, since the first event may be a long time coming
	}
	buf := copyBuffers.Get().(*[copyBufferSize]byte)
	defer copyBuffers.Put(buf) // also when the copy aborts
	for {
		n, err := res.Body.Read(buf[:])
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return // the client is gone
			}
			if flush {
				rc.Flush()
			}
		}
		if err == io.EOF {
			return
		}
		if err != nil {
			// Headers are sent, so a 502 is impossible. Abort, so the client
			// sees a broken response instead of a complete-looking one.
			panic(http.ErrAbortHandler)
		}
	}
}

// flushEachWrite reports whether each chunk of res's body must reach the client
// as soon as it arrives. That is so for server-sent events and for bodies of
// unknown length.
func flushEachWrite(res *http.Response) bool {
	ct, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type"))
	return ct == "text/event-stream" || res.ContentLength == -1
}
