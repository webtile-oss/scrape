package client

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/webtile-oss/scrape/internal/httpapi"
	"github.com/webtile-oss/scrape/internal/mapcrawl"
	"github.com/webtile-oss/scrape/internal/mcpserver"
	"github.com/webtile-oss/scrape/internal/pipeline"
	"github.com/webtile-oss/scrape/internal/rcerr"
	"github.com/webtile-oss/scrape/internal/service"
)

// Client is the Backend of the MCP server.
var _ mcpserver.Backend = (*Client)(nil)

// maxUnixPathBytes is the longest socket path that the kernel accepts, less the terminating byte.
const maxUnixPathBytes = 100

// quietLogger returns a logger that discards its output.
func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// shortSocketPath returns a socket path that the kernel accepts. The path under t.TempDir is used when it is short
// enough; otherwise a short directory under GOTMPDIR is created and removed when the test ends, when it is empty.
func shortSocketPath(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "d.sock")
	if len(path) <= maxUnixPathBytes {
		return path
	}
	dir, err := os.MkdirTemp(os.Getenv("GOTMPDIR"), "s")
	if err != nil {
		t.Fatalf("create short socket directory: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(dir) }) //nolint:gosec // G703: dir is the directory that MkdirTemp just created for this test.
	return filepath.Join(dir, "d.sock")
}

// serveUnix serves h on a fresh Unix socket and returns its path. The server stops when the test ends.
func serveUnix(t *testing.T, h http.Handler) string {
	t.Helper()
	path := shortSocketPath(t)
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen on %s: %v", path, err)
	}
	// Closing the listener removes the socket file, so the directory of shortSocketPath can be removed after it. The listener
	// is closed here as well as by srv.Close, because Serve may not have registered it yet when the test ends.
	t.Cleanup(func() { _ = ln.Close() })
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return path
}

// unixClient returns a Client that reaches the socket at path with token. Its idle connections close when the test ends.
func unixClient(t *testing.T, path, token string) *Client {
	t.Helper()
	c, err := New(Options{SocketPath: path, AuthToken: token, Logger: quietLogger()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(c.http.CloseIdleConnections)
	return c
}

// daemonHandler returns the REST handler of svc, as the daemon serves it.
func daemonHandler(svc service.Service) http.Handler {
	return httpapi.NewHandler(httpapi.Config{Service: svc, Logger: quietLogger()})
}

// fullScrapeRequest returns a request whose every option differs from the default, with every format.
func fullScrapeRequest() pipeline.Request {
	return pipeline.Request{
		URL:                 "https://example.test/page",
		Render:              pipeline.RenderBrowser,
		OnlyMainContent:     false,
		IncludeTags:         []string{"article", "main"},
		ExcludeTags:         []string{"nav"},
		WaitFor:             1500,
		TimeoutMs:           45000,
		MaxChars:            2000,
		RemoveBase64Images:  false,
		SkipTLSVerification: true,
		Mobile:              true,
		ScreenshotFullPage:  true,
		Headers:             map[string]string{"X-Trace": "abc"},
		MaxPDFPages:         7,
		Formats: []string{
			pipeline.FormatMarkdown, pipeline.FormatHTML, pipeline.FormatRawHTML,
			pipeline.FormatLinks, pipeline.FormatImages, pipeline.FormatScreenshot,
		},
	}
}

// TestScrapeFieldFidelity checks that every request option reaches the daemon unchanged, and that every output field and
// the metadata come back unchanged, over a Unix socket.
func TestScrapeFieldFidelity(t *testing.T) {
	t.Parallel()

	svc := &fakeService{}
	c := unixClient(t, serveUnix(t, daemonHandler(svc)), "")
	req := fullScrapeRequest()
	res, err := c.Scrape(t.Context(), req)
	if err != nil {
		t.Fatalf("Scrape: %v", err)
	}
	got, ok := svc.lastScrape()
	if !ok {
		t.Fatal("the daemon did not receive the scrape")
	}
	if !reflect.DeepEqual(got, req) {
		t.Errorf("daemon received\n%+v\nwant\n%+v", got, req)
	}
	if want := cannedScrapeResult(); !reflect.DeepEqual(res, want) {
		t.Errorf("result = %+v\nwant %+v", res, want)
	}
}

// TestScrapeZeroIntegersUseDaemonDefaults checks that a request without integer values reaches the daemon with the
// defaults that the daemon applies to an absent field.
func TestScrapeZeroIntegersUseDaemonDefaults(t *testing.T) {
	t.Parallel()

	svc := &fakeService{}
	c := unixClient(t, serveUnix(t, daemonHandler(svc)), "")
	req := pipeline.Request{URL: "https://example.test/", Render: pipeline.RenderAuto, Formats: []string{pipeline.FormatMarkdown}}
	if _, err := c.Scrape(t.Context(), req); err != nil {
		t.Fatalf("Scrape: %v", err)
	}
	got, ok := svc.lastScrape()
	if !ok {
		t.Fatal("the daemon did not receive the scrape")
	}
	want := pipeline.Request{
		URL:                "https://example.test/",
		Render:             pipeline.RenderAuto,
		OnlyMainContent:    false,
		TimeoutMs:          30000,
		MaxChars:           100000,
		MaxPDFPages:        50,
		RemoveBase64Images: false,
		Formats:            []string{pipeline.FormatMarkdown},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("daemon received\n%+v\nwant\n%+v", got, want)
	}
}

// TestBatchFieldFidelity checks the batch request and its answer over a Unix socket.
func TestBatchFieldFidelity(t *testing.T) {
	t.Parallel()

	svc := &fakeService{}
	c := unixClient(t, serveUnix(t, daemonHandler(svc)), "")
	req := service.BatchRequest{
		URLs:            []string{"https://example.test/a", "https://example.test/b"},
		Formats:         []string{pipeline.FormatLinks, pipeline.FormatRawHTML},
		Render:          pipeline.RenderHTTP,
		OnlyMainContent: false,
		TimeoutMs:       5000,
		MaxCharsPerPage: 800,
		SpillToFiles:    true,
	}
	res, err := c.Batch(t.Context(), req)
	if err != nil {
		t.Fatalf("Batch: %v", err)
	}
	got, ok := svc.lastBatch()
	if !ok {
		t.Fatal("the daemon did not receive the batch")
	}
	if !reflect.DeepEqual(got, req) {
		t.Errorf("daemon received\n%+v\nwant\n%+v", got, req)
	}
	if want := cannedBatchResult(); !reflect.DeepEqual(res, want) {
		t.Errorf("result = %+v\nwant %+v", res, want)
	}
}

// TestBatchZeroIntegersUseDaemonDefaults checks that a batch request without integer values reaches the daemon with the
// batch defaults of the REST API.
func TestBatchZeroIntegersUseDaemonDefaults(t *testing.T) {
	t.Parallel()

	svc := &fakeService{}
	c := unixClient(t, serveUnix(t, daemonHandler(svc)), "")
	if _, err := c.Batch(t.Context(), service.BatchRequest{URLs: []string{"https://example.test/"}}); err != nil {
		t.Fatalf("Batch: %v", err)
	}
	got, ok := svc.lastBatch()
	if !ok {
		t.Fatal("the daemon did not receive the batch")
	}
	want := service.BatchRequest{
		URLs:            []string{"https://example.test/"},
		Formats:         []string{pipeline.FormatMarkdown},
		Render:          pipeline.RenderAuto,
		TimeoutMs:       30000,
		MaxCharsPerPage: 12000,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("daemon received\n%+v\nwant\n%+v", got, want)
	}
}

// TestMapFieldFidelity checks the map request and its answer over a Unix socket. The timeout travels in milliseconds.
func TestMapFieldFidelity(t *testing.T) {
	t.Parallel()

	svc := &fakeService{}
	c := unixClient(t, serveUnix(t, daemonHandler(svc)), "")
	req := mapcrawl.Request{
		URL:               "https://example.test/",
		Search:            "docs",
		IncludeSubdomains: true,
		Limit:             25,
		Timeout:           20 * time.Second,
	}
	res, err := c.Map(t.Context(), req)
	if err != nil {
		t.Fatalf("Map: %v", err)
	}
	got, ok := svc.lastMap()
	if !ok {
		t.Fatal("the daemon did not receive the map")
	}
	if !reflect.DeepEqual(got, req) {
		t.Errorf("daemon received\n%+v\nwant\n%+v", got, req)
	}
	if want := cannedMapResult(); !reflect.DeepEqual(res, want) {
		t.Errorf("result = %+v\nwant %+v", res, want)
	}
}

// TestMapZeroValuesUseDaemonDefaults checks that a map request without a limit or timeout reaches the daemon with the
// REST defaults of 100 links and 15 seconds.
func TestMapZeroValuesUseDaemonDefaults(t *testing.T) {
	t.Parallel()

	svc := &fakeService{}
	c := unixClient(t, serveUnix(t, daemonHandler(svc)), "")
	if _, err := c.Map(t.Context(), mapcrawl.Request{URL: "https://example.test/"}); err != nil {
		t.Fatalf("Map: %v", err)
	}
	got, ok := svc.lastMap()
	if !ok {
		t.Fatal("the daemon did not receive the map")
	}
	want := mapcrawl.Request{URL: "https://example.test/", Limit: 100, Timeout: 15 * time.Second}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("daemon received\n%+v\nwant\n%+v", got, want)
	}
}

// failingFake returns a fakeService whose three operations all fail with err.
func failingFake(err error) *fakeService {
	return &fakeService{
		scrapeFn: func(context.Context, pipeline.Request) (*pipeline.Result, error) { return nil, err },
		batchFn:  func(context.Context, service.BatchRequest) (*service.BatchResult, error) { return nil, err },
		mapFn:    func(context.Context, mapcrawl.Request) (*mapcrawl.Result, error) { return nil, err },
	}
}

// TestErrorCodesRoundTrip checks that every rcerr code, from each operation, reaches the caller with its code and
// message, and that an error outside rcerr becomes INTERNAL_ERROR.
func TestErrorCodesRoundTrip(t *testing.T) {
	t.Parallel()

	for code := range knownCodes {
		t.Run(string(code), func(t *testing.T) {
			t.Parallel()

			message := "message for " + string(code)
			c := unixClient(t, serveUnix(t, daemonHandler(failingFake(rcerr.New(code, message)))), "")
			for _, call := range errorCalls(c) {
				err := call.run(t.Context())
				assertRcerr(t, call.name, err, code, message)
			}
		})
	}
	t.Run("non-rcerr error", func(t *testing.T) {
		t.Parallel()

		c := unixClient(t, serveUnix(t, daemonHandler(failingFake(errors.New("disk path /secret")))), "")
		for _, call := range errorCalls(c) {
			assertRcerr(t, call.name, call.run(t.Context()), rcerr.CodeInternal, "internal error")
		}
	})
	t.Run("rate limited preserves retry-after", func(t *testing.T) {
		t.Parallel()

		rateErr := rcerr.New(rcerr.CodeRateLimited, "too frequent").WithRetryAfter(2500 * time.Millisecond)
		c := unixClient(t, serveUnix(t, daemonHandler(failingFake(rateErr))), "")
		for _, call := range errorCalls(c) {
			err := call.run(t.Context())
			assertRcerr(t, call.name, err, rcerr.CodeRateLimited, "too frequent")
			if wait, ok := rcerr.RetryAfterOf(err); !ok || wait != 3*time.Second {
				t.Errorf("%s: RetryAfterOf = (%v, %t), want (3s, true)", call.name, wait, ok)
			}
		}
	})
}

// errorCall is one operation of the client, as a function of its context.
type errorCall struct {
	name string
	run  func(ctx context.Context) error
}

// errorCalls returns the three operations of c as errorCall values.
func errorCalls(c *Client) []errorCall {
	return []errorCall{
		{name: "Scrape", run: func(ctx context.Context) error {
			_, err := c.Scrape(ctx, pipeline.Request{URL: "https://example.test/"})
			return err
		}},
		{name: "Batch", run: func(ctx context.Context) error {
			_, err := c.Batch(ctx, service.BatchRequest{URLs: []string{"https://example.test/"}})
			return err
		}},
		{name: "Map", run: func(ctx context.Context) error {
			_, err := c.Map(ctx, mapcrawl.Request{URL: "https://example.test/"})
			return err
		}},
	}
}

// assertRcerr fails the test unless err is an rcerr error with code and message.
func assertRcerr(t *testing.T, name string, err error, code rcerr.Code, message string) {
	t.Helper()
	var rc *rcerr.Error
	if !errors.As(err, &rc) {
		t.Fatalf("%s: error = %T %v, want an rcerr error", name, err, err)
	}
	if rc.Code != code || rc.Message != message {
		t.Errorf("%s: error = %s %q, want %s %q", name, rc.Code, rc.Message, code, message)
	}
}

// TestUnknownCodeBecomesInternal checks that a daemon answer with a code outside the rcerr set is INTERNAL_ERROR, and
// that its message names the HTTP status only.
func TestUnknownCodeBecomesInternal(t *testing.T) {
	t.Parallel()

	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTeapot)
		_, _ = io.WriteString(w, `{"success":false,"code":"TEAPOT","error":"secret detail"}`)
	})
	c := unixClient(t, serveUnix(t, handler), "")
	_, err := c.Scrape(t.Context(), pipeline.Request{URL: "https://example.test/"})
	assertRcerr(t, "Scrape", err, rcerr.CodeInternal, "daemon answered HTTP 418")
}

// TestBearerToken checks that the token is sent with every request, that a client without it is refused, and that the
// liveness route needs no token.
func TestBearerToken(t *testing.T) {
	t.Parallel()

	const token = "s3cret-token"
	handler := httpapi.NewHandler(httpapi.Config{
		Service:     &fakeService{},
		AuthToken:   token,
		RequireAuth: true,
		Logger:      quietLogger(),
	})
	path := serveUnix(t, handler)

	authorized := unixClient(t, path, token)
	if _, err := authorized.Scrape(t.Context(), pipeline.Request{URL: "https://example.test/"}); err != nil {
		t.Fatalf("authorized Scrape: %v", err)
	}
	if version, err := authorized.Health(t.Context()); err != nil || version != "1.2.3" {
		t.Fatalf("authorized Health = %q, %v; want 1.2.3", version, err)
	}

	anonymous := unixClient(t, path, "")
	_, err := anonymous.Scrape(t.Context(), pipeline.Request{URL: "https://example.test/"})
	assertRcerr(t, "anonymous Scrape", err, rcerr.CodeUnauthorized, "missing or invalid bearer token")
	if version, err := anonymous.Health(t.Context()); err != nil || version != "1.2.3" {
		t.Errorf("anonymous Health = %q, %v; want 1.2.3 because liveness needs no token", version, err)
	}
}

// TestHealthReturnsVersion checks that Health reads the version of the liveness document.
func TestHealthReturnsVersion(t *testing.T) {
	t.Parallel()

	c := unixClient(t, serveUnix(t, daemonHandler(&fakeService{})), "")
	version, err := c.Health(t.Context())
	if err != nil {
		t.Fatalf("Health: %v", err)
	}
	if version != "1.2.3" {
		t.Errorf("version = %q, want 1.2.3", version)
	}
}

// TestReadiness checks that Readiness decodes the wire readiness response across modes,
// enforces bearer authentication, and reports errors on non-2xx or invalid JSON responses.
func TestReadiness(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{"direct", "wireguard"} {
		t.Run("mode "+mode, func(t *testing.T) {
			t.Parallel()

			svc := &fakeService{
				readyFn: func() service.Readiness {
					return service.Readiness{Ready: true, BrowserAvailable: true, EgressMode: mode}
				},
			}
			c := unixClient(t, serveUnix(t, daemonHandler(svc)), "")
			got, err := c.Readiness(t.Context())
			if err != nil {
				t.Fatalf("Readiness() error = %v", err)
			}
			want := service.Readiness{Ready: true, BrowserAvailable: true, EgressMode: mode}
			if got != want {
				t.Fatalf("Readiness() = %+v, want %+v", got, want)
			}
		})
	}

	t.Run("tcp with bearer auth", func(t *testing.T) {
		t.Parallel()

		const token = "ready-token"
		svc := &fakeService{
			readyFn: func() service.Readiness {
				return service.Readiness{Ready: true, BrowserAvailable: false, EgressMode: "wireguard"}
			},
		}
		handler := httpapi.NewHandler(httpapi.Config{
			Service:     svc,
			AuthToken:   token,
			RequireAuth: true,
			Logger:      quietLogger(),
		})
		srv := httptest.NewServer(handler)
		t.Cleanup(srv.Close)

		unauth, err := New(Options{BaseURL: srv.URL, Logger: quietLogger()})
		if err != nil {
			t.Fatalf("New(unauth): %v", err)
		}
		t.Cleanup(unauth.http.CloseIdleConnections)
		if _, err := unauth.Readiness(t.Context()); err == nil {
			t.Fatal("Readiness without token succeeded, want error")
		}

		auth, err := New(Options{BaseURL: srv.URL, AuthToken: token, Logger: quietLogger()})
		if err != nil {
			t.Fatalf("New(auth): %v", err)
		}
		t.Cleanup(auth.http.CloseIdleConnections)
		got, err := auth.Readiness(t.Context())
		if err != nil {
			t.Fatalf("Readiness with token error = %v", err)
		}
		if !got.Ready || got.BrowserAvailable || got.EgressMode != "wireguard" {
			t.Fatalf("Readiness = %+v, want Ready=true BrowserAvailable=false EgressMode=wireguard", got)
		}
	})

	t.Run("503 and malformed JSON fail", func(t *testing.T) {
		t.Parallel()

		unready := &fakeService{
			readyFn: func() service.Readiness {
				return service.Readiness{Ready: false, EgressMode: "wireguard"}
			},
		}
		c503 := unixClient(t, serveUnix(t, daemonHandler(unready)), "")
		if _, err := c503.Readiness(t.Context()); err == nil {
			t.Fatal("Readiness on 503 succeeded, want error")
		}

		badJSON := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "{not json")
		})
		cBad := unixClient(t, serveUnix(t, badJSON), "")
		if _, err := cBad.Readiness(t.Context()); err == nil {
			t.Fatal("Readiness on invalid JSON succeeded, want error")
		}
	})
}

// TestBaseURLOverTCP checks a client that reaches an httptest TCP server through BaseURL, including a trailing slash.
func TestBaseURLOverTCP(t *testing.T) {
	t.Parallel()

	svc := &fakeService{}
	srv := httptest.NewServer(daemonHandler(svc))
	t.Cleanup(srv.Close)
	c, err := New(Options{BaseURL: srv.URL + "/", Logger: quietLogger()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(c.http.CloseIdleConnections)
	res, err := c.Scrape(t.Context(), pipeline.Request{URL: "https://example.test/", Formats: []string{pipeline.FormatMarkdown}})
	if err != nil {
		t.Fatalf("Scrape over TCP: %v", err)
	}
	if res.Markdown != "# Title <b>" {
		t.Errorf("markdown = %q, want the canned markdown", res.Markdown)
	}
}

// TestNewRequiresEndpoint checks that New refuses a missing endpoint and a base URL that is not absolute.
func TestNewRequiresEndpoint(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		opts Options
	}{
		{name: "no endpoint", opts: Options{}},
		{name: "token only", opts: Options{AuthToken: "x"}},
		{name: "relative base URL", opts: Options{BaseURL: "127.0.0.1:4242"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if c, err := New(tt.opts); err == nil {
				t.Fatalf("New(%+v) = %v, want an error", tt.opts, c)
			}
		})
	}
}

// TestOversizeBodyIsRefused checks that a response larger than the client limit is refused with BODY_TOO_LARGE. The limit is
// shortened to 1 MiB, so the response is 2 MiB. The test must not run in parallel: it changes maxResponseBytes.
func TestOversizeBodyIsRefused(t *testing.T) {
	prev := maxResponseBytes
	maxResponseBytes = 1 << 20
	t.Cleanup(func() { maxResponseBytes = prev })

	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		chunk := bytes.Repeat([]byte("x"), 1<<20)
		for range 2 {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	})
	c := unixClient(t, serveUnix(t, handler), "")
	_, err := c.Scrape(t.Context(), pipeline.Request{URL: "https://example.test/"})
	assertRcerr(t, "Scrape", err, rcerr.CodeBodyTooLarge,
		"daemon response exceeds the client limit of 256 MiB; ask for fewer formats, a smaller maxChars or fewer URLs")
}

// TestLargeValidResponseIsAccepted checks that a valid 70 MiB response, the size of a legitimate 100-URL batch with CJK
// text, is read and decoded: the client limit is 256 MiB, not 64 MiB.
func TestLargeValidResponseIsAccepted(t *testing.T) {
	t.Parallel()

	const size = 70 << 20
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"success":true,"data":{"markdown":"`)
		chunk := bytes.Repeat([]byte("a"), 1<<20)
		for range size >> 20 {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
		_, _ = io.WriteString(w, `"}}`)
	})
	c := unixClient(t, serveUnix(t, handler), "")
	res, err := c.Scrape(t.Context(), pipeline.Request{URL: "https://example.test/"})
	if err != nil {
		t.Fatalf("Scrape of a 70 MiB response: %v", err)
	}
	if len(res.Markdown) != size {
		t.Fatalf("markdown length = %d, want %d", len(res.Markdown), size)
	}
}

// TestUnreachableDaemon checks that a daemon that does not answer is INTERNAL_ERROR "daemon unreachable", over a socket
// with no listener and over a TCP address that refuses connections.
func TestUnreachableDaemon(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(daemonHandler(&fakeService{}))
	closedURL := srv.URL
	srv.Close()

	tests := []struct {
		name string
		opts Options
	}{
		{name: "socket without listener", opts: Options{SocketPath: shortSocketPath(t)}},
		{name: "refused TCP", opts: Options{BaseURL: closedURL}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c, err := New(tt.opts)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			_, err = c.Health(t.Context())
			var rc *rcerr.Error
			if !errors.As(err, &rc) || rc.Code != rcerr.CodeInternal {
				t.Fatalf("Health error = %v, want INTERNAL_ERROR", err)
			}
			if !strings.HasPrefix(rc.Message, "daemon unreachable: ") {
				t.Errorf("message = %q, want the prefix %q", rc.Message, "daemon unreachable: ")
			}
		})
	}
}

// TestContextCancelIsReturned checks that a call whose context is cancelled while the daemon works returns an error
// that matches context.Canceled, and not an rcerr code.
func TestContextCancelIsReturned(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	var once sync.Once
	svc := &fakeService{scrapeFn: func(ctx context.Context, _ pipeline.Request) (*pipeline.Result, error) {
		once.Do(func() { close(started) })
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	srv := httptest.NewServer(daemonHandler(svc))
	t.Cleanup(srv.Close)
	c, err := New(Options{BaseURL: srv.URL, Logger: quietLogger()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(c.http.CloseIdleConnections)

	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		<-started
		cancel()
	}()
	_, err = c.Scrape(ctx, pipeline.Request{URL: "https://example.test/"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Scrape error = %v, want one that matches context.Canceled", err)
	}
	if _, ok := rcerr.CodeOf(err); ok {
		t.Errorf("cancellation became an rcerr error: %v", err)
	}
}

// TestUnparseableAnswers checks that a successful answer that is not JSON is INTERNAL_ERROR, and that a failed answer
// that is not JSON reports only its status.
func TestUnparseableAnswers(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		status  int
		body    string
		message string
	}{
		{name: "success not JSON", status: http.StatusOK, body: "secret page", message: "daemon returned a response that is not valid JSON"},
		{name: "failure not JSON", status: http.StatusBadGateway, body: "<html>secret page</html>", message: "daemon answered HTTP 502"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			})
			c := unixClient(t, serveUnix(t, handler), "")
			_, err := c.Scrape(t.Context(), pipeline.Request{URL: "https://example.test/"})
			assertRcerr(t, "Scrape", err, rcerr.CodeInternal, tt.message)
		})
	}
}

// TestDialFailureMatchesErrDaemonUnreachable checks that a request which could not dial the daemon matches
// ErrDaemonUnreachable and still reports INTERNAL_ERROR "daemon unreachable", over a socket with no listener and over a
// TCP address that refuses connections.
func TestDialFailureMatchesErrDaemonUnreachable(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(daemonHandler(&fakeService{}))
	closedURL := srv.URL
	srv.Close()

	tests := []struct {
		name string
		opts Options
	}{
		{name: "socket without listener", opts: Options{SocketPath: shortSocketPath(t)}},
		{name: "refused TCP", opts: Options{BaseURL: closedURL}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c, err := New(tt.opts)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			_, err = c.Scrape(t.Context(), pipeline.Request{URL: "https://example.test/"})
			if !errors.Is(err, ErrDaemonUnreachable) {
				t.Fatalf("Scrape error = %v, want one that matches ErrDaemonUnreachable", err)
			}
			assertRcerr(t, "Scrape", err, rcerr.CodeInternal, "daemon unreachable: "+dialErrorText(t, err))
		})
	}
}

// dialErrorText returns the text that follows "daemon unreachable: " in the message of err, so that a test can compare the
// full message without repeating the operating system error.
func dialErrorText(t *testing.T, err error) string {
	t.Helper()
	var rc *rcerr.Error
	if !errors.As(err, &rc) {
		t.Fatalf("error %v has no rcerr error", err)
	}
	text, ok := strings.CutPrefix(rc.Message, "daemon unreachable: ")
	if !ok {
		t.Fatalf("message %q lacks the unreachable prefix", rc.Message)
	}
	return text
}

// TestFailuresAfterTheRequestWasSentAreNotUnreachable checks that a request whose connection broke after the request was
// sent, a failed answer, an unparseable answer and a cancelled context do not match ErrDaemonUnreachable.
func TestFailuresAfterTheRequestWasSentAreNotUnreachable(t *testing.T) {
	t.Parallel()

	resetListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = resetListener.Close() })
	go func() {
		for {
			conn, err := resetListener.Accept()
			if err != nil {
				return
			}
			// Read the start of the request, then close without an answer.
			buf := make([]byte, 1024)
			_, _ = conn.Read(buf)
			_ = conn.Close()
		}
	}()

	tests := []struct {
		name string
		call func(t *testing.T) error
	}{
		{
			name: "connection closed after the request",
			call: func(t *testing.T) error {
				c, err := New(Options{BaseURL: "http://" + resetListener.Addr().String(), Logger: quietLogger()})
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				_, err = c.Scrape(t.Context(), pipeline.Request{URL: "https://example.test/"})
				return err
			},
		},
		{
			name: "HTTP 500 answer",
			call: func(t *testing.T) error {
				handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusInternalServerError)
				})
				c := unixClient(t, serveUnix(t, handler), "")
				_, err := c.Scrape(t.Context(), pipeline.Request{URL: "https://example.test/"})
				return err
			},
		},
		{
			name: "answer that is not JSON",
			call: func(t *testing.T) error {
				handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					_, _ = io.WriteString(w, "not json")
				})
				c := unixClient(t, serveUnix(t, handler), "")
				_, err := c.Scrape(t.Context(), pipeline.Request{URL: "https://example.test/"})
				return err
			},
		},
		{
			name: "cancelled context",
			call: func(t *testing.T) error {
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				c := unixClient(t, serveUnix(t, daemonHandler(&fakeService{})), "")
				_, err := c.Health(ctx)
				return err
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := tt.call(t)
			if err == nil {
				t.Fatal("call succeeded, want a failure")
			}
			if errors.Is(err, ErrDaemonUnreachable) {
				t.Errorf("error %v matches ErrDaemonUnreachable, want no match", err)
			}
		})
	}
}
