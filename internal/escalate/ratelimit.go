package escalate

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// rateLimitScanLimit bounds the body that DetectRateLimit reads for a throttle message. Throttle pages are short; a
// longer body is a real page that happens to mention rate limits.
const rateLimitScanLimit = 64 << 10

// maxRetryAfter caps the wait that DetectRateLimit reports, so a hostile header cannot ask for an absurd delay.
const maxRetryAfter = 24 * time.Hour

// DetectRateLimit reports whether a response says that the site refuses requests because they come too fast, and
// the wait the site asks for (zero when it names none).
//
// A 429 response is always rate limited. Another response from 200 to 599 is rate limited when its body is at most
// 64 KiB of HTML or text whose content (outside page chrome) is short and says so, such as "Too many requests" or
// "Sorry, we're not able to serve your requests this quickly." The wait comes from a Retry-After header in seconds
// or as an HTTP date, capped at 24 hours. now is the time an HTTP date is measured from.
func DetectRateLimit(status int, header http.Header, contentType, body string, now time.Time) (limited bool, retryAfter time.Duration) {
	switch {
	case status == http.StatusTooManyRequests:
	case status < 200 || status > 599 || len(body) > rateLimitScanLimit:
		return false, 0
	case isHTMLContentType(contentType):
		facts := scanHTML(body)
		if !facts.throttleMessage || facts.contentRunes >= visibleTextTarget {
			return false, 0
		}
	case strings.HasPrefix(LeadingMediaType(contentType), "text/"):
		fields := strings.Fields(body)
		if len(fields) > 60 || !containsThrottleMessage(strings.Join(fields, " ")) {
			return false, 0
		}
	default:
		return false, 0
	}
	return true, parseRetryAfter(header.Get("Retry-After"), now)
}

// parseRetryAfter returns the wait named by a Retry-After value: whole seconds or an HTTP date. A missing, malformed,
// negative or past value is zero, and a longer wait is capped at maxRetryAfter.
func parseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	var wait time.Duration
	if secs, err := strconv.ParseInt(value, 10, 64); err == nil {
		if secs <= 0 {
			return 0
		}
		if secs >= int64(maxRetryAfter/time.Second) {
			return maxRetryAfter
		}
		wait = time.Duration(secs) * time.Second
	} else if errors.Is(err, strconv.ErrRange) && secs > 0 {
		return maxRetryAfter
	} else if at, err := http.ParseTime(value); err == nil {
		wait = at.Sub(now)
	}
	return min(max(wait, 0), maxRetryAfter)
}
