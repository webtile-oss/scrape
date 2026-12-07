package netutil

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
)

// CanonicalIPv4Host returns the dotted-quad form of host when host is an IPv4 address written the way
// browsers accept it, such as "2130706433", "0x7f000001", "0177.0.0.1", "127.1", or "127.0.0.1.".
//
// host is a hostname without brackets or port, in any letter case. When host does not end in a number,
// CanonicalIPv4Host returns host unchanged with numeric false and a nil error. Otherwise numeric is true,
// and a spelling that is not a valid IPv4 address, such as "4294967296" or "08.1.1.1", returns an error.
func CanonicalIPv4Host(host string) (canonical string, numeric bool, err error) {
	parts := strings.Split(host, ".")
	if parts[len(parts)-1] == "" {
		if len(parts) == 1 {
			return host, false, nil
		}
		parts = parts[:len(parts)-1]
	}
	if !endsInNumber(parts[len(parts)-1]) {
		return host, false, nil
	}
	addr, err := ipv4FromParts(host, parts)
	if err != nil {
		return "", true, err
	}
	return addr, true, nil
}

// canonicalNumericHost applies CanonicalIPv4Host to a hostname. An IPv6 literal contains ":" and is returned
// unchanged with numeric false, so its embedded IPv4 suffix ("::ffff:127.0.0.1") is never read as a number.
func canonicalNumericHost(host string) (canonical string, numeric bool, err error) {
	if strings.Contains(host, ":") {
		return host, false, nil
	}
	return CanonicalIPv4Host(host)
}

// endsInNumber reports whether the final label of a host is numeric: only ASCII digits, or "0x" or "0X"
// followed by only hex digits. The empty label is not numeric.
func endsInNumber(label string) bool {
	if rest, ok := hexPrefixRest(label); ok {
		return allBytes(rest, isHexDigit)
	}
	return label != "" && allBytes(label, isDecimalDigit)
}

// ipv4FromParts returns the dotted quad of the IPv4 address written as parts, the labels of host with
// any single trailing empty label already removed. host is used only in error messages.
//
// The last part fills the remaining low-order bytes, and each earlier part is one byte.
func ipv4FromParts(host string, parts []string) (string, error) {
	if len(parts) > 4 {
		return "", fmt.Errorf("IPv4 address %q has more than four parts", host)
	}
	last := len(parts) - 1
	var value uint64
	for i, part := range parts {
		if part == "" {
			return "", fmt.Errorf("IPv4 address %q has an empty part", host)
		}
		n, err := parseIPv4Part(part)
		if err != nil {
			return "", fmt.Errorf("IPv4 address %q: %w", host, err)
		}
		if i == last {
			if n >= 1<<(8*(4-i)) {
				return "", fmt.Errorf("IPv4 address %q: last part %q is out of range", host, part)
			}
			value += n
			continue
		}
		if n > 255 {
			return "", fmt.Errorf("IPv4 address %q: part %q exceeds 255", host, part)
		}
		value += n << (8 * (3 - i))
	}

	// value is below 2^32 here: each earlier part is at most 255 and the last part is below 2^(8*(4-last)).
	var be [8]byte
	binary.BigEndian.PutUint64(be[:], value)
	return netip.AddrFrom4([4]byte(be[4:])).String(), nil
}

// parseIPv4Part returns the value of one non-empty IPv4 part. A "0x" or "0X" prefix means hexadecimal,
// a leading zero on a longer part means octal, and anything else is decimal.
func parseIPv4Part(part string) (uint64, error) {
	base := 10
	digits := part
	if rest, ok := hexPrefixRest(part); ok {
		if rest == "" {
			return 0, nil
		}
		base, digits = 16, rest
	} else if len(part) > 1 && part[0] == '0' {
		base, digits = 8, part[1:]
	}
	n, err := strconv.ParseUint(digits, base, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid number %q", part)
	}
	return n, nil
}

// hexPrefixRest returns the text after a "0x" or "0X" prefix and reports whether s has that prefix.
func hexPrefixRest(s string) (string, bool) {
	if len(s) >= 2 && s[0] == '0' && (s[1] == 'x' || s[1] == 'X') {
		return s[2:], true
	}
	return "", false
}

// allBytes reports whether every byte of s satisfies ok. An empty s reports true.
func allBytes(s string, ok func(byte) bool) bool {
	for i := range len(s) {
		if !ok(s[i]) {
			return false
		}
	}
	return true
}

func isDecimalDigit(c byte) bool {
	return '0' <= c && c <= '9'
}

func isHexDigit(c byte) bool {
	return isDecimalDigit(c) || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F'
}
