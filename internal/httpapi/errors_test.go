package httpapi

import (
	"context"
	"errors"
	"net/http"
	"testing"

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
}
