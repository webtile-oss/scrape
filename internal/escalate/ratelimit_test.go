package escalate

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// hnThrottle is the shape of a throttle page: site chrome around one apology line.
const hnThrottle = `<html><head><title>News</title></head><body><center><table><tr><td><a href="/news">News</a></td></tr>
<tr><td>Sorry, we're not able to serve your requests this quickly.</td></tr>
<tr><td><a href='javascript:window.location.reload();'>reload</a></td></tr></table></center></body></html>`

func TestDetectRateLimit(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name        string
		status      int
		header      http.Header
		contentType string
		body        string
		wantLimited bool
		wantWait    time.Duration
	}{
		{name: "429 is always rate limited", status: 429, contentType: "application/json", body: `{"error":"x"}`, wantLimited: true},
		{name: "429 with retry-after seconds", status: 429, header: http.Header{"Retry-After": {"30"}}, wantLimited: true, wantWait: 30 * time.Second},
		{
			name: "429 with retry-after date", status: 429, header: http.Header{"Retry-After": {"Tue, 08 Dec 2026 12:02:00 GMT"}},
			wantLimited: true, wantWait: 2 * time.Minute,
		},
		{name: "throttle page at 503", status: 503, contentType: "text/html; charset=utf-8", body: hnThrottle, wantLimited: true},
		{name: "throttle page at 200", status: 200, contentType: "text/html", body: hnThrottle, wantLimited: true},
		{name: "plain text throttle message", status: 503, contentType: "text/plain", body: "Too Many Requests\n", wantLimited: true},
		{name: "plain text multiline throttle message", status: 503, contentType: "text/plain", body: "Too\nmany   requests\n", wantLimited: true},
		{name: "html nbsp throttle message", status: 503, contentType: "text/html", body: `<p>Too&nbsp;many requests</p>`, wantLimited: true},
		{name: "html split and commented throttle message", status: 503, contentType: "text/html", body: `<p><span>Too</span> many<!-- x --> requests</p>`, wantLimited: true},
		{name: "rate exceeded throttle phrase", status: 503, contentType: "text/html", body: `<p>API rate exceeded. Try again shortly.</p>`, wantLimited: true},
		{name: "throttled phrase", status: 503, contentType: "text/html", body: `<p>Your requests are being throttled.</p>`, wantLimited: true},
		{name: "slow down phrase", status: 503, contentType: "text/html", body: `<p>Please slow down and retry later.</p>`, wantLimited: true},
		{name: "quota exceeded phrase", status: 503, contentType: "text/html", body: `<p>Daily quota exceeded.</p>`, wantLimited: true},
		{
			name: "maintenance page at 503 is not rate limited", status: 503, contentType: "text/html",
			body: `<html><body><h1>Service Unavailable</h1><p>We are down for maintenance. Try again later.</p></body></html>`,
		},
		{
			name: "scheduled maintenance page at 503 is not rate limited", status: 503, contentType: "text/html",
			body: `<html><body><h1>503 Service Temporarily Unavailable</h1><p>Scheduled maintenance in progress. We will be back soon.</p></body></html>`,
		},
		{
			name: "upstream unavailable page at 503 is not rate limited", status: 503, contentType: "text/html",
			body: `<html><body><h1>Temporarily Unavailable</h1><p>The origin server is currently overloaded or undergoing maintenance.</p></body></html>`,
		},
		{
			name: "article about rate limits is not rate limited", status: 200, contentType: "text/html",
			body: `<html><body><h1>How to rate limit an API</h1>` + longParagraph + `</body></html>`,
		},
		{
			name: "rate limit text in page chrome only", status: 200, contentType: "text/html",
			body: `<html><body><nav>Rate limits</nav><p>Hello.</p></body></html>`,
		},
		{name: "json at 503 is not read", status: 503, contentType: "application/json", body: `{"message":"too many requests"}`},
		{name: "long plain text is not a throttle page", status: 200, contentType: "text/plain", body: "rate limit " + strings.Repeat("word ", 100)},
		{name: "body above the scan limit is not read", status: 503, contentType: "text/html", body: hnThrottle + strings.Repeat(" ", rateLimitScanLimit)},
		{name: "status outside range", status: 199, contentType: "text/html", body: hnThrottle},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			limited, wait := DetectRateLimit(tt.status, tt.header, tt.contentType, tt.body, now)
			if limited != tt.wantLimited || wait != tt.wantWait {
				t.Fatalf("DetectRateLimit = %t, %v; want %t, %v", limited, wait, tt.wantLimited, tt.wantWait)
			}
		})
	}
}

func TestParseRetryAfter(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		value string
		want  time.Duration
	}{
		{"", 0},
		{" 5 ", 5 * time.Second},
		{"0", 0},
		{"-3", 0},
		{"abc", 0},
		{"9223372036854775807", maxRetryAfter},
		{"99999999999999999999999", maxRetryAfter},
		{"-99999999999999999999999", 0},
		{"Tue, 08 Dec 2026 11:00:00 GMT", 0},
		{"Tue, 08 Dec 2026 12:00:10 GMT", 10 * time.Second},
		{"Mon, 08 Dec 2036 12:00:00 GMT", maxRetryAfter},
	}
	for _, tt := range tests {
		if got := parseRetryAfter(tt.value, now); got != tt.want {
			t.Errorf("parseRetryAfter(%q) = %v, want %v", tt.value, got, tt.want)
		}
	}
}

// FuzzDetectRateLimit feeds arbitrary responses to DetectRateLimit. It must not panic and must never report a wait
// that is negative or longer than maxRetryAfter.
func FuzzDetectRateLimit(f *testing.F) {
	f.Add(429, "30", "text/html", hnThrottle)
	f.Add(503, "Tue, 08 Dec 2026 12:02:00 GMT", "text/plain", "Too many requests")
	f.Add(200, "-1", "", "<p>rate-limit</p><script src=x>")
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	f.Fuzz(func(t *testing.T, status int, retryAfter, contentType, body string) {
		_, wait := DetectRateLimit(status, http.Header{"Retry-After": {retryAfter}}, contentType, body, now)
		if wait < 0 || wait > maxRetryAfter {
			t.Fatalf("wait %v outside 0 to %v", wait, maxRetryAfter)
		}
	})
}
