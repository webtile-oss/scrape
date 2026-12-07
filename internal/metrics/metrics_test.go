package metrics

import (
	"encoding/json"
	"maps"
	"slices"
	"sync"
	"testing"
)

func TestCountersIncrement(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		inc   func(c *Counters)
		total func(s Snapshot) int64
	}{
		{name: "scrapes", inc: (*Counters).IncScrapes, total: func(s Snapshot) int64 { return s.TotalScrapes }},
		{name: "escalations", inc: (*Counters).IncEscalations, total: func(s Snapshot) int64 { return s.TotalEscalations }},
		{name: "blocked", inc: (*Counters).IncBlocked, total: func(s Snapshot) int64 { return s.TotalBlocked }},
		{name: "errors", inc: (*Counters).IncErrors, total: func(s Snapshot) int64 { return s.TotalErrors }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var c Counters
			var wg sync.WaitGroup
			for range 100 {
				wg.Go(func() { tt.inc(&c) })
			}
			wg.Wait()
			if got := tt.total(c.Snapshot(Gauges{})); got != 100 {
				t.Fatalf("total = %d, want 100", got)
			}
		})
	}
}

func TestSnapshotCopiesGaugesAndRuntime(t *testing.T) {
	t.Parallel()
	var c Counters
	c.IncScrapes()
	g := Gauges{ActiveHTTP: 3, MaxHTTP: 32, ActiveBrowser: 1, MaxBrowser: 2, BrowserRunning: true}

	s := c.Snapshot(g)

	if s.ActiveHTTP != 3 || s.MaxHTTP != 32 || s.ActiveBrowser != 1 || s.MaxBrowser != 2 || !s.BrowserRunning {
		t.Fatalf("gauges not copied: %+v", s)
	}
	if s.TotalScrapes != 1 {
		t.Fatalf("TotalScrapes = %d, want 1", s.TotalScrapes)
	}
	if s.GoHeapBytes == 0 {
		t.Fatal("GoHeapBytes = 0, want heap in use")
	}
	if s.GoGoroutines < 1 {
		t.Fatalf("GoGoroutines = %d, want >= 1", s.GoGoroutines)
	}
}

func TestSnapshotJSONFieldNames(t *testing.T) {
	t.Parallel()
	raw, err := json.Marshal((&Counters{}).Snapshot(Gauges{}))
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"activeHttp", "maxHttp", "activeBrowser", "maxBrowser", "browserRunning",
		"totalScrapes", "totalEscalations", "totalBlocked", "totalErrors",
		"goHeapBytes", "goGoroutines",
	}
	got := slices.Sorted(maps.Keys(fields))
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("JSON keys = %v, want %v", got, want)
	}
}
