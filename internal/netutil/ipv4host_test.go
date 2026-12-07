package netutil

import (
	"net/netip"
	"testing"
)

func TestCanonicalIPv4Host(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		host          string
		wantCanonical string
		wantNumeric   bool
		wantErr       bool
	}{
		// Numeric spellings that canonicalize to a dotted quad.
		{name: "decimal single part", host: "2130706433", wantCanonical: "127.0.0.1", wantNumeric: true},
		{name: "hex single part", host: "0x7f000001", wantCanonical: "127.0.0.1", wantNumeric: true},
		{name: "upper hex single part", host: "0X7F000001", wantCanonical: "127.0.0.1", wantNumeric: true},
		{name: "octal first part", host: "0177.0.0.1", wantCanonical: "127.0.0.1", wantNumeric: true},
		{name: "two parts", host: "127.1", wantCanonical: "127.0.0.1", wantNumeric: true},
		{name: "three parts", host: "127.0.1", wantCanonical: "127.0.0.1", wantNumeric: true},
		{name: "trailing dot dropped", host: "127.0.0.1.", wantCanonical: "127.0.0.1", wantNumeric: true},
		{name: "hex first part and two parts", host: "0x7f.1", wantCanonical: "127.0.0.1", wantNumeric: true},
		{name: "hex last part", host: "127.0.0.0x1", wantCanonical: "127.0.0.1", wantNumeric: true},
		{name: "octal last part", host: "1.2.3.0377", wantCanonical: "1.2.3.255", wantNumeric: true},
		{name: "zero", host: "0", wantCanonical: "0.0.0.0", wantNumeric: true},
		{name: "empty hex", host: "0x", wantCanonical: "0.0.0.0", wantNumeric: true},
		{name: "double zero is octal zero", host: "00", wantCanonical: "0.0.0.0", wantNumeric: true},
		{name: "largest 32-bit value", host: "4294967295", wantCanonical: "255.255.255.255", wantNumeric: true},
		{name: "decimal public address", host: "134744072", wantCanonical: "8.8.8.8", wantNumeric: true},
		{name: "dotted quad with trailing dot", host: "1.2.3.4.", wantCanonical: "1.2.3.4", wantNumeric: true},
		{name: "dotted quad unchanged", host: "1.2.3.4", wantCanonical: "1.2.3.4", wantNumeric: true},

		// Numeric spellings that are not valid IPv4 addresses.
		{name: "above 32 bits", host: "4294967296", wantNumeric: true, wantErr: true},
		{name: "hex above 32 bits", host: "0x100000000", wantNumeric: true, wantErr: true},
		{name: "five parts", host: "1.2.3.4.5", wantNumeric: true, wantErr: true},
		{name: "five parts with trailing dot", host: "1.2.3.4.5.", wantNumeric: true, wantErr: true},
		{name: "first part above 255", host: "256.1.1.1", wantNumeric: true, wantErr: true},
		{name: "last part too large for four parts", host: "1.2.3.256", wantNumeric: true, wantErr: true},
		{name: "last part too large for four parts octal", host: "1.2.3.4294967295", wantNumeric: true, wantErr: true},
		{name: "empty middle part", host: "1..2", wantNumeric: true, wantErr: true},
		{name: "invalid octal digit", host: "08.1.1.1", wantNumeric: true, wantErr: true},
		{name: "invalid hex digit", host: "0xg.1", wantNumeric: true, wantErr: true},
		{name: "non-numeric part before decimal last part", host: "foo.123", wantNumeric: true, wantErr: true},
		{name: "non-numeric part before empty hex last part", host: "a.0x", wantNumeric: true, wantErr: true},

		// Hosts that do not end in a number are returned unchanged.
		{name: "text before number is not numeric", host: "123.foo"},
		{name: "domain name", host: "example.com"},
		{name: "localhost", host: "localhost"},
		{name: "label starting with digits", host: "3com.com"},
		{name: "trailing dot on domain", host: "example.com."},
		{name: "hex-like last label without digits", host: "0xg"},
		{name: "empty host", host: ""},
		{name: "single dot", host: "."},
		{name: "two dots", host: ".."},
		{name: "empty middle label before name", host: "1.."},
		{name: "long name of labels", host: "a.b.c.d.example"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			canonical, numeric, err := CanonicalIPv4Host(tt.host)
			if numeric != tt.wantNumeric {
				t.Fatalf("CanonicalIPv4Host(%q) numeric = %t, want %t", tt.host, numeric, tt.wantNumeric)
			}
			if tt.wantErr {
				if err == nil {
					t.Fatalf("CanonicalIPv4Host(%q) error = nil, want error", tt.host)
				}
				if canonical != "" {
					t.Fatalf("CanonicalIPv4Host(%q) canonical = %q with error, want empty", tt.host, canonical)
				}
				return
			}
			if err != nil {
				t.Fatalf("CanonicalIPv4Host(%q) error = %v", tt.host, err)
			}
			want := tt.wantCanonical
			if !tt.wantNumeric {
				want = tt.host
			}
			if canonical != want {
				t.Fatalf("CanonicalIPv4Host(%q) = %q, want %q", tt.host, canonical, want)
			}
		})
	}
}

func FuzzCanonicalIPv4Host(f *testing.F) {
	for _, seed := range []string{
		"2130706433", "0x7f000001", "0X7F000001", "0177.0.0.1", "127.1", "127.0.1",
		"127.0.0.1.", "0x7f.1", "0", "0x", "4294967295", "4294967296", "1.2.3.4.5",
		"256.1.1.1", "1.2.3.256", "1..2", "08.1.1.1", "0xg.1", "foo.123", "example.com", ".", "",
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, host string) {
		canonical, numeric, err := CanonicalIPv4Host(host)
		if !numeric {
			if canonical != host || err != nil {
				t.Fatalf("CanonicalIPv4Host(%q) = %q, %t, %v; want host unchanged with nil error", host, canonical, numeric, err)
			}
			return
		}
		if err != nil {
			return
		}
		addr, parseErr := netip.ParseAddr(canonical)
		if parseErr != nil || !addr.Is4() {
			t.Fatalf("CanonicalIPv4Host(%q) = %q, want an IPv4 dotted quad (parse error %v)", host, canonical, parseErr)
		}
	})
}
