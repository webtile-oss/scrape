// Package httpapi serves the webtile-scrape REST API: the POST /v1 scrape, batch and map operations, the health and metrics
// documents, and the optional Streamable HTTP MCP endpoint at /mcp.
//
// The wire contract is docs/API_AND_MCP_SPEC.md sections 3, 3b and 4. Every failed request answers with an
// ErrorResponse.
package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/webtile-oss/scrape/internal/rcerr"
	"github.com/webtile-oss/scrape/internal/service"
)

const (
	livenessPath  = "/health/liveness"
	readinessPath = "/health/readiness"
	metricsPath   = "/metrics"
	scrapePath    = "/v1/scrape"
	batchPath     = "/v1/batch"
	mapPath       = "/v1/map"
	mcpPath       = "/mcp"
	shutdownPath  = "/v1/daemon/shutdown"

	// requestGrace is added to a request's timeoutMs to form the deadline of its service call.
	requestGrace = 10 * time.Second
)

// Route defines one HTTP endpoint mounted on the handler: the exact path, the sole HTTP method it accepts, and the
// handler function invoked after platform middleware (panic recovery, Host validation, Bearer auth).
type Route struct {
	Path    string
	Method  string
	Handler http.HandlerFunc
}

// Config configures NewHandler.
type Config struct {
	// Service runs every operation. It is required.
	Service service.Service
	// AuthToken is the Bearer token that RequireAuth checks. An empty token rejects every request when RequireAuth is set.
	AuthToken string
	// RequireAuth requires "Authorization: Bearer <AuthToken>" on every route except GET /health/liveness.
	RequireAuth bool
	// CheckHost refuses a Host header other than 127.0.0.1, [::1], localhost (any port) and AllowedHosts.
	CheckHost bool
	// AllowedHosts lists extra host names that CheckHost accepts. Ports are ignored and the comparison is
	// case-insensitive. An entry that is not a valid host name is ignored.
	AllowedHosts []string
	// MCP serves every method of /mcp. Nil means /mcp is not found.
	MCP http.Handler
	// ExtraRoutes registers additional endpoints alongside the core platform routes (/health/*, /metrics, /mcp) and the
	// Webtile Scrape routes (/v1/scrape, /v1/batch, /v1/map). Entries with an empty Path or Method, a nil Handler, or a Path
	// already owned by a built-in route (including /mcp) or an earlier ExtraRoute are ignored.
	ExtraRoutes []Route
	// Logger receives the panic records and the records of internal failures. Nil means slog.Default().
	Logger *slog.Logger
	// Shutdown, when set, serves POST /v1/daemon/shutdown: it answers 202 and then calls Shutdown so the daemon exits
	// gracefully. A newer binary uses it to replace an outdated auto-started daemon. The route requires a JSON body, so a
	// browser cannot reach it with a cross-site form post, and it sits behind the same Host and Bearer checks as the
	// other routes.
	Shutdown func()
}

// NewHandler returns the HTTP handler for cfg. The middleware runs in this order: panic recovery, the drain of an unread
// request body, the Host check when CheckHost is set, the Bearer check when RequireAuth is set, and then the routes. The handler never sends CORS
// headers.
func NewHandler(cfg Config) http.Handler {
	h := &handler{svc: cfg.Service, mcp: cfg.MCP, logger: cfg.Logger}
	if h.logger == nil {
		h.logger = slog.Default()
	}
	h.routes = make(map[string]route, 6+len(cfg.ExtraRoutes))
	h.mountRoutes(h.coreRoutes())
	h.mountRoutes(h.scrapeRoutes())
	if cfg.Shutdown != nil {
		h.mountRoutes([]Route{{Path: shutdownPath, Method: http.MethodPost, Handler: h.shutdownHandler(cfg.Shutdown)}})
	}
	h.mountRoutes(cfg.ExtraRoutes)

	var next http.Handler = h
	if cfg.RequireAuth {
		next = h.requireBearer(cfg.AuthToken, next)
	}
	if cfg.CheckHost {
		next = h.checkHost(allowedHosts(cfg.AllowedHosts), next)
	}
	return h.recoverPanics(drainUnreadBody(next))
}

// coreRoutes returns the platform endpoints owned by every daemon instance (/health/liveness, /health/readiness, /metrics).
// /mcp is dispatched separately because it accepts multiple HTTP methods.
func (h *handler) coreRoutes() []Route {
	return []Route{
		{Path: livenessPath, Method: http.MethodGet, Handler: h.liveness},
		{Path: readinessPath, Method: http.MethodGet, Handler: h.readiness},
		{Path: metricsPath, Method: http.MethodGet, Handler: h.metrics},
	}
}

// scrapeRoutes returns the Webtile Scrape REST endpoints (/v1/scrape, /v1/batch, /v1/map).
func (h *handler) scrapeRoutes() []Route {
	return []Route{
		{Path: scrapePath, Method: http.MethodPost, Handler: h.scrape},
		{Path: batchPath, Method: http.MethodPost, Handler: h.batch},
		{Path: mapPath, Method: http.MethodPost, Handler: h.mapURLs},
	}
}

// mountRoutes registers valid routes on h without overwriting any previously registered path or /mcp.
func (h *handler) mountRoutes(routes []Route) {
	for _, rt := range routes {
		if rt.Path == "" || rt.Method == "" || rt.Handler == nil || rt.Path == mcpPath {
			continue
		}
		if _, exists := h.routes[rt.Path]; exists {
			continue
		}
		h.routes[rt.Path] = route{method: rt.Method, serve: rt.Handler}
	}
}

// handler routes requests to the service. It is built by NewHandler and is safe for concurrent use.
type handler struct {
	svc    service.Service
	mcp    http.Handler
	logger *slog.Logger
	routes map[string]route
}

// route is one endpoint of the REST API: the only method it accepts and the function that serves it.
type route struct {
	method string
	serve  http.HandlerFunc
}

// readinessBody is the readiness document. Its JSON names are part of the wire contract.
type readinessBody struct {
	Status           string `json:"status"`
	BrowserAvailable bool   `json:"browserAvailable"`
	EgressMode       string `json:"egressMode"`
}

// ServeHTTP dispatches the request to its route. Unknown paths answer 404 and a wrong method answers 405 with an Allow
// header. /mcp goes to the MCP handler whatever the method, and answers 404 when no MCP handler is configured. A GET
// route never reads its body, so a request that carries one is answered with Connection: close.
func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == mcpPath {
		h.serveMCP(w, r)
		return
	}
	rt, ok := h.routes[r.URL.Path]
	switch {
	case !ok:
		h.notFound(w, r)
	case r.Method != rt.method:
		w.Header().Set("Allow", rt.method)
		h.refuseUnread(w, r, http.StatusMethodNotAllowed, string(rcerr.CodeInvalidRequest), "method not allowed")
	case rt.method == http.MethodGet:
		closeUnreadBody(w, r)
		rt.serve(w, r)
	default:
		rt.serve(w, r)
	}
}

// serveMCP sends a request of /mcp to the MCP handler. A POST has its whole body read first, under the body read deadline,
// so the MCP handler never waits on a client that stopped sending: the body is then served from memory. A request of any
// other method has no body to read, so it reaches the MCP handler as it is, with Connection: close when it carries a body.
func (h *handler) serveMCP(w http.ResponseWriter, r *http.Request) {
	if h.mcp == nil {
		h.notFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		closeUnreadBody(w, r)
		h.mcp.ServeHTTP(w, r)
		return
	}
	var data []byte
	if !h.readBody(w, r, func(body io.Reader) error {
		var err error
		if data, err = io.ReadAll(body); err != nil {
			return decodeError(err)
		}
		return nil
	}) {
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(data))
	r.ContentLength = int64(len(data))
	h.mcp.ServeHTTP(w, r)
}

// liveness answers with the health document of the service.
func (h *handler) liveness(w http.ResponseWriter, r *http.Request) {
	h.writeJSON(w, r, http.StatusOK, h.svc.Health())
}

// shutdownHandler answers a JSON shutdown request with 202 and then calls stop.
func (h *handler) shutdownHandler(stop func()) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct{}
		if !h.readJSON(w, r, &req) {
			return
		}
		h.logger.InfoContext(r.Context(), "daemon shutdown requested")
		h.writeJSON(w, r, http.StatusAccepted, struct {
			Status string `json:"status"`
		}{Status: "stopping"})
		stop()
	}
}

// readiness answers 200 when the service is ready and 503 otherwise.
func (h *handler) readiness(w http.ResponseWriter, r *http.Request) {
	ready := h.svc.Ready()
	body := readinessBody{Status: "ready", BrowserAvailable: ready.BrowserAvailable, EgressMode: ready.EgressMode}
	status := http.StatusOK
	if !ready.Ready {
		body.Status = "not ready"
		status = http.StatusServiceUnavailable
	}
	h.writeJSON(w, r, status, body)
}

// metrics answers with the status snapshot of the service.
func (h *handler) metrics(w http.ResponseWriter, r *http.Request) {
	h.writeJSON(w, r, http.StatusOK, h.svc.Metrics())
}

// scrape runs one scrape. The service call gets the request timeoutMs plus a grace period as its deadline.
func (h *handler) scrape(w http.ResponseWriter, r *http.Request) {
	var body ScrapeRequest
	if !h.readJSON(w, r, &body) {
		return
	}
	req, err := body.ToPipeline()
	if err != nil {
		h.fail(w, r, err)
		return
	}
	ctx, cancel := withRequestDeadline(r.Context(), time.Duration(req.TimeoutMs)*time.Millisecond)
	defer cancel()
	res, err := h.svc.Scrape(ctx, req)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.writeJSON(w, r, http.StatusOK, ScrapeResponse{Success: true, Data: ScrapeDataFromResult(res, req.Formats)})
}

// batch scrapes up to 100 URLs. The service call gets the request timeoutMs plus a grace period as its deadline.
func (h *handler) batch(w http.ResponseWriter, r *http.Request) {
	var body BatchRequestWire
	if !h.readJSON(w, r, &body) {
		return
	}
	req := body.toServiceRequest()
	ctx, cancel := withRequestDeadline(r.Context(), time.Duration(req.TimeoutMs)*time.Millisecond)
	defer cancel()
	res, err := h.svc.Batch(ctx, req)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.writeJSON(w, r, http.StatusOK, res)
}

// mapURLs discovers the URLs of a site. The service call gets the request timeoutMs plus a grace period as its deadline.
func (h *handler) mapURLs(w http.ResponseWriter, r *http.Request) {
	var body MapRequestWire
	if !h.readJSON(w, r, &body) {
		return
	}
	req, err := body.toMapRequest()
	if err != nil {
		h.fail(w, r, err)
		return
	}
	ctx, cancel := withRequestDeadline(r.Context(), req.Timeout)
	defer cancel()
	start := time.Now()
	res, err := h.svc.Map(ctx, req)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.writeJSON(w, r, http.StatusOK, MapResponse{
		Success:   true,
		Links:     orEmpty(res.Links),
		Sources:   orEmpty(res.Sources),
		ElapsedMs: time.Since(start).Milliseconds(),
	})
}

// notFound answers 404 for a path that no route serves.
func (h *handler) notFound(w http.ResponseWriter, r *http.Request) {
	h.refuseUnread(w, r, http.StatusNotFound, string(rcerr.CodeInvalidRequest), "no such route")
}

// withRequestDeadline returns a context that ends after timeout plus the request grace period.
func withRequestDeadline(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, timeout+requestGrace)
}

// refuseUnread writes the error response of a request that is refused before its body is read. When the request has a
// body, the response asks net/http to close the connection (see closeUnreadBody).
func (h *handler) refuseUnread(w http.ResponseWriter, r *http.Request, status int, code, msg string) {
	closeUnreadBody(w, r)
	h.writeError(w, r, status, code, msg)
}

// closeUnreadBody prepares the response to a request that carries a body the handler does not read. Otherwise net/http
// reads the body before it sends the response, and a client that sends a Content-Length and then no bytes holds the
// response back. The Connection: close header makes net/http skip that read. After the answer, net/http drains the unread
// body, and nothing else bounds that drain, so the read deadline of bodyReadTimeout is set here: the drain gives up and the
// connection closes. The deadline is set before the answer is written. A request without a body is left alone, so a GET of
// /mcp without a body, the event stream, keeps no deadline.
func closeUnreadBody(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength == 0 {
		return
	}
	w.Header().Set("Connection", "close")
	// A writer that cannot set the deadline (http.ErrNotSupported, as in tests) keeps the connection until the client closes it.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(bodyReadTimeout))
}

// writeJSON writes v as the JSON body of a response with status. Every JSON response is sent with these headers. The
// body is not HTML-escaped: <, > and & stay as they are, which keeps the body small and is safe because it is never
// embedded in a page.
func (h *handler) writeJSON(w http.ResponseWriter, r *http.Request, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		h.logger.DebugContext(r.Context(), "response not written", "path", r.URL.Path, "error", err)
	}
}
