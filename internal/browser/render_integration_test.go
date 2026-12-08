package browser

import (
	"bytes"
	"context"
	"fmt"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/chromedp/cdproto/cdp"
	cdpruntime "github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
	"github.com/webtile-oss/scrape/internal/egress"
	"github.com/webtile-oss/scrape/internal/netutil"
	"github.com/webtile-oss/scrape/internal/rcerr"
)

// Caller credentials that the header tests send. They must reach the same-site documents and nothing else.
const (
	testAuthorization = "Basic dXNlcjpwYXNz"
	testCookie        = "sid=abc123"
	testAPIKey        = "k-secret-value"
)

// recordedRequest is one request that a recording site received.
type recordedRequest struct {
	host   string
	path   string
	header http.Header
}

// recordingSite is a test server that logs every request with its host name, so that several fake sites can share one
// listener.
type recordingSite struct {
	mu   sync.Mutex
	reqs []recordedRequest
}

// requests returns the requests that host received for path.
func (s *recordingSite) requests(host, path string) []recordedRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []recordedRequest
	for _, r := range s.reqs {
		if r.host == host && r.path == path {
			out = append(out, r)
		}
	}
	return out
}

// count returns the number of requests that host received for path.
func (s *recordingSite) count(host, path string) int {
	return len(s.requests(host, path))
}

// startRecordingSite starts a server that answers bodies by "host/path" with a 200 page and redirects by "host/path"
// with a 302. Every other request gets a 404. Closing the server happens when the test ends.
func startRecordingSite(t *testing.T, bodies map[string]string, redirects map[string]string) (*httptest.Server, *recordingSite) {
	t.Helper()
	site := &recordingSite{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		site.mu.Lock()
		site.reqs = append(site.reqs, recordedRequest{host: strings.ToLower(host), path: r.URL.Path, header: r.Header.Clone()})
		site.mu.Unlock()

		key := strings.ToLower(host) + r.URL.Path
		if location, ok := redirects[key]; ok {
			w.Header().Set("Location", location)
			w.WriteHeader(http.StatusFound)
			return
		}
		body, ok := bodies[key]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if strings.HasSuffix(r.URL.Path, ".css") {
			w.Header().Set("Content-Type", "text/css")
		} else if strings.HasSuffix(r.URL.Path, ".png") {
			w.Header().Set("Content-Type", "image/png")
		} else {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, site
}

// routesTo returns route entries that send every host in hosts (port 80) to addr.
func routesTo(addr string, hosts ...string) map[string]string {
	routes := make(map[string]string, len(hosts))
	for _, h := range hosts {
		routes[h+":80"] = addr
	}
	return routes
}

// fixedResolver answers LookupNetIP for the names it maps and fails for every other name.
type fixedResolver map[string]netip.Addr

// LookupNetIP implements netutil.Resolver.
func (r fixedResolver) LookupNetIP(_ context.Context, _ string, host string) ([]netip.Addr, error) {
	if addr, ok := r[host]; ok {
		return []netip.Addr{addr}, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

// closedLoopbackPort returns a loopback address whose port has no listener.
func closedLoopbackPort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}
	return addr
}

// newIntegrationPoolConfig returns a pool built from cfg that drives the real browser, closed when the test ends.
// cfg.BinPath and RuntimeDir are filled in when they are unset, and integrationPoolConfig fills in the rest. A TMPDIR
// that Chromium cannot use gets a runtime directory from integrationRuntimeDir, or the test is skipped.
func newIntegrationPoolConfig(t *testing.T, cfg PoolConfig) *Pool {
	t.Helper()
	if cfg.BinPath == "" {
		cfg.BinPath = integrationBrowser(t)
	}
	if cfg.RuntimeDir == "" {
		cfg.RuntimeDir = integrationRuntimeDir(t)
	}
	p, err := NewPool(integrationPoolConfig(t, cfg))
	if err != nil {
		t.Fatalf("NewPool() error = %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

// callerHeaders returns the credentials that the header tests send with a render.
func callerHeaders() map[string]string {
	return map[string]string{
		"Authorization": testAuthorization,
		"Cookie":        testCookie,
		"X-Api-Key":     testAPIKey,
	}
}

// assertCallerHeaders fails the test when a request lacks the Authorization or X-Api-Key caller header, or carries a
// different value. The caller's Cookie is a host-only cookie, so assertHostCookie checks it.
func assertCallerHeaders(t *testing.T, what string, h http.Header) {
	t.Helper()
	if got := h.Get("Authorization"); got != testAuthorization {
		t.Errorf("%s Authorization = %q, want %q", what, got, testAuthorization)
	}
	if got := h.Get("X-Api-Key"); got != testAPIKey {
		t.Errorf("%s X-Api-Key = %q, want %q", what, got, testAPIKey)
	}
}

// assertHostCookie fails the test when a request does not carry the caller's cookie sid=abc123.
func assertHostCookie(t *testing.T, what string, h http.Header) {
	t.Helper()
	if got := h.Get("Cookie"); !strings.Contains(got, "sid=abc123") {
		t.Errorf("%s Cookie = %q, want it to carry sid=abc123", what, got)
	}
}

// assertNoHostCookie fails the test when a request carries the caller's cookie sid=abc123.
func assertNoHostCookie(t *testing.T, what string, h http.Header) {
	t.Helper()
	if got := h.Get("Cookie"); strings.Contains(got, "sid=abc123") {
		t.Errorf("%s Cookie = %q, want no caller cookie", what, got)
	}
}

// assertNoCallerHeaders fails the test when a request carries any caller header or the caller's cookie.
func assertNoCallerHeaders(t *testing.T, what string, h http.Header) {
	t.Helper()
	for _, name := range []string{"Authorization", "X-Api-Key"} {
		if got := h.Get(name); got != "" {
			t.Errorf("%s received %s = %q, want no caller header", what, name, got)
		}
	}
	assertNoHostCookie(t, what, h)
}

// headerScopeSite returns the recording site of the header tests. Its pages are served for site.example, the same
// site under another host name (cdn.site.example and www.site.example) and the third-party other.example.
func headerScopeSite(t *testing.T) (string, *recordingSite) {
	t.Helper()
	bodies := map[string]string{
		"site.example/": `<html><head><title>Scope</title>` +
			`<link rel="stylesheet" href="http://cdn.site.example/style.css"></head>` +
			`<body><img src="http://cdn.site.example/pic.png"><img src="/own.png">` +
			`<img src="http://other.example/tracker.png"><p>scope</p></body></html>`,
		"site.example/own.png":        "own",
		"cdn.site.example/style.css":  "body { color: red; }",
		"cdn.site.example/pic.png":    "cdn",
		"other.example/tracker.png":   "tracker",
		"other.example/landing":       `<html><head><title>Landing</title></head><body>landing</body></html>`,
		"www.site.example/landing":    `<html><head><title>Same site</title></head><body>same site</body></html>`,
		"site.example/after-redirect": `<html><body>after</body></html>`,
		"site.example/back":           `<html><body>back</body></html>`,
		"site.example/back-sibling":   `<html><body>back sibling</body></html>`,
		"other.example/js-bounce":     `<html><head><title>Bounce</title></head><body>bounce<script>location.href = "http://site.example/back?x=1";</script></body></html>`,
		"other.example/meta-bounce":   `<html><head><title>Meta</title><meta http-equiv="refresh" content="0;url=http://site.example/back?x=2"></head><body>meta</body></html>`,
		"site.example/xhr-page":       `<html><head><title>XHR</title></head><body><iframe src="http://other.example/landing"></iframe><img src="http://other.example/tracker.png"><script>fetch("/api").catch(() => {});</script></body></html>`,
		"site.example/api":            "api",
	}
	redirects := map[string]string{
		"site.example/go-other":         "http://other.example/landing",
		"site.example/go-same":          "http://www.site.example/landing",
		"site.example/go-chain-off":     "http://other.example/bounce",
		"other.example/bounce":          "http://site.example/back",
		"site.example/go-chain-sibling": "http://www.site.example/bounce",
		"www.site.example/bounce":       "http://site.example/back-sibling",
		"site.example/go-js":            "http://other.example/js-bounce",
		"site.example/go-meta":          "http://other.example/meta-bounce",
	}
	srv, site := startRecordingSite(t, bodies, redirects)
	return srv.Listener.Addr().String(), site
}

// scopeRoutes maps every fake host of the header tests to the recording site at addr.
func scopeRoutes(addr string) map[string]string {
	return routesTo(addr, "site.example", "cdn.site.example", "www.site.example", "other.example")
}

// scopeDialer dials the fake hosts of the header tests through the recording site, with the SSRF check on for every
// other address.
func scopeDialer(addr string) netutil.ContextDialer {
	return routeDialer{
		routes: scopeRoutes(addr),
		base:   netutil.NewPinnedDialer(net.DefaultResolver, egress.DirectDialer{}, false),
	}
}

func TestIntegrationHeadersReachSameSiteDocumentAndSubresources(t *testing.T) {
	addr, site := headerScopeSite(t)
	p := newIntegrationPoolConfig(t, PoolConfig{Dialer: scopeDialer(addr), IdleTimeout: time.Hour})

	renderOK(t, p, RenderRequest{URL: "http://site.example/", Headers: callerHeaders(), Timeout: 60 * time.Second})

	checks := []struct {
		host, path string
		// cookie is true when the request is on the requested host, which is the only host that gets the host-only cookie.
		cookie bool
	}{
		{"site.example", "/", true},
		{"site.example", "/own.png", true},
		{"cdn.site.example", "/style.css", false},
		{"cdn.site.example", "/pic.png", false},
	}
	for _, c := range checks {
		reqs := site.requests(c.host, c.path)
		if len(reqs) == 0 {
			t.Fatalf("%s%s was never requested", c.host, c.path)
		}
		assertCallerHeaders(t, c.host+c.path, reqs[0].header)
		if c.cookie {
			assertHostCookie(t, c.host+c.path, reqs[0].header)
		} else {
			assertNoHostCookie(t, c.host+c.path, reqs[0].header)
		}
	}
}

func TestIntegrationHeadersNeverReachThirdPartySubresource(t *testing.T) {
	addr, site := headerScopeSite(t)
	p := newIntegrationPoolConfig(t, PoolConfig{Dialer: scopeDialer(addr), IdleTimeout: time.Hour})

	renderOK(t, p, RenderRequest{URL: "http://site.example/", Headers: callerHeaders(), Timeout: 60 * time.Second})

	reqs := site.requests("other.example", "/tracker.png")
	if len(reqs) == 0 {
		t.Fatal("third-party tracker was never requested")
	}
	assertNoCallerHeaders(t, "other.example/tracker.png", reqs[0].header)
}

func TestIntegrationHeadersStopAtCrossSiteRedirect(t *testing.T) {
	addr, site := headerScopeSite(t)
	p := newIntegrationPoolConfig(t, PoolConfig{Dialer: scopeDialer(addr), IdleTimeout: time.Hour})

	res := renderOK(t, p, RenderRequest{URL: "http://site.example/go-other", Headers: callerHeaders(), Timeout: 60 * time.Second})
	if !strings.HasPrefix(res.FinalURL, "http://other.example/") {
		t.Fatalf("FinalURL = %q, want the cross-site redirect target", res.FinalURL)
	}
	reqs := site.requests("other.example", "/landing")
	if len(reqs) == 0 {
		t.Fatal("cross-site redirect target was never requested")
	}
	assertNoCallerHeaders(t, "cross-site redirect target other.example/landing", reqs[0].header)
}

func TestIntegrationHeadersKeepOnSameSiteRedirect(t *testing.T) {
	addr, site := headerScopeSite(t)
	p := newIntegrationPoolConfig(t, PoolConfig{Dialer: scopeDialer(addr), IdleTimeout: time.Hour})

	renderOK(t, p, RenderRequest{URL: "http://site.example/go-same", Headers: callerHeaders(), Timeout: 60 * time.Second})
	reqs := site.requests("www.site.example", "/landing")
	if len(reqs) == 0 {
		t.Fatal("same-site redirect target was never requested")
	}
	assertCallerHeaders(t, "same-site redirect target www.site.example/landing", reqs[0].header)
	assertNoHostCookie(t, "same-site redirect target www.site.example/landing", reqs[0].header)
}

// TestIntegrationHeadersStayStrippedWhenChainReturnsToSite checks a chain that leaves the site and returns. The returning
// hop gets no injected caller header. The caller's Cookie is a host-only jar cookie, so the browser attaches it on any
// request to the host, the returning hop included; the off-site hop gets none of it.
func TestIntegrationHeadersStayStrippedWhenChainReturnsToSite(t *testing.T) {
	addr, site := headerScopeSite(t)
	p := newIntegrationPoolConfig(t, PoolConfig{Dialer: scopeDialer(addr), IdleTimeout: time.Hour})

	res := renderOK(t, p, RenderRequest{URL: "http://site.example/go-chain-off", Headers: callerHeaders(), Timeout: 60 * time.Second})
	if res.FinalURL != "http://site.example/back" {
		t.Fatalf("FinalURL = %q, want the return to site.example/back", res.FinalURL)
	}
	first := site.requests("site.example", "/go-chain-off")
	if len(first) == 0 {
		t.Fatal("the first navigation was never requested")
	}
	assertCallerHeaders(t, "first navigation site.example/go-chain-off", first[0].header)
	assertHostCookie(t, "first navigation site.example/go-chain-off", first[0].header)

	off := site.requests("other.example", "/bounce")
	if len(off) == 0 {
		t.Fatal("cross-site hop other.example/bounce was never requested")
	}
	assertNoCallerHeaders(t, "cross-site hop other.example/bounce", off[0].header)

	back := site.requests("site.example", "/back")
	if len(back) == 0 {
		t.Fatal("returning hop site.example/back was never requested")
	}
	for _, name := range []string{"Authorization", "X-Api-Key"} {
		if got := back[0].header.Get(name); got != "" {
			t.Errorf("returning hop site.example/back received %s = %q, want no injected caller header", name, got)
		}
	}
	assertHostCookie(t, "returning hop site.example/back", back[0].header)
}

// assertNoInjectedCallerHeaders fails the test when a request carries the Authorization or X-Api-Key caller header. The
// host-only Cookie is not checked: the browser's jar sends it on any request to its host.
func assertNoInjectedCallerHeaders(t *testing.T, what string, h http.Header) {
	t.Helper()
	for _, name := range []string{"Authorization", "X-Api-Key"} {
		if got := h.Get(name); got != "" {
			t.Errorf("%s received %s = %q, want no caller header", what, name, got)
		}
	}
}

// TestIntegrationHeadersStopAfterScriptBounceToSite checks a page on another site that sends the browser back to the
// requested site with a script. The returning request is a new navigation, so the redirect chain rule does not see it;
// the render-level taint keeps the caller headers away.
func TestIntegrationHeadersStopAfterScriptBounceToSite(t *testing.T) {
	addr, site := headerScopeSite(t)
	p := newIntegrationPoolConfig(t, PoolConfig{Dialer: scopeDialer(addr), IdleTimeout: time.Hour})

	res := renderOK(t, p, RenderRequest{URL: "http://site.example/go-js", Headers: callerHeaders(), Timeout: 60 * time.Second})
	if !strings.HasPrefix(res.FinalURL, "http://site.example/back") {
		t.Fatalf("FinalURL = %q, want the return to site.example/back", res.FinalURL)
	}
	if n := site.count("other.example", "/js-bounce"); n == 0 {
		t.Fatal("cross-site page other.example/js-bounce was never requested")
	}
	back := site.requests("site.example", "/back")
	if len(back) == 0 {
		t.Fatal("returning request site.example/back was never requested")
	}
	for _, r := range back {
		assertNoInjectedCallerHeaders(t, "script bounce back to site.example/back", r.header)
	}
}

// TestIntegrationHeadersStopAfterMetaRefreshToSite is TestIntegrationHeadersStopAfterScriptBounceToSite with a meta
// refresh instead of a script.
func TestIntegrationHeadersStopAfterMetaRefreshToSite(t *testing.T) {
	addr, site := headerScopeSite(t)
	p := newIntegrationPoolConfig(t, PoolConfig{Dialer: scopeDialer(addr), IdleTimeout: time.Hour})

	renderOK(t, p, RenderRequest{URL: "http://site.example/go-meta", Headers: callerHeaders(), Timeout: 60 * time.Second})
	if n := site.count("other.example", "/meta-bounce"); n == 0 {
		t.Fatal("cross-site page other.example/meta-bounce was never requested")
	}
	back := site.requests("site.example", "/back")
	if len(back) == 0 {
		t.Fatal("meta refresh target site.example/back was never requested")
	}
	for _, r := range back {
		assertNoInjectedCallerHeaders(t, "meta refresh back to site.example/back", r.header)
	}
}

// TestIntegrationHeadersSurviveCrossSiteSubresources checks that a cross-site iframe and a cross-site image do not taint
// the render: a same-site fetch issued after them still carries the caller headers.
func TestIntegrationHeadersSurviveCrossSiteSubresources(t *testing.T) {
	addr, site := headerScopeSite(t)
	p := newIntegrationPoolConfig(t, PoolConfig{Dialer: scopeDialer(addr), IdleTimeout: time.Hour})

	renderOK(t, p, RenderRequest{URL: "http://site.example/xhr-page", Headers: callerHeaders(), Timeout: 60 * time.Second})
	if n := site.count("other.example", "/landing"); n == 0 {
		t.Fatal("cross-site iframe other.example/landing was never requested")
	}
	reqs := site.requests("site.example", "/api")
	if len(reqs) == 0 {
		t.Fatal("same-site fetch site.example/api was never requested")
	}
	assertCallerHeaders(t, "same-site fetch site.example/api after cross-site subresources", reqs[0].header)
}

func TestIntegrationHeadersKeepThroughSiblingHostChain(t *testing.T) {
	addr, site := headerScopeSite(t)
	p := newIntegrationPoolConfig(t, PoolConfig{Dialer: scopeDialer(addr), IdleTimeout: time.Hour})

	res := renderOK(t, p, RenderRequest{URL: "http://site.example/go-chain-sibling", Headers: callerHeaders(), Timeout: 60 * time.Second})
	if res.FinalURL != "http://site.example/back-sibling" {
		t.Fatalf("FinalURL = %q, want the return to site.example/back-sibling", res.FinalURL)
	}
	sibling := site.requests("www.site.example", "/bounce")
	if len(sibling) == 0 {
		t.Fatal("sibling hop www.site.example/bounce was never requested")
	}
	assertCallerHeaders(t, "sibling hop www.site.example/bounce", sibling[0].header)
	back := site.requests("site.example", "/back-sibling")
	if len(back) == 0 {
		t.Fatal("returning hop site.example/back-sibling was never requested")
	}
	assertCallerHeaders(t, "returning hop site.example/back-sibling", back[0].header)
	assertHostCookie(t, "returning hop site.example/back-sibling", back[0].header)
}

// cookieProbePage sets one cookie with a Set-Cookie header and one with document.cookie, and loads three probes: one from
// the requested host, one from another host of its registrable domain, and one from a third party.
const cookieProbePage = `<html><head><title>Cookies</title><script>document.cookie = "doc=script; path=/";</script></head>` +
	`<body><img src="/probe.png"><img src="http://cdn.site.example/probe.png"><img src="http://other.example/probe.png">` +
	`<p>cookies</p></body></html>`

// TestIntegrationCallerCookieIsHostOnly checks that the caller's Cookie becomes a host-only cookie. The page's own cookies,
// one from Set-Cookie and one from document.cookie, merge with it on the requested host. No other host gets it.
func TestIntegrationCallerCookieIsHostOnly(t *testing.T) {
	site := &recordingSite{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		site.mu.Lock()
		site.reqs = append(site.reqs, recordedRequest{host: requestHostName(r), path: r.URL.Path, header: r.Header.Clone()})
		site.mu.Unlock()
		switch r.URL.Path {
		case "/":
			w.Header().Set("Set-Cookie", "set=server; Path=/")
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, cookieProbePage)
		case "/probe.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = io.WriteString(w, "not really a png")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	p := newIntegrationPoolConfig(t, PoolConfig{Dialer: scopeDialer(srv.Listener.Addr().String()), IdleTimeout: time.Hour})

	headers := map[string]string{"Cookie": "sid=caller"}
	renderOK(t, p, RenderRequest{URL: "http://site.example/", Headers: headers, Timeout: 60 * time.Second})

	for _, c := range []struct {
		host, path string
		want       []string
	}{
		{"site.example", "/", []string{"sid=caller"}},
		{"site.example", "/probe.png", []string{"sid=caller", "set=server", "doc=script"}},
	} {
		reqs := site.requests(c.host, c.path)
		if len(reqs) == 0 {
			t.Fatalf("%s%s was never requested", c.host, c.path)
		}
		got := reqs[0].header.Get("Cookie")
		for _, want := range c.want {
			if !strings.Contains(got, want) {
				t.Errorf("%s%s Cookie = %q, want it to carry %s", c.host, c.path, got, want)
			}
		}
	}
	for _, c := range []struct{ host, path string }{
		{"cdn.site.example", "/probe.png"},
		{"other.example", "/probe.png"},
	} {
		reqs := site.requests(c.host, c.path)
		if len(reqs) == 0 {
			t.Fatalf("%s%s was never requested", c.host, c.path)
		}
		if got := reqs[0].header.Get("Cookie"); strings.Contains(got, "sid=caller") {
			t.Errorf("%s%s Cookie = %q, want no caller cookie", c.host, c.path, got)
		}
	}
}

// requestHostName returns the lower-case host name that r was sent to, without its port.
func requestHostName(r *http.Request) string {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.ToLower(host)
}

// TestIntegrationHeadersReachIDNSite checks a target whose host is internationalized. The pipeline passes the
// percent-encoded form, and Chromium requests the punycode host. The caller headers must reach the document and a
// same-site subresource under either form.
func TestIntegrationHeadersReachIDNSite(t *testing.T) {
	bodies := map[string]string{
		"xn--bcher-kva.example/":        `<html><head><title>IDN</title></head><body><img src="/own.png"><p>idn</p></body></html>`,
		"xn--bcher-kva.example/own.png": "own",
	}
	srv, site := startRecordingSite(t, bodies, nil)
	dialer := routeDialer{
		routes: routesTo(srv.Listener.Addr().String(), "xn--bcher-kva.example"),
		base:   netutil.NewPinnedDialer(net.DefaultResolver, egress.DirectDialer{}, false),
	}
	p := newIntegrationPoolConfig(t, PoolConfig{Dialer: dialer, IdleTimeout: time.Hour})

	renderOK(t, p, RenderRequest{URL: "http://b%C3%BCcher.example/", Headers: callerHeaders(), Timeout: 60 * time.Second})
	for _, path := range []string{"/", "/own.png"} {
		reqs := site.requests("xn--bcher-kva.example", path)
		if len(reqs) == 0 {
			t.Fatalf("xn--bcher-kva.example%s was never requested", path)
		}
		assertCallerHeaders(t, "xn--bcher-kva.example"+path, reqs[0].header)
	}
}

// TestIntegrationHeadersStayOnPortOfLoopbackAddress checks that a page on 127.0.0.1 port P1 does not send its caller
// headers to another port of 127.0.0.1, which is another site under the exact-host rule.
func TestIntegrationHeadersStayOnPortOfLoopbackAddress(t *testing.T) {
	otherSrv, otherSite := startRecordingSite(t, map[string]string{"127.0.0.1/probe.png": "not really a png"}, nil)
	bodies := map[string]string{
		"127.0.0.1/": `<html><head><title>Loopback</title></head><body>` +
			`<img src="` + otherSrv.URL + `/probe.png"><p>loopback</p></body></html>`,
	}
	srv, site := startRecordingSite(t, bodies, nil)
	p := newIntegrationPoolConfig(t, PoolConfig{Dialer: pageDialer(), IdleTimeout: time.Hour})

	// A Cookie is refused for an IP literal, so the headers are the injected ones only.
	headers := map[string]string{"Authorization": testAuthorization, "X-Api-Key": testAPIKey}
	renderOK(t, p, RenderRequest{URL: srv.URL + "/", Headers: headers, Timeout: 60 * time.Second})
	origin := site.requests("127.0.0.1", "/")
	if len(origin) == 0 {
		t.Fatal("origin page was never requested")
	}
	assertCallerHeaders(t, "origin 127.0.0.1 page", origin[0].header)

	probe := otherSite.requests("127.0.0.1", "/probe.png")
	if len(probe) == 0 {
		t.Fatal("other port probe was never requested")
	}
	for _, name := range []string{"Authorization", "X-Api-Key"} {
		if got := probe[0].header.Get(name); got != "" {
			t.Errorf("other port of 127.0.0.1 received %s = %q, want no caller header", name, got)
		}
	}
}

func TestIntegrationSSRFRedirectToPrivateHTTPSIsRefused(t *testing.T) {
	bodies := map[string]string{"site.example/": `<html><body>start</body></html>`}
	closed := closedLoopbackPort(t)
	redirects := map[string]string{"site.example/go-private": "https://" + closed + "/"}
	srv, _ := startRecordingSite(t, bodies, redirects)
	dialer := routeDialer{
		routes: routesTo(srv.Listener.Addr().String(), "site.example"),
		base:   netutil.NewPinnedDialer(net.DefaultResolver, egress.DirectDialer{}, false),
	}
	p := newIntegrationPoolConfig(t, PoolConfig{Dialer: dialer, IdleTimeout: time.Hour})

	if code := renderCode(t, p, RenderRequest{URL: "http://site.example/go-private", Timeout: 60 * time.Second}); code != rcerr.CodeSSRFBlocked {
		t.Fatalf("redirect to a private HTTPS address error code = %s, want SSRF_BLOCKED", code)
	}
}

func TestIntegrationSSRFRedirectToPrivateNameIsRefused(t *testing.T) {
	bodies := map[string]string{"site.example/": `<html><body>start</body></html>`}
	redirects := map[string]string{"site.example/go-private": "https://private.example/"}
	srv, _ := startRecordingSite(t, bodies, redirects)
	dialer := routeDialer{
		routes: routesTo(srv.Listener.Addr().String(), "site.example"),
		base: netutil.NewPinnedDialer(
			fixedResolver{"private.example": netip.MustParseAddr("127.0.0.1")},
			egress.DirectDialer{},
			false,
		),
	}
	p := newIntegrationPoolConfig(t, PoolConfig{Dialer: dialer, IdleTimeout: time.Hour})

	if code := renderCode(t, p, RenderRequest{URL: "http://site.example/go-private", Timeout: 60 * time.Second}); code != rcerr.CodeSSRFBlocked {
		t.Fatalf("redirect to a private name error code = %s, want SSRF_BLOCKED", code)
	}
}

func TestIntegrationSSRFDirectHTTPSPrivateIsRefused(t *testing.T) {
	srv, _ := startRecordingSite(t, map[string]string{"/": "private"}, nil)
	p := newIntegrationPoolConfig(t, PoolConfig{Dialer: strictDialer(srv.Listener.Addr().String()), IdleTimeout: time.Hour})

	target := "https://" + srv.Listener.Addr().String() + "/"
	if code := renderCode(t, p, RenderRequest{URL: target, Timeout: 60 * time.Second}); code != rcerr.CodeSSRFBlocked {
		t.Fatalf("navigation to %s error code = %s, want SSRF_BLOCKED", target, code)
	}
}

func TestIntegrationSSRFJavaScriptNavigationToPrivateIsRefused(t *testing.T) {
	closed := closedLoopbackPort(t)
	bodies := map[string]string{
		"site.example/": `<html><head><title>Jump</title></head><body>` +
			`<script>setTimeout(() => { location.href = "https://` + closed + `/"; }, 100);</script></body></html>`,
	}
	srv, _ := startRecordingSite(t, bodies, nil)
	dialer := routeDialer{
		routes: routesTo(srv.Listener.Addr().String(), "site.example"),
		base:   netutil.NewPinnedDialer(net.DefaultResolver, egress.DirectDialer{}, false),
	}
	p := newIntegrationPoolConfig(t, PoolConfig{Dialer: dialer, IdleTimeout: time.Hour})

	if code := renderCode(t, p, RenderRequest{URL: "http://site.example/", Timeout: 60 * time.Second}); code != rcerr.CodeSSRFBlocked {
		t.Fatalf("JavaScript navigation to a private HTTPS address error code = %s, want SSRF_BLOCKED", code)
	}
}

// privateHits counts the connections and the requests that a private target receives.
type privateHits struct {
	conns    atomic.Int64
	requests atomic.Int64
}

// startPrivateTarget starts a loopback server that counts every connection and request it receives. It serves TLS when
// useTLS is set. The SSRF tests use it as the private address that must stay untouched.
func startPrivateTarget(t *testing.T, useTLS bool) (*httptest.Server, *privateHits) {
	t.Helper()
	hits := &privateHits{}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.requests.Add(1)
		_, _ = io.WriteString(w, "private")
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			hits.conns.Add(1)
		}
	}
	if useTLS {
		srv.StartTLS()
	} else {
		srv.Start()
	}
	t.Cleanup(srv.Close)
	return srv, hits
}

// TestIntegrationSubFrameSSRFRefusalIsSilent checks that a refusal of the SSRF guard for a sub-frame does not fail the
// render. The public page embeds iframes to a private https address and a private http address, and an image from the
// private http address. The page renders, and neither private target receives a connection or a request.
func TestIntegrationSubFrameSSRFRefusalIsSilent(t *testing.T) {
	privateHTTPS, httpsHits := startPrivateTarget(t, true)
	privateHTTP, httpHits := startPrivateTarget(t, false)
	privateHTTPSAddr := privateHTTPS.Listener.Addr().String()
	privateHTTPAddr := privateHTTP.Listener.Addr().String()
	bodies := map[string]string{
		"site.example/": `<html><head><title>Frames</title></head><body>` +
			`<iframe src="https://` + privateHTTPSAddr + `/"></iframe>` +
			`<iframe src="http://` + privateHTTPAddr + `/"></iframe>` +
			`<img src="http://` + privateHTTPAddr + `/pic.png"><p>public frames</p></body></html>`,
	}
	srv, _ := startRecordingSite(t, bodies, nil)
	dialer := routeDialer{
		routes: routesTo(srv.Listener.Addr().String(), "site.example"),
		base:   netutil.NewPinnedDialer(net.DefaultResolver, egress.DirectDialer{}, false),
	}
	p := newIntegrationPoolConfig(t, PoolConfig{Dialer: dialer, IdleTimeout: time.Hour})

	res := renderOK(t, p, RenderRequest{URL: "http://site.example/", Timeout: 60 * time.Second})
	if !strings.Contains(res.HTML, "public frames") {
		t.Fatalf("public page did not render: %q", res.HTML)
	}
	targets := []struct {
		name string
		hits *privateHits
	}{
		{name: "private https", hits: httpsHits},
		{name: "private http", hits: httpHits},
	}
	for _, target := range targets {
		if n := target.hits.conns.Load(); n != 0 {
			t.Errorf("%s target accepted %d connections, want 0", target.name, n)
		}
		if n := target.hits.requests.Load(); n != 0 {
			t.Errorf("%s target received %d requests, want 0", target.name, n)
		}
	}
}

func TestIntegrationUnreachablePortIsFetchFailedNotSSRF(t *testing.T) {
	closed := closedLoopbackPort(t)
	p := newIntegrationPoolConfig(t, PoolConfig{Dialer: pageDialer(), IdleTimeout: time.Hour})

	if code := renderCode(t, p, RenderRequest{URL: "https://" + closed + "/", Timeout: 60 * time.Second}); code != rcerr.CodeFetchFailed {
		t.Fatalf("navigation to a closed port error code = %s, want FETCH_FAILED", code)
	}
}

// TestIntegrationRenderLoopNeverFetchesBlockedAssets renders the same page many times on one pool with BlockMedia. The
// assets of the page and the favicon must never reach the origin, even after the tab that rendered them has closed.
func TestIntegrationRenderLoopNeverFetchesBlockedAssets(t *testing.T) {
	bodies := map[string]string{
		"site.example/": `<html><head><title>Loop</title><link rel="stylesheet" href="/style.css"></head>` +
			`<body><img src="/pic.png"><p>loop</p></body></html>`,
		"site.example/style.css": "body { color: red; }",
		"site.example/pic.png":   "not really a png",
	}
	srv, site := startRecordingSite(t, bodies, nil)
	dialer := routeDialer{
		routes: routesTo(srv.Listener.Addr().String(), "site.example"),
		base:   netutil.NewPinnedDialer(net.DefaultResolver, egress.DirectDialer{}, false),
	}
	p := newIntegrationPoolConfig(t, PoolConfig{Dialer: dialer, IdleTimeout: time.Hour})

	const renders = 8
	for range renders {
		renderOK(t, p, RenderRequest{URL: "http://site.example/", BlockMedia: true, Timeout: 60 * time.Second})
	}
	if got := site.count("site.example", "/"); got != renders {
		t.Fatalf("document requests = %d, want %d", got, renders)
	}
	for _, path := range []string{"/style.css", "/pic.png", "/favicon.ico"} {
		if n := site.count("site.example", path); n != 0 {
			t.Errorf("BlockMedia renders reached %s %d times, want 0", path, n)
		}
	}
}

// injectingPage keeps adding an image, a stylesheet and a font to the document every 3 ms. The body uses a new font
// family each time, so the browser loads the font. The text of the body never changes, so the settle phase ends.
const injectingPage = `<html><head><title>Inject</title></head><body><p>inject</p><script>
let n = 0;
setInterval(() => {
  n++;
  const img = new Image();
  img.src = "/pic.png?n=" + n;
  document.body.appendChild(img);
  const link = document.createElement("link");
  link.rel = "stylesheet";
  link.href = "/style.css?n=" + n;
  document.head.appendChild(link);
  const style = document.createElement("style");
  style.textContent = "@font-face{font-family:f" + n + ";src:url(/font.woff?n=" + n + ")}";
  document.head.appendChild(style);
  document.body.style.fontFamily = "f" + n;
}, 3);
</script></body></html>`

// assertNoMediaHits fails the test when the origin received an image, a stylesheet or a font.
func assertNoMediaHits(t *testing.T, hits *hitLog) {
	t.Helper()
	for _, path := range []string{"/pic.png", "/style.css", "/font.woff"} {
		if n := hits.count(path); n != 0 {
			t.Errorf("BlockMedia renders reached %s %d times, want 0", path, n)
		}
	}
}

// renderInjectingPage renders the injecting page at url renders times on p with BlockMedia, concurrency renders at a time,
// and checks that every render loaded the document and that the origin got no media request. hits is the log of the origin.
func renderInjectingPage(t *testing.T, p *Pool, url string, hits *hitLog, renders, concurrency int) {
	t.Helper()
	jobs := make(chan struct{})
	errs := make(chan error, renders)
	var wg sync.WaitGroup
	for range concurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range jobs {
				_, err := p.Render(context.Background(), RenderRequest{URL: url, BlockMedia: true, Timeout: 60 * time.Second})
				errs <- err
			}
		}()
	}
	for range renders {
		jobs <- struct{}{}
	}
	close(jobs)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("Render() error = %v", err)
		}
	}
	if n := hits.count("/"); n != renders {
		t.Fatalf("document requests = %d, want %d", n, renders)
	}
	assertNoMediaHits(t, hits)
}

// TestIntegrationInjectedMediaNeverReachesOriginConcurrently renders the injecting page 100 times on one pool, four at
// a time. The image, stylesheet and font that the script adds during each render must never reach the origin.
func TestIntegrationInjectedMediaNeverReachesOriginConcurrently(t *testing.T) {
	srv, hits := startSite(t, map[string]string{"/": injectingPage})
	p := newIntegrationPool(t, pageDialer(), time.Hour, t.TempDir())
	renderInjectingPage(t, p, srv.URL+"/", hits, 100, 4)
}

// TestIntegrationInjectedMediaNeverReachesOriginSerially renders the injecting page 30 times one after another.
func TestIntegrationInjectedMediaNeverReachesOriginSerially(t *testing.T) {
	srv, hits := startSite(t, map[string]string{"/": injectingPage})
	p := newIntegrationPool(t, pageDialer(), time.Hour, t.TempDir())
	renderInjectingPage(t, p, srv.URL+"/", hits, 30, 1)
}

// TestIntegrationHTTPSInjectedMediaNeverReachesOriginConcurrently renders the injecting page over https 100 times on one
// pool, four at a time, with BlockMedia. A CONNECT tunnel that a closed tab left open must not carry a media request to
// the origin, so the origin must receive none. The browser trusts the test certificate through --ignore-certificate-errors.
func TestIntegrationHTTPSInjectedMediaNeverReachesOriginConcurrently(t *testing.T) {
	srv, hits := startTLSSite(t, map[string]string{"/": injectingPage})
	dialer := routeDialer{
		routes: map[string]string{"site.example:443": srv.Listener.Addr().String()},
		base:   pageDialer(),
	}
	p := newIntegrationPoolConfig(t, PoolConfig{
		Dialer:             dialer,
		IdleTimeout:        time.Hour,
		extraChromiumFlags: []chromiumFlag{{"ignore-certificate-errors", ""}},
	})
	renderInjectingPage(t, p, "https://site.example/", hits, 100, 4)
}

// fullPageHeight returns the height of the page of a screenshot that the test renders, read from the PNG header.
func decodePNGSize(t *testing.T, data []byte) (int, int) {
	t.Helper()
	if !bytes.HasPrefix(data, []byte(pngSignature)) {
		t.Fatalf("screenshot is not a PNG: %d bytes", len(data))
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("decode PNG config: %v", err)
	}
	return cfg.Width, cfg.Height
}

// tallPage returns a page whose scrollable height is height CSS pixels.
func tallPage(height int) string {
	return fmt.Sprintf(`<html><head><title>Tall</title></head><body><div style="height:%dpx">tall</div></body></html>`, height)
}

func TestIntegrationFullPageScreenshotIsClippedWhenTall(t *testing.T) {
	srv, _ := startRecordingSite(t, map[string]string{"127.0.0.1/": tallPage(20000)}, nil)
	p := newIntegrationPoolConfig(t, PoolConfig{Dialer: pageDialer(), IdleTimeout: time.Hour})

	res := renderOK(t, p, RenderRequest{URL: srv.URL + "/", Screenshot: true, ScreenshotFullPage: true, Timeout: 60 * time.Second})
	w, h := decodePNGSize(t, res.Screenshot)
	if h > maxScreenshotCSSHeight {
		t.Errorf("PNG height = %d, want at most %d", h, maxScreenshotCSSHeight)
	}
	if int64(w)*int64(h) > maxScreenshotDevicePixels {
		t.Errorf("PNG has %d pixels, want at most %d", int64(w)*int64(h), maxScreenshotDevicePixels)
	}
	want := fmt.Sprintf("screenshot clipped to %dx%d CSS px", w, h)
	if len(res.Warnings) != 1 || res.Warnings[0] != want {
		t.Fatalf("Warnings = %q, want [%q]", res.Warnings, want)
	}
}

func TestIntegrationFullPageScreenshotUnderCapIsNotClipped(t *testing.T) {
	srv, _ := startRecordingSite(t, map[string]string{"127.0.0.1/": tallPage(1000)}, nil)
	p := newIntegrationPoolConfig(t, PoolConfig{Dialer: pageDialer(), IdleTimeout: time.Hour})

	res := renderOK(t, p, RenderRequest{URL: srv.URL + "/", Screenshot: true, ScreenshotFullPage: true, Timeout: 60 * time.Second})
	_, h := decodePNGSize(t, res.Screenshot)
	if h < 1000 || h >= 1100 {
		t.Errorf("PNG height = %d, want the page height of about 1000 CSS px", h)
	}
	if len(res.Warnings) != 0 {
		t.Errorf("Warnings = %q, want none for a page under the caps", res.Warnings)
	}
}

func TestIntegrationMobileFullPageScreenshotAppliesDeviceScale(t *testing.T) {
	srv, _ := startRecordingSite(t, map[string]string{"127.0.0.1/": tallPage(20000)}, nil)
	p := newIntegrationPoolConfig(t, PoolConfig{Dialer: pageDialer(), IdleTimeout: time.Hour})

	res := renderOK(t, p, RenderRequest{
		URL: srv.URL + "/", Mobile: true, Screenshot: true, ScreenshotFullPage: true, Timeout: 60 * time.Second,
	})
	w, h := decodePNGSize(t, res.Screenshot)
	if w%mobileScale != 0 || h%mobileScale != 0 {
		t.Fatalf("PNG is %dx%d, want both sides multiples of the device scale %d", w, h, mobileScale)
	}
	if int64(w)*int64(h) > maxScreenshotDevicePixels {
		t.Errorf("PNG has %d pixels, want at most %d", int64(w)*int64(h), maxScreenshotDevicePixels)
	}
	want := fmt.Sprintf("screenshot clipped to %dx%d CSS px", w/mobileScale, h/mobileScale)
	if len(res.Warnings) != 1 || res.Warnings[0] != want {
		t.Fatalf("Warnings = %q, want [%q]", res.Warnings, want)
	}
}

// bigDocument returns a page whose serialized document is far larger than size UTF-16 code units.
func bigDocument(paragraphs int) string {
	var b strings.Builder
	b.WriteString("<html><head><title>Big</title></head><body>")
	for range paragraphs {
		b.WriteString("<p>paragraph of ordinary text that repeats to fill the document</p>")
	}
	b.WriteString("</body></html>")
	return b.String()
}

func TestIntegrationRenderTruncatesOversizedDocument(t *testing.T) {
	const capBytes = 64 << 10
	srv, _ := startRecordingSite(t, map[string]string{"127.0.0.1/": bigDocument(5000)}, nil)
	p := newIntegrationPoolConfig(t, PoolConfig{Dialer: pageDialer(), MaxBodyBytes: capBytes, IdleTimeout: time.Hour})

	res := renderOK(t, p, RenderRequest{URL: srv.URL + "/", Timeout: 60 * time.Second})
	if !res.Truncated {
		t.Fatal("Truncated = false, want true for a document above the cap")
	}
	if len(res.HTML) > capBytes {
		t.Fatalf("len(HTML) = %d, want at most %d", len(res.HTML), capBytes)
	}
	if !strings.HasPrefix(res.HTML, "<!DOCTYPE html>") {
		t.Errorf("HTML does not start with the doctype: %q", res.HTML[:min(len(res.HTML), 40)])
	}
}

func TestIntegrationRenderTruncationKeepsSurrogatePairsWhole(t *testing.T) {
	const capBytes = 64 << 10
	// Every emoji is a surrogate pair of two UTF-16 code units. The cut lands inside one of them for this layout.
	page := "<html><head><title>Emoji</title></head><body><p>" + strings.Repeat("\U0001F600", 40000) + "</p></body></html>"
	srv, _ := startRecordingSite(t, map[string]string{"127.0.0.1/": page}, nil)
	p := newIntegrationPoolConfig(t, PoolConfig{Dialer: pageDialer(), MaxBodyBytes: capBytes, IdleTimeout: time.Hour})

	res := renderOK(t, p, RenderRequest{URL: srv.URL + "/", Timeout: 60 * time.Second})
	if !res.Truncated {
		t.Fatal("Truncated = false, want true")
	}
	if !utf8.ValidString(res.HTML) || strings.ContainsRune(res.HTML, utf8.RuneError) {
		t.Fatal("HTML holds a split surrogate pair")
	}
}

func TestIntegrationOriginAuthChallengeNeverGetsProxyPassword(t *testing.T) {
	var mu sync.Mutex
	var seen []http.Header
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Clone())
		mu.Unlock()
		w.Header().Set("WWW-Authenticate", `Basic realm="origin"`)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, "<html><body>denied by origin</body></html>")
	}))
	t.Cleanup(origin.Close)
	p := newIntegrationPoolConfig(t, PoolConfig{Dialer: pageDialer(), IdleTimeout: time.Hour})

	res := renderOK(t, p, RenderRequest{URL: origin.URL + "/", Timeout: 60 * time.Second})
	if res.StatusCode != http.StatusUnauthorized {
		t.Errorf("StatusCode = %d, want 401", res.StatusCode)
	}
	if !strings.Contains(res.HTML, "denied by origin") {
		t.Errorf("HTML lacks the 401 page body: %q", res.HTML)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seen) == 0 {
		t.Fatal("origin received no request")
	}
	// Each render has its own proxy credential, which is never registered with the origin, so no origin request may
	// carry an Authorization or a Proxy-Authorization header.
	for _, h := range seen {
		for _, name := range []string{"Authorization", "Proxy-Authorization"} {
			if got := h.Get(name); got != "" {
				t.Fatalf("origin received header %s = %q, want none", name, got)
			}
		}
	}
}

func TestIntegrationAcceptLanguageIsExact(t *testing.T) {
	srv, site := startRecordingSite(t, map[string]string{"127.0.0.1/": `<html><body>lang</body></html>`}, nil)
	p := newIntegrationPoolConfig(t, PoolConfig{Dialer: pageDialer(), IdleTimeout: time.Hour})

	renderOK(t, p, RenderRequest{URL: srv.URL + "/", Timeout: 60 * time.Second})
	reqs := site.requests("127.0.0.1", "/")
	if len(reqs) == 0 {
		t.Fatal("origin received no request")
	}
	if got := reqs[0].header.Get("Accept-Language"); got != "en-US,en;q=0.9" {
		t.Fatalf("Accept-Language = %q, want exactly %q", got, "en-US,en;q=0.9")
	}
}

func TestIntegrationClientHintsMatchPlatform(t *testing.T) {
	page := `<html><head><title>Hints</title></head><body><p id="out">pending</p><script>` +
		`navigator.userAgentData.getHighEntropyValues(["platform"]).then((v) => {` +
		`document.getElementById("out").textContent = "platform=" + v.platform + ";brands=" + navigator.userAgentData.brands.length;` +
		`});</script></body></html>`
	srv, _ := startRecordingSite(t, map[string]string{"127.0.0.1/": page}, nil)
	p := newIntegrationPoolConfig(t, PoolConfig{Dialer: pageDialer(), IdleTimeout: time.Hour})

	res := renderOK(t, p, RenderRequest{URL: srv.URL + "/", Timeout: 60 * time.Second})
	want := "platform=" + platformName(runtime.GOOS) + ";brands="
	if !strings.Contains(res.HTML, want) || strings.Contains(res.HTML, want+"0") {
		t.Fatalf("HTML lacks client hints %q with non-empty brands: %q", want, res.HTML)
	}
}

// TestIntegrationUnreachablePlainHTTPNavigationIsFetchFailed checks that a plain-HTTP navigation the proxy cannot connect
// fails the render with FETCH_FAILED, and that the proxy's error reply never becomes page content. The targets are a
// closed loopback port and a name that does not resolve.
func TestIntegrationUnreachablePlainHTTPNavigationIsFetchFailed(t *testing.T) {
	closed := closedLoopbackPort(t)
	p := newIntegrationPoolConfig(t, PoolConfig{Dialer: pageDialer(), IdleTimeout: time.Hour})

	for _, target := range []string{"http://" + closed + "/", "http://nxdomain.invalid/"} {
		if code := renderCode(t, p, RenderRequest{URL: target, Timeout: 60 * time.Second}); code != rcerr.CodeFetchFailed {
			t.Errorf("navigation to %s error code = %s, want FETCH_FAILED", target, code)
		}
	}
}

// TestIntegrationJavaScriptNavigationToUnreachableHTTPIsFetchFailed checks that a location change by script to a
// plain-HTTP address the proxy cannot connect fails the render with FETCH_FAILED.
func TestIntegrationJavaScriptNavigationToUnreachableHTTPIsFetchFailed(t *testing.T) {
	closed := closedLoopbackPort(t)
	srv, _ := startSite(t, map[string]string{
		"/": `<html><head><title>Jump</title></head><body>start<script>setTimeout(() => { location.href = "http://` + closed + `/"; }, 100);</script></body></html>`,
	})
	p := newIntegrationPoolConfig(t, PoolConfig{Dialer: pageDialer(), IdleTimeout: time.Hour})

	if code := renderCode(t, p, RenderRequest{URL: srv.URL + "/", Timeout: 60 * time.Second}); code != rcerr.CodeFetchFailed {
		t.Fatalf("JavaScript navigation to an unreachable HTTP address error code = %s, want FETCH_FAILED", code)
	}
}

// TestIntegrationJavaScriptNavigationToUnreachableHTTPSIsFetchFailed checks that a location change by script to a closed
// HTTPS port fails the render with FETCH_FAILED.
func TestIntegrationJavaScriptNavigationToUnreachableHTTPSIsFetchFailed(t *testing.T) {
	closed := closedLoopbackPort(t)
	srv, _ := startSite(t, map[string]string{
		"/": `<html><head><title>Jump</title></head><body>start<script>setTimeout(() => { location.href = "https://` + closed + `/"; }, 100);</script></body></html>`,
	})
	p := newIntegrationPoolConfig(t, PoolConfig{Dialer: pageDialer(), IdleTimeout: time.Hour})

	if code := renderCode(t, p, RenderRequest{URL: srv.URL + "/", Timeout: 60 * time.Second}); code != rcerr.CodeFetchFailed {
		t.Fatalf("JavaScript navigation to a closed HTTPS port error code = %s, want FETCH_FAILED", code)
	}
}

// startResetListener starts a TCP listener that closes every connection as it arrives. The proxy can connect to it, so
// the proxy records nothing, but a TLS handshake with it fails in the browser.
func startResetListener(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	return ln.Addr().String()
}

// TestIntegrationJavaScriptNavigationToBrokenHTTPSIsFetchFailed checks that a script navigation to an HTTPS address that
// accepts the connection and fails the TLS handshake fails the render with FETCH_FAILED. The proxy connects, so it
// records nothing. The browser's error page is what fails the render.
func TestIntegrationJavaScriptNavigationToBrokenHTTPSIsFetchFailed(t *testing.T) {
	reset := startResetListener(t)
	srv, _ := startSite(t, map[string]string{
		"/": `<html><head><title>Jump</title></head><body>start<script>setTimeout(() => { location.href = "https://` + reset + `/"; }, 100);</script></body></html>`,
	})
	p := newIntegrationPoolConfig(t, PoolConfig{Dialer: pageDialer(), IdleTimeout: time.Hour})

	if code := renderCode(t, p, RenderRequest{URL: srv.URL + "/", Timeout: 60 * time.Second}); code != rcerr.CodeFetchFailed {
		t.Fatalf("JavaScript navigation to a broken HTTPS address error code = %s, want FETCH_FAILED", code)
	}
}

// TestIntegrationUnreachableSubresourceDoesNotFailRender checks that a script and an image on a host the proxy cannot
// resolve do not fail the render: only the hosts of main-frame documents decide its outcome.
func TestIntegrationUnreachableSubresourceDoesNotFailRender(t *testing.T) {
	bodies := map[string]string{
		"site.example/": `<html><head><title>Sub</title><script src="http://dead.example/app.js"></script></head>` +
			`<body><p>subresource page</p><img src="http://dead.example/pic.png"></body></html>`,
	}
	srv, _ := startRecordingSite(t, bodies, nil)
	dialer := routeDialer{
		routes: routesTo(srv.Listener.Addr().String(), "site.example"),
		base:   netutil.NewPinnedDialer(fixedResolver{}, egress.DirectDialer{}, true),
	}
	p := newIntegrationPoolConfig(t, PoolConfig{Dialer: dialer, IdleTimeout: time.Hour})

	res := renderOK(t, p, RenderRequest{URL: "http://site.example/", Timeout: 60 * time.Second})
	if !strings.Contains(res.HTML, "subresource page") {
		t.Fatalf("page did not render past its unreachable sub-resources: %q", res.HTML)
	}
}

// startNavigationSite starts a server whose pages move the browser on, so that the status of the result must come from
// the last committed document. /js and /meta move to /missing by script and by meta refresh. /missing is a 404 page of
// its own content type. /r1 redirects through /r2 to /plain.
func startNavigationSite(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		switch r.URL.Path {
		case "/js":
			writeDocument(w, http.StatusOK, "text/html; charset=utf-8", `<html><head><title>A</title></head><body>page a<script>location.href = "/missing";</script></body></html>`)
		case "/meta":
			writeDocument(w, http.StatusOK, "text/html; charset=utf-8", `<html><head><title>M</title><meta http-equiv="refresh" content="0; url=/missing"></head><body>page m</body></html>`)
		case "/missing":
			writeDocument(w, http.StatusNotFound, "text/html; charset=us-ascii", `<html><head><title>Missing</title></head><body>page b missing</body></html>`)
		case "/plain":
			writeDocument(w, http.StatusOK, "text/html; charset=utf-8", `<html><head><title>Plain</title></head><body>plain</body></html>`)
		case "/r1":
			http.Redirect(w, r, "/r2", http.StatusFound)
		case "/r2":
			http.Redirect(w, r, "/plain", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// writeDocument writes an HTML document with the given status and Content-Type.
func writeDocument(w http.ResponseWriter, status int, contentType, body string) {
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

// TestIntegrationStatusAndTypeFollowLastCommittedDocument checks that the status code, the content type, the final URL
// and the HTML all belong to the same document: the one the main frame committed last.
func TestIntegrationStatusAndTypeFollowLastCommittedDocument(t *testing.T) {
	srv := startNavigationSite(t)
	p := newIntegrationPoolConfig(t, PoolConfig{Dialer: pageDialer(), IdleTimeout: time.Hour})

	tests := []struct {
		name       string
		path       string
		wantPath   string
		wantStatus int
		wantType   string
		wantText   string
	}{
		{name: "script navigation to a missing page", path: "/js", wantPath: "/missing", wantStatus: http.StatusNotFound, wantType: "text/html; charset=us-ascii", wantText: "page b missing"},
		{name: "meta refresh to a missing page", path: "/meta", wantPath: "/missing", wantStatus: http.StatusNotFound, wantType: "text/html; charset=us-ascii", wantText: "page b missing"},
		{name: "plain page", path: "/plain", wantPath: "/plain", wantStatus: http.StatusOK, wantType: "text/html; charset=utf-8", wantText: "plain"},
		{name: "http redirect chain", path: "/r1", wantPath: "/plain", wantStatus: http.StatusOK, wantType: "text/html; charset=utf-8", wantText: "plain"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := renderOK(t, p, RenderRequest{URL: srv.URL + tt.path, Timeout: 60 * time.Second})
			if !strings.HasSuffix(res.FinalURL, tt.wantPath) {
				t.Errorf("FinalURL = %q, want suffix %q", res.FinalURL, tt.wantPath)
			}
			if res.StatusCode != tt.wantStatus {
				t.Errorf("StatusCode = %d, want %d", res.StatusCode, tt.wantStatus)
			}
			if res.ContentType != tt.wantType {
				t.Errorf("ContentType = %q, want %q", res.ContentType, tt.wantType)
			}
			if !strings.Contains(res.HTML, tt.wantText) {
				t.Errorf("HTML lacks %q: %q", tt.wantText, res.HTML)
			}
		})
	}
}

// TestIntegrationCaptureDoesNotRequestSubresourcesAgain checks that the inert copy of the capture does not load the
// subresources of the page a second time: an SVG use reference, an img with srcset and a stylesheet are each requested
// exactly once at the origin.
func TestIntegrationCaptureDoesNotRequestSubresourcesAgain(t *testing.T) {
	page := `<html><head><title>Inert</title><link rel="stylesheet" href="/style.css"></head>` +
		`<body><svg width="10" height="10"><use href="/sprite.svg#dot"/></svg>` +
		`<img srcset="/pic.png 1x" src="/pic.png" alt=""><p>inert</p></body></html>`
	srv, hits := startSite(t, map[string]string{
		"/":           page,
		"/style.css":  "p { color: red; }",
		"/sprite.svg": `<svg xmlns="http://www.w3.org/2000/svg"><symbol id="dot"><circle r="4" cx="5" cy="5"/></symbol></svg>`,
		"/pic.png":    "not really a png",
	})
	p := newIntegrationPool(t, pageDialer(), time.Hour, t.TempDir())

	res := renderOK(t, p, RenderRequest{URL: srv.URL + "/", BlockMedia: false, Timeout: 60 * time.Second})
	if !strings.Contains(res.HTML, "inert") {
		t.Fatalf("HTML lacks the page body: %q", res.HTML)
	}
	for _, path := range []string{"/style.css", "/sprite.svg", "/pic.png"} {
		if n := hits.count(path); n != 1 {
			t.Errorf("%s requested %d times, want exactly 1", path, n)
		}
	}
}

// TestIntegrationNestedOpenShadowRootsAreCaptured checks that an open shadow root that holds an element with its own open
// shadow root is flattened completely. The page builds the DOM in script from string pieces, so the inner text does not
// appear in the page source.
func TestIntegrationNestedOpenShadowRootsAreCaptured(t *testing.T) {
	page := `<html><head><title>Nested</title></head><body><x-outer id="o"></x-outer><script>` +
		`const outer = document.getElementById('o').attachShadow({mode: 'open'});` +
		`outer.innerHTML = '<x-inner id="i"></x-inner>';` +
		`const inner = outer.getElementById('i').attachShadow({mode: 'open'});` +
		`inner.innerHTML = '<b>' + ['inner', ' ', 'shadow', ' ', 'text'].join('') + '</b>';` +
		`</script></body></html>`
	srv, _ := startSite(t, map[string]string{"/": page})
	p := newIntegrationPool(t, pageDialer(), time.Hour, t.TempDir())

	res := renderOK(t, p, RenderRequest{URL: srv.URL + "/", Timeout: 60 * time.Second})
	if !strings.Contains(res.HTML, "inner shadow text") {
		t.Fatalf("HTML lacks the text of the nested shadow root: %q", res.HTML)
	}
	if n := strings.Count(res.HTML, "data-webtile-scrape-shadow"); n != 2 {
		t.Errorf("HTML holds %d shadow wrappers, want 2 (outer and inner): %q", n, res.HTML)
	}
}

// TestIntegrationLargeCJKCaptureStaysWithinBudget renders about 20 MiB of CJK text with a 1 MiB cap. The HTML must hold
// at most the cap in bytes and end at a rune boundary, the render must report the cut, and the Go heap must grow by less
// than 20 times the cap during the render. The CDP transport copies every byte of a message several times, so the growth
// is about 16 times the cap for this text; the growth is logged.
func TestIntegrationLargeCJKCaptureStaysWithinBudget(t *testing.T) {
	const capBytes = 1 << 20
	page := `<html><head><title>CJK</title></head><body><script>` +
		`for (let i = 0; i < 7000; i++) { const p = document.createElement('p'); p.textContent = '\u4e2d'.repeat(1000); document.body.appendChild(p); }` +
		`</script></body></html>`
	srv, _ := startSite(t, map[string]string{"/": page, "/warm": `<html><body>warm</body></html>`})
	p := newIntegrationPoolConfig(t, PoolConfig{Dialer: pageDialer(), MaxBodyBytes: capBytes, IdleTimeout: time.Hour})
	renderOK(t, p, RenderRequest{URL: srv.URL + "/warm", Timeout: 60 * time.Second})

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	res := renderOK(t, p, RenderRequest{URL: srv.URL + "/", Timeout: 120 * time.Second})
	runtime.ReadMemStats(&after)
	grown := after.TotalAlloc - before.TotalAlloc
	t.Logf("TotalAlloc grew by %d bytes during the render, %.2f times the %d-byte cap", grown, float64(grown)/capBytes, capBytes)

	if !res.Truncated {
		t.Fatal("Truncated = false, want true for about 20 MiB of text under a 1 MiB cap")
	}
	if len(res.HTML) > capBytes {
		t.Fatalf("len(HTML) = %d bytes, want at most %d", len(res.HTML), capBytes)
	}
	if !utf8.ValidString(res.HTML) || strings.ContainsRune(res.HTML, utf8.RuneError) {
		t.Fatal("HTML is not valid UTF-8 at the cut")
	}
	if grown >= 20*capBytes {
		t.Fatalf("TotalAlloc grew by %d bytes, want less than %d (20 times the cap)", grown, 20*capBytes)
	}
}

// cjkPage returns a page that builds paragraphs paragraphs of 1000 CJK characters each in script. The serialized document
// holds about 3 KB of UTF-8 per paragraph.
func cjkPage(paragraphs int) string {
	return fmt.Sprintf(`<html><head><title>CJK</title></head><body><script>`+
		`for (let i = 0; i < %d; i++) { const p = document.createElement('p'); p.textContent = '\u4e2d'.repeat(1000); document.body.appendChild(p); }`+
		`</script></body></html>`, paragraphs)
}

// TestIntegrationCaptureAllocationDoesNotScaleWithDocument renders CJK pages of about 10 MiB and 40 MiB with the same 1 MiB
// cap. Both renders must be cut at the cap, and the heap growth of the 40 MiB render must stay within 25% of the 10 MiB
// render. Each size is rendered three times and the median growth is compared, to damp GC noise. The cost must depend on
// the cap, not on the document size.
func TestIntegrationCaptureAllocationDoesNotScaleWithDocument(t *testing.T) {
	const capBytes = 1 << 20
	srv, _ := startSite(t, map[string]string{
		"/small": cjkPage(3500),
		"/large": cjkPage(14000),
		"/warm":  `<html><body>warm</body></html>`,
	})
	p := newIntegrationPoolConfig(t, PoolConfig{Dialer: pageDialer(), MaxBodyBytes: capBytes, IdleTimeout: time.Hour})
	renderOK(t, p, RenderRequest{URL: srv.URL + "/warm", Timeout: 60 * time.Second})

	measure := func(path string) uint64 {
		growths := make([]uint64, 3)
		for i := range growths {
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			res := renderOK(t, p, RenderRequest{URL: srv.URL + path, Timeout: 120 * time.Second})
			runtime.ReadMemStats(&after)
			growths[i] = after.TotalAlloc - before.TotalAlloc
			if !res.Truncated || len(res.HTML) > capBytes || !utf8.ValidString(res.HTML) {
				t.Errorf("%s: Truncated %t, %d bytes, valid UTF-8 %t; want a cut document of at most %d bytes",
					path, res.Truncated, len(res.HTML), utf8.ValidString(res.HTML), capBytes)
			}
		}
		slices.Sort(growths)
		return growths[1]
	}
	small := measure("/small")
	large := measure("/large")
	ratio := float64(large) / float64(small)
	t.Logf("median TotalAlloc growth: 10 MiB document %d bytes (%.2f times the cap), 40 MiB document %d bytes (%.2f times the cap), ratio %.3f",
		small, float64(small)/capBytes, large, float64(large)/capBytes, ratio)
	if ratio < 0.75 || ratio > 1.25 {
		t.Fatalf("40 MiB render grew the heap %.3f times the 10 MiB render, want within 25%% (0.75 to 1.25)", ratio)
	}
}

// TestIntegrationCapturedDocumentIsReleased checks that the page drops the serialized document once the capture has read
// it. After captureHTML returns, Runtime.getProperties on the capture object must fail inside the tab, which is still open.
func TestIntegrationCapturedDocumentIsReleased(t *testing.T) {
	srv, _ := startSite(t, map[string]string{"/": `<html><head><title>Release</title></head><body>released</body></html>`})
	p := newIntegrationPool(t, pageDialer(), time.Hour, t.TempDir())
	renderOK(t, p, RenderRequest{URL: srv.URL + "/", Timeout: 60 * time.Second})

	b := currentBrowser(p)
	var (
		seen       bool
		probeError error
	)
	b.afterCapture = func(tabCtx context.Context, objectID cdpruntime.RemoteObjectID) {
		seen = true
		probeError = chromedp.Do(tabCtx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
			_, err := cdp.Call(ctx, t, cdpruntime.GetProperties, cdpruntime.GetPropertiesParams{ObjectID: objectID, OwnProperties: ptr(true)})
			return cdpErr(err)
		}))
	}
	renderOK(t, p, RenderRequest{URL: srv.URL + "/", Timeout: 60 * time.Second})
	if !seen {
		t.Fatal("the capture seam never ran")
	}
	if probeError == nil {
		t.Fatal("Runtime.getProperties on the captured document succeeded after the capture: the page still holds the document")
	}
}

// TestIntegrationBlockMediaStylesheetOnloadRunsApp checks that BlockMedia satisfies stylesheet requests with an empty
// 200 CSS response instead of failing them. Apps whose bundle loader awaits a CSS chunk preload must still boot, while
// no HTTP request reaches the origin for the stylesheet.
func TestIntegrationBlockMediaStylesheetOnloadRunsApp(t *testing.T) {
	page := `<html><head><title>CSS Preload</title></head><body><div id="app">loading</div><script>` +
		`const link = document.createElement('link');` +
		`link.rel = 'stylesheet';` +
		`link.href = '/chunk.css';` +
		`new Promise((resolve, reject) => { link.onload = resolve; link.onerror = reject; })` +
		`.then(() => { document.getElementById('app').textContent = 'rendered' + ' after css preload'; })` +
		`.catch(() => { document.getElementById('app').textContent = 'css preload' + ' failed'; });` +
		`document.head.appendChild(link);` +
		`</script></body></html>`
	srv, hits := startSite(t, map[string]string{
		"/":          page,
		"/chunk.css": "body { color: navy; }",
	})
	p := newIntegrationPool(t, pageDialer(), time.Hour, t.TempDir())

	res := renderOK(t, p, RenderRequest{URL: srv.URL + "/", BlockMedia: true, Timeout: 60 * time.Second})
	if n := hits.count("/chunk.css"); n != 0 {
		t.Errorf("BlockMedia render reached /chunk.css %d times, want 0", n)
	}
	if !strings.Contains(res.HTML, `<div id="app">rendered after css preload</div>`) {
		t.Fatalf("HTML lacks content rendered after stylesheet onload: %q", res.HTML)
	}
}

// TestIntegrationSettleWaitsForDeferredScript checks that settle waits for an in-flight dynamically inserted script
// whose response takes longer than settleStable, so lazy module hydration completes before HTML capture.
func TestIntegrationSettleWaitsForDeferredScript(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, `<html><head><title>Lazy Script</title></head><body><div id="app"></div>`+
				`<script>const s = document.createElement('script'); s.src = '/late.js'; document.head.appendChild(s);</script>`+
				`</body></html>`)
		case "/late.js":
			time.Sleep(800 * time.Millisecond)
			w.Header().Set("Content-Type", "application/javascript")
			_, _ = io.WriteString(w, `document.getElementById('app').textContent = 'late module ready';`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	p := newIntegrationPool(t, pageDialer(), time.Hour, t.TempDir())

	res := renderOK(t, p, RenderRequest{URL: srv.URL + "/", Timeout: 60 * time.Second})
	if !strings.Contains(res.HTML, "late module ready") {
		t.Fatalf("HTML lacks content written by the 800 ms script: %q", res.HTML)
	}
}

// TestIntegrationSubresourceFetchFailedOnDocumentHostDoesNotFailRender checks that a failed subresource connection
// to the same host as a committed 200 document (for example, an HTTPS or different-port fetch to a closed port)
// does not abort the render with FETCH_FAILED.
func TestIntegrationSubresourceFetchFailedOnDocumentHostDoesNotFailRender(t *testing.T) {
	closed := closedLoopbackPort(t)
	srv, _ := startSite(t, map[string]string{
		"/": `<html><head><title>Same Host Subresource</title></head><body><p>committed document ok</p>` +
			`<script>fetch("https://` + closed + `/api").catch(() => {});</script></body></html>`,
	})
	p := newIntegrationPoolConfig(t, PoolConfig{Dialer: pageDialer(), IdleTimeout: time.Hour})

	res := renderOK(t, p, RenderRequest{URL: srv.URL + "/", Timeout: 60 * time.Second})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("StatusCode = %d, want 200", res.StatusCode)
	}
	if !strings.Contains(res.HTML, "committed document ok") {
		t.Fatalf("HTML lacks committed body: %q", res.HTML)
	}
}

// TestIntegrationSettleFollowsLateNavigation checks a bot check that solves itself and then navigates to the real page:
// the interstitial waits 1 s for its check request, then navigates, and the real page sends its head at once and its
// body 4.5 s later, past the first settle cap. The render must return the real page, never the interstitial or a
// document without a body.
func TestIntegrationSettleFollowsLateNavigation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/":
			_, _ = io.WriteString(w, `<html><head><title>Checking</title></head><body><p>One moment.</p>`+
				`<script>fetch("/solve").then(() => { location.href = "/real"; });</script></body></html>`)
		case "/solve":
			time.Sleep(time.Second)
			_, _ = io.WriteString(w, "ok")
		case "/real":
			// The head arrives first and the body much later, so a capture during the wait has no body.
			_, _ = io.WriteString(w, `<html><head><title>Real</title></head>`)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			time.Sleep(4500 * time.Millisecond)
			_, _ = io.WriteString(w, `<body><p>the real question page</p></body></html>`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	p := newIntegrationPool(t, pageDialer(), time.Hour, t.TempDir())

	res := renderOK(t, p, RenderRequest{URL: srv.URL + "/", Timeout: 60 * time.Second})
	if !strings.Contains(res.HTML, "the real question page") {
		t.Fatalf("HTML lacks the page that the late navigation loaded: %q", res.HTML)
	}
}

// TestIntegrationRenderWithoutBodyIsNotSuccess checks the case that returned an empty success before: an interstitial
// navigates to the real page, whose head arrives and whose body never does. Once the settle time is spent the render is
// UPSTREAM_TIMEOUT, not a successful render of a document without a body.
func TestIntegrationRenderWithoutBodyIsNotSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/":
			_, _ = io.WriteString(w, `<html><head><title>Checking</title></head><body><p>One moment.</p>`+
				`<script>fetch("/solve").then(() => { location.href = "/stuck"; });</script></body></html>`)
		case "/solve":
			time.Sleep(time.Second)
			_, _ = io.WriteString(w, "ok")
		case "/stuck":
			_, _ = io.WriteString(w, `<html><head><title>Stuck</title>`)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	p := newIntegrationPool(t, pageDialer(), time.Hour, t.TempDir())

	res, err := p.Render(context.Background(), RenderRequest{URL: srv.URL + "/", Timeout: 40 * time.Second})
	if code, _ := rcerr.CodeOf(err); code != rcerr.CodeUpstreamTimeout {
		html := ""
		if res != nil {
			html = res.HTML
		}
		t.Fatalf("Render() error = %v, HTML %q; want UPSTREAM_TIMEOUT", err, html)
	}
}

// TestIntegrationResponseHeadersFollowCommittedDocument checks #8: RenderResult.Headers exposes the HTTP response
// headers of the last committed main-frame document, including case-insensitive lookup and multi-value headers, without
// leaking headers from earlier pre-navigation documents.
func TestIntegrationResponseHeadersFollowCommittedDocument(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/":
			w.Header().Set("X-Initial-Only", "stale")
			_, _ = io.WriteString(w, `<html><head><title>First</title></head><body><script>location.href = "/blocked";</script></body></html>`)
		case "/blocked":
			w.Header().Set("X-DataDome", "protected")
			w.Header().Set("Retry-After", "45")
			w.Header().Add("X-Multi", "alpha")
			w.Header().Add("X-Multi", "beta")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `<html><head><title>Rate Limited</title></head><body><p>slow down</p></body></html>`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	p := newIntegrationPool(t, pageDialer(), time.Hour, t.TempDir())

	res := renderOK(t, p, RenderRequest{URL: srv.URL + "/", Timeout: 60 * time.Second})
	if res.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("StatusCode = %d, want 429", res.StatusCode)
	}
	if got := res.Headers.Get("X-DataDome"); got != "protected" {
		t.Errorf("Headers.Get(X-DataDome) = %q, want protected", got)
	}
	if got := res.Headers.Get("Retry-After"); got != "45" {
		t.Errorf("Headers.Get(Retry-After) = %q, want 45", got)
	}
	if got := res.Headers.Get("X-Initial-Only"); got != "" {
		t.Errorf("Headers.Get(X-Initial-Only) = %q, want empty (stale pre-navigation header)", got)
	}
	multi := res.Headers.Values("X-Multi")
	// HTTP/1.1 proxies/browsers may either keep multi-value headers separate or comma-join them; accept both forms.
	joined := strings.Join(multi, ",")
	if !strings.Contains(joined, "alpha") || !strings.Contains(joined, "beta") {
		t.Errorf("Headers.Values(X-Multi) = %q, want alpha and beta", multi)
	}
}

// TestIntegrationXMLAndSVGDocumentsRender checks #15: valid non-HTML SVG and XML documents (where document.body is
// null once parsed) settle and render instead of failing with UPSTREAM_TIMEOUT.
func TestIntegrationXMLAndSVGDocumentsRender(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		switch r.URL.Path {
		case "/icon.svg":
			w.Header().Set("Content-Type", "image/svg+xml")
			_, _ = io.WriteString(w, `<svg xmlns="http://www.w3.org/2000/svg" width="100" height="40"><text x="5" y="20">Hello SVG</text></svg>`)
		case "/feed.xml":
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel><title>Example Feed</title><description><![CDATA[<b>Feed body</b>]]></description></channel></rss>`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	p := newIntegrationPool(t, pageDialer(), time.Hour, t.TempDir())

	svgRes := renderOK(t, p, RenderRequest{URL: srv.URL + "/icon.svg", Timeout: 60 * time.Second})
	if !strings.Contains(svgRes.HTML, "Hello SVG") || !strings.Contains(svgRes.HTML, "<svg") {
		t.Errorf("SVG HTML = %q, want serialized SVG with Hello SVG", svgRes.HTML)
	}

	xmlRes := renderOK(t, p, RenderRequest{URL: srv.URL + "/feed.xml", Timeout: 60 * time.Second})
	if !strings.Contains(xmlRes.HTML, "Example Feed") || !strings.Contains(xmlRes.HTML, "<rss") {
		t.Errorf("XML HTML = %q, want serialized RSS with Example Feed", xmlRes.HTML)
	}
}

// TestIntegrationSettleExtendsCapForInFlightMainDocNavigation checks #14: an interstitial that keeps a solve check
// running until just before the first settle cap (4.5 s) and then starts navigating to a destination whose response
// headers arrive past the 5 s cap must extend the cap and return the destination page, not the interstitial.
func TestIntegrationSettleExtendsCapForInFlightMainDocNavigation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/":
			_, _ = io.WriteString(w, `<html><head><title>Interstitial</title></head><body><p>Checking browser.</p>`+
				`<script>fetch("/slow-solve").then(() => { location.href = "/slow-headers"; });</script></body></html>`)
		case "/slow-solve":
			time.Sleep(4500 * time.Millisecond)
			_, _ = io.WriteString(w, "ok")
		case "/slow-headers":
			// Delay before sending response headers so the 5 s first settle cap fires while the request is in flight
			// and before the new document commits.
			time.Sleep(1500 * time.Millisecond)
			_, _ = io.WriteString(w, `<html><head><title>Destination</title></head><body><p>arrived past first cap</p></body></html>`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	p := newIntegrationPool(t, pageDialer(), time.Hour, t.TempDir())

	res := renderOK(t, p, RenderRequest{URL: srv.URL + "/", Timeout: 60 * time.Second})
	if !strings.HasSuffix(res.FinalURL, "/slow-headers") {
		t.Errorf("FinalURL = %q, want suffix /slow-headers", res.FinalURL)
	}
	if !strings.Contains(res.HTML, "arrived past first cap") {
		t.Fatalf("HTML lacks destination page after cap extension: %q", res.HTML)
	}
}
