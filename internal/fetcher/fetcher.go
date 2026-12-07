// Package fetcher performs Tier 1 HTTP fetches with browser-like TLS and HTTP/2.
//
// Every connection is dialed through netutil.PinnedDialer. Redirects are followed manually so each
// hop is validated, and response bodies are read through a decompressed-size cap.
package fetcher

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/publicsuffix"

	"github.com/webtile-oss/scrape/internal/egress"
	"github.com/webtile-oss/scrape/internal/netutil"
	"github.com/webtile-oss/scrape/internal/rcerr"
)

const (
	defaultTimeout         = 30 * time.Second
	defaultMaxBodyBytes    = 15 << 20
	defaultMaxPDFBodyBytes = 32 << 20
	// maxRedirects is the number of redirect hops Fetch follows before failing.
	maxRedirects = 10
	// dnsCacheTTL matches the 30 s cap that netutil applies to cached DNS lookups.
	dnsCacheTTL = 30 * time.Second
	// bodyBudgetMessage is the QUEUE_TIMEOUT message for a body whose resident-body reservation was refused.
	bodyBudgetMessage = "timed out waiting for the resident-body budget"
)

// BodyReserver grants the resident-body budget that a response body holds from its headers until the caller
// releases it. Fetch reserves through it, so the budget bounds the bytes that downloads hold at once.
type BodyReserver interface {
	// Reserve grants n bytes and returns the reservation that holds them. It fails when the grant cannot be made.
	Reserve(ctx context.Context, n int64) (BodyReservation, error)
}

// BodyReservation is the share of a BodyReserver's budget that one response body holds.
type BodyReservation interface {
	// Grow adds extra bytes to the reservation. It fails when the bytes cannot be granted.
	Grow(ctx context.Context, extra int64) error
	// Release gives the reserved bytes back.
	Release()
}

// Options configures a Fetcher.
type Options struct {
	// TLSProfile selects the client: "chrome", "firefox", or "std". Empty means "chrome".
	TLSProfile string
	// MaxBodyBytes caps the body of non-PDF responses after content decoding and charset conversion
	// to UTF-8, so the returned Body never exceeds it. Zero means 15 MiB.
	MaxBodyBytes int64
	// MaxPDFBodyBytes caps the body of application/pdf responses after content decoding. Zero means 32 MiB.
	MaxPDFBodyBytes int64
	// AllowPrivate disables the SSRF address and hostname checks.
	AllowPrivate bool
	// Resolver performs DNS lookups. Nil means net.DefaultResolver. A custom BaseDialer requires an
	// explicit Resolver.
	Resolver netutil.Resolver
	// BaseDialer opens the TCP connections to validated IP addresses. Nil means egress.DirectDialer.
	BaseDialer egress.Dialer
	// Egress supplies both the TCP connections and the DNS lookups, for example a WireGuard tunnel. It
	// cannot be combined with BaseDialer or Resolver.
	Egress interface {
		egress.Dialer
		netutil.Resolver
	}
	// DNSCacheEntries bounds the DNS cache. Zero disables caching.
	DNSCacheEntries int
	// BodyReserver budgets the bytes that response bodies hold while they are downloaded and until the caller releases
	// them through Response.Release. Nil means no budget.
	BodyReserver BodyReserver
}

// Request describes one GET fetch.
type Request struct {
	// URL is the absolute http or https address to fetch.
	URL string
	// Headers are sent in addition to the defaults. Accept-Encoding cannot be overridden.
	Headers map[string]string
	// Timeout bounds the whole fetch, including redirects and the body. Zero means 30 s.
	Timeout time.Duration
	// SkipTLSVerify disables certificate verification for this request only.
	SkipTLSVerify bool
}

// Response is the result of a completed fetch.
type Response struct {
	// FinalURL is the URL of the last hop.
	FinalURL *url.URL
	// Status is the HTTP status code of the final response. Non-2xx codes are not errors.
	Status int
	// Header holds the final response's headers.
	Header http.Header
	// ContentType is the lower-case media type of the final response, without parameters.
	ContentType string
	// Charset is the encoding name the body was decoded from, empty when the body was not decoded.
	Charset string
	// Body is the decoded response body, decoded to UTF-8 for textual media types.
	Body []byte
	// Redirects is the number of redirect hops followed.
	Redirects int
	// Release gives back the resident-body reservation that Body is charged to. It is never nil, it is idempotent, and it
	// does nothing when the fetcher has no BodyReserver. Call it once Body is no longer needed.
	Release func()
}

// Fetcher fetches URLs through one configured backend. It is safe for concurrent use.
type Fetcher struct {
	backend         *backend
	allowPrivate    bool
	maxBodyBytes    int64
	maxPDFBodyBytes int64
	bodies          BodyReserver
}

// New returns a Fetcher configured by opts.
//
// It returns an error when opts.TLSProfile is not "", "chrome", "firefox", or "std". It also returns an error
// when opts.Egress is combined with BaseDialer or Resolver, or when opts.BaseDialer is a custom dialer
// without an explicit Resolver.
func New(opts Options) (*Fetcher, error) {
	var resolver netutil.Resolver = net.DefaultResolver
	if opts.Resolver != nil {
		resolver = opts.Resolver
	}
	var base egress.Dialer = egress.DirectDialer{}
	if opts.BaseDialer != nil {
		base = opts.BaseDialer
	}
	if opts.Egress != nil {
		if opts.BaseDialer != nil || opts.Resolver != nil {
			return nil, errors.New("fetcher: Options.Egress cannot be combined with BaseDialer or Resolver")
		}
		resolver = opts.Egress
		base = opts.Egress
	}
	if _, direct := opts.BaseDialer.(egress.DirectDialer); opts.BaseDialer != nil && !direct && opts.Resolver == nil {
		return nil, errors.New("a custom BaseDialer requires an explicit Resolver (or use Options.Egress)")
	}
	cached := netutil.NewCachedResolver(resolver, opts.DNSCacheEntries, dnsCacheTTL)
	pinned := netutil.NewPinnedDialer(cached, base, opts.AllowPrivate)

	b, err := newBackend(opts.TLSProfile, pinned)
	if err != nil {
		return nil, err
	}

	f := &Fetcher{
		backend:         b,
		allowPrivate:    opts.AllowPrivate,
		maxBodyBytes:    opts.MaxBodyBytes,
		maxPDFBodyBytes: opts.MaxPDFBodyBytes,
		bodies:          opts.BodyReserver,
	}
	if f.maxBodyBytes <= 0 {
		f.maxBodyBytes = defaultMaxBodyBytes
	}
	if f.maxPDFBodyBytes <= 0 {
		f.maxPDFBodyBytes = defaultMaxPDFBodyBytes
	}
	return f, nil
}

// Close releases the fetcher's idle connections. A later Fetch creates new clients.
func (f *Fetcher) Close() {
	f.backend.close()
}

// Fetch performs a GET of req.URL, following redirects with per-hop validation.
//
// It returns SSRF_BLOCKED when a hop is refused by the SSRF policy, UPSTREAM_TIMEOUT when
// req.Timeout expires, BODY_TOO_LARGE when the decoded body exceeds its cap, and FETCH_FAILED
// for other failures.
func (f *Fetcher) Fetch(ctx context.Context, req Request) (*Response, error) {
	timeout := req.Timeout
	if timeout == 0 {
		timeout = defaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	target, err := netutil.NormalizeURL(req.URL)
	if err != nil {
		return nil, err
	}
	if err := f.checkTarget(target); err != nil {
		return nil, err
	}

	client, err := f.backend.sender(req.SkipTLSVerify)
	if err != nil {
		return nil, rcerr.Wrap(rcerr.CodeFetchFailed, "create HTTP client", err)
	}
	headers := f.backend.requestHeaders(req.Headers)

	for redirects := 0; ; redirects++ {
		resp, err := get(ctx, client, target, headers)
		if err != nil {
			return nil, failure(ctx, err)
		}

		next, isRedirect, err := redirectTarget(target, resp)
		if err != nil {
			_ = resp.Body.Close()
			return nil, err
		}
		if !isRedirect {
			return f.finish(ctx, resp, target, redirects)
		}
		_ = resp.Body.Close()

		if redirects == maxRedirects {
			return nil, rcerr.New(rcerr.CodeFetchFailed, "too many redirects")
		}
		if err := f.checkTarget(next); err != nil {
			return nil, err
		}
		if !keepsCredentials(target, next) {
			stripCredentials(headers)
		}
		target = next
	}
}

// finish reserves the resident-body budget for the final response body, reads and decodes it, and hands the
// reservation to the Response. Every other exit, an error or a panic, releases the reservation first.
func (f *Fetcher) finish(ctx context.Context, resp *http.Response, finalURL *url.URL, redirects int) (*Response, error) {
	defer func() { _ = resp.Body.Close() }()

	contentType := resp.Header.Get("Content-Type")
	mediaType := mediaTypeOf(contentType)
	limit := f.maxBodyBytes
	if mediaType == "application/pdf" {
		limit = f.maxPDFBodyBytes
	}

	charge, err := f.reserveBody(ctx, resp, limit)
	if err != nil {
		return nil, err
	}
	handed := false
	defer func() {
		if !handed {
			charge.release()
		}
	}()

	data, err := readBodyCharged(resp.Body, resp.Header.Get("Content-Encoding"), limit, charge)
	if err != nil {
		return nil, failure(ctx, err)
	}
	data, charsetName, err := decodeCharset(data, mediaType, contentType, limit)
	if err != nil {
		return nil, err
	}
	handed = true
	return &Response{
		FinalURL:    finalURL,
		Status:      resp.StatusCode,
		Header:      resp.Header,
		ContentType: mediaType,
		Charset:     charsetName,
		Body:        data,
		Redirects:   redirects,
		Release:     releaser(charge),
	}, nil
}

// reserveBody charges the resident-body budget for the body of resp before it is read. An identity-encoded body with
// a known Content-Length reserves its size, capped at limit; any other body reserves bodyInitialReserve and grows as it
// is read. It returns nil when the fetcher has no BodyReserver.
func (f *Fetcher) reserveBody(ctx context.Context, resp *http.Response, limit int64) (*bodyCharge, error) {
	if f.bodies == nil {
		return nil, nil
	}
	initial := int64(bodyInitialReserve)
	if identityEncoded(resp.Header) && resp.ContentLength >= 0 {
		initial = min(resp.ContentLength, limit)
	}
	res, err := f.bodies.Reserve(ctx, initial)
	if err != nil {
		return nil, budgetFailure(ctx, err)
	}
	return &bodyCharge{ctx: ctx, res: res, reserved: initial, limit: limit}, nil
}

// releaser returns an idempotent function that releases charge. It is safe on a nil charge.
func releaser(charge *bodyCharge) func() {
	var once sync.Once
	return func() { once.Do(charge.release) }
}

// identityEncoded reports whether a response header names no content coding, so the body is sent as is.
func identityEncoded(h http.Header) bool {
	switch strings.ToLower(strings.TrimSpace(h.Get("Content-Encoding"))) {
	case "", "identity":
		return true
	}
	return false
}

// budgetFailure maps a refused resident-body reservation to QUEUE_TIMEOUT. When ctx itself has ended, the failure is
// mapped as any other fetch failure, so a caller that left or a deadline that passed keeps its meaning.
func budgetFailure(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return failure(ctx, err)
	}
	return rcerr.New(rcerr.CodeQueueTimeout, bodyBudgetMessage)
}

// get sends one GET for target with a copy of headers.
func get(ctx context.Context, client sender, target *url.URL, headers http.Header) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return nil, rcerr.Wrap(rcerr.CodeInvalidURL, "build request", err)
	}
	req.Header = headers.Clone()
	return client.Do(req)
}

// redirectTarget returns the absolute URL that resp redirects to.
//
// The boolean is false when resp is not a 301, 302, 303, 307, or 308 with a Location header.
func redirectTarget(base *url.URL, resp *http.Response) (*url.URL, bool, error) {
	switch resp.StatusCode {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
	default:
		return nil, false, nil
	}
	location := resp.Header.Get("Location")
	if location == "" {
		return nil, false, nil
	}
	ref, err := url.Parse(location)
	if err != nil {
		return nil, false, rcerr.Wrap(rcerr.CodeFetchFailed, "parse redirect location", err)
	}
	return base.ResolveReference(ref), true, nil
}

// checkTarget applies the per-hop scheme, hostname, and userinfo checks. IP checks happen in the dialer.
func (f *Fetcher) checkTarget(u *url.URL) error {
	if u.Scheme != "http" && u.Scheme != "https" {
		return rcerr.New(rcerr.CodeInvalidURL, "scheme must be http or https")
	}
	if u.Hostname() == "" {
		return rcerr.New(rcerr.CodeInvalidURL, "host is required")
	}
	if u.User != nil {
		return rcerr.New(rcerr.CodeInvalidURL, "userinfo is not allowed")
	}
	if !f.allowPrivate && netutil.IsBlockedHostname(u.Hostname()) {
		return rcerr.New(rcerr.CodeSSRFBlocked, "hostname is blocked")
	}
	return nil
}

// sameRegistrableDomain reports whether a and b share an eTLD+1, comparing exact hosts when either has none.
func sameRegistrableDomain(a, b *url.URL) bool {
	hostA := strings.ToLower(a.Hostname())
	hostB := strings.ToLower(b.Hostname())
	domainA, errA := publicsuffix.EffectiveTLDPlusOne(hostA)
	domainB, errB := publicsuffix.EffectiveTLDPlusOne(hostB)
	if errA != nil || errB != nil {
		return hostA == hostB
	}
	return domainA == domainB
}

// keepsCredentials reports whether the credential headers of a request to from may follow a redirect to to. They do not
// follow an https to http hop, a hop to another registrable domain, or a hop between hosts without a registrable domain
// whose port differs. The caller strips them for the rest of the chain, so a later hop never gets them back.
func keepsCredentials(from, to *url.URL) bool {
	if from.Scheme == "https" && to.Scheme == "http" {
		return false
	}
	if !sameRegistrableDomain(from, to) {
		return false
	}
	if _, err := publicsuffix.EffectiveTLDPlusOne(strings.ToLower(from.Hostname())); err != nil {
		return effectivePort(from) == effectivePort(to)
	}
	return true
}

// effectivePort returns the port of u, or the default port of its scheme when the URL names none.
func effectivePort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	if u.Scheme == "https" {
		return "443"
	}
	return "80"
}

// stripCredentials removes the request headers that must not leave their registrable domain.
func stripCredentials(h http.Header) {
	h.Del("Authorization")
	h.Del("Cookie")
	h.Del("Proxy-Authorization")
}

// failure maps err to an rcerr. An rcerr already in err's chain is returned unchanged, so a
// SSRF_BLOCKED from the dialer surfaces as-is. Deadline expiry maps to UPSTREAM_TIMEOUT, including
// a FETCH_FAILED that wraps it: a body stalled inside a content decoder reports that way.
func failure(ctx context.Context, err error) error {
	var rc *rcerr.Error
	if errors.As(err, &rc) {
		if rc.Code == rcerr.CodeFetchFailed && errors.Is(err, context.DeadlineExceeded) {
			return rcerr.Wrap(rcerr.CodeUpstreamTimeout, "fetch timed out", err)
		}
		return rc
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return rcerr.Wrap(rcerr.CodeUpstreamTimeout, "fetch timed out", err)
	}
	return rcerr.Wrap(rcerr.CodeFetchFailed, "fetch failed", err)
}

// mediaTypeOf returns the lower-case media type of a Content-Type value, without parameters.
func mediaTypeOf(contentType string) string {
	base, _, _ := strings.Cut(contentType, ";")
	return strings.ToLower(strings.TrimSpace(base))
}
