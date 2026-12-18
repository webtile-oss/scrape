package pipeline

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/webtile-oss/scrape/internal/fetcher"
)

// spaShellPage is an empty client-rendered shell: an empty root with an external script and no visible text.
const spaShellPage = `<!doctype html>
<html>
<head><title>App</title></head>
<body><div id="root"></div><script src="/app.js"></script></body>
</html>`

// challengePage is a Cloudflare interstitial: the title is exactly "Just a moment...".
const challengePage = `<!doctype html>
<html>
<head><title>Just a moment...</title></head>
<body>Checking your browser before accessing the site.</body>
</html>`

// publicAddr is a public IPv4 address that the SSRF guard accepts. The routing dialer sends the connection to the
// test server instead.
var publicAddr = netip.MustParseAddr("93.184.216.34")

// loopbackAddr is refused by the SSRF guard, so a fetch to private.test must fail with SSRF_BLOCKED.
var loopbackAddr = netip.MustParseAddr("127.0.0.1")

// fakeRenderer is a Renderer with controllable latency, availability, and output. It counts calls and tracks the
// maximum number of concurrent renders.
type fakeRenderer struct {
	available error
	// startErr is returned by Start. Nil means the browser starts.
	startErr error
	running  bool
	latency  time.Duration
	// render produces the render output. Nil returns articlePage with status 200.
	render func(ctx context.Context, req RenderRequest) (*RenderResult, error)

	calls     atomic.Int64
	active    atomic.Int64
	maxActive atomic.Int64

	mu   sync.Mutex
	seen []RenderRequest
}

// Render records the call and returns the configured output after the configured latency.
func (f *fakeRenderer) Render(ctx context.Context, req RenderRequest) (*RenderResult, error) {
	f.calls.Add(1)
	n := f.active.Add(1)
	defer f.active.Add(-1)
	for {
		m := f.maxActive.Load()
		if n <= m || f.maxActive.CompareAndSwap(m, n) {
			break
		}
	}
	f.mu.Lock()
	f.seen = append(f.seen, req)
	f.mu.Unlock()

	if f.latency > 0 {
		select {
		case <-time.After(f.latency):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if f.render != nil {
		return f.render(ctx, req)
	}
	return &RenderResult{
		FinalURL:    req.URL,
		StatusCode:  http.StatusOK,
		ContentType: "text/html; charset=utf-8",
		HTML:        articlePage,
		Title:       "Example Title",
	}, nil
}

// Available returns the configured availability error.
func (f *fakeRenderer) Available() error {
	return f.available
}

// Start returns the configured start error. It does not load a page, so it does not count as a render.
func (f *fakeRenderer) Start(context.Context) error {
	return f.startErr
}

// Running returns the configured running state.
func (f *fakeRenderer) Running() bool {
	return f.running
}

// lastRequest returns the most recent render request. It fails the test when no render happened.
func (f *fakeRenderer) lastRequest(t *testing.T) RenderRequest {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.seen) == 0 {
		t.Fatal("renderer was not called")
	}
	return f.seen[len(f.seen)-1]
}

// site is a test server with fixed pages and one gated route for holding requests in flight.
type site struct {
	srv *httptest.Server
	// gateHits counts requests that reached the /gate route.
	gateHits atomic.Int64
	// entered receives one value for each request that reached /gate.
	entered chan struct{}
	// release holds every /gate request until it is closed or the client disconnects.
	release chan struct{}
	// spaActive and spaMax track the concurrent requests to /spa, which the handler holds briefly.
	spaActive atomic.Int64
	spaMax    atomic.Int64
}

// newSite starts a site server and registers its shutdown with t.
func newSite(t *testing.T) *site {
	t.Helper()
	s := &site{
		entered: make(chan struct{}, 1024),
		release: make(chan struct{}),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/page", func(w http.ResponseWriter, _ *http.Request) {
		writeHTML(w, http.StatusOK, articlePage)
	})
	mux.HandleFunc("/text", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("plain body"))
	})
	mux.HandleFunc("/missing", func(w http.ResponseWriter, _ *http.Request) {
		writeHTML(w, http.StatusNotFound, articlePage)
	})
	mux.HandleFunc("/challenge", func(w http.ResponseWriter, _ *http.Request) {
		writeHTML(w, http.StatusOK, challengePage)
	})
	mux.HandleFunc("/challenge-403", func(w http.ResponseWriter, _ *http.Request) {
		writeHTML(w, http.StatusForbidden, challengePage)
	})
	mux.HandleFunc("/spa", func(w http.ResponseWriter, _ *http.Request) {
		n := s.spaActive.Add(1)
		defer s.spaActive.Add(-1)
		for {
			m := s.spaMax.Load()
			if n <= m || s.spaMax.CompareAndSwap(m, n) {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
		writeHTML(w, http.StatusOK, spaShellPage)
	})
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
			writeHTML(w, http.StatusOK, articlePage)
		}
	})
	mux.HandleFunc("/gate", func(w http.ResponseWriter, r *http.Request) {
		s.gateHits.Add(1)
		s.entered <- struct{}{}
		select {
		case <-s.release:
			writeHTML(w, http.StatusOK, articlePage)
		case <-r.Context().Done():
		}
	})
	s.srv = httptest.NewServer(mux)
	t.Cleanup(s.srv.Close)
	t.Cleanup(s.unblock)
	return s
}

// unblock releases every held /gate request. It is safe to call more than once.
func (s *site) unblock() {
	select {
	case <-s.release:
	default:
		close(s.release)
	}
}

// writeHTML writes body as text/html with status.
func writeHTML(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

// routeResolver maps test hostnames to fixed addresses.
type routeResolver struct {
	hosts map[string]netip.Addr
}

// LookupNetIP returns the configured address for host, or a not-found error.
func (r routeResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	if a, ok := r.hosts[host]; ok {
		return []netip.Addr{a}, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

// redirectDialer dials one fixed address whatever address the pinned dialer validated.
type redirectDialer struct {
	addr string
}

// DialContext connects to the fixed address.
func (d redirectDialer) DialContext(ctx context.Context, network, _ string) (net.Conn, error) {
	var nd net.Dialer
	return nd.DialContext(ctx, network, d.addr)
}

// newRoutingPipeline returns a Pipeline whose fetcher reaches srv for the test hostnames. ok.test, intranet and
// www.reddit.com resolve to a public address, so requests to them succeed through the SSRF guard. private.test resolves to loopback and fails
// with SSRF_BLOCKED. The opts Fetcher field is replaced.
func newRoutingPipeline(t *testing.T, srv *httptest.Server, opts Options) *Pipeline {
	t.Helper()
	f, err := fetcher.New(fetcher.Options{
		Resolver: routeResolver{hosts: map[string]netip.Addr{
			"ok.test":        publicAddr,
			"private.test":   loopbackAddr,
			"intranet":       publicAddr,
			"www.reddit.com": publicAddr,
		}},
		BaseDialer: redirectDialer{addr: srv.Listener.Addr().String()},
	})
	if err != nil {
		t.Fatalf("fetcher.New: %v", err)
	}
	t.Cleanup(f.Close)
	opts.Fetcher = f
	return NewWithOptions(opts)
}

// articleRender returns the article as a successful browser render.
func articleRender(_ context.Context, req RenderRequest) (*RenderResult, error) {
	return &RenderResult{
		FinalURL:    req.URL,
		StatusCode:  http.StatusOK,
		ContentType: "text/html; charset=utf-8",
		HTML:        articlePage,
		Title:       "Example Title",
	}, nil
}

// gatedRender returns a render function that reports each entry on entered, holds it until gate is closed or the
// render is cancelled, and then returns what next returns. entered must have room for every render.
func gatedRender(entered chan<- struct{}, gate <-chan struct{}, next func(context.Context, RenderRequest) (*RenderResult, error)) func(context.Context, RenderRequest) (*RenderResult, error) {
	return func(ctx context.Context, req RenderRequest) (*RenderResult, error) {
		entered <- struct{}{}
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return next(ctx, req)
	}
}

// awaitSignal waits until n values arrive on ch, and fails the test after 10 seconds. what names the awaited events.
func awaitSignal(t *testing.T, ch <-chan struct{}, n int, what string) {
	t.Helper()
	for i := range n {
		select {
		case <-ch:
		case <-time.After(10 * time.Second):
			t.Fatalf("%d of %d %s arrived before the timeout", i, n, what)
		}
	}
}
