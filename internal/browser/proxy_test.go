package browser

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/webtile-oss/scrape/internal/rcerr"
)

// countingDialer records every requested address. It fails with err when set. Otherwise it connects
// to routes[addr] when present, and to target when not.
type countingDialer struct {
	target string
	routes map[string]string
	err    error

	mu    sync.Mutex
	addrs []string
}

// DialContext implements netutil.ContextDialer.
func (d *countingDialer) DialContext(ctx context.Context, _, addr string) (net.Conn, error) {
	d.mu.Lock()
	d.addrs = append(d.addrs, addr)
	d.mu.Unlock()
	if d.err != nil {
		return nil, d.err
	}
	dest := d.target
	if routed, ok := d.routes[addr]; ok {
		dest = routed
	}
	var nd net.Dialer
	return nd.DialContext(ctx, "tcp", dest)
}

// dialed returns the addresses requested so far, in order.
func (d *countingDialer) dialed() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.addrs)
}

// startEcho starts a TCP echo server on loopback and returns its listener. Closing the listener stops it.
func startEcho(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen echo: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()
	return ln
}

// startTestProxy starts a proxy and closes it when the test ends.
func startTestProxy(t *testing.T, cfg ProxyConfig) *Proxy {
	t.Helper()
	p, err := StartProxy(cfg)
	if err != nil {
		t.Fatalf("StartProxy() error = %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

// basicAuth returns the Proxy-Authorization value for user and password.
func basicAuth(user, password string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+password))
}

// testAuths holds, per proxy, the Proxy-Authorization value that validAuth returns.
var testAuths sync.Map

// validAuth returns a Proxy-Authorization value that p accepts. The first call for a proxy registers one credential,
// which stays registered until the proxy closes.
func validAuth(p *Proxy) string {
	if auth, ok := testAuths.Load(p); ok {
		return auth.(string)
	}
	user, pass, _ := p.NewCredential()
	auth, _ := testAuths.LoadOrStore(p, basicAuth(user, pass))
	return auth.(string)
}

// authLine returns a Proxy-Authorization header line, or nothing when auth is empty.
func authLine(auth string) string {
	if auth == "" {
		return ""
	}
	return "Proxy-Authorization: " + auth + "\r\n"
}

// connectRequest returns a raw CONNECT request for target.
func connectRequest(target, auth string) string {
	return "CONNECT " + target + " HTTP/1.1\r\nHost: " + target + "\r\n" + authLine(auth) + "\r\n"
}

// sendRequest dials the proxy, writes raw, and reads the response. It returns the connection and
// its buffered reader so a test can keep using an established tunnel.
func sendRequest(t *testing.T, p *Proxy, raw string) (net.Conn, *bufio.Reader, *http.Response) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", p.Addr(), 5*time.Second)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(conn, raw); err != nil {
		t.Fatalf("write request: %v", err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	return conn, br, resp
}

// readBody returns the full response body and closes it.
func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(body)
}

func TestProxyRejectsMissingOrWrongCredentials(t *testing.T) {
	tests := []struct {
		name string
		// auth builds the Proxy-Authorization value from a credential that p has registered.
		auth func(pass string) string
	}{
		{name: "missing", auth: func(string) string { return "" }},
		{name: "wrong password", auth: func(string) string { return basicAuth(proxyUsername, "wrong") }},
		{name: "wrong user", auth: func(pass string) string { return basicAuth("admin", pass) }},
		{name: "bearer scheme", auth: func(pass string) string { return "Bearer " + pass }},
		{name: "malformed base64", auth: func(string) string { return "Basic !!!" }},
	}
	requests := []struct {
		name string
		line string
	}{
		{name: "CONNECT", line: "CONNECT example.test:443 HTTP/1.1\r\nHost: example.test:443\r\n"},
		{name: "absolute GET", line: "GET http://upstream.test/ HTTP/1.1\r\nHost: upstream.test\r\n"},
	}

	for _, tt := range tests {
		for _, req := range requests {
			t.Run(tt.name+" "+req.name, func(t *testing.T) {
				dialer := &countingDialer{target: startEcho(t).Addr().String()}
				p := startTestProxy(t, ProxyConfig{Dialer: dialer})
				_, pass, _ := p.NewCredential()

				_, _, resp := sendRequest(t, p, req.line+authLine(tt.auth(pass))+"\r\n") //nolint:bodyclose // the 407 body is read below
				if resp.StatusCode != http.StatusProxyAuthRequired {
					t.Fatalf("status = %d, want 407", resp.StatusCode)
				}
				_ = readBody(t, resp)
				if got := resp.Header.Get("Proxy-Authenticate"); got != `Basic realm="webtile-scrape"` {
					t.Fatalf("Proxy-Authenticate = %q", got)
				}
				if n := len(dialer.dialed()); n != 0 {
					t.Fatalf("dial calls = %d, want 0", n)
				}
			})
		}
	}
}

func TestProxyConnectTunnelsBytesBothWays(t *testing.T) {
	echo := startEcho(t)
	dialer := &countingDialer{target: echo.Addr().String()}
	p := startTestProxy(t, ProxyConfig{Dialer: dialer})

	conn, br, resp := sendRequest(t, p, connectRequest("Example.Test:8443", validAuth(p))) //nolint:bodyclose // a 200 tunnel response has no body to close
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	msg := "hello through the tunnel\n"
	if _, err := io.WriteString(conn, msg); err != nil {
		t.Fatalf("write tunnel: %v", err)
	}
	got := make([]byte, len(msg))
	if _, err := io.ReadFull(br, got); err != nil {
		t.Fatalf("read tunnel: %v", err)
	}
	if string(got) != msg {
		t.Fatalf("echoed %q, want %q", got, msg)
	}
	if want := []string{"Example.Test:8443"}; !slices.Equal(dialer.dialed(), want) {
		t.Fatalf("dialed = %v, want %v", dialer.dialed(), want)
	}
}

func TestProxyConnectMapsDialErrors(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantBody   string
	}{
		{
			name:       "SSRF_BLOCKED is 403",
			err:        rcerr.New(rcerr.CodeSSRFBlocked, "resolved address 127.0.0.1 is not public"),
			wantStatus: http.StatusForbidden,
			wantBody:   "SSRF_BLOCKED",
		},
		{
			name:       "EGRESS_UNAVAILABLE is 502",
			err:        rcerr.New(rcerr.CodeEgressUnavailable, "tunnel down"),
			wantStatus: http.StatusBadGateway,
			wantBody:   "EGRESS_UNAVAILABLE",
		},
		{
			name:       "other error is 502",
			err:        errors.New("connection refused"),
			wantStatus: http.StatusBadGateway,
			wantBody:   "upstream connection failed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dialer := &countingDialer{err: tt.err}
			p := startTestProxy(t, ProxyConfig{Dialer: dialer})

			_, _, resp := sendRequest(t, p, connectRequest("example.test:443", validAuth(p))) //nolint:bodyclose // readBody closes the body below
			if resp.StatusCode != tt.wantStatus {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tt.wantStatus)
			}
			if body := readBody(t, resp); body != tt.wantBody {
				t.Fatalf("body = %q, want %q", body, tt.wantBody)
			}
			if n := len(dialer.dialed()); n != 1 {
				t.Fatalf("dial calls = %d, want 1", n)
			}
		})
	}
}

func TestProxyBlockedHostsNeverDial(t *testing.T) {
	tests := []struct {
		name      string
		target    string
		wantDial  bool
		wantState int
	}{
		{name: "exact blocked host", target: "doubleclick.net:443", wantState: http.StatusForbidden},
		{name: "subdomain of blocked host", target: "ads.doubleclick.net:443", wantState: http.StatusForbidden},
		{name: "mixed case subdomain", target: "Stats.Ad.Google-Analytics.COM:443", wantState: http.StatusForbidden},
		{name: "blocked host with trailing dot", target: "ads.doubleclick.net.:443", wantState: http.StatusForbidden},
		{name: "exact entry from the default list", target: "adservice.google.com:443", wantState: http.StatusForbidden},
		{name: "suffix without label boundary is allowed", target: "notdoubleclick.net:443", wantDial: true, wantState: http.StatusOK},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			echo := startEcho(t)
			dialer := &countingDialer{target: echo.Addr().String()}
			p := startTestProxy(t, ProxyConfig{Dialer: dialer, BlockedHostSuffixes: DefaultBlockedHostSuffixes()})

			_, _, resp := sendRequest(t, p, connectRequest(tt.target, validAuth(p))) //nolint:bodyclose // 200 tunnel responses have no body; other statuses are checked by status
			if resp.StatusCode != tt.wantState {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tt.wantState)
			}
			gotDial := len(dialer.dialed()) > 0
			if gotDial != tt.wantDial {
				t.Fatalf("dialed = %v, want dial %v", dialer.dialed(), tt.wantDial)
			}
		})
	}
}

func TestProxyForwardsPlainHTTPAndStripsHopByHop(t *testing.T) {
	var (
		mu   sync.Mutex
		seen http.Header
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			w.Header().Set("Location", "/elsewhere")
			w.WriteHeader(http.StatusFound)
			return
		}
		mu.Lock()
		seen = r.Header.Clone()
		mu.Unlock()
		w.Header().Set("Keep-Alive", "timeout=5")
		w.Header().Set("X-Up", "yes")
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(upstream.Close)

	dialer := &countingDialer{target: upstream.Listener.Addr().String()}
	p := startTestProxy(t, ProxyConfig{Dialer: dialer})

	raw := "GET http://upstream.test/path?q=1 HTTP/1.1\r\n" +
		"Host: upstream.test\r\n" +
		authLine(validAuth(p)) +
		"Proxy-Connection: keep-alive\r\n" +
		"Connection: keep-alive, X-Drop\r\n" +
		"X-Drop: secret\r\n" +
		"X-Keep: yes\r\n\r\n"
	_, _, resp := sendRequest(t, p, raw) //nolint:bodyclose // readBody closes the body below
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if body := readBody(t, resp); body != "ok" {
		t.Fatalf("body = %q, want ok", body)
	}
	if resp.Header.Get("X-Up") != "yes" {
		t.Fatalf("X-Up response header missing")
	}
	if resp.Header.Get("Keep-Alive") != "" {
		t.Fatalf("Keep-Alive response header was forwarded")
	}

	mu.Lock()
	defer mu.Unlock()
	if seen.Get("X-Keep") != "yes" {
		t.Fatalf("X-Keep not forwarded: %v", seen)
	}
	for _, name := range []string{"Proxy-Authorization", "Proxy-Connection", "X-Drop"} {
		if seen.Get(name) != "" {
			t.Fatalf("upstream received hop-by-hop header %s", name)
		}
	}
	if want := []string{"upstream.test:80"}; !slices.Equal(dialer.dialed(), want) {
		t.Fatalf("dialed = %v, want %v", dialer.dialed(), want)
	}
}

func TestProxyPassesRedirectsThrough(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "/elsewhere")
		w.WriteHeader(http.StatusFound)
	}))
	t.Cleanup(upstream.Close)

	p := startTestProxy(t, ProxyConfig{Dialer: &countingDialer{target: upstream.Listener.Addr().String()}})
	_, _, resp := sendRequest(t, p, "GET http://upstream.test/redirect HTTP/1.1\r\nHost: upstream.test\r\n"+authLine(validAuth(p))+"\r\n") //nolint:bodyclose // closed by readBody below
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("status = %d, want 302", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "/elsewhere" {
		t.Fatalf("Location = %q, want /elsewhere", loc)
	}
}

func TestProxyRejectsNonForwardableRequests(t *testing.T) {
	tests := []struct {
		name string
		line string
	}{
		{name: "direct non-absolute request", line: "GET /x HTTP/1.1\r\nHost: upstream.test\r\n"},
		{name: "https absolute URI must use CONNECT", line: "GET https://upstream.test/ HTTP/1.1\r\nHost: upstream.test\r\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dialer := &countingDialer{target: startEcho(t).Addr().String()}
			p := startTestProxy(t, ProxyConfig{Dialer: dialer})

			_, _, resp := sendRequest(t, p, tt.line+authLine(validAuth(p))+"\r\n") //nolint:bodyclose // body is closed by readBody or the test connection cleanup
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", resp.StatusCode)
			}
			if n := len(dialer.dialed()); n != 0 {
				t.Fatalf("dial calls = %d, want 0", n)
			}
		})
	}
}

func TestProxyMaxConnsReturns503(t *testing.T) {
	echo := startEcho(t)
	p := startTestProxy(t, ProxyConfig{Dialer: &countingDialer{target: echo.Addr().String()}, MaxConns: 2})

	for i := range 2 {
		_, _, resp := sendRequest(t, p, connectRequest("example.test:443", validAuth(p))) //nolint:bodyclose // body is closed by readBody or the test connection cleanup
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("tunnel %d status = %d, want 200", i, resp.StatusCode)
		}
	}

	_, _, resp := sendRequest(t, p, connectRequest("example.test:443", validAuth(p))) //nolint:bodyclose // body is closed by readBody or the test connection cleanup
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("third tunnel status = %d, want 503", resp.StatusCode)
	}
}

func TestProxyReleasesSlotWhenTunnelEnds(t *testing.T) {
	echo := startEcho(t)
	p := startTestProxy(t, ProxyConfig{Dialer: &countingDialer{target: echo.Addr().String()}, MaxConns: 1})

	conn, _, resp := sendRequest(t, p, connectRequest("example.test:443", validAuth(p))) //nolint:bodyclose // a 200 tunnel response has no body
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first tunnel status = %d, want 200", resp.StatusCode)
	}
	_ = conn.Close()

	deadline := time.Now().Add(5 * time.Second)
	for {
		_, _, next := sendRequest(t, p, connectRequest("example.test:443", validAuth(p))) //nolint:bodyclose // body is closed by readBody or the test connection cleanup
		if next.StatusCode == http.StatusOK {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("slot not released: last status = %d", next.StatusCode)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestProxyIdleTimeoutClosesSilentTunnel(t *testing.T) {
	echo := startEcho(t)
	p := startTestProxy(t, ProxyConfig{
		Dialer:      &countingDialer{target: echo.Addr().String()},
		IdleTimeout: 150 * time.Millisecond,
	})

	conn, br, resp := sendRequest(t, p, connectRequest("example.test:443", validAuth(p))) //nolint:bodyclose // body is closed by readBody or the test connection cleanup
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := br.ReadByte(); !errors.Is(err, io.EOF) {
		t.Fatalf("read after idle = %v, want io.EOF from proxy close", err)
	}
}

func TestProxyCloseLeavesNoGoroutinesAndReleasesPort(t *testing.T) {
	baseline := runtime.NumGoroutine()

	echo := startEcho(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	dialer := &countingDialer{
		target: echo.Addr().String(),
		routes: map[string]string{"upstream.test:80": upstream.Listener.Addr().String()},
	}
	p, err := StartProxy(ProxyConfig{Dialer: dialer})
	if err != nil {
		t.Fatalf("StartProxy() error = %v", err)
	}
	addr := p.Addr()

	conn, br, resp := sendRequest(t, p, connectRequest("example.test:443", validAuth(p))) //nolint:bodyclose // body is closed by readBody or the test connection cleanup
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tunnel status = %d, want 200", resp.StatusCode)
	}
	if _, err := io.WriteString(conn, "x"); err != nil {
		t.Fatalf("write tunnel: %v", err)
	}
	if _, err := io.ReadFull(br, make([]byte, 1)); err != nil {
		t.Fatalf("read tunnel: %v", err)
	}

	_, _, forwardResp := sendRequest(t, p, "GET http://upstream.test/ HTTP/1.1\r\nHost: upstream.test\r\n"+authLine(validAuth(p))+"\r\n") //nolint:bodyclose // body is closed by readBody or the test connection cleanup
	if forwardResp.StatusCode != http.StatusOK {
		t.Fatalf("forward status = %d, want 200", forwardResp.StatusCode)
	}
	_ = readBody(t, forwardResp)

	upstream.Close()
	if err := p.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if _, err := br.ReadByte(); !errors.Is(err, io.EOF) {
		t.Fatalf("tunnel read after Close = %v, want io.EOF", err)
	}
	_ = echo.Close()

	if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		_ = c.Close()
		t.Fatalf("port %s still accepts connections after Close", addr)
	}

	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > baseline {
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<20)
			n := runtime.Stack(buf, true)
			t.Fatalf("goroutines = %d, baseline %d:\n%s", runtime.NumGoroutine(), baseline, buf[:n])
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestStartProxyEndpoints(t *testing.T) {
	a := startTestProxy(t, ProxyConfig{Dialer: &countingDialer{}})
	b := startTestProxy(t, ProxyConfig{Dialer: &countingDialer{}})

	if !strings.HasPrefix(a.Addr(), "127.0.0.1:") {
		t.Fatalf("Addr() = %q, want 127.0.0.1:<port>", a.Addr())
	}
	if a.Addr() == b.Addr() {
		t.Fatalf("two proxies share address %s", a.Addr())
	}
}

// TestNewCredentialIssuesFreshPasswords checks the user name and the shape of the passwords that NewCredential hands
// out. Every password is 64 hex characters, and no two credentials share one.
func TestNewCredentialIssuesFreshPasswords(t *testing.T) {
	p := startTestProxy(t, ProxyConfig{Dialer: &countingDialer{}})
	seen := map[string]bool{}
	for range 8 {
		user, pass, _ := p.NewCredential()
		if user != "webtile-scrape" {
			t.Fatalf("user = %q, want webtile-scrape", user)
		}
		if len(pass) != 64 {
			t.Fatalf("password length = %d, want 64 hex characters", len(pass))
		}
		if seen[pass] {
			t.Fatalf("password %q was issued twice", pass)
		}
		seen[pass] = true
	}
}

// authRequest returns a request that carries the Basic Proxy-Authorization value for user and pass.
func authRequest(user, pass string) *http.Request {
	return &http.Request{Header: http.Header{"Proxy-Authorization": []string{basicAuth(user, pass)}}}
}

// TestProxyCredentialRegistry checks that the proxy accepts every registered credential at once, refuses a revoked one
// with 407 and no dial, treats a second revoke as a no-op, and refuses a credential of another proxy.
func TestProxyCredentialRegistry(t *testing.T) {
	dialer := &countingDialer{target: startEcho(t).Addr().String()}
	p := startTestProxy(t, ProxyConfig{Dialer: dialer})
	userA, passA, revokeA := p.NewCredential()
	userB, passB, revokeB := p.NewCredential()
	other := startTestProxy(t, ProxyConfig{Dialer: &countingDialer{}})
	_, passOther, _ := other.NewCredential()

	tests := []struct {
		name       string
		auth       string
		wantStatus int
	}{
		{name: "first credential accepted while the second is registered", auth: basicAuth(userA, passA), wantStatus: http.StatusOK},
		{name: "second credential accepted while the first is registered", auth: basicAuth(userB, passB), wantStatus: http.StatusOK},
		{name: "credential of another proxy refused", auth: basicAuth(proxyUsername, passOther), wantStatus: http.StatusProxyAuthRequired},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, resp := sendRequest(t, p, connectRequest("example.test:443", tt.auth)) //nolint:bodyclose // a 200 tunnel response has no body
			if resp.StatusCode != tt.wantStatus {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tt.wantStatus)
			}
		})
	}

	revokeA()
	revokeA()
	_, _, resp := sendRequest(t, p, connectRequest("example.test:443", basicAuth(userA, passA))) //nolint:bodyclose // the 407 body is read below
	if resp.StatusCode != http.StatusProxyAuthRequired {
		t.Fatalf("revoked credential status = %d, want 407", resp.StatusCode)
	}
	if body := readBody(t, resp); body != "proxy authentication required" {
		t.Fatalf("407 body = %q, want the unchanged body", body)
	}
	_, _, resp = sendRequest(t, p, connectRequest("example.test:443", basicAuth(userB, passB))) //nolint:bodyclose // a 200 tunnel response has no body
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("second credential after the first was revoked status = %d, want 200", resp.StatusCode)
	}

	revokeB()
	_, _, resp = sendRequest(t, p, connectRequest("example.test:443", basicAuth(userB, passB))) //nolint:bodyclose // the 407 body is read below
	if resp.StatusCode != http.StatusProxyAuthRequired {
		t.Fatalf("revoked second credential status = %d, want 407", resp.StatusCode)
	}
	_ = readBody(t, resp)

	// Three tunnels were accepted: first and second in the table, then the second again after the first was revoked.
	if n := len(dialer.dialed()); n != 3 {
		t.Fatalf("dial calls = %d, want 3: one per accepted tunnel and none for a refused one", n)
	}
}

// TestProxyCredentialRegistryLimit checks the cap of maxCredentials registered credentials. The credential that
// overflows the cap is never accepted, and a slot that is revoked is reused.
func TestProxyCredentialRegistryLimit(t *testing.T) {
	p := startTestProxy(t, ProxyConfig{Dialer: &countingDialer{}})
	revokes := make([]func(), 0, maxCredentials)
	for range maxCredentials {
		user, pass, revoke := p.NewCredential()
		if _, ok := p.authorized(authRequest(user, pass)); !ok {
			t.Fatal("a credential within the cap is refused")
		}
		revokes = append(revokes, revoke)
	}

	user, pass, overflow := p.NewCredential()
	if _, ok := p.authorized(authRequest(user, pass)); ok {
		t.Fatalf("credential beyond the cap of %d is accepted", maxCredentials)
	}
	overflow()

	revokes[0]()
	user, pass, _ = p.NewCredential()
	if _, ok := p.authorized(authRequest(user, pass)); !ok {
		t.Fatal("a credential issued after a revoke is refused")
	}
}

// syncBuffer is a bytes.Buffer that several goroutines can write to.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// Write appends b to the buffer.
func (s *syncBuffer) Write(b []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(b)
}

// String returns the text written so far.
func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// TestProxyLogsNoCredentialValue runs accepted, revoked and unknown requests at debug level and checks that no
// password and no encoded credential reaches the log.
func TestProxyLogsNoCredentialValue(t *testing.T) {
	var logs syncBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	p := startTestProxy(t, ProxyConfig{Dialer: &countingDialer{target: startEcho(t).Addr().String()}})
	user, pass, revoke := p.NewCredential()
	auth := basicAuth(user, pass)
	_, _, resp := sendRequest(t, p, connectRequest("example.test:443", auth)) //nolint:bodyclose // a 200 tunnel response has no body
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	revoke()
	_, _, resp = sendRequest(t, p, connectRequest("example.test:443", auth)) //nolint:bodyclose // the 407 body is read below
	_ = readBody(t, resp)
	_, _, resp = sendRequest(t, p, connectRequest("example.test:443", basicAuth(user, "unknown"))) //nolint:bodyclose // the 407 body is read below
	_ = readBody(t, resp)

	out := logs.String()
	for _, secret := range []string{pass, base64.StdEncoding.EncodeToString([]byte(user + ":" + pass))} {
		if strings.Contains(out, secret) {
			t.Fatalf("log holds a credential value: %q", out)
		}
	}
}

func TestStartProxyRequiresDialer(t *testing.T) {
	if _, err := StartProxy(ProxyConfig{}); err == nil {
		t.Fatal("StartProxy() with nil dialer returned no error")
	}
}

func TestDefaultBlockedHostSuffixes(t *testing.T) {
	want := []string{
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
	if got := DefaultBlockedHostSuffixes(); !slices.Equal(got, want) {
		t.Fatalf("DefaultBlockedHostSuffixes() = %v, want %v", got, want)
	}
}

// acceptedCount returns how many connections the proxy currently counts.
func acceptedCount(p *Proxy) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.accepted)
}

// startStallingUpstream starts a raw upstream that answers every connection with reply and then stalls until the test
// ends. An empty reply means the upstream never answers.
func startStallingUpstream(t *testing.T, reply string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen upstream: %v", err)
	}
	release := make(chan struct{})
	t.Cleanup(func() {
		close(release)
		_ = ln.Close()
	})
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				_, _ = http.ReadRequest(bufio.NewReader(conn))
				_, _ = io.WriteString(conn, reply)
				<-release
			}()
		}
	}()
	return ln.Addr().String()
}

func TestProxyForwardCutsStalledUpstream(t *testing.T) {
	tests := []struct {
		name       string
		reply      string
		wantStatus int
		wantBody   string
	}{
		{
			name:       "body stalls after headers",
			reply:      "HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\npartial",
			wantStatus: http.StatusOK,
			wantBody:   "partial",
		},
		{
			name:       "headers never arrive",
			reply:      "",
			wantStatus: http.StatusBadGateway,
			wantBody:   "upstream connection failed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			upstream := startStallingUpstream(t, tt.reply)
			p := startTestProxy(t, ProxyConfig{
				Dialer:      &countingDialer{target: upstream},
				IdleTimeout: 200 * time.Millisecond,
			})

			start := time.Now()
			_, _, resp := sendRequest(t, p, "GET http://upstream.test/ HTTP/1.1\r\nHost: upstream.test\r\n"+authLine(validAuth(p))+"\r\n") //nolint:bodyclose // the body is read below
			body, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			elapsed := time.Since(start)

			if resp.StatusCode != tt.wantStatus {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tt.wantStatus)
			}
			if elapsed > 5*time.Second {
				t.Fatalf("stalled response took %s, want the proxy to cut it after the 200 ms idle timeout", elapsed)
			}
			if tt.wantStatus == http.StatusOK {
				if readErr == nil {
					t.Fatal("body read succeeded, want the proxy to cut the stalled body")
				}
			} else if readErr != nil {
				t.Fatalf("read error body = %v", readErr)
			}
			if string(body) != tt.wantBody {
				t.Fatalf("body = %q, want %q", body, tt.wantBody)
			}
		})
	}
}

// startTrickleUpstream starts a raw upstream that sends the headers of a body-sized response, then the body one byte at
// a time, gap apart.
func startTrickleUpstream(t *testing.T, body string, gap time.Duration) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen upstream: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				_, _ = http.ReadRequest(bufio.NewReader(conn))
				_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: "+strconv.Itoa(len(body))+"\r\n\r\n")
				for i := range len(body) {
					time.Sleep(gap)
					if _, err := io.WriteString(conn, body[i:i+1]); err != nil {
						return
					}
				}
			}()
		}
	}()
	return ln.Addr().String()
}

// TestProxyForwardKeepsProgressingBody checks that each upstream byte resets the idle timer: the body takes longer than
// IdleTimeout in total, but no gap between bytes reaches it.
func TestProxyForwardKeepsProgressingBody(t *testing.T) {
	const body = "0123456789"
	upstream := startTrickleUpstream(t, body, 80*time.Millisecond)
	p := startTestProxy(t, ProxyConfig{
		Dialer:      &countingDialer{target: upstream},
		IdleTimeout: 200 * time.Millisecond,
	})

	_, _, resp := sendRequest(t, p, "GET http://upstream.test/ HTTP/1.1\r\nHost: upstream.test\r\n"+authLine(validAuth(p))+"\r\n") //nolint:bodyclose // readBody closes the body below
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if got := readBody(t, resp); got != body {
		t.Fatalf("body = %q, want %q", got, body)
	}
}

// connProbe counts the connections a proxy's listener has accepted and not yet closed. It counts each connection from
// Accept until its Close, and it moves the count down before the Close that frees the LimitListener slot. A count taken
// from the connection state hook would lag behind the slot and could exceed the cap.
type connProbe struct {
	live atomic.Int64
	peak atomic.Int64
}

// wrapListener is the proxy's wrapListener seam. It returns a listener that counts each connection it accepts.
func (c *connProbe) wrapListener(l net.Listener) net.Listener {
	return &probeListener{Listener: l, probe: c}
}

// opened counts one accepted connection and records the peak of the live count.
func (c *connProbe) opened() {
	n := c.live.Add(1)
	for {
		peak := c.peak.Load()
		if n <= peak || c.peak.CompareAndSwap(peak, n) {
			return
		}
	}
}

// probeListener counts every connection it accepts.
type probeListener struct {
	net.Listener
	probe *connProbe
}

// Accept returns the accepted connection wrapped so that its Close is counted.
func (l *probeListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.probe.opened()
	return &probeConn{Conn: c, probe: l.probe}, nil
}

// probeConn uncounts its connection once, before the wrapped Close frees the LimitListener slot.
type probeConn struct {
	net.Conn
	probe  *connProbe
	closed atomic.Bool
}

// Close uncounts the connection, then closes it.
func (c *probeConn) Close() error {
	if c.closed.CompareAndSwap(false, true) {
		c.probe.live.Add(-1)
	}
	return c.Conn.Close()
}

func TestProxyLimitsHalfOpenConnections(t *testing.T) {
	const maxConns = 2
	const clients = 300
	probe := &connProbe{}
	p := startTestProxy(t, ProxyConfig{
		Dialer:            &countingDialer{},
		MaxConns:          maxConns,
		readHeaderTimeout: 200 * time.Millisecond,
		wrapListener:      probe.wrapListener,
	})

	conns := make([]net.Conn, 0, clients)
	for range clients {
		c, err := net.DialTimeout("tcp", p.Addr(), 5*time.Second)
		if err != nil {
			t.Fatalf("dial proxy: %v", err)
		}
		t.Cleanup(func() { _ = c.Close() })
		conns = append(conns, c)
	}

	// Every client sends nothing, so each connection must be cut by the header timeout.
	for i, c := range conns {
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		var netErr net.Error
		if _, err := c.Read(make([]byte, 1)); err == nil || (errors.As(err, &netErr) && netErr.Timeout()) {
			t.Fatalf("connection %d read = %v, want the proxy to close it after the header timeout", i, err)
		}
	}

	peak := probe.peak.Load()
	if peak == 0 {
		t.Fatal("probe counted no accepted connections; the listener seam is not in use")
	}
	if limit := int64(maxConns + halfOpenConnSlack); peak > limit {
		t.Fatalf("peak live connections on the listener = %d, want at most %d", peak, limit)
	}
}

func TestProxyCloseWaitsForOpenConnections(t *testing.T) {
	baseline := runtime.NumGoroutine()

	echo := startEcho(t)
	p, err := StartProxy(ProxyConfig{Dialer: &countingDialer{target: echo.Addr().String()}})
	if err != nil {
		t.Fatalf("StartProxy() error = %v", err)
	}
	for range 20 {
		c, err := net.DialTimeout("tcp", p.Addr(), 5*time.Second)
		if err != nil {
			t.Fatalf("dial proxy: %v", err)
		}
		t.Cleanup(func() { _ = c.Close() })
	}
	conn, _, resp := sendRequest(t, p, connectRequest("example.test:443", validAuth(p))) //nolint:bodyclose // a 200 tunnel response has no body
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tunnel status = %d, want 200", resp.StatusCode)
	}
	t.Cleanup(func() { _ = conn.Close() })

	// The 20 idle connections stay counted; the hijacked tunnel no longer is.
	deadline := time.Now().Add(5 * time.Second)
	for acceptedCount(p) != 20 {
		if time.Now().After(deadline) {
			t.Fatalf("counted connections = %d, want 20 before Close", acceptedCount(p))
		}
		time.Sleep(time.Millisecond)
	}

	if err := p.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if n := acceptedCount(p); n != 0 {
		t.Fatalf("counted connections = %d after Close, want 0", n)
	}
	_ = echo.Close()

	deadline = time.Now().Add(time.Second)
	for runtime.NumGoroutine() > baseline {
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<20)
			n := runtime.Stack(buf, true)
			t.Fatalf("goroutines = %d after Close, baseline %d:\n%s", runtime.NumGoroutine(), baseline, buf[:n])
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestProxyConnectHalfCloseReceivesResponse(t *testing.T) {
	upstream, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen upstream: %v", err)
	}
	t.Cleanup(func() { _ = upstream.Close() })
	go func() {
		conn, err := upstream.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		// Reading to EOF works only because the proxy half-closes the upstream after the client does.
		_, _ = io.ReadAll(conn)
		_, _ = io.WriteString(conn, "pong")
	}()

	p := startTestProxy(t, ProxyConfig{Dialer: &countingDialer{target: upstream.Addr().String()}})
	conn, br, resp := sendRequest(t, p, connectRequest("example.test:443", validAuth(p))) //nolint:bodyclose // a 200 tunnel response has no body
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if _, err := io.WriteString(conn, "ping"); err != nil {
		t.Fatalf("write tunnel: %v", err)
	}
	tcpConn, ok := conn.(*net.TCPConn)
	if !ok {
		t.Fatalf("client connection is %T, want *net.TCPConn", conn)
	}
	if err := tcpConn.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite() error = %v", err)
	}
	got, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("read after half-close: %v", err)
	}
	if string(got) != "pong" {
		t.Fatalf("response after half-close = %q, want pong", got)
	}
}

// trackedCount returns how many connections the proxy currently tracks for Close.
func trackedCount(p *Proxy) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.conns)
}

// waitAccepted waits until the proxy counts n connections, or fails the test after five seconds.
func waitAccepted(t *testing.T, p *Proxy, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for acceptedCount(p) != n {
		if time.Now().After(deadline) {
			t.Fatalf("counted connections = %d, want %d", acceptedCount(p), n)
		}
		time.Sleep(time.Millisecond)
	}
}

// dialIdle opens a connection to p that sends nothing and closes it when the test ends.
func dialIdle(t *testing.T, p *Proxy) net.Conn {
	t.Helper()
	c, err := net.DialTimeout("tcp", p.Addr(), 5*time.Second)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestProxyUntracksEndedTunnel(t *testing.T) {
	echo := startEcho(t)
	p := startTestProxy(t, ProxyConfig{Dialer: &countingDialer{target: echo.Addr().String()}})

	conn, _, resp := sendRequest(t, p, connectRequest("example.test:443", validAuth(p))) //nolint:bodyclose // a 200 tunnel response has no body
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if n := trackedCount(p); n != 2 {
		t.Fatalf("tracked connections during tunnel = %d, want 2 (client and upstream)", n)
	}

	_ = conn.Close()
	deadline := time.Now().Add(5 * time.Second)
	for trackedCount(p) != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("tracked connections = %d after the tunnel ended, want 0", trackedCount(p))
		}
		time.Sleep(time.Millisecond)
	}
}

// TestProxyListenerCapAllowsMaxConnsPlus64 uses the literal cap: with MaxConns 2, exactly 66 connections are accepted,
// and the 67th waits in the kernel backlog until one of the accepted connections closes.
func TestProxyListenerCapAllowsMaxConnsPlus64(t *testing.T) {
	p := startTestProxy(t, ProxyConfig{Dialer: &countingDialer{}, MaxConns: 2})

	accepted := make([]net.Conn, 0, 66)
	for range 66 {
		accepted = append(accepted, dialIdle(t, p))
	}
	waitAccepted(t, p, 66)

	dialIdle(t, p)
	time.Sleep(200 * time.Millisecond)
	if n := acceptedCount(p); n != 66 {
		t.Fatalf("counted connections = %d with 67 open, want 66", n)
	}

	_ = accepted[0].Close()
	waitAccepted(t, p, 66)
}

// TestProxyCloseDuringConnectionStorm dials from several goroutines while Close runs. Close must not panic, must leave
// no counted or open connection, and must not leak goroutines. A connection reported as new after Close is closed and
// never counted.
// maxStormDials bounds the dials of TestProxyCloseDuringConnectionStorm.
const maxStormDials = 500

func TestProxyCloseDuringConnectionStorm(t *testing.T) {
	baseline := runtime.NumGoroutine()
	p, err := StartProxy(ProxyConfig{Dialer: &countingDialer{}})
	if err != nil {
		t.Fatalf("StartProxy() error = %v", err)
	}
	addr := p.Addr()

	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		dialed   []net.Conn
		attempts atomic.Int64
	)
	stop := make(chan struct{})
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				// Bound the total dials: an unbounded storm overflows the kernel accept backlog, and
				// connections the kernel drops look established to the client, so the test would flake.
				if attempts.Add(1) > maxStormDials {
					return
				}
				select {
				case <-stop:
					return
				default:
				}
				c, err := net.DialTimeout("tcp", addr, time.Second)
				if err != nil {
					continue
				}
				mu.Lock()
				dialed = append(dialed, c)
				mu.Unlock()
			}
		}()
	}
	time.Sleep(50 * time.Millisecond)
	if err := p.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	close(stop)
	wg.Wait()

	if n := acceptedCount(p); n != 0 {
		t.Fatalf("counted connections = %d after Close, want 0", n)
	}
	mu.Lock()
	conns := dialed
	mu.Unlock()
	for i, c := range conns {
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, err := c.Read(make([]byte, 1))
		var netErr net.Error
		if err == nil || (errors.As(err, &netErr) && netErr.Timeout()) {
			t.Fatalf("storm connection %d still open after Close: read = %v", i, err)
		}
		_ = c.Close()
	}

	server, client := net.Pipe()
	t.Cleanup(func() { _ = client.Close() })
	p.connState(server, http.StateNew)
	if n := acceptedCount(p); n != 0 {
		t.Fatalf("counted connections = %d after a new connection reported post-Close, want 0", n)
	}
	_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := client.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("connection reported post-Close read = %v, want io.EOF from the proxy close", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > baseline {
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<20)
			n := runtime.Stack(buf, true)
			t.Fatalf("goroutines = %d, baseline %d:\n%s", runtime.NumGoroutine(), baseline, buf[:n])
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestProxyForwardStreamsBeforeBodyEnds(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "10")
		_, _ = io.WriteString(w, "hello")
		_ = http.NewResponseController(w).Flush()
		time.Sleep(1500 * time.Millisecond)
		_, _ = io.WriteString(w, "world")
	}))
	t.Cleanup(upstream.Close)

	p := startTestProxy(t, ProxyConfig{
		Dialer:      &countingDialer{target: upstream.Listener.Addr().String()},
		IdleTimeout: 5 * time.Second,
	})

	start := time.Now()
	_, _, resp := sendRequest(t, p, "GET http://upstream.test/ HTTP/1.1\r\nHost: upstream.test\r\n"+authLine(validAuth(p))+"\r\n") //nolint:bodyclose // the body is read below
	first := make([]byte, len("hello"))
	if _, err := io.ReadFull(resp.Body, first); err != nil {
		t.Fatalf("read first chunk: %v", err)
	}
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Fatalf("headers and first chunk took %s, want the proxy to stream them before the upstream body ends", elapsed)
	}
	if got := string(first) + readBody(t, resp); got != "helloworld" {
		t.Fatalf("body = %q, want helloworld", got)
	}
}

// TestProxyForwardCutsSlowDownstream sends a body far larger than the socket buffers to a client that never reads.
// The proxy must cut the client after IdleTimeout, and the proxy and upstream goroutines must exit.
func TestProxyForwardCutsSlowDownstream(t *testing.T) {
	const idle = 200 * time.Millisecond
	chunk := strings.Repeat("x", 64<<10)
	started := make(chan struct{})
	var startOnce sync.Once
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		startOnce.Do(func() { close(started) })
		for range 256 {
			if _, err := io.WriteString(w, chunk); err != nil {
				return
			}
		}
	}))
	t.Cleanup(upstream.Close)

	p := startTestProxy(t, ProxyConfig{
		Dialer:      &countingDialer{target: upstream.Listener.Addr().String()},
		IdleTimeout: idle,
	})
	baseline := runtime.NumGoroutine()

	conn, err := net.DialTimeout("tcp", p.Addr(), 5*time.Second)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	tcp, ok := conn.(*net.TCPConn)
	if !ok {
		t.Fatalf("client connection is %T, want *net.TCPConn", conn)
	}
	if err := tcp.SetReadBuffer(4 << 10); err != nil {
		t.Fatalf("SetReadBuffer() error = %v", err)
	}
	if _, err := io.WriteString(conn, "GET http://upstream.test/ HTTP/1.1\r\nHost: upstream.test\r\n"+authLine(validAuth(p))+"\r\n"); err != nil {
		t.Fatalf("write request: %v", err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("upstream never received the request")
	}

	deadline := time.Now().Add(idle + 2*time.Second)
	for runtime.NumGoroutine() > baseline {
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<20)
			n := runtime.Stack(buf, true)
			t.Fatalf("goroutines = %d, baseline %d, want the slow client cut after %s:\n%s",
				runtime.NumGoroutine(), baseline, idle, buf[:n])
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// blockCall is one OnBlock callback.
type blockCall struct {
	host string
	code rcerr.Code
}

// blockRecorder collects OnBlock callbacks for a test.
type blockRecorder struct {
	mu    sync.Mutex
	calls []blockCall
}

// record is the OnBlock callback.
func (r *blockRecorder) record(host string, code rcerr.Code) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, blockCall{host: host, code: code})
}

// got returns the callbacks recorded so far.
func (r *blockRecorder) got() []blockCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls)
}

func TestProxyOnBlockReportsRefusals(t *testing.T) {
	connect := func(target string) func(auth string) string {
		return func(auth string) string { return connectRequest(target, auth) }
	}
	forward := func(host string) func(auth string) string {
		return func(auth string) string {
			return "GET http://" + host + "/ HTTP/1.1\r\nHost: " + host + "\r\n" + authLine(auth) + "\r\n"
		}
	}
	tests := []struct {
		name       string
		request    func(auth string) string
		dialErr    error
		wantStatus int
		wantCalls  []blockCall
	}{
		{
			name:       "ad host on CONNECT reports an empty code",
			request:    connect("ads.doubleclick.net:443"),
			wantStatus: http.StatusForbidden,
			wantCalls:  []blockCall{{host: "ads.doubleclick.net", code: ""}},
		},
		{
			name:       "ad host on plain HTTP reports an empty code",
			request:    forward("stats.google-analytics.com"),
			wantStatus: http.StatusForbidden,
			wantCalls:  []blockCall{{host: "stats.google-analytics.com", code: ""}},
		},
		{
			name:       "SSRF dial on CONNECT reports SSRF_BLOCKED",
			request:    connect("internal.example:443"),
			dialErr:    rcerr.New(rcerr.CodeSSRFBlocked, "resolved address 10.0.0.1 is not public"),
			wantStatus: http.StatusForbidden,
			wantCalls:  []blockCall{{host: "internal.example", code: rcerr.CodeSSRFBlocked}},
		},
		{
			name:       "SSRF dial on plain HTTP reports SSRF_BLOCKED",
			request:    forward("internal.example"),
			dialErr:    rcerr.New(rcerr.CodeSSRFBlocked, "resolved address 127.0.0.1 is not public"),
			wantStatus: http.StatusForbidden,
			wantCalls:  []blockCall{{host: "internal.example", code: rcerr.CodeSSRFBlocked}},
		},
		{
			name:       "egress failure on CONNECT reports EGRESS_UNAVAILABLE",
			request:    connect("egress.example:443"),
			dialErr:    rcerr.New(rcerr.CodeEgressUnavailable, "tunnel down"),
			wantStatus: http.StatusBadGateway,
			wantCalls:  []blockCall{{host: "egress.example", code: rcerr.CodeEgressUnavailable}},
		},
		{
			name:       "other CONNECT dial failure reports FETCH_FAILED",
			request:    connect("down.example:443"),
			dialErr:    rcerr.New(rcerr.CodeFetchFailed, "connection refused"),
			wantStatus: http.StatusBadGateway,
			wantCalls:  []blockCall{{host: "down.example", code: rcerr.CodeFetchFailed}},
		},
		{
			name:       "other plain HTTP dial failure reports FETCH_FAILED",
			request:    forward("down.example"),
			dialErr:    rcerr.New(rcerr.CodeFetchFailed, "connection refused"),
			wantStatus: http.StatusBadGateway,
			wantCalls:  []blockCall{{host: "down.example", code: rcerr.CodeFetchFailed}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := &blockRecorder{}
			echo := startEcho(t)
			dialer := &countingDialer{target: echo.Addr().String(), err: tt.dialErr}
			p := startTestProxy(t, ProxyConfig{
				Dialer:              dialer,
				BlockedHostSuffixes: DefaultBlockedHostSuffixes(),
				OnBlock:             rec.record,
			})

			_, _, resp := sendRequest(t, p, tt.request(validAuth(p))) //nolint:bodyclose // refusal responses have no body worth reading
			if resp.StatusCode != tt.wantStatus {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tt.wantStatus)
			}
			if got := rec.got(); !slices.Equal(got, tt.wantCalls) {
				t.Fatalf("OnBlock calls = %v, want %v", got, tt.wantCalls)
			}
		})
	}
}

// cancelWaitDialer holds every dial until its context ends, then fails with the context error. It sends on started when a
// dial begins, and on returned when the dial has failed.
type cancelWaitDialer struct {
	started  chan struct{}
	returned chan struct{}
}

// DialContext implements netutil.ContextDialer.
func (d *cancelWaitDialer) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	d.started <- struct{}{}
	<-ctx.Done()
	d.returned <- struct{}{}
	return nil, rcerr.Wrap(rcerr.CodeFetchFailed, "dial canceled", ctx.Err())
}

// TestProxyOnBlockSkipsClientCancelledDial checks that a CONNECT dial the client cancelled is not reported. The client
// went away, so the failure is not an upstream failure, and a report would fail a render that the browser abandoned.
func TestProxyOnBlockSkipsClientCancelledDial(t *testing.T) {
	rec := &blockRecorder{}
	dialer := &cancelWaitDialer{started: make(chan struct{}, 1), returned: make(chan struct{}, 1)}
	p := startTestProxy(t, ProxyConfig{Dialer: dialer, OnBlock: rec.record})

	conn, err := net.DialTimeout("tcp", p.Addr(), 5*time.Second)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(conn, connectRequest("down.example:443", validAuth(p))); err != nil {
		t.Fatalf("write request: %v", err)
	}
	select {
	case <-dialer.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the proxy never dialed")
	}
	if err := conn.Close(); err != nil {
		t.Fatalf("close client: %v", err)
	}
	// The dial must end because the client went away, before the proxy closes: Close would cancel it too.
	select {
	case <-dialer.returned:
	case <-time.After(5 * time.Second):
		t.Fatal("the dial did not end when the client closed")
	}
	// Close waits for the handler, so its report, if any, has been made.
	if err := p.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if got := rec.got(); len(got) != 0 {
		t.Fatalf("OnBlock calls = %v, want none for a dial the client cancelled", got)
	}
}

// TestProxyRegistryRevokeClosesRecordedConnection checks the connection registry of a credential: a connection bound
// under it is closed by the revoke, the entry is removed, and a second revoke does nothing.
func TestProxyRegistryRevokeClosesRecordedConnection(t *testing.T) {
	t.Parallel()

	p := startTestProxy(t, ProxyConfig{Dialer: &countingDialer{}})
	_, pass, revoke := p.NewCredential()
	key := proxyUsername + ":" + pass
	client, server := net.Pipe()
	t.Cleanup(func() { _ = client.Close() })

	if !p.bindConn(key, server) {
		t.Fatal("bindConn() = false for a registered credential")
	}
	revoke()
	revoke()

	if _, err := server.Read(make([]byte, 1)); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("read after revoke = %v, want the recorded connection closed", err)
	}
	p.credMu.Lock()
	_, recorded := p.credConns[key]
	p.credMu.Unlock()
	if recorded {
		t.Fatal("credConns still holds the revoked credential")
	}
}

// TestProxyRegistryLateConnectionClosedAtOnce checks that a connection that registers after its credential was revoked is
// closed at once and is not recorded.
func TestProxyRegistryLateConnectionClosedAtOnce(t *testing.T) {
	t.Parallel()

	p := startTestProxy(t, ProxyConfig{Dialer: &countingDialer{}})
	_, pass, revoke := p.NewCredential()
	key := proxyUsername + ":" + pass
	revoke()

	client, server := net.Pipe()
	t.Cleanup(func() { _ = client.Close() })
	if p.bindConn(key, server) {
		t.Fatal("bindConn() = true for a revoked credential")
	}
	if _, err := server.Write([]byte("x")); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("write on the late connection = %v, want it closed at once", err)
	}
	p.credMu.Lock()
	_, recorded := p.credConns[key]
	p.credMu.Unlock()
	if recorded {
		t.Fatal("credConns holds an entry for a revoked credential")
	}
}

// TestProxyRegistrySelfRemovalKeepsConnectionOpen checks that a connection that ends by itself leaves the registry, so a
// later revoke does not touch it.
func TestProxyRegistrySelfRemovalKeepsConnectionOpen(t *testing.T) {
	t.Parallel()

	p := startTestProxy(t, ProxyConfig{Dialer: &countingDialer{}})
	_, pass, revoke := p.NewCredential()
	key := proxyUsername + ":" + pass
	client, server := net.Pipe()
	t.Cleanup(func() { _ = client.Close(); _ = server.Close() })

	if !p.bindConn(key, server) {
		t.Fatal("bindConn() = false for a registered credential")
	}
	p.forgetConn(server)
	revoke()

	if err := server.SetReadDeadline(time.Now().Add(10 * time.Millisecond)); err != nil {
		t.Fatalf("SetReadDeadline() error = %v", err)
	}
	if _, err := server.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("read after a self-removed connection was revoked = %v, want the connection still open", err)
	}
}

// TestProxyRevokeClosesOpenTunnel opens a CONNECT tunnel, revokes its credential, and checks that the client side and the
// upstream side both end, and that the credential is refused afterwards.
func TestProxyRevokeClosesOpenTunnel(t *testing.T) {
	t.Parallel()

	upstreamEOF := make(chan struct{})
	upstream, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen upstream: %v", err)
	}
	t.Cleanup(func() { _ = upstream.Close() })
	go func() {
		conn, err := upstream.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = io.Copy(io.Discard, conn)
		close(upstreamEOF)
	}()

	p := startTestProxy(t, ProxyConfig{Dialer: &countingDialer{target: upstream.Addr().String()}})
	user, pass, revoke := p.NewCredential()
	auth := basicAuth(user, pass)
	conn, br, resp := sendRequest(t, p, connectRequest("example.test:443", auth)) //nolint:bodyclose // a 200 tunnel response has no body
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tunnel status = %d, want 200", resp.StatusCode)
	}

	revoke()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := br.ReadByte(); !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) && !isConnReset(err) {
		t.Fatalf("client read after revoke = %v, want the tunnel closed", err)
	}
	select {
	case <-upstreamEOF:
	case <-time.After(5 * time.Second):
		t.Fatal("upstream side of the revoked tunnel stayed open")
	}
	_, _, resp = sendRequest(t, p, connectRequest("example.test:443", auth)) //nolint:bodyclose // the 407 body is not read
	if resp.StatusCode != http.StatusProxyAuthRequired {
		t.Fatalf("revoked credential status = %d, want 407", resp.StatusCode)
	}
}

// isConnReset reports whether err is a connection reset, which a closed tunnel can report instead of EOF.
func isConnReset(err error) bool {
	return err != nil && strings.Contains(err.Error(), "connection reset")
}

// TestProxyRevokeClosesIdleForwardedConnection sends a plain HTTP request over a keep-alive connection, revokes the
// credential between requests, and checks that the connection is closed although it is idle.
func TestProxyRevokeClosesIdleForwardedConnection(t *testing.T) {
	t.Parallel()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(upstream.Close)
	p := startTestProxy(t, ProxyConfig{Dialer: &countingDialer{target: upstream.Listener.Addr().String()}})
	user, pass, revoke := p.NewCredential()
	auth := basicAuth(user, pass)

	raw := "GET http://example.test/ HTTP/1.1\r\nHost: example.test\r\n" + authLine(auth) + "\r\n"
	conn, br, resp := sendRequest(t, p, raw) //nolint:bodyclose // body is closed by readBody
	if body := readBody(t, resp); body != "ok" {
		t.Fatalf("forwarded body = %q, want ok", body)
	}

	revoke()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := br.ReadByte(); !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) && !isConnReset(err) {
		t.Fatalf("idle keep-alive read after revoke = %v, want the connection closed", err)
	}
}
