// Package metrics holds the in-process scrape counters and the snapshot served by the status endpoints.
//
// It imports no other webtile-scrape package so that every layer can report into it.
package metrics

import (
	"runtime"
	"sync/atomic"
)

// Counters records cumulative scrape outcomes. The zero value is ready to use, and every method is safe for
// concurrent use.
type Counters struct {
	scrapes     atomic.Int64
	escalations atomic.Int64
	blocked     atomic.Int64
	errors      atomic.Int64
}

// IncScrapes counts one scrape request.
func (c *Counters) IncScrapes() {
	c.scrapes.Add(1)
}

// IncEscalations counts one escalation from Tier 1 to Tier 2.
func (c *Counters) IncEscalations() {
	c.escalations.Add(1)
}

// IncBlocked counts one request blocked by a challenge or an SSRF guard.
func (c *Counters) IncBlocked() {
	c.blocked.Add(1)
}

// IncErrors counts one request that failed.
func (c *Counters) IncErrors() {
	c.errors.Add(1)
}

// Gauges holds point-in-time values supplied by the caller when it takes a Snapshot.
type Gauges struct {
	ActiveHTTP     int
	MaxHTTP        int
	ActiveBrowser  int
	MaxBrowser     int
	BrowserRunning bool
}

// Snapshot is the JSON status document. Its field names are part of the wire contract.
type Snapshot struct {
	ActiveHTTP       int    `json:"activeHttp"`
	MaxHTTP          int    `json:"maxHttp"`
	ActiveBrowser    int    `json:"activeBrowser"`
	MaxBrowser       int    `json:"maxBrowser"`
	BrowserRunning   bool   `json:"browserRunning"`
	TotalScrapes     int64  `json:"totalScrapes"`
	TotalEscalations int64  `json:"totalEscalations"`
	TotalBlocked     int64  `json:"totalBlocked"`
	TotalErrors      int64  `json:"totalErrors"`
	GoHeapBytes      uint64 `json:"goHeapBytes"`
	GoGoroutines     int    `json:"goGoroutines"`
}

// Snapshot returns the counters combined with g, the Go heap in use, and the goroutine count.
func (c *Counters) Snapshot(g Gauges) Snapshot {
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	return Snapshot{
		ActiveHTTP:       g.ActiveHTTP,
		MaxHTTP:          g.MaxHTTP,
		ActiveBrowser:    g.ActiveBrowser,
		MaxBrowser:       g.MaxBrowser,
		BrowserRunning:   g.BrowserRunning,
		TotalScrapes:     c.scrapes.Load(),
		TotalEscalations: c.escalations.Load(),
		TotalBlocked:     c.blocked.Load(),
		TotalErrors:      c.errors.Load(),
		GoHeapBytes:      mem.HeapAlloc,
		GoGoroutines:     runtime.NumGoroutine(),
	}
}
