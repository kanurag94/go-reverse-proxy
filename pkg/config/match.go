package config

import (
	"net/http"
	"slices"
	"strings"
)

// Covers reports whether prefix matches path on a segment boundary: "/v1"
// covers "/v1" and "/v1/chat", but not "/v10".
func Covers(prefix, path string) bool {
	return prefix == "/" || path == prefix || strings.HasPrefix(path, prefix+"/")
}

// Matches reports whether header satisfies m, as described on HeaderMatch.
func (m HeaderMatch) Matches(header http.Header) bool {
	values := header.Values(m.Name)
	if m.Value == "" {
		return len(values) > 0
	}
	return slices.Contains(values, m.Value)
}

// implies reports whether every request that satisfies m also satisfies o.
func (m HeaderMatch) implies(o HeaderMatch) bool {
	return http.CanonicalHeaderKey(m.Name) == http.CanonicalHeaderKey(o.Name) && (o.Value == "" || o.Value == m.Value)
}
