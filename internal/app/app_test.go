package app

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/webtile-oss/scrape/internal/config"
	"github.com/webtile-oss/scrape/internal/egress"
	"github.com/webtile-oss/scrape/internal/fetcher"
	"github.com/webtile-oss/scrape/internal/rcerr"
	"github.com/webtile-oss/scrape/internal/scheduler"
)

// TestNewDefaultConfigLaunchesNoBrowser checks that New wires the runtime without starting a browser, and that Close
// can be called more than once.
func TestNewDefaultConfigLaunchesNoBrowser(t *testing.T) {
	t.Parallel()

	a, err := New(config.Defaults(), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if a.Pipeline == nil || a.Pool == nil || a.Scheduler == nil || a.Counters == nil {
		t.Fatalf("New() left a field nil: %+v", a)
	}
	if a.Config != config.Defaults() {
		t.Fatalf("Config = %+v, want the configuration passed to New", a.Config)
	}
	if a.Pool.Running() {
		t.Fatal("Pool.Running() = true after New, want no browser launched")
	}
	if err := a.Close(); err != nil {
		t.Fatalf("first Close() error = %v", err)
	}
	if err := a.Close(); err != nil {
		t.Fatalf("second Close() error = %v, want nil", err)
	}
}

// TestFetcherReturnsPipelineFetcher checks that Fetcher returns the fetcher the Pipeline was built with.
func TestFetcherReturnsPipelineFetcher(t *testing.T) {
	t.Parallel()

	a, err := New(config.Defaults(), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	t.Cleanup(func() {
		if err := a.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	})
	if a.Fetcher() == nil || a.Fetcher() != a.fetch {
		t.Fatalf("Fetcher() = %p, want the App's fetcher %p", a.Fetcher(), a.fetch)
	}
}

// TestNewRejectsFetcherConfig checks that New reports a fetcher configuration error and does not build the rest.
func TestNewRejectsFetcherConfig(t *testing.T) {
	t.Parallel()

	cfg := config.Defaults()
	cfg.TLSProfile = "opera"
	if _, err := New(cfg, slog.New(slog.DiscardHandler)); err == nil {
		t.Fatal("New() with an unknown TLS profile error = nil, want an error")
	}
}

// TestApplyRuntimeLimits checks the memory-limit precedence: an explicit limit wins, then a non-empty GOMEMLIMIT, then
// the configured default. The GC percentage follows GOGC. It is not parallel: it sets process environment variables
// and runtime settings.
func TestApplyRuntimeLimits(t *testing.T) {
	const (
		sentinelLimit   = int64(200) << 20
		sentinelGCPct   = 77
		configuredLimit = int64(64) << 20
	)
	tests := []struct {
		name      string
		memEnv    string
		gcEnv     string
		explicit  bool
		wantLimit int64
		wantGC    int
	}{
		{name: "both unset apply the configuration", wantLimit: configuredLimit, wantGC: defaultGCPercent},
		{name: "GOMEMLIMIT set keeps the memory limit", memEnv: "300MiB", wantLimit: sentinelLimit, wantGC: defaultGCPercent},
		{name: "explicit limit beats GOMEMLIMIT", memEnv: "300MiB", explicit: true, wantLimit: configuredLimit, wantGC: defaultGCPercent},
		{name: "explicit limit with GOMEMLIMIT unset applies", explicit: true, wantLimit: configuredLimit, wantGC: defaultGCPercent},
		{name: "GOGC set keeps the GC percentage", gcEnv: "200", wantLimit: configuredLimit, wantGC: sentinelGCPct},
		{name: "both set keep both", memEnv: "300MiB", gcEnv: "200", wantLimit: sentinelLimit, wantGC: sentinelGCPct},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("GOMEMLIMIT", "")
			t.Setenv("GOGC", "")
			if tt.memEnv != "" {
				t.Setenv("GOMEMLIMIT", tt.memEnv)
			}
			if tt.gcEnv != "" {
				t.Setenv("GOGC", tt.gcEnv)
			}

			prevLimit := debug.SetMemoryLimit(sentinelLimit)
			prevGC := debug.SetGCPercent(sentinelGCPct)
			defer debug.SetMemoryLimit(prevLimit)
			defer debug.SetGCPercent(prevGC)

			cfg := config.Defaults()
			cfg.GoMemLimit = configuredLimit
			cfg.GoMemLimitExplicit = tt.explicit
			ApplyRuntimeLimits(cfg)

			if got := debug.SetMemoryLimit(-1); got != tt.wantLimit {
				t.Fatalf("memory limit = %d, want %d", got, tt.wantLimit)
			}
			if got := debug.SetGCPercent(sentinelGCPct); got != tt.wantGC {
				t.Fatalf("GC percent = %d, want %d", got, tt.wantGC)
			}
		})
	}
}

// TestApplyRuntimeLimitsTwice checks that a second call changes nothing more than the first.
func TestApplyRuntimeLimitsTwice(t *testing.T) {
	t.Setenv("GOMEMLIMIT", "")
	t.Setenv("GOGC", "")

	prevLimit := debug.SetMemoryLimit(-1)
	prevGC := debug.SetGCPercent(-1)
	defer debug.SetMemoryLimit(prevLimit)
	defer debug.SetGCPercent(prevGC)

	cfg := config.Defaults()
	ApplyRuntimeLimits(cfg)
	ApplyRuntimeLimits(cfg)
	if got := debug.SetMemoryLimit(-1); got != cfg.GoMemLimit {
		t.Fatalf("memory limit after two calls = %d, want %d", got, cfg.GoMemLimit)
	}
	if got := debug.SetGCPercent(-1); got != defaultGCPercent {
		t.Fatalf("GC percent after two calls = %d, want %d", got, defaultGCPercent)
	}
}

// TestMinFreeRAMBytes checks that zero MiB maps to a one-byte floor rather than the scheduler's 512 MiB default, and
// that other values are MiB.
func TestMinFreeRAMBytes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		mb   int
		want uint64
	}{
		{name: "zero means no floor", mb: 0, want: 1},
		{name: "default 512 MiB", mb: 512, want: 512 << 20},
		{name: "maximum 65536 MiB", mb: 65536, want: 65536 << 20},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := minFreeRAMBytes(tt.mb); got != tt.want {
				t.Fatalf("minFreeRAMBytes(%d) = %d, want %d", tt.mb, got, tt.want)
			}
		})
	}
}

// TestApplyRuntimeLimitsDefaultWhenNothingSet checks the third precedence case: with no explicit limit and no
// GOMEMLIMIT, the built-in default is applied. It is not parallel: it sets process environment variables and runtime
// settings.
func TestApplyRuntimeLimitsDefaultWhenNothingSet(t *testing.T) {
	t.Setenv("GOMEMLIMIT", "")
	t.Setenv("GOGC", "")

	prevLimit := debug.SetMemoryLimit(-1)
	prevGC := debug.SetGCPercent(-1)
	defer debug.SetMemoryLimit(prevLimit)
	defer debug.SetGCPercent(prevGC)

	ApplyRuntimeLimits(config.Defaults())
	if got := debug.SetMemoryLimit(-1); got != 512<<20 {
		t.Fatalf("memory limit = %d, want the 512 MiB default", got)
	}
}

// countingResolver returns one fixed address for every lookup and counts the lookups per host.
type countingResolver struct {
	mu    sync.Mutex
	addr  netip.Addr
	hosts []string
}

// LookupNetIP records host and returns the fixed address.
func (r *countingResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hosts = append(r.hosts, host)
	return []netip.Addr{r.addr}, nil
}

// TestNewResolvesEachHostOnce checks that the fetcher reads its DNS cache from the one cache that New builds: two
// fetches of the same host perform one lookup on the underlying resolver.
func TestNewResolvesEachHostOnce(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(srv.Close)
	_, port, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatalf("split test server address: %v", err)
	}

	cfg := config.Defaults()
	cfg.AllowPrivate = true
	base := &countingResolver{addr: netip.MustParseAddr("127.0.0.1")}
	a, err := newWithResolver(cfg, slog.New(slog.DiscardHandler), base)
	if err != nil {
		t.Fatalf("newWithResolver() error = %v", err)
	}
	t.Cleanup(func() {
		if err := a.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	})

	url := "http://cache-check.example:" + port + "/"
	for range 2 {
		if _, err := a.Fetcher().Fetch(context.Background(), fetcher.Request{URL: url}); err != nil {
			t.Fatalf("Fetch(%q) error = %v", url, err)
		}
	}
	if got := slices.Clone(base.hosts); !slices.Equal(got, []string{"cache-check.example"}) {
		t.Fatalf("underlying resolver lookups = %q, want one lookup of cache-check.example", got)
	}
}

// setJanitorClock replaces the janitor's interval, idle period, and free function for one test. The previous values
// return when the test ends. Tests that call it must not run in parallel.
func setJanitorClock(t *testing.T, interval, idle time.Duration, free func()) {
	t.Helper()
	prevInterval, prevIdle, prevFree := janitorInterval, janitorIdle, freeOSMemory
	janitorInterval, janitorIdle, freeOSMemory = interval, idle, free
	t.Cleanup(func() { janitorInterval, janitorIdle, freeOSMemory = prevInterval, prevIdle, prevFree })
}

// awaitFrees waits until the free count reaches n and fails the test after 5 seconds.
func awaitFrees(t *testing.T, calls *atomic.Int64, n int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for calls.Load() < n {
		if time.Now().After(deadline) {
			t.Fatalf("free calls = %d, want %d", calls.Load(), n)
		}
		time.Sleep(time.Millisecond)
	}
}

// TestMemoryJanitorFreesOncePerIdlePeriod checks that an idle scheduler gets one free call, not one per tick.
func TestMemoryJanitorFreesOncePerIdlePeriod(t *testing.T) {
	var calls atomic.Int64
	setJanitorClock(t, 2*time.Millisecond, 30*time.Millisecond, func() { calls.Add(1) })
	j := startMemoryJanitor(scheduler.New(scheduler.Config{}))
	t.Cleanup(j.stop)

	awaitFrees(t, &calls, 1)
	time.Sleep(150 * time.Millisecond)
	if got := calls.Load(); got != 1 {
		t.Fatalf("free calls = %d after a long idle period, want 1", got)
	}
}

// TestMemoryJanitorWaitsWhileBusy holds an extraction longer than the idle period. No free call happens while the
// extraction is active, and one follows once it is released and the idle period passes.
func TestMemoryJanitorWaitsWhileBusy(t *testing.T) {
	var calls atomic.Int64
	setJanitorClock(t, 2*time.Millisecond, 30*time.Millisecond, func() { calls.Add(1) })
	sched := scheduler.New(scheduler.Config{})
	j := startMemoryJanitor(sched)
	t.Cleanup(j.stop)

	release, err := sched.AcquireExtract(context.Background(), 1, 0)
	if err != nil {
		t.Fatalf("AcquireExtract() error = %v", err)
	}
	time.Sleep(150 * time.Millisecond)
	if got := calls.Load(); got != 0 {
		t.Fatalf("free calls = %d while extraction is active, want 0", got)
	}
	release()
	awaitFrees(t, &calls, 1)
}

// TestMemoryJanitorRearmsAfterActivity checks that a second idle period after activity frees memory again, once.
func TestMemoryJanitorRearmsAfterActivity(t *testing.T) {
	var calls atomic.Int64
	setJanitorClock(t, 2*time.Millisecond, 30*time.Millisecond, func() { calls.Add(1) })
	sched := scheduler.New(scheduler.Config{})
	j := startMemoryJanitor(sched)
	t.Cleanup(j.stop)

	awaitFrees(t, &calls, 1)
	// The janitor samples once per interval, so the activity must span at least one tick to be seen.
	release, err := sched.AcquireExtract(context.Background(), 1, 0)
	if err != nil {
		t.Fatalf("AcquireExtract() error = %v", err)
	}
	time.Sleep(20 * time.Millisecond)
	release()
	awaitFrees(t, &calls, 2)
	time.Sleep(150 * time.Millisecond)
	if got := calls.Load(); got != 2 {
		t.Fatalf("free calls = %d after the second idle period, want 2", got)
	}
}

// TestMemoryJanitorStopsOnClose checks that Close stops the janitor's goroutine before it returns.
func TestMemoryJanitorStopsOnClose(t *testing.T) {
	setJanitorClock(t, 2*time.Millisecond, time.Hour, func() {})
	a, err := newWithResolver(config.Defaults(), slog.New(slog.DiscardHandler), net.DefaultResolver)
	if err != nil {
		t.Fatalf("newWithResolver() error = %v", err)
	}
	done := a.janitor.done
	if err := a.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	select {
	case <-done:
	default:
		t.Fatal("janitor goroutine still running after Close returned")
	}
	if err := a.Close(); err != nil {
		t.Fatalf("second Close() error = %v, want nil", err)
	}
}

// newWiringApp returns an App built from cfg that resolves every host to 127.0.0.1, so requests reach a local test
// server. The App is closed when the test ends.
func newWiringApp(t *testing.T, cfg config.Config) *App {
	t.Helper()
	base := &countingResolver{addr: netip.MustParseAddr("127.0.0.1")}
	a, err := newWithResolver(cfg, slog.New(slog.DiscardHandler), base)
	if err != nil {
		t.Fatalf("newWithResolver() error = %v", err)
	}
	t.Cleanup(func() {
		if err := a.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	})
	return a
}

// TestNewWiresBodyBudgetFromConfig checks that the App charges its fetcher's bodies to a budget of cfg.BodyBudgetMB.
// A 16 MiB body held by an unreleased response fills a 16 MiB budget, so a second fetch waits for the budget and fails
// at its context deadline. Releasing the first response lets the second fetch through.
func TestNewWiresBodyBudgetFromConfig(t *testing.T) {
	t.Parallel()

	const bodySize = 16 << 20
	mux := http.NewServeMux()
	mux.HandleFunc("/big", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Length", strconv.Itoa(bodySize))
		_, _ = w.Write(bytes.Repeat([]byte("b"), bodySize))
	})
	mux.HandleFunc("/small", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("small"))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	_, port, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatalf("split test server address: %v", err)
	}
	url := func(path string) string {
		return "http://budget-check.example:" + port + path
	}

	cfg := config.Defaults()
	cfg.AllowPrivate = true
	cfg.MaxBodyMB = 16
	cfg.BodyBudgetMB = 16
	a := newWiringApp(t, cfg)

	big, err := a.Fetcher().Fetch(context.Background(), fetcher.Request{URL: url("/big")})
	if err != nil {
		t.Fatalf("Fetch(/big) error = %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, err = a.Fetcher().Fetch(ctx, fetcher.Request{URL: url("/small")})
	if code, _ := rcerr.CodeOf(err); code != rcerr.CodeUpstreamTimeout {
		t.Fatalf("Fetch while the 16 MiB budget is full error = %v, want UPSTREAM_TIMEOUT from waiting on the budget", err)
	}

	big.Release()
	ok, err := a.Fetcher().Fetch(context.Background(), fetcher.Request{URL: url("/small")})
	if err != nil {
		t.Fatalf("Fetch after the budget was released error = %v", err)
	}
	ok.Release()
}

// TestNewWiresMaxExtractFromConfig checks that the App's scheduler admits cfg.MaxExtract extractions at once and holds
// the next one until a running extraction releases its slot.
func TestNewWiresMaxExtractFromConfig(t *testing.T) {
	t.Parallel()

	cfg := config.Defaults()
	cfg.MaxExtract = 5
	a := newWiringApp(t, cfg)

	admitCtx, cancelAdmit := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelAdmit()
	releases := make([]func(), 0, cfg.MaxExtract)
	for range cfg.MaxExtract {
		release, err := a.Scheduler.AcquireExtract(admitCtx, 1, 0)
		if err != nil {
			t.Fatalf("AcquireExtract() error = %v, want %d extractions admitted at once", err, cfg.MaxExtract)
		}
		releases = append(releases, release)
	}

	waitCtx, cancelWait := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancelWait()
	if _, err := a.Scheduler.AcquireExtract(waitCtx, 1, 0); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("extraction beyond MaxExtract error = %v, want it to wait until its context expires", err)
	}

	releases[0]()
	release, err := a.Scheduler.AcquireExtract(admitCtx, 1, 0)
	if err != nil {
		t.Fatalf("AcquireExtract() after a release error = %v, want it admitted", err)
	}
	release()
	for _, r := range releases[1:] {
		r()
	}
}

// fakeTunnelDialer simulates a WireGuard tunnelDialer that redirects a sentinel IP to a local test listener
// while recording DNS lookups, dials, and close calls.
type fakeTunnelDialer struct {
	mu         sync.Mutex
	sentinelIP netip.Addr
	targetAddr string
	lookups    []string
	dials      []string
	live       bool
	closed     atomic.Int32
	directDial net.Dialer
}

func (f *fakeTunnelDialer) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	f.mu.Lock()
	f.lookups = append(f.lookups, host)
	f.mu.Unlock()
	return []netip.Addr{f.sentinelIP}, nil
}

func (f *fakeTunnelDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	f.mu.Lock()
	f.dials = append(f.dials, addr)
	f.mu.Unlock()
	host, _, err := net.SplitHostPort(addr)
	if err == nil && host == f.sentinelIP.String() {
		return f.directDial.DialContext(ctx, network, f.targetAddr)
	}
	return nil, rcerr.New(rcerr.CodeEgressUnavailable, "unexpected non-tunnel address "+addr)
}

func (f *fakeTunnelDialer) TunnelLive() bool { return f.live }

func (f *fakeTunnelDialer) Close() error {
	f.closed.Add(1)
	return nil
}

func writeTestWGConfig(t *testing.T, mode os.FileMode) (path, privB64, pubB64, pskB64 string) {
	t.Helper()
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate private key: %v", err)
	}
	peer, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate peer key: %v", err)
	}
	psk, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate psk: %v", err)
	}
	privB64 = base64.StdEncoding.EncodeToString(priv.Bytes())
	pubB64 = base64.StdEncoding.EncodeToString(peer.PublicKey().Bytes())
	pskB64 = base64.StdEncoding.EncodeToString(psk.Bytes())
	body := fmt.Sprintf("[Interface]\nPrivateKey = %s\nAddress = 10.0.0.1/24\nDNS = 10.0.0.2\n[Peer]\nPublicKey = %s\nPresharedKey = %s\nEndpoint = 127.0.0.1:51820\nAllowedIPs = 0.0.0.0/0\n",
		privB64, pubB64, pskB64)
	path = filepath.Join(t.TempDir(), "wg.conf")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write wg.conf: %v", err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod wg.conf: %v", err)
	}
	return path, privB64, pubB64, pskB64
}

func TestNewWireGuardModeRoutesFetcherAndProxyThroughTunnel(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "tunnel-ok")
	}))
	t.Cleanup(srv.Close)
	targetAddr := strings.TrimPrefix(srv.URL, "http://")
	_, port, err := net.SplitHostPort(targetAddr)
	if err != nil {
		t.Fatalf("split server addr: %v", err)
	}

	wgPath, _, _, _ := writeTestWGConfig(t, 0o600)
	// Public IPv4 literal so SSRF guard (AllowPrivate: false) accepts it; fakeTunnelDialer intercepts it locally.
	tunnel := &fakeTunnelDialer{
		sentinelIP: netip.MustParseAddr("93.184.216.34"),
		targetAddr: targetAddr,
		live:       true,
	}

	deps := dialerFactory{
		newDirect: func() egress.Dialer {
			t.Fatal("DirectDialer must never be constructed in wireguard mode")
			return nil
		},
		loadWGConfig: egress.LoadWireGuardConfig,
		newWireGuard: func(_ context.Context, cfg *egress.WGConfig, _ *slog.Logger) (tunnelDialer, error) {
			if cfg == nil || len(cfg.Peers) != 1 {
				t.Fatalf("unexpected WGConfig: %+v", cfg)
			}
			return tunnel, nil
		},
	}

	cfg := config.Defaults()
	cfg.Egress = config.EgressWireGuard
	cfg.WGConfig = wgPath

	a, err := newWithDeps(context.Background(), cfg, slog.New(slog.DiscardHandler), net.DefaultResolver, deps)
	if err != nil {
		t.Fatalf("newWithDeps() error = %v", err)
	}
	if a.EgressMode() != config.EgressWireGuard {
		t.Fatalf("EgressMode() = %q, want %q", a.EgressMode(), config.EgressWireGuard)
	}
	if !a.EgressReady() {
		t.Fatal("EgressReady() = false, want true for live fake tunnel")
	}

	// Fetcher must resolve DNS and dial through the tunnel dialer.
	resp, err := a.Fetcher().Fetch(context.Background(), fetcher.Request{URL: "http://tunnel.example:" + port + "/"})
	if err != nil {
		t.Fatalf("Fetcher.Fetch error = %v", err)
	}
	body := string(resp.Body)
	resp.Release()
	if body != "tunnel-ok" {
		t.Fatalf("Fetch body = %q, want tunnel-ok", body)
	}

	// Browser proxyDialer must also dial through the tunnel dialer and share the DNS cache.
	conn, err := a.proxyDialer.DialContext(context.Background(), "tcp", "tunnel.example:"+port)
	if err != nil {
		t.Fatalf("proxyDialer.DialContext error = %v", err)
	}
	_ = conn.Close()

	tunnel.mu.Lock()
	lookups := slices.Clone(tunnel.lookups)
	dials := slices.Clone(tunnel.dials)
	tunnel.mu.Unlock()
	if !slices.Equal(lookups, []string{"tunnel.example"}) {
		t.Fatalf("tunnel DNS lookups = %v, want single cached lookup of tunnel.example", lookups)
	}
	wantDial := net.JoinHostPort("93.184.216.34", port)
	if len(dials) != 2 || dials[0] != wantDial || dials[1] != wantDial {
		t.Fatalf("tunnel dials = %v, want [%s %s]", dials, wantDial, wantDial)
	}

	if err := a.Close(); err != nil {
		t.Fatalf("App.Close() error = %v", err)
	}
	if got := tunnel.closed.Load(); got != 1 {
		t.Fatalf("tunnel Close() count = %d, want 1", got)
	}
}

func TestNewWireGuardModeRealDialerClosesOnAppClose(t *testing.T) {
	t.Parallel()

	wgPath, _, _, _ := writeTestWGConfig(t, 0o600)
	deps := defaultDialerFactory
	deps.newDirect = func() egress.Dialer {
		t.Fatal("DirectDialer must never be constructed in wireguard mode")
		return nil
	}

	cfg := config.Defaults()
	cfg.Egress = config.EgressWireGuard
	cfg.WGConfig = wgPath

	a, err := newWithDeps(context.Background(), cfg, slog.New(slog.DiscardHandler), net.DefaultResolver, deps)
	if err != nil {
		t.Fatalf("newWithDeps() error = %v", err)
	}
	if a.EgressMode() != config.EgressWireGuard {
		t.Fatalf("EgressMode() = %q, want %q", a.EgressMode(), config.EgressWireGuard)
	}
	if a.EgressReady() {
		t.Fatal("EgressReady() = true before any handshake, want false")
	}
	if err := a.Close(); err != nil {
		t.Fatalf("App.Close() error = %v", err)
	}
}

func TestNewWireGuardModeConfigErrorsReturnConfigErrorWithoutSecrets(t *testing.T) {
	t.Parallel()

	missingPath := filepath.Join(t.TempDir(), "missing.conf")
	badSyntaxPath := filepath.Join(t.TempDir(), "bad.conf")
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	privB64 := base64.StdEncoding.EncodeToString(priv.Bytes())
	if err := os.WriteFile(badSyntaxPath, []byte("PrivateKey = "+privB64+"\nBogus = 1\n"), 0o600); err != nil {
		t.Fatalf("write bad.conf: %v", err)
	}

	tests := []struct {
		name    string
		setup   func(t *testing.T) (config.Config, []string)
		skipWin bool
	}{
		{
			name: "missing wg config path",
			setup: func(_ *testing.T) (config.Config, []string) {
				c := config.Defaults()
				c.Egress = config.EgressWireGuard
				c.WGConfig = missingPath
				return c, nil
			},
		},
		{
			name: "empty wg config path",
			setup: func(_ *testing.T) (config.Config, []string) {
				c := config.Defaults()
				c.Egress = config.EgressWireGuard
				c.WGConfig = ""
				return c, nil
			},
		},
		{
			name:    "loose 0644 permissions",
			skipWin: true,
			setup: func(t *testing.T) (config.Config, []string) {
				p, privK, pubK, pskK := writeTestWGConfig(t, 0o644)
				c := config.Defaults()
				c.Egress = config.EgressWireGuard
				c.WGConfig = p
				return c, []string{privK, pubK, pskK}
			},
		},
		{
			name: "unparsable wg config",
			setup: func(_ *testing.T) (config.Config, []string) {
				c := config.Defaults()
				c.Egress = config.EgressWireGuard
				c.WGConfig = badSyntaxPath
				return c, []string{privB64}
			},
		},
		{
			name: "unsupported egress mode",
			setup: func(_ *testing.T) (config.Config, []string) {
				c := config.Defaults()
				c.Egress = "tor"
				return c, nil
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if tt.skipWin && runtime.GOOS == "windows" {
				t.Skip("POSIX file permissions are not enforced on windows")
			}
			cfg, secrets := tt.setup(t)
			_, err := New(cfg, slog.New(slog.DiscardHandler))
			if err == nil {
				t.Fatal("New() error = nil, want *ConfigError")
			}
			var cfgErr *ConfigError
			if !errors.As(err, &cfgErr) {
				t.Fatalf("New() error = %T (%v), want *ConfigError", err, err)
			}
			for _, s := range secrets {
				if s != "" && strings.Contains(err.Error(), s) {
					t.Errorf("error %q leaked key material %q", err.Error(), s)
				}
			}
		})
	}
}

func TestNewWireGuardModeClosesDialerWhenFetcherFails(t *testing.T) {
	t.Parallel()

	wgPath, _, _, _ := writeTestWGConfig(t, 0o600)
	tunnel := &fakeTunnelDialer{}
	deps := dialerFactory{
		newDirect:    func() egress.Dialer { t.Fatal("DirectDialer constructed"); return nil },
		loadWGConfig: egress.LoadWireGuardConfig,
		newWireGuard: func(context.Context, *egress.WGConfig, *slog.Logger) (tunnelDialer, error) {
			return tunnel, nil
		},
	}
	cfg := config.Defaults()
	cfg.Egress = config.EgressWireGuard
	cfg.WGConfig = wgPath
	cfg.TLSProfile = "opera" // forces fetcher.New to fail after newWireGuard succeeded

	if _, err := newWithDeps(context.Background(), cfg, slog.New(slog.DiscardHandler), net.DefaultResolver, deps); err == nil {
		t.Fatal("newWithDeps() error = nil, want fetcher error")
	}
	if got := tunnel.closed.Load(); got != 1 {
		t.Fatalf("tunnel Close() count = %d, want 1 when fetcher.New fails", got)
	}
}
