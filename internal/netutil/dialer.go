package netutil

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"time"

	"github.com/webtile-oss/scrape/internal/rcerr"
)

// ContextDialer dials a network address and honors context cancellation.
type ContextDialer interface {
	DialContext(ctx context.Context, network, addr string) (net.Conn, error)
}

// Resolver looks up the IP addresses of a host. *net.Resolver satisfies it.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// defaultAttemptTimeout bounds each dial attempt so slow or VPN links do not fail falsely.
const defaultAttemptTimeout = 2 * time.Second

// PinnedDialer resolves a host once per DialContext call, validates every address,
// and dials the validated IP literal. It never dials a hostname.
type PinnedDialer struct {
	// Resolver performs the single DNS lookup for each dial.
	Resolver Resolver
	// Base dials the validated IP literal.
	Base ContextDialer
	// AllowPrivate disables the blocked-address and blocked-hostname checks.
	AllowPrivate bool
	// AttemptTimeout bounds each individual dial attempt. Zero or negative means 2 s.
	AttemptTimeout time.Duration
}

// NewPinnedDialer returns a PinnedDialer with the default per-attempt timeout.
func NewPinnedDialer(resolver Resolver, base ContextDialer, allowPrivate bool) *PinnedDialer {
	return &PinnedDialer{
		Resolver:       resolver,
		Base:           base,
		AllowPrivate:   allowPrivate,
		AttemptTimeout: defaultAttemptTimeout,
	}
}

// DialContext connects to addr over network after the SSRF checks.
//
// It rejects the whole connection with SSRF_BLOCKED when any resolved address is non-public
// unless AllowPrivate is set. Addresses are dialed in resolver order until one succeeds.
func (d *PinnedDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	switch network {
	case "tcp", "tcp4", "tcp6":
	default:
		return nil, rcerr.New(rcerr.CodeFetchFailed, "unsupported network "+network)
	}

	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, rcerr.Wrap(rcerr.CodeFetchFailed, "split address", err)
	}
	host, err = canonicalDialHost(host)
	if err != nil {
		return nil, err
	}
	if !d.AllowPrivate && IsBlockedHostname(host) {
		return nil, rcerr.New(rcerr.CodeSSRFBlocked, "hostname is blocked")
	}

	ips, err := d.lookup(ctx, host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, rcerr.New(rcerr.CodeFetchFailed, "host has no addresses")
	}

	for _, ip := range ips {
		if IsMetadataIP(ip) {
			return nil, rcerr.New(rcerr.CodeSSRFBlocked, "address "+ip.String()+" is a cloud metadata endpoint and is always blocked")
		}
	}
	if !d.AllowPrivate {
		for _, ip := range ips {
			if IsBlockedIP(ip) {
				return nil, rcerr.New(rcerr.CodeSSRFBlocked, "resolved address "+ip.String()+" is not public")
			}
		}
	}

	candidates := familyFilter(ips, network)
	if len(candidates) == 0 {
		return nil, rcerr.New(rcerr.CodeFetchFailed, "no addresses for network "+network)
	}

	attemptTimeout := d.AttemptTimeout
	if attemptTimeout <= 0 {
		attemptTimeout = defaultAttemptTimeout
	}
	var lastErr error
	for _, ip := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, failure(ctx, "dial canceled", err)
		}
		attemptCtx, cancel := context.WithTimeout(ctx, attemptTimeout)
		conn, err := d.Base.DialContext(attemptCtx, network, net.JoinHostPort(ip.String(), port))
		cancel()
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	return nil, failure(ctx, "all dial attempts failed", lastErr)
}

// canonicalDialHost returns the host to dial: a numeric IPv4 spelling becomes its dotted quad, so the
// numeric string never reaches the resolver. An invalid numeric spelling fails here, before any lookup.
func canonicalDialHost(host string) (string, error) {
	canonical, numeric, err := canonicalNumericHost(host)
	if !numeric {
		return host, nil
	}
	if err != nil {
		return "", rcerr.New(rcerr.CodeFetchFailed, "host is not a valid IPv4 address")
	}
	return canonical, nil
}

// lookup returns the addresses of host, using the IP literal directly when host is one.
func (d *PinnedDialer) lookup(ctx context.Context, host string) ([]netip.Addr, error) {
	if ip, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{ip}, nil
	}
	ips, err := d.Resolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, failure(ctx, "resolve host", err)
	}
	return ips, nil
}

// familyFilter keeps the addresses that match a tcp4 or tcp6 network, unmapped.
// For plain tcp it keeps every address, unmapped.
func familyFilter(ips []netip.Addr, network string) []netip.Addr {
	out := make([]netip.Addr, 0, len(ips))
	for _, ip := range ips {
		u := ip.Unmap()
		switch {
		case network == "tcp4" && !u.Is4():
			continue
		case network == "tcp6" && !u.Is6():
			continue
		}
		out = append(out, u)
	}
	return out
}

// failure returns an *rcerr.Error from err unchanged, so a Resolver or Base dialer can report a
// specific code such as EGRESS_UNAVAILABLE. Other errors map to UPSTREAM_TIMEOUT when the caller's
// deadline expired, else FETCH_FAILED.
func failure(ctx context.Context, msg string, err error) error {
	var rc *rcerr.Error
	if errors.As(err, &rc) {
		return err
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return rcerr.Wrap(rcerr.CodeUpstreamTimeout, msg, err)
	}
	return rcerr.Wrap(rcerr.CodeFetchFailed, msg, err)
}
