package scheduler

import (
	"math"
	"testing"
)

func TestVMPagesAvailableBytes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		pages  vmPages
		want   uint64
		wantOK bool
	}{
		{
			name:   "free purgeable and file-backed pages are added in 16 KiB pages",
			pages:  vmPages{pageSize: 16384, free: 23197, purgeable: 18739, external: 394833},
			want:   (23197 + 18739 + 394833) * 16384,
			wantOK: true,
		},
		{name: "4 KiB pages", pages: vmPages{pageSize: 4096, free: 100, purgeable: 20, external: 30}, want: 150 * 4096, wantOK: true},
		{name: "no pages is zero bytes and known", pages: vmPages{pageSize: 16384}, want: 0, wantOK: true},
		{name: "unknown page size", pages: vmPages{free: 1, purgeable: 1, external: 1}, wantOK: false},
		{name: "counter overflow", pages: vmPages{pageSize: 16384, free: math.MaxUint64}, wantOK: false},
		{name: "product overflow", pages: vmPages{pageSize: math.MaxUint32, free: math.MaxUint32, purgeable: math.MaxUint32, external: math.MaxUint32}, wantOK: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := tt.pages.availableBytes()
			if ok != tt.wantOK || got != tt.want {
				t.Fatalf("availableBytes() = (%d, %v), want (%d, %v)", got, ok, tt.want, tt.wantOK)
			}
		})
	}
}
