package netutil

import (
	"net/netip"
	"testing"
)

func TestIsBlockedIP(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		addr  string
		valid bool
		want  bool
	}{
		{name: "ipv4 loopback", addr: "127.0.0.1", valid: true, want: true},
		{name: "ipv6 loopback", addr: "::1", valid: true, want: true},
		{name: "mapped loopback", addr: "::ffff:127.0.0.1", valid: true, want: true},
		{name: "mapped cloud metadata", addr: "::ffff:169.254.169.254", valid: true, want: true},
		{name: "mapped rfc1918", addr: "::ffff:10.0.0.1", valid: true, want: true},
		{name: "cloud metadata", addr: "169.254.169.254", valid: true, want: true},
		{name: "rfc1918 10/8", addr: "10.0.0.1", valid: true, want: true},
		{name: "cgnat 100.64/10", addr: "100.64.0.1", valid: true, want: true},
		{name: "this network", addr: "0.0.0.0", valid: true, want: true},
		{name: "rfc1918 172.16/12", addr: "172.16.0.1", valid: true, want: true},
		{name: "rfc1918 192.168/16", addr: "192.168.1.1", valid: true, want: true},
		{name: "broadcast", addr: "255.255.255.255", valid: true, want: true},
		{name: "documentation 203.0.113/24", addr: "203.0.113.7", valid: true, want: true},
		{name: "benchmarking 198.18/15", addr: "198.19.0.1", valid: true, want: true},
		{name: "multicast", addr: "224.0.0.1", valid: true, want: true},
		{name: "ipv6 link-local", addr: "fe80::1", valid: true, want: true},
		{name: "ipv6 unique local", addr: "fc00::1", valid: true, want: true},
		{name: "ipv6 documentation", addr: "2001:db8::1", valid: true, want: true},
		{name: "nat64 well-known", addr: "64:ff9b::1", valid: true, want: true},
		{name: "ipv6 multicast", addr: "ff02::1", valid: true, want: true},
		{name: "public ipv4 google", addr: "8.8.8.8", valid: true, want: false},
		{name: "public ipv4 cloudflare", addr: "1.1.1.1", valid: true, want: false},
		{name: "public ipv4 example", addr: "93.184.216.34", valid: true, want: false},
		{name: "public ipv6 cloudflare", addr: "2606:4700:4700::1111", valid: true, want: false},
		{name: "mapped public ipv4", addr: "::ffff:8.8.8.8", valid: true, want: false},
		{name: "invalid address blocked", addr: "", valid: false, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var a netip.Addr
			if tt.valid {
				a = netip.MustParseAddr(tt.addr)
			}
			if got := IsBlockedIP(a); got != tt.want {
				t.Fatalf("IsBlockedIP(%q) = %t, want %t", tt.addr, got, tt.want)
			}
		})
	}
}

func TestIsBlockedHostname(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		host string
		want bool
	}{
		{name: "empty host", host: "", want: true},
		{name: "localhost", host: "localhost", want: true},
		{name: "localhost upper case", host: "LocalHost", want: true},
		{name: "localhost trailing dot", host: "localhost.", want: true},
		{name: "subdomain of localhost", host: "foo.localhost", want: true},
		{name: "subdomain of localhost upper case", host: "Foo.LOCALHOST", want: true},
		{name: "localhost as label prefix only", host: "localhost.example.com", want: false},
		{name: "public host", host: "example.com", want: false},
		{name: "ip literal is not a blocked hostname", host: "127.0.0.1", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := IsBlockedHostname(tt.host); got != tt.want {
				t.Fatalf("IsBlockedHostname(%q) = %t, want %t", tt.host, got, tt.want)
			}
		})
	}
}
