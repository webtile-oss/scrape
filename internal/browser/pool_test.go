package browser

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/webtile-oss/scrape/internal/rcerr"
)

// unusedDialer is the dialer of pools whose tests never reach the proxy.
type unusedDialer struct{}

// DialContext always fails; the lifecycle tests never dial.
func (unusedDialer) DialContext(context.Context, string, string) (net.Conn, error) {
	return nil, errors.New("unused dialer")
}

// fakeBrowser stands in for a Chromium session behind the launch seam.
type fakeBrowser struct {
	// hold makes Render block until its context ends or the browser exits.
	hold    bool
	entered chan struct{}

	done     chan struct{}
	exitOnce sync.Once
	stopped  chan struct{}
	stops    atomic.Int32
}

// newFakeBrowser returns a running fake browser.
func newFakeBrowser(hold bool) *fakeBrowser {
	return &fakeBrowser{
		hold:    hold,
		entered: make(chan struct{}, 16),
		done:    make(chan struct{}),
		stopped: make(chan struct{}),
	}
}

// Done is closed when the fake browser exits.
func (f *fakeBrowser) Done() <-chan struct{} {
	return f.done
}

// Render returns a result at once, or blocks while hold is set.
func (f *fakeBrowser) Render(ctx context.Context, req RenderRequest) (*RenderResult, error) {
	f.entered <- struct{}{}
	if !f.hold {
		return &RenderResult{FinalURL: req.URL, HTML: "ok"}, nil
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-f.stopped:
		return nil, errors.New("fake browser stopped")
	case <-f.done:
		return nil, errors.New("fake browser exited")
	}
}

// Stop counts the call and ends the fake browser.
func (f *fakeBrowser) Stop() error {
	f.stops.Add(1)
	select {
	case <-f.stopped:
	default:
		close(f.stopped)
	}
	f.exit()
	return nil
}

// exit simulates the browser process exiting. It is safe to call more than once.
func (f *fakeBrowser) exit() {
	f.exitOnce.Do(func() { close(f.done) })
}

// fakeLauncher replaces Pool.launch. It counts launches and can gate or fail them.
type fakeLauncher struct {
	launches atomic.Int32
	// gate, when non-nil, holds each launch until it is closed.
	gate chan struct{}
	// entered receives one value per launch that starts.
	entered chan struct{}
	// hold is applied to every browser this launcher starts.
	hold atomic.Bool
	// err, when set, fails every launch.
	err error

	mu       sync.Mutex
	browsers []*fakeBrowser
}

// launch is the Pool.launch seam.
func (l *fakeLauncher) launch(ctx context.Context) (browserSession, error) {
	l.launches.Add(1)
	if l.entered != nil {
		l.entered <- struct{}{}
	}
	if l.gate != nil {
		select {
		case <-l.gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if l.err != nil {
		return nil, l.err
	}
	b := newFakeBrowser(l.hold.Load())
	l.mu.Lock()
	l.browsers = append(l.browsers, b)
	l.mu.Unlock()
	return b, nil
}

// last returns the most recently started browser, waiting for the first launch when none has started yet.
func (l *fakeLauncher) last(t *testing.T) *fakeBrowser {
	t.Helper()
	eventually(t, "browser launch", func() bool {
		l.mu.Lock()
		defer l.mu.Unlock()
		return len(l.browsers) > 0
	})
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.browsers[len(l.browsers)-1]
}

// newFakePool returns a pool with the fake launcher and a long idle timeout, closed when the test ends.
func newFakePool(t *testing.T, l *fakeLauncher, idle time.Duration) *Pool {
	t.Helper()
	p, err := NewPool(PoolConfig{
		Dialer:      unusedDialer{},
		IdleTimeout: idle,
		ProfileRoot: t.TempDir(),
		Env:         testPoolEnv(),
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("NewPool() error = %v", err)
	}
	p.launch = l.launch
	t.Cleanup(func() { _ = p.Close() })
	return p
}

// testPoolEnv returns the host environment of the pools that the tests build. It is DefaultEnv with XDG_RUNTIME_DIR read as
// empty, so a pool built by a test never uses the real runtime directory of the user. A test that needs a runtime directory
// sets PoolConfig.RuntimeDir itself.
func testPoolEnv() Env {
	env := DefaultEnv()
	host := env.Getenv
	env.Getenv = func(name string) string {
		if name == "XDG_RUNTIME_DIR" {
			return ""
		}
		return host(name)
	}
	return env
}

// eventually polls cond until it holds or five seconds pass.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// generationOf returns the pool generation under the lifecycle lock.
func generationOf(p *Pool) uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.generation
}

func TestNewPoolRequiresDialer(t *testing.T) {
	if _, err := NewPool(PoolConfig{}); err == nil {
		t.Fatal("NewPool() without a dialer returned nil error")
	}
}

func TestNewPoolDoesNotLaunch(t *testing.T) {
	l := &fakeLauncher{}
	p := newFakePool(t, l, time.Hour)
	if n := l.launches.Load(); n != 0 {
		t.Fatalf("launches after NewPool = %d, want 0", n)
	}
	if p.Running() {
		t.Fatal("Running() = true before any render")
	}
}

func TestPoolSharesOneLaunchAcrossConcurrentRenders(t *testing.T) {
	const renders = 8
	l := &fakeLauncher{gate: make(chan struct{}), entered: make(chan struct{}, renders)}
	p := newFakePool(t, l, time.Hour)

	var wg sync.WaitGroup
	errs := make(chan error, renders)
	for range renders {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := p.Render(context.Background(), RenderRequest{URL: "http://example.test/"})
			errs <- err
		}()
	}
	<-l.entered
	close(l.gate)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("Render() error = %v", err)
		}
	}
	if n := l.launches.Load(); n != 1 {
		t.Fatalf("launches = %d, want 1 for %d concurrent first renders", n, renders)
	}
}

func TestPoolIdleReapAndRelaunch(t *testing.T) {
	l := &fakeLauncher{}
	p := newFakePool(t, l, 20*time.Millisecond)

	if _, err := p.Render(context.Background(), RenderRequest{URL: "http://example.test/"}); err != nil {
		t.Fatalf("first Render() error = %v", err)
	}
	first := l.last(t)
	// Running turns false before the reap calls Stop, so the stop is awaited rather than read at once.
	eventually(t, "idle reap", func() bool { return first.stops.Load() == 1 })
	if p.Running() {
		t.Fatal("Running() = true after idle reap")
	}

	if _, err := p.Render(context.Background(), RenderRequest{URL: "http://example.test/"}); err != nil {
		t.Fatalf("Render() after reap error = %v", err)
	}
	if n := l.launches.Load(); n != 2 {
		t.Fatalf("launches after relaunch = %d, want 2", n)
	}
	if !p.Running() {
		t.Fatal("Running() = false right after a render")
	}
}

func TestPoolCrashBumpsGenerationAndRelaunches(t *testing.T) {
	l := &fakeLauncher{}
	l.hold.Store(true)
	p := newFakePool(t, l, time.Hour)

	errCh := make(chan error, 1)
	go func() {
		_, err := p.Render(context.Background(), RenderRequest{URL: "http://example.test/"})
		errCh <- err
	}()
	crashed := l.last(t)
	<-crashed.entered
	crashed.exit()

	err := <-errCh
	if code, _ := rcerr.CodeOf(err); code != rcerr.CodeFetchFailed || !strings.Contains(err.Error(), "browser crashed") {
		t.Fatalf("Render() after crash error = %v, want FETCH_FAILED browser crashed", err)
	}
	eventually(t, "crashed session dropped", func() bool { return !p.Running() })
	if g := generationOf(p); g != 2 {
		t.Fatalf("generation after crash = %d, want 2", g)
	}

	l.hold.Store(false)
	if _, err := p.Render(context.Background(), RenderRequest{URL: "http://example.test/"}); err != nil {
		t.Fatalf("Render() after crash error = %v", err)
	}
	if n := l.launches.Load(); n != 2 {
		t.Fatalf("launches after crash = %d, want 2", n)
	}
}

func TestPoolCloseIsIdempotentAndStopsBrowser(t *testing.T) {
	l := &fakeLauncher{}
	p := newFakePool(t, l, time.Hour)
	if _, err := p.Render(context.Background(), RenderRequest{URL: "http://example.test/"}); err != nil {
		t.Fatalf("Render() error = %v", err)
	}
	browser := l.last(t)

	if err := p.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("second Close() error = %v", err)
	}
	if n := browser.stops.Load(); n != 1 {
		t.Fatalf("stops = %d, want 1", n)
	}
	if p.Running() {
		t.Fatal("Running() = true after Close")
	}
	_, err := p.Render(context.Background(), RenderRequest{URL: "http://example.test/"})
	if code, _ := rcerr.CodeOf(err); code != rcerr.CodeBrowserUnavailable {
		t.Fatalf("Render() after Close error = %v, want BROWSER_UNAVAILABLE", err)
	}
	if n := l.launches.Load(); n != 1 {
		t.Fatalf("launches after Close = %d, want 1", n)
	}
}

func TestPoolRenderTimeoutIsUpstreamTimeout(t *testing.T) {
	l := &fakeLauncher{}
	l.hold.Store(true)
	p := newFakePool(t, l, time.Hour)

	_, err := p.Render(context.Background(), RenderRequest{URL: "http://example.test/", Timeout: 50 * time.Millisecond})
	if code, _ := rcerr.CodeOf(err); code != rcerr.CodeUpstreamTimeout {
		t.Fatalf("Render() error = %v, want UPSTREAM_TIMEOUT", err)
	}
}

func TestPoolLaunchFailureIsReported(t *testing.T) {
	l := &fakeLauncher{err: rcerr.New(rcerr.CodeBrowserUnavailable, "no binary")}
	p := newFakePool(t, l, time.Hour)

	_, err := p.Render(context.Background(), RenderRequest{URL: "http://example.test/"})
	if code, _ := rcerr.CodeOf(err); code != rcerr.CodeBrowserUnavailable {
		t.Fatalf("Render() error = %v, want BROWSER_UNAVAILABLE", err)
	}
	if p.Running() {
		t.Fatal("Running() = true after a failed launch")
	}
}

// TestPoolLaunchFailureIsBrowserUnavailable checks that a hung or failed launch is BROWSER_UNAVAILABLE with its cause,
// that every waiting render gets the same error, and that the next render retries the launch.
func TestPoolLaunchFailureIsBrowserUnavailable(t *testing.T) {
	t.Parallel()

	errLaunch := errors.New("exec: browser binary vanished")
	tests := []struct {
		name   string
		setup  func(l *fakeLauncher)
		heal   func(l *fakeLauncher)
		cause  error
		waiter int
	}{
		{
			name:  "hung launch times out",
			setup: func(l *fakeLauncher) { l.gate = make(chan struct{}) },
			heal:  func(l *fakeLauncher) { l.gate = nil },
			cause: context.DeadlineExceeded,
		},
		{
			name:  "immediate launch failure",
			setup: func(l *fakeLauncher) { l.err = errLaunch },
			heal:  func(l *fakeLauncher) { l.err = nil },
			cause: errLaunch,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			l := &fakeLauncher{}
			tt.setup(l)
			p := newFakePool(t, l, time.Hour)
			p.launchTimeout = 50 * time.Millisecond

			const renders = 2
			errs := make(chan error, renders)
			for range renders {
				go func() {
					_, err := p.Render(context.Background(), RenderRequest{URL: "http://example.test/"})
					errs <- err
				}()
			}
			for range renders {
				err := <-errs
				if code, _ := rcerr.CodeOf(err); code != rcerr.CodeBrowserUnavailable {
					t.Fatalf("Render() error = %v, want BROWSER_UNAVAILABLE", err)
				}
				if !errors.Is(err, tt.cause) {
					t.Fatalf("Render() error = %v, want cause %v", err, tt.cause)
				}
			}
			if p.Running() {
				t.Fatal("Running() = true after a failed launch")
			}

			tt.heal(l)
			if _, err := p.Render(context.Background(), RenderRequest{URL: "http://example.test/"}); err != nil {
				t.Fatalf("Render() after the launch recovered error = %v", err)
			}
			if !p.Running() {
				t.Fatal("Running() = false after the retried launch")
			}
		})
	}
}

// TestPoolIdleExpiryDuringRenderKeepsBrowser fires the idle callback while a render holds the browser. The callback
// carries the current idle sequence, so only the active-render check can keep the browser up.
func TestPoolIdleExpiryDuringRenderKeepsBrowser(t *testing.T) {
	l := &fakeLauncher{}
	l.hold.Store(true)
	p := newFakePool(t, l, time.Hour)

	ctx, cancel := context.WithCancel(context.Background())
	renderErr := make(chan error, 1)
	go func() {
		_, err := p.Render(ctx, RenderRequest{URL: "http://example.test/"})
		renderErr <- err
	}()
	browser := l.last(t)
	<-browser.entered

	p.mu.Lock()
	seq := p.idleSeq
	p.mu.Unlock()
	p.idleExpired(seq)

	if n := browser.stops.Load(); n != 0 {
		t.Fatalf("stops = %d while a render holds the browser, want 0", n)
	}
	if !p.Running() {
		t.Fatal("Running() = false while a render holds the browser")
	}

	cancel()
	select {
	case err := <-renderErr:
		if err == nil {
			t.Fatal("held Render() returned nil after its context was cancelled")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("held Render() did not return after its context was cancelled")
	}
}

// TestPoolLaunchFinishingAfterCloseStopsBrowser lets a launch succeed after Close has begun. The browser must be
// stopped exactly once, the pool must not install it, and the waiting render must fail.
func TestPoolLaunchFinishingAfterCloseStopsBrowser(t *testing.T) {
	p := newFakePool(t, &fakeLauncher{}, time.Hour)
	browser := newFakeBrowser(false)
	// Releases the browser when the test ends, so a broken pool cannot leave Close waiting forever.
	t.Cleanup(browser.exit)
	launching := make(chan struct{}, 1)
	gate := make(chan struct{})
	p.launch = func(context.Context) (browserSession, error) {
		launching <- struct{}{}
		<-gate
		return browser, nil
	}

	renderErr := make(chan error, 1)
	go func() {
		_, err := p.Render(context.Background(), RenderRequest{URL: "http://example.test/"})
		renderErr <- err
	}()
	<-launching

	closeErr := make(chan error, 1)
	go func() { closeErr <- p.Close() }()
	eventually(t, "pool to close during the launch", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.closed
	})
	close(gate)

	select {
	case err := <-closeErr:
		if err != nil {
			t.Fatalf("Close() error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close() did not return after the launch finished")
	}
	if n := browser.stops.Load(); n != 1 {
		t.Fatalf("stops = %d for the browser launched during Close, want 1", n)
	}
	if p.Running() {
		t.Fatal("Running() = true after Close")
	}
	select {
	case err := <-renderErr:
		if code, _ := rcerr.CodeOf(err); code != rcerr.CodeBrowserUnavailable {
			t.Fatalf("Render() error = %v, want BROWSER_UNAVAILABLE", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Render() did not return after Close")
	}
}

// stubChromeBrowser is a chromeBrowser without Chromium. Render answers at once, and Stop counts its calls before it
// releases the real proxy and profile directory, as chromeBrowser does.
type stubChromeBrowser struct {
	*chromeBrowser
	stops atomic.Int32
}

// Render answers at once, so the pool can serve renders without a browser process.
func (b *stubChromeBrowser) Render(_ context.Context, req RenderRequest) (*RenderResult, error) {
	return &RenderResult{FinalURL: req.URL, HTML: "ok"}, nil
}

// Stop counts the call and stops the chromeBrowser.
func (b *stubChromeBrowser) Stop() error {
	b.stops.Add(1)
	return b.chromeBrowser.Stop()
}

// TestPoolStopsCrashedBrowserAndReleasesResources crashes a browser that owns a real proxy and profile directory. The
// supervisor must stop it exactly once, which closes the proxy and removes the profile directory.
func TestPoolStopsCrashedBrowserAndReleasesResources(t *testing.T) {
	p := newFakePool(t, &fakeLauncher{}, time.Hour)
	proxy, err := StartProxy(ProxyConfig{Dialer: unusedDialer{}})
	if err != nil {
		t.Fatalf("StartProxy() error = %v", err)
	}
	t.Cleanup(func() { _ = proxy.Close() })
	profileDir, err := os.MkdirTemp(p.cfg.ProfileRoot, profilePrefix)
	if err != nil {
		t.Fatalf("create profile directory: %v", err)
	}
	noop := func() {}
	browser := &stubChromeBrowser{chromeBrowser: &chromeBrowser{
		logger:     p.logger,
		sessCancel: noop,
		allocStop:  noop,
		rootCancel: noop,
		exited:     make(chan struct{}),
		proxy:      proxy,
		profileDir: profileDir,
		remove:     p.removeProfile,
	}}
	p.launch = func(context.Context) (browserSession, error) { return browser, nil }

	if _, err := p.Render(context.Background(), RenderRequest{URL: "http://example.test/"}); err != nil {
		t.Fatalf("Render() error = %v", err)
	}
	proxyAddr := proxy.Addr()

	close(browser.exited)
	eventually(t, "crashed session dropped", func() bool { return !p.Running() })
	// Running turns false inside the crash handling, before Stop runs, so wait for the transition to end.
	eventually(t, "crash cleanup to finish", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.busy == nil
	})
	if n := browser.stops.Load(); n != 1 {
		t.Fatalf("stops = %d for the crashed browser, want 1", n)
	}
	if _, err := os.Stat(profileDir); !os.IsNotExist(err) {
		t.Fatalf("profile directory %q survives the crash: stat error %v", profileDir, err)
	}
	if conn, err := net.DialTimeout("tcp", proxyAddr, time.Second); err == nil {
		_ = conn.Close()
		t.Fatalf("proxy %s accepts connections after the crash", proxyAddr)
	}
}

// TestPoolRenderRefusesNonWebSchemesBeforeLaunch checks that every scheme except http and https is refused with
// INVALID_URL before a browser is launched. http and https, in any letter case, still launch the browser.
func TestPoolRenderRefusesNonWebSchemesBeforeLaunch(t *testing.T) {
	t.Parallel()

	refused := []string{
		"file:///etc/hostname",
		"chrome://version",
		"data:text/html,x",
		"view-source:http://a/",
		"javascript:alert(1)",
		"about:blank",
		"ftp://a/",
		"",
		"://bad",
	}
	var l fakeLauncher
	p := newFakePool(t, &l, time.Hour)
	for _, raw := range refused {
		_, err := p.Render(context.Background(), RenderRequest{URL: raw})
		if code, _ := rcerr.CodeOf(err); code != rcerr.CodeInvalidURL {
			t.Fatalf("Render(%q) error = %v, want INVALID_URL", raw, err)
		}
	}
	if n := l.launches.Load(); n != 0 {
		t.Fatalf("launches for refused schemes = %d, want 0", n)
	}

	for _, raw := range []string{"http://example.test/", "HTTPS://example.test/"} {
		if _, err := p.Render(context.Background(), RenderRequest{URL: raw}); err != nil {
			t.Fatalf("Render(%q) error = %v, want success", raw, err)
		}
	}
	if n := l.launches.Load(); n != 1 {
		t.Fatalf("launches for web schemes = %d, want 1", n)
	}
}

// TestPoolNeverRemovesForeignProfileDirectory checks that the pool's idle reap and Close leave a profile directory that
// it did not create. Another webtile-scrape process may share the temp directory.
func TestPoolNeverRemovesForeignProfileDirectory(t *testing.T) {
	t.Parallel()

	l := &fakeLauncher{}
	p := newFakePool(t, l, 20*time.Millisecond)
	foreign := filepath.Join(p.cfg.ProfileRoot, profilePrefix+"foreign")
	if err := os.Mkdir(foreign, 0o700); err != nil {
		t.Fatalf("create foreign profile directory: %v", err)
	}

	if _, err := p.Render(context.Background(), RenderRequest{URL: "http://example.test/"}); err != nil {
		t.Fatalf("Render() error = %v", err)
	}
	first := l.last(t)
	eventually(t, "idle reap", func() bool { return first.stops.Load() == 1 })
	if _, err := p.Render(context.Background(), RenderRequest{URL: "http://example.test/"}); err != nil {
		t.Fatalf("Render() after reap error = %v", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if _, err := os.Stat(foreign); err != nil {
		t.Fatalf("foreign profile directory was removed: %v", err)
	}
}

// TestNewPoolRuntimeDir checks the default runtime directory: the value of XDG_RUNTIME_DIR read through Env.Getenv, unless
// PoolConfig.RuntimeDir is set, and none when the Env has no Getenv.
func TestNewPoolRuntimeDir(t *testing.T) {
	t.Parallel()

	runtimeEnv := func(name string) string {
		if name == "XDG_RUNTIME_DIR" {
			return "/run/user/7"
		}
		return ""
	}
	tests := []struct {
		name string
		cfg  PoolConfig
		want string
	}{
		{name: "default is XDG_RUNTIME_DIR", cfg: PoolConfig{Env: Env{GOOS: "linux", Getenv: runtimeEnv}}, want: "/run/user/7"},
		{name: "explicit runtime directory wins", cfg: PoolConfig{RuntimeDir: "/custom", Env: Env{GOOS: "linux", Getenv: runtimeEnv}}, want: "/custom"},
		{name: "nil Getenv has no runtime directory", cfg: PoolConfig{Env: Env{GOOS: "linux"}}, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := tt.cfg
			cfg.Dialer = unusedDialer{}
			cfg.ProfileRoot = t.TempDir()
			p, err := NewPool(cfg)
			if err != nil {
				t.Fatalf("NewPool() error = %v", err)
			}
			if p.cfg.RuntimeDir != tt.want {
				t.Fatalf("RuntimeDir = %q, want %q", p.cfg.RuntimeDir, tt.want)
			}
		})
	}
}

// TestIntegrationPoolConfigIgnoresRuntimeDir checks that a pool built by the real-browser test helper never reads the real
// XDG_RUNTIME_DIR. The variable is set to a scratch directory, and the pool must still have no runtime directory, because a
// browser test that writes there would touch the user's real runtime directory.
func TestIntegrationPoolConfigIgnoresRuntimeDir(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())

	p, err := NewPool(integrationPoolConfig(t, PoolConfig{Dialer: unusedDialer{}}))
	if err != nil {
		t.Fatalf("NewPool() error = %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })
	if p.cfg.RuntimeDir != "" {
		t.Fatalf("RuntimeDir = %q, want none: the test helper read XDG_RUNTIME_DIR", p.cfg.RuntimeDir)
	}
}
