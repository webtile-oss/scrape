package browser

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/webtile-oss/scrape/internal/brand"
	"github.com/webtile-oss/scrape/internal/netutil"
	"github.com/webtile-oss/scrape/internal/rcerr"
	xnetutil "golang.org/x/net/netutil"
)

const (
	proxyUsername      = brand.BinaryName
	proxyRealm         = brand.BinaryName
	proxyPasswordBytes = 32
	// maxCredentials bounds the credentials registered at once. The scheduler admits at most 16 browser tabs, so a
	// full registry is a defect that the render then fails closed on.
	maxCredentials           = 64
	defaultProxyIdleTimeout  = 60 * time.Second
	defaultProxyMaxConns     = 256
	defaultReadHeaderTimeout = 10 * time.Second
	// halfOpenConnSlack is how many accepted connections beyond MaxConns may be open at once. Such connections may be
	// half-open, that is, not yet sending a request.
	halfOpenConnSlack  = 64
	connectEstablished = "HTTP/1.1 200 Connection Established\r\n\r\n"
)

// hopByHopHeaders are removed from forwarded requests and responses, per RFC 9110 section 7.6.1.
var hopByHopHeaders = []string{
	"Connection",
	"Proxy-Connection",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Keep-Alive",
	"Te",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
}

// ProxyConfig configures StartProxy.
type ProxyConfig struct {
	// Dialer is the SSRF-pinned dialer used for every upstream connection. Required.
	Dialer netutil.ContextDialer
	// BlockedHostSuffixes lists host suffixes refused with 403. A host matches when it equals a
	// suffix or ends with "."+suffix, case-insensitively. Nil blocks nothing.
	BlockedHostSuffixes []string
	// IdleTimeout closes a tunnel or connection after this long without traffic. Zero or negative means 60 s.
	IdleTimeout time.Duration
	// MaxConns bounds simultaneous tunnels and forwarded requests. Excess requests get 503. Zero or negative means 256.
	MaxConns int
	// OnBlock, when set, is called before the proxy answers a request it refuses: a host that matches
	// the block list (code is the empty Code, because no rcerr code names an ad-block refusal), an
	// SSRF_BLOCKED dial (code SSRF_BLOCKED), an EGRESS_UNAVAILABLE dial (code EGRESS_UNAVAILABLE), or
	// any other failed upstream connection (code FETCH_FAILED). A failure of a request whose client has
	// already gone is not reported, because the client cancelled it. It runs on the request goroutine
	// and must not block.
	OnBlock func(host string, code rcerr.Code)
	// readHeaderTimeout bounds how long a connection may take to send its request headers. Zero means 10 s.
	readHeaderTimeout time.Duration
	// wrapListener is a test seam: when set, it wraps the listener that serves connections, after the connection cap is
	// applied. Production leaves it nil.
	wrapListener func(net.Listener) net.Listener
}

// DefaultBlockedHostSuffixes returns the ad and analytics host suffixes blocked by default.
func DefaultBlockedHostSuffixes() []string {
	return []string{
		"doubleclick.net",
		"googlesyndication.com",
		"googleadservices.com",
		"google-analytics.com",
		"googletagmanager.com",
		"adservice.google.com",
		"scorecardresearch.com",
		"hotjar.com",
		"taboola.com",
		"outbrain.com",
	}
}

// Proxy is a loopback HTTP proxy that requires Basic credentials and routes CONNECT tunnels and
// absolute-URI HTTP requests through a context dialer. Create one with StartProxy and register credentials
// with NewCredential.
type Proxy struct {
	addr      string
	dialer    netutil.ContextDialer
	blocked   []string
	onBlock   func(host string, code rcerr.Code)
	idle      time.Duration
	slots     chan struct{}
	server    *http.Server
	transport *http.Transport
	cancel    context.CancelFunc
	wg        sync.WaitGroup

	mu     sync.Mutex
	closed bool
	conns  map[net.Conn]struct{}
	// accepted holds the connections counted by connState until they close or are hijacked.
	accepted map[net.Conn]struct{}

	// credMu guards creds and credConns. creds holds the registered credentials as "user:password". credConns holds, per
	// registered credential, the client connections that it authenticated. Revoking the credential closes them.
	credMu    sync.Mutex
	creds     map[string]struct{}
	credConns map[string]map[net.Conn]struct{}
}

// StartProxy listens on 127.0.0.1 with an OS-assigned port. The proxy accepts no request until NewCredential
// registers a credential.
func StartProxy(cfg ProxyConfig) (*Proxy, error) {
	if cfg.Dialer == nil {
		return nil, errors.New("start browser proxy: dialer is required")
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = defaultProxyIdleTimeout
	}
	if cfg.MaxConns <= 0 {
		cfg.MaxConns = defaultProxyMaxConns
	}
	if cfg.readHeaderTimeout <= 0 {
		cfg.readHeaderTimeout = defaultReadHeaderTimeout
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("start browser proxy: listen: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	p := &Proxy{
		addr:      listener.Addr().String(),
		dialer:    cfg.Dialer,
		blocked:   normalizeSuffixes(cfg.BlockedHostSuffixes),
		onBlock:   cfg.OnBlock,
		idle:      cfg.IdleTimeout,
		slots:     make(chan struct{}, cfg.MaxConns),
		cancel:    cancel,
		conns:     make(map[net.Conn]struct{}),
		accepted:  make(map[net.Conn]struct{}),
		creds:     make(map[string]struct{}),
		credConns: make(map[string]map[net.Conn]struct{}),
	}
	p.transport = &http.Transport{
		DialContext: cfg.Dialer.DialContext,
		// Proxy nil: never follow environment proxy settings.
		Proxy:              nil,
		DisableCompression: true,
		IdleConnTimeout:    cfg.IdleTimeout,
		// A response whose headers do not arrive within the idle timeout fails.
		ResponseHeaderTimeout: cfg.IdleTimeout,
	}
	p.server = &http.Server{
		Handler:     p,
		BaseContext: func(net.Listener) context.Context { return ctx },
		ConnContext: func(ctx context.Context, conn net.Conn) context.Context {
			return context.WithValue(ctx, connContextKey{}, conn)
		},
		ConnState:         p.connState,
		ReadHeaderTimeout: cfg.readHeaderTimeout,
		IdleTimeout:       cfg.IdleTimeout,
	}
	// LimitListener caps the accepted connections, including half-open ones, so they cannot exhaust goroutines.
	limited := xnetutil.LimitListener(listener, cfg.MaxConns+halfOpenConnSlack)
	serve := limited
	if cfg.wrapListener != nil {
		serve = cfg.wrapListener(limited)
	}

	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		if err := p.server.Serve(serve); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Warn("browser proxy stopped", "err", err)
		}
	}()
	return p, nil
}

// connContextKey keys the accepted connection of a request in the request context.
type connContextKey struct{}

// connOf returns the accepted connection that carried r, or nil when the context holds none.
func connOf(r *http.Request) net.Conn {
	conn, _ := r.Context().Value(connContextKey{}).(net.Conn)
	return conn
}

// connState counts each accepted connection until it closes or Hijack takes it over, so Close waits for its goroutine.
// A hijacked tunnel's handler stays counted by ServeHTTP until the tunnel ends. A connection accepted after Close has
// started is closed at once and never counted. A closed connection leaves every credential it was recorded under.
func (p *Proxy) connState(conn net.Conn, state http.ConnState) {
	if state == http.StateClosed {
		p.forgetConn(conn)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch state {
	case http.StateNew:
		if p.closed {
			_ = conn.Close()
			return
		}
		p.accepted[conn] = struct{}{}
		p.wg.Add(1)
	case http.StateClosed, http.StateHijacked:
		if _, ok := p.accepted[conn]; ok {
			delete(p.accepted, conn)
			p.wg.Done()
		}
	}
}

// Addr returns the listening address, "127.0.0.1:<port>".
func (p *Proxy) Addr() string {
	return p.addr
}

// NewCredential registers a fresh credential and returns its user name, a random password of 32 crypto/rand bytes
// hex encoded, and a revoke function. The proxy accepts a request whose Basic credentials match any registered
// credential. revoke removes the credential so that later requests with it get 407, and it may be called more than
// once. A registry that already holds maxCredentials credentials hands out a credential that the proxy never
// accepts, so the render that holds it fails closed.
func (p *Proxy) NewCredential() (user, pass string, revoke func()) {
	pass = newProxyPassword()
	key := proxyUsername + ":" + pass

	p.credMu.Lock()
	defer p.credMu.Unlock()
	if len(p.creds) >= maxCredentials {
		return proxyUsername, pass, func() {}
	}
	p.creds[key] = struct{}{}
	return proxyUsername, pass, func() { p.revoke(key) }
}

// revoke removes the credential key and closes every connection recorded under it. Closing a tunnel's client side ends
// the tunnel, which closes its upstream side too. revoke is idempotent.
func (p *Proxy) revoke(key string) {
	p.credMu.Lock()
	delete(p.creds, key)
	conns := p.credConns[key]
	delete(p.credConns, key)
	p.credMu.Unlock()
	for conn := range conns {
		_ = conn.Close()
	}
}

// bindConn records conn under the credential key, so that revoking the credential closes it. When the credential is no
// longer registered, bindConn closes conn at once and reports false: a connection that registers after the revoke must
// not outlive it.
func (p *Proxy) bindConn(key string, conn net.Conn) bool {
	p.credMu.Lock()
	if _, ok := p.creds[key]; !ok {
		p.credMu.Unlock()
		_ = conn.Close()
		return false
	}
	conns := p.credConns[key]
	if conns == nil {
		conns = make(map[net.Conn]struct{})
		p.credConns[key] = conns
	}
	conns[conn] = struct{}{}
	p.credMu.Unlock()
	return true
}

// forgetConn removes conn from every credential it is recorded under. A connection calls it when it ends by itself.
func (p *Proxy) forgetConn(conn net.Conn) {
	p.credMu.Lock()
	defer p.credMu.Unlock()
	for key, conns := range p.credConns {
		delete(conns, conn)
		if len(conns) == 0 {
			delete(p.credConns, key)
		}
	}
}

// Close stops the listener, closes every open tunnel and waits for all proxy goroutines to finish.
// Close is idempotent.
func (p *Proxy) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	open := make([]net.Conn, 0, len(p.conns))
	for c := range p.conns {
		open = append(open, c)
	}
	p.mu.Unlock()

	p.cancel()
	err := p.server.Close()
	for _, c := range open {
		_ = c.Close()
	}
	p.wg.Wait()
	p.transport.CloseIdleConnections()
	return err
}

// ServeHTTP authenticates the request and dispatches CONNECT tunnels and absolute-URI requests.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !p.enter() {
		reply(w, http.StatusServiceUnavailable, "proxy closed")
		return
	}
	defer p.wg.Done()

	key, ok := p.authorized(r)
	if !ok {
		w.Header().Set("Proxy-Authenticate", `Basic realm="`+proxyRealm+`"`)
		reply(w, http.StatusProxyAuthRequired, "proxy authentication required")
		return
	}
	// The connection stays recorded under the credential until it ends, so a revoke closes it even while it is idle between
	// requests. A revoke that won the race against this request closed the connection, and the request ends here.
	if conn := connOf(r); conn != nil && !p.bindConn(key, conn) {
		return
	}
	select {
	case p.slots <- struct{}{}:
		defer func() { <-p.slots }()
	default:
		reply(w, http.StatusServiceUnavailable, "too many proxy connections")
		return
	}

	if r.Method == http.MethodConnect {
		p.connect(w, r)
		return
	}
	p.forward(w, r)
}

// enter registers one in-flight handler with the wait group. It reports false once Close has started.
func (p *Proxy) enter() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false
	}
	p.wg.Add(1)
	return true
}

// authorized returns the registered credential, as "user:password", that r carries in its Basic credentials. ok is false
// when r carries none. Every registered credential is compared, so the time taken does not show which one matched.
func (p *Proxy) authorized(r *http.Request) (key string, ok bool) {
	scheme, token, found := strings.Cut(r.Header.Get("Proxy-Authorization"), " ")
	if !found || !strings.EqualFold(scheme, "Basic") {
		return "", false
	}
	decoded, err := base64.StdEncoding.DecodeString(token)
	if err != nil {
		return "", false
	}
	p.credMu.Lock()
	defer p.credMu.Unlock()
	matched := 0
	for registered := range p.creds {
		matched |= subtle.ConstantTimeCompare(decoded, []byte(registered))
	}
	if matched != 1 {
		return "", false
	}
	return string(decoded), true
}

// connect tunnels a CONNECT request to host:port through the dialer after the block-list check.
func (p *Proxy) connect(w http.ResponseWriter, r *http.Request) {
	host := r.URL.Host
	hostname, _, err := net.SplitHostPort(host)
	if err != nil {
		reply(w, http.StatusBadRequest, "CONNECT requires host:port")
		return
	}
	if p.isBlocked(hostname) {
		p.reportBlock(hostname, "")
		reply(w, http.StatusForbidden, "blocked host")
		return
	}

	upstream, err := p.dialer.DialContext(r.Context(), "tcp", host)
	if err != nil {
		slog.Debug("browser proxy dial failed", "host", host, "err", err)
		p.writeDialError(w, r, hostname, err)
		return
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		_ = upstream.Close()
		reply(w, http.StatusInternalServerError, "connection hijacking unsupported")
		return
	}
	client, buf, err := hijacker.Hijack()
	if err != nil {
		_ = upstream.Close()
		slog.Debug("browser proxy hijack failed", "host", host, "err", err)
		return
	}
	// A hijacked connection gets no ConnState close, so the tunnel removes its client side itself.
	defer p.forgetConn(client)
	if !p.track(client, upstream) {
		_ = client.Close()
		_ = upstream.Close()
		return
	}
	defer p.untrack(client, upstream)
	defer closeBoth(client, upstream)

	if _, err := buf.WriteString(connectEstablished); err != nil {
		return
	}
	if err := buf.Flush(); err != nil {
		return
	}
	slog.Debug("browser proxy tunnel open", "host", host)
	relay(client, buf.Reader, upstream, p.idle)
	slog.Debug("browser proxy tunnel closed", "host", host)
}

// forward sends an absolute http:// request upstream and streams the response back.
// Redirects are passed through, not followed. The request is cancelled after p.idle without upstream or downstream bytes.
func (p *Proxy) forward(w http.ResponseWriter, r *http.Request) {
	if !r.URL.IsAbs() || r.URL.Scheme != "http" {
		reply(w, http.StatusBadRequest, "absolute http:// URI required")
		return
	}
	if p.isBlocked(r.URL.Hostname()) {
		p.reportBlock(r.URL.Hostname(), "")
		reply(w, http.StatusForbidden, "blocked host")
		return
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	idle := time.AfterFunc(p.idle, cancel)
	defer idle.Stop()
	touch := func() { idle.Reset(p.idle) }

	out := r.Clone(ctx)
	out.RequestURI = ""
	stripHopByHop(out.Header)
	resp, err := p.transport.RoundTrip(out)
	if err != nil {
		slog.Debug("browser proxy request failed", "host", r.URL.Host, "err", err)
		p.writeDialError(w, r, r.URL.Hostname(), err)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	touch()

	stripHopByHop(resp.Header)
	copyHeader(w.Header(), resp.Header)
	stream := clientStream{w: w, rc: http.NewResponseController(w), idle: p.idle, touch: touch}
	w.WriteHeader(resp.StatusCode)
	if err := stream.flush(); err != nil {
		slog.Debug("browser proxy response header flush failed", "host", r.URL.Host, "err", err)
		return
	}
	if _, err := io.Copy(stream, idleReader{Reader: resp.Body, touch: touch}); err != nil {
		slog.Debug("browser proxy response copy failed", "host", r.URL.Host, "err", err)
	}
	// The final flush sends bytes still buffered in w after the copy ended; the client write deadline bounds it.
	if err := stream.flush(); err != nil {
		slog.Debug("browser proxy response final flush failed", "host", r.URL.Host, "err", err)
	}
}

// clientStream writes a response body to the downstream client. Each write and flush sets a client write deadline
// of idle from now, so a client that stops reading is cut after idle and the handler goroutine exits.
type clientStream struct {
	w     http.ResponseWriter
	rc    *http.ResponseController
	idle  time.Duration
	touch func()
}

// Write sends b to the client, flushes it, and resets the idle timer.
func (s clientStream) Write(b []byte) (int, error) {
	if err := s.setDeadline(); err != nil {
		return 0, err
	}
	n, err := s.w.Write(b)
	if err != nil {
		return n, err
	}
	return n, s.flush()
}

// flush pushes buffered response bytes to the client under a fresh write deadline and resets the idle timer.
// A writer without flush support is not an error: the response is then sent when the handler returns.
func (s clientStream) flush() error {
	if err := s.setDeadline(); err != nil {
		return err
	}
	if err := s.rc.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return fmt.Errorf("flush client response: %w", err)
	}
	s.touch()
	return nil
}

// setDeadline sets the client write deadline to idle from now. A writer without deadline support is not an error.
func (s clientStream) setDeadline() error {
	if err := s.rc.SetWriteDeadline(time.Now().Add(s.idle)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return fmt.Errorf("set client write deadline: %w", err)
	}
	return nil
}

// isBlocked reports whether hostname equals a blocked suffix or is a subdomain of one.
func (p *Proxy) isBlocked(hostname string) bool {
	return hostMatchesSuffix(hostname, p.blocked)
}

// hostMatchesSuffix reports whether hostname equals one of suffixes or is a subdomain of one. Matching is
// case-insensitive and ignores a trailing dot. suffixes must be lower case.
func hostMatchesSuffix(hostname string, suffixes []string) bool {
	host := strings.TrimSuffix(strings.ToLower(hostname), ".")
	for _, suffix := range suffixes {
		if host == suffix || strings.HasSuffix(host, "."+suffix) {
			return true
		}
	}
	return false
}

// track registers open connections so Close can interrupt them. It reports false once Close has started.
func (p *Proxy) track(conns ...net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false
	}
	for _, c := range conns {
		p.conns[c] = struct{}{}
	}
	return true
}

// untrack removes connections registered by track.
func (p *Proxy) untrack(conns ...net.Conn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range conns {
		delete(p.conns, c)
	}
}

// tunnel is the state shared by the two relay directions of one CONNECT tunnel.
type tunnel struct {
	client   net.Conn
	upstream net.Conn
	idle     time.Duration
}

// touch moves both deadlines to idle after the last traffic.
func (t *tunnel) touch() {
	deadline := time.Now().Add(t.idle)
	_ = t.client.SetDeadline(deadline)
	_ = t.upstream.SetDeadline(deadline)
}

// finish ends one relay direction. A clean end half-closes dst when it supports CloseWrite;
// any error, or a clean end on a connection without CloseWrite, closes both sides.
func (t *tunnel) finish(dst net.Conn, err error) {
	if err == nil {
		if cw, ok := dst.(closeWriter); ok && cw.CloseWrite() == nil {
			return
		}
	}
	closeBoth(t.client, t.upstream)
}

// closeWriter is implemented by TCP connections that support half-close.
type closeWriter interface {
	CloseWrite() error
}

// idleReader calls touch whenever data is read.
type idleReader struct {
	io.Reader
	touch func()
}

// Read reads from the underlying reader and calls touch when data arrives.
func (r idleReader) Read(b []byte) (int, error) {
	n, err := r.Reader.Read(b)
	if n > 0 {
		r.touch()
	}
	return n, err
}

// idleWriter calls touch whenever data is written.
type idleWriter struct {
	io.Writer
	touch func()
}

// Write writes to the underlying writer and calls touch when data is sent.
func (w idleWriter) Write(b []byte) (int, error) {
	n, err := w.Writer.Write(b)
	if n > 0 {
		w.touch()
	}
	return n, err
}

// relay copies bytes both ways until both directions end. clientReader must read from client,
// and may hold bytes the client sent before the tunnel was established.
func relay(client net.Conn, clientReader io.Reader, upstream net.Conn, idle time.Duration) {
	t := &tunnel{client: client, upstream: upstream, idle: idle}
	t.touch()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, err := io.Copy(idleWriter{Writer: upstream, touch: t.touch}, idleReader{Reader: clientReader, touch: t.touch})
		t.finish(upstream, err)
	}()
	go func() {
		defer wg.Done()
		_, err := io.Copy(idleWriter{Writer: client, touch: t.touch}, idleReader{Reader: upstream, touch: t.touch})
		t.finish(client, err)
	}()
	wg.Wait()
}

// closeBoth closes both connections, ignoring errors from connections already closed.
func closeBoth(a, b net.Conn) {
	_ = a.Close()
	_ = b.Close()
}

// writeDialError maps an upstream failure of the request r for host to its reply: SSRF_BLOCKED to 403, and
// EGRESS_UNAVAILABLE and every other failure to 502. SSRF_BLOCKED and EGRESS_UNAVAILABLE are reported to OnBlock.
// Every other failure is reported with code FETCH_FAILED, unless the client of r has already gone: a request the
// client cancelled did not fail upstream.
func (p *Proxy) writeDialError(w http.ResponseWriter, r *http.Request, host string, err error) {
	code, _ := rcerr.CodeOf(err)
	switch code {
	case rcerr.CodeSSRFBlocked:
		p.reportBlock(host, code)
		reply(w, http.StatusForbidden, string(rcerr.CodeSSRFBlocked))
	case rcerr.CodeEgressUnavailable:
		p.reportBlock(host, code)
		reply(w, http.StatusBadGateway, string(rcerr.CodeEgressUnavailable))
	default:
		if r.Context().Err() == nil {
			p.reportBlock(host, rcerr.CodeFetchFailed)
		}
		reply(w, http.StatusBadGateway, "upstream connection failed")
	}
}

// reportBlock calls OnBlock, when set, for a refused host. An empty code marks an ad-block refusal.
func (p *Proxy) reportBlock(host string, code rcerr.Code) {
	if p.onBlock != nil {
		p.onBlock(host, code)
	}
}

// reply writes a plain-text response with the given status and body.
func reply(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

// stripHopByHop removes the hop-by-hop headers and any header named in Connection.
func stripHopByHop(h http.Header) {
	for _, v := range h.Values("Connection") {
		for _, name := range strings.Split(v, ",") {
			h.Del(strings.TrimSpace(name))
		}
	}
	for _, name := range hopByHopHeaders {
		h.Del(name)
	}
}

// copyHeader appends every value of src to dst.
func copyHeader(dst, src http.Header) {
	for k, vs := range src {
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
}

// normalizeSuffixes lowercases the suffixes, trims surrounding dots, and drops empty entries.
func normalizeSuffixes(suffixes []string) []string {
	out := make([]string, 0, len(suffixes))
	for _, s := range suffixes {
		s = strings.Trim(strings.ToLower(s), ".")
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// newProxyPassword returns 32 random bytes from crypto/rand, hex encoded. crypto/rand.Read never returns an error:
// it crashes the program when the system has no randomness, so the error is not checked.
func newProxyPassword() string {
	var secret [proxyPasswordBytes]byte
	_, _ = rand.Read(secret[:])
	return hex.EncodeToString(secret[:])
}
