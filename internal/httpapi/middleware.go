package httpapi

import (
	"crypto/sha256"
	"crypto/subtle"
	"net"
	"net/http"
	"runtime/debug"
	"strings"

	"github.com/webtile-oss/scrape/internal/rcerr"
)

// forbiddenHostCode is the code of a refused Host header. It is an HTTP-layer code with no rcerr constant.
const forbiddenHostCode = "FORBIDDEN_HOST"

// loopbackHosts are the Host names that every TCP listener accepts when CheckHost is set.
var loopbackHosts = []string{"127.0.0.1", "::1", "localhost"}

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
		next.ServeHTTP(w, r)
	})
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
