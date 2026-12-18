package browser

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"testing"

	"github.com/webtile-oss/scrape/internal/netutil"
)

// metadataResolver resolves the test names of the cloud metadata tests. Any other name is not found.
type metadataResolver map[string][]netip.Addr

// LookupNetIP returns the configured addresses for host.
func (r metadataResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	if addrs, ok := r[host]; ok {
		return addrs, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

// TestProxyRefusesCloudMetadataWithAllowPrivate drives the browser proxy with the SSRF-pinned dialer that app builds for it,
// with private targets allowed. CONNECT tunnels and absolute-URI requests to a cloud metadata endpoint, as an IPv4 or IPv6
// literal, an IPv4-mapped IPv6 literal, or a name that resolves to one, must be refused with 403 SSRF_BLOCKED and never
// dialed. The base dialer forwards to a local echo server, so a regression reaches no real address.
func TestProxyRefusesCloudMetadataWithAllowPrivate(t *testing.T) {
	resolver := metadataResolver{
		"metadata.test": {netip.MustParseAddr("169.254.169.254")},
		"task.test":     {netip.MustParseAddr("fd00:ec2::254")},
	}
	tests := []struct {
		name string
		raw  func(p *Proxy) string
	}{
		{name: "CONNECT IPv4 literal", raw: func(p *Proxy) string { return connectRequest("169.254.169.254:443", validAuth(p)) }},
		{name: "CONNECT IPv4-mapped IPv6 literal", raw: func(p *Proxy) string { return connectRequest("[::ffff:169.254.169.254]:443", validAuth(p)) }},
		{name: "CONNECT IPv6 literal", raw: func(p *Proxy) string { return connectRequest("[fd00:ec2::254]:443", validAuth(p)) }},
		{name: "CONNECT Alibaba address", raw: func(p *Proxy) string { return connectRequest("100.100.100.200:80", validAuth(p)) }},
		{name: "CONNECT name resolving to metadata", raw: func(p *Proxy) string { return connectRequest("task.test:443", validAuth(p)) }},
		{name: "plain HTTP to metadata", raw: func(p *Proxy) string {
			return "GET http://169.254.170.2/v2/credentials HTTP/1.1\r\nHost: 169.254.170.2\r\n" + authLine(validAuth(p)) + "\r\n"
		}},
		{name: "plain HTTP to name resolving to metadata", raw: func(p *Proxy) string {
			return "GET http://metadata.test/latest/meta-data/ HTTP/1.1\r\nHost: metadata.test\r\n" + authLine(validAuth(p)) + "\r\n"
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			echo := startEcho(t)
			base := &countingDialer{target: echo.Addr().String()}
			p := startTestProxy(t, ProxyConfig{Dialer: netutil.NewPinnedDialer(resolver, base, true)})

			_, _, resp := sendRequest(t, p, tt.raw(p)) //nolint:bodyclose // readBody closes the body below
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("status = %d, want 403", resp.StatusCode)
			}
			if body := readBody(t, resp); !strings.Contains(body, "SSRF_BLOCKED") {
				t.Fatalf("body = %q, want SSRF_BLOCKED", body)
			}
			if dialed := base.dialed(); len(dialed) != 0 {
				t.Fatalf("base dialer dialed %v, want nothing", dialed)
			}
		})
	}
}
