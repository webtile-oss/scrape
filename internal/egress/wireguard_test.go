package egress

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/webtile-oss/scrape/internal/netutil"
	"github.com/webtile-oss/scrape/internal/rcerr"
)

// Compile-time checks that WireGuardDialer satisfies the netutil interfaces used by the fetcher.
var (
	_ netutil.ContextDialer = (*WireGuardDialer)(nil)
	_ netutil.Resolver      = (*WireGuardDialer)(nil)
)

// wgTestKeys holds a freshly generated Curve25519 key pair in raw and base64 form.
type wgTestKeys struct {
	private    [wgKeySize]byte
	public     [wgKeySize]byte
	privateB64 string
	publicB64  string
}

// newWGTestKeys generates a WireGuard key pair with crypto/ecdh.
func newWGTestKeys(t *testing.T) wgTestKeys {
	t.Helper()
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate private key: %v", err)
	}
	var keys wgTestKeys
	copy(keys.private[:], priv.Bytes())
	copy(keys.public[:], priv.PublicKey().Bytes())
	keys.privateB64 = base64.StdEncoding.EncodeToString(keys.private[:])
	keys.publicB64 = base64.StdEncoding.EncodeToString(keys.public[:])
	return keys
}

func TestParseWireGuardConfigValid(t *testing.T) {
	t.Parallel()

	keys := newWGTestKeys(t)
	psk := newWGTestKeys(t)
	input := fmt.Sprintf(`# leading comment
[Interface]
PrivateKey = %s  # inline comment
Address = 10.0.0.1/24, fd00::1/64
DNS = 10.0.0.2, 1.1.1.1
MTU = 1300

[Peer]
PublicKey = %s
PresharedKey = %s
Endpoint = vpn.example.com:51820
AllowedIPs = 0.0.0.0/0, ::/0
PersistentKeepalive = 25

[peer]
PublicKey = %s
Endpoint = [2001:db8::1]:51820
AllowedIPs = 10.1.0.0/16
`, keys.privateB64, keys.publicB64, psk.publicB64, psk.publicB64)

	cfg, err := ParseWireGuardConfig(strings.NewReader(input))
	if err != nil {
		t.Fatalf("ParseWireGuardConfig: %v", err)
	}
	if cfg.PrivateKey.b != keys.private {
		t.Errorf("PrivateKey mismatch")
	}
	if got, want := fmt.Sprint(cfg.Addresses), "[10.0.0.1/24 fd00::1/64]"; got != want {
		t.Errorf("Addresses = %s, want %s", got, want)
	}
	if got, want := fmt.Sprint(cfg.DNS), "[10.0.0.2 1.1.1.1]"; got != want {
		t.Errorf("DNS = %s, want %s", got, want)
	}
	if cfg.MTU != 1300 {
		t.Errorf("MTU = %d, want 1300", cfg.MTU)
	}
	if len(cfg.Peers) != 2 {
		t.Fatalf("len(Peers) = %d, want 2", len(cfg.Peers))
	}

	first := cfg.Peers[0]
	if first.PublicKey.b != keys.public {
		t.Errorf("peer 0 PublicKey mismatch")
	}
	if first.PresharedKey == nil || first.PresharedKey.b != psk.public {
		t.Errorf("peer 0 PresharedKey mismatch")
	}
	if first.Endpoint != "vpn.example.com:51820" {
		t.Errorf("peer 0 Endpoint = %q", first.Endpoint)
	}
	if got, want := fmt.Sprint(first.AllowedIPs), "[0.0.0.0/0 ::/0]"; got != want {
		t.Errorf("peer 0 AllowedIPs = %s, want %s", got, want)
	}
	if first.PersistentKeepalive != 25 {
		t.Errorf("peer 0 PersistentKeepalive = %d, want 25", first.PersistentKeepalive)
	}

	second := cfg.Peers[1]
	if second.PresharedKey != nil {
		t.Errorf("peer 1 PresharedKey = non-nil, want nil")
	}
	if second.Endpoint != "[2001:db8::1]:51820" {
		t.Errorf("peer 1 Endpoint = %q", second.Endpoint)
	}
	if second.PersistentKeepalive != 0 {
		t.Errorf("peer 1 PersistentKeepalive = %d, want 0", second.PersistentKeepalive)
	}
}

func TestParseWireGuardConfigDefaultMTU(t *testing.T) {
	t.Parallel()

	keys := newWGTestKeys(t)
	input := fmt.Sprintf("[Interface]\nPrivateKey = %s\nAddress = 10.0.0.1/24\nDNS = 10.0.0.2\n[Peer]\nPublicKey = %s\nEndpoint = 127.0.0.1:51820\nAllowedIPs = 10.0.0.2/32\n", keys.privateB64, keys.publicB64)

	cfg, err := ParseWireGuardConfig(strings.NewReader(input))
	if err != nil {
		t.Fatalf("ParseWireGuardConfig: %v", err)
	}
	if cfg.MTU != defaultWireGuardMTU {
		t.Errorf("MTU = %d, want %d", cfg.MTU, defaultWireGuardMTU)
	}
}

func TestParseWireGuardConfigErrors(t *testing.T) {
	t.Parallel()

	keys := newWGTestKeys(t)
	shortKey := base64.StdEncoding.EncodeToString(keys.private[:wgKeySize-1])
	shortPublicKey := base64.StdEncoding.EncodeToString(keys.public[:wgKeySize-1])

	iface := fmt.Sprintf("[Interface]\nPrivateKey = %s\nAddress = 10.0.0.1/24\nDNS = 10.0.0.2\n", keys.privateB64)
	peer := fmt.Sprintf("[Peer]\nPublicKey = %s\nEndpoint = 127.0.0.1:51820\nAllowedIPs = 10.0.0.2/32\n", keys.publicB64)

	tests := []struct {
		name    string
		input   string
		secrets []string
	}{
		{
			name:  "missing PrivateKey",
			input: strings.Replace(iface, fmt.Sprintf("PrivateKey = %s\n", keys.privateB64), "", 1) + peer,
		},
		{
			name:  "missing Address",
			input: strings.Replace(iface, "Address = 10.0.0.1/24\n", "", 1) + peer,
		},
		{
			name:  "missing DNS",
			input: strings.Replace(iface, "DNS = 10.0.0.2\n", "", 1) + peer,
		},
		{
			name:  "missing peer PublicKey",
			input: iface + strings.Replace(peer, fmt.Sprintf("PublicKey = %s\n", keys.publicB64), "", 1),
		},
		{
			name:  "missing peer Endpoint",
			input: iface + strings.Replace(peer, "Endpoint = 127.0.0.1:51820\n", "", 1),
		},
		{
			name:  "missing peer AllowedIPs",
			input: iface + strings.Replace(peer, "AllowedIPs = 10.0.0.2/32\n", "", 1),
		},
		{
			name:  "no peer section",
			input: iface,
		},
		{
			name:  "no interface section",
			input: peer,
		},
		{
			name:    "bad base64 private key",
			input:   strings.Replace(iface, keys.privateB64, keys.privateB64+"!", 1) + peer,
			secrets: []string{keys.privateB64 + "!"},
		},
		{
			name:    "wrong length private key",
			input:   strings.Replace(iface, keys.privateB64, shortKey, 1) + peer,
			secrets: []string{shortKey},
		},
		{
			name:    "wrong length peer public key",
			input:   iface + strings.Replace(peer, keys.publicB64, shortPublicKey, 1),
			secrets: []string{shortPublicKey},
		},
		{
			name:    "unknown interface key",
			input:   iface + "Bogus = 1\n" + peer,
			secrets: []string{keys.privateB64},
		},
		{
			name:    "unknown peer key",
			input:   iface + peer + "Bogus = 1\n",
			secrets: []string{keys.publicB64},
		},
		{
			name:  "bare IP in Address",
			input: strings.Replace(iface, "Address = 10.0.0.1/24", "Address = 10.0.0.1", 1) + peer,
		},
		{
			name:  "bad endpoint without port",
			input: iface + strings.Replace(peer, "127.0.0.1:51820", "127.0.0.1", 1),
		},
		{
			name:  "endpoint port zero",
			input: iface + strings.Replace(peer, "127.0.0.1:51820", "127.0.0.1:0", 1),
		},
		{
			name:  "zero MTU",
			input: iface + "MTU = 0\n" + peer,
		},
		{
			name:  "non-numeric MTU",
			input: iface + "MTU = big\n" + peer,
		},
		{
			name:  "keepalive out of range",
			input: iface + peer + "PersistentKeepalive = 70000\n",
		},
		{
			name:    "bad preshared key length",
			input:   iface + peer + fmt.Sprintf("PresharedKey = %s\n", shortKey),
			secrets: []string{shortKey},
		},
		{
			name:    "key line without equals sign",
			input:   "PrivateKey " + keys.privateB64 + "\n" + iface + peer,
			secrets: []string{keys.privateB64},
		},
		{
			name:    "key before any section",
			input:   fmt.Sprintf("PrivateKey = %s\n", keys.privateB64) + iface + peer,
			secrets: []string{keys.privateB64},
		},
		{
			name:  "duplicate key",
			input: iface + "MTU = 1300\nMTU = 1400\n" + peer,
		},
		{
			name:  "duplicate interface section",
			input: iface + iface + peer,
		},
		{
			name:  "unknown section",
			input: iface + peer + "[Bogus]\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg, err := ParseWireGuardConfig(strings.NewReader(tt.input))
			if err == nil {
				t.Fatalf("ParseWireGuardConfig succeeded, want error; cfg = %+v", cfg)
			}
			secrets := append([]string{keys.privateB64, keys.publicB64}, tt.secrets...)
			for _, secret := range secrets {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("error %q contains key material", err)
				}
			}
		})
	}
}

func TestLoadWireGuardConfigPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file mode bits are not enforced on windows")
	}

	keys := newWGTestKeys(t)
	content := fmt.Sprintf("[Interface]\nPrivateKey = %s\nAddress = 10.0.0.1/24\nDNS = 10.0.0.2\n[Peer]\nPublicKey = %s\nEndpoint = 127.0.0.1:51820\nAllowedIPs = 10.0.0.2/32\n", keys.privateB64, keys.publicB64)

	tests := []struct {
		name    string
		mode    os.FileMode
		wantErr bool
	}{
		{name: "0644 rejected", mode: 0o644, wantErr: true},
		{name: "0640 rejected", mode: 0o640, wantErr: true},
		{name: "0600 accepted", mode: 0o600, wantErr: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "wg.conf")
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatalf("write config: %v", err)
			}
			if err := os.Chmod(path, tt.mode); err != nil {
				t.Fatalf("chmod config: %v", err)
			}

			cfg, err := LoadWireGuardConfig(path)
			if !tt.wantErr {
				if err != nil {
					t.Fatalf("LoadWireGuardConfig: %v", err)
				}
				if cfg == nil {
					t.Fatal("LoadWireGuardConfig returned nil config")
				}
				return
			}
			if err == nil {
				t.Fatal("LoadWireGuardConfig succeeded, want permission error")
			}
			if !strings.Contains(err.Error(), "chmod 600") {
				t.Errorf("error %q does not ask for chmod 600", err)
			}
			if strings.Contains(err.Error(), keys.privateB64) {
				t.Errorf("error %q contains key material", err)
			}
		})
	}
}

func TestNewWireGuardDialerRejectsNilConfig(t *testing.T) {
	t.Parallel()

	if _, err := NewWireGuardDialer(context.Background(), nil, nil); err == nil {
		t.Fatal("NewWireGuardDialer(nil) succeeded, want error")
	}
}

func TestWireGuardDialerLookupNetIP(t *testing.T) {
	t.Parallel()

	keys := newWGTestKeys(t)
	cfg := &WGConfig{
		PrivateKey: wgKey{b: keys.private},
		Addresses:  []netip.Prefix{netip.MustParsePrefix("10.0.0.1/24")},
		DNS:        []netip.Addr{netip.MustParseAddr("10.0.0.2")},
		MTU:        defaultWireGuardMTU,
	}
	dialer, err := NewWireGuardDialer(context.Background(), cfg, nil)
	if err != nil {
		t.Fatalf("NewWireGuardDialer: %v", err)
	}
	t.Cleanup(func() { _ = dialer.Close() })

	tests := []struct {
		name    string
		network string
		host    string
		want    []string
		wantErr bool
	}{
		{name: "ipv4 literal", network: "ip", host: "192.0.2.7", want: []string{"192.0.2.7"}},
		{name: "ipv6 literal", network: "ip", host: "2001:db8::1", want: []string{"2001:db8::1"}},
		{name: "ipv4 literal filtered to ip6", network: "ip6", host: "192.0.2.7", want: nil},
		{name: "ipv6 literal filtered to ip4", network: "ip4", host: "2001:db8::1", want: nil},
		{name: "unsupported network", network: "tcp", host: "192.0.2.7", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			addrs, err := dialer.LookupNetIP(context.Background(), tt.network, tt.host)
			if tt.wantErr {
				if err == nil {
					t.Fatal("LookupNetIP succeeded, want error")
				}
				return
			}
			if err != nil {
				t.Fatalf("LookupNetIP: %v", err)
			}
			var got []string
			for _, addr := range addrs {
				got = append(got, addr.String())
			}
			if fmt.Sprint(got) != fmt.Sprint(tt.want) {
				t.Errorf("LookupNetIP = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestWireGuardDialerCloseIsIdempotent(t *testing.T) {
	t.Parallel()

	keys := newWGTestKeys(t)
	cfg := &WGConfig{
		PrivateKey: wgKey{b: keys.private},
		Addresses:  []netip.Prefix{netip.MustParsePrefix("10.0.0.1/24")},
		DNS:        []netip.Addr{netip.MustParseAddr("10.0.0.2")},
		MTU:        defaultWireGuardMTU,
	}
	dialer, err := NewWireGuardDialer(context.Background(), cfg, nil)
	if err != nil {
		t.Fatalf("NewWireGuardDialer: %v", err)
	}
	for i := range 2 {
		if err := dialer.Close(); err != nil {
			t.Fatalf("Close call %d: %v", i+1, err)
		}
	}
}

// syncBuffer is a bytes.Buffer safe for concurrent writes from the WireGuard device goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// Write appends p to the buffer.
func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// String returns the buffered output.
func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// wgListenPort returns the UDP port that the device of d is bound to.
func wgListenPort(t *testing.T, d *WireGuardDialer) uint16 {
	t.Helper()
	state, err := d.device.IpcGet()
	if err != nil {
		t.Fatalf("IpcGet: %v", err)
	}
	for _, line := range strings.Split(state, "\n") {
		if value, ok := strings.CutPrefix(line, "listen_port="); ok {
			port, err := strconv.ParseUint(value, 10, 16)
			if err != nil {
				t.Fatalf("parse listen_port: %v", err)
			}
			return uint16(port)
		}
	}
	t.Fatal("device state has no listen_port")
	return 0
}

// newLoopbackTunnel starts two WireGuardDialers that peer with each other over 127.0.0.1 UDP.
// Peer A has tunnel address 10.0.0.1 and peer B has 10.0.0.2. The returned logs capture debug output.
func newLoopbackTunnel(t *testing.T) (*WireGuardDialer, *WireGuardDialer, *syncBuffer, wgTestKeys, wgTestKeys) {
	t.Helper()

	keysA := newWGTestKeys(t)
	keysB := newWGTestKeys(t)
	logs := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	// A starts with a placeholder endpoint because B's port is not known until B is up.
	cfgA := &WGConfig{
		PrivateKey: wgKey{b: keysA.private},
		Addresses:  []netip.Prefix{netip.MustParsePrefix("10.0.0.1/24")},
		DNS:        []netip.Addr{netip.MustParseAddr("10.0.0.2")},
		MTU:        defaultWireGuardMTU,
		Peers: []WGPeer{{
			PublicKey:  wgKey{b: keysB.public},
			Endpoint:   "127.0.0.1:9",
			AllowedIPs: []netip.Prefix{netip.MustParsePrefix("10.0.0.2/32")},
		}},
	}
	a, err := NewWireGuardDialer(context.Background(), cfgA, logger)
	if err != nil {
		t.Fatalf("NewWireGuardDialer A: %v", err)
	}
	t.Cleanup(func() { _ = a.Close() })

	cfgB := &WGConfig{
		PrivateKey: wgKey{b: keysB.private},
		Addresses:  []netip.Prefix{netip.MustParsePrefix("10.0.0.2/24")},
		DNS:        []netip.Addr{netip.MustParseAddr("10.0.0.2")},
		MTU:        defaultWireGuardMTU,
		Peers: []WGPeer{{
			PublicKey:  wgKey{b: keysA.public},
			Endpoint:   fmt.Sprintf("127.0.0.1:%d", wgListenPort(t, a)),
			AllowedIPs: []netip.Prefix{netip.MustParsePrefix("10.0.0.1/32")},
		}},
	}
	b, err := NewWireGuardDialer(context.Background(), cfgB, logger)
	if err != nil {
		t.Fatalf("NewWireGuardDialer B: %v", err)
	}
	t.Cleanup(func() { _ = b.Close() })

	// Point A at B now that B's port is known; B learns A's endpoint from the handshake.
	setEndpoint := fmt.Sprintf("public_key=%s\nendpoint=127.0.0.1:%d\n", hex.EncodeToString(keysB.public[:]), wgListenPort(t, b))
	if err := a.device.IpcSet(setEndpoint); err != nil {
		t.Fatalf("set A peer endpoint: %v", err)
	}
	return a, b, logs, keysA, keysB
}

func TestWireGuardDialerLoopback(t *testing.T) {
	t.Parallel()

	a, b, logs, keysA, keysB := newLoopbackTunnel(t)
	listenEcho(t, b, "10.0.0.2:7000")

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	conn, err := a.DialContext(ctx, "tcp", "10.0.0.2:7000")
	if err != nil {
		t.Fatalf("DialContext through tunnel: %v", err)
	}
	defer func() { _ = conn.Close() }()

	if err := conn.SetDeadline(time.Now().Add(20 * time.Second)); err != nil {
		t.Fatalf("SetDeadline: %v", err)
	}
	want := []byte("hello through the wireguard tunnel")
	if _, err := conn.Write(want); err != nil {
		t.Fatalf("Write: %v", err)
	}
	got := make([]byte, len(want))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatalf("ReadFull: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("echo = %q, want %q", got, want)
	}

	// Close both devices before reading the log so no device goroutine is still writing.
	_ = conn.Close()
	if err := a.Close(); err != nil {
		t.Fatalf("Close A: %v", err)
	}
	if err := b.Close(); err != nil {
		t.Fatalf("Close B: %v", err)
	}

	logged := logs.String()
	for _, secret := range []string{
		hex.EncodeToString(keysA.private[:]),
		hex.EncodeToString(keysB.private[:]),
		keysA.privateB64,
		keysB.privateB64,
	} {
		if strings.Contains(logged, secret) {
			t.Error("device log contains private key material")
		}
	}
}

// listenEcho serves an echo TCP listener on d's tunnel at addr until the test ends.
func listenEcho(t *testing.T, d *WireGuardDialer, addr string) {
	t.Helper()
	listener, err := d.tnet.ListenTCPAddrPort(netip.MustParseAddrPort(addr))
	if err != nil {
		t.Fatalf("ListenTCPAddrPort: %v", err)
	}
	echoDone := make(chan struct{})
	go func() {
		defer close(echoDone)
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-echoDone
	})
}

// requireEgressUnavailable fails the test unless err carries rcerr EGRESS_UNAVAILABLE.
func requireEgressUnavailable(t *testing.T, err error) {
	t.Helper()
	code, ok := rcerr.CodeOf(err)
	if !ok || code != rcerr.CodeEgressUnavailable {
		t.Fatalf("error = %v, want code %s", err, rcerr.CodeEgressUnavailable)
	}
}

func TestWireGuardDialerPeerDownReturnsEgressUnavailable(t *testing.T) {
	t.Parallel()

	a, b, _, _, _ := newLoopbackTunnel(t)
	// Stopping the second peer before any traffic means the handshake never completes.
	if err := b.Close(); err != nil {
		t.Fatalf("Close B: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	conn, err := a.DialContext(ctx, "tcp", "10.0.0.2:7000")
	if err == nil {
		_ = conn.Close()
		t.Fatal("DialContext through a down tunnel succeeded")
	}
	requireEgressUnavailable(t, err)
}

func TestWireGuardDialerUnreachableDestinationWithLivePeer(t *testing.T) {
	t.Parallel()

	a, b, _, _, _ := newLoopbackTunnel(t)
	listenEcho(t, b, "10.0.0.2:7000")

	// The first dial completes the handshake, so the tunnel is live for the next dial.
	warm, cancelWarm := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancelWarm()
	conn, err := a.DialContext(warm, "tcp", "10.0.0.2:7000")
	if err != nil {
		t.Fatalf("warm-up DialContext: %v", err)
	}
	_ = conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	// 10.0.0.99 is on the tunnel subnet but no peer serves it, so the dial can only time out.
	conn, err = a.DialContext(ctx, "tcp", "10.0.0.99:7000")
	if err == nil {
		_ = conn.Close()
		t.Fatal("DialContext to unreachable tunnel destination succeeded")
	}
	if code, ok := rcerr.CodeOf(err); ok {
		t.Fatalf("error code = %s, want the context deadline error: %v", code, err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want context deadline exceeded", err)
	}
}

func TestWireGuardDialerRefusedDestinationWithLivePeerIsNotEgressUnavailable(t *testing.T) {
	t.Parallel()

	a, b, _, _, _ := newLoopbackTunnel(t)
	listenEcho(t, b, "10.0.0.2:7000")

	// The warm-up dial completes the handshake, so the tunnel is live for the next dial.
	warm, cancelWarm := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancelWarm()
	conn, err := a.DialContext(warm, "tcp", "10.0.0.2:7000")
	if err != nil {
		t.Fatalf("warm-up DialContext: %v", err)
	}
	_ = conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// The peer serves 10.0.0.2 but has no listener on port 7001, so the peer refuses the connection.
	conn, err = a.DialContext(ctx, "tcp", "10.0.0.2:7001")
	if err == nil {
		_ = conn.Close()
		t.Fatal("DialContext to a refused destination succeeded")
	}
	if code, ok := rcerr.CodeOf(err); ok {
		t.Fatalf("error code = %s, want an ordinary destination error: %v", code, err)
	}
}

func TestWireGuardDialerCallerCancellationIsContextError(t *testing.T) {
	t.Parallel()

	a, _, _, _, _ := newLoopbackTunnel(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	conn, err := a.DialContext(ctx, "tcp", "10.0.0.2:7000")
	if err == nil {
		_ = conn.Close()
		t.Fatal("DialContext with a cancelled context succeeded")
	}
	if code, ok := rcerr.CodeOf(err); ok {
		t.Fatalf("error code = %s, want the context error: %v", code, err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context canceled", err)
	}
}

func TestWireGuardDialerIpcGetFailureReturnsEgressUnavailable(t *testing.T) {
	t.Parallel()

	a, b, _, _, _ := newLoopbackTunnel(t)
	listenEcho(t, b, "10.0.0.2:7000")

	// The warm-up dial completes the handshake, so the tunnel is live when the device state is unreadable.
	warm, cancelWarm := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancelWarm()
	conn, err := a.DialContext(warm, "tcp", "10.0.0.2:7000")
	if err != nil {
		t.Fatalf("warm-up DialContext: %v", err)
	}
	_ = conn.Close()

	a.ipcGet = func() (string, error) { return "", errors.New("device state unavailable") }

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Without the state read the refused destination would be an ordinary error, so this must fail closed.
	conn, err = a.DialContext(ctx, "tcp", "10.0.0.2:7001")
	if err == nil {
		_ = conn.Close()
		t.Fatal("DialContext succeeded with an unreadable device state")
	}
	requireEgressUnavailable(t, err)
}

func TestWireGuardDialerDoesNotFallBackToHostNetwork(t *testing.T) {
	t.Parallel()

	// The tunnel routes only 10.0.0.2/32, so 127.0.0.1 must fail inside the tunnel and never reach the host.
	a, _, _, _, _ := newLoopbackTunnel(t)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	var accepted atomic.Int32
	acceptDone := make(chan struct{})
	go func() {
		defer close(acceptDone)
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			accepted.Add(1)
			_ = conn.Close()
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conn, dialErr := a.DialContext(ctx, "tcp", ln.Addr().String())
	if conn != nil {
		_ = conn.Close()
	}
	_ = ln.Close()
	<-acceptDone

	if dialErr == nil {
		t.Fatal("DialContext to a host address outside AllowedIPs succeeded")
	}
	if n := accepted.Load(); n != 0 {
		t.Fatalf("host listener accepted %d connections, want 0", n)
	}
}

func TestWGTunnelLive(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_800_000_000, 0)
	peer := func(secs int64) string {
		return fmt.Sprintf("public_key=abc\nlast_handshake_time_sec=%d\nlast_handshake_time_nsec=0\n", secs)
	}
	tests := []struct {
		name  string
		state string
		want  bool
	}{
		{name: "no peers", state: "private_key=abc\n", want: false},
		{name: "handshake never completed", state: peer(0), want: false},
		{name: "handshake one minute old", state: peer(now.Add(-time.Minute).Unix()), want: true},
		{name: "handshake exactly at the limit", state: peer(now.Add(-wgHandshakeMaxAge).Unix()), want: true},
		{name: "handshake one second past the limit", state: peer(now.Add(-wgHandshakeMaxAge - time.Second).Unix()), want: false},
		{name: "malformed handshake time", state: "last_handshake_time_sec=soon\n", want: false},
		{name: "one live peer among stale peers", state: peer(0) + peer(now.Add(-time.Minute).Unix()), want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := wgTunnelLive(tt.state, now); got != tt.want {
				t.Fatalf("wgTunnelLive = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPickWGEndpointAddr(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		addrs []string
		want  string
	}{
		{name: "first ipv4 wins over ipv6", addrs: []string{"2001:db8::1", "192.0.2.1", "192.0.2.2"}, want: "192.0.2.1"},
		{name: "first ipv6 when no ipv4", addrs: []string{"2001:db8::1", "2001:db8::2"}, want: "2001:db8::1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			addrs := make([]netip.Addr, 0, len(tt.addrs))
			for _, raw := range tt.addrs {
				addrs = append(addrs, netip.MustParseAddr(raw))
			}
			if got := pickWGEndpointAddr(addrs).String(); got != tt.want {
				t.Fatalf("pickWGEndpointAddr = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestResolveWGEndpoint(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		endpoint string
		want     string
	}{
		{name: "ipv4 literal used as is", endpoint: "192.0.2.7:51820", want: "192.0.2.7:51820"},
		{name: "ipv6 literal used as is", endpoint: "[2001:db8::1]:51820", want: "[2001:db8::1]:51820"},
		{name: "hostname with ipv6 first resolves to its ipv4 address", endpoint: "wg-peer.test:51820", want: "192.0.2.9:51820"},
		{name: "hostname with only ipv6 resolves to its ipv6 address", endpoint: "wg-peer6.test:51820", want: "[2001:db8::9]:51820"},
	}
	// The lookup is a fixed table, so the result does not depend on the host's resolver or /etc/hosts.
	lookup := func(_ context.Context, _, host string) ([]netip.Addr, error) {
		switch host {
		case "wg-peer.test":
			return []netip.Addr{netip.MustParseAddr("2001:db8::9"), netip.MustParseAddr("192.0.2.9")}, nil
		case "wg-peer6.test":
			return []netip.Addr{netip.MustParseAddr("2001:db8::9")}, nil
		}
		return nil, errors.New("unexpected lookup of " + host)
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := resolveWGEndpointWith(context.Background(), tt.endpoint, lookup)
			if err != nil {
				t.Fatalf("resolveWGEndpoint: %v", err)
			}
			if got != tt.want {
				t.Fatalf("resolveWGEndpoint = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestResolveWGEndpointWithCancelledContextReturnsContextError(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	// The lookup must receive the cancelled caller context. Without it the lookup waits for its own bound
	// and reports a different error, which fails the test.
	lookup := func(lookupCtx context.Context, _, _ string) ([]netip.Addr, error) {
		select {
		case <-lookupCtx.Done():
			return nil, lookupCtx.Err()
		case <-time.After(5 * time.Second):
			return nil, errors.New("lookup ignored the cancelled caller context")
		}
	}

	_, err := resolveWGEndpointWith(ctx, "wg-peer.invalid:51820", lookup)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("resolveWGEndpointWith error = %v, want context canceled", err)
	}
}

// formatWithVerb formats v with verb. The verb is a variable so that go vet does not reject %s on structs.
func formatWithVerb(verb string, v any) string {
	return fmt.Sprintf(verb, v)
}

func TestWGKeyRedaction(t *testing.T) {
	t.Parallel()

	keys := newWGTestKeys(t)
	psk := newWGTestKeys(t)
	cfg := WGConfig{
		PrivateKey: wgKey{b: keys.private},
		Addresses:  []netip.Prefix{netip.MustParsePrefix("10.0.0.1/24")},
		DNS:        []netip.Addr{netip.MustParseAddr("10.0.0.2")},
		MTU:        defaultWireGuardMTU,
		Peers: []WGPeer{{
			PublicKey:    wgKey{b: keys.public},
			PresharedKey: &wgKey{b: psk.private},
			Endpoint:     "vpn.example.com:51820",
			AllowedIPs:   []netip.Prefix{netip.MustParsePrefix("10.0.0.2/32")},
		}},
	}
	peer := cfg.Peers[0]

	var outputs []string
	outputs = append(outputs,
		fmt.Sprintf("%v", cfg), fmt.Sprintf("%+v", cfg), fmt.Sprintf("%#v", cfg),
		formatWithVerb("%s", cfg), fmt.Sprintf("%x", cfg), fmt.Sprintf("%v", &cfg),
		fmt.Sprintf("%v", peer), fmt.Sprintf("%+v", peer), fmt.Sprintf("%#v", peer),
		formatWithVerb("%s", peer), fmt.Sprintf("%x", peer), fmt.Sprintf("%v", &peer),
		fmt.Sprintf("%v", cfg.PrivateKey), fmt.Sprintf("%x", peer.PublicKey), fmt.Sprintf("%#v", *peer.PresharedKey),
	)

	var jsonLog, textLog bytes.Buffer
	for _, lg := range []struct {
		buf     *bytes.Buffer
		handler slog.Handler
	}{
		{buf: &jsonLog, handler: slog.NewJSONHandler(&jsonLog, nil)},
		{buf: &textLog, handler: slog.NewTextHandler(&textLog, nil)},
	} {
		logger := slog.New(lg.handler)
		logger.Info("wireguard", "cfg", cfg, "peer", peer, "privateKey", cfg.PrivateKey, "psk", *peer.PresharedKey)
		outputs = append(outputs, lg.buf.String())
	}

	var secrets []string
	for _, k := range [][wgKeySize]byte{keys.private, keys.public, psk.private, psk.public} {
		secrets = append(secrets, hex.EncodeToString(k[:]), base64.StdEncoding.EncodeToString(k[:]))
	}

	for i, out := range outputs {
		if !strings.Contains(out, wgRedacted) && i < len(outputs)-2 {
			t.Errorf("output %d = %q, want the redacted placeholder", i, out)
		}
		for _, secret := range secrets {
			if strings.Contains(out, secret) {
				t.Errorf("output %d contains key material %q", i, secret)
			}
		}
	}
}

func TestParseWireGuardConfigMergesRepeatedKeys(t *testing.T) {
	t.Parallel()

	keys := newWGTestKeys(t)
	// CRLF line endings, as written by Windows editors, must parse the same way.
	input := fmt.Sprintf("[Interface]\r\nPrivateKey = %s\r\nAddress = 10.0.0.1/24\r\nAddress = fd00::1/64\r\nDNS = 10.0.0.2\r\nDNS = 1.1.1.1\r\n[Peer]\r\nPublicKey = %s\r\nEndpoint = 127.0.0.1:51820\r\nAllowedIPs = 10.1.0.0/16\r\nAllowedIPs = 10.2.0.0/16, 10.3.0.0/16\r\n", keys.privateB64, keys.publicB64)

	cfg, err := ParseWireGuardConfig(strings.NewReader(input))
	if err != nil {
		t.Fatalf("ParseWireGuardConfig: %v", err)
	}
	if got, want := fmt.Sprint(cfg.Addresses), "[10.0.0.1/24 fd00::1/64]"; got != want {
		t.Errorf("Addresses = %s, want %s", got, want)
	}
	if got, want := fmt.Sprint(cfg.DNS), "[10.0.0.2 1.1.1.1]"; got != want {
		t.Errorf("DNS = %s, want %s", got, want)
	}
	if got, want := fmt.Sprint(cfg.Peers[0].AllowedIPs), "[10.1.0.0/16 10.2.0.0/16 10.3.0.0/16]"; got != want {
		t.Errorf("AllowedIPs = %s, want %s", got, want)
	}
}

func TestParseWireGuardConfigByteOrderMark(t *testing.T) {
	t.Parallel()

	keys := newWGTestKeys(t)
	valid := validWGConfigText(keys)

	tests := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{name: "one leading BOM accepted", input: wgUTF8BOM + valid},
		{name: "second BOM rejected", input: wgUTF8BOM + wgUTF8BOM + valid, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, err := ParseWireGuardConfig(strings.NewReader(tt.input))
			if (err != nil) != tt.wantErr {
				t.Fatalf("ParseWireGuardConfig error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestParseWireGuardConfigMTURange(t *testing.T) {
	t.Parallel()

	keys := newWGTestKeys(t)
	tests := []struct {
		name    string
		mtu     string
		address string
		wantErr bool
	}{
		{name: "575 rejected", mtu: "575", address: "10.0.0.1/24", wantErr: true},
		{name: "576 accepted", mtu: "576", address: "10.0.0.1/24"},
		{name: "65455 accepted", mtu: "65455", address: "10.0.0.1/24"},
		{name: "65456 rejected", mtu: "65456", address: "10.0.0.1/24", wantErr: true},
		{name: "ipv6 address with 1279 rejected", mtu: "1279", address: "fd00::1/64", wantErr: true},
		{name: "ipv6 address with 1280 accepted", mtu: "1280", address: "fd00::1/64"},
		{name: "ipv6 Address on a later line with 1279 rejected", mtu: "1279", address: "10.0.0.1/24\nAddress = fd00::1/64", wantErr: true},
		{name: "ipv4 address with 1000 accepted", mtu: "1000", address: "10.0.0.1/24"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			input := fmt.Sprintf("[Interface]\nPrivateKey = %s\nAddress = %s\nDNS = 10.0.0.2\nMTU = %s\n[Peer]\nPublicKey = %s\nEndpoint = 127.0.0.1:51820\nAllowedIPs = 10.0.0.2/32\n", keys.privateB64, tt.address, tt.mtu, keys.publicB64)
			cfg, err := ParseWireGuardConfig(strings.NewReader(input))
			if !tt.wantErr {
				if err != nil {
					t.Fatalf("ParseWireGuardConfig: %v", err)
				}
				if got := fmt.Sprint(cfg.MTU); got != tt.mtu {
					t.Errorf("MTU = %s, want %s", got, tt.mtu)
				}
				return
			}
			if err == nil {
				t.Fatal("ParseWireGuardConfig succeeded, want error")
			}
			if strings.Contains(err.Error(), tt.mtu) {
				t.Errorf("error %q echoes the MTU value", err)
			}
		})
	}
}

// validWGConfigText returns a minimal valid configuration for keys.
func validWGConfigText(keys wgTestKeys) string {
	return fmt.Sprintf("[Interface]\nPrivateKey = %s\nAddress = 10.0.0.1/24\nDNS = 10.0.0.2\n[Peer]\nPublicKey = %s\nEndpoint = 127.0.0.1:51820\nAllowedIPs = 10.0.0.2/32\n", keys.privateB64, keys.publicB64)
}

func TestLoadWireGuardConfigFileShape(t *testing.T) {
	t.Parallel()

	keys := newWGTestKeys(t)
	valid := validWGConfigText(keys)

	t.Run("directory rejected", func(t *testing.T) {
		t.Parallel()

		_, err := LoadWireGuardConfig(t.TempDir())
		if err == nil || !strings.Contains(err.Error(), "regular file") {
			t.Fatalf("LoadWireGuardConfig(dir) error = %v, want regular file error", err)
		}
	})

	t.Run("file over 1 MiB rejected", func(t *testing.T) {
		t.Parallel()

		padding := strings.Repeat("# padding padding padding padding\n", (2<<20)/33+1)
		path := filepath.Join(t.TempDir(), "wg.conf")
		if err := os.WriteFile(path, []byte(valid+padding), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		_, err := LoadWireGuardConfig(path)
		if err == nil || !strings.Contains(err.Error(), "1 MiB") {
			t.Fatalf("LoadWireGuardConfig(2 MiB) error = %v, want size error", err)
		}
		if strings.Contains(err.Error(), keys.privateB64) {
			t.Errorf("error %q contains key material", err)
		}
	})

	t.Run("file of 200000 peers rejected by the size cap", func(t *testing.T) {
		t.Parallel()

		var b strings.Builder
		fmt.Fprintf(&b, "[Interface]\nPrivateKey = %s\nAddress = 10.0.0.1/24\nDNS = 10.0.0.2\n", keys.privateB64)
		peer := fmt.Sprintf("[Peer]\nPublicKey = %s\nEndpoint = 127.0.0.1:51820\nAllowedIPs = 10.0.0.2/32\n", keys.publicB64)
		for range 200000 {
			b.WriteString(peer)
		}
		path := filepath.Join(t.TempDir(), "wg.conf")
		if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		_, err := LoadWireGuardConfig(path)
		if err == nil || !strings.Contains(err.Error(), "1 MiB") {
			t.Fatalf("LoadWireGuardConfig(200000 peers) error = %v, want size error", err)
		}
	})
}

func TestWGConfigEndpointHostsAndPermError(t *testing.T) {
	t.Parallel()

	cfg := &WGConfig{
		Peers: []WGPeer{
			{Endpoint: "vpn.example.com:51820"},
			{Endpoint: "[2001:db8::1]:51820"},
		},
	}
	if got, want := cfg.EndpointHosts(), []string{"vpn.example.com", "2001:db8::1"}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("EndpointHosts() = %v, want %v", got, want)
	}
	if got := (*WGConfig)(nil).EndpointHosts(); got != nil {
		t.Fatalf("nil EndpointHosts() = %v, want nil", got)
	}

	if runtime.GOOS != "windows" {
		keys := newWGTestKeys(t)
		path := filepath.Join(t.TempDir(), "wg.conf")
		if err := os.WriteFile(path, []byte(validWGConfigText(keys)), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		if err := os.Chmod(path, 0o644); err != nil { //nolint:gosec // G302: intentional loose mode to test rejection.
			t.Fatalf("chmod config: %v", err)
		}
		_, _, err := LoadWireGuardConfigMode(path)
		var permErr *ConfigPermissionError
		if !errors.As(err, &permErr) {
			t.Fatalf("LoadWireGuardConfigMode(0644) error = %v, want *ConfigPermissionError", err)
		}
	}
}

func TestWireGuardDialerProbeHandshake(t *testing.T) {
	t.Parallel()

	t.Run("live loopback peer completes handshake", func(t *testing.T) {
		t.Parallel()

		a, _, _, _, _ := newLoopbackTunnel(t)
		if a.TunnelLive() {
			t.Fatal("TunnelLive() = true before handshake, want false")
		}
		port, err := a.ListenPort()
		if err != nil || port == 0 {
			t.Fatalf("ListenPort() = (%d, %v), want non-zero port", port, err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		age, err := a.ProbeHandshake(ctx)
		if err != nil {
			t.Fatalf("ProbeHandshake() error = %v", err)
		}
		if age < 0 || age > 5*time.Second {
			t.Fatalf("ProbeHandshake() age = %s, want within 5s", age)
		}
		if !a.TunnelLive() {
			t.Fatal("TunnelLive() = false after ProbeHandshake, want true")
		}
	})

	t.Run("dead peer times out", func(t *testing.T) {
		t.Parallel()

		a, b, _, _, _ := newLoopbackTunnel(t)
		if err := b.Close(); err != nil {
			t.Fatalf("Close B: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		_, err := a.ProbeHandshake(ctx)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("ProbeHandshake() error = %v, want context.DeadlineExceeded", err)
		}
		if a.TunnelLive() {
			t.Fatal("TunnelLive() = true with dead peer, want false")
		}
	})
}
