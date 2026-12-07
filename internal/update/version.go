package update

import (
	"strconv"
	"strings"
)

// CompareVersions compares current with candidate, both written as vMAJOR.MINOR.PATCH.
//
// The leading v is optional. A prerelease or build suffix, or any other extra text, makes that
// value unparseable. cmp is -1 when current is older than candidate, 0 when they are equal, and 1
// when current is newer. ok is false when either value is unparseable, including a non-release
// build such as "dev" or a commit hash; cmp is 0 then.
func CompareVersions(current, candidate string) (cmp int, ok bool) {
	cur, okCur := parseVersion(current)
	cand, okCand := parseVersion(candidate)
	if !okCur || !okCand {
		return 0, false
	}
	for i := range cur {
		switch {
		case cur[i] < cand[i]:
			return -1, true
		case cur[i] > cand[i]:
			return 1, true
		}
	}
	return 0, true
}

// parseVersion splits an optional-v MAJOR.MINOR.PATCH string into its three numbers.
func parseVersion(s string) ([3]int, bool) {
	var out [3]int
	parts := strings.Split(strings.TrimPrefix(s, "v"), ".")
	if len(parts) != len(out) {
		return out, false
	}
	for i, part := range parts {
		n, ok := parseNumber(part)
		if !ok {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// parseNumber parses a non-empty string of ASCII digits. It rejects signs and whitespace.
func parseNumber(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(s)
	return n, err == nil
}
