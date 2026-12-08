package rcerr

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestCodeValues(t *testing.T) {
	t.Parallel()

	tests := []struct {
		code Code
		want string
	}{
		{CodeInvalidURL, "INVALID_URL"},
		{CodeUnsupportedFormat, "UNSUPPORTED_FORMAT"},
		{CodeUnauthorized, "UNAUTHORIZED"},
		{CodeSSRFBlocked, "SSRF_BLOCKED"},
		{CodeBodyTooLarge, "BODY_TOO_LARGE"},
		{CodeQueueTimeout, "QUEUE_TIMEOUT"},
		{CodeMemoryPressure, "MEMORY_PRESSURE"},
		{CodeChallengeBlocked, "CHALLENGE_BLOCKED"},
		{CodeRateLimited, "RATE_LIMITED"},
		{CodeBrowserUnavailable, "BROWSER_UNAVAILABLE"},
		{CodeEgressUnavailable, "EGRESS_UNAVAILABLE"},
		{CodeUpstreamTimeout, "UPSTREAM_TIMEOUT"},
		{CodeFetchFailed, "FETCH_FAILED"},
		{CodeInvalidRequest, "INVALID_REQUEST"},
		{CodeExtractFailed, "EXTRACT_FAILED"},
		{CodeInternal, "INTERNAL_ERROR"},
	}

	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			t.Parallel()
			if string(tt.code) != tt.want {
				t.Fatalf("code = %q, want %q", tt.code, tt.want)
			}
		})
	}
}

func TestErrorString(t *testing.T) {
	t.Parallel()

	inner := errors.New("dial tcp: refused")
	tests := []struct {
		name string
		err  *Error
		want string
	}{
		{name: "new without cause", err: New(CodeInvalidURL, "host is required"), want: "INVALID_URL: host is required"},
		{name: "wrap appends cause", err: Wrap(CodeFetchFailed, "dial failed", inner), want: "FETCH_FAILED: dial failed: dial tcp: refused"},
		{name: "wrap nil cause omits suffix", err: Wrap(CodeFetchFailed, "dial failed", nil), want: "FETCH_FAILED: dial failed"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tt.err.Error(); got != tt.want {
				t.Fatalf("Error() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestUnwrap(t *testing.T) {
	t.Parallel()

	inner := errors.New("root cause")
	wrapped := Wrap(CodeUpstreamTimeout, "resolve", inner)
	if !errors.Is(wrapped.Unwrap(), inner) {
		t.Fatalf("Unwrap() = %v, want %v", wrapped.Unwrap(), inner)
	}
	if got := New(CodeFetchFailed, "x").Unwrap(); got != nil {
		t.Fatalf("Unwrap() on New = %v, want nil", got)
	}
	if !errors.Is(wrapped, inner) {
		t.Fatal("errors.Is(wrapped, inner) = false, want true")
	}
}

func TestCodeOf(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		err      error
		wantCode Code
		wantOK   bool
	}{
		{name: "nil error", err: nil, wantCode: "", wantOK: false},
		{name: "plain error", err: errors.New("boom"), wantCode: "", wantOK: false},
		{name: "direct rcerr", err: New(CodeSSRFBlocked, "blocked"), wantCode: CodeSSRFBlocked, wantOK: true},
		{name: "wrapped rcerr", err: fmt.Errorf("scrape: %w", New(CodeBodyTooLarge, "too big")), wantCode: CodeBodyTooLarge, wantOK: true},
		{name: "rcerr behind plain wrap", err: Wrap(CodeEgressUnavailable, "tunnel", fmt.Errorf("io: %w", New(CodeInvalidURL, "x"))), wantCode: CodeEgressUnavailable, wantOK: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			gotCode, gotOK := CodeOf(tt.err)
			if gotCode != tt.wantCode || gotOK != tt.wantOK {
				t.Fatalf("CodeOf() = (%q, %t), want (%q, %t)", gotCode, gotOK, tt.wantCode, tt.wantOK)
			}
		})
	}
}

func TestRetryAfter(t *testing.T) {
	t.Parallel()

	var nilErr *Error
	if got := nilErr.WithRetryAfter(5 * time.Second); got != nil {
		t.Fatalf("nil.WithRetryAfter() = %v, want nil", got)
	}

	e := New(CodeRateLimited, "slow down")
	if got := e.WithRetryAfter(0); got != e || e.RetryAfter != 0 {
		t.Fatalf("WithRetryAfter(0) = (%v, %v), want unchanged zero", got, e.RetryAfter)
	}
	if got := e.WithRetryAfter(-3 * time.Second); got != e || e.RetryAfter != 0 {
		t.Fatalf("WithRetryAfter(-3s) = (%v, %v), want unchanged zero", got, e.RetryAfter)
	}
	if got := e.WithRetryAfter(12 * time.Second); got != e || e.RetryAfter != 12*time.Second {
		t.Fatalf("WithRetryAfter(12s) = (%v, %v), want 12s", got, e.RetryAfter)
	}

	tests := []struct {
		name   string
		err    error
		want   time.Duration
		wantOK bool
	}{
		{name: "nil error", err: nil},
		{name: "plain error", err: errors.New("boom")},
		{name: "rcerr without retry after", err: New(CodeRateLimited, "wait")},
		{name: "rcerr with negative retry after", err: &Error{Code: CodeRateLimited, RetryAfter: -time.Second}},
		{name: "direct rcerr with retry after", err: New(CodeRateLimited, "wait").WithRetryAfter(30 * time.Second), want: 30 * time.Second, wantOK: true},
		{name: "wrapped rcerr with retry after", err: fmt.Errorf("scrape: %w", New(CodeRateLimited, "wait").WithRetryAfter(2500*time.Millisecond)), want: 2500 * time.Millisecond, wantOK: true},
		{name: "outer rcerr without retry after shadows inner", err: Wrap(CodeInternal, "outer", New(CodeRateLimited, "wait").WithRetryAfter(10*time.Second))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := RetryAfterOf(tt.err)
			if got != tt.want || ok != tt.wantOK {
				t.Fatalf("RetryAfterOf() = (%v, %t), want (%v, %t)", got, ok, tt.want, tt.wantOK)
			}
		})
	}
}
