package client

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/webtile-oss/scrape/internal/rcerr"
)

// TestStatusErrorKeepsKnownCodes checks that a failed answer with a known rcerr code keeps the code and message.
func TestStatusErrorKeepsKnownCodes(t *testing.T) {
	t.Parallel()

	for code := range knownCodes {
		t.Run(string(code), func(t *testing.T) {
			t.Parallel()

			body := []byte(`{"success":false,"code":"` + string(code) + `","error":"detail for ` + string(code) + `"}`)
			err := statusError(http.StatusBadRequest, nil, body)
			var rc *rcerr.Error
			if !errors.As(err, &rc) {
				t.Fatalf("statusError = %T %v, want an rcerr error", err, err)
			}
			if rc.Code != code || rc.Message != "detail for "+string(code) {
				t.Errorf("statusError = %s %q, want %s %q", rc.Code, rc.Message, code, "detail for "+string(code))
			}
		})
	}
}

// TestStatusErrorMapsUnknownAnswersToInternal checks that an unknown code, a body that is not an ErrorResponse and a
// missing code all become INTERNAL_ERROR, and that the message names the status but never the body.
func TestStatusErrorMapsUnknownAnswersToInternal(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		body string
	}{
		{name: "unknown code", body: `{"success":false,"code":"TEAPOT","error":"secret detail"}`},
		{name: "missing code", body: `{"success":false,"error":"secret detail"}`},
		{name: "not JSON", body: `<html>secret detail</html>`},
		{name: "empty body", body: ``},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := statusError(http.StatusBadGateway, nil, []byte(tt.body))
			var rc *rcerr.Error
			if !errors.As(err, &rc) {
				t.Fatalf("statusError = %T %v, want an rcerr error", err, err)
			}
			if rc.Code != rcerr.CodeInternal {
				t.Errorf("code = %s, want INTERNAL_ERROR", rc.Code)
			}
			if rc.Message != "daemon answered HTTP 502" {
				t.Errorf("message = %q, want the status and nothing else", rc.Message)
			}
		})
	}
}

func TestStatusErrorRetryAfter(t *testing.T) {
	t.Parallel()

	rateLimitedBody := []byte(`{"success":false,"code":"RATE_LIMITED","error":"slow down"}`)
	queueTimeoutBody := []byte(`{"success":false,"code":"QUEUE_TIMEOUT","error":"busy"}`)
	tests := []struct {
		name       string
		status     int
		retryAfter string
		body       []byte
		wantWait   time.Duration
		wantOK     bool
	}{
		{name: "429 rate limited seconds", status: http.StatusTooManyRequests, retryAfter: "45", body: rateLimitedBody, wantWait: 45 * time.Second, wantOK: true},
		{name: "429 trims spaces", status: http.StatusTooManyRequests, retryAfter: " 10 ", body: rateLimitedBody, wantWait: 10 * time.Second, wantOK: true},
		{name: "429 clamps large integer", status: http.StatusTooManyRequests, retryAfter: "100000", body: rateLimitedBody, wantWait: maxClientRetryAfter, wantOK: true},
		{name: "429 clamps overflow", status: http.StatusTooManyRequests, retryAfter: "99999999999999999999999", body: rateLimitedBody, wantWait: maxClientRetryAfter, wantOK: true},
		{name: "429 ignores zero", status: http.StatusTooManyRequests, retryAfter: "0", body: rateLimitedBody},
		{name: "429 ignores negative", status: http.StatusTooManyRequests, retryAfter: "-5", body: rateLimitedBody},
		{name: "429 ignores negative overflow", status: http.StatusTooManyRequests, retryAfter: "-99999999999999999999999", body: rateLimitedBody},
		{name: "429 ignores non-integer", status: http.StatusTooManyRequests, retryAfter: "soon", body: rateLimitedBody},
		{name: "429 missing header", status: http.StatusTooManyRequests, retryAfter: "", body: rateLimitedBody},
		{name: "429 queue timeout ignores header", status: http.StatusTooManyRequests, retryAfter: "30", body: queueTimeoutBody},
		{name: "non-429 ignores header", status: http.StatusServiceUnavailable, retryAfter: "30", body: rateLimitedBody},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			hdr := http.Header{}
			if tt.retryAfter != "" {
				hdr.Set("Retry-After", tt.retryAfter)
			}
			err := statusError(tt.status, hdr, tt.body)
			got, ok := rcerr.RetryAfterOf(err)
			if got != tt.wantWait || ok != tt.wantOK {
				t.Fatalf("RetryAfterOf() = (%v, %t), want (%v, %t)", got, ok, tt.wantWait, tt.wantOK)
			}
		})
	}
}
