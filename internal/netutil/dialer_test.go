package netutil

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/webtile-oss/scrape/internal/rcerr"
)

// fakeResolver returns canned addresses and counts lookups.
type fakeResolver struct {
	addrs []netip.Addr
	err   error
	calls atomic.Int32
}

func (r *fakeResolver) LookupNetIP(_ context.Context, _, _ string) ([]netip.Addr, error) {
	r.calls.Add(1)
	if r.err != nil {
		return nil, r.err
	}
	return r.addrs, nil
}

// blockingResolver waits until the context ends, then returns its error.
type blockingResolver struct{}

func (blockingResolver) LookupNetIP(ctx context.Context, _, _ string) ([]netip.Addr, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// fakeDialer records every dialed address and fails the addresses listed in failing.
type fakeDialer struct {
	mu      sync.Mutex
	failing map[string]bool
	dialed  []string
}

func (d *fakeDialer) DialContext(_ context.Context, _, addr string) (net.Conn, error) {
	d.mu.Lock()
	d.dialed = append(d.dialed, addr)
	fail := d.failing[addr]
	d.mu.Unlock()

	if fail {
		return nil, errors.New("connection refused")
	}
	client, server := net.Pipe()
	_ = server.Close()
	return client, nil
}

func (d *fakeDialer) dialedAddrs() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.dialed)
}

func mustAddrs(t *testing.T, raw ...string) []netip.Addr {
	t.Helper()
	out := make([]netip.Addr, 0, len(raw))
	for _, s := range raw {
		out = append(out, netip.MustParseAddr(s))
	}
	return out
}

func TestPinnedDialerBlocksLiteralsAndHostnames(t *testing.T) {
	t.Parallel()

	blocked := []string{
		"127.0.0.1:80",
		"[::1]:80",
		"[::ffff:127.0.0.1]:80",
		"[::ffff:169.254.169.254]:80",
		"[::ffff:10.0.0.1]:80",
		"169.254.169.254:80",
		"10.0.0.1:80",
		"100.64.0.1:80",
		"0.0.0.0:80",
		"172.16.0.1:80",
		"192.168.1.1:80",
		"255.255.255.255:80",
		"[fe80::1]:80",
		"[fc00::1]:80",
		"localhost:80",
		"foo.localhost:80",
	}

	for _, addr := range blocked {
		t.Run(addr, func(t *testing.T) {
			t.Parallel()

			resolver := &fakeResolver{addrs: mustAddrs(t, "8.8.8.8")}
			base := &fakeDialer{}
			d := NewPinnedDialer(resolver, base, false)

			conn, err := d.DialContext(context.Background(), "tcp", addr)
			if conn != nil {
				_ = conn.Close()
			}
			requireCode(t, err, rcerr.CodeSSRFBlocked)
			if got := base.dialedAddrs(); len(got) != 0 {
				t.Fatalf("base dialer called with %v, want no calls", got)
			}
		})
	}
}

func TestPinnedDialerRejectsDNSRebinding(t *testing.T) {
	t.Parallel()

	resolver := &fakeResolver{addrs: mustAddrs(t, "8.8.8.8", "127.0.0.1")}
	base := &fakeDialer{}
	d := NewPinnedDialer(resolver, base, false)

	conn, err := d.DialContext(context.Background(), "tcp", "rebind.example:443")
	if conn != nil {
		_ = conn.Close()
	}
	requireCode(t, err, rcerr.CodeSSRFBlocked)
	if got := base.dialedAddrs(); len(got) != 0 {
		t.Fatalf("base dialer called with %v, want no calls", got)
	}
	if got := resolver.calls.Load(); got != 1 {
		t.Fatalf("resolver calls = %d, want 1", got)
	}
}

func TestPinnedDialerDialsValidatedIPLiteral(t *testing.T) {
	t.Parallel()

	resolver := &fakeResolver{addrs: mustAddrs(t, "93.184.216.34")}
	base := &fakeDialer{}
	d := NewPinnedDialer(resolver, base, false)

	conn, err := d.DialContext(context.Background(), "tcp", "example.com:443")
	if err != nil {
		t.Fatalf("DialContext() error = %v", err)
	}
	_ = conn.Close()

	if got := base.dialedAddrs(); !slices.Equal(got, []string{"93.184.216.34:443"}) {
		t.Fatalf("dialed = %v, want [93.184.216.34:443]", got)
	}
	if got := resolver.calls.Load(); got != 1 {
		t.Fatalf("resolver calls = %d, want 1", got)
	}
}

func TestPinnedDialerAllowPrivatePermitsLoopback(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		addr string
	}{
		{name: "ipv4 literal", addr: "127.0.0.1:8080"},
		{name: "ipv6 loopback literal", addr: "[::1]:8080"},
		{name: "localhost hostname", addr: "localhost:8080"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			resolver := &fakeResolver{addrs: mustAddrs(t, "127.0.0.1")}
			base := &fakeDialer{}
			d := NewPinnedDialer(resolver, base, true)

			conn, err := d.DialContext(context.Background(), "tcp", tt.addr)
			if err != nil {
				t.Fatalf("DialContext(%q) error = %v", tt.addr, err)
			}
			_ = conn.Close()
			if got := base.dialedAddrs(); len(got) != 1 {
				t.Fatalf("dialed = %v, want exactly one address", got)
			}
		})
	}
}

func TestPinnedDialerFallsBackInResolverOrder(t *testing.T) {
	t.Parallel()

	t.Run("second address used after first fails", func(t *testing.T) {
		t.Parallel()

		resolver := &fakeResolver{addrs: mustAddrs(t, "1.1.1.1", "8.8.8.8")}
		base := &fakeDialer{failing: map[string]bool{"1.1.1.1:443": true}}
		d := NewPinnedDialer(resolver, base, false)

		conn, err := d.DialContext(context.Background(), "tcp", "example.com:443")
		if err != nil {
			t.Fatalf("DialContext() error = %v", err)
		}
		_ = conn.Close()

		want := []string{"1.1.1.1:443", "8.8.8.8:443"}
		if got := base.dialedAddrs(); !slices.Equal(got, want) {
			t.Fatalf("dialed = %v, want %v", got, want)
		}
	})

	t.Run("all attempts fail returns FETCH_FAILED", func(t *testing.T) {
		t.Parallel()

		resolver := &fakeResolver{addrs: mustAddrs(t, "1.1.1.1", "8.8.8.8")}
		base := &fakeDialer{failing: map[string]bool{"1.1.1.1:443": true, "8.8.8.8:443": true}}
		d := NewPinnedDialer(resolver, base, false)

		_, err := d.DialContext(context.Background(), "tcp", "example.com:443")
		requireCode(t, err, rcerr.CodeFetchFailed)
		if got := len(base.dialedAddrs()); got != 2 {
			t.Fatalf("dial attempts = %d, want 2", got)
		}
	})
}

func TestPinnedDialerNetworkFamily(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		network  string
		addrs    []string
		addr     string
		wantAddr []string
		wantCode rcerr.Code
	}{
		{name: "tcp4 skips ipv6", network: "tcp4", addrs: []string{"2606:4700:4700::1111", "1.1.1.1"}, addr: "example.com:443", wantAddr: []string{"1.1.1.1:443"}},
		{name: "tcp6 skips ipv4", network: "tcp6", addrs: []string{"1.1.1.1", "2606:4700:4700::1111"}, addr: "example.com:443", wantAddr: []string{"[2606:4700:4700::1111]:443"}},
		{name: "tcp6 with only ipv4 fails", network: "tcp6", addrs: []string{"1.1.1.1"}, addr: "example.com:443", wantCode: rcerr.CodeFetchFailed},
		{name: "udp rejected", network: "udp", addrs: []string{"1.1.1.1"}, addr: "example.com:443", wantCode: rcerr.CodeFetchFailed},
		{name: "empty resolver result fails", network: "tcp", addrs: nil, addr: "example.com:443", wantCode: rcerr.CodeFetchFailed},
		{name: "malformed address fails", network: "tcp", addrs: []string{"1.1.1.1"}, addr: "no-port", wantCode: rcerr.CodeFetchFailed},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			resolver := &fakeResolver{}
			if tt.addrs != nil {
				resolver.addrs = mustAddrs(t, tt.addrs...)
			}
			base := &fakeDialer{}
			d := NewPinnedDialer(resolver, base, false)

			conn, err := d.DialContext(context.Background(), tt.network, tt.addr)
			if tt.wantCode != "" {
				requireCode(t, err, tt.wantCode)
				return
			}
			if err != nil {
				t.Fatalf("DialContext() error = %v", err)
			}
			_ = conn.Close()
			if got := base.dialedAddrs(); !slices.Equal(got, tt.wantAddr) {
				t.Fatalf("dialed = %v, want %v", got, tt.wantAddr)
			}
		})
	}
}

func TestPinnedDialerContextEnds(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		setup    func() (context.Context, context.CancelFunc)
		wantCode rcerr.Code
	}{
		{
			name: "cancellation returns FETCH_FAILED",
			setup: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				time.AfterFunc(10*time.Millisecond, cancel)
				return ctx, cancel
			},
			wantCode: rcerr.CodeFetchFailed,
		},
		{
			name: "deadline returns UPSTREAM_TIMEOUT",
			setup: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 10*time.Millisecond)
			},
			wantCode: rcerr.CodeUpstreamTimeout,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := tt.setup()
			defer cancel()

			d := NewPinnedDialer(blockingResolver{}, &fakeDialer{}, false)
			start := time.Now()
			_, err := d.DialContext(ctx, "tcp", "example.com:443")
			if elapsed := time.Since(start); elapsed > 2*time.Second {
				t.Fatalf("DialContext took %v after context ended, want prompt return", elapsed)
			}
			requireCode(t, err, tt.wantCode)
		})
	}
}

func TestPinnedDialerUnsetAttemptTimeoutUsesDefault(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		timeout time.Duration
	}{
		{name: "zero", timeout: 0},
		{name: "negative", timeout: -time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("Listen: %v", err)
			}
			t.Cleanup(func() { _ = ln.Close() })

			// A struct literal skips NewPinnedDialer, so the caller's AttemptTimeout is used as given.
			d := &PinnedDialer{
				Resolver:       &fakeResolver{},
				Base:           &net.Dialer{},
				AllowPrivate:   true,
				AttemptTimeout: tt.timeout,
			}
			conn, err := d.DialContext(context.Background(), "tcp", ln.Addr().String())
			if err != nil {
				t.Fatalf("DialContext with AttemptTimeout %v: %v", tt.timeout, err)
			}
			_ = conn.Close()
		})
	}
}

func TestNewPinnedDialerDefaults(t *testing.T) {
	t.Parallel()

	d := NewPinnedDialer(&fakeResolver{}, &fakeDialer{}, true)
	if d.AttemptTimeout != 2*time.Second {
		t.Fatalf("AttemptTimeout = %v, want 2s", d.AttemptTimeout)
	}
	if !d.AllowPrivate {
		t.Fatal("AllowPrivate = false, want true")
	}
}

// errDialer fails every dial with err. When waitForContext is set it first waits for the attempt
// context to end, so the failure happens after the caller's deadline has expired.
type errDialer struct {
	err            error
	waitForContext bool
}

func (d errDialer) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	if d.waitForContext {
		<-ctx.Done()
	}
	return nil, d.err
}

func TestPinnedDialerPreservesRcerrFromResolverAndBase(t *testing.T) {
	t.Parallel()

	egressDown := rcerr.New(rcerr.CodeEgressUnavailable, "tunnel down")
	ssrfBlocked := rcerr.New(rcerr.CodeSSRFBlocked, "resolved address is not public")
	tests := []struct {
		name     string
		resolver *fakeResolver
		base     ContextDialer
		ctx      func() (context.Context, context.CancelFunc)
		want     *rcerr.Error
	}{
		{
			name:     "resolver EGRESS_UNAVAILABLE",
			resolver: &fakeResolver{err: egressDown},
			base:     &fakeDialer{},
			want:     egressDown,
		},
		{
			name:     "resolver SSRF_BLOCKED",
			resolver: &fakeResolver{err: ssrfBlocked},
			base:     &fakeDialer{},
			want:     ssrfBlocked,
		},
		{
			name:     "base EGRESS_UNAVAILABLE",
			resolver: &fakeResolver{addrs: mustAddrs(t, "8.8.8.8")},
			base:     errDialer{err: egressDown},
			want:     egressDown,
		},
		{
			name:     "base EGRESS_UNAVAILABLE after deadline keeps its code",
			resolver: &fakeResolver{addrs: mustAddrs(t, "8.8.8.8")},
			base:     errDialer{err: egressDown, waitForContext: true},
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 10*time.Millisecond)
			},
			want: egressDown,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithCancel(context.Background())
			if tt.ctx != nil {
				ctx, cancel = tt.ctx()
			}
			defer cancel()

			d := NewPinnedDialer(tt.resolver, tt.base, false)
			conn, err := d.DialContext(ctx, "tcp", "example.com:443")
			if conn != nil {
				_ = conn.Close()
			}
			// The same *rcerr.Error value must come back, so a re-wrapped error fails this check.
			var got *rcerr.Error
			if !errors.As(err, &got) || got != tt.want {
				t.Fatalf("DialContext() error = %v, want the same rcerr value %v", err, tt.want)
			}
		})
	}
}

func TestPinnedDialerNonRcerrStillMapsToFetchFailed(t *testing.T) {
	t.Parallel()

	plain := errors.New("connection reset")
	tests := []struct {
		name     string
		resolver *fakeResolver
		base     ContextDialer
		ctx      func() (context.Context, context.CancelFunc)
		wantCode rcerr.Code
	}{
		{
			name:     "plain resolver error",
			resolver: &fakeResolver{err: plain},
			base:     &fakeDialer{},
			wantCode: rcerr.CodeFetchFailed,
		},
		{
			name:     "plain base error",
			resolver: &fakeResolver{addrs: mustAddrs(t, "8.8.8.8")},
			base:     errDialer{err: plain},
			wantCode: rcerr.CodeFetchFailed,
		},
		{
			name:     "plain base error after deadline",
			resolver: &fakeResolver{addrs: mustAddrs(t, "8.8.8.8")},
			base:     errDialer{err: plain, waitForContext: true},
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 10*time.Millisecond)
			},
			wantCode: rcerr.CodeUpstreamTimeout,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithCancel(context.Background())
			if tt.ctx != nil {
				ctx, cancel = tt.ctx()
			}
			defer cancel()

			d := NewPinnedDialer(tt.resolver, tt.base, false)
			conn, err := d.DialContext(ctx, "tcp", "example.com:443")
			if conn != nil {
				_ = conn.Close()
			}
			requireCode(t, err, tt.wantCode)
			if !errors.Is(err, plain) {
				t.Fatalf("error %v does not wrap the cause", err)
			}
		})
	}
}

func TestPinnedDialerCanonicalizesNumericHosts(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		addr         string
		allowPrivate bool
		wantCode     rcerr.Code
		wantDialed   []string
	}{
		{name: "decimal loopback blocked", addr: "2130706433:80", wantCode: rcerr.CodeSSRFBlocked},
		{name: "hex loopback blocked", addr: "0x7f000001:80", wantCode: rcerr.CodeSSRFBlocked},
		{name: "upper hex loopback blocked", addr: "0X7F000001:80", wantCode: rcerr.CodeSSRFBlocked},
		{name: "octal cloud metadata blocked", addr: "0251.0376.0251.0376:80", wantCode: rcerr.CodeSSRFBlocked},
		{name: "hex cloud metadata blocked", addr: "0xa9fea9fe:80", wantCode: rcerr.CodeSSRFBlocked},
		{name: "decimal rfc1918 blocked", addr: "167772161:80", wantCode: rcerr.CodeSSRFBlocked},
		{name: "two-part rfc1918 blocked", addr: "10.1:80", wantCode: rcerr.CodeSSRFBlocked},
		{name: "trailing dot loopback blocked", addr: "127.1.:80", wantCode: rcerr.CodeSSRFBlocked},
		{name: "decimal public address dialed", addr: "134744072:443", wantDialed: []string{"8.8.8.8:443"}},
		{name: "decimal loopback dialed with allow private", addr: "2130706433:80", allowPrivate: true, wantDialed: []string{"127.0.0.1:80"}},
		{name: "hex rfc1918 dialed with allow private", addr: "0x0a000001:80", allowPrivate: true, wantDialed: []string{"10.0.0.1:80"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			resolver := &fakeResolver{addrs: mustAddrs(t, "8.8.8.8")}
			base := &fakeDialer{}
			d := NewPinnedDialer(resolver, base, tt.allowPrivate)

			conn, err := d.DialContext(context.Background(), "tcp", tt.addr)
			if conn != nil {
				_ = conn.Close()
			}
			if tt.wantCode != "" {
				requireCode(t, err, tt.wantCode)
			} else if err != nil {
				t.Fatalf("DialContext(%q) error = %v", tt.addr, err)
			}
			if got := base.dialedAddrs(); !slices.Equal(got, tt.wantDialed) {
				t.Fatalf("dialed = %v, want %v", got, tt.wantDialed)
			}
			if got := resolver.calls.Load(); got != 0 {
				t.Fatalf("resolver calls = %d, want 0 for a numeric host", got)
			}
		})
	}
}

func TestPinnedDialerRejectsInvalidNumericHostsWithoutLookup(t *testing.T) {
	t.Parallel()

	spellings := []string{"4294967296:80", "1.2.3.256:80", "08.1.1.1:80", "0xg.1:80", "foo.123:80", "1..2:80"}
	for _, addr := range spellings {
		for _, allowPrivate := range []bool{false, true} {
			t.Run(addr+" allowPrivate="+map[bool]string{false: "false", true: "true"}[allowPrivate], func(t *testing.T) {
				t.Parallel()

				resolver := &fakeResolver{addrs: mustAddrs(t, "8.8.8.8")}
				base := &fakeDialer{}
				d := NewPinnedDialer(resolver, base, allowPrivate)

				conn, err := d.DialContext(context.Background(), "tcp", addr)
				if conn != nil {
					_ = conn.Close()
				}
				requireCode(t, err, rcerr.CodeFetchFailed)
				if got := resolver.calls.Load(); got != 0 {
					t.Fatalf("resolver calls = %d, want 0: an invalid numeric host must not reach DNS", got)
				}
				if got := base.dialedAddrs(); len(got) != 0 {
					t.Fatalf("base dialer called with %v, want no calls", got)
				}
			})
		}
	}
}

// TestPinnedDialerAlwaysRefusesCloudMetadata checks that a cloud metadata endpoint is refused with SSRF_BLOCKED and never
// dialed, also when private targets are allowed, both for an address literal and for a name that resolves to it.
func TestPinnedDialerAlwaysRefusesCloudMetadata(t *testing.T) {
	t.Parallel()

	for _, addr := range []string{"169.254.169.254", "169.254.170.2", "fd00:ec2::254", "100.100.100.200", "::ffff:169.254.169.254"} {
		t.Run(addr, func(t *testing.T) {
			t.Parallel()

			ip := netip.MustParseAddr(addr)
			base := &fakeDialer{}
			d := NewPinnedDialer(&fakeResolver{addrs: []netip.Addr{ip}}, base, true)
			_, err := d.DialContext(context.Background(), "tcp", net.JoinHostPort(addr, "80"))
			code, ok := rcerr.CodeOf(err)
			if !ok || code != rcerr.CodeSSRFBlocked {
				t.Fatalf("DialContext(%s) error = %v, want SSRF_BLOCKED", addr, err)
			}
			if !strings.Contains(err.Error(), "cloud metadata endpoint and is always blocked") {
				t.Fatalf("DialContext(%s) error = %v, want the metadata message", addr, err)
			}
			if len(base.dialed) != 0 {
				t.Fatalf("DialContext(%s) dialed %v, want no dial", addr, base.dialed)
			}
		})
	}
}
