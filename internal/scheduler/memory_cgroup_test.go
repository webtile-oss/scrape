package scheduler

import (
	"os"
	"path/filepath"
	"testing"
)

// writeTree creates the files of a test directory tree under root. Keys are slash-separated paths relative to root.
func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReadCgroupHeadroom(t *testing.T) {
	t.Parallel()
	const scope = "user.slice/app.scope"
	const self = "0::/user.slice/app.scope\n"
	tests := []struct {
		name      string
		procFiles map[string]string
		sysFiles  map[string]string
		want      uint64
		wantOK    bool
	}{
		{
			name:      "finite limit",
			procFiles: map[string]string{"self/cgroup": self},
			sysFiles:  map[string]string{scope + "/memory.max": "1000\n", scope + "/memory.current": "400\n"},
			want:      600,
			wantOK:    true,
		},
		{
			name:      "max means no limit",
			procFiles: map[string]string{"self/cgroup": self},
			sysFiles:  map[string]string{scope + "/memory.max": "max\n", scope + "/memory.current": "400\n"},
		},
		{
			name:      "current above limit clamps to zero",
			procFiles: map[string]string{"self/cgroup": self},
			sysFiles:  map[string]string{scope + "/memory.max": "1000\n", scope + "/memory.current": "1200\n"},
			want:      0,
			wantOK:    true,
		},
		{
			name:      "missing memory.max",
			procFiles: map[string]string{"self/cgroup": self},
			sysFiles:  map[string]string{scope + "/memory.current": "400\n"},
		},
		{
			name:      "missing memory.current",
			procFiles: map[string]string{"self/cgroup": self},
			sysFiles:  map[string]string{scope + "/memory.max": "1000\n"},
		},
		{
			name:     "missing self cgroup",
			sysFiles: map[string]string{scope + "/memory.max": "1000\n", scope + "/memory.current": "400\n"},
		},
		{
			name:      "no unified hierarchy entry",
			procFiles: map[string]string{"self/cgroup": "12:memory:/user.slice\n"},
			sysFiles:  map[string]string{scope + "/memory.max": "1000\n", scope + "/memory.current": "400\n"},
		},
		{
			name:      "unparseable limit",
			procFiles: map[string]string{"self/cgroup": self},
			sysFiles:  map[string]string{scope + "/memory.max": "lots\n", scope + "/memory.current": "400\n"},
		},
		{
			name:      "inactive_file corrects a high memory.current",
			procFiles: map[string]string{"self/cgroup": self},
			sysFiles: map[string]string{
				scope + "/memory.max":     "1000\n",
				scope + "/memory.current": "900\n",
				scope + "/memory.stat":    "anon 100\ninactive_file 600\n",
			},
			want:   700,
			wantOK: true,
		},
		{
			name:      "ancestor-only limit",
			procFiles: map[string]string{"self/cgroup": self},
			sysFiles: map[string]string{
				scope + "/memory.max":       "max\n",
				"user.slice/memory.max":     "1000\n",
				"user.slice/memory.current": "400\n",
			},
			want:   600,
			wantOK: true,
		},
		{
			name:      "two finite levels, ancestor smaller",
			procFiles: map[string]string{"self/cgroup": self},
			sysFiles: map[string]string{
				scope + "/memory.max":       "1000\n",
				scope + "/memory.current":   "400\n",
				"user.slice/memory.max":     "800\n",
				"user.slice/memory.current": "700\n",
			},
			want:   100,
			wantOK: true,
		},
		{
			name:      "two finite levels, leaf smaller",
			procFiles: map[string]string{"self/cgroup": self},
			sysFiles: map[string]string{
				scope + "/memory.max":       "300\n",
				scope + "/memory.current":   "250\n",
				"user.slice/memory.max":     "1000\n",
				"user.slice/memory.current": "100\n",
			},
			want:   50,
			wantOK: true,
		},
		{
			name:      "memory.stat missing uses zero inactive_file",
			procFiles: map[string]string{"self/cgroup": self},
			sysFiles:  map[string]string{scope + "/memory.max": "1000\n", scope + "/memory.current": "900\n"},
			want:      100,
			wantOK:    true,
		},
		{
			name:      "memory.stat without inactive_file uses zero",
			procFiles: map[string]string{"self/cgroup": self},
			sysFiles: map[string]string{
				scope + "/memory.max":     "1000\n",
				scope + "/memory.current": "900\n",
				scope + "/memory.stat":    "anon 5\nactive_file 7\n",
			},
			want:   100,
			wantOK: true,
		},
		{
			name:      "dot-dot segment rejected",
			procFiles: map[string]string{"self/cgroup": "0::/user.slice/../user.slice/app.scope\n"},
			sysFiles:  map[string]string{scope + "/memory.max": "1000\n", scope + "/memory.current": "400\n"},
		},
		{
			name:      "negative headroom clamps to zero",
			procFiles: map[string]string{"self/cgroup": self},
			sysFiles: map[string]string{
				scope + "/memory.max":     "1000\n",
				scope + "/memory.current": "1200\n",
				scope + "/memory.stat":    "inactive_file 100\n",
			},
			want:   0,
			wantOK: true,
		},
		{
			name:      "inactive_file above memory.current clamps working set to zero",
			procFiles: map[string]string{"self/cgroup": self},
			sysFiles: map[string]string{
				scope + "/memory.max":     "1000\n",
				scope + "/memory.current": "100\n",
				scope + "/memory.stat":    "inactive_file 300\n",
			},
			want:   1000,
			wantOK: true,
		},
		{
			name:      "page cache near limit keeps headroom above the 512 MiB floor",
			procFiles: map[string]string{"self/cgroup": self},
			sysFiles: map[string]string{
				scope + "/memory.max":     "1073741824\n",
				scope + "/memory.current": "1048576000\n",
				scope + "/memory.stat":    "inactive_file 734003200\n",
			},
			want:   (1 << 30) - (1000<<20 - 700<<20),
			wantOK: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			procRoot := t.TempDir()
			sysRoot := t.TempDir()
			writeTree(t, procRoot, tt.procFiles)
			writeTree(t, sysRoot, tt.sysFiles)
			got, ok := readCgroupHeadroom(procRoot, sysRoot)
			if ok != tt.wantOK || got != tt.want {
				t.Fatalf("readCgroupHeadroom = (%d, %v), want (%d, %v)", got, ok, tt.want, tt.wantOK)
			}
		})
	}
}

func TestCombineMemory(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		host       uint64
		hostOK     bool
		headroom   uint64
		headroomOK bool
		want       uint64
		wantOK     bool
	}{
		{name: "host smaller", host: 100, hostOK: true, headroom: 500, headroomOK: true, want: 100, wantOK: true},
		{name: "cgroup smaller", host: 900, hostOK: true, headroom: 300, headroomOK: true, want: 300, wantOK: true},
		{name: "host only", host: 900, hostOK: true, want: 900, wantOK: true},
		{name: "cgroup only", headroom: 300, headroomOK: true, want: 300, wantOK: true},
		{name: "neither known", want: 0, wantOK: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := combineMemory(tt.host, tt.hostOK, tt.headroom, tt.headroomOK)
			if ok != tt.wantOK || got != tt.want {
				t.Fatalf("combineMemory = (%d, %v), want (%d, %v)", got, ok, tt.want, tt.wantOK)
			}
		})
	}
}
