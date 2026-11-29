package proxy

import (
	"fmt"
	"net"
	"net/http"
	"strings"
)

// viaPseudonym names this proxy in the Via header (RFC 9110 §7.6.3).
const viaPseudonym = "go-reverse-proxy"

// keepTrailersAndUpgrade restores in out the two hop-by-hop headers a proxy
// forwards, taking them from the client's headers in. It sets "TE: trailers" when
// the client accepts trailers, and Connection and Upgrade when the client asks
// for a protocol upgrade (RFC 9110 §7.8).
func keepTrailersAndUpgrade(out, in http.Header) {
	if hasToken(in["Te"], "trailers") {
		out.Set("Te", "trailers")
	}
	if upgrade := upgradeType(in); upgrade != "" {
		out.Set("Connection", "Upgrade")
		out.Set("Upgrade", upgrade)
	}
}

// addForwardedHeaders adds the headers that tell the upstream about the client
// and this proxy. It appends to X-Forwarded-For and Via, and replaces any
// X-Forwarded-Host and X-Forwarded-Proto the client sent. It also sets an empty
// User-Agent when the client sent none.
func addForwardedHeaders(r *http.Request) {
	hdr := r.Header
	if ip, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		appendList(hdr, "X-Forwarded-For", ip)
	}
	hdr.Set("X-Forwarded-Host", r.Host)
	proto := "http"
	if r.TLS != nil {
		proto = "https"
	}
	hdr.Set("X-Forwarded-Proto", proto)
	appendList(hdr, "Via", via(r.ProtoMajor, r.ProtoMinor))

	if _, ok := hdr["User-Agent"]; !ok {
		hdr.Set("User-Agent", "") // an empty value stops Transport adding Go-http-client
	}
}

// rewriteResponseHeader removes the hop-by-hop headers and Alt-Svc from
// res.Header, copies what is left to dst, and appends this proxy to Via.
func rewriteResponseHeader(dst http.Header, res *http.Response) {
	removeHopByHopHeaders(res.Header)
	// Alt-Svc advertises the upstream's protocols and ports (RFC 7838). Forwarded
	// to clients, it would make them try HTTP/3 over UDP at an address that does
	// not serve it.
	res.Header.Del("Alt-Svc")
	for k, vs := range res.Header {
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
	appendList(dst, "Via", via(res.ProtoMajor, res.ProtoMinor))
}

// hopByHopHeaders lists the headers that apply to a single connection and so
// are not forwarded (RFC 9110 §7.6.1).
var hopByHopHeaders = []string{
	"Connection",
	"Proxy-Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Te",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
}

// removeHopByHopHeaders deletes from hdr the hop-by-hop headers and every header
// the Connection header names.
func removeHopByHopHeaders(hdr http.Header) {
	for _, line := range hdr["Connection"] {
		for name := range strings.SplitSeq(line, ",") {
			hdr.Del(strings.TrimSpace(name))
		}
	}
	for _, name := range hopByHopHeaders {
		hdr.Del(name)
	}
}

// hasToken reports whether the comma-separated lines contain token, ignoring case.
func hasToken(lines []string, token string) bool {
	for _, line := range lines {
		for t := range strings.SplitSeq(line, ",") {
			if strings.EqualFold(strings.TrimSpace(t), token) {
				return true
			}
		}
	}
	return false
}

// appendList appends value to the comma-separated list in hdr's name header,
// joining any existing lines into one.
func appendList(hdr http.Header, name, value string) {
	if prior := hdr[name]; len(prior) > 0 {
		value = strings.Join(prior, ", ") + ", " + value
	}
	hdr.Set(name, value)
}

// via returns this proxy's Via entry for a message of the given HTTP version.
// HTTP/2 and later are named by their major version alone.
func via(major, minor int) string {
	if major >= 2 {
		return fmt.Sprintf("%d %s", major, viaPseudonym)
	}
	return fmt.Sprintf("%d.%d %s", major, minor, viaPseudonym)
}
