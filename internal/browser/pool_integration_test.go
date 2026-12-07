package browser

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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/target"
	"github.com/webtile-oss/scrape/internal/egress"
	"github.com/webtile-oss/scrape/internal/netutil"
	"github.com/webtile-oss/scrape/internal/rcerr"
)

// Real-browser tests run only when WEBTILE_SCRAPE_TEST_BROWSER=1. They use WEBTILE_SCRAPE_BROWSER_BIN, or FindBinary when that is
// unset. WEBTILE_SCRAPE_TEST_BROWSER_NO_SANDBOX=1 passes --no-sandbox to the browser. A TMPDIR longer than Chromium allows needs a
// short runtime directory, which the tests make below the directory named by shortDirEnv.
const (
	integrationEnv       = "WEBTILE_SCRAPE_TEST_BROWSER"
	integrationBinEnv    = "WEBTILE_SCRAPE_BROWSER_BIN"
	integrationNoSandbox = "WEBTILE_SCRAPE_TEST_BROWSER_NO_SANDBOX"
	pngSignature         = "\x89PNG\r\n\x1a\n"
	// fakeSiteHost is a public-looking name that the route dialer maps to the local test server.
	fakeSiteHost = "site.example"
	// shortDirEnv names the directory under which the real-browser tests make their runtime directory.
	shortDirEnv = "WEBTILE_SCRAPE_TEST_SHORT_DIR"
	// integrationRuntimeDirMax is the longest runtime directory, in bytes, that a real-browser test uses (45 - len("/webtile/scrape/b")).
	// A subdirectory made by os.MkdirTemp(root, "rt") adds at most 13 bytes, so the root named by shortDirEnv must be at most 15 bytes.
	integrationRuntimeDirMax = 28
)

// hitLog counts the requests a test server receives, per path.
type hitLog struct {
	mu    sync.Mutex
	paths map[string]int
	// headers holds the headers of the most recent request, by path.
	headers map[string]http.Header
}

// count returns the number of requests received for path.
func (h *hitLog) count(path string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.paths[path]
}

// header returns the headers of the most recent request for path.
func (h *hitLog) header(path string) http.Header {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.headers[path]
}

// startSite starts a test server that serves pages by path and counts every request. Closing the server
// happens when the test ends.
func startSite(t *testing.T, pages map[string]string) (*httptest.Server, *hitLog) {
	t.Helper()
	hits, handler := siteHandler(pages)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv, hits
}

// startTLSSite is startSite over TLS. The server presents a self-signed certificate, which the browser accepts only when
// the pool runs with --ignore-certificate-errors.
func startTLSSite(t *testing.T, pages map[string]string) (*httptest.Server, *hitLog) {
	t.Helper()
	hits, handler := siteHandler(pages)
	srv := httptest.NewTLSServer(handler)
	t.Cleanup(srv.Close)
	return srv, hits
}

// siteHandler returns the handler of startSite and startTLSSite, and the log that it fills.
func siteHandler(pages map[string]string) (*hitLog, http.Handler) {
	hits := &hitLog{paths: map[string]int{}, headers: map[string]http.Header{}}
	return hits, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// no-store keeps the browser's memory cache out of the way: every request must reach the origin.
		w.Header().Set("Cache-Control", "no-store")
		hits.mu.Lock()
		hits.paths[r.URL.Path]++
		hits.headers[r.URL.Path] = r.Header.Clone()
		hits.mu.Unlock()
		body, ok := pages[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if strings.HasSuffix(r.URL.Path, ".png") {
			w.Header().Set("Content-Type", "image/png")
		} else if strings.HasSuffix(r.URL.Path, ".css") {
			w.Header().Set("Content-Type", "text/css")
		} else {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
		}
		_, _ = io.WriteString(w, body)
	})
}

// routeDialer sends the test site host to its local listener without the SSRF check, and dials every other
// address through base. The local listener is the only target that bypasses the check.
type routeDialer struct {
	routes map[string]string
	base   netutil.ContextDialer
}

// DialContext implements netutil.ContextDialer.
func (d routeDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if to, ok := d.routes[addr]; ok {
		return egress.DirectDialer{}.DialContext(ctx, network, to)
	}
	return d.base.DialContext(ctx, network, addr)
}

// integrationBrowser skips the test unless real-browser tests are enabled, and returns the browser binary path.
func integrationBrowser(t *testing.T) string {
	t.Helper()
	if os.Getenv(integrationEnv) != "1" {
		t.Skipf("set %s=1 to run real-browser tests", integrationEnv)
	}
	bin, err := FindBinary(os.Getenv(integrationBinEnv), DefaultEnv())
	if err != nil {
		t.Fatalf("find browser: %v", err)
	}
	return bin
}

// newIntegrationPool returns a pool that drives the real browser, closed when the test ends.
func newIntegrationPool(t *testing.T, dialer netutil.ContextDialer, idle time.Duration, profileRoot string) *Pool {
	t.Helper()
	return newIntegrationPoolConfig(t, PoolConfig{Dialer: dialer, IdleTimeout: idle, ProfileRoot: profileRoot})
}

// integrationPoolConfig fills in the fields of a real-browser pool config that do not depend on a runtime directory: the
// profile root, the host environment of the tests, the logger and the sandbox flag.
func integrationPoolConfig(t *testing.T, cfg PoolConfig) PoolConfig {
	t.Helper()
	if cfg.ProfileRoot == "" {
		cfg.ProfileRoot = t.TempDir()
	}
	if isZeroEnv(cfg.Env) {
		cfg.Env = testPoolEnv()
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	cfg.NoSandbox = cfg.NoSandbox || os.Getenv(integrationNoSandbox) == "1"
	return cfg
}

// integrationRuntimeDir returns the runtime directory of a real-browser pool. It returns "" when TMPDIR fits the 62-byte
// Chromium temporary directory limit (chooseBrowserTmpBase succeeds without a runtime directory). Above 62 bytes, it
// returns a new subdirectory of WEBTILE_SCRAPE_TEST_SHORT_DIR, see makeIntegrationRuntimeDir.
func integrationRuntimeDir(t *testing.T) string {
	t.Helper()
	if _, err := chooseBrowserTmpBase(os.TempDir(), ""); err == nil {
		return ""
	}
	return makeIntegrationRuntimeDir(t, integrationShortRoot(t))
}

// integrationShortRoot returns WEBTILE_SCRAPE_TEST_SHORT_DIR. It skips the test when the variable is empty, because a TMPDIR
// longer than the 62-byte limit (or >57 bytes when preferring a private runtime directory) needs a short runtime directory.
func integrationShortRoot(t *testing.T) string {
	t.Helper()
	root := os.Getenv(shortDirEnv)
	if root == "" {
		t.Skipf("TMPDIR is longer than the browser tier's 62-byte limit (or needs a short XDG_RUNTIME_DIR above 57 bytes): set %s to a directory of at most 15 bytes to run this browser test", shortDirEnv)
	}
	return root
}

// makeIntegrationRuntimeDir makes the runtime directory of one test: a new subdirectory of root, removed when the test ends.
// The test skips when that subdirectory is longer than integrationRuntimeDirMax bytes, because the browser's temporary
// directory must fit below it.
func makeIntegrationRuntimeDir(t *testing.T, root string) string {
	t.Helper()
	dir, err := os.MkdirTemp(root, "rt")
	if err != nil {
		t.Fatalf("create runtime directory under %s: %v", shortDirEnv, err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if len(dir) > integrationRuntimeDirMax {
		t.Skipf("runtime directory under %s is %d bytes, longer than %d: set %s to a directory of at most 15 bytes", shortDirEnv, len(dir), integrationRuntimeDirMax, shortDirEnv)
	}
	return dir
}

// pageDialer returns the pinned dialer that allows private addresses, for pages served from 127.0.0.1.
func pageDialer() netutil.ContextDialer {
	return netutil.NewPinnedDialer(net.DefaultResolver, egress.DirectDialer{}, true)
}

// strictDialer returns the pinned dialer with the SSRF check on, routing fakeSiteHost to site.
func strictDialer(site string) netutil.ContextDialer {
	return routeDialer{
		routes: map[string]string{fakeSiteHost + ":80": site},
		base:   netutil.NewPinnedDialer(net.DefaultResolver, egress.DirectDialer{}, false),
	}
}

// currentBrowser returns the running Chromium of p, or nil when none is up.
func currentBrowser(p *Pool) *chromeBrowser {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sess == nil {
		return nil
	}
	return p.sess.browser.(*chromeBrowser)
}

// renderOK renders req and fails the test on error.
func renderOK(t *testing.T, p *Pool, req RenderRequest) *RenderResult {
	t.Helper()
	res, err := p.Render(context.Background(), req)
	if err != nil {
		t.Fatalf("Render(%s) error = %v", req.URL, err)
	}
	return res
}

// renderCode renders req and returns the rcerr code of its error.
func renderCode(t *testing.T, p *Pool, req RenderRequest) rcerr.Code {
	t.Helper()
	_, err := p.Render(context.Background(), req)
	if err == nil {
		t.Fatalf("Render(%s) succeeded, want an error", req.URL)
	}
	code, ok := rcerr.CodeOf(err)
	if !ok {
		t.Fatalf("Render(%s) error = %v has no rcerr code", req.URL, err)
	}
	return code
}

func TestIntegrationStaticPage(t *testing.T) {
	srv, _ := startSite(t, map[string]string{
		"/": `<html><head><title>Static Title</title></head><body><p>hello static</p></body></html>`,
	})
	p := newIntegrationPool(t, pageDialer(), time.Hour, t.TempDir())

	res := renderOK(t, p, RenderRequest{URL: srv.URL + "/", Timeout: 60 * time.Second})
	if res.StatusCode != http.StatusOK {
		t.Errorf("StatusCode = %d, want 200", res.StatusCode)
	}
	if !strings.HasPrefix(res.ContentType, "text/html") {
		t.Errorf("ContentType = %q, want text/html", res.ContentType)
	}
	if res.Title != "Static Title" {
		t.Errorf("Title = %q, want %q", res.Title, "Static Title")
	}
	if !strings.Contains(res.HTML, "hello static") || !strings.HasPrefix(res.HTML, "<!DOCTYPE html>") {
		t.Errorf("HTML = %q, want the static body after <!DOCTYPE html>", res.HTML)
	}
	if res.FinalURL != srv.URL+"/" {
		t.Errorf("FinalURL = %q, want %q", res.FinalURL, srv.URL+"/")
	}
}

func TestIntegrationSettleCapturesJSRenderedBody(t *testing.T) {
	srv, _ := startSite(t, map[string]string{
		"/": `<html><head><title>Late</title></head><body><div id="app"></div>` +
			`<script>setTimeout(() => { document.getElementById('app').textContent = 'filled late'; }, 300);</script></body></html>`,
	})
	p := newIntegrationPool(t, pageDialer(), time.Hour, t.TempDir())

	res := renderOK(t, p, RenderRequest{URL: srv.URL + "/", Timeout: 60 * time.Second})
	if !strings.Contains(res.HTML, "filled late") {
		t.Fatalf("HTML does not contain the text that JavaScript added after 300 ms: %q", res.HTML)
	}
}

func TestIntegrationOpenShadowDOMIsFlattened(t *testing.T) {
	srv, _ := startSite(t, map[string]string{
		"/": `<html><head><title>Shadow</title></head><body><x-card id="c">light text</x-card>` +
			`<script>const root = document.getElementById('c').attachShadow({mode: 'open'});` +
			`root.innerHTML = '<span>shadow secret</span>';</script></body></html>`,
	})
	p := newIntegrationPool(t, pageDialer(), time.Hour, t.TempDir())

	res := renderOK(t, p, RenderRequest{URL: srv.URL + "/", Timeout: 60 * time.Second})
	for _, want := range []string{"shadow secret", "data-webtile-scrape-shadow", "light text"} {
		if !strings.Contains(res.HTML, want) {
			t.Errorf("HTML lacks %q: %q", want, res.HTML)
		}
	}
}

func TestIntegrationScreenshotIsPNG(t *testing.T) {
	srv, _ := startSite(t, map[string]string{"/": `<html><body><p>shot</p></body></html>`})
	p := newIntegrationPool(t, pageDialer(), time.Hour, t.TempDir())

	res := renderOK(t, p, RenderRequest{URL: srv.URL + "/", Screenshot: true, Timeout: 60 * time.Second})
	if !bytes.HasPrefix(res.Screenshot, []byte(pngSignature)) {
		t.Fatalf("Screenshot does not start with the PNG signature: %d bytes", len(res.Screenshot))
	}
}

func TestIntegrationBlockMediaRefusesAssets(t *testing.T) {
	page := `<html><head><title>Assets</title><link rel="stylesheet" href="/style.css"></head>` +
		`<body><img src="/pic.png"><p>assets</p></body></html>`
	srv, hits := startSite(t, map[string]string{
		"/":          page,
		"/style.css": "body { color: red; }",
		"/pic.png":   "not really a png",
	})
	p := newIntegrationPool(t, pageDialer(), time.Hour, t.TempDir())

	renderOK(t, p, RenderRequest{URL: srv.URL + "/", BlockMedia: true, Timeout: 60 * time.Second})
	for _, path := range []string{"/style.css", "/pic.png"} {
		if n := hits.count(path); n != 0 {
			t.Errorf("BlockMedia render reached %s %d times, want 0", path, n)
		}
	}

	renderOK(t, p, RenderRequest{URL: srv.URL + "/", BlockMedia: true, Screenshot: true, Timeout: 60 * time.Second})
	for _, path := range []string{"/style.css", "/pic.png"} {
		if n := hits.count(path); n == 0 {
			t.Errorf("screenshot render never reached %s; a screenshot must not block assets", path)
		}
	}
}

func TestIntegrationExtraHeaderIsSent(t *testing.T) {
	srv, hits := startSite(t, map[string]string{"/": `<html><body>header</body></html>`})
	p := newIntegrationPool(t, pageDialer(), time.Hour, t.TempDir())

	renderOK(t, p, RenderRequest{
		URL:     srv.URL + "/",
		Headers: map[string]string{"X-Webtile-Scrape-Test": "yes"},
		Timeout: 60 * time.Second,
	})
	if got := hits.header("/").Get("X-Webtile-Scrape-Test"); got != "yes" {
		t.Fatalf("X-Webtile-Scrape-Test = %q, want yes", got)
	}
}

func TestIntegrationSSRFNavigationIsRefused(t *testing.T) {
	srv, hits := startSite(t, map[string]string{"/": `<html><body>private</body></html>`})
	p := newIntegrationPool(t, strictDialer(srv.Listener.Addr().String()), time.Hour, t.TempDir())

	if code := renderCode(t, p, RenderRequest{URL: srv.URL + "/", Timeout: 60 * time.Second}); code != rcerr.CodeSSRFBlocked {
		t.Fatalf("navigation to 127.0.0.1 error code = %s, want SSRF_BLOCKED", code)
	}
	if n := hits.count("/"); n != 0 {
		t.Fatalf("private test server received %d requests, want 0", n)
	}
}

func TestIntegrationSSRFSubresourceNeverReachesPrivateHost(t *testing.T) {
	private, privateHits := startSite(t, map[string]string{"/hit.png": "secret"})
	public, _ := startSite(t, map[string]string{
		"/": `<html><head><title>Public</title></head><body>` +
			`<img src="` + private.URL + `/hit.png"><p>public page</p>` +
			`<script>fetch('` + private.URL + `/hit.png').catch(() => {});</script></body></html>`,
	})
	p := newIntegrationPool(t, strictDialer(public.Listener.Addr().String()), time.Hour, t.TempDir())

	res := renderOK(t, p, RenderRequest{URL: "http://" + fakeSiteHost + "/", Timeout: 60 * time.Second})
	if !strings.Contains(res.HTML, "public page") {
		t.Fatalf("public page did not render: %q", res.HTML)
	}
	if n := privateHits.count("/hit.png"); n != 0 {
		t.Fatalf("private subresource reached %d times through the proxy, want 0", n)
	}
}

// startSilentServer starts a server that never answers a request. Its requests end when the test ends.
func startSilentServer(t *testing.T) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	silent := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(silent.Close)
	t.Cleanup(func() { close(release) })
	return silent
}

// warmPool returns a pool that has launched its browser and finished one render of a static page.
func warmPool(t *testing.T) *Pool {
	t.Helper()
	warm, _ := startSite(t, map[string]string{"/": `<html><body>warm</body></html>`})
	p := newIntegrationPool(t, pageDialer(), time.Hour, t.TempDir())
	renderOK(t, p, RenderRequest{URL: warm.URL + "/", Timeout: 60 * time.Second})
	return p
}

func TestIntegrationTimeoutOnSilentServer(t *testing.T) {
	silent := startSilentServer(t)
	p := warmPool(t)

	if code := renderCode(t, p, RenderRequest{URL: silent.URL + "/", Timeout: 2 * time.Second}); code != rcerr.CodeUpstreamTimeout {
		t.Fatalf("error code = %s, want UPSTREAM_TIMEOUT", code)
	}
}

// TestIntegrationTimedOutRenderReturnsPromptly checks that a render which times out returns within 4 s. The cleanup
// of its tab is skipped, so it does not wait for CDP commands that cannot complete.
func TestIntegrationTimedOutRenderReturnsPromptly(t *testing.T) {
	silent := startSilentServer(t)
	p := warmPool(t)

	start := time.Now()
	code := renderCode(t, p, RenderRequest{URL: silent.URL + "/", Timeout: 2 * time.Second})
	if elapsed := time.Since(start); code != rcerr.CodeUpstreamTimeout || elapsed >= 4*time.Second {
		t.Fatalf("timed-out render: code %s after %s, want UPSTREAM_TIMEOUT in under 4 s", code, elapsed)
	}
}

// TestIntegrationCancelledRenderReturnsPromptly checks that a render cancelled after one second returns within 3 s
// with the cancellation error.
func TestIntegrationCancelledRenderReturnsPromptly(t *testing.T) {
	silent := startSilentServer(t)
	p := warmPool(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	timer := time.AfterFunc(time.Second, cancel)
	defer timer.Stop()
	start := time.Now()
	_, err := p.Render(ctx, RenderRequest{URL: silent.URL + "/", Timeout: 60 * time.Second})
	elapsed := time.Since(start)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Render() error = %v, want context.Canceled", err)
	}
	if elapsed >= 3*time.Second {
		t.Fatalf("cancelled render returned after %s, want under 3 s", elapsed)
	}
}

// browserTargets returns how many targets and how many browser contexts the browser of b lists.
func browserTargets(t *testing.T, b *chromeBrowser) (targets, contexts int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	listed, err := cdp.Call(ctx, b.browser, target.GetTargets, target.GetTargetsParams{})
	if err != nil {
		t.Fatalf("Target.getTargets: %v", err)
	}
	ids, err := cdp.Call(ctx, b.browser, target.GetBrowserContexts, cdp.Empty{})
	if err != nil {
		t.Fatalf("Target.getBrowserContexts: %v", err)
	}
	return len(listed.TargetInfos), len(ids.BrowserContextIDs)
}

// TestIntegrationTimedOutRendersLeaveNoTargetOrContext runs 20 renders that time out and checks that the browser lists
// as many targets and browser contexts as before them. A tab or a context that a render leaked would stay listed.
func TestIntegrationTimedOutRendersLeaveNoTargetOrContext(t *testing.T) {
	silent := startSilentServer(t)
	p := warmPool(t)
	b := currentBrowser(p)
	baseTargets, baseContexts := browserTargets(t, b)

	const renders = 20
	for range renders {
		renderCode(t, p, RenderRequest{URL: silent.URL + "/", Timeout: time.Second})
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		targets, contexts := browserTargets(t, b)
		if targets == baseTargets && contexts == baseContexts {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("after %d timed-out renders: %d targets and %d browser contexts, want %d and %d",
				renders, targets, contexts, baseTargets, baseContexts)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestIntegrationIdleReapRemovesProfile(t *testing.T) {
	srv, _ := startSite(t, map[string]string{"/": `<html><body>idle</body></html>`})
	profileRoot := t.TempDir()
	p := newIntegrationPool(t, pageDialer(), 300*time.Millisecond, profileRoot)

	renderOK(t, p, RenderRequest{URL: srv.URL + "/", Timeout: 60 * time.Second})
	eventually(t, "idle reap", func() bool { return !p.Running() })
	// Running turns false before the shutdown finishes, so wait for the lifecycle transition to end.
	eventually(t, "idle shutdown to finish", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.busy == nil
	})
	entries, err := os.ReadDir(profileRoot)
	if err != nil {
		t.Fatalf("read profile root: %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), profilePrefix) {
			t.Fatalf("profile directory %q survived the idle reap", e.Name())
		}
	}

	renderOK(t, p, RenderRequest{URL: srv.URL + "/", Timeout: 60 * time.Second})
	if !p.Running() {
		t.Fatal("Running() = false right after a render that relaunched the browser")
	}
}

func TestIntegrationRecoversFromKilledBrowser(t *testing.T) {
	srv, _ := startSite(t, map[string]string{"/": `<html><body>alive</body></html>`})
	p := newIntegrationPool(t, pageDialer(), time.Hour, t.TempDir())
	renderOK(t, p, RenderRequest{URL: srv.URL + "/", Timeout: 60 * time.Second})

	crashed := currentBrowser(p)
	if err := crashed.browser.Process().Kill(); err != nil {
		t.Fatalf("kill browser process: %v", err)
	}
	eventually(t, "crashed browser dropped", func() bool { return !p.Running() })
	// Running turns false before the crash cleanup removes the profile, so wait for the lifecycle transition to end.
	eventually(t, "crash cleanup to finish", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.busy == nil
	})
	if _, err := os.Stat(crashed.profileDir); !os.IsNotExist(err) {
		t.Fatalf("profile directory %q of the killed browser survives: stat error %v", crashed.profileDir, err)
	}
	// The children of the killed browser must not write the directory back after the removal.
	time.Sleep(2 * time.Second)
	if _, err := os.Stat(crashed.profileDir); !os.IsNotExist(err) {
		t.Fatalf("profile directory %q of the killed browser came back: stat error %v", crashed.profileDir, err)
	}

	res := renderOK(t, p, RenderRequest{URL: srv.URL + "/", Timeout: 60 * time.Second})
	if !strings.Contains(res.HTML, "alive") {
		t.Fatalf("render after crash HTML = %q", res.HTML)
	}
}

func TestIntegrationConcurrentRenders(t *testing.T) {
	srv, _ := startSite(t, map[string]string{"/": `<html><head><title>Parallel</title></head><body>parallel</body></html>`})
	p := newIntegrationPool(t, pageDialer(), time.Hour, t.TempDir())

	const renders = 4
	var wg sync.WaitGroup
	errs := make(chan error, renders)
	for range renders {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := p.Render(context.Background(), RenderRequest{URL: srv.URL + "/", Timeout: 60 * time.Second})
			if err == nil && !strings.Contains(res.HTML, "parallel") {
				err = os.ErrInvalid
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Render() error = %v", err)
		}
	}
}
