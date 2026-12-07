package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/webtile-oss/scrape/internal/mapcrawl"
	"github.com/webtile-oss/scrape/internal/mcpserver"
	"github.com/webtile-oss/scrape/internal/metrics"
	"github.com/webtile-oss/scrape/internal/pipeline"
	"github.com/webtile-oss/scrape/internal/rcerr"
	"github.com/webtile-oss/scrape/internal/service"
)

// testToken is a Bearer token of realistic length for the auth tests.
const testToken = "0123456789abcdef0123456789abcdef" //nolint:gosec // test fixture, not a credential

// TestLiveness checks that GET /health/liveness answers the health document of the service.
func TestLiveness(t *testing.T) {
	t.Parallel()
	h := NewHandler(Config{Service: newFakeService()})
	rec := serve(h, httptest.NewRequest(http.MethodGet, livenessPath, nil))
	assertStatus(t, rec, http.StatusOK)
	assertJSONHeaders(t, rec)
	assertJSONBody(t, rec, `{"status":"ok","version":"1.2.3"}`)
}

// TestReadiness checks the status code and the document of GET /health/readiness.
func TestReadiness(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		readiness  service.Readiness
		wantStatus int
		wantBody   string
	}{
		{
			name:       "ready",
			readiness:  service.Readiness{Ready: true, BrowserAvailable: true, EgressMode: "direct"},
			wantStatus: http.StatusOK,
			wantBody:   `{"status":"ready","browserAvailable":true,"egressMode":"direct"}`,
		},
		{
			name:       "not ready",
			readiness:  service.Readiness{Ready: false, BrowserAvailable: false, EgressMode: "wireguard"},
			wantStatus: http.StatusServiceUnavailable,
			wantBody:   `{"status":"not ready","browserAvailable":false,"egressMode":"wireguard"}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			svc := newFakeService()
			svc.readiness = tt.readiness
			rec := serve(NewHandler(Config{Service: svc}), httptest.NewRequest(http.MethodGet, readinessPath, nil))
			assertStatus(t, rec, tt.wantStatus)
			assertJSONHeaders(t, rec)
			assertJSONBody(t, rec, tt.wantBody)
		})
	}
}

// TestMetrics checks that GET /metrics answers the snapshot of the service with its wire names.
func TestMetrics(t *testing.T) {
	t.Parallel()
	svc := newFakeService()
	svc.snapshot = metrics.Snapshot{
		ActiveHTTP: 1, MaxHTTP: 32, ActiveBrowser: 0, MaxBrowser: 2, BrowserRunning: false,
		TotalScrapes: 5, TotalEscalations: 1, TotalBlocked: 0, TotalErrors: 2, GoHeapBytes: 1024, GoGoroutines: 7,
	}
	rec := serve(NewHandler(Config{Service: svc}), httptest.NewRequest(http.MethodGet, metricsPath, nil))
	assertStatus(t, rec, http.StatusOK)
	assertJSONHeaders(t, rec)
	assertJSONBody(t, rec, `{"activeHttp":1,"maxHttp":32,"activeBrowser":0,"maxBrowser":2,"browserRunning":false,`+
		`"totalScrapes":5,"totalEscalations":1,"totalBlocked":0,"totalErrors":2,"goHeapBytes":1024,"goGoroutines":7}`)
}

// TestScrapeRouteDefaults checks that POST /v1/scrape passes the documented defaults to the service and answers the
// markdown of the default format only.
func TestScrapeRouteDefaults(t *testing.T) {
	t.Parallel()
	svc := newFakeService()
	rec := serve(NewHandler(Config{Service: svc}), postJSON(scrapePath, `{"url":"https://example.test/"}`))
	assertStatus(t, rec, http.StatusOK)
	assertJSONHeaders(t, rec)

	want := pipeline.Request{
		URL:                "https://example.test/",
		Render:             pipeline.RenderAuto,
		OnlyMainContent:    true,
		TimeoutMs:          30000,
		MaxChars:           100000,
		RemoveBase64Images: true,
		MaxPDFPages:        50,
		Formats:            []string{pipeline.FormatMarkdown},
	}
	if got := lastCall(t, svc, &svc.scrapes).req; !equalRequest(got, want) {
		t.Fatalf("service request = %+v, want %+v", got, want)
	}

	obj := decodeObject(t, rec)
	if obj["success"] != true {
		t.Fatalf("success = %v, want true", obj["success"])
	}
	data, ok := obj["data"].(map[string]any)
	if !ok {
		t.Fatalf("data = %v, want an object", obj["data"])
	}
	if data["markdown"] != "# Title" {
		t.Errorf("markdown = %v, want # Title", data["markdown"])
	}
	for _, key := range []string{"html", "rawHtml", "links", "images", "screenshot"} {
		if _, present := data[key]; present {
			t.Errorf("data.%s is present although it was not requested", key)
		}
	}
}

// equalRequest reports whether two pipeline requests hold the same values. The fields that are slices and maps are
// compared by content, so nil and empty collections are equal.
func equalRequest(got, want pipeline.Request) bool {
	return got.URL == want.URL && got.Render == want.Render && got.OnlyMainContent == want.OnlyMainContent &&
		got.WaitFor == want.WaitFor && got.TimeoutMs == want.TimeoutMs && got.MaxChars == want.MaxChars &&
		got.RemoveBase64Images == want.RemoveBase64Images && got.SkipTLSVerification == want.SkipTLSVerification &&
		got.Mobile == want.Mobile && got.ScreenshotFullPage == want.ScreenshotFullPage &&
		got.MaxPDFPages == want.MaxPDFPages && equalStrings(got.Formats, want.Formats) &&
		equalStrings(got.IncludeTags, want.IncludeTags) && equalStrings(got.ExcludeTags, want.ExcludeTags) &&
		len(got.Headers) == len(want.Headers)
}

// equalStrings reports whether a and b hold the same strings in the same order. A nil slice equals an empty one.
func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestScrapeOnlyRequestedFormats checks that each requested format appears in the response with its value and that
// the screenshot data URI is passed through unchanged.
func TestScrapeOnlyRequestedFormats(t *testing.T) {
	t.Parallel()
	svc := newFakeService()
	body := `{"url":"https://example.test/","formats":["links","screenshot","rawHtml"],"screenshotFullPage":true}`
	rec := serve(NewHandler(Config{Service: svc}), postJSON(scrapePath, body))
	assertStatus(t, rec, http.StatusOK)

	got := lastCall(t, svc, &svc.scrapes).req
	if !got.ScreenshotFullPage || !equalStrings(got.Formats, []string{"links", "screenshot", "rawHtml"}) {
		t.Fatalf("service request = %+v, want screenshot full page and the three formats", got)
	}

	data := decodeObject(t, rec)["data"].(map[string]any)
	if data["screenshot"] != "data:image/png;base64,AAAA" {
		t.Errorf("screenshot = %v, want the data URI of the result", data["screenshot"])
	}
	if _, ok := data["links"]; !ok {
		t.Error("links is absent although it was requested")
	}
	if data["rawHtml"] != "<html><h1>Title</h1></html>" {
		t.Errorf("rawHtml = %v, want the raw HTML of the result", data["rawHtml"])
	}
	for _, key := range []string{"markdown", "html", "images"} {
		if _, present := data[key]; present {
			t.Errorf("data.%s is present although it was not requested", key)
		}
	}
}

// TestBatchRouteDefaults checks that POST /v1/batch passes the REST defaults, including spillToFiles false, to the
// service and answers the service result.
func TestBatchRouteDefaults(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		body string
		want service.BatchRequest
	}{
		{
			name: "defaults",
			body: `{"urls":["https://a.example.test/","https://b.example.test/"]}`,
			want: service.BatchRequest{
				URLs:            []string{"https://a.example.test/", "https://b.example.test/"},
				Formats:         []string{pipeline.FormatMarkdown},
				Render:          pipeline.RenderAuto,
				OnlyMainContent: true,
				TimeoutMs:       30000,
				MaxCharsPerPage: 12000,
				SpillToFiles:    false,
			},
		},
		{
			name: "explicit values",
			body: `{"urls":["https://a.example.test/"],"formats":["links"],"render":"http","onlyMainContent":false,` +
				`"timeoutMs":5000,"maxCharsPerPage":500,"spillToFiles":true}`,
			want: service.BatchRequest{
				URLs:            []string{"https://a.example.test/"},
				Formats:         []string{pipeline.FormatLinks},
				Render:          pipeline.RenderHTTP,
				OnlyMainContent: false,
				TimeoutMs:       5000,
				MaxCharsPerPage: 500,
				SpillToFiles:    true,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			svc := newFakeService()
			rec := serve(NewHandler(Config{Service: svc}), postJSON(batchPath, tt.body))
			assertStatus(t, rec, http.StatusOK)
			assertJSONHeaders(t, rec)
			if got := lastCall(t, svc, &svc.batches).req; !equalBatchRequest(got, tt.want) {
				t.Fatalf("service request = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// equalBatchRequest reports whether two batch requests hold the same values.
func equalBatchRequest(got, want service.BatchRequest) bool {
	return equalStrings(got.URLs, want.URLs) && equalStrings(got.Formats, want.Formats) && got.Render == want.Render &&
		got.OnlyMainContent == want.OnlyMainContent && got.TimeoutMs == want.TimeoutMs &&
		got.MaxCharsPerPage == want.MaxCharsPerPage && got.SpillToFiles == want.SpillToFiles
}

// TestBatchRouteAnswersServiceResult checks that the batch response is the JSON of the service result.
func TestBatchRouteAnswersServiceResult(t *testing.T) {
	t.Parallel()
	rec := serve(NewHandler(Config{Service: newFakeService()}),
		postJSON(batchPath, `{"urls":["https://example.test/"]}`))
	assertStatus(t, rec, http.StatusOK)
	assertJSONBody(t, rec, `{"summary":{"total":1,"succeeded":1,"blocked":0,"failed":0,"httpEngine":1,`+
		`"browserEngine":0,"elapsedMs":5},"results":[{"url":"https://example.test/","success":true,"markdown":"# A"}]}`)
}

// TestMapRouteDefaults checks that POST /v1/map passes the documented defaults to the service and answers the links
// and sources with the elapsed time.
func TestMapRouteDefaults(t *testing.T) {
	t.Parallel()
	svc := newFakeService()
	rec := serve(NewHandler(Config{Service: svc}), postJSON(mapPath, `{"url":"https://example.test/"}`))
	assertStatus(t, rec, http.StatusOK)
	assertJSONHeaders(t, rec)

	want := mapcrawl.Request{URL: "https://example.test/", Limit: 100, Timeout: 15 * time.Second}
	if got := lastCall(t, svc, &svc.maps).req; got != want {
		t.Fatalf("service request = %+v, want %+v", got, want)
	}
	obj := decodeObject(t, rec)
	if obj["success"] != true {
		t.Fatalf("success = %v, want true", obj["success"])
	}
	if links, _ := obj["links"].([]any); len(links) != 1 {
		t.Errorf("links = %v, want one link", obj["links"])
	}
	if sources, _ := obj["sources"].([]any); len(sources) != 1 || sources[0] != "sitemap" {
		t.Errorf("sources = %v, want [sitemap]", obj["sources"])
	}
	if elapsed, ok := obj["elapsedMs"].(float64); !ok || elapsed < 0 {
		t.Errorf("elapsedMs = %v, want a non-negative number", obj["elapsedMs"])
	}
}

// TestMapRouteExplicitValues checks that every map field reaches the service.
func TestMapRouteExplicitValues(t *testing.T) {
	t.Parallel()
	svc := newFakeService()
	body := `{"url":"https://example.test/","search":"docs","includeSubdomains":true,"limit":7,"timeoutMs":2500}`
	rec := serve(NewHandler(Config{Service: svc}), postJSON(mapPath, body))
	assertStatus(t, rec, http.StatusOK)
	want := mapcrawl.Request{
		URL: "https://example.test/", Search: "docs", IncludeSubdomains: true, Limit: 7,
		Timeout: 2500 * time.Millisecond,
	}
	if got := lastCall(t, svc, &svc.maps).req; got != want {
		t.Fatalf("service request = %+v, want %+v", got, want)
	}
}

// TestMapRouteEmptyListsAreArrays checks that an empty discovery answers empty JSON arrays, never null.
func TestMapRouteEmptyListsAreArrays(t *testing.T) {
	t.Parallel()
	svc := newFakeService()
	svc.mapFn = func(context.Context, mapcrawl.Request) (*mapcrawl.Result, error) {
		return &mapcrawl.Result{}, nil
	}
	rec := serve(NewHandler(Config{Service: svc}), postJSON(mapPath, `{"url":"https://example.test/"}`))
	assertStatus(t, rec, http.StatusOK)
	if !strings.Contains(rec.Body.String(), `"links":[]`) || !strings.Contains(rec.Body.String(), `"sources":[]`) {
		t.Fatalf("body = %s, want empty links and sources arrays", rec.Body.String())
	}
}

// TestUnknownPathIsNotFound checks that a path that no route serves answers 404 with an ErrorResponse.
func TestUnknownPathIsNotFound(t *testing.T) {
	t.Parallel()
	for _, target := range []string{"/nope", "/health", "/health/liveness/", "/v1/scrapes", "/v1/scrape/", "//v1/scrape"} {
		t.Run(target, func(t *testing.T) {
			t.Parallel()
			rec := serve(NewHandler(Config{Service: newFakeService()}), httptest.NewRequest(http.MethodGet, target, nil))
			assertStatus(t, rec, http.StatusNotFound)
			assertJSONHeaders(t, rec)
			assertErrorBody(t, rec, "INVALID_REQUEST", "no such route")
		})
	}
}

// TestWrongMethodIsNotAllowed checks that a method that a route does not accept answers 405 with the Allow header of
// the route.
func TestWrongMethodIsNotAllowed(t *testing.T) {
	t.Parallel()
	tests := []struct {
		method string
		target string
		allow  string
	}{
		{http.MethodPost, livenessPath, http.MethodGet},
		{http.MethodDelete, readinessPath, http.MethodGet},
		{http.MethodPut, metricsPath, http.MethodGet},
		{http.MethodGet, scrapePath, http.MethodPost},
		{http.MethodPut, batchPath, http.MethodPost},
		{http.MethodHead, mapPath, http.MethodPost},
	}
	for _, tt := range tests {
		t.Run(tt.method+" "+tt.target, func(t *testing.T) {
			t.Parallel()
			svc := newFakeService()
			rec := serve(NewHandler(Config{Service: svc}), httptest.NewRequest(tt.method, tt.target, nil))
			assertStatus(t, rec, http.StatusMethodNotAllowed)
			assertJSONHeaders(t, rec)
			assertErrorBody(t, rec, "INVALID_REQUEST", "method not allowed")
			if got := rec.Header().Get("Allow"); got != tt.allow {
				t.Errorf("Allow = %q, want %q", got, tt.allow)
			}
			if n := callCount(svc, &svc.scrapes) + callCount(svc, &svc.batches) + callCount(svc, &svc.maps); n != 0 {
				t.Errorf("the service was called %d times for a refused method", n)
			}
		})
	}
}

// TestMCPRoute checks that /mcp reaches the MCP handler with every method and answers 404 when there is none.
func TestMCPRoute(t *testing.T) {
	t.Parallel()
	mcp := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Mcp-Route", r.Method+" "+r.URL.Path)
		w.WriteHeader(http.StatusAccepted)
	})
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			h := NewHandler(Config{Service: newFakeService(), MCP: mcp})
			req := httptest.NewRequest(method, "/mcp", strings.NewReader("{}"))
			req.Header.Set("Content-Type", "text/event-stream")
			rec := serve(h, req)
			assertStatus(t, rec, http.StatusAccepted)
			if want := method + " /mcp"; rec.Header().Get("X-Mcp-Route") != want {
				t.Fatalf("X-Mcp-Route = %q, want %q", rec.Header().Get("X-Mcp-Route"), want)
			}
		})
	}

	t.Run("not mounted", func(t *testing.T) {
		t.Parallel()
		rec := serve(NewHandler(Config{Service: newFakeService()}), postJSON("/mcp", `{}`))
		assertStatus(t, rec, http.StatusNotFound)
		assertErrorBody(t, rec, "INVALID_REQUEST", "no such route")
	})
}

// TestNoCORSHeaders checks that a preflight and a normal response carry no Access-Control headers.
func TestNoCORSHeaders(t *testing.T) {
	t.Parallel()
	h := NewHandler(Config{Service: newFakeService()})

	preflight := httptest.NewRequest(http.MethodOptions, scrapePath, nil)
	preflight.Header.Set("Origin", "https://evil.example")
	preflight.Header.Set("Access-Control-Request-Method", "POST")
	live := httptest.NewRequest(http.MethodGet, livenessPath, nil)
	live.Header.Set("Origin", "https://evil.example")

	for _, req := range []*http.Request{preflight, live} {
		rec := serve(h, req)
		for name := range rec.Header() {
			if strings.HasPrefix(strings.ToLower(name), "access-control-") {
				t.Errorf("%s %s: header %s is set", req.Method, req.URL.Path, name)
			}
		}
	}
}

// TestJSONHeadersOnEveryJSONResponse checks the Content-Type and Cache-Control headers of every kind of response,
// including the failed ones. Every case runs with the Host check and the Bearer check on.
func TestJSONHeadersOnEveryJSONResponse(t *testing.T) {
	t.Parallel()
	const allowedHost = "127.0.0.1:4242"
	authorized := "Bearer " + testToken
	tests := []struct {
		name        string
		method      string
		target      string
		body        string
		contentType string
		host        string
		auth        string
		wantStatus  int
	}{
		{name: "liveness", method: http.MethodGet, target: livenessPath, host: allowedHost, wantStatus: http.StatusOK},
		{name: "readiness", method: http.MethodGet, target: readinessPath, host: allowedHost, auth: authorized,
			wantStatus: http.StatusOK},
		{name: "metrics", method: http.MethodGet, target: metricsPath, host: allowedHost, auth: authorized,
			wantStatus: http.StatusOK},
		{name: "scrape", method: http.MethodPost, target: scrapePath, body: `{"url":"https://example.test/"}`,
			contentType: "application/json", host: allowedHost, auth: authorized, wantStatus: http.StatusOK},
		{name: "batch", method: http.MethodPost, target: batchPath, body: `{"urls":["https://example.test/"]}`,
			contentType: "application/json", host: allowedHost, auth: authorized, wantStatus: http.StatusOK},
		{name: "map", method: http.MethodPost, target: mapPath, body: `{"url":"https://example.test/"}`,
			contentType: "application/json", host: allowedHost, auth: authorized, wantStatus: http.StatusOK},
		{name: "not found", method: http.MethodGet, target: "/nope", host: allowedHost, auth: authorized,
			wantStatus: http.StatusNotFound},
		{name: "method not allowed", method: http.MethodDelete, target: scrapePath, host: allowedHost, auth: authorized,
			wantStatus: http.StatusMethodNotAllowed},
		{name: "unsupported media type", method: http.MethodPost, target: scrapePath, body: `{}`,
			contentType: "text/plain", host: allowedHost, auth: authorized, wantStatus: http.StatusUnsupportedMediaType},
		{name: "invalid request", method: http.MethodPost, target: scrapePath, body: `{"url":"x","bogus":1}`,
			contentType: "application/json", host: allowedHost, auth: authorized, wantStatus: http.StatusBadRequest},
		{name: "unauthorized", method: http.MethodGet, target: metricsPath, host: allowedHost, wantStatus: http.StatusUnauthorized},
		{name: "forbidden host", method: http.MethodGet, target: metricsPath, host: "evil.example", auth: authorized,
			wantStatus: http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := NewHandler(Config{Service: newFakeService(), CheckHost: true, RequireAuth: true, AuthToken: testToken})
			req := httptest.NewRequest(tt.method, tt.target, strings.NewReader(tt.body))
			req.Host = tt.host
			if tt.auth != "" {
				req.Header.Set("Authorization", tt.auth)
			}
			if tt.contentType != "" {
				req.Header.Set("Content-Type", tt.contentType)
			}
			rec := serve(h, req)
			assertStatus(t, rec, tt.wantStatus)
			assertJSONHeaders(t, rec)
		})
	}
}

// TestRequestDeadline checks that the service call of each operation gets a deadline timeoutMs plus 10 s away.
func TestRequestDeadline(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		target  string
		body    string
		timeout time.Duration
	}{
		{name: "scrape", target: scrapePath, body: `{"url":"https://example.test/","timeoutMs":2000}`,
			timeout: 2 * time.Second},
		{name: "batch", target: batchPath, body: `{"urls":["https://example.test/"],"timeoutMs":5000}`,
			timeout: 5 * time.Second},
		{name: "map", target: mapPath, body: `{"url":"https://example.test/","timeoutMs":3000}`,
			timeout: 3 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			svc := newFakeService()
			h := NewHandler(Config{Service: svc})
			start := time.Now()
			rec := serve(h, postJSON(tt.target, tt.body))
			assertStatus(t, rec, http.StatusOK)

			var deadline time.Time
			var hasDeadline bool
			switch tt.name {
			case "scrape":
				c := lastCall(t, svc, &svc.scrapes)
				deadline, hasDeadline = c.deadline, c.hasDeadline
			case "batch":
				c := lastCall(t, svc, &svc.batches)
				deadline, hasDeadline = c.deadline, c.hasDeadline
			default:
				c := lastCall(t, svc, &svc.maps)
				deadline, hasDeadline = c.deadline, c.hasDeadline
			}
			if !hasDeadline {
				t.Fatal("the service context has no deadline")
			}
			got := deadline.Sub(start)
			want := tt.timeout + requestGrace
			if got < want || got > want+5*time.Second {
				t.Fatalf("deadline after start = %v, want %v plus the handler delay", got, want)
			}
		})
	}
}

// TestServiceErrorsAreMapped checks that a webtile-scrape error from the service answers its status and code with its
// message, and that the cause of the error stays out of the body.
func TestServiceErrorsAreMapped(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		err         error
		wantStatus  int
		wantCode    string
		wantMessage string
	}{
		{
			name:        "invalid request",
			err:         rcerr.New(rcerr.CodeInvalidRequest, "limit must be between 1 and 1000"),
			wantStatus:  http.StatusBadRequest,
			wantCode:    "INVALID_REQUEST",
			wantMessage: "limit must be between 1 and 1000",
		},
		{
			name:        "upstream timeout hides its cause",
			err:         rcerr.Wrap(rcerr.CodeUpstreamTimeout, "target did not answer", errors.New("dial tcp secret-host:443")),
			wantStatus:  http.StatusGatewayTimeout,
			wantCode:    "UPSTREAM_TIMEOUT",
			wantMessage: "target did not answer",
		},
		{
			name:        "challenge",
			err:         rcerr.New(rcerr.CodeChallengeBlocked, "challenge persisted"),
			wantStatus:  http.StatusBadGateway,
			wantCode:    "CHALLENGE_BLOCKED",
			wantMessage: "challenge persisted",
		},
		{
			name:        "plain error",
			err:         errors.New("disk on fire"),
			wantStatus:  http.StatusInternalServerError,
			wantCode:    "INTERNAL_ERROR",
			wantMessage: "internal error",
		},
	}
	operations := []struct {
		name   string
		target string
		body   string
		fail   func(svc *fakeService, err error)
	}{
		{
			name: "scrape", target: scrapePath, body: `{"url":"https://example.test/"}`,
			fail: func(svc *fakeService, err error) {
				svc.scrapeFn = func(context.Context, pipeline.Request) (*pipeline.Result, error) { return nil, err }
			},
		},
		{
			name: "batch", target: batchPath, body: `{"urls":["https://example.test/"]}`,
			fail: func(svc *fakeService, err error) {
				svc.batchFn = func(context.Context, service.BatchRequest) (*service.BatchResult, error) { return nil, err }
			},
		},
		{
			name: "map", target: mapPath, body: `{"url":"https://example.test/"}`,
			fail: func(svc *fakeService, err error) {
				svc.mapFn = func(context.Context, mapcrawl.Request) (*mapcrawl.Result, error) { return nil, err }
			},
		},
	}
	for _, op := range operations {
		for _, tt := range tests {
			t.Run(op.name+" "+tt.name, func(t *testing.T) {
				t.Parallel()
				svc := newFakeService()
				op.fail(svc, tt.err)
				rec := serve(NewHandler(Config{Service: svc}), postJSON(op.target, op.body))
				assertStatus(t, rec, tt.wantStatus)
				assertJSONHeaders(t, rec)
				assertErrorBody(t, rec, tt.wantCode, tt.wantMessage)
				if strings.Contains(rec.Body.String(), "secret-host") || strings.Contains(rec.Body.String(), "disk on fire") {
					t.Fatalf("body %s leaks the cause of the error", rec.Body.String())
				}
			})
		}
	}
}

// TestInternalErrorIsLoggedWithItsCause checks that an error outside the rcerr package is logged with its text while
// the response carries only the generic message.
func TestInternalErrorIsLoggedWithItsCause(t *testing.T) {
	t.Parallel()
	svc := newFakeService()
	svc.scrapeFn = func(context.Context, pipeline.Request) (*pipeline.Result, error) {
		return nil, errors.New("disk on fire")
	}
	logs := newSyncBuffer()
	rec := serve(NewHandler(Config{Service: svc, Logger: newLogger(logs)}), postJSON(scrapePath, `{"url":"https://example.test/"}`))
	assertStatus(t, rec, http.StatusInternalServerError)
	assertErrorBody(t, rec, "INTERNAL_ERROR", "internal error")
	if !strings.Contains(logs.String(), "level=ERROR") || !strings.Contains(logs.String(), "disk on fire") {
		t.Fatalf("log = %s, want an ERROR record with the cause", logs.String())
	}
}

// TestClientCancelWritesNothing checks that a request whose client has gone away gets no response and no error record.
func TestClientCancelWritesNothing(t *testing.T) {
	t.Parallel()
	svc := newFakeService()
	svc.scrapeFn = func(ctx context.Context, _ pipeline.Request) (*pipeline.Result, error) {
		return nil, fmt.Errorf("fetch: %w", ctx.Err())
	}
	logs := newSyncBuffer()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := postJSON(scrapePath, `{"url":"https://example.test/"}`).WithContext(ctx)

	rec := serve(NewHandler(Config{Service: svc, Logger: newLogger(logs)}), req)
	if rec.Body.Len() != 0 || rec.Header().Get("Content-Type") != "" {
		t.Fatalf("response was written for a canceled client: %d bytes, Content-Type %q", rec.Body.Len(), rec.Header().Get("Content-Type"))
	}
	if strings.Contains(logs.String(), "level=ERROR") {
		t.Fatalf("log = %s, want no ERROR record for a canceled client", logs.String())
	}
	if callCount(svc, &svc.scrapes) != 1 {
		t.Fatal("the service was not called")
	}
}

// TestPanicIsRecoveredAndServerKeepsServing checks that a panic of the service answers 500 INTERNAL_ERROR, logs the
// panic, and leaves the server able to answer the next request.
func TestPanicIsRecoveredAndServerKeepsServing(t *testing.T) {
	t.Parallel()
	svc := newFakeService()
	svc.scrapeFn = func(context.Context, pipeline.Request) (*pipeline.Result, error) {
		panic("boom")
	}
	logs := newSyncBuffer()
	srv := httptest.NewServer(NewHandler(Config{Service: svc, Logger: newLogger(logs)}))
	t.Cleanup(srv.Close)

	resp, err := srv.Client().Post(srv.URL+scrapePath, "application/json", strings.NewReader(`{"url":"https://example.test/"}`))
	if err != nil {
		t.Fatalf("scrape request: %v", err)
	}
	var body ErrorResponse
	decodeErr := json.NewDecoder(resp.Body).Decode(&body)
	_ = resp.Body.Close()
	if decodeErr != nil {
		t.Fatalf("panic response is not an ErrorResponse: %v", decodeErr)
	}
	if resp.StatusCode != http.StatusInternalServerError || body.Code != "INTERNAL_ERROR" || body.Error != "internal error" {
		t.Fatalf("panic response = %d %+v, want 500 INTERNAL_ERROR internal error", resp.StatusCode, body)
	}
	if !strings.Contains(logs.String(), "boom") || !strings.Contains(logs.String(), "level=ERROR") {
		t.Fatalf("log = %s, want an ERROR record with the panic value", logs.String())
	}

	live, err := srv.Client().Get(srv.URL + livenessPath)
	if err != nil {
		t.Fatalf("liveness after the panic: %v", err)
	}
	defer func() { _ = live.Body.Close() }()
	if live.StatusCode != http.StatusOK {
		t.Fatalf("liveness after the panic = %d, want 200", live.StatusCode)
	}
}

// TestHostAndAuthOrder checks that the Host check runs before the Bearer check: a forbidden host is refused with 403
// even when the token is right, and an allowed host without a token is refused with 401.
func TestHostAndAuthOrder(t *testing.T) {
	t.Parallel()
	h := NewHandler(Config{Service: newFakeService(), CheckHost: true, RequireAuth: true, AuthToken: testToken})

	forbidden := httptest.NewRequest(http.MethodGet, metricsPath, nil)
	forbidden.Host = "evil.example"
	forbidden.Header.Set("Authorization", "Bearer "+testToken)
	rec := serve(h, forbidden)
	assertStatus(t, rec, http.StatusForbidden)
	assertErrorBody(t, rec, "FORBIDDEN_HOST", "host is not allowed on this listener")

	unauthenticated := httptest.NewRequest(http.MethodGet, metricsPath, nil)
	unauthenticated.Host = "127.0.0.1:4242"
	rec = serve(h, unauthenticated)
	assertStatus(t, rec, http.StatusUnauthorized)
}

// TestRefusedBeforeBodyAnswersAtOnce checks that a request refused before its body is read is answered at once, although
// the client sent a Content-Length and no body bytes, and that the answer closes the connection.
func TestRefusedBeforeBodyAnswersAtOnce(t *testing.T) {
	t.Parallel()
	const wantLimit = time.Second
	tests := []struct {
		name       string
		handler    Config
		head       string
		wantStatus int
	}{
		{
			name:       "401 without bearer token",
			handler:    Config{Service: newFakeService(), RequireAuth: true, AuthToken: testToken},
			head:       "POST /v1/scrape HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n",
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "401 with chunked body and no bearer token",
			handler:    Config{Service: newFakeService(), RequireAuth: true, AuthToken: testToken},
			head:       "POST /v1/scrape HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\n\r\n",
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "403 for a host that is not allowed",
			handler:    Config{Service: newFakeService(), CheckHost: true},
			head:       "POST /v1/scrape HTTP/1.1\r\nHost: evil.example\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n",
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "404 for an unknown path",
			handler:    Config{Service: newFakeService()},
			head:       "POST /nope HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "405 for a wrong method",
			handler:    Config{Service: newFakeService()},
			head:       "GET /v1/scrape HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n",
			wantStatus: http.StatusMethodNotAllowed,
		},
		{
			name:       "415 for a media type that is not JSON",
			handler:    Config{Service: newFakeService()},
			head:       "POST /v1/scrape HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Type: text/plain\r\nContent-Length: 100\r\n\r\n",
			wantStatus: http.StatusUnsupportedMediaType,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := newTestServer(t, NewHandler(tt.handler))
			c := dialRaw(t, srv)
			c.write(t, tt.head)

			ans := c.answer(t, wantLimit)
			if ans.status != tt.wantStatus {
				t.Fatalf("status = %d, want %d; body %s", ans.status, tt.wantStatus, ans.body)
			}
			if !ans.closes {
				t.Error("the answer does not close the connection; want Connection: close")
			}
		})
	}
}

// TestUnreadBodyOnGETIsAnsweredAtOnce checks that a GET request that announces a body and sends none is answered within a
// second and closes the connection. The liveness route needs no token; the readiness, metrics and MCP routes are answered
// with the token that RequireAuth demands, and the MCP route also without auth when it is not required.
func TestUnreadBodyOnGETIsAnsweredAtOnce(t *testing.T) {
	t.Parallel()
	const wantLimit = time.Second
	mcp := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	})
	bearer := "Authorization: Bearer " + testToken + "\r\n"
	tests := []struct {
		name       string
		cfg        Config
		target     string
		auth       string
		wantStatus int
	}{
		{name: "liveness without a token", cfg: Config{RequireAuth: true, AuthToken: testToken},
			target: livenessPath, wantStatus: http.StatusOK},
		{name: "liveness without auth", cfg: Config{}, target: livenessPath, wantStatus: http.StatusOK},
		{name: "readiness with token", cfg: Config{RequireAuth: true, AuthToken: testToken},
			target: readinessPath, auth: bearer, wantStatus: http.StatusOK},
		{name: "metrics with token", cfg: Config{RequireAuth: true, AuthToken: testToken},
			target: metricsPath, auth: bearer, wantStatus: http.StatusOK},
		{name: "mcp with token", cfg: Config{RequireAuth: true, AuthToken: testToken, MCP: mcp},
			target: mcpPath, auth: bearer, wantStatus: http.StatusAccepted},
		{name: "mcp without auth", cfg: Config{MCP: mcp}, target: mcpPath, wantStatus: http.StatusAccepted},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.cfg.Service = newFakeService()
			srv := newTestServer(t, NewHandler(tt.cfg))
			c := dialRaw(t, srv)
			c.write(t, "GET "+tt.target+" HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Length: 1000\r\n"+tt.auth+"\r\n")

			ans := c.answer(t, wantLimit)
			if ans.status != tt.wantStatus {
				t.Fatalf("status = %d, want %d; body %s", ans.status, tt.wantStatus, ans.body)
			}
			if !ans.closes {
				t.Error("the answer does not close the connection; want Connection: close")
			}
		})
	}
}

// TestMCPStreamingGETIsNotCutByBodyDeadline checks that a GET of /mcp that streams for longer than bodyReadTimeout still
// delivers every chunk: the body deadline applies only to a POST, which reads its body.
func TestMCPStreamingGETIsNotCutByBodyDeadline(t *testing.T) {
	withBodyReadTimeout(t, 100*time.Millisecond)
	mcp := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "first\n")
		w.(http.Flusher).Flush()
		time.Sleep(500 * time.Millisecond)
		_, _ = io.WriteString(w, "second\n")
	})
	srv := newTestServer(t, NewHandler(Config{Service: newFakeService(), MCP: mcp}))
	resp, err := srv.Client().Get(srv.URL + mcpPath)
	if err != nil {
		t.Fatalf("GET /mcp: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read the stream: %v; got %q", err, body)
	}
	if string(body) != "first\nsecond\n" {
		t.Fatalf("stream = %q, want both chunks", body)
	}
}

// TestMCPInitializeThroughHandler checks that a normal MCP initialize request, with a body that the handler reads before
// the MCP server runs, is answered with the server information of Webtile.
func TestMCPInitializeThroughHandler(t *testing.T) {
	t.Parallel()
	mcp := mcpserver.StreamableHTTPHandler(mcpserver.NewServer(newFakeService(), "test"))
	srv := newTestServer(t, NewHandler(Config{Service: newFakeService(), MCP: mcp}))
	const initialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18",` +
		`"capabilities":{},"clientInfo":{"name":"test-client","version":"v0.0.1"}}}`
	req, err := http.NewRequest(http.MethodPost, srv.URL+mcpPath, strings.NewReader(initialize))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("POST /mcp: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read answer: %v", err)
	}
	text := string(body)
	if resp.StatusCode != http.StatusOK ||
		!strings.Contains(text, `"name":"webtile-scrape"`) ||
		!strings.Contains(text, `"title":"Webtile Scrape"`) ||
		!strings.Contains(text, `"websiteUrl":"https://webtile.sh/scrape/"`) {
		t.Fatalf("initialize answer = %d %s, want 200 with webtile-scrape server identity", resp.StatusCode, body)
	}
}

// TestUnreadBodyConnectionIsClosedAfterAnswer checks that a request which announces a body and sends none is answered, and
// that the server then closes the connection within bodyReadTimeout plus a second. net/http drains the unread body after
// the answer, and the read deadline that closeUnreadBody sets is what bounds that drain. The test must not run in parallel.
func TestUnreadBodyConnectionIsClosedAfterAnswer(t *testing.T) {
	withBodyReadTimeout(t, 200*time.Millisecond)
	mcp := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	})
	tests := []struct {
		name       string
		cfg        Config
		head       string
		wantStatus int
	}{
		{
			name:       "GET liveness with a body",
			cfg:        Config{},
			head:       "GET /health/liveness HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Length: 1000\r\n\r\n",
			wantStatus: http.StatusOK,
		},
		{
			name:       "401 refusal with a body",
			cfg:        Config{RequireAuth: true, AuthToken: testToken},
			head:       "GET /health/readiness HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Length: 1000\r\n\r\n",
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "GET of /mcp with a body",
			cfg:        Config{MCP: mcp},
			head:       "GET /mcp HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Length: 1000\r\n\r\n",
			wantStatus: http.StatusAccepted,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.cfg.Service = newFakeService()
			srv := newTestServer(t, NewHandler(tt.cfg))
			c := dialRaw(t, srv)
			c.write(t, tt.head)

			if ans := c.answer(t, time.Second); ans.status != tt.wantStatus {
				t.Fatalf("status = %d, want %d; body %s", ans.status, tt.wantStatus, ans.body)
			}
			if err := c.conn.SetReadDeadline(time.Now().Add(bodyReadTimeout + time.Second)); err != nil {
				t.Fatalf("SetReadDeadline: %v", err)
			}
			_, err := c.conn.Read(make([]byte, 1))
			if !errors.Is(err, io.EOF) {
				t.Fatalf("after the answer the read returned %v, want io.EOF: the server kept the connection open", err)
			}
		})
	}
}

// TestJSONResponseIsNotHTMLEscaped checks that <, > and & in a JSON answer are sent as they are, not as \u003c, \u003e and
// \u0026: the answer is never embedded in a page, and the escaped form costs six bytes per character.
func TestJSONResponseIsNotHTMLEscaped(t *testing.T) {
	t.Parallel()
	svc := newFakeService()
	svc.scrapeFn = func(context.Context, pipeline.Request) (*pipeline.Result, error) {
		return &pipeline.Result{Markdown: "<b>&"}, nil
	}
	rec := serve(NewHandler(Config{Service: svc}), postJSON(scrapePath, `{"url":"https://example.test/"}`))
	assertStatus(t, rec, http.StatusOK)
	assertJSONHeaders(t, rec)
	if !strings.Contains(rec.Body.String(), "<b>&") {
		t.Fatalf("body = %s, want the markup characters unescaped", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), `\u003c`) || strings.Contains(rec.Body.String(), `\u0026`) {
		t.Fatalf("body = %s, want no \\u escapes for markup characters", rec.Body.String())
	}
}

// TestExtraRoutesInheritMiddlewareAndProtectBuiltIns verifies that Config.ExtraRoutes inherits Host validation, Bearer
// authentication, 405 Method Not Allowed handling, and panic recovery, while ignoring invalid entries and never
// overwriting core platform routes, Webtile Scrape routes, /mcp, or earlier extra routes.
func TestExtraRoutesInheritMiddlewareAndProtectBuiltIns(t *testing.T) {
	t.Parallel()

	logBuf := newSyncBuffer()
	logger := newLogger(logBuf)
	mcpHit := false
	mcpHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mcpHit = true
		w.WriteHeader(http.StatusAccepted)
	})
	h := NewHandler(Config{
		Service:     newFakeService(),
		MCP:         mcpHandler,
		CheckHost:   true,
		RequireAuth: true,
		AuthToken:   testToken,
		Logger:      logger,
		ExtraRoutes: []Route{
			// Invalid entries must be ignored cleanly.
			{Path: "", Method: http.MethodGet, Handler: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }},
			{Path: "/v1/no-method", Method: "", Handler: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }},
			{Path: "/v1/nil-handler", Method: http.MethodGet, Handler: nil},
			// Attempts to overwrite core, scrape, or /mcp routes must be ignored.
			{Path: livenessPath, Method: http.MethodGet, Handler: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }},
			{Path: scrapePath, Method: http.MethodPost, Handler: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }},
			{Path: mcpPath, Method: http.MethodPost, Handler: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }},
			// Valid extra route + duplicate that must not overwrite it.
			{Path: "/v1/custom", Method: http.MethodPost, Handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, `{"ok":true}`)
			}},
			{Path: "/v1/custom", Method: http.MethodPost, Handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusTeapot)
			}},
			// Panicking extra route to verify panic recovery.
			{Path: "/v1/boom", Method: http.MethodGet, Handler: func(http.ResponseWriter, *http.Request) {
				panic("extra route exploded")
			}},
		},
	})

	authedReq := func(method, path string, body io.Reader) *http.Request {
		req := httptest.NewRequest(method, path, body)
		req.Host = "127.0.0.1:4242"
		req.Header.Set("Authorization", "Bearer "+testToken)
		return req
	}

	// Host validation applies to ExtraRoutes.
	badHost := httptest.NewRequest(http.MethodPost, "/v1/custom", nil)
	badHost.Host = "evil.example"
	badHost.Header.Set("Authorization", "Bearer "+testToken)
	rec := serve(h, badHost)
	assertStatus(t, rec, http.StatusForbidden)
	assertErrorBody(t, rec, forbiddenHostCode, "host is not allowed on this listener")

	// Bearer auth applies to ExtraRoutes.
	noAuth := httptest.NewRequest(http.MethodPost, "/v1/custom", nil)
	noAuth.Host = "127.0.0.1:4242"
	rec = serve(h, noAuth)
	assertStatus(t, rec, http.StatusUnauthorized)
	assertErrorBody(t, rec, string(rcerr.CodeUnauthorized), "missing or invalid bearer token")

	// Wrong HTTP method returns 405 with Allow header.
	rec = serve(h, authedReq(http.MethodGet, "/v1/custom", nil))
	assertStatus(t, rec, http.StatusMethodNotAllowed)
	if got := rec.Header().Get("Allow"); got != http.MethodPost {
		t.Errorf("Allow = %q, want %q", got, http.MethodPost)
	}

	// Valid request hits the first extra route (duplicate did not overwrite).
	rec = serve(h, authedReq(http.MethodPost, "/v1/custom", nil))
	assertStatus(t, rec, http.StatusOK)
	if got := strings.TrimSpace(rec.Body.String()); got != `{"ok":true}` {
		t.Errorf("body = %q, want %q", got, `{"ok":true}`)
	}

	// Panic in extra route is recovered as 500 INTERNAL_ERROR and logged.
	rec = serve(h, authedReq(http.MethodGet, "/v1/boom", nil))
	assertStatus(t, rec, http.StatusInternalServerError)
	assertErrorBody(t, rec, string(rcerr.CodeInternal), "internal error")
	if !strings.Contains(logBuf.String(), "extra route exploded") {
		t.Errorf("panic log missing message:\n%s", logBuf.String())
	}

	// Invalid extra routes were not mounted.
	assertStatus(t, serve(h, authedReq(http.MethodGet, "/v1/no-method", nil)), http.StatusNotFound)
	assertStatus(t, serve(h, authedReq(http.MethodGet, "/v1/nil-handler", nil)), http.StatusNotFound)

	// Built-in routes (/health/liveness, /v1/scrape, /mcp) were not overwritten.
	livenessReq := httptest.NewRequest(http.MethodGet, livenessPath, nil)
	livenessReq.Host = "127.0.0.1:4242"
	rec = serve(h, livenessReq)
	assertStatus(t, rec, http.StatusOK)
	assertJSONBody(t, rec, `{"status":"ok","version":"1.2.3"}`)

	scrapeReq := postJSON(scrapePath, `{"url":"https://example.test/"}`)
	scrapeReq.Host = "127.0.0.1:4242"
	scrapeReq.Header.Set("Authorization", "Bearer "+testToken)
	assertStatus(t, serve(h, scrapeReq), http.StatusOK)

	rec = serve(h, authedReq(http.MethodPost, mcpPath, strings.NewReader(`{}`)))
	assertStatus(t, rec, http.StatusAccepted)
	if !mcpHit {
		t.Errorf("/mcp handler was not reached")
	}
}
