package netutil

import (
	"net/netip"
	"slices"
	"strings"
)

// blockedPrefixes lists the non-public IPv4 and IPv6 ranges rejected by IsBlockedIP.
var blockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/128"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("ff00::/8"),
}

// metadataAddrs lists the cloud metadata endpoints of AWS, the AWS container task role, Alibaba Cloud and Azure's IPv6 service
// address. IsMetadataIP refuses them even when private targets are allowed, because a credential endpoint is never a page to
// scrape.
var metadataAddrs = []netip.Addr{
	netip.MustParseAddr("169.254.169.254"),
	netip.MustParseAddr("169.254.170.2"),
	netip.MustParseAddr("fd00:ec2::254"),
	netip.MustParseAddr("100.100.100.200"),
}

// IsMetadataIP reports whether a is a cloud metadata endpoint. An IPv4-mapped IPv6 address is unmapped before the check.
func IsMetadataIP(a netip.Addr) bool {
	return slices.Contains(metadataAddrs, a.Unmap().WithZone(""))
}

// IsBlockedHostname reports whether host is rejected before any DNS lookup.
//
// Empty hosts, "localhost", and any name ending in ".localhost" are blocked.
// Matching is case-insensitive and ignores one trailing dot.
func IsBlockedHostname(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(host, "."))
	if h == "" || h == "localhost" {
		return true
	}
	return strings.HasSuffix(h, ".localhost")
}

// IsBlockedIP reports whether a is outside the public internet.
//
// IPv4-mapped IPv6 addresses are unmapped before the check, and an invalid address is blocked.
func IsBlockedIP(a netip.Addr) bool {
	if !a.IsValid() {
		return true
	}
	a = a.Unmap().WithZone("")
	for _, p := range blockedPrefixes {
		if p.Contains(a) {
			return true
		}
	}
	return false
}
