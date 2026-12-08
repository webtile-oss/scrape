package httpapi

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/webtile-oss/scrape/internal/rcerr"
)

// StatusForCode returns the HTTP status of a webtile-scrape error code (docs/API_AND_MCP_SPEC.md section 4). EXTRACT_FAILED,
// INTERNAL_ERROR and any unknown code map to 500.
func StatusForCode(code rcerr.Code) int {
	switch code {
	case rcerr.CodeInvalidURL, rcerr.CodeUnsupportedFormat, rcerr.CodeInvalidRequest:
		return http.StatusBadRequest
	case rcerr.CodeUnauthorized:
		return http.StatusUnauthorized
	case rcerr.CodeSSRFBlocked:
		return http.StatusForbidden
	case rcerr.CodeBodyTooLarge:
		return http.StatusRequestEntityTooLarge
	case rcerr.CodeQueueTimeout, rcerr.CodeRateLimited:
		return http.StatusTooManyRequests
	case rcerr.CodeMemoryPressure, rcerr.CodeBrowserUnavailable, rcerr.CodeEgressUnavailable:
		return http.StatusServiceUnavailable
	case rcerr.CodeChallengeBlocked, rcerr.CodeFetchFailed:
		return http.StatusBadGateway
	case rcerr.CodeUpstreamTimeout:
		return http.StatusGatewayTimeout
	default:
		return http.StatusInternalServerError
	}
}

// fail writes the ErrorResponse for err. A request whose client has gone away gets no response and no error record.
// An error outside the rcerr package, and an INTERNAL_ERROR, is logged with its full cause; the response carries only
// the message of the webtile-scrape error, or "internal error" for an error outside the rcerr package.
func (h *handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() != nil {
		h.logger.DebugContext(r.Context(), "request canceled by the client", "path", r.URL.Path, "error", err)
		return
	}
	var rc *rcerr.Error
	if !errors.As(err, &rc) {
		h.logger.ErrorContext(r.Context(), "request failed", "path", r.URL.Path, "error", err)
		h.writeError(w, r, http.StatusInternalServerError, string(rcerr.CodeInternal), "internal error")
		return
	}
	if rc.Code == rcerr.CodeInternal {
		h.logger.ErrorContext(r.Context(), "request failed", "path", r.URL.Path, "error", err)
	}
	if rc.Code == rcerr.CodeRateLimited {
		if wait, ok := rcerr.RetryAfterOf(err); ok {
			w.Header().Set("Retry-After", strconv.FormatInt(retryAfterSeconds(wait), 10))
		}
	}
	h.writeError(w, r, StatusForCode(rc.Code), string(rc.Code), rc.Message)
}

// retryAfterSeconds rounds a positive duration up to whole seconds, returning at least 1.
func retryAfterSeconds(wait time.Duration) int64 {
	secs := int64(wait / time.Second)
	if wait%time.Second != 0 {
		secs++
	}
	return max(1, secs)
}

// writeError writes an ErrorResponse with status, code and msg.
func (h *handler) writeError(w http.ResponseWriter, r *http.Request, status int, code, msg string) {
	h.writeJSON(w, r, status, ErrorResponse{Success: false, Code: code, Error: msg})
}
