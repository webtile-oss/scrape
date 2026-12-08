package httpapi

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"testing"
	"time"

	"github.com/webtile-oss/scrape/internal/pipeline"
	"github.com/webtile-oss/scrape/internal/rcerr"
)

// TestStatusForCode checks the HTTP status of every webtile-scrape error code and of an unknown code.
func TestStatusForCode(t *testing.T) {
	t.Parallel()
	tests := []struct {
		code rcerr.Code
		want int
	}{
		{rcerr.CodeInvalidURL, http.StatusBadRequest},
		{rcerr.CodeUnsupportedFormat, http.StatusBadRequest},
		{rcerr.CodeInvalidRequest, http.StatusBadRequest},
		{rcerr.CodeUnauthorized, http.StatusUnauthorized},
		{rcerr.CodeSSRFBlocked, http.StatusForbidden},
		{rcerr.CodeBodyTooLarge, http.StatusRequestEntityTooLarge},
		{rcerr.CodeQueueTimeout, http.StatusTooManyRequests},
		{rcerr.CodeMemoryPressure, http.StatusServiceUnavailable},
		{rcerr.CodeChallengeBlocked, http.StatusBadGateway},
		{rcerr.CodeRateLimited, http.StatusTooManyRequests},
		{rcerr.CodeBrowserUnavailable, http.StatusServiceUnavailable},
		{rcerr.CodeEgressUnavailable, http.StatusServiceUnavailable},
		{rcerr.CodeUpstreamTimeout, http.StatusGatewayTimeout},
		{rcerr.CodeFetchFailed, http.StatusBadGateway},
		{rcerr.CodeExtractFailed, http.StatusInternalServerError},
		{rcerr.CodeInternal, http.StatusInternalServerError},
		{rcerr.Code("SOMETHING_NEW"), http.StatusInternalServerError},
	}
	for _, tt := range tests {
		t.Run(string(tt.code), func(t *testing.T) {
			t.Parallel()
			if got := StatusForCode(tt.code); got != tt.want {
				t.Fatalf("StatusForCode(%s) = %d, want %d", tt.code, got, tt.want)
			}
		})
	}
}

// TestFailWritesRcerrCodeAndStatus checks that an rcerr error from the service is answered with its code, its status
// and its message. The cause of the error stays out of the body. The non-rcerr case is covered in httpapi_test.go.
func TestFailWritesRcerrCodeAndStatus(t *testing.T) {
	t.Parallel()
	svc := newFakeService()
	svc.scrapeFn = func(_ context.Context, _ pipeline.Request) (*pipeline.Result, error) {
		return nil, rcerr.Wrap(rcerr.CodeQueueTimeout, "no slot in time", errors.New("semaphore wait 15s"))
	}
	rec := serve(NewHandler(Config{Service: svc}), postJSON(scrapePath, `{"url":"https://example.test/"}`))
	assertStatus(t, rec, http.StatusTooManyRequests)
	assertErrorBody(t, rec, "QUEUE_TIMEOUT", "no slot in time")
	if got := rec.Header().Get("Retry-After"); got != "" {
		t.Errorf("Retry-After = %q on QUEUE_TIMEOUT, want empty", got)
	}
}

func TestFailRateLimitedSetsRetryAfterHeader(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		err             error
		wantRetryHeader string
	}{
		{
			name:            "whole seconds",
			err:             rcerr.New(rcerr.CodeRateLimited, "too fast").WithRetryAfter(30 * time.Second),
			wantRetryHeader: "30",
		},
		{
			name:            "sub-second rounds up to 1",
			err:             rcerr.New(rcerr.CodeRateLimited, "too fast").WithRetryAfter(200 * time.Millisecond),
			wantRetryHeader: "1",
		},
		{
			name:            "fractional seconds round up",
			err:             fmt.Errorf("scrape: %w", rcerr.New(rcerr.CodeRateLimited, "too fast").WithRetryAfter(1001*time.Millisecond)),
			wantRetryHeader: "2",
		},
		{
			name:            "no retry after omits header",
			err:             rcerr.New(rcerr.CodeRateLimited, "too fast"),
			wantRetryHeader: "",
		},
		{
			name:            "max duration does not overflow",
			err:             rcerr.New(rcerr.CodeRateLimited, "too fast").WithRetryAfter(time.Duration(math.MaxInt64)),
			wantRetryHeader: "9223372037",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			svc := newFakeService()
			svc.scrapeFn = func(_ context.Context, _ pipeline.Request) (*pipeline.Result, error) {
				return nil, tt.err
			}
			rec := serve(NewHandler(Config{Service: svc}), postJSON(scrapePath, `{"url":"https://example.test/"}`))
			assertStatus(t, rec, http.StatusTooManyRequests)
			assertErrorBody(t, rec, "RATE_LIMITED", "too fast")
			if got := rec.Header().Get("Retry-After"); got != tt.wantRetryHeader {
				t.Fatalf("Retry-After = %q, want %q", got, tt.wantRetryHeader)
			}
		})
	}
}
