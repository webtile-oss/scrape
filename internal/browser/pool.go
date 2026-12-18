package browser

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/webtile-oss/scrape/internal/netutil"
	"github.com/webtile-oss/scrape/internal/rcerr"
)

const (
	defaultIdleTimeout   = 90 * time.Second
	defaultRenderTimeout = 30 * time.Second
	// defaultLaunchTimeout bounds one browser launch, from the process start to the DevTools connection.
	defaultLaunchTimeout = 30 * time.Second
	// defaultMaxBodyBytes caps the rendered document of one render when PoolConfig.MaxBodyBytes is unset.
	defaultMaxBodyBytes = 15 << 20
)

// PoolConfig configures a Pool.
type PoolConfig struct {
	// BinPath is an explicit browser binary. Empty searches the host, as FindBinary does.
	BinPath string
	// Env supplies the host facts for FindBinary. The zero value means DefaultEnv().
	Env Env
	// Dialer is the SSRF-pinned dialer used by the in-process proxy for every upstream connection. Required.
	Dialer netutil.ContextDialer
	// IdleTimeout shuts the browser down after this long with no active render. Zero or negative means 90 s.
	IdleTimeout time.Duration
	// NoSandbox passes --no-sandbox to the browser. It is off by default and only for unprivileged containers.
	NoSandbox bool
	// ProfileRoot is the directory that receives the temporary profile directory. Empty means os.TempDir().
	ProfileRoot string
	// RuntimeDir is the user's runtime directory. Its webtile/scrape/b subdirectory holds the temporary directory of a browser when
	// TMPDIR is too long for Chromium. Empty means the value of XDG_RUNTIME_DIR, read through Env.
	RuntimeDir string
	// MaxBodyBytes caps the serialized document that a render returns, in UTF-8 bytes. The document stays in the page and
	// is read in chunks until the cap is reached, so a render retains at most the cap plus one chunk. The transient
	// allocation of a render is larger: the CDP transport copies every byte of a chunk several times, about 16 times the
	// cap for CJK text. Zero or negative means 15 MiB.
	MaxBodyBytes int64
	// Logger receives the pool's operational messages. Nil means slog.Default().
	Logger *slog.Logger
	// extraChromiumFlags are appended to the switches of every browser. Tests only: the HTTPS tests trust their
	// self-signed certificate through --ignore-certificate-errors. Production leaves it nil.
	extraChromiumFlags []chromiumFlag
}

// RenderRequest describes one page render.
type RenderRequest struct {
	// URL is the page to load.
	URL string
	// Headers are the caller's extra HTTP headers. The Cookie header is not sent as a request header: it becomes host-only
	// cookies of the requested host in the browser's jar, Secure for https, and the jar then sends them by its own rules.
	// A malformed Cookie pair, and a Cookie for a host without a registrable domain (an IP literal, localhost or a
	// single-label name), are refused with INVALID_REQUEST. Every other header goes only to requests on the site of URL:
	// a host with the same registrable domain (eTLD+1, IDN hosts compared in their ASCII form), and for IP literals and
	// localhost the same host and port. It is never sent over http after an https URL, and never after a main-frame
	// navigation of the render has left the site, including a return to it. Sub-frame and sub-resource requests never
	// taint the render. Render refuses with INVALID_REQUEST a header that Chromium manages or that is hop-by-hop: Host,
	// Content-Length, Transfer-Encoding, Connection, Upgrade, Proxy-Connection, Keep-Alive, TE, Trailer, and every
	// Proxy-* header. It also refuses a name or value that is not valid HTTP, a byte above 0x7F, and a name that repeats
	// another name without case. Error messages name the header and never its value.
	Headers map[string]string
	// Timeout bounds the whole call, including a browser launch. Zero means 30 s.
	Timeout time.Duration
	// WaitFor waits this long after the page settles. Zero waits for no extra time.
	WaitFor time.Duration
	// Mobile emulates a 390x844 touch viewport. It does not change the user agent.
	Mobile bool
	// Screenshot captures a PNG of the page.
	Screenshot bool
	// ScreenshotFullPage captures the whole scrollable page instead of the viewport.
	ScreenshotFullPage bool
	// BlockMedia refuses image, media, font and favicon requests, and satisfies stylesheets with an empty 200 CSS
	// response so CSS preloaders resolve without fetching stylesheets. A screenshot render allows all assets.
	BlockMedia bool
}

// RenderResult is the outcome of one Pool.Render call.
type RenderResult struct {
	// FinalURL is the document location after navigation and redirects.
	FinalURL string
	// StatusCode is the HTTP status of the main document.
	StatusCode int
	// ContentType is the Content-Type of the main document.
	ContentType string
	// Headers holds the HTTP response headers of the committed main document.
	Headers http.Header
	// HTML is the serialized document, with open shadow roots flattened into the light DOM. It holds at most
	// PoolConfig.MaxBodyBytes bytes of UTF-8, and it ends at a rune boundary.
	HTML string
	// Title is document.title.
	Title string
	// Screenshot holds PNG bytes when the request asked for a screenshot. Otherwise it is nil.
	Screenshot []byte
	// Truncated reports that HTML is only the start of the serialized document, cut at PoolConfig.MaxBodyBytes.
	Truncated bool
	// Warnings are non-fatal conditions of the render, such as a full-page screenshot that was clipped.
	Warnings []string
}

// browserSession is one running browser as the pool lifecycle sees it. chromeBrowser is the Chromium
// implementation; tests substitute a fake.
type browserSession interface {
	// Done is closed once the browser process has exited, whether or not the pool asked it to stop.
	Done() <-chan struct{}
	// Render loads one request in a fresh tab.
	Render(ctx context.Context, req RenderRequest) (*RenderResult, error)
	// Stop ends the browser and frees its resources. It waits for the process to exit and may be called once.
	Stop() error
}

// pooledSession is a browserSession owned by a Pool. crashed records a supervisor-detected exit. stopping records
// that the pool took the session to shut it down, so its exit is not a crash.
type pooledSession struct {
	browser    browserSession
	generation uint64
	crashed    atomic.Bool
	stopping   atomic.Bool
}

// hasCrashed reports whether the browser exited without the pool asking it to stop. The supervisor may not have
// recorded the exit yet, so the browser's Done channel counts too.
func (s *pooledSession) hasCrashed() bool {
	if s.crashed.Load() {
		return true
	}
	select {
	case <-s.browser.Done():
		return !s.stopping.Load()
	default:
		return false
	}
}

// transition is a launch or a shutdown in progress. Other lifecycle steps wait until done closes.
type transition struct {
	done chan struct{}
	// err is the launch failure, set before done closes. It is nil for a shutdown.
	err error
}

// Pool runs headless Chromium on demand. It launches the browser on the first Render, shares one launch among
// concurrent first renders, shuts the browser down after IdleTimeout without renders, and relaunches it after a
// crash. Create one with NewPool and release it with Close.
type Pool struct {
	cfg    PoolConfig
	logger *slog.Logger
	// launch starts a browser. Production uses launchChromium; tests replace it. Its ctx ends when the launch
	// exceeds launchTimeout or the pool closes; the browser it returns outlives ctx.
	launch func(ctx context.Context) (browserSession, error)
	// launchTimeout bounds one launch. NewPool sets it to defaultLaunchTimeout; tests shorten it.
	launchTimeout time.Duration

	// root bounds every browser and launch. Close cancels it.
	root       context.Context
	rootCancel context.CancelFunc
	// wg tracks launches, supervisors and idle shutdowns, so Close can wait for them.
	wg sync.WaitGroup

	mu         sync.Mutex
	closed     bool
	sess       *pooledSession
	busy       *transition
	active     int
	generation uint64
	idleTimer  *time.Timer
	idleSeq    uint64
}

// NewPool validates cfg and returns a Pool. It never launches a browser.
func NewPool(cfg PoolConfig) (*Pool, error) {
	if cfg.Dialer == nil {
		return nil, errors.New("new browser pool: dialer is required")
	}
	if isZeroEnv(cfg.Env) {
		cfg.Env = DefaultEnv()
	}
	// A nil Getenv reads no environment, so the pool then has no runtime directory.
	if cfg.RuntimeDir == "" && cfg.Env.Getenv != nil {
		cfg.RuntimeDir = cfg.Env.Getenv("XDG_RUNTIME_DIR")
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = defaultIdleTimeout
	}
	if cfg.ProfileRoot == "" {
		cfg.ProfileRoot = os.TempDir()
	}
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = defaultMaxBodyBytes
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	root, rootCancel := context.WithCancel(context.Background())
	p := &Pool{cfg: cfg, logger: logger, root: root, rootCancel: rootCancel, launchTimeout: defaultLaunchTimeout}
	p.launch = p.launchChromium
	return p, nil
}

// isZeroEnv reports whether env is the zero value, which NewPool replaces with DefaultEnv.
func isZeroEnv(env Env) bool {
	return env.GOOS == "" && env.HomeDir == "" && env.LookPath == nil && env.Stat == nil && env.Getenv == nil
}

// Available reports nil when a browser binary is found, and BROWSER_UNAVAILABLE otherwise. It checks the
// host on every call and caches nothing.
func (p *Pool) Available() error {
	_, err := FindBinary(p.cfg.BinPath, p.cfg.Env)
	return err
}

// Running reports whether a browser is up. It is false while a launch is still in progress.
func (p *Pool) Running() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sess != nil
}

// Start makes sure a browser is running, launching one when none is up, without loading a page. It uses the launch that
// Render would make, so a later render reuses the browser. It returns BROWSER_UNAVAILABLE when the launch fails.
func (p *Pool) Start(ctx context.Context) error {
	if _, err := p.acquire(ctx); err != nil {
		return err
	}
	p.release()
	return nil
}

// Render loads req in a fresh tab of the shared browser, launching the browser when none is up. The whole call
// is bounded by req.Timeout. A URL whose scheme is not http or https is refused with INVALID_URL before any browser
// is launched.
func (p *Pool) Render(ctx context.Context, req RenderRequest) (*RenderResult, error) {
	if err := checkRenderURL(req.URL); err != nil {
		return nil, err
	}
	if err := validateHeaders(req.Headers); err != nil {
		return nil, err
	}
	if err := validateCookieHost(req.URL, req.Headers); err != nil {
		return nil, err
	}
	if req.Timeout <= 0 {
		req.Timeout = defaultRenderTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, req.Timeout)
	defer cancel()

	sess, err := p.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer p.release()

	res, err := sess.browser.Render(ctx, req)
	if err != nil {
		if sess.hasCrashed() {
			return nil, rcerr.Wrap(rcerr.CodeFetchFailed, "browser crashed", err)
		}
		if ctx.Err() != nil {
			return nil, contextRenderErr(ctx)
		}
		return nil, err
	}
	return res, nil
}

// checkRenderURL refuses a URL that does not parse or whose scheme is not http or https. The error does not echo the
// URL, because it may carry userinfo.
func checkRenderURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return rcerr.New(rcerr.CodeInvalidURL, "URL does not parse")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return rcerr.New(rcerr.CodeInvalidURL, "scheme must be http or https")
	}
	return nil
}

// Close stops the browser, cancels any launch, and waits for every pool goroutine to finish. Close is idempotent.
func (p *Pool) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		p.wg.Wait()
		return nil
	}
	p.closed = true
	p.stopIdleLocked()
	sess := p.sess
	p.sess = nil
	p.rootCancel()
	if sess != nil {
		sess.stopping.Store(true)
	}
	p.mu.Unlock()

	var err error
	if sess != nil {
		err = sess.browser.Stop()
	}
	p.wg.Wait()
	return err
}

// acquire returns the running browser with one more active render, launching it when none is up. Concurrent
// callers wait for the same launch. A waiter whose ctx ends gives up without the browser.
func (p *Pool) acquire(ctx context.Context) (*pooledSession, error) {
	for {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return nil, rcerr.New(rcerr.CodeBrowserUnavailable, "browser pool is closed")
		}
		if p.sess != nil {
			sess := p.sess
			p.active++
			p.stopIdleLocked()
			p.mu.Unlock()
			return sess, nil
		}
		t := p.busy
		if t == nil {
			t = p.beginLocked()
			p.wg.Add(1)
			go p.runLaunch(t)
		}
		p.mu.Unlock()

		select {
		case <-t.done:
		case <-ctx.Done():
			return nil, contextRenderErr(ctx)
		}
		if t.err != nil {
			return nil, t.err
		}
	}
}

// release ends one render. When the last render ends, the idle timer starts.
func (p *Pool) release() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.active--
	if p.active == 0 {
		p.armIdleLocked()
	}
}

// runLaunch starts a browser for t and installs it as p.sess. It always closes t.done.
func (p *Pool) runLaunch(t *transition) {
	defer p.wg.Done()
	sess, err := p.startBrowser(p.root)

	p.mu.Lock()
	var stale browserSession
	switch {
	case err != nil:
		t.err = err
	case p.closed:
		t.err = rcerr.New(rcerr.CodeBrowserUnavailable, "browser pool is closed")
		stale = sess
	default:
		p.generation++
		ps := &pooledSession{browser: sess, generation: p.generation}
		p.sess = ps
		p.wg.Add(1)
		go p.supervise(ps)
		if p.active == 0 {
			p.armIdleLocked()
		}
	}
	p.endLocked(t)
	p.mu.Unlock()

	if stale != nil {
		if err := stale.Stop(); err != nil {
			p.logger.Warn("stop browser launched during close", "err", err)
		}
	}
}

// startBrowser runs one launch under launchTimeout. A failed or timed-out launch is BROWSER_UNAVAILABLE with the
// cause attached.
func (p *Pool) startBrowser(ctx context.Context) (browserSession, error) {
	ctx, cancel := context.WithTimeout(ctx, p.launchTimeout)
	defer cancel()
	sess, err := p.launch(ctx)
	if err != nil {
		if code, _ := rcerr.CodeOf(err); code == rcerr.CodeBrowserUnavailable {
			return nil, err
		}
		return nil, rcerr.Wrap(rcerr.CodeBrowserUnavailable, "launch browser", err)
	}
	return sess, nil
}

// supervise waits for the browser process to exit. An exit the pool did not request is a crash: the session is
// dropped, the generation advances, and the next render launches a fresh browser.
func (p *Pool) supervise(ps *pooledSession) {
	defer p.wg.Done()
	<-ps.browser.Done()

	p.mu.Lock()
	if p.sess != ps {
		// The pool already took ownership of the session to stop it.
		p.mu.Unlock()
		return
	}
	p.sess = nil
	p.generation++
	p.stopIdleLocked()
	ps.crashed.Store(true)
	t := p.beginLocked()
	p.mu.Unlock()

	p.logger.Warn("browser exited unexpectedly", "generation", ps.generation)
	if err := ps.browser.Stop(); err != nil {
		p.logger.Warn("clean up crashed browser", "generation", ps.generation, "err", err)
	}

	p.mu.Lock()
	p.endLocked(t)
	p.mu.Unlock()
}

// beginLocked starts a transition that the lifecycle waits on. The caller holds p.mu.
func (p *Pool) beginLocked() *transition {
	t := &transition{done: make(chan struct{})}
	p.busy = t
	return t
}

// endLocked finishes t and wakes its waiters. The caller holds p.mu.
func (p *Pool) endLocked(t *transition) {
	p.busy = nil
	close(t.done)
}

// armIdleLocked starts the idle timer. The caller holds p.mu.
func (p *Pool) armIdleLocked() {
	if p.closed || p.sess == nil {
		return
	}
	p.stopIdleLocked()
	p.idleSeq++
	seq := p.idleSeq
	p.idleTimer = time.AfterFunc(p.cfg.IdleTimeout, func() { p.idleExpired(seq) })
}

// stopIdleLocked cancels the idle timer and invalidates a callback that already fired. The caller holds p.mu.
func (p *Pool) stopIdleLocked() {
	if p.idleTimer != nil {
		p.idleTimer.Stop()
		p.idleTimer = nil
	}
	p.idleSeq++
}

// idleExpired shuts the browser down when it is still idle. seq must match the timer that fired.
func (p *Pool) idleExpired(seq uint64) {
	p.mu.Lock()
	if seq != p.idleSeq || p.active != 0 || p.sess == nil || p.closed {
		p.mu.Unlock()
		return
	}
	sess := p.sess
	p.sess = nil
	sess.stopping.Store(true)
	p.idleTimer = nil
	p.wg.Add(1)
	t := p.beginLocked()
	p.mu.Unlock()
	defer p.wg.Done()

	if err := sess.browser.Stop(); err != nil {
		p.logger.Warn("stop idle browser", "err", err)
	}

	p.mu.Lock()
	p.endLocked(t)
	p.mu.Unlock()
}

// contextRenderErr maps a finished caller context to the render error: a deadline is UPSTREAM_TIMEOUT and a
// cancellation returns the context error.
func contextRenderErr(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return rcerr.Wrap(rcerr.CodeUpstreamTimeout, "render deadline exceeded", ctx.Err())
	}
	return fmt.Errorf("render: %w", ctx.Err())
}
