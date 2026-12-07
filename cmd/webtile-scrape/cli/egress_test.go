package cli

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/webtile-oss/scrape/internal/egress"
)

type testWGKeys struct {
	privRaw [32]byte
	pubRaw  [32]byte
	privB64 string
	pubB64  string
	privHex string
	pubHex  string
}

func newCLITestWGKeys(t *testing.T) testWGKeys {
	t.Helper()
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	var out testWGKeys
	copy(out.privRaw[:], priv.Bytes())
	copy(out.pubRaw[:], priv.PublicKey().Bytes())
	out.privB64 = base64.StdEncoding.EncodeToString(out.privRaw[:])
	out.pubB64 = base64.StdEncoding.EncodeToString(out.pubRaw[:])
	out.privHex = hex.EncodeToString(out.privRaw[:])
	out.pubHex = hex.EncodeToString(out.pubRaw[:])
	return out
}

func writeCLITestWGConfig(t *testing.T, mode os.FileMode, clientKeys, peerKeys, pskKeys testWGKeys, endpoint string) string {
	t.Helper()
	content := fmt.Sprintf(`[Interface]
PrivateKey = %s
Address = 10.0.0.1/24
DNS = 10.0.0.2

[Peer]
PublicKey = %s
PresharedKey = %s
Endpoint = %s
AllowedIPs = 10.0.0.2/32
`, clientKeys.privB64, peerKeys.pubB64, pskKeys.privB64, endpoint)
	path := filepath.Join(t.TempDir(), "wg.conf")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write wg.conf: %v", err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod wg.conf: %v", err)
	}
	return path
}

func startPeerBDialer(t *testing.T, clientKeys, peerKeys, pskKeys testWGKeys) uint16 {
	t.Helper()
	wgConf := fmt.Sprintf(`[Interface]
PrivateKey = %s
Address = 10.0.0.2/24
DNS = 10.0.0.2

[Peer]
PublicKey = %s
PresharedKey = %s
Endpoint = 127.0.0.1:9
AllowedIPs = 10.0.0.1/32
`, peerKeys.privB64, clientKeys.pubB64, pskKeys.privB64)
	cfg, err := egress.ParseWireGuardConfig(strings.NewReader(wgConf))
	if err != nil {
		t.Fatalf("ParseWireGuardConfig peer B: %v", err)
	}
	d, err := egress.NewWireGuardDialer(context.Background(), cfg, nil)
	if err != nil {
		t.Fatalf("NewWireGuardDialer peer B: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	port, err := d.ListenPort()
	if err != nil {
		t.Fatalf("ListenPort peer B: %v", err)
	}
	return port
}

func unusedLoopbackEndpoint(t *testing.T) string {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen udp: %v", err)
	}
	addr := pc.LocalAddr().String()
	_ = pc.Close()
	return addr
}

func assertNoWGSecrets(t *testing.T, text string, keySets ...testWGKeys) {
	t.Helper()
	for _, k := range keySets {
		for _, secret := range []string{k.privB64, k.pubB64, k.privHex, k.pubHex} {
			if secret != "" && strings.Contains(text, secret) {
				t.Errorf("output leaked key material %q in %q", secret, text)
			}
		}
	}
}

func TestEgressDirectMode(t *testing.T) {
	t.Setenv("WEBTILE_SCRAPE_EGRESS", "wireguard")
	wgPath := filepath.Join(t.TempDir(), "wg.conf")

	for _, args := range [][]string{
		{"egress", "direct", "--wg-config", wgPath},
		{"egress", "status", "--egress", "direct", "--wg-config", wgPath},
	} {
		var stdout, stderr bytes.Buffer
		code := Execute(args, &stdout, &stderr)
		if code != exitOK {
			t.Fatalf("%v: exit code = %d, want 0 (stderr %q)", args, code, stderr.String())
		}
		out := stdout.String()
		for _, want := range []string{"mode: direct\n", "route: host network (no tunnel)\n", "config: " + wgPath + "\n"} {
			if !strings.Contains(out, want) {
				t.Errorf("%v: stdout %q missing %q", args, out, want)
			}
		}
		if stderr.Len() != 0 {
			t.Errorf("%v: stderr = %q, want empty", args, stderr.String())
		}
	}

	var stdout, stderr bytes.Buffer
	code := Execute([]string{"egress", "direct", "--json", "--wg-config", wgPath}, &stdout, &stderr)
	if code != exitOK {
		t.Fatalf("direct --json: exit code = %d, want 0 (stderr %q)", code, stderr.String())
	}
	var report egressStatusReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("direct --json: unmarshal %q: %v", stdout.String(), err)
	}
	if report.Mode != "direct" || report.Route != "host network (no tunnel)" || report.Config != wgPath {
		t.Fatalf("direct --json report = %+v", report)
	}
	if _, err := os.Stat(wgPath); !os.IsNotExist(err) {
		t.Fatalf("egress direct created or touched %s", wgPath)
	}
}

func TestEgressWireGuardLoopbackSuccessAndNoKeyLeak(t *testing.T) {
	t.Parallel()

	clientKeys := newCLITestWGKeys(t)
	peerKeys := newCLITestWGKeys(t)
	pskKeys := newCLITestWGKeys(t)
	portB := startPeerBDialer(t, clientKeys, peerKeys, pskKeys)
	wgPath := writeCLITestWGConfig(t, 0o600, clientKeys, peerKeys, pskKeys, fmt.Sprintf("127.0.0.1:%d", portB))

	t.Run("status text with --egress wireguard", func(t *testing.T) {
		t.Parallel()

		var stdout, stderr bytes.Buffer
		code := Execute([]string{"egress", "status", "--egress", "wireguard", "--wg-config", wgPath}, &stdout, &stderr)
		if code != exitOK {
			t.Fatalf("exit code = %d, want 0 (stdout %q, stderr %q)", code, stdout.String(), stderr.String())
		}
		out := stdout.String()
		for _, want := range []string{
			"mode: wireguard\n",
			"config: " + wgPath + "\n",
			"permissions: ok",
			"endpoint: 127.0.0.1\n",
			"handshake: ok (",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("stdout %q missing %q", out, want)
			}
		}
		assertNoWGSecrets(t, out+stderr.String(), clientKeys, peerKeys, pskKeys)
	})

	t.Run("egress wireguard json", func(t *testing.T) {
		t.Parallel()

		var stdout, stderr bytes.Buffer
		code := Execute([]string{"egress", "wireguard", "--json", "--wg-config", wgPath}, &stdout, &stderr)
		if code != exitOK {
			t.Fatalf("exit code = %d, want 0 (stdout %q, stderr %q)", code, stdout.String(), stderr.String())
		}
		var report egressStatusReport
		if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
			t.Fatalf("unmarshal %q: %v", stdout.String(), err)
		}
		if report.Mode != "wireguard" || report.Config != wgPath || !strings.HasPrefix(report.Permissions, "ok") ||
			report.Endpoint != "127.0.0.1" || !strings.HasPrefix(report.Handshake, "ok (") {
			t.Fatalf("unexpected JSON report: %+v", report)
		}
		assertNoWGSecrets(t, stdout.String()+stderr.String(), clientKeys, peerKeys, pskKeys)
	})
}

func TestEgressWireGuardDeadEndpointTimesOut(t *testing.T) {
	prev := egressProbeTimeout
	egressProbeTimeout = 150 * time.Millisecond
	t.Cleanup(func() { egressProbeTimeout = prev })

	clientKeys := newCLITestWGKeys(t)
	peerKeys := newCLITestWGKeys(t)
	pskKeys := newCLITestWGKeys(t)
	wgPath := writeCLITestWGConfig(t, 0o600, clientKeys, peerKeys, pskKeys, unusedLoopbackEndpoint(t))

	start := time.Now()
	var stdout, stderr bytes.Buffer
	code := Execute([]string{"egress", "wireguard", "--wg-config", wgPath}, &stdout, &stderr)
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("dead endpoint probe took %s, expected shortened timeout", elapsed)
	}
	if code != exitFailure {
		t.Fatalf("exit code = %d, want 1 (stdout %q, stderr %q)", code, stdout.String(), stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "handshake: none\n") || !strings.Contains(out, "endpoint: 127.0.0.1\n") {
		t.Fatalf("stdout = %q, want handshake: none and endpoint: 127.0.0.1", out)
	}
	assertNoWGSecrets(t, out+stderr.String(), clientKeys, peerKeys, pskKeys)

	stdout.Reset()
	stderr.Reset()
	code = Execute([]string{"egress", "wireguard", "--json", "--wg-config", wgPath}, &stdout, &stderr)
	if code != exitFailure {
		t.Fatalf("json dead endpoint exit code = %d, want 1", code)
	}
	var report egressStatusReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("unmarshal %q: %v", stdout.String(), err)
	}
	if report.Handshake != "none" || report.Endpoint != "127.0.0.1" {
		t.Fatalf("unexpected JSON report: %+v", report)
	}
	assertNoWGSecrets(t, stdout.String()+stderr.String(), clientKeys, peerKeys, pskKeys)
}

func TestEgressWireGuardBadConfigAndPermissions(t *testing.T) {
	t.Parallel()

	clientKeys := newCLITestWGKeys(t)
	peerKeys := newCLITestWGKeys(t)
	pskKeys := newCLITestWGKeys(t)

	badSyntaxPath := filepath.Join(t.TempDir(), "bad.conf")
	badContent := fmt.Sprintf("[Interface]\nPrivateKey = %s\nBogus = 1\n", clientKeys.privB64)
	if err := os.WriteFile(badSyntaxPath, []byte(badContent), 0o600); err != nil {
		t.Fatalf("write bad.conf: %v", err)
	}

	tests := []struct {
		name      string
		skipWin   bool
		setup     func(t *testing.T) string
		wantPerms string
		wantError bool
	}{
		{
			name:      "missing config file",
			setup:     func(t *testing.T) string { return filepath.Join(t.TempDir(), "missing.conf") },
			wantPerms: "fail (",
		},
		{
			name:    "loose 0644 permissions",
			skipWin: true,
			setup: func(t *testing.T) string {
				return writeCLITestWGConfig(t, 0o644, clientKeys, peerKeys, pskKeys, "127.0.0.1:51820")
			},
			wantPerms: "chmod 600",
		},
		{
			name:      "unparsable config syntax",
			setup:     func(_ *testing.T) string { return badSyntaxPath },
			wantPerms: "ok",
			wantError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if tt.skipWin && runtime.GOOS == "windows" {
				t.Skip("POSIX file modes are not enforced on windows")
			}
			path := tt.setup(t)

			var stdout, stderr bytes.Buffer
			code := Execute([]string{"egress", "wireguard", "--wg-config", path}, &stdout, &stderr)
			if code != exitFailure {
				t.Fatalf("exit code = %d, want 1 (stdout %q, stderr %q)", code, stdout.String(), stderr.String())
			}
			out := stdout.String()
			if !strings.Contains(out, "handshake: none\n") {
				t.Errorf("stdout %q missing handshake: none", out)
			}
			if !strings.Contains(out, tt.wantPerms) {
				t.Errorf("stdout %q missing %q", out, tt.wantPerms)
			}
			if tt.wantError && !strings.Contains(out, "error: ") {
				t.Errorf("stdout %q missing error line", out)
			}
			assertNoWGSecrets(t, out+stderr.String(), clientKeys, peerKeys, pskKeys)

			stdout.Reset()
			stderr.Reset()
			code = Execute([]string{"egress", "wireguard", "--json", "--wg-config", path}, &stdout, &stderr)
			if code != exitFailure {
				t.Fatalf("json exit code = %d, want 1", code)
			}
			var report egressStatusReport
			if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
				t.Fatalf("unmarshal %q: %v", stdout.String(), err)
			}
			if report.Handshake != "none" || !strings.Contains(report.Permissions, tt.wantPerms) {
				t.Fatalf("unexpected JSON report: %+v", report)
			}
			assertNoWGSecrets(t, stdout.String()+stderr.String(), clientKeys, peerKeys, pskKeys)
		})
	}
}

func TestEgressEnvAndUsageErrors(t *testing.T) {
	t.Run("WEBTILE_SCRAPE_EGRESS and WEBTILE_SCRAPE_WG_CONFIG used by status", func(t *testing.T) {
		clientKeys := newCLITestWGKeys(t)
		peerKeys := newCLITestWGKeys(t)
		pskKeys := newCLITestWGKeys(t)
		portB := startPeerBDialer(t, clientKeys, peerKeys, pskKeys)
		wgPath := writeCLITestWGConfig(t, 0o600, clientKeys, peerKeys, pskKeys, fmt.Sprintf("127.0.0.1:%d", portB))

		t.Setenv("WEBTILE_SCRAPE_EGRESS", "wireguard")
		t.Setenv("WEBTILE_SCRAPE_WG_CONFIG", wgPath)

		var stdout, stderr bytes.Buffer
		code := Execute([]string{"egress", "status"}, &stdout, &stderr)
		if code != exitOK {
			t.Fatalf("exit code = %d, want 0 (stdout %q, stderr %q)", code, stdout.String(), stderr.String())
		}
		if !strings.Contains(stdout.String(), "mode: wireguard\n") || !strings.Contains(stdout.String(), "handshake: ok (") {
			t.Fatalf("unexpected stdout: %q", stdout.String())
		}
	})

	usageCases := []struct {
		name string
		args []string
	}{
		{name: "no subcommand", args: []string{"egress"}},
		{name: "unknown subcommand", args: []string{"egress", "reset"}},
		{name: "extra positional arg", args: []string{"egress", "status", "extra"}},
		{name: "invalid --egress", args: []string{"egress", "status", "--egress", "socks5"}},
		{name: "wireguard with empty --wg-config", args: []string{"egress", "wireguard", "--wg-config", ""}},
		{name: "unknown flag", args: []string{"egress", "status", "--bogus"}},
	}
	for _, tc := range usageCases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := Execute(tc.args, &stdout, &stderr)
			if code != exitUsage {
				t.Fatalf("%v: exit code = %d, want 2 (stdout %q, stderr %q)", tc.args, code, stdout.String(), stderr.String())
			}
			if stdout.Len() != 0 {
				t.Errorf("%v: stdout = %q, want empty on usage error", tc.args, stdout.String())
			}
		})
	}

	var stdout, stderr bytes.Buffer
	if code := Execute([]string{"egress", "--help"}, &stdout, &stderr); code != exitOK {
		t.Fatalf("egress --help exit code = %d, want 0", code)
	}
}

func TestEgressWarnsOnStderrWhenDaemonHoldsWireGuardTunnel(t *testing.T) {
	const wantNote = "webtile-scrape: note: a daemon already holds a tunnel with this key; the probe can disturb it for one handshake interval\n"

	prevDaemonProbe := egressDaemonProbe
	t.Cleanup(func() { egressDaemonProbe = prevDaemonProbe })

	clientKeys := newCLITestWGKeys(t)
	peerKeys := newCLITestWGKeys(t)
	pskKeys := newCLITestWGKeys(t)
	portB := startPeerBDialer(t, clientKeys, peerKeys, pskKeys)
	wgPath := writeCLITestWGConfig(t, 0o600, clientKeys, peerKeys, pskKeys, fmt.Sprintf("127.0.0.1:%d", portB))

	t.Run("wireguard daemon running emits stderr note without breaking json or exit code", func(t *testing.T) {
		egressDaemonProbe = func() (daemonAnswer, bool) {
			return daemonAnswer{version: "1.0", where: "fake.sock", egressMode: "wireguard"}, true
		}
		for _, args := range [][]string{
			{"egress", "wireguard", "--json", "--wg-config", wgPath},
			{"egress", "status", "--egress", "wireguard", "--json", "--wg-config", wgPath},
		} {
			var stdout, stderr bytes.Buffer
			code := Execute(args, &stdout, &stderr)
			if code != exitOK {
				t.Fatalf("%v: exit code = %d, want 0 (stderr %q)", args, code, stderr.String())
			}
			if stderr.String() != wantNote {
				t.Fatalf("%v: stderr = %q, want %q", args, stderr.String(), wantNote)
			}
			var report egressStatusReport
			if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
				t.Fatalf("%v: stdout %q is not valid JSON: %v", args, stdout.String(), err)
			}
			if report.Mode != "wireguard" || !strings.HasPrefix(report.Handshake, "ok (") {
				t.Fatalf("%v: unexpected report %+v", args, report)
			}
		}
	})

	t.Run("direct mode does not emit wireguard daemon note", func(t *testing.T) {
		egressDaemonProbe = func() (daemonAnswer, bool) {
			return daemonAnswer{version: "1.0", where: "fake.sock", egressMode: "wireguard"}, true
		}
		var stdout, stderr bytes.Buffer
		code := Execute([]string{"egress", "direct", "--wg-config", wgPath}, &stdout, &stderr)
		if code != exitOK {
			t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("stderr = %q, want empty in direct mode", stderr.String())
		}
	})

	t.Run("direct daemon running does not emit wireguard daemon note", func(t *testing.T) {
		egressDaemonProbe = func() (daemonAnswer, bool) {
			return daemonAnswer{version: "1.0", where: "fake.sock", egressMode: "direct"}, true
		}
		var stdout, stderr bytes.Buffer
		code := Execute([]string{"egress", "wireguard", "--wg-config", wgPath}, &stdout, &stderr)
		if code != exitOK {
			t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("stderr = %q, want empty when daemon runs direct", stderr.String())
		}
	})
}
