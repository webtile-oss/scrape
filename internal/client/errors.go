package client

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/webtile-oss/scrape/internal/httpapi"
	"github.com/webtile-oss/scrape/internal/rcerr"
)

// maxClientRetryAfter caps the Retry-After duration parsed from a daemon 429 response.
const maxClientRetryAfter = 24 * time.Hour

// knownCodes lists every rcerr code. A code outside this set in a daemon answer is treated as INTERNAL_ERROR.
var knownCodes = map[rcerr.Code]bool{
	rcerr.CodeInvalidURL:         true,
	rcerr.CodeUnsupportedFormat:  true,
	rcerr.CodeUnauthorized:       true,
	rcerr.CodeSSRFBlocked:        true,
	rcerr.CodeBodyTooLarge:       true,
	rcerr.CodeQueueTimeout:       true,
	rcerr.CodeMemoryPressure:     true,
	rcerr.CodeChallengeBlocked:   true,
	rcerr.CodeRateLimited:        true,
	rcerr.CodeBrowserUnavailable: true,
	rcerr.CodeEgressUnavailable:  true,
	rcerr.CodeUpstreamTimeout:    true,
	rcerr.CodeFetchFailed:        true,
	rcerr.CodeInvalidRequest:     true,
	rcerr.CodeExtractFailed:      true,
	rcerr.CodeInternal:           true,
}

// statusError returns the error of a failed answer with HTTP status, response headers, and body. An ErrorResponse with
// a known code keeps its code and message, and preserves a positive Retry-After header on 429 RATE_LIMITED responses.
// Anything else becomes INTERNAL_ERROR, which names the status but never the body.
func statusError(status int, header http.Header, body []byte) error {
	var answer httpapi.ErrorResponse
	if err := json.Unmarshal(body, &answer); err != nil || !knownCodes[rcerr.Code(answer.Code)] {
		return rcerr.New(rcerr.CodeInternal, fmt.Sprintf("daemon answered HTTP %d", status))
	}
	rc := rcerr.New(rcerr.Code(answer.Code), answer.Error)
	if status == http.StatusTooManyRequests && rc.Code == rcerr.CodeRateLimited && header != nil {
		if wait := parseRetryAfterSeconds(header.Get("Retry-After")); wait > 0 {
			rc = rc.WithRetryAfter(wait)
		}
	}
	return rc
}

// parseRetryAfterSeconds parses a positive integer Retry-After value in seconds, capped at maxClientRetryAfter.
// Missing, zero, negative, or non-integer values return 0.
func parseRetryAfterSeconds(value string) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	secs, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		if errors.Is(err, strconv.ErrRange) && secs > 0 {
			return maxClientRetryAfter
		}
		return 0
	}
	if secs <= 0 {
		return 0
	}
	if secs >= int64(maxClientRetryAfter/time.Second) {
		return maxClientRetryAfter
	}
	return time.Duration(secs) * time.Second
}
