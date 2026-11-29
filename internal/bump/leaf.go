package bump

import (
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	leafLifetime = 24 * time.Hour
	renewBefore  = time.Hour // mint a new leaf once the cached one is this close to expiry
)

// NextProtos is the ALPN list a bumped connection offers, in order of preference.
var NextProtos = []string{"h2", "http/1.1"}

// TLSConfig returns a config that terminates TLS for the names bumps reports,
// minting a leaf for each. Any other name fails the handshake. ALPN offers
// NextProtos, and a client offering none of them is refused, as crypto/tls does
// when no protocol is shared.
func (c *CA) TLSConfig(bumps func(name string) bool) *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		NextProtos: slices.Clone(NextProtos),
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			name := ServerName(hello.ServerName)
			if name == "" || !bumps(name) {
				return nil, fmt.Errorf("bump: %q is not a configured name", hello.ServerName)
			}
			return c.leaf(name)
		},
	}
}

// ServerName returns the SNI value s normalized for matching, in lower case and
// without a trailing dot.
func ServerName(s string) string {
	return strings.ToLower(strings.TrimSuffix(s, "."))
}

// leaf returns name's cached certificate while it is fresh, and mints a new one
// otherwise. It returns an error if minting fails. Minting holds the lock, which
// is acceptable because it takes about a millisecond and names are few.
func (c *CA) leaf(name string) (*tls.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cert := c.leaves[name]; cert != nil && c.now().Before(cert.Leaf.NotAfter.Add(-renewBefore)) {
		return cert, nil
	}
	cert, err := c.mint(name)
	if err != nil {
		return nil, err
	}
	c.leaves[name] = cert
	return cert, nil
}

// mint signs a leaf for name. The CA is the root clients trust, so the leaf alone
// is the whole chain.
func (c *CA) mint(name string) (*tls.Certificate, error) {
	der, err := x509.CreateCertificate(rand.Reader, leafTemplate(name, c.now()), c.cert, &c.leafKey.PublicKey, c.key)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: c.leafKey, Leaf: leaf}, nil
}

// leafTemplate returns the template for a server certificate for name alone,
// valid for leafLifetime from now.
func leafTemplate(name string, now time.Time) *x509.Certificate {
	return &x509.Certificate{
		SerialNumber: serial(),
		Subject:      pkix.Name{CommonName: name},
		DNSNames:     []string{name},
		NotBefore:    now.Add(-backdate),
		NotAfter:     now.Add(leafLifetime),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
}
