package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/webtile-oss/scrape/internal/daemon"
	"github.com/webtile-oss/scrape/internal/mapcrawl"
	"github.com/webtile-oss/scrape/internal/metrics"
	"github.com/webtile-oss/scrape/internal/pipeline"
	"github.com/webtile-oss/scrape/internal/service"
)

const (
	// wiringVersion is the version that the wiring service reports and that the MCP server is built with.
	wiringVersion = "9.8.7"
	// wiringMarkdown is the markdown that the wiring service returns for every scrape.
	wiringMarkdown = "# Wired"
	// wiringToken is the Bearer token of the non-loopback cases.
	wiringToken = "wiring-token"

	wiringLivenessPath = "/health/liveness"
	wiringMetricsPath  = "/metrics"
	wiringScrapePath   = "/v1/scrape"
	wiringMCPPath      = "/mcp"

	// maxSocketPathBytes is the longest socket path that a test uses under t.TempDir(). Longer paths go into a short
	// directory, because a Unix socket address holds about 108 bytes.
	maxSocketPathBytes = 100
	// wiringTimeout bounds every request that a test client sends.
	wiringTimeout = 10 * time.Second
)

// wiringService is the service.Service of the wiring tests. Scrape answers with wiringMarkdown and counts its calls. The
// other operations are not called by these tests and return an error.
type wiringService struct {
	scrapes atomic.Int32
}

var _ service.Service = (*wiringService)(nil)

// Scrape counts the call and answers with wiringMarkdown.
func (s *wiringService) Scrape(context.Context, pipeline.Request) (*pipeline.Result, error) {
	s.scrapes.Add(1)
	return &pipeline.Result{Markdown: wiringMarkdown}, nil
}

// panicService is a service.Service whose Scrape panics. The logger test uses it to reach the panic path of the HTTP API.
type panicService struct {
	wiringService
}

var _ service.Service = (*panicService)(nil)

// Scrape panics, as a service with a bug would.
func (*panicService) Scrape(context.Context, pipeline.Request) (*pipeline.Result, error) {
	panic("wiring test: scrape panics")
}

// logBuffer is a bytes.Buffer that the HTTP handlers and the test can write and read concurrently.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// Write appends p to the buffer.
func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// String returns everything written so far.
func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Batch is not used by the wiring tests.
func (s *wiringService) Batch(context.Context, service.BatchRequest) (*service.BatchResult, error) {
	return nil, errors.New("wiring test service: batch is not used")
}

// Map is not used by the wiring tests.
func (s *wiringService) Map(context.Context, mapcrawl.Request) (*mapcrawl.Result, error) {
	return nil, errors.New("wiring test service: map is not used")
}

// Health reports wiringVersion.
func (s *wiringService) Health() service.Health {
	return service.Health{Status: "ok", Version: wiringVersion}
}

// Ready reports a ready service without a browser.
func (s *wiringService) Ready() service.Readiness {
	return service.Readiness{Ready: true, BrowserAvailable: false, EgressMode: "direct"}
}

// Metrics returns an empty snapshot.
func (s *wiringService) Metrics() metrics.Snapshot {
	return metrics.Snapshot{}
}

// wiringEndpoint is one listener of a running daemon as a test client reaches it.
type wiringEndpoint struct {
	// name is "tcp" or "unix".
	name string
	// base is the URL prefix of the requests, such as http://127.0.0.1:4242.
	base   string
	client *http.Client
}

// wiredDaemon is the TCP listener and the Unix socket listener of one running daemon.
type wiredDaemon struct {
	tcp  wiringEndpoint
	unix wiringEndpoint
}

// listeners returns both listeners of d.
func (d wiredDaemon) listeners() []wiringEndpoint {
	return []wiringEndpoint{d.tcp, d.unix}
}

// wiringRequest describes one request that a wiring test sends to a listener.
type wiringRequest struct {
	method string
	path   string
	// body is sent with Content-Type application/json when it is not empty.
	body string
	// header holds extra request headers. It may be nil.
	header http.Header
	// host overrides the Host header when it is not empty.
	host string
}

// wiringResponse is the status, the headers and the body of one answer.
type wiringResponse struct {
	status int
	header http.Header
	body   string
}

// scrapeDocument is the part of the POST /v1/scrape answer that the wiring tests read.
type scrapeDocument struct {
	Success bool `json:"success"`
	Data    struct {
		Markdown string `json:"markdown"`
	} `json:"data"`
}

// wiringErrorBody is the ErrorResponse body that the HTTP layer writes for a failed request.
type wiringErrorBody struct {
	Success bool   `json:"success"`
	Code    string `json:"code"`
	Error   string `json:"error"`
}

// headerTransport sends every request with one extra header. The SDK client uses it to carry a Bearer token.
type headerTransport struct {
	base  http.RoundTripper
	key   string
	value string
}

// RoundTrip sets the header on a clone of req and sends the clone through base, so req is left unchanged.
func (h headerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header.Set(h.key, h.value)
	return h.base.RoundTrip(clone)
}

// wiringSocketPath returns a Unix socket path for one test. It lies under t.TempDir() unless that path is longer than
// maxSocketPathBytes. Then the socket goes into a short directory under GOTMPDIR, and cleanup removes the socket and the
// lock file of that directory by exact path and then removes the directory with os.Remove.
func wiringSocketPath(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "d.sock")
	if len(path) <= maxSocketPathBytes {
		// t.TempDir creates the directory through the umask, and the daemon refuses a socket directory that is not 0700.
		if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // G302: a directory needs the owner execute bit; 0700 is the private mode the daemon requires.
			t.Fatalf("chmod socket directory: %v", err)
		}
		return path
	}
	dir, err := os.MkdirTemp(os.Getenv("GOTMPDIR"), "s")
	if err != nil {
		t.Fatalf("create a short socket directory: %v", err)
	}
	t.Cleanup(func() {
		for _, name := range []string{"d.sock", "daemon.lock"} {
			removeIfPresent(t, filepath.Join(dir, name))
		}
		removeIfPresent(t, dir)
	})
	return filepath.Join(dir, "d.sock")
}

// removeIfPresent removes path with os.Remove. A path that does not exist is not an error.
func removeIfPresent(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) { //nolint:gosec // G703: path is a file inside a directory that this test created.
		t.Errorf("remove %s: %v", path, err)
	}
}

// newWiringClient returns an HTTP client whose connections come from dial. Its idle connections are closed at cleanup.
func newWiringClient(t *testing.T, dial func(ctx context.Context, network, addr string) (net.Conn, error)) *http.Client {
	t.Helper()
	tr := &http.Transport{DialContext: dial}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: wiringTimeout}
}

// startWiredDaemon serves tcp on 127.0.0.1:0 and unix on a Unix socket through daemon.Run, with authToken as the daemon's
// token. Cleanup stops the daemon and fails the test when it does not shut down cleanly.
func startWiredDaemon(t *testing.T, tcp, unix http.Handler, authToken string) wiredDaemon {
	t.Helper()
	socket := wiringSocketPath(t)
	spillRoot := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	listening := make(chan string, 1)
	exited := make(chan struct{})
	var runErr error
	go func() {
		defer close(exited)
		runErr = daemon.Run(ctx, daemon.Options{
			Listen:      "127.0.0.1:0",
			SocketPath:  socket,
			AuthToken:   authToken,
			SpillRoot:   spillRoot,
			Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
			OnListening: func(tcpAddr, _ string) { listening <- tcpAddr },
		}, tcp, unix)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-exited:
			if runErr != nil {
				t.Errorf("daemon.Run after cancel: %v", runErr)
			}
		case <-time.After(30 * time.Second):
			t.Error("daemon did not return after cancel")
		}
	})

	var tcpAddr string
	select {
	case tcpAddr = <-listening:
	case <-exited:
		t.Fatalf("daemon.Run returned before listening: %v", runErr)
	case <-time.After(10 * time.Second):
		t.Fatal("daemon did not listen within 10s")
	}

	dialUnix := func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socket)
	}
	return wiredDaemon{
		tcp: wiringEndpoint{
			name:   "tcp",
			base:   "http://" + tcpAddr,
			client: newWiringClient(t, nil),
		},
		unix: wiringEndpoint{
			name:   "unix",
			base:   "http://daemon",
			client: newWiringClient(t, dialUnix),
		},
	}
}

// startWiring builds the handlers with the default serveHandlersFactory for cfg and serves them. It returns the service
// that the handlers call and the running listeners.
func startWiring(t *testing.T, cfg ServeHandlerConfig) (*wiringService, wiredDaemon) {
	t.Helper()
	svc := &wiringService{}
	tcp, unix, err := serveHandlersFactory(svc, wiringVersion, cfg)
	if err != nil {
		t.Fatalf("serveHandlersFactory: %v", err)
	}
	return svc, startWiredDaemon(t, tcp, unix, cfg.AuthToken)
}

// withHeader returns ep with a client that sends key: value with every request, so that the SDK client can carry a
// Bearer token.
func (ep wiringEndpoint) withHeader(key, value string) wiringEndpoint {
	ep.client = &http.Client{
		Transport: headerTransport{base: ep.client.Transport, key: key, value: value},
		Timeout:   wiringTimeout,
	}
	return ep
}

// send sends req to ep and returns the whole answer. It fails the test on a transport error.
func (ep wiringEndpoint) send(t *testing.T, req wiringRequest) wiringResponse {
	t.Helper()
	var body io.Reader
	if req.body != "" {
		body = strings.NewReader(req.body)
	}
	httpReq, err := http.NewRequestWithContext(t.Context(), req.method, ep.base+req.path, body)
	if err != nil {
		t.Fatalf("%s %s %s: build request: %v", ep.name, req.method, req.path, err)
	}
	for key, values := range req.header {
		for _, value := range values {
			httpReq.Header.Add(key, value)
		}
	}
	if req.body != "" {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	if req.host != "" {
		httpReq.Host = req.host
	}
	resp, err := ep.client.Do(httpReq)
	if err != nil {
		t.Fatalf("%s %s %s: %v", ep.name, req.method, req.path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s %s %s: read body: %v", ep.name, req.method, req.path, err)
	}
	return wiringResponse{status: resp.StatusCode, header: resp.Header, body: string(data)}
}

// bearer returns an Authorization header that carries token as a Bearer credential.
func bearer(token string) http.Header {
	return http.Header{"Authorization": {"Bearer " + token}}
}

// scrapeRequest returns a POST /v1/scrape request for https://example.test/ with the given extra headers.
func scrapeRequest(header http.Header) wiringRequest {
	return wiringRequest{method: http.MethodPost, path: wiringScrapePath, body: `{"url":"https://example.test/"}`, header: header}
}

// assertLiveness fails the test unless resp is the liveness document of wiringVersion with status 200.
func assertLiveness(t *testing.T, resp wiringResponse) {
	t.Helper()
	if resp.status != http.StatusOK {
		t.Fatalf("liveness status = %d, want 200; body %s", resp.status, resp.body)
	}
	var doc service.Health
	if err := json.Unmarshal([]byte(resp.body), &doc); err != nil {
		t.Fatalf("liveness body is not JSON: %v; body %s", err, resp.body)
	}
	if doc.Status != "ok" || doc.Version != wiringVersion {
		t.Fatalf("liveness = %+v, want status ok and version %s", doc, wiringVersion)
	}
}

// assertScrape fails the test unless resp is a successful scrape that returned wiringMarkdown.
func assertScrape(t *testing.T, resp wiringResponse) {
	t.Helper()
	if resp.status != http.StatusOK {
		t.Fatalf("scrape status = %d, want 200; body %s", resp.status, resp.body)
	}
	var doc scrapeDocument
	if err := json.Unmarshal([]byte(resp.body), &doc); err != nil {
		t.Fatalf("scrape body is not JSON: %v; body %s", err, resp.body)
	}
	if !doc.Success || doc.Data.Markdown != wiringMarkdown {
		t.Fatalf("scrape body = %s, want success with markdown %q", resp.body, wiringMarkdown)
	}
}

// errorCode decodes resp as an ErrorResponse and returns its code. It fails the test when the body is not one.
func errorCode(t *testing.T, resp wiringResponse) string {
	t.Helper()
	var body wiringErrorBody
	if err := json.Unmarshal([]byte(resp.body), &body); err != nil {
		t.Fatalf("error body is not JSON: %v; body %s", err, resp.body)
	}
	if body.Success {
		t.Fatalf("error body reports success: %s", resp.body)
	}
	return body.Code
}

// connectWiringMCP runs initialize through the SDK Streamable HTTP client against the /mcp endpoint of ep and returns
// the session. Cleanup closes the session.
func connectWiringMCP(t *testing.T, ep wiringEndpoint) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "wiring-test", Version: "v0.0.1"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint:   ep.base + wiringMCPPath,
		HTTPClient: ep.client,
	}, nil)
	if err != nil {
		t.Fatalf("%s: MCP initialize: %v", ep.name, err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

// assertWiringTools fails the test unless session lists exactly the three Webtile Scrape tools.
func assertWiringTools(t *testing.T, session *mcp.ClientSession) {
	t.Helper()
	list, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	names := make([]string, 0, len(list.Tools))
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	want := []string{"map", "scrape", "scrape_batch"}
	if !slices.Equal(names, want) {
		t.Fatalf("tools = %v, want %v", names, want)
	}
}

// TestServeWiringAnswersOnBothListeners checks that liveness and POST /v1/scrape reach the service on the TCP listener
// and on the Unix socket, and that liveness reports the build version.
func TestServeWiringAnswersOnBothListeners(t *testing.T) {
	isolateRuntime(t)
	svc, d := startWiring(t, ServeHandlerConfig{Loopback: true})

	for _, ep := range d.listeners() {
		t.Run(ep.name, func(t *testing.T) {
			assertLiveness(t, ep.send(t, wiringRequest{method: http.MethodGet, path: wiringLivenessPath}))

			before := svc.scrapes.Load()
			assertScrape(t, ep.send(t, scrapeRequest(nil)))
			if got := svc.scrapes.Load() - before; got != 1 {
				t.Fatalf("service scrapes = %d, want 1", got)
			}
		})
	}
}

// TestServeWiringChecksHostOnTCPOnly checks that the TCP listener refuses a Host header outside the loopback names and
// AllowedHosts, and that the Unix socket serves the same request.
func TestServeWiringChecksHostOnTCPOnly(t *testing.T) {
	isolateRuntime(t)
	_, d := startWiring(t, ServeHandlerConfig{Loopback: true, AllowedHosts: []string{"a.example"}})

	tests := []struct {
		name       string
		ep         wiringEndpoint
		host       string
		wantStatus int
	}{
		{name: "tcp refuses an unknown host", ep: d.tcp, host: "evil.example", wantStatus: http.StatusForbidden},
		{name: "tcp accepts an allowed host on any port", ep: d.tcp, host: "a.example:8080", wantStatus: http.StatusOK},
		{name: "tcp accepts localhost", ep: d.tcp, host: "localhost:9", wantStatus: http.StatusOK},
		{name: "unix serves an unknown host", ep: d.unix, host: "evil.example", wantStatus: http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := tt.ep.send(t, wiringRequest{method: http.MethodGet, path: wiringLivenessPath, host: tt.host})
			if resp.status != tt.wantStatus {
				t.Fatalf("status = %d, want %d; body %s", resp.status, tt.wantStatus, resp.body)
			}
			if tt.wantStatus == http.StatusForbidden {
				if code := errorCode(t, resp); code != "FORBIDDEN_HOST" {
					t.Fatalf("code = %q, want FORBIDDEN_HOST", code)
				}
			}
		})
	}
}

// TestServeWiringRequiresBearerOffLoopback checks that a non-loopback configuration requires the Bearer token on the TCP
// listener for every route except liveness, including /mcp, and that the Unix socket needs no token.
func TestServeWiringRequiresBearerOffLoopback(t *testing.T) {
	isolateRuntime(t)
	svc, d := startWiring(t, ServeHandlerConfig{AuthToken: wiringToken, Loopback: false})

	tests := []struct {
		name        string
		ep          wiringEndpoint
		req         wiringRequest
		wantStatus  int
		wantCode    string
		wantScrapes int32
	}{
		{
			name:       "liveness needs no token",
			ep:         d.tcp,
			req:        wiringRequest{method: http.MethodGet, path: wiringLivenessPath},
			wantStatus: http.StatusOK,
		},
		{
			name:       "metrics without token",
			ep:         d.tcp,
			req:        wiringRequest{method: http.MethodGet, path: wiringMetricsPath},
			wantStatus: http.StatusUnauthorized,
			wantCode:   "UNAUTHORIZED",
		},
		{
			name:       "scrape without token",
			ep:         d.tcp,
			req:        scrapeRequest(nil),
			wantStatus: http.StatusUnauthorized,
			wantCode:   "UNAUTHORIZED",
		},
		{
			name:       "scrape with another token",
			ep:         d.tcp,
			req:        scrapeRequest(bearer("wrong-token")),
			wantStatus: http.StatusUnauthorized,
			wantCode:   "UNAUTHORIZED",
		},
		{
			name:       "scrape with another scheme",
			ep:         d.tcp,
			req:        scrapeRequest(http.Header{"Authorization": {"Basic " + wiringToken}}),
			wantStatus: http.StatusUnauthorized,
			wantCode:   "UNAUTHORIZED",
		},
		{
			name:        "scrape with the token",
			ep:          d.tcp,
			req:         scrapeRequest(bearer(wiringToken)),
			wantStatus:  http.StatusOK,
			wantScrapes: 1,
		},
		{
			name:       "mcp without token",
			ep:         d.tcp,
			req:        wiringRequest{method: http.MethodPost, path: wiringMCPPath, body: "{}"},
			wantStatus: http.StatusUnauthorized,
			wantCode:   "UNAUTHORIZED",
		},
		{
			name:        "unix scrape needs no token",
			ep:          d.unix,
			req:         scrapeRequest(nil),
			wantStatus:  http.StatusOK,
			wantScrapes: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := svc.scrapes.Load()
			resp := tt.ep.send(t, tt.req)
			if resp.status != tt.wantStatus {
				t.Fatalf("status = %d, want %d; body %s", resp.status, tt.wantStatus, resp.body)
			}
			if tt.wantCode != "" {
				if code := errorCode(t, resp); code != tt.wantCode {
					t.Fatalf("code = %q, want %q", code, tt.wantCode)
				}
			}
			if got := svc.scrapes.Load() - before; got != tt.wantScrapes {
				t.Fatalf("service scrapes = %d, want %d", got, tt.wantScrapes)
			}
		})
	}
}

// TestServeWiringRequiresBearerOnLoopbackWithToken checks that a configured token is enforced on the TCP listener even when
// the listener is loopback: every route except liveness needs it there, and the Unix socket still needs none.
func TestServeWiringRequiresBearerOnLoopbackWithToken(t *testing.T) {
	isolateRuntime(t)
	svc, d := startWiring(t, ServeHandlerConfig{AuthToken: wiringToken, Loopback: true})

	tests := []struct {
		name        string
		ep          wiringEndpoint
		req         wiringRequest
		wantStatus  int
		wantCode    string
		wantScrapes int32
	}{
		{
			name:       "liveness needs no token",
			ep:         d.tcp,
			req:        wiringRequest{method: http.MethodGet, path: wiringLivenessPath},
			wantStatus: http.StatusOK,
		},
		{
			name:       "metrics without token",
			ep:         d.tcp,
			req:        wiringRequest{method: http.MethodGet, path: wiringMetricsPath},
			wantStatus: http.StatusUnauthorized,
			wantCode:   "UNAUTHORIZED",
		},
		{
			name:       "scrape without token",
			ep:         d.tcp,
			req:        scrapeRequest(nil),
			wantStatus: http.StatusUnauthorized,
			wantCode:   "UNAUTHORIZED",
		},
		{
			name:       "scrape with another token",
			ep:         d.tcp,
			req:        scrapeRequest(bearer("wrong-token")),
			wantStatus: http.StatusUnauthorized,
			wantCode:   "UNAUTHORIZED",
		},
		{
			name:        "scrape with the token",
			ep:          d.tcp,
			req:         scrapeRequest(bearer(wiringToken)),
			wantStatus:  http.StatusOK,
			wantScrapes: 1,
		},
		{
			name:       "mcp without token",
			ep:         d.tcp,
			req:        wiringRequest{method: http.MethodPost, path: wiringMCPPath, body: "{}"},
			wantStatus: http.StatusUnauthorized,
			wantCode:   "UNAUTHORIZED",
		},
		{
			name:        "unix scrape needs no token",
			ep:          d.unix,
			req:         scrapeRequest(nil),
			wantStatus:  http.StatusOK,
			wantScrapes: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := svc.scrapes.Load()
			resp := tt.ep.send(t, tt.req)
			if resp.status != tt.wantStatus {
				t.Fatalf("status = %d, want %d; body %s", resp.status, tt.wantStatus, resp.body)
			}
			if tt.wantCode != "" {
				if code := errorCode(t, resp); code != tt.wantCode {
					t.Fatalf("code = %q, want %q", code, tt.wantCode)
				}
			}
			if got := svc.scrapes.Load() - before; got != tt.wantScrapes {
				t.Fatalf("service scrapes = %d, want %d", got, tt.wantScrapes)
			}
		})
	}
}

// TestServeWiringMCPOnBothListeners checks that the MCP endpoint answers initialize and tools/list on both listeners with
// exactly the three Webtile Scrape tools, and that a tool call reaches the same service.
func TestServeWiringMCPOnBothListeners(t *testing.T) {
	isolateRuntime(t)
	svc, d := startWiring(t, ServeHandlerConfig{Loopback: true})

	for _, ep := range d.listeners() {
		t.Run(ep.name, func(t *testing.T) {
			session := connectWiringMCP(t, ep)
			if info := session.InitializeResult().ServerInfo; info.Name != "webtile-scrape" || info.Title != "Webtile Scrape" || info.Version != wiringVersion {
				t.Fatalf("ServerInfo = %+v, want webtile/Webtile %s", info, wiringVersion)
			}
			assertWiringTools(t, session)

			before := svc.scrapes.Load()
			result, err := session.CallTool(t.Context(), &mcp.CallToolParams{
				Name:      "scrape",
				Arguments: json.RawMessage(`{"url":"https://example.test/"}`),
			})
			if err != nil {
				t.Fatalf("CallTool scrape: %v", err)
			}
			if result.IsError {
				t.Fatal("CallTool scrape IsError = true")
			}
			if got := svc.scrapes.Load() - before; got != 1 {
				t.Fatalf("service scrapes = %d, want 1", got)
			}
		})
	}
}

// TestServeWiringMCPWithBearerOffLoopback checks that the SDK client connects to the TCP MCP endpoint when it sends the
// token, and that the Unix socket MCP endpoint needs no token.
func TestServeWiringMCPWithBearerOffLoopback(t *testing.T) {
	isolateRuntime(t)
	_, d := startWiring(t, ServeHandlerConfig{AuthToken: wiringToken, Loopback: false})

	assertWiringTools(t, connectWiringMCP(t, d.tcp.withHeader("Authorization", "Bearer "+wiringToken)))
	assertWiringTools(t, connectWiringMCP(t, d.unix))
}

// TestServeWiringSendsNoCORSHeaders checks that neither listener sends an Access-Control-* header, including on a CORS
// preflight request.
func TestServeWiringSendsNoCORSHeaders(t *testing.T) {
	isolateRuntime(t)
	_, d := startWiring(t, ServeHandlerConfig{Loopback: true})

	origin := http.Header{"Origin": {"https://evil.example"}}
	preflight := http.Header{
		"Origin":                        {"https://evil.example"},
		"Access-Control-Request-Method": {http.MethodPost},
	}
	requests := []wiringRequest{
		{method: http.MethodGet, path: wiringLivenessPath, header: origin},
		{method: http.MethodPost, path: wiringScrapePath, body: `{"url":"https://example.test/"}`, header: origin},
		{method: http.MethodOptions, path: wiringScrapePath, header: preflight},
		{method: http.MethodOptions, path: wiringMCPPath, header: preflight},
	}
	for _, ep := range d.listeners() {
		t.Run(ep.name, func(t *testing.T) {
			for _, req := range requests {
				resp := ep.send(t, req)
				for key := range resp.header {
					if strings.HasPrefix(strings.ToLower(key), "access-control-") {
						t.Errorf("%s %s sent CORS header %s", req.method, req.path, key)
					}
				}
			}
		})
	}
}

// TestServeWiringLogsPanicOnServeLogger checks that a panic of the service is recorded on the logger that the serve
// command passes in, and that each listener answers the panic with 500 INTERNAL_ERROR.
func TestServeWiringLogsPanicOnServeLogger(t *testing.T) {
	isolateRuntime(t)
	logs := &logBuffer{}
	tcp, unix, err := buildServeHandlers(&panicService{}, wiringVersion, ServeHandlerConfig{
		Loopback: true,
		Logger:   slog.New(slog.NewTextHandler(logs, nil)),
	})
	if err != nil {
		t.Fatalf("buildServeHandlers: %v", err)
	}
	d := startWiredDaemon(t, tcp, unix, "")

	for _, ep := range d.listeners() {
		t.Run(ep.name, func(t *testing.T) {
			before := strings.Count(logs.String(), "panic serving request")
			resp := ep.send(t, scrapeRequest(nil))
			if resp.status != http.StatusInternalServerError {
				t.Fatalf("status = %d, want 500; body %s", resp.status, resp.body)
			}
			if code := errorCode(t, resp); code != "INTERNAL_ERROR" {
				t.Fatalf("code = %q, want INTERNAL_ERROR", code)
			}
			if got := strings.Count(logs.String(), "panic serving request") - before; got != 1 {
				t.Fatalf("panic records on the serve logger = %d, want 1; log %q", got, logs.String())
			}
		})
	}
}

// TestServeLoopbackFlag checks that the serve command sets ServeHandlerConfig.Loopback from the listen address.
func TestServeLoopbackFlag(t *testing.T) {
	isolateRuntime(t)

	tests := []struct {
		listen string
		want   bool
	}{
		{listen: "127.0.0.1:0", want: true},
		{listen: "[::1]:0", want: true},
		{listen: "localhost:0", want: true},
		{listen: "0.0.0.0:0", want: false},
		{listen: "192.0.2.10:0", want: false},
		{listen: "off", want: true},
		{listen: "OFF", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.listen, func(t *testing.T) {
			captured := captureServeConfig(t)
			var stderr bytes.Buffer
			code := executeServe(context.Background(), []string{"--listen", tt.listen}, mapEnv(nil), &stderr)
			if code != exitFailure || !strings.Contains(stderr.String(), "stop before listening") {
				t.Fatalf("exit code = %d, stderr %q; want the factory failure", code, stderr.String())
			}
			if captured.Loopback != tt.want {
				t.Fatalf("Loopback = %v for %s, want %v", captured.Loopback, tt.listen, tt.want)
			}
			if captured.Logger == nil {
				t.Fatal("Logger is nil, want the logger that executeServe builds")
			}
		})
	}
}
