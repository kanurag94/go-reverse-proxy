package proxy

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
)

// statusClientClosedRequest is nginx's status for a client that left before the
// response. The client never sees it, but logs and metrics do, and it keeps such
// requests out of 5xx alerts.
const statusClientClosedRequest = 499

// writeError logs why the request to the upstream failed and sends the client
// the matching error status, with only the status text as the body.
func writeError(w http.ResponseWriter, r *http.Request, err error) {
	status := errorStatus(r, err)
	slog.WarnContext(r.Context(), "upstream request failed",
		"method", r.Method, "host", r.Host, "path", r.URL.EscapedPath(), "status", status, "err", err)
	http.Error(w, http.StatusText(status), status)
}

// errorStatus returns the status for an upstream request that failed with err.
// It returns 499 when the client left, 504 on a timeout, and 502 otherwise.
func errorStatus(r *http.Request, err error) int {
	var ne net.Error
	switch {
	case errors.Is(r.Context().Err(), context.Canceled):
		return statusClientClosedRequest
	case errors.As(err, &ne) && ne.Timeout():
		return http.StatusGatewayTimeout
	default:
		return http.StatusBadGateway
	}
}
