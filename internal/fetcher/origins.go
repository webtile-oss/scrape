package fetcher

import (
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/webtile-oss/scrape/internal/rcerr"
)

// maxOriginClients bounds how many origin-specific senders an originPool keeps.
// It matches the default storm DNS cache size in docs/ARCHITECTURE.md §4.7.
const maxOriginClients = 512

// originPool is a sender that keeps one inner sender per origin.
//
// A tls-client holds one lock across the dial and handshake of every new HTTPS origin, so a stalled
// handshake would block every other origin that shares that client. Separate senders confine the
// stall to its own origin. Senders are created on first use, dropped after stdIdleTimeout without a
// request, and evicted least-recently-used when the pool holds maxOriginClients. A removed sender
// is closed when its last response body is closed.
type originPool struct {
	newSender func() (sender, error)
	now       func() time.Time

	mu      sync.Mutex
	entries map[string]*originEntry
	// closed is set by Close. Requests after Close still get a sender, but it is never kept in entries.
	closed bool
}

// originEntry is one origin's sender and the response bodies still reading through it.
type originEntry struct {
	origin   string
	s        sender
	refs     int
	lastUsed time.Time
	// evicted is set once the entry leaves the pool.
	evicted bool
}

// newOriginPool returns an originPool that creates each origin's sender with newSender.
func newOriginPool(newSender func() (sender, error)) *originPool {
	return &originPool{
		newSender: newSender,
		now:       time.Now,
		entries:   make(map[string]*originEntry),
	}
}

// Do sends req through the sender for its origin.
//
// The sender call runs on its own goroutine, so a request whose context ends while the sender waits
// on a connection-setup lock returns at the context's end. A response that arrives after that is
// closed.
func (p *originPool) Do(req *http.Request) (*http.Response, error) {
	origin := strings.ToLower(req.URL.Scheme + "://" + req.URL.Host)
	entry, err := p.acquire(origin)
	if err != nil {
		return nil, err
	}

	type result struct {
		resp *http.Response
		err  error
	}
	done := make(chan result, 1)
	go func() {
		resp, err := entry.s.Do(req) //nolint:bodyclose // The body is handed to the caller wrapped in releasingBody, which closes it.
		done <- result{resp: resp, err: err}
	}()

	select {
	case r := <-done:
		if r.err != nil {
			p.release(entry)
			return nil, r.err
		}
		r.resp.Body = &releasingBody{ReadCloser: r.resp.Body, release: func() { p.release(entry) }}
		return r.resp, nil
	case <-req.Context().Done():
		go func() {
			r := <-done
			if r.resp != nil {
				_ = r.resp.Body.Close()
			}
			p.release(entry)
		}()
		return nil, req.Context().Err()
	}
}

// Close removes every sender; those with an open response body close when that body closes.
// Requests still in flight, including their later redirect hops, get senders that close when they finish.
func (p *originPool) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	for _, e := range p.entries {
		p.remove(e)
	}
}

// acquire returns the entry for origin, creating it when missing, and takes a reference on it.
func (p *originPool) acquire(origin string) (*originEntry, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.now()
	p.evictIdle(now)
	entry, ok := p.entries[origin]
	if !ok {
		if len(p.entries) >= maxOriginClients {
			p.evictLeastRecentlyUsed()
		}
		s, err := p.newSender()
		if err != nil {
			return nil, rcerr.Wrap(rcerr.CodeFetchFailed, "create HTTP client", err)
		}
		// An entry created after Close is already evicted, so release closes its sender on the last reference.
		entry = &originEntry{origin: origin, s: s, evicted: p.closed}
		if !p.closed {
			p.entries[origin] = entry
		}
	}
	entry.refs++
	entry.lastUsed = now
	return entry, nil
}

// release drops one reference on e and closes e's sender if it was removed and is now unused.
func (p *originPool) release(e *originEntry) {
	p.mu.Lock()
	defer p.mu.Unlock()

	e.refs--
	e.lastUsed = p.now()
	if e.refs == 0 && e.evicted {
		e.s.Close()
	}
}

// evictIdle removes every entry without references that has not been used for stdIdleTimeout.
// The caller holds p.mu.
func (p *originPool) evictIdle(now time.Time) {
	for _, e := range p.entries {
		if e.refs == 0 && now.Sub(e.lastUsed) > stdIdleTimeout {
			p.remove(e)
		}
	}
}

// evictLeastRecentlyUsed removes the least recently used entry, preferring one without references.
// The caller holds p.mu.
func (p *originPool) evictLeastRecentlyUsed() {
	var victim *originEntry
	for _, e := range p.entries {
		switch {
		case victim == nil:
			victim = e
		case (e.refs == 0) != (victim.refs == 0):
			if e.refs == 0 {
				victim = e
			}
		case e.lastUsed.Before(victim.lastUsed):
			victim = e
		}
	}
	if victim != nil {
		p.remove(victim)
	}
}

// remove takes e out of the pool and closes its sender now if no response is reading from it.
// The caller holds p.mu.
func (p *originPool) remove(e *originEntry) {
	delete(p.entries, e.origin)
	e.evicted = true
	if e.refs == 0 {
		e.s.Close()
	}
}

// releasingBody runs release once, when the response body is closed.
type releasingBody struct {
	io.ReadCloser
	once    sync.Once
	release func()
}

// Close closes the body and then releases its sender reference.
func (b *releasingBody) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(b.release)
	return err
}
