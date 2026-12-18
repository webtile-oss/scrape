package httpapi

import (
	"crypto/sha256"
	"crypto/subtle"
	"io"
	"net"
	"net/http"
	"net/url"
	"runtime/debug"
	"strings"
	"time"

	"github.com/webtile-oss/scrape/internal/rcerr"
)

// forbiddenHostCode is the code of a refused Host header. It is an HTTP-layer code with no rcerr constant.
const forbiddenHostCode = "FORBIDDEN_HOST"

// drainBodyBytes bounds how much of an unread request body is read after the handler returns.
const drainBodyBytes = 1 << 20

// drainBodyTimeout bounds the drain's read of the body. It is short, so a client that declares a body and never sends
// it does not hold the connection. A body still arriving after it, or one larger than drainBodyBytes, can still end in
// a reset, which is the limit of this drain.
const drainBodyTimeout = 250 * time.Millisecond

// loopbackHosts are the Host names that every TCP listener accepts when CheckHost is set.
var loopbackHosts = []string{"127.0.0.1", "::1", "localhost"}

// drainUnreadBody reads what the handler left of the request body after the handler returns, so that net/http can close
// the connection after the response without an unread body. The response is not flushed first: net/http completes it
// after the drain. A body that reached end of file, such as one that the handler read, is not drained. A request with
// Expect: 100-continue whose body was never read is not drained either: its client has not sent the body, and the first
// read would make net/http send 100 Continue and invite the upload, so such a request is answered at once. A panic skips
// the drain, because recoverPanics answers it.
func drainUnreadBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body == nil || r.Body == http.NoBody {
			next.ServeHTTP(w, r)
			return
		}
		body := &eofTrackingBody{ReadCloser: r.Body}
		r.Body = body
		next.ServeHTTP(w, r)
		if body.sawEOF || (!body.read && expectsContinue(r)) {
			return
		}
		// A writer that cannot set the deadline keeps the default behavior of net/http, so the error is not needed. The
		// deadline is not cleared afterwards: net/http's own drain of the body, after a Connection: close answer, then fails
		// at once instead of waiting with the deadline that closeUnreadBody set. net/http sets the deadline of the next
		// request itself.
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(drainBodyTimeout))
		_, _ = io.CopyN(io.Discard, body, drainBodyBytes)
	})
}

// expectsContinue reports whether r carries Expect: 100-continue.
func expectsContinue(r *http.Request) bool {
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("Expect")), "100-continue")
}

// eofTrackingBody is a request body that records whether it was read and whether a read reached end of file.
type eofTrackingBody struct {
	io.ReadCloser
	read   bool
	sawEOF bool
}

// Read reads from the body and records the read and end of file.
func (b *eofTrackingBody) Read(p []byte) (int, error) {
	b.read = true
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		b.sawEOF = true
	}
	return n, err
}

// recoverPanics answers a panic of the wrapped handler with INTERNAL_ERROR and logs the panic value with its stack.
func (h *handler) recoverPanics(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer h.answerPanic(w, r)
		next.ServeHTTP(w, r)
	})
}

// answerPanic is deferred by recoverPanics. It recovers the panic of the request, if any, logs it with its stack and
// answers 500 INTERNAL_ERROR.
func (h *handler) answerPanic(w http.ResponseWriter, r *http.Request) {
	v := recover()
	if v == nil {
		return
	}
	h.logger.ErrorContext(r.Context(), "panic serving request",
		"path", r.URL.Path, "panic", v, "stack", string(debug.Stack()))
	h.writeError(w, r, http.StatusInternalServerError, string(rcerr.CodeInternal), "internal error")
}

// checkHost refuses with FORBIDDEN_HOST a request whose Host header is not in allowed.
func (h *handler) checkHost(allowed map[string]bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name, ok := hostName(r.Host)
		if !ok || !allowed[name] {
			h.refuseUnread(w, r, http.StatusForbidden, forbiddenHostCode, "host is not allowed on this listener")
			return
		}
		// A browser page on another origin sends Origin. Requests without one (CLI and agent clients) are not affected.
		if origin := r.Header.Get("Origin"); origin != "" && !originAllowed(origin, allowed) {
			h.refuseUnread(w, r, http.StatusForbidden, forbiddenHostCode, "origin is not allowed on this listener")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// originAllowed reports whether origin is an http or https origin, with no user information, path, query or fragment, whose
// host is in allowed. The port is ignored, as for Host.
func originAllowed(origin string, allowed map[string]bool) bool {
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	if u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	name, ok := hostName(u.Host)
	return ok && allowed[name]
}

// requireBearer refuses with UNAUTHORIZED a request that does not carry the Bearer token. GET /health/liveness is
// exempt.
func (h *handler) requireBearer(token string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isLiveness(r) || bearerMatches(r.Header.Get("Authorization"), token) {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("WWW-Authenticate", "Bearer")
		h.refuseUnread(w, r, http.StatusUnauthorized, string(rcerr.CodeUnauthorized), "missing or invalid bearer token")
	})
}

// isLiveness reports whether r is the one request that needs no token.
func isLiveness(r *http.Request) bool {
	return r.Method == http.MethodGet && r.URL.Path == livenessPath
}

// allowedHosts returns the set of host names that CheckHost accepts: the loopback names and the valid entries of extra.
func allowedHosts(extra []string) map[string]bool {
	allowed := make(map[string]bool, len(loopbackHosts)+len(extra))
	for _, host := range loopbackHosts {
		allowed[host] = true
	}
	for _, host := range extra {
		if name, ok := hostName(strings.TrimSpace(host)); ok {
			allowed[name] = true
		}
	}
	return allowed
}

// hostName returns the lower-case host name of a Host header value or of a configured host, without its port. An
// IPv6 literal must be in brackets. It reports false for a value that is not a host name.
func hostName(hostport string) (string, bool) {
	if host, _, err := net.SplitHostPort(hostport); err == nil {
		return strings.ToLower(host), true
	}
	if strings.HasPrefix(hostport, "[") && strings.HasSuffix(hostport, "]") {
		return strings.ToLower(hostport[1 : len(hostport)-1]), true
	}
	if hostport == "" || strings.Contains(hostport, ":") {
		return "", false
	}
	return strings.ToLower(hostport), true
}

// bearerMatches reports whether the Authorization header value carries the Bearer token. The scheme name is
// case-insensitive, as RFC 9110 requires.
func bearerMatches(authorization, token string) bool {
	scheme, rest, ok := strings.Cut(strings.TrimSpace(authorization), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return false
	}
	return tokensEqual(strings.TrimLeft(rest, " "), token)
}

// tokensEqual reports whether presented equals expected. Both values are hashed with SHA-256 first, so the comparison
// takes the same time for every length. An empty expected token matches nothing.
func tokensEqual(presented, expected string) bool {
	if expected == "" {
		return false
	}
	presentedSum := sha256.Sum256([]byte(presented))
	expectedSum := sha256.Sum256([]byte(expected))
	return subtle.ConstantTimeCompare(presentedSum[:], expectedSum[:]) == 1
}
