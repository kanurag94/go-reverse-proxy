package server

import (
	"crypto/tls"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"

	"github.com/kanurag94/go-reverse-proxy/internal/bump"
	"github.com/kanurag94/go-reverse-proxy/internal/connect"
	"github.com/kanurag94/go-reverse-proxy/internal/intercept"
	"github.com/kanurag94/go-reverse-proxy/internal/proxyproto"
	"github.com/kanurag94/go-reverse-proxy/pkg/config"
)

// socketsFor returns the sockets listener l's server accepts connections from,
// built on l's socket ln, and the handler that serves them, built on h. ln is
// wrapped to read the PROXY protocol if l asks for it, then to terminate TLS or
// to bump the server names that bumps reports. A CONNECT listener serves ln and
// the listener of the tunnels it opens, with a handler that also answers CONNECT.
func socketsFor(l config.Listener, ln net.Listener, h http.Handler, bumps func(name string) bool) ([]net.Listener, http.Handler, error) {
	ca, err := loadCA(l)
	if err != nil {
		return nil, nil, err
	}
	if l.ProxyProtocol {
		ln = proxyproto.NewListener(ln)
	}
	switch {
	case l.Connect:
		tunnels := intercept.New(ca, bumps)
		return []net.Listener{ln, tunnels}, connect.Handler(h, tunnels), nil
	case ca != nil:
		return []net.Listener{intercept.NewListener(ln, ca, bumps)}, h, nil
	case len(l.TLS) > 0:
		tc, err := tlsConfig(l.TLS)
		if err != nil {
			return nil, nil, err
		}
		return []net.Listener{tls.NewListener(ln, tc)}, h, nil
	}
	return []net.Listener{ln}, h, nil
}

// newHTTPServer returns a server for h that speaks HTTP/1, h2 on TLS connections,
// and h2c.
func newHTTPServer(h http.Handler) *http.Server {
	p := new(http.Protocols)
	p.SetHTTP1(true)
	p.SetHTTP2(true)
	p.SetUnencryptedHTTP2(true)
	return &http.Server{Handler: h, ReadHeaderTimeout: readHeaderTimeout, Protocols: p}
}

// loadCA returns the CA that listener l bumps with, creating it on first use, or
// nil if l does not bump.
func loadCA(l config.Listener) (*bump.CA, error) {
	if l.BumpCADir() == "" {
		return nil, nil
	}
	ca, err := bump.LoadOrCreate(l.BumpCADir())
	if err != nil {
		return nil, fmt.Errorf("bump: %w", err)
	}
	slog.Info("bumping TLS; clients must trust the CA", "listener", l.Name, "ca", filepath.Join(l.BumpCADir(), "ca.pem"))
	return ca, nil
}

// tlsConfig returns the TLS config serving certs. With several, crypto/tls picks
// the one matching the client's SNI, falling back to the first.
func tlsConfig(certs []config.Cert) (*tls.Config, error) {
	tc := &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"h2", "http/1.1"}}
	for i, c := range certs {
		cert, err := tls.LoadX509KeyPair(c.CertFile, c.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("tls %d: %w", i, err)
		}
		tc.Certificates = append(tc.Certificates, cert)
	}
	return tc, nil
}
