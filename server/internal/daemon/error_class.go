package daemon

import (
	"context"
	"errors"
	"net"
	"net/url"
)

// classifyDaemonError maps an error to a fixed, low-cardinality class and,
// when the error is an HTTP response, its status code. Log sites use this
// instead of err.Error(): requestError.Error() embeds up to 4 KiB of server
// response body, which may contain credentials or task content.
// errorAttrs returns slog attributes that classify err without logging its
// text, keeping response bodies and task content out of logs.
func errorAttrs(err error) []any {
	return withError(err)
}

// withError appends errorAttrs to attrs so call sites can keep their own
// key/value pairs before the expansion of a single slog argument slice.
func withError(err error, attrs ...any) []any {
	class, status := classifyDaemonError(err)
	return append(attrs, "error_class", class, "http_status", status)
}

func classifyDaemonError(err error) (class string, httpStatus int) {
	if err == nil {
		return "", 0
	}
	var re *requestError
	if errors.As(err, &re) {
		return httpErrorClass(re.StatusCode), re.StatusCode
	}
	if errors.Is(err, errWSRPCUncertain) {
		return "ws_uncertain", 0
	}
	if errors.Is(err, errWSRPCUnavailable) {
		return "ws_unavailable", 0
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout", 0
	}
	if errors.Is(err, context.Canceled) {
		return "canceled", 0
	}
	var ne net.Error
	if errors.As(err, &ne) {
		if ne.Timeout() {
			return "network_timeout", 0
		}
		return "network", 0
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		return "network", 0
	}
	return "other", 0
}

func httpErrorClass(status int) string {
	switch {
	case status == 401 || status == 403:
		return "auth"
	case status == 404:
		return "not_found"
	case status == 409:
		return "conflict"
	case status == 429:
		return "rate_limited"
	case status >= 500:
		return "server_error"
	case status >= 400:
		return "client_error"
	case status > 0:
		return "http_other"
	default:
		return "other"
	}
}
