package update

import "testing"

func TestCompareVersions(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		current   string
		candidate string
		wantCmp   int
		wantOK    bool
	}{
		{name: "older patch", current: "v1.2.3", candidate: "v1.2.4", wantCmp: -1, wantOK: true},
		{name: "newer minor", current: "v1.3.0", candidate: "v1.2.9", wantCmp: 1, wantOK: true},
		{name: "equal", current: "v1.2.3", candidate: "v1.2.3", wantCmp: 0, wantOK: true},
		{name: "major dominates", current: "v2.0.0", candidate: "v10.0.0", wantCmp: -1, wantOK: true},
		{name: "numeric not lexical", current: "v1.9.0", candidate: "v1.10.0", wantCmp: -1, wantOK: true},
		{name: "leading v optional", current: "1.2.3", candidate: "v1.2.4", wantCmp: -1, wantOK: true},
		{name: "dev build is not a release", current: "dev", candidate: "v1.0.0", wantOK: false},
		{name: "commit hash is not a release", current: "3c7b5b5", candidate: "v1.0.0", wantOK: false},
		{name: "prerelease candidate", current: "v1.0.0", candidate: "v1.1.0-rc1", wantOK: false},
		{name: "build suffix current", current: "v1.0.0+build7", candidate: "v1.1.0", wantOK: false},
		{name: "two components", current: "v1.2", candidate: "v1.2.0", wantOK: false},
		{name: "signed component", current: "v1.-2.3", candidate: "v1.2.3", wantOK: false},
		{name: "empty component", current: "v1..3", candidate: "v1.2.3", wantOK: false},
		{name: "empty string", current: "", candidate: "v1.2.3", wantOK: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cmp, ok := CompareVersions(tt.current, tt.candidate)
			if ok != tt.wantOK {
				t.Fatalf("ok = %t, want %t", ok, tt.wantOK)
			}
			if ok && cmp != tt.wantCmp {
				t.Fatalf("cmp = %d, want %d", cmp, tt.wantCmp)
			}
			if !ok && cmp != 0 {
				t.Fatalf("cmp = %d for unparseable input, want 0", cmp)
			}
		})
	}
}
