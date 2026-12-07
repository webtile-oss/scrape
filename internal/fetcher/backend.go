package fetcher

import (
	"crypto/tls"
	"fmt"
	"net/http"
	"sync"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
	tlsclient "github.com/bogdanfinn/tls-client"
	"github.com/bogdanfinn/tls-client/profiles"

	"github.com/webtile-oss/scrape/internal/netutil"
)

// stdIdleTimeout bounds how long an idle connection is kept, and how long an idle origin sender is
// kept by originPool. The tls-client backends use the same value.
const stdIdleTimeout = 30 * time.Second

// sender sends requests through one HTTP client and releases its connections on Close.
type sender interface {
	Do(req *http.Request) (*http.Response, error)
	Close()
}

// backend creates its senders lazily, once per TLS verification mode, and reuses them.
type backend struct {
	// identity holds the browser User-Agent and Client Hints headers; nil for the std backend.
	identity http.Header
	build    func(skipTLSVerify bool) (sender, error)

	mu sync.Mutex
	// senders is indexed by 0 (verify TLS) and 1 (skip TLS verification).
	senders [2]sender
}

// newBackend returns the backend for profile, dialing only through dialer.
//
// An empty profile means "chrome".
func newBackend(profile string, dialer netutil.ContextDialer) (*backend, error) {
	switch profile {
	case "", "chrome":
		// profiles.Chrome_154 is the newest Chrome profile in tls-client v1.18.1.
		return &backend{identity: chromeIdentity(), build: tlsBuilder(profiles.Chrome_154, dialer)}, nil
	case "firefox":
		// profiles.Firefox_148 is the newest Firefox profile in tls-client v1.18.1.
		return &backend{identity: firefoxIdentity(), build: tlsBuilder(profiles.Firefox_148, dialer)}, nil
	case "std":
		return &backend{build: stdBuilder(dialer)}, nil
	default:
		return nil, fmt.Errorf("fetcher: unknown TLS profile %q", profile)
	}
}

// sender returns the client for the requested TLS verification mode, creating it on first use.
func (b *backend) sender(skipTLSVerify bool) (sender, error) {
	idx := 0
	if skipTLSVerify {
		idx = 1
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.senders[idx] == nil {
		s, err := b.build(skipTLSVerify)
		if err != nil {
			return nil, err
		}
		b.senders[idx] = s
	}
	return b.senders[idx], nil
}

// close releases every created client; the next sender call creates a new one.
func (b *backend) close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i, s := range b.senders {
		if s != nil {
			s.Close()
			b.senders[i] = nil
		}
	}
}

// requestHeaders returns the default headers merged with the caller's headers.
//
// Caller headers override defaults for every key except Accept-Encoding, which is always the default.
func (b *backend) requestHeaders(caller map[string]string) http.Header {
	h := http.Header{
		"Accept":          {"text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8"},
		"Accept-Language": {"en-US,en;q=0.9"},
		"Accept-Encoding": {"gzip, deflate, br, zstd"},
	}
	for key, values := range b.identity {
		h[key] = values
	}
	for key, value := range caller {
		canonical := http.CanonicalHeaderKey(key)
		if canonical == "Accept-Encoding" {
			continue
		}
		h.Set(canonical, value)
	}
	return h
}

// chromeIdentity returns the User-Agent and Client Hints for Chrome 154, the major version of profiles.Chrome_154.
func chromeIdentity() http.Header {
	return http.Header{
		"User-Agent":         {"Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/154.0.0.0 Safari/537.36"},
		"Sec-Ch-Ua":          {`"Chromium";v="154", "Google Chrome";v="154", "Not:A-Brand";v="99"`},
		"Sec-Ch-Ua-Mobile":   {"?0"},
		"Sec-Ch-Ua-Platform": {`"Linux"`},
	}
}

// firefoxIdentity returns the User-Agent for Firefox 148, the major version of profiles.Firefox_148.
func firefoxIdentity() http.Header {
	return http.Header{
		"User-Agent": {"Mozilla/5.0 (X11; Linux x86_64; rv:148.0) Gecko/20100101 Firefox/148.0"},
	}
}

// tlsBuilder returns a constructor for senders that fingerprint as profile, one tls-client per origin.
func tlsBuilder(profile profiles.ClientProfile, dialer netutil.ContextDialer) func(skipTLSVerify bool) (sender, error) {
	return func(skipTLSVerify bool) (sender, error) {
		return newOriginPool(func() (sender, error) {
			return newTLSSender(profile, dialer, skipTLSVerify)
		}), nil
	}
}

// newTLSSender returns a tls-client sender that fingerprints as profile.
func newTLSSender(profile profiles.ClientProfile, dialer netutil.ContextDialer, skipTLSVerify bool) (sender, error) {
	idleTimeout := stdIdleTimeout
	options := []tlsclient.HttpClientOption{
		tlsclient.WithClientProfile(profile),
		tlsclient.WithDialContext(dialer.DialContext),
		tlsclient.WithNotFollowRedirects(),
		tlsclient.WithDisableHttp3(),
		// The request context carries the timeout, so the client itself has no deadline.
		tlsclient.WithTimeoutMilliseconds(0),
		tlsclient.WithTransportOptions(&tlsclient.TransportOptions{IdleConnTimeout: &idleTimeout}),
	}
	if skipTLSVerify {
		options = append(options, tlsclient.WithInsecureSkipVerify())
	}
	client, err := tlsclient.NewHttpClient(tlsclient.NewNoopLogger(), options...)
	if err != nil {
		return nil, fmt.Errorf("create tls client: %w", err)
	}
	return tlsSender{client: client}, nil
}

// stdBuilder returns a constructor for net/http senders that dial only through dialer.
func stdBuilder(dialer netutil.ContextDialer) func(skipTLSVerify bool) (sender, error) {
	return func(skipTLSVerify bool) (sender, error) {
		transport := &http.Transport{
			DialContext:        dialer.DialContext,
			ForceAttemptHTTP2:  true,
			DisableCompression: true,
			Proxy:              nil,
			IdleConnTimeout:    stdIdleTimeout,
		}
		if skipTLSVerify {
			transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // The caller explicitly requested skip-TLS-verify for this request.
		}
		client := &http.Client{Transport: transport, CheckRedirect: noRedirect}
		return stdSender{client: client, transport: transport}, nil
	}
}

// noRedirect stops the client at the first redirect response so Fetch can validate each hop.
func noRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// tlsSender adapts a tls-client HTTP client, which speaks fhttp types, to net/http types.
type tlsSender struct {
	client tlsclient.HttpClient
}

// Do sends req through the tls-client and returns its response as a net/http response.
func (s tlsSender) Do(req *http.Request) (*http.Response, error) {
	fReq, err := fhttp.NewRequestWithContext(req.Context(), req.Method, req.URL.String(), nil)
	if err != nil {
		return nil, err
	}
	fReq.Header = fhttp.Header(req.Header)

	resp, err := s.client.Do(fReq)
	if err != nil {
		return nil, err
	}
	return &http.Response{
		Status:        resp.Status,
		StatusCode:    resp.StatusCode,
		Header:        http.Header(resp.Header),
		Body:          resp.Body,
		ContentLength: resp.ContentLength,
	}, nil
}

// Close releases the tls-client's connections.
func (s tlsSender) Close() {
	s.client.Close()
}

// stdSender is a net/http client that owns its transport.
type stdSender struct {
	client    *http.Client
	transport *http.Transport
}

// Do sends req through the net/http client.
func (s stdSender) Do(req *http.Request) (*http.Response, error) {
	return s.client.Do(req)
}

// Close closes the transport's idle connections.
func (s stdSender) Close() {
	s.transport.CloseIdleConnections()
}
