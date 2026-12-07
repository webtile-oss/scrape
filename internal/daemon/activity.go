package daemon

import (
	"net"
	"net/http"
	"sync/atomic"
	"time"
)

// activity tracks what keeps the daemon busy: requests in flight and open client connections. It records when the
// last of either ended, so an auto-started daemon measures its idle time from there.
type activity struct {
	epoch    time.Time
	inFlight atomic.Int64
	open     atomic.Int64
	// last is the time of the most recent activity, in nanoseconds after epoch.
	last atomic.Int64
}

// newActivity returns an activity tracker whose idle clock starts now.
func newActivity() *activity {
	return &activity{epoch: time.Now()}
}

// touch records that activity happened now.
func (a *activity) touch() {
	a.last.Store(int64(time.Since(a.epoch)))
}

// wrap returns a handler that counts each request of h as activity while it runs.
func (a *activity) wrap(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.inFlight.Add(1)
		a.touch()
		defer func() {
			a.touch()
			a.inFlight.Add(-1)
		}()
		h.ServeHTTP(w, r)
	})
}

// connState counts open client connections. It is the ConnState hook of every server.
func (a *activity) connState(_ net.Conn, state http.ConnState) {
	switch state {
	case http.StateNew:
		a.open.Add(1)
	case http.StateClosed, http.StateHijacked:
		a.open.Add(-1)
	default:
		return
	}
	a.touch()
}

// idleFor returns how long the daemon has been without a request in flight and without an open connection. It returns
// zero while either exists.
func (a *activity) idleFor() time.Duration {
	if a.inFlight.Load() > 0 || a.open.Load() > 0 {
		return 0
	}
	return time.Since(a.epoch) - time.Duration(a.last.Load())
}
