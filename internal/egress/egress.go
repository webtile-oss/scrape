// Package egress provides the outbound connection dialers used by webtile-scrape.
//
// Dialers here only open raw TCP connections. Callers wrap them with netutil.PinnedDialer,
// which applies the SSRF policy before any connection is made.
package egress

import (
	"context"
	"net"
	"time"
)

// directKeepAlive is the TCP keep-alive interval for direct connections.
const directKeepAlive = 30 * time.Second

// Dialer opens outbound connections for network and addr.
type Dialer interface {
	DialContext(ctx context.Context, network, addr string) (net.Conn, error)
}

// DirectDialer dials through the host's own network stack with no proxy or tunnel.
type DirectDialer struct{}

// DialContext connects to addr over network using a zero-value net.Dialer with a 30 s keep-alive.
func (DirectDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	d := net.Dialer{KeepAlive: directKeepAlive}
	return d.DialContext(ctx, network, addr)
}
