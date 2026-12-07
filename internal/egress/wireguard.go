package egress

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/webtile-oss/scrape/internal/rcerr"
	wgconn "golang.zx2c4.com/wireguard/conn"
	wgdevice "golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun/netstack"
)

// wgKeySize is the length in bytes of WireGuard private, public and preshared keys.
const wgKeySize = 32

// defaultWireGuardMTU is the interface MTU used when the [Interface] section has no MTU key.
const defaultWireGuardMTU = 1420

// wgMinMTU and wgMaxMTU bound the interface MTU that a configuration may set.
const (
	wgMinMTU = 576
	wgMaxMTU = 65455
)

// wgIPv6MinMTU is the smallest MTU allowed when the interface has an IPv6 address.
const wgIPv6MinMTU = 1280

// maxWireGuardConfigBytes caps the size of a configuration file. A realistic file is a few hundred bytes.
const maxWireGuardConfigBytes = 1 << 20

// wgEndpointLookupTimeout bounds the single DNS lookup made for each hostname endpoint.
const wgEndpointLookupTimeout = 10 * time.Second

// wgHandshakeMaxAge is how old a peer's last handshake may be before the tunnel counts as down.
const wgHandshakeMaxAge = 180 * time.Second

// wgUTF8BOM is the byte order mark that is stripped from the first line of a configuration.
const wgUTF8BOM = "\uFEFF"

// wgRedacted is the text that every formatting path of wgKey prints instead of the key.
const wgRedacted = "(redacted)"

// wgKey holds the bytes of a WireGuard key. The bytes are unexported, and every formatting and logging
// path prints wgRedacted, so fmt, encoding/json and slog output never contains key material.
type wgKey struct {
	b [wgKeySize]byte
}

// String returns the redacted placeholder.
func (wgKey) String() string { return wgRedacted }

// GoString returns the redacted placeholder for %#v.
func (wgKey) GoString() string { return wgRedacted }

// Format writes the redacted placeholder for every verb.
func (wgKey) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, wgRedacted) }

// LogValue returns the redacted placeholder for slog.
func (wgKey) LogValue() slog.Value { return slog.StringValue(wgRedacted) }

// uapiHex returns the key as hex, the form that the WireGuard UAPI expects.
func (k wgKey) uapiHex() string { return hex.EncodeToString(k.b[:]) }

// WGConfig is a parsed wg-quick style WireGuard configuration.
type WGConfig struct {
	// PrivateKey is the interface private key.
	PrivateKey wgKey
	// Addresses are the interface addresses assigned inside the tunnel.
	Addresses []netip.Prefix
	// DNS lists the tunnel DNS servers used for hostname lookups.
	DNS []netip.Addr
	// MTU is the interface MTU.
	MTU int
	// Peers holds every [Peer] section, in file order.
	Peers []WGPeer
}

// WGPeer is one [Peer] section of a WireGuard configuration.
type WGPeer struct {
	// PublicKey is the peer public key.
	PublicKey wgKey
	// PresharedKey is the optional peer preshared key; nil when absent.
	PresharedKey *wgKey
	// Endpoint is the peer address as host:port. The host is an IP literal or a name resolved once by NewWireGuardDialer.
	Endpoint string
	// AllowedIPs are the prefixes routed to this peer.
	AllowedIPs []netip.Prefix
	// PersistentKeepalive is the keepalive interval in seconds; 0 disables keepalives.
	PersistentKeepalive uint16
}

// wgSectionKind identifies the configuration section that the parser is reading.
type wgSectionKind int

const (
	wgNoSection wgSectionKind = iota
	wgInterfaceSection
	wgPeerSection
)

// wgRepeatableKeys are the keys that may appear more than once in a section. Their values are merged in file order.
var wgRepeatableKeys = map[string]bool{
	"address":    true,
	"dns":        true,
	"allowedips": true,
}

// wgParser accumulates the sections of one configuration file while it is read line by line.
type wgParser struct {
	cfg          WGConfig
	kind         wgSectionKind
	sectionLine  int
	seen         map[string]bool
	peer         WGPeer
	haveIface    bool
	peerSections int
}

// ParseWireGuardConfig reads a standard wg-quick style WireGuard configuration from r.
//
// The [Interface] section requires PrivateKey, Address and DNS, and MTU is optional. Each [Peer] section
// requires PublicKey, Endpoint and AllowedIPs; PresharedKey and PersistentKeepalive are optional.
// Address, DNS and AllowedIPs may repeat, and their values are merged in file order. MTU must be from 576
// to 65455, and at least 1280 when an Address is IPv6. A leading UTF-8 byte order mark is ignored.
// Blank lines and # comments are ignored. Unknown or other duplicate keys are errors. Error messages never
// contain key material or the value of a key field.
func ParseWireGuardConfig(r io.Reader) (*WGConfig, error) {
	p := &wgParser{cfg: WGConfig{MTU: defaultWireGuardMTU}}
	scanner := bufio.NewScanner(r)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		text := scanner.Text()
		if lineNo == 1 {
			text = strings.TrimPrefix(text, wgUTF8BOM)
		}
		if i := strings.IndexByte(text, '#'); i >= 0 {
			text = text[:i]
		}
		text = strings.TrimSpace(text)
		if text == "" {
			continue
		}
		if strings.HasPrefix(text, "[") {
			if err := p.startSection(lineNo, text); err != nil {
				return nil, err
			}
			continue
		}
		key, value, ok := strings.Cut(text, "=")
		if !ok {
			return nil, fmt.Errorf("wireguard config line %d: expected key = value", lineNo)
		}
		if err := p.setKey(lineNo, strings.TrimSpace(key), strings.TrimSpace(value)); err != nil {
			return nil, err
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read wireguard config: %w", err)
	}
	if err := p.finishSection(); err != nil {
		return nil, err
	}
	if !p.haveIface {
		return nil, errors.New("wireguard config has no [Interface] section")
	}
	if p.peerSections == 0 {
		return nil, errors.New("wireguard config has no [Peer] section")
	}
	return &p.cfg, nil
}

// startSection finishes the current section and opens the section named by header.
func (p *wgParser) startSection(lineNo int, header string) error {
	if err := p.finishSection(); err != nil {
		return err
	}
	name, ok := strings.CutSuffix(header, "]")
	if !ok {
		return fmt.Errorf("wireguard config line %d: unterminated section header", lineNo)
	}
	name = strings.TrimSpace(strings.TrimPrefix(name, "["))
	switch {
	case strings.EqualFold(name, "Interface"):
		if p.haveIface {
			return fmt.Errorf("wireguard config line %d: duplicate [Interface] section", lineNo)
		}
		p.haveIface = true
		p.kind = wgInterfaceSection
	case strings.EqualFold(name, "Peer"):
		p.peerSections++
		p.kind = wgPeerSection
		p.peer = WGPeer{}
	default:
		return fmt.Errorf("wireguard config line %d: unknown section", lineNo)
	}
	p.sectionLine = lineNo
	p.seen = make(map[string]bool)
	return nil
}

// setKey stores one key = value pair in the current section.
func (p *wgParser) setKey(lineNo int, key, value string) error {
	if p.kind == wgNoSection {
		return fmt.Errorf("wireguard config line %d: key outside a section", lineNo)
	}
	canonical := strings.ToLower(key)
	if p.seen[canonical] && !wgRepeatableKeys[canonical] {
		return fmt.Errorf("wireguard config line %d: duplicate key %s", lineNo, key)
	}
	p.seen[canonical] = true

	if p.kind == wgInterfaceSection {
		return p.setInterfaceKey(lineNo, canonical, key, value)
	}
	return p.setPeerKey(lineNo, canonical, key, value)
}

// setInterfaceKey stores one key of the [Interface] section.
func (p *wgParser) setInterfaceKey(lineNo int, canonical, key, value string) error {
	switch canonical {
	case "privatekey":
		k, err := decodeWGKey(value)
		if err != nil {
			return fmt.Errorf("wireguard config line %d: %s: %w", lineNo, key, err)
		}
		p.cfg.PrivateKey = k
	case "address":
		prefixes, err := parseWGPrefixes(value)
		if err != nil {
			return fmt.Errorf("wireguard config line %d: %s: %w", lineNo, key, err)
		}
		p.cfg.Addresses = append(p.cfg.Addresses, prefixes...)
	case "dns":
		addrs, err := parseWGAddrs(value)
		if err != nil {
			return fmt.Errorf("wireguard config line %d: %s: %w", lineNo, key, err)
		}
		p.cfg.DNS = append(p.cfg.DNS, addrs...)
	case "mtu":
		mtu, err := strconv.Atoi(value)
		if err != nil || mtu < wgMinMTU || mtu > wgMaxMTU {
			return fmt.Errorf("wireguard config line %d: %s must be an integer from %d to %d", lineNo, key, wgMinMTU, wgMaxMTU)
		}
		p.cfg.MTU = mtu
	default:
		return fmt.Errorf("wireguard config line %d: unknown [Interface] key", lineNo)
	}
	return nil
}

// setPeerKey stores one key of the current [Peer] section.
func (p *wgParser) setPeerKey(lineNo int, canonical, key, value string) error {
	switch canonical {
	case "publickey":
		k, err := decodeWGKey(value)
		if err != nil {
			return fmt.Errorf("wireguard config line %d: %s: %w", lineNo, key, err)
		}
		p.peer.PublicKey = k
	case "presharedkey":
		k, err := decodeWGKey(value)
		if err != nil {
			return fmt.Errorf("wireguard config line %d: %s: %w", lineNo, key, err)
		}
		p.peer.PresharedKey = &k
	case "endpoint":
		if err := validateWGEndpoint(value); err != nil {
			return fmt.Errorf("wireguard config line %d: %s: %w", lineNo, key, err)
		}
		p.peer.Endpoint = value
	case "allowedips":
		prefixes, err := parseWGPrefixes(value)
		if err != nil {
			return fmt.Errorf("wireguard config line %d: %s: %w", lineNo, key, err)
		}
		p.peer.AllowedIPs = append(p.peer.AllowedIPs, prefixes...)
	case "persistentkeepalive":
		secs, err := strconv.ParseUint(value, 10, 16)
		if err != nil {
			return fmt.Errorf("wireguard config line %d: %s must be an integer from 0 to 65535", lineNo, key)
		}
		p.peer.PersistentKeepalive = uint16(secs)
	default:
		return fmt.Errorf("wireguard config line %d: unknown [Peer] key", lineNo)
	}
	return nil
}

// finishSection checks that the section just read has its required keys and stores a completed peer.
func (p *wgParser) finishSection() error {
	switch p.kind {
	case wgInterfaceSection:
		for _, required := range []string{"privatekey", "address", "dns"} {
			if !p.seen[required] {
				return fmt.Errorf("wireguard config [Interface] at line %d is missing %s", p.sectionLine, wgKeyName(required))
			}
		}
		if p.cfg.MTU < wgIPv6MinMTU && wgHasIPv6(p.cfg.Addresses) {
			return fmt.Errorf("wireguard config [Interface] at line %d: MTU must be at least %d when an Address is IPv6", p.sectionLine, wgIPv6MinMTU)
		}
	case wgPeerSection:
		for _, required := range []string{"publickey", "endpoint", "allowedips"} {
			if !p.seen[required] {
				return fmt.Errorf("wireguard config [Peer] at line %d is missing %s", p.sectionLine, wgKeyName(required))
			}
		}
		p.cfg.Peers = append(p.cfg.Peers, p.peer)
	}
	p.kind = wgNoSection
	return nil
}

// wgHasIPv6 reports whether any prefix in prefixes has an IPv6 address.
func wgHasIPv6(prefixes []netip.Prefix) bool {
	for _, prefix := range prefixes {
		if prefix.Addr().Is6() {
			return true
		}
	}
	return false
}

// wgKeyName returns the configuration spelling of a lower-case key name.
func wgKeyName(canonical string) string {
	names := map[string]string{
		"privatekey": "PrivateKey",
		"address":    "Address",
		"dns":        "DNS",
		"publickey":  "PublicKey",
		"endpoint":   "Endpoint",
		"allowedips": "AllowedIPs",
	}
	return names[canonical]
}

// decodeWGKey decodes a base64 WireGuard key and checks that it is 32 bytes long.
// The returned error never includes the input.
func decodeWGKey(value string) (wgKey, error) {
	var key wgKey
	raw, err := base64.StdEncoding.DecodeString(value)
	if err != nil {
		return key, errors.New("invalid base64 key")
	}
	if len(raw) != wgKeySize {
		return key, fmt.Errorf("key must decode to %d bytes", wgKeySize)
	}
	copy(key.b[:], raw)
	return key, nil
}

// parseWGPrefixes parses a comma-separated list of CIDR prefixes.
// The returned error never includes the input.
func parseWGPrefixes(value string) ([]netip.Prefix, error) {
	var prefixes []netip.Prefix
	for _, item := range strings.Split(value, ",") {
		prefix, err := netip.ParsePrefix(strings.TrimSpace(item))
		if err != nil {
			return nil, errors.New("invalid CIDR list")
		}
		prefixes = append(prefixes, prefix)
	}
	return prefixes, nil
}

// parseWGAddrs parses a comma-separated list of IP addresses.
// The returned error never includes the input.
func parseWGAddrs(value string) ([]netip.Addr, error) {
	var addrs []netip.Addr
	for _, item := range strings.Split(value, ",") {
		addr, err := netip.ParseAddr(strings.TrimSpace(item))
		if err != nil {
			return nil, errors.New("invalid IP address list")
		}
		addrs = append(addrs, addr)
	}
	return addrs, nil
}

// validateWGEndpoint checks that value is host:port with a numeric port from 1 to 65535.
// The returned error never includes the input.
func validateWGEndpoint(value string) error {
	host, port, err := net.SplitHostPort(value)
	if err != nil || host == "" {
		return errors.New("endpoint must be host:port")
	}
	portNum, err := strconv.ParseUint(port, 10, 16)
	if err != nil || portNum == 0 {
		return errors.New("endpoint port must be from 1 to 65535")
	}
	return nil
}

// ConfigPermissionError reports that a WireGuard configuration file failed the regular-file,
// permission-mode, or ownership checks. Error messages never contain key material.
type ConfigPermissionError struct {
	Path string
	Err  error
}

// Error returns the underlying permission or file-shape error message.
func (e *ConfigPermissionError) Error() string { return e.Err.Error() }

// Unwrap returns the wrapped error.
func (e *ConfigPermissionError) Unwrap() error { return e.Err }

// EndpointHosts returns the host portion (name or IP literal, never keys or ports) of each peer endpoint.
func (c *WGConfig) EndpointHosts() []string {
	if c == nil {
		return nil
	}
	hosts := make([]string, 0, len(c.Peers))
	for _, p := range c.Peers {
		host, _, err := net.SplitHostPort(p.Endpoint)
		if err != nil {
			hosts = append(hosts, p.Endpoint)
			continue
		}
		hosts = append(hosts, host)
	}
	return hosts
}

// LoadWireGuardConfig reads and parses the WireGuard configuration file at path.
//
// The path is opened once and every check runs on that handle. The file must be a regular file of at most
// 1 MiB. On Unix systems it must not grant any group or other permission bits, the error asks for chmod 600,
// and it must be owned by the current user. The file contents are never included in errors.
func LoadWireGuardConfig(path string) (*WGConfig, error) {
	cfg, _, err := LoadWireGuardConfigMode(path)
	return cfg, err
}

// LoadWireGuardConfigMode behaves like LoadWireGuardConfig and also returns the verified file mode.
func LoadWireGuardConfigMode(path string) (*WGConfig, os.FileMode, error) {
	// O_NONBLOCK stops opening a FIFO from waiting for a writer; the regular-file check below rejects it.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0) //nolint:gosec // path is the operator-chosen WireGuard config file.
	if err != nil {
		return nil, 0, fmt.Errorf("open wireguard config: %w", err)
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, 0, fmt.Errorf("stat wireguard config: %w", err)
	}
	mode := info.Mode()
	if !mode.IsRegular() {
		return nil, mode, &ConfigPermissionError{
			Path: path,
			Err:  fmt.Errorf("wireguard config %s must be a regular file", path),
		}
	}
	if runtime.GOOS != "windows" && mode&0o077 != 0 {
		return nil, mode, &ConfigPermissionError{
			Path: path,
			Err:  fmt.Errorf("wireguard config %s must be chmod 600, found mode %04o", path, mode.Perm()),
		}
	}
	if err := checkWGFileOwner(info); err != nil {
		return nil, mode, &ConfigPermissionError{
			Path: path,
			Err:  fmt.Errorf("wireguard config %s: %w", path, err),
		}
	}

	data, err := io.ReadAll(io.LimitReader(f, maxWireGuardConfigBytes+1))
	if err != nil {
		return nil, mode, fmt.Errorf("read wireguard config %s: %w", path, err)
	}
	if len(data) > maxWireGuardConfigBytes {
		return nil, mode, fmt.Errorf("wireguard config %s exceeds 1 MiB", path)
	}

	cfg, err := ParseWireGuardConfig(bytes.NewReader(data))
	if err != nil {
		return nil, mode, fmt.Errorf("load wireguard config %s: %w", path, err)
	}
	return cfg, mode, nil
}

// WireGuardDialer dials TCP connections and resolves names through a userspace WireGuard tunnel.
//
// It has no fallback to the host network: when the tunnel cannot carry a request, the request fails.
type WireGuardDialer struct {
	device *wgdevice.Device
	tnet   *netstack.Net
	// ipcGet reads the device state for tunnelError. NewWireGuardDialer sets it to device.IpcGet;
	// tests replace it to simulate a device whose state cannot be read.
	ipcGet    func() (string, error)
	closeOnce sync.Once
}

// Compile-time check that WireGuardDialer satisfies Dialer.
var _ Dialer = (*WireGuardDialer)(nil)

// NewWireGuardDialer starts a userspace WireGuard device for cfg with an in-memory netstack TUN.
//
// Each endpoint host name is resolved once here, outside the tunnel, with net.DefaultResolver under a
// 10 s bound derived from ctx. The first IPv4 address is used, else the first address returned. IP literal
// endpoints are used as given. Device logs are routed to logger at debug level; key material is never logged.
// A nil logger discards logs.
func NewWireGuardDialer(ctx context.Context, cfg *WGConfig, logger *slog.Logger) (*WireGuardDialer, error) {
	if cfg == nil {
		return nil, errors.New("wireguard config is nil")
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	uapi, err := wireGuardUAPI(ctx, cfg)
	if err != nil {
		return nil, err
	}

	localAddrs := make([]netip.Addr, 0, len(cfg.Addresses))
	for _, prefix := range cfg.Addresses {
		localAddrs = append(localAddrs, prefix.Addr())
	}
	tunDev, tnet, err := netstack.CreateNetTUN(localAddrs, cfg.DNS, cfg.MTU)
	if err != nil {
		return nil, fmt.Errorf("create netstack tun: %w", err)
	}

	dev := wgdevice.NewDevice(tunDev, wgconn.NewDefaultBind(), wireGuardDeviceLogger(ctx, logger))
	if err := dev.IpcSet(uapi); err != nil {
		dev.Close()
		return nil, fmt.Errorf("configure wireguard device: %w", err)
	}
	if err := dev.Up(); err != nil {
		dev.Close()
		return nil, fmt.Errorf("bring up wireguard device: %w", err)
	}
	return &WireGuardDialer{device: dev, tnet: tnet, ipcGet: dev.IpcGet}, nil
}

// wireGuardUAPI renders cfg in the WireGuard UAPI set format, resolving peer endpoint host names with ctx.
func wireGuardUAPI(ctx context.Context, cfg *WGConfig) (string, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "private_key=%s\n", cfg.PrivateKey.uapiHex())
	for i, peer := range cfg.Peers {
		endpoint, err := resolveWGEndpoint(ctx, peer.Endpoint)
		if err != nil {
			return "", fmt.Errorf("resolve wireguard peer %d endpoint: %w", i+1, err)
		}
		fmt.Fprintf(&b, "public_key=%s\n", peer.PublicKey.uapiHex())
		if peer.PresharedKey != nil {
			fmt.Fprintf(&b, "preshared_key=%s\n", peer.PresharedKey.uapiHex())
		}
		fmt.Fprintf(&b, "endpoint=%s\n", endpoint)
		fmt.Fprintf(&b, "persistent_keepalive_interval=%d\n", peer.PersistentKeepalive)
		for _, prefix := range peer.AllowedIPs {
			fmt.Fprintf(&b, "allowed_ip=%s\n", prefix.String())
		}
	}
	return b.String(), nil
}

// resolveWGEndpoint turns a host:port endpoint into an IP:port string. A host name is resolved once,
// outside the tunnel, which is the only way the device can reach its own peer.
func resolveWGEndpoint(ctx context.Context, endpoint string) (string, error) {
	return resolveWGEndpointWith(ctx, endpoint, net.DefaultResolver.LookupNetIP)
}

// resolveWGEndpointWith is resolveWGEndpoint with the host lookup injected, so tests can control the lookup.
// lookup must match net.Resolver.LookupNetIP.
func resolveWGEndpointWith(ctx context.Context, endpoint string, lookup func(ctx context.Context, network, host string) ([]netip.Addr, error)) (string, error) {
	host, port, err := net.SplitHostPort(endpoint)
	if err != nil {
		return "", errors.New("endpoint must be host:port")
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		lookupCtx, cancel := context.WithTimeout(ctx, wgEndpointLookupTimeout)
		defer cancel()
		addrs, lookupErr := lookup(lookupCtx, "ip", host)
		if lookupErr != nil {
			return "", fmt.Errorf("resolve endpoint host: %w", lookupErr)
		}
		if len(addrs) == 0 {
			return "", errors.New("endpoint host has no addresses")
		}
		addr = pickWGEndpointAddr(addrs)
	}
	portNum, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		return "", errors.New("endpoint port must be from 1 to 65535")
	}
	return netip.AddrPortFrom(addr, uint16(portNum)).String(), nil
}

// pickWGEndpointAddr returns the first IPv4 address in addrs, or the first address when there is none.
// addrs must not be empty.
func pickWGEndpointAddr(addrs []netip.Addr) netip.Addr {
	for _, addr := range addrs {
		if addr.Is4() {
			return addr
		}
	}
	return addrs[0]
}

// wireGuardDeviceLogger routes wireguard-go log lines to logger at debug level.
func wireGuardDeviceLogger(ctx context.Context, logger *slog.Logger) *wgdevice.Logger {
	logf := func(format string, args ...any) {
		if !logger.Enabled(ctx, slog.LevelDebug) {
			return
		}
		logger.Debug(strings.TrimSpace(fmt.Sprintf(format, args...)), "source", "wireguard")
	}
	return &wgdevice.Logger{Verbosef: logf, Errorf: logf}
}

// DialContext opens a TCP connection to addr through the tunnel.
//
// Failures are classified by tunnelError: a cancelled caller gets the context error, a live tunnel reports
// the destination failure as an ordinary error, and a tunnel that is down is rcerr EGRESS_UNAVAILABLE.
func (d *WireGuardDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	conn, err := d.tnet.DialContext(ctx, network, addr)
	if err != nil {
		return nil, d.tunnelError(ctx, "dial through wireguard tunnel", err)
	}
	return conn, nil
}

// LookupNetIP resolves host through the tunnel DNS servers. IP literals are returned without a lookup.
//
// network must be "ip", "ip4" or "ip6" and filters the result. Lookup failures follow the same rules as DialContext.
func (d *WireGuardDialer) LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	var addrs []netip.Addr
	if literal, err := netip.ParseAddr(host); err == nil {
		addrs = []netip.Addr{literal}
	} else {
		names, lookupErr := d.tnet.LookupContextHost(ctx, host)
		if lookupErr != nil {
			return nil, d.tunnelError(ctx, "resolve through wireguard tunnel", lookupErr)
		}
		for _, name := range names {
			addr, parseErr := netip.ParseAddr(name)
			if parseErr != nil {
				return nil, fmt.Errorf("resolve through wireguard tunnel: unexpected answer %q", name)
			}
			addrs = append(addrs, addr)
		}
	}
	return filterNetwork(network, addrs)
}

// filterNetwork keeps the addresses that belong to network, which must be "ip", "ip4" or "ip6".
func filterNetwork(network string, addrs []netip.Addr) ([]netip.Addr, error) {
	switch network {
	case "ip":
		return addrs, nil
	case "ip4", "ip6":
		var kept []netip.Addr
		for _, addr := range addrs {
			if (network == "ip4") == addr.Is4() {
				kept = append(kept, addr)
			}
		}
		return kept, nil
	default:
		return nil, fmt.Errorf("unsupported network %q", network)
	}
}

// tunnelError classifies a failed tunnel operation op with cause err.
//
// A cancelled caller context is returned as the context error without reading the device. For every other
// failure the device state is read. When the state can be read and the tunnel is live (wgTunnelLive), the
// failure is the destination's: an expired deadline is returned as the context error and any other cause as
// an ordinary error, so that it is not reported as an egress outage. When the state cannot be read or the
// tunnel is not live, the failure is rcerr EGRESS_UNAVAILABLE wrapping err, so that callers never fall back
// to the host network.
func (d *WireGuardDialer) tunnelError(ctx context.Context, op string, err error) error {
	ctxErr := ctx.Err()
	if errors.Is(ctxErr, context.Canceled) {
		return fmt.Errorf("%s: %w", op, ctxErr)
	}
	state, stateErr := d.ipcGet()
	if stateErr != nil || !wgTunnelLive(state, time.Now()) {
		return rcerr.Wrap(rcerr.CodeEgressUnavailable, op+" failed", err)
	}
	if ctxErr != nil {
		return fmt.Errorf("%s: %w", op, ctxErr)
	}
	return fmt.Errorf("%s: %w", op, err)
}

// wgTunnelLive reports whether the UAPI state from IpcGet records a completed handshake with at least one
// peer that is no older than wgHandshakeMaxAge at now. A peer whose last handshake time is 0 never completed one.
func wgTunnelLive(state string, now time.Time) bool {
	_, ok := wgLatestHandshake(state, now)
	return ok
}

// wgLatestHandshake returns the age of the most recent peer handshake in state that is no older than
// wgHandshakeMaxAge at now, or (0, false) when none exists.
func wgLatestHandshake(state string, now time.Time) (time.Duration, bool) {
	var (
		best    time.Duration
		found   bool
		haveSec bool
		secs    int64
		nsecs   int64
	)
	flush := func() {
		if !haveSec {
			return
		}
		haveSec = false
		if secs <= 0 {
			return
		}
		age := now.Sub(time.Unix(secs, nsecs))
		if age < 0 {
			age = 0
		}
		if age <= wgHandshakeMaxAge && (!found || age < best) {
			best = age
			found = true
		}
	}
	for _, line := range strings.Split(state, "\n") {
		switch {
		case strings.HasPrefix(line, "public_key="):
			flush()
			nsecs = 0
		case strings.HasPrefix(line, "last_handshake_time_sec="):
			flush()
			nsecs = 0
			val, _ := strings.CutPrefix(line, "last_handshake_time_sec=")
			parsed, err := strconv.ParseInt(val, 10, 64)
			if err == nil {
				secs = parsed
				haveSec = true
			}
		case strings.HasPrefix(line, "last_handshake_time_nsec="):
			val, _ := strings.CutPrefix(line, "last_handshake_time_nsec=")
			if parsed, err := strconv.ParseInt(val, 10, 64); err == nil && parsed >= 0 && parsed < int64(time.Second) {
				nsecs = parsed
			}
		}
	}
	flush()
	return best, found
}

// wgZeroKeepalivePeers returns the hex public keys of peers in UAPI state whose persistent keepalive is 0.
func wgZeroKeepalivePeers(state string) []string {
	var (
		peers []string
		pub   string
	)
	for _, line := range strings.Split(state, "\n") {
		if value, ok := strings.CutPrefix(line, "public_key="); ok {
			pub = value
			continue
		}
		if value, ok := strings.CutPrefix(line, "persistent_keepalive_interval="); ok && value == "0" && pub != "" {
			peers = append(peers, pub)
		}
	}
	return peers
}

// HandshakeAge returns the age of the most recent live peer handshake (within wgHandshakeMaxAge),
// or (0, false) when the device state is unreadable or no peer has a recent handshake.
func (d *WireGuardDialer) HandshakeAge() (time.Duration, bool) {
	state, err := d.ipcGet()
	if err != nil {
		return 0, false
	}
	return wgLatestHandshake(state, time.Now())
}

// TunnelLive reports whether at least one peer has completed a handshake within wgHandshakeMaxAge.
func (d *WireGuardDialer) TunnelLive() bool {
	_, ok := d.HandshakeAge()
	return ok
}

// ListenPort returns the local UDP port bound by the WireGuard device.
func (d *WireGuardDialer) ListenPort() (uint16, error) {
	state, err := d.ipcGet()
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(state, "\n") {
		if value, ok := strings.CutPrefix(line, "listen_port="); ok {
			port, err := strconv.ParseUint(value, 10, 16)
			if err != nil {
				return 0, fmt.Errorf("parse listen_port: %w", err)
			}
			return uint16(port), nil
		}
	}
	return 0, errors.New("wireguard device has no listen_port")
}

// ProbeHandshake waits for a live peer handshake until one completes or ctx ends.
// For peers configured with PersistentKeepalive=0, it temporarily enables a 1 s keepalive so
// handshake initiation starts without application traffic, then restores 0 on return.
func (d *WireGuardDialer) ProbeHandshake(ctx context.Context) (time.Duration, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if age, ok := d.HandshakeAge(); ok {
		return age, nil
	}
	if d.device != nil {
		state, err := d.ipcGet()
		if err != nil {
			return 0, err
		}
		if zeroPeers := wgZeroKeepalivePeers(state); len(zeroPeers) > 0 {
			var enable, restore strings.Builder
			for _, pub := range zeroPeers {
				fmt.Fprintf(&enable, "public_key=%s\npersistent_keepalive_interval=1\n", pub)
				fmt.Fprintf(&restore, "public_key=%s\npersistent_keepalive_interval=0\n", pub)
			}
			if err := d.device.IpcSet(enable.String()); err == nil {
				defer func() { _ = d.device.IpcSet(restore.String()) }()
			}
		}
	}

	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-ticker.C:
			if age, ok := d.HandshakeAge(); ok {
				return age, nil
			}
		}
	}
}

// Close stops the WireGuard device and closes the netstack TUN. Calls after the first are no-ops.
func (d *WireGuardDialer) Close() error {
	d.closeOnce.Do(func() {
		// Bring the device down before closing it: wireguard-go's Device.Close closes the TUN
		// (netTun.incomingPacket) before downLocked stops peers, so a running RoutineSequentialReceiver
		// can still call netTun.WriteNotify (e.g. gVisor replyWithReset) on the closed channel.
		// Down closes the bind and joins all peer goroutines while the TUN is still draining.
		_ = d.device.Down()
		d.device.Close()
	})
	return nil
}
