package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/webtile-oss/scrape/internal/pipeline"
	"github.com/webtile-oss/scrape/internal/rcerr"
)

// TestDecodeJSON checks which bodies decodeJSON accepts and which error code it reports for the others.
func TestDecodeJSON(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		body     string
		wantCode rcerr.Code
		wantText string
	}{
		{name: "valid object", body: `{"url":"https://example.test/"}`},
		{name: "trailing whitespace", body: "{\"url\":\"https://example.test/\"}\n"},
		{name: "unknown field", body: `{"url":"https://example.test/","bogus":1}`,
			wantCode: rcerr.CodeInvalidRequest, wantText: `unknown field "bogus"`},
		{name: "string for integer", body: `{"url":"https://example.test/","waitFor":"5"}`,
			wantCode: rcerr.CodeInvalidRequest, wantText: "field waitFor has the wrong JSON type"},
		{name: "number for string", body: `{"url":5}`,
			wantCode: rcerr.CodeInvalidRequest, wantText: "field url has the wrong JSON type"},
		{name: "fraction for integer", body: `{"url":"https://example.test/","timeoutMs":1.5}`,
			wantCode: rcerr.CodeInvalidRequest, wantText: "field timeoutMs has the wrong JSON type"},
		{name: "top-level array", body: `[1]`,
			wantCode: rcerr.CodeInvalidRequest, wantText: "request body has the wrong JSON type"},
		{name: "trailing value", body: `{"url":"https://example.test/"} {}`,
			wantCode: rcerr.CodeInvalidRequest, wantText: "request body must contain exactly one JSON value"},
		{name: "trailing null", body: `{"url":"https://example.test/"} null`,
			wantCode: rcerr.CodeInvalidRequest, wantText: "request body must contain exactly one JSON value"},
		{name: "trailing garbage", body: `{"url":"https://example.test/"} x`,
			wantCode: rcerr.CodeInvalidRequest, wantText: "request body is not valid JSON"},
		{name: "empty body", body: ``,
			wantCode: rcerr.CodeInvalidRequest, wantText: "request body must contain a JSON object"},
		{name: "blank body", body: " \n\t ",
			wantCode: rcerr.CodeInvalidRequest, wantText: "request body must contain a JSON object"},
		{name: "truncated", body: `{"url":`,
			wantCode: rcerr.CodeInvalidRequest, wantText: "request body is not valid JSON"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var req ScrapeRequest
			err := decodeJSON(strings.NewReader(tt.body), &req)
			if tt.wantCode == "" {
				if err != nil {
					t.Fatalf("decodeJSON() error = %v, want none", err)
				}
				return
			}
			code, ok := rcerr.CodeOf(err)
			if !ok || code != tt.wantCode {
				t.Fatalf("decodeJSON() error = %v, want code %s", err, tt.wantCode)
			}
			if !strings.Contains(err.Error(), tt.wantText) {
				t.Fatalf("decodeJSON() error = %q, want it to contain %q", err.Error(), tt.wantText)
			}
		})
	}
}

// TestDecodeJSONDoesNotEchoValues checks that a rejected value stays out of the error text.
func TestDecodeJSONDoesNotEchoValues(t *testing.T) {
	t.Parallel()
	var req ScrapeRequest
	err := decodeJSON(strings.NewReader(`{"url":"https://example.test/","waitFor":"sekret-value"}`), &req)
	if err == nil || strings.Contains(err.Error(), "sekret-value") {
		t.Fatalf("decodeJSON() error = %v, want an error without the value", err)
	}
}

// TestIsJSONMediaType checks which Content-Type values name application/json.
func TestIsJSONMediaType(t *testing.T) {
	t.Parallel()
	tests := []struct {
		value string
		want  bool
	}{
		{value: "application/json", want: true},
		{value: "application/json; charset=utf-8", want: true},
		{value: "APPLICATION/JSON; Charset=UTF-8", want: true},
		{value: "application/json; charset=latin1", want: false},
		{value: "application/json-patch+json", want: false},
		{value: "application/problem+json", want: false},
		{value: "text/plain", want: false},
		{value: "multipart/form-data", want: false},
		{value: "", want: false},
		{value: "application/json; charset", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			t.Parallel()
			if got := isJSONMediaType(tt.value); got != tt.want {
				t.Fatalf("isJSONMediaType(%q) = %v, want %v", tt.value, got, tt.want)
			}
		})
	}
}

// TestPostRequiresJSONMediaType checks that a POST body with another media type is refused with 415 before the
// service is called.
func TestPostRequiresJSONMediaType(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		contentType string
		wantStatus  int
	}{
		{name: "missing", contentType: "", wantStatus: http.StatusUnsupportedMediaType},
		{name: "text/plain", contentType: "text/plain", wantStatus: http.StatusUnsupportedMediaType},
		{name: "charset latin1", contentType: "application/json; charset=latin1", wantStatus: http.StatusUnsupportedMediaType},
		{name: "json with charset", contentType: "application/json; charset=utf-8", wantStatus: http.StatusOK},
		{name: "upper case media type", contentType: "Application/JSON", wantStatus: http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			svc := newFakeService()
			req := httptest.NewRequest(http.MethodPost, scrapePath, strings.NewReader(`{"url":"https://example.test/"}`))
			if tt.contentType != "" {
				req.Header.Set("Content-Type", tt.contentType)
			}
			rec := serve(NewHandler(Config{Service: svc}), req)
			assertStatus(t, rec, tt.wantStatus)
			if tt.wantStatus == http.StatusUnsupportedMediaType {
				assertErrorBody(t, rec, "INVALID_REQUEST", "Content-Type must be application/json")
				if callCount(svc, &svc.scrapes) != 0 {
					t.Fatal("the service was called for a refused media type")
				}
			}
		})
	}
}

// TestMalformedBodiesAreInvalidRequest checks that every POST route refuses a bad body with 400 INVALID_REQUEST.
func TestMalformedBodiesAreInvalidRequest(t *testing.T) {
	t.Parallel()
	bodies := []struct {
		name string
		body string
	}{
		{name: "unknown field", body: `{"url":"https://example.test/","bogus":true}`},
		{name: "wrong type", body: `{"url":"https://example.test/","timeoutMs":"x"}`},
		{name: "trailing value", body: `{"url":"https://example.test/"}{}`},
		{name: "empty", body: ``},
		{name: "truncated", body: `{"url"`},
	}
	for _, route := range []string{scrapePath, batchPath, mapPath} {
		for _, b := range bodies {
			t.Run(route+" "+b.name, func(t *testing.T) {
				t.Parallel()
				svc := newFakeService()
				rec := serve(NewHandler(Config{Service: svc}), postJSON(route, b.body))
				assertStatus(t, rec, http.StatusBadRequest)
				assertJSONHeaders(t, rec)
				if got := readErrorResponse(t, rec).Code; got != "INVALID_REQUEST" {
					t.Fatalf("code = %s, want INVALID_REQUEST", got)
				}
				if n := callCount(svc, &svc.scrapes) + callCount(svc, &svc.batches) + callCount(svc, &svc.maps); n != 0 {
					t.Fatalf("the service was called %d times for a malformed body", n)
				}
			})
		}
	}
}

// paddedScrapeBody returns a scrape body of exactly size bytes whose headers value is padded with x characters.
func paddedScrapeBody(size int) string {
	const prefix = `{"url":"https://example.test/","headers":{"pad":"`
	const suffix = `"}}`
	return prefix + strings.Repeat("x", size-len(prefix)-len(suffix)) + suffix
}

// TestBodySizeLimit checks that a body of exactly 1 MiB is accepted and one byte more is refused with 413.
func TestBodySizeLimit(t *testing.T) {
	t.Parallel()
	const limit = 1 << 20
	tests := []struct {
		name       string
		size       int
		wantStatus int
		wantCode   string
	}{
		{name: "exactly 1 MiB", size: limit, wantStatus: http.StatusOK},
		{name: "1 MiB plus one byte", size: limit + 1, wantStatus: http.StatusRequestEntityTooLarge, wantCode: "BODY_TOO_LARGE"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rec := serve(NewHandler(Config{Service: newFakeService()}), postJSON(scrapePath, paddedScrapeBody(tt.size)))
			assertStatus(t, rec, tt.wantStatus)
			if tt.wantCode != "" {
				assertErrorBody(t, rec, tt.wantCode, "request body must not exceed 1 MiB")
			}
		})
	}
}

// TestGETIgnoresBody checks that a GET route answers normally whatever body and media type it carries.
func TestGETIgnoresBody(t *testing.T) {
	t.Parallel()
	req := httptest.NewRequest(http.MethodGet, livenessPath, strings.NewReader("not json at all"))
	req.Header.Set("Content-Type", "text/plain")
	rec := serve(NewHandler(Config{Service: newFakeService()}), req)
	assertStatus(t, rec, http.StatusOK)
	assertJSONBody(t, rec, `{"status":"ok","version":"1.2.3"}`)
}

// TestRequestContextReachesService checks that the service receives the request context, so a cancel of the client
// reaches the pipeline.
func TestRequestContextReachesService(t *testing.T) {
	t.Parallel()
	svc := newFakeService()
	var got context.Context
	svc.scrapeFn = func(ctx context.Context, _ pipeline.Request) (*pipeline.Result, error) {
		got = ctx
		return cannedScrapeResult(), nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	req := postJSON(scrapePath, `{"url":"https://example.test/"}`).WithContext(ctx)
	serve(NewHandler(Config{Service: svc}), req)
	cancel()
	if got == nil || got.Err() == nil {
		t.Fatal("the service context does not end when the request context is canceled")
	}
}

// withBodyReadTimeout sets bodyReadTimeout to d for the rest of the test. The test must not run in parallel.
func withBodyReadTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	prev := bodyReadTimeout
	bodyReadTimeout = d
	t.Cleanup(func() { bodyReadTimeout = prev })
}

// scrapeHead returns the head of a POST /v1/scrape request with JSON content whose Content-Length is contentLength. The
// head ends with the blank line, so the caller decides what body bytes to send.
func scrapeHead(contentLength int) string {
	return "POST /v1/scrape HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Type: application/json\r\n" +
		"Content-Length: " + strconv.Itoa(contentLength) + "\r\n\r\n"
}

// TestStalledBodyIsRefused checks that an accepted body that does not arrive within bodyReadTimeout is answered 400
// INVALID_REQUEST, not left waiting.
func TestStalledBodyIsRefused(t *testing.T) {
	withBodyReadTimeout(t, 200*time.Millisecond)
	srv := newTestServer(t, NewHandler(Config{Service: newFakeService()}))
	c := dialRaw(t, srv)
	c.write(t, scrapeHead(100))

	ans := c.answer(t, 5*time.Second)
	if ans.status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body %s", ans.status, ans.body)
	}
	var body ErrorResponse
	if err := json.Unmarshal([]byte(ans.body), &body); err != nil {
		t.Fatalf("body is not an ErrorResponse: %v; body %s", err, ans.body)
	}
	if body.Code != "INVALID_REQUEST" || body.Error != "request body timed out" {
		t.Fatalf("error body = %+v, want INVALID_REQUEST request body timed out", body)
	}
}

// TestSlowCompleteBodyIsAccepted checks that a body that arrives in pieces, all inside bodyReadTimeout, still succeeds.
func TestSlowCompleteBodyIsAccepted(t *testing.T) {
	withBodyReadTimeout(t, time.Second)
	const body = `{"url":"https://example.test/"}`
	srv := newTestServer(t, NewHandler(Config{Service: newFakeService()}))
	c := dialRaw(t, srv)
	c.write(t, scrapeHead(len(body)))
	time.Sleep(200 * time.Millisecond)
	c.write(t, body)

	if ans := c.answer(t, 5*time.Second); ans.status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body %s", ans.status, ans.body)
	}
}

// TestBodyDeadlineDoesNotCutHandler checks that the body read deadline is cleared once the body is read: a handler that
// runs longer than bodyReadTimeout keeps its request context and answers 200.
func TestBodyDeadlineDoesNotCutHandler(t *testing.T) {
	withBodyReadTimeout(t, 300*time.Millisecond)
	const body = `{"url":"https://example.test/"}`
	svc := newFakeService()
	svc.scrapeFn = func(ctx context.Context, _ pipeline.Request) (*pipeline.Result, error) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(3 * time.Second):
		}
		return cannedScrapeResult(), nil
	}
	srv := newTestServer(t, NewHandler(Config{Service: svc}))
	c := dialRaw(t, srv)
	c.write(t, scrapeHead(len(body))+body)

	if ans := c.answer(t, 10*time.Second); ans.status != http.StatusOK {
		t.Fatalf("status = %d, want 200 after a 3 s handler; body %s", ans.status, ans.body)
	}
}

// TestGETWithSmallBodyIsAnswered checks that a GET route answers 200 when a small body arrives with the request.
func TestGETWithSmallBodyIsAnswered(t *testing.T) {
	srv := newTestServer(t, NewHandler(Config{Service: newFakeService()}))
	c := dialRaw(t, srv)
	c.write(t, "GET /health/liveness HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Length: 5\r\n\r\nhello")

	if ans := c.answer(t, time.Second); ans.status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body %s", ans.status, ans.body)
	}
}

// TestMCPPostWithoutBodyIsRefusedInTime checks that a POST to /mcp that announces a body and sends none is answered 400
// INVALID_REQUEST within bodyReadTimeout, and that the MCP handler never sees the request.
func TestMCPPostWithoutBodyIsRefusedInTime(t *testing.T) {
	withBodyReadTimeout(t, 200*time.Millisecond)
	var reached atomic.Bool
	mcp := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached.Store(true)
		w.WriteHeader(http.StatusAccepted)
	})
	srv := newTestServer(t, NewHandler(Config{Service: newFakeService(), MCP: mcp}))
	c := dialRaw(t, srv)
	c.write(t, "POST /mcp HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n")

	ans := c.answer(t, bodyReadTimeout+time.Second)
	if ans.status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body %s", ans.status, ans.body)
	}
	var body ErrorResponse
	if err := json.Unmarshal([]byte(ans.body), &body); err != nil {
		t.Fatalf("body is not an ErrorResponse: %v; body %s", err, ans.body)
	}
	if body.Code != "INVALID_REQUEST" || body.Error != "request body timed out" {
		t.Fatalf("error body = %+v, want INVALID_REQUEST request body timed out", body)
	}
	if reached.Load() {
		t.Fatal("the MCP handler ran for a body that never arrived")
	}
}
