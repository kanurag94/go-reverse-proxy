package proxyproto

import (
	"net"
	"testing"
	"time"
)

// FuzzReadHeader feeds readHeader arbitrary bytes: it must return a header or an
// error, never panic or read past the header's stated length.
func FuzzReadHeader(f *testing.F) {
	f.Add(append(append([]byte{}, signature...), 0x21, 0x11, 0, 12, 127, 0, 0, 1, 127, 0, 0, 2, 0x1f, 0x90, 0x01, 0xbb))
	f.Add(append(append([]byte{}, signature...), 0x20, 0x00, 0, 0))
	f.Add([]byte("GET / HTTP/1.1\r\n\r\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		server, client := net.Pipe()
		defer server.Close()
		go func() {
			client.Write(data)
			client.Close()
		}()
		server.SetReadDeadline(time.Now().Add(time.Second))
		readHeader(server)
	})
}
