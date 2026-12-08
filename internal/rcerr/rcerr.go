// Package rcerr defines the typed error codes shared by every webtile-scrape package.
//
// Codes are part of the wire contract: the HTTP, MCP, and CLI layers report them verbatim.
package rcerr

import (
	"errors"
	"time"
)

// Code is a stable, machine-readable error identifier.
type Code string

// Error codes. Each value equals the upper-case constant name.
const (
	CodeInvalidURL         Code = "INVALID_URL"
	CodeUnsupportedFormat  Code = "UNSUPPORTED_FORMAT"
	CodeUnauthorized       Code = "UNAUTHORIZED"
	CodeSSRFBlocked        Code = "SSRF_BLOCKED"
	CodeBodyTooLarge       Code = "BODY_TOO_LARGE"
	CodeQueueTimeout       Code = "QUEUE_TIMEOUT"
	CodeMemoryPressure     Code = "MEMORY_PRESSURE"
	CodeChallengeBlocked   Code = "CHALLENGE_BLOCKED"
	CodeRateLimited        Code = "RATE_LIMITED"
	CodeBrowserUnavailable Code = "BROWSER_UNAVAILABLE"
	CodeEgressUnavailable  Code = "EGRESS_UNAVAILABLE"
	CodeUpstreamTimeout    Code = "UPSTREAM_TIMEOUT"
	CodeFetchFailed        Code = "FETCH_FAILED"
	CodeInvalidRequest     Code = "INVALID_REQUEST"
	CodeExtractFailed      Code = "EXTRACT_FAILED"
	CodeInternal           Code = "INTERNAL_ERROR"
)

// Error is a webtile-scrape error carrying a Code, a human-readable Message, an optional cause,
// and an optional RetryAfter duration for rate-limited responses.
type Error struct {
	Code       Code
	Message    string
	Err        error
	RetryAfter time.Duration
}

// New returns an Error with the given code and message and no cause.
func New(code Code, msg string) *Error {
	return &Error{Code: code, Message: msg}
}

// Wrap returns an Error with the given code and message that wraps err.
func Wrap(code Code, msg string, err error) *Error {
	return &Error{Code: code, Message: msg, Err: err}
}

// Error returns "CODE: Message", followed by ": " and the cause when one is set.
func (e *Error) Error() string {
	if e.Err != nil {
		return string(e.Code) + ": " + e.Message + ": " + e.Err.Error()
	}
	return string(e.Code) + ": " + e.Message
}

// WithRetryAfter sets RetryAfter to d when d > 0 and returns e.
func (e *Error) WithRetryAfter(d time.Duration) *Error {
	if e != nil && d > 0 {
		e.RetryAfter = d
	}
	return e
}

// Unwrap returns the cause of the error, or nil when none is set.
func (e *Error) Unwrap() error {
	return e.Err
}

// CodeOf returns the Code of the first *Error in err's chain and reports whether one was found.
func CodeOf(err error) (Code, bool) {
	var rc *Error
	if errors.As(err, &rc) {
		return rc.Code, true
	}
	return "", false
}

// RetryAfterOf returns the positive RetryAfter duration of the first *Error in err's chain and reports whether one was found.
func RetryAfterOf(err error) (time.Duration, bool) {
	var rc *Error
	if errors.As(err, &rc) && rc.RetryAfter > 0 {
		return rc.RetryAfter, true
	}
	return 0, false
}
