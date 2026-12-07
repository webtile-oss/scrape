package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/webtile-oss/scrape/internal/mapcrawl"
	"github.com/webtile-oss/scrape/internal/metrics"
	"github.com/webtile-oss/scrape/internal/pipeline"
	"github.com/webtile-oss/scrape/internal/service"
)

// recorded is one call that the fake service received, with the deadline of the context it got.
type recorded[T any] struct {
	req         T
	deadline    time.Time
	hasDeadline bool
}

// fakeService is a service.Service that records the requests it receives. Each function field replaces the canned
// answer of its operation.
type fakeService struct {
	scrapeFn  func(context.Context, pipeline.Request) (*pipeline.Result, error)
	batchFn   func(context.Context, service.BatchRequest) (*service.BatchResult, error)
	mapFn     func(context.Context, mapcrawl.Request) (*mapcrawl.Result, error)
	readiness service.Readiness
	health    service.Health
	snapshot  metrics.Snapshot

	mu      sync.Mutex
	scrapes []recorded[pipeline.Request]
	batches []recorded[service.BatchRequest]
	maps    []recorded[mapcrawl.Request]
}

// newFakeService returns a fake that is ready, has a browser, uses direct egress and reports version 1.2.3.
func newFakeService() *fakeService {
	return &fakeService{
		readiness: service.Readiness{Ready: true, BrowserAvailable: true, EgressMode: "direct"},
		health:    service.Health{Status: "ok", Version: "1.2.3"},
	}
}

// Scrape records the call and answers with scrapeFn, or with cannedScrapeResult when scrapeFn is nil.
func (f *fakeService) Scrape(ctx context.Context, req pipeline.Request) (*pipeline.Result, error) {
	record(ctx, f, &f.scrapes, req)
	if f.scrapeFn != nil {
		return f.scrapeFn(ctx, req)
	}
	return cannedScrapeResult(), nil
}

// Batch records the call and answers with batchFn, or with cannedBatchResult when batchFn is nil.
func (f *fakeService) Batch(ctx context.Context, req service.BatchRequest) (*service.BatchResult, error) {
	record(ctx, f, &f.batches, req)
	if f.batchFn != nil {
		return f.batchFn(ctx, req)
	}
	return cannedBatchResult(), nil
}

// Map records the call and answers with mapFn, or with cannedMapResult when mapFn is nil.
func (f *fakeService) Map(ctx context.Context, req mapcrawl.Request) (*mapcrawl.Result, error) {
	record(ctx, f, &f.maps, req)
	if f.mapFn != nil {
		return f.mapFn(ctx, req)
	}
	return &mapcrawl.Result{Links: []string{"https://example.test/a"}, Sources: []string{"sitemap"}}, nil
}

// Health returns the configured health document.
func (f *fakeService) Health() service.Health {
	return f.health
}

// Ready returns the configured readiness document.
func (f *fakeService) Ready() service.Readiness {
	return f.readiness
}

// Metrics returns the configured snapshot.
func (f *fakeService) Metrics() metrics.Snapshot {
	return f.snapshot
}

// record appends one call to calls under the fake's lock.
func record[T any](ctx context.Context, f *fakeService, calls *[]recorded[T], req T) {
	deadline, ok := ctx.Deadline()
	f.mu.Lock()
	defer f.mu.Unlock()
	*calls = append(*calls, recorded[T]{req: req, deadline: deadline, hasDeadline: ok})
}

// lastCall returns the most recent call in calls and fails the test when there was none.
func lastCall[T any](t *testing.T, f *fakeService, calls *[]recorded[T]) recorded[T] {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(*calls) == 0 {
		t.Fatal("the service was not called")
	}
	return (*calls)[len(*calls)-1]
}

// callCount returns how many calls calls holds.
func callCount[T any](f *fakeService, calls *[]recorded[T]) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(*calls)
}

// cannedScrapeResult returns a scrape result with every output field filled.
func cannedScrapeResult() *pipeline.Result {
	return &pipeline.Result{
		Markdown:   "# Title",
		HTML:       "<h1>Title</h1>",
		RawHTML:    "<html><h1>Title</h1></html>",
		Links:      []string{"https://example.test/a"},
		Images:     []string{"https://example.test/a.png"},
		Screenshot: "data:image/png;base64,AAAA",
		Metadata: pipeline.Metadata{
			Title:      "Title",
			SourceURL:  "https://example.test/",
			URL:        "https://example.test/",
			StatusCode: 200,
			Engine:     "http",
		},
	}
}

// cannedBatchResult returns a batch with one successful item.
func cannedBatchResult() *service.BatchResult {
	return &service.BatchResult{
		Summary: service.BatchSummary{Total: 1, Succeeded: 1, HTTPEngine: 1, ElapsedMs: 5},
		Results: []service.BatchItem{{URL: "https://example.test/", Success: true, Markdown: "# A"}},
	}
}

// serve sends req to h and returns the recorded response.
func serve(h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// postJSON returns a POST request to target whose body is body and whose media type is application/json.
func postJSON(target, body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	return req
}

// decodeObject decodes the response body into a generic JSON object.
func decodeObject(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &obj); err != nil {
		t.Fatalf("response body is not a JSON object: %v; body %s", err, rec.Body.String())
	}
	return obj
}

// readErrorResponse decodes the response body as an ErrorResponse.
func readErrorResponse(t *testing.T, rec *httptest.ResponseRecorder) ErrorResponse {
	t.Helper()
	var body ErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("response body is not an ErrorResponse: %v; body %s", err, rec.Body.String())
	}
	return body
}

// assertStatus fails the test when the response status is not want.
func assertStatus(t *testing.T, rec *httptest.ResponseRecorder, want int) {
	t.Helper()
	if rec.Code != want {
		t.Fatalf("status = %d, want %d; body %s", rec.Code, want, rec.Body.String())
	}
}

// assertErrorBody fails the test unless the response is an ErrorResponse with the given code and message.
func assertErrorBody(t *testing.T, rec *httptest.ResponseRecorder, wantCode, wantMessage string) {
	t.Helper()
	got := readErrorResponse(t, rec)
	if got.Success || got.Code != wantCode || got.Error != wantMessage {
		t.Fatalf("error body = %+v, want success false, code %q, error %q", got, wantCode, wantMessage)
	}
}

// assertJSONBody fails the test unless the response body is the JSON document want, compared as values.
func assertJSONBody(t *testing.T, rec *httptest.ResponseRecorder, want string) {
	t.Helper()
	var gotValue, wantValue any
	if err := json.Unmarshal(rec.Body.Bytes(), &gotValue); err != nil {
		t.Fatalf("response body is not JSON: %v; body %s", err, rec.Body.String())
	}
	if err := json.Unmarshal([]byte(want), &wantValue); err != nil {
		t.Fatalf("test expectation is not JSON: %v", err)
	}
	if !reflect.DeepEqual(gotValue, wantValue) {
		t.Fatalf("body = %s, want %s", rec.Body.String(), want)
	}
}

// assertJSONHeaders fails the test unless the response has the JSON content type and no-store caching.
func assertJSONHeaders(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if got := rec.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q, want application/json; charset=utf-8", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
}

// syncBuffer is a bytes.Buffer that the server goroutines and the test may use at the same time.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// newSyncBuffer returns an empty syncBuffer.
func newSyncBuffer() *syncBuffer {
	return &syncBuffer{}
}

// Write appends p to the buffer.
func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// String returns the buffered text.
func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// newLogger returns a debug-level text logger that writes to buf.
func newLogger(buf *syncBuffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// ptr returns a pointer to a copy of v, for the optional fields of the wire types.
func ptr[T any](v T) *T {
	return &v
}

// newTestServer serves h over a loopback TCP listener. Cleanup closes the server.
func newTestServer(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

// rawConn is a raw TCP connection to a test server. The test writes the request bytes itself, so it can send a head
// without its body, and reads the answer with a deadline.
type rawConn struct {
	conn net.Conn
	br   *bufio.Reader
}

// rawAnswer is the answer that a rawConn read: the status, the body, whether the server closed the connection after it,
// and how long the read took.
type rawAnswer struct {
	status  int
	body    string
	closes  bool
	elapsed time.Duration
}

// dialRaw connects to srv. Cleanup closes the connection, which must happen before the server closes.
func dialRaw(t *testing.T, srv *httptest.Server) *rawConn {
	t.Helper()
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("dial %s: %v", srv.Listener.Addr(), err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return &rawConn{conn: conn, br: bufio.NewReader(conn)}
}

// write sends s on the connection.
func (c *rawConn) write(t *testing.T, s string) {
	t.Helper()
	if _, err := io.WriteString(c.conn, s); err != nil {
		t.Fatalf("write to server: %v", err)
	}
}

// answer reads the answer of the server within limit. It fails the test when no complete answer arrives in time.
func (c *rawConn) answer(t *testing.T, limit time.Duration) rawAnswer {
	t.Helper()
	start := time.Now()
	if err := c.conn.SetReadDeadline(start.Add(limit)); err != nil {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	resp, err := http.ReadResponse(c.br, nil)
	if err != nil {
		t.Fatalf("no answer within %s: %v", limit, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read answer body within %s: %v", limit, err)
	}
	return rawAnswer{status: resp.StatusCode, body: string(body), closes: resp.Close, elapsed: time.Since(start)}
}
