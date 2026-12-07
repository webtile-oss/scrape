//go:build linux

package scheduler

import "testing"

func TestParseMemAvailable(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		data   string
		want   uint64
		wantOK bool
	}{
		{
			name:   "typical meminfo",
			data:   "MemTotal:       16000000 kB\nMemFree:        1000000 kB\nMemAvailable:    2048 kB\nBuffers:  1 kB\n",
			want:   2048 << 10,
			wantOK: true,
		},
		{name: "missing line", data: "MemTotal: 1 kB\nMemFree: 2 kB\n", wantOK: false},
		{name: "empty value", data: "MemAvailable:\n", wantOK: false},
		{name: "non-numeric value", data: "MemAvailable: abc kB\n", wantOK: false},
		{name: "empty input", data: "", wantOK: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := parseMemAvailable([]byte(tt.data))
			if ok != tt.wantOK || got != tt.want {
				t.Fatalf("parseMemAvailable = (%d, %v), want (%d, %v)", got, ok, tt.want, tt.wantOK)
			}
		})
	}
}
