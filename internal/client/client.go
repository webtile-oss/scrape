// Package client reaches a running webtile-scrape daemon over its REST API (docs/API_AND_MCP_SPEC.md section 3). The MCP
// server of "webtile-scrape mcp" runs the operations through a Client, so the daemon does the work and the stdio process
// only forwards it.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/webtile-oss/scrape/internal/brand"
	"github.com/webtile-oss/scrape/internal/httpapi"
	"github.com/webtile-oss/scrape/internal/mapcrawl"
	"github.com/webtile-oss/scrape/internal/pipeline"
	"github.com/webtile-oss/scrape/internal/rcerr"
	"github.com/webtile-oss/scrape/internal/service"
)

// ErrDaemonUnreachable reports that the daemon did not accept the connection of a request: the dial to its Unix socket or
// TCP address failed, for example because the socket file is missing or refuses connections. No byte of the request was
// sent, so the request can be sent again once a daemon answers. A failure of the request after it was sent does not
// match it.
var ErrDaemonUnreachable = errors.New("client: daemon unreachable")

const (
	// unixHost is the request host for a Unix socket connection. A socket has no host name, so the request URL carries
	// this fixed one.
	unixHost = brand.BinaryName
	// dialTimeout bounds one dial of the daemon.
	dialTimeout = 5 * time.Second
	// maxIdleConns bounds the idle connections that are kept for reuse.
	maxIdleConns = 4

	livenessPath  = "/health/liveness"
	readinessPath = "/health/readiness"
	scrapePath    = "/v1/scrape"
	batchPath     = "/v1/batch"
	mapPath       = "/v1/map"
)

// maxResponseBytes caps the body of one response, successful or failed. A 100-URL batch with three formats and 100000
// characters per page is larger than 64 MiB once its CJK text and escaped markup are counted, so the cap is 256 MiB. It is
// a variable so that tests can shorten it.
var maxResponseBytes int64 = 256 << 20

// Options configures New.
type Options struct {
	// SocketPath is the Unix socket of the daemon. When it is set, every request uses this socket and BaseURL is ignored.
	SocketPath string
	// BaseURL is the address of the daemon's TCP listener, for example "http://127.0.0.1:4242". It is used when SocketPath
	// is empty.
	BaseURL string
	// AuthToken is sent as "Authorization: Bearer <token>" with every request when it is not empty.
	AuthToken string
	// Logger receives debug records of failed requests. Nil means slog.Default().
	Logger *slog.Logger
}

// Client calls the REST API of one daemon. It is safe for concurrent use.
type Client struct {
	http      *http.Client
	baseURL   string
	authToken string
	logger    *slog.Logger
}

// New returns a Client for opts. It returns an error when neither SocketPath nor BaseURL is set, or when BaseURL is not
// an absolute URL.
func New(opts Options) (*Client, error) {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	c := &Client{authToken: opts.AuthToken, logger: logger}
	switch {
	case opts.SocketPath != "":
		c.baseURL = "http://" + unixHost
		c.http = &http.Client{Transport: newTransport(unixDialer(opts.SocketPath))}
	case opts.BaseURL != "":
		base, err := parseBaseURL(opts.BaseURL)
		if err != nil {
			return nil, err
		}
		c.baseURL = base
		c.http = &http.Client{Transport: newTransport(tcpDialer)}
	default:
		return nil, errors.New("client: a socket path or a base URL is required")
	}
	return c, nil
}

// newTransport returns the transport of every Client. It speaks HTTP/1.1 only, keeps a few idle connections and uses
// no proxy from the environment, because the daemon is always local.
func newTransport(dial func(ctx context.Context, network, address string) (net.Conn, error)) *http.Transport {
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	return &http.Transport{
		DialContext:  dial,
		MaxIdleConns: maxIdleConns,
		Protocols:    &protocols,
	}
}

// unixDialer returns a dial function that always connects to the Unix socket at path.
func unixDialer(path string) func(ctx context.Context, network, address string) (net.Conn, error) {
	return func(ctx context.Context, _, _ string) (net.Conn, error) {
		d := net.Dialer{Timeout: dialTimeout}
		return d.DialContext(ctx, "unix", path)
	}
}

// tcpDialer dials network and address with the dialTimeout bound.
func tcpDialer(ctx context.Context, network, address string) (net.Conn, error) {
	d := net.Dialer{Timeout: dialTimeout}
	return d.DialContext(ctx, network, address)
}

// parseBaseURL returns raw without a trailing slash. It returns an error when raw has no scheme or no host.
func parseBaseURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("client: base URL %q must be an absolute URL such as http://127.0.0.1:4242", raw)
	}
	return strings.TrimSuffix(raw, "/"), nil
}

// Health calls GET /health/liveness and returns the version that the daemon reports.
func (c *Client) Health(ctx context.Context) (string, error) {
	var out service.Health
	if err := c.do(ctx, http.MethodGet, livenessPath, nil, &out); err != nil {
		return "", err
	}
	return out.Version, nil
}

// Readiness calls GET /health/readiness and returns the daemon's readiness status and egress mode.
func (c *Client) Readiness(ctx context.Context) (service.Readiness, error) {
	var wire struct {
		Status           string `json:"status"`
		BrowserAvailable bool   `json:"browserAvailable"`
		EgressMode       string `json:"egressMode"`
	}
	if err := c.do(ctx, http.MethodGet, readinessPath, nil, &wire); err != nil {
		return service.Readiness{}, err
	}
	return service.Readiness{
		Ready:            wire.Status == "ready",
		BrowserAvailable: wire.BrowserAvailable,
		EgressMode:       wire.EgressMode,
	}, nil
}

// Scrape runs req on the daemon and returns the requested output fields with metadata.
func (c *Client) Scrape(ctx context.Context, req pipeline.Request) (*pipeline.Result, error) {
	var out httpapi.ScrapeResponse
	if err := c.post(ctx, scrapePath, scrapeRequestFromPipeline(req), &out); err != nil {
		return nil, err
	}
	return resultFromScrapeData(out.Data), nil
}

// Batch runs req on the daemon and returns the batch summary with its items in input order.
func (c *Client) Batch(ctx context.Context, req service.BatchRequest) (*service.BatchResult, error) {
	var out service.BatchResult
	if err := c.post(ctx, batchPath, batchRequestFromService(req), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Map runs req on the daemon and returns the discovered links and their sources.
func (c *Client) Map(ctx context.Context, req mapcrawl.Request) (*mapcrawl.Result, error) {
	var out httpapi.MapResponse
	if err := c.post(ctx, mapPath, mapRequestFromMapcrawl(req), &out); err != nil {
		return nil, err
	}
	return &mapcrawl.Result{Links: out.Links, Sources: out.Sources}, nil
}

// post encodes in as the JSON body of a POST to path and decodes the successful answer into out.
func (c *Client) post(ctx context.Context, path string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return fmt.Errorf("client: encode request for %s: %w", path, err)
	}
	return c.do(ctx, http.MethodPost, path, body, out)
}

// do sends one request and decodes a successful answer into out. body is nil for a request without one. A failed
// answer becomes the rcerr error of its ErrorResponse, and a transport failure becomes INTERNAL_ERROR, except that a
// cancelled or expired context is returned as its own error.
func (c *Client) do(ctx context.Context, method, path string, body []byte, out any) error {
	var payload io.Reader
	if body != nil {
		payload = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, payload)
	if err != nil {
		return fmt.Errorf("client: build request for %s: %w", path, err)
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.authToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.authToken)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return c.transportFailure(ctx, path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return c.transportFailure(ctx, path, err)
	}
	if int64(len(data)) > maxResponseBytes {
		return rcerr.New(rcerr.CodeBodyTooLarge, "daemon response exceeds the client limit of 256 MiB; ask for fewer formats, a smaller maxChars or fewer URLs")
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode > 299 {
		return statusError(resp.StatusCode, resp.Header, data)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		c.logger.DebugContext(ctx, "daemon answer is not valid JSON", "path", path, "error", err)
		return rcerr.New(rcerr.CodeInternal, "daemon returned a response that is not valid JSON")
	}
	return nil
}

// transportFailure returns the error of a request that got no complete answer. A context that ended is returned
// wrapped, so that errors.Is still matches context.Canceled or context.DeadlineExceeded. Any other failure is reported
// as INTERNAL_ERROR "daemon unreachable". A failed dial also matches ErrDaemonUnreachable.
func (c *Client) transportFailure(ctx context.Context, path string, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("client: %s: %w", path, ctxErr)
	}
	c.logger.DebugContext(ctx, "daemon request failed", "path", path, "error", err)
	rc := rcerr.New(rcerr.CodeInternal, "daemon unreachable: "+err.Error())
	if isDialFailure(err) {
		return &unreachableError{rc: rc, dial: err}
	}
	return rc
}

// isDialFailure reports whether err is a failure to dial the daemon, which is a net.OpError whose operation is dial.
func isDialFailure(err error) bool {
	var opErr *net.OpError
	return errors.As(err, &opErr) && opErr.Op == "dial"
}

// unreachableError is the INTERNAL_ERROR of a failed dial. It keeps the rcerr error for the MCP answer, and it also matches
// ErrDaemonUnreachable and unwraps to the dial error.
type unreachableError struct {
	rc   *rcerr.Error
	dial error
}

// Error returns the message of the rcerr error.
func (e *unreachableError) Error() string {
	return e.rc.Error()
}

// Unwrap returns the rcerr error, the sentinel ErrDaemonUnreachable and the dial error.
func (e *unreachableError) Unwrap() []error {
	return []error{e.rc, ErrDaemonUnreachable, e.dial}
}
