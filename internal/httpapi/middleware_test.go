package httpapi

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

// TestHostName checks how a Host header value is reduced to a host name.
func TestHostName(t *testing.T) {
	t.Parallel()
	tests := []struct {
		value  string
		want   string
		wantOK bool
	}{
		{value: "127.0.0.1:4242", want: "127.0.0.1", wantOK: true},
		{value: "127.0.0.1", want: "127.0.0.1", wantOK: true},
		{value: "[::1]:4242", want: "::1", wantOK: true},
		{value: "[::1]", want: "::1", wantOK: true},
		{value: "localhost", want: "localhost", wantOK: true},
		{value: "LOCALHOST:80", want: "localhost", wantOK: true},
		{value: "evil.example:4242", want: "evil.example", wantOK: true},
		{value: "::1", wantOK: false},
		{value: "[::1", wantOK: false},
		{value: "", wantOK: false},
	}
	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			t.Parallel()
			got, ok := hostName(tt.value)
			if ok != tt.wantOK || got != tt.want {
				t.Fatalf("hostName(%q) = (%q, %v), want (%q, %v)", tt.value, got, ok, tt.want, tt.wantOK)
			}
		})
	}
}

// TestAllowedHosts checks the host names that CheckHost accepts before the request is looked at.
func TestAllowedHosts(t *testing.T) {
	t.Parallel()
	got := allowedHosts([]string{"Example.Test:8080", "[fd00::1]", "", "a:b:c"})
	for _, name := range []string{"127.0.0.1", "::1", "localhost", "example.test", "fd00::1"} {
		if !got[name] {
			t.Errorf("allowedHosts() does not contain %q", name)
		}
	}
	if len(got) != 5 {
		t.Errorf("allowedHosts() = %v, want the three loopback names and the two valid extra entries", got)
	}
}

// TestCheckHost checks which Host headers a TCP listener accepts and that CheckHost off accepts every Host.
func TestCheckHost(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		checkHost    bool
		allowedExtra []string
		host         string
		wantStatus   int
	}{
		{name: "ipv4 with port", checkHost: true, host: "127.0.0.1:4242", wantStatus: http.StatusOK},
		{name: "ipv4 without port", checkHost: true, host: "127.0.0.1", wantStatus: http.StatusOK},
		{name: "ipv6 literal with port", checkHost: true, host: "[::1]:4242", wantStatus: http.StatusOK},
		{name: "ipv6 literal without port", checkHost: true, host: "[::1]", wantStatus: http.StatusOK},
		{name: "localhost any port", checkHost: true, host: "localhost:9999", wantStatus: http.StatusOK},
		{name: "localhost mixed case", checkHost: true, host: "LocalHost", wantStatus: http.StatusOK},
		{name: "allowed host mixed case with port", checkHost: true, allowedExtra: []string{"example.test"},
			host: "EXAMPLE.test:8080", wantStatus: http.StatusOK},
		{name: "other host", checkHost: true, host: "evil.example", wantStatus: http.StatusForbidden},
		{name: "loopback address other than 127.0.0.1", checkHost: true, host: "127.0.0.2:4242",
			wantStatus: http.StatusForbidden},
		{name: "localhost as a label prefix", checkHost: true, host: "localhost.evil.example", wantStatus: http.StatusForbidden},
		{name: "bare ipv6 without brackets", checkHost: true, host: "::1", wantStatus: http.StatusForbidden},
		{name: "empty host", checkHost: true, host: "", wantStatus: http.StatusForbidden},
		{name: "check off accepts any host", checkHost: false, host: "evil.example", wantStatus: http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := NewHandler(Config{Service: newFakeService(), CheckHost: tt.checkHost, AllowedHosts: tt.allowedExtra})
			req := httptest.NewRequest(http.MethodGet, livenessPath, nil)
			req.Host = tt.host
			rec := serve(h, req)
			assertStatus(t, rec, tt.wantStatus)
			if tt.wantStatus == http.StatusForbidden {
				assertJSONHeaders(t, rec)
				assertErrorBody(t, rec, forbiddenHostCode, "host is not allowed on this listener")
			}
		})
	}
}

// TestCheckHostAppliesToEveryRoute checks that the Host check also guards the MCP route and the liveness route.
func TestCheckHostAppliesToEveryRoute(t *testing.T) {
	t.Parallel()
	mcp := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	h := NewHandler(Config{Service: newFakeService(), MCP: mcp, CheckHost: true})
	for _, target := range []string{livenessPath, "/mcp"} {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Host = "evil.example"
		assertStatus(t, serve(h, req), http.StatusForbidden)
	}
}

// TestRequireBearer checks the Bearer rules: which Authorization values pass, which requests are exempt, and that an
// empty token rejects every request.
func TestRequireBearer(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		token         string
		method        string
		target        string
		authorization string
		wantStatus    int
	}{
		{name: "missing header", token: testToken, method: http.MethodGet, target: metricsPath, wantStatus: http.StatusUnauthorized},
		{name: "wrong scheme", token: testToken, method: http.MethodGet, target: metricsPath,
			authorization: "Basic " + testToken, wantStatus: http.StatusUnauthorized},
		{name: "wrong token", token: testToken, method: http.MethodGet, target: metricsPath,
			authorization: "Bearer wrong-token", wantStatus: http.StatusUnauthorized},
		{name: "token prefix", token: testToken, method: http.MethodGet, target: metricsPath,
			authorization: "Bearer " + testToken[:10], wantStatus: http.StatusUnauthorized},
		{name: "token with extra suffix", token: testToken, method: http.MethodGet, target: metricsPath,
			authorization: "Bearer " + testToken + "x", wantStatus: http.StatusUnauthorized},
		{name: "scheme without token", token: testToken, method: http.MethodGet, target: metricsPath,
			authorization: "Bearer", wantStatus: http.StatusUnauthorized},
		{name: "right token", token: testToken, method: http.MethodGet, target: metricsPath,
			authorization: "Bearer " + testToken, wantStatus: http.StatusOK},
		{name: "lower-case scheme", token: testToken, method: http.MethodGet, target: metricsPath,
			authorization: "bearer " + testToken, wantStatus: http.StatusOK},
		{name: "two spaces before token", token: testToken, method: http.MethodGet, target: metricsPath,
			authorization: "Bearer  " + testToken, wantStatus: http.StatusOK},
		{name: "liveness is exempt", token: testToken, method: http.MethodGet, target: livenessPath,
			wantStatus: http.StatusOK},
		{name: "liveness with POST needs the token", token: testToken, method: http.MethodPost, target: livenessPath,
			wantStatus: http.StatusUnauthorized},
		{name: "readiness needs the token", token: testToken, method: http.MethodGet, target: readinessPath,
			wantStatus: http.StatusUnauthorized},
		{name: "unknown path needs the token", token: testToken, method: http.MethodGet, target: "/nope",
			wantStatus: http.StatusUnauthorized},
		{name: "POST refused before the media type is read", token: testToken, method: http.MethodPost, target: scrapePath,
			wantStatus: http.StatusUnauthorized},
		{name: "empty configured token rejects a bare Bearer", token: "", method: http.MethodGet, target: metricsPath,
			authorization: "Bearer ", wantStatus: http.StatusUnauthorized},
		{name: "empty configured token rejects an empty header", token: "", method: http.MethodGet, target: metricsPath,
			wantStatus: http.StatusUnauthorized},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := NewHandler(Config{Service: newFakeService(), RequireAuth: true, AuthToken: tt.token})
			req := httptest.NewRequest(tt.method, tt.target, nil)
			if tt.authorization != "" {
				req.Header.Set("Authorization", tt.authorization)
			}
			rec := serve(h, req)
			assertStatus(t, rec, tt.wantStatus)
			if tt.wantStatus == http.StatusUnauthorized {
				assertJSONHeaders(t, rec)
				assertErrorBody(t, rec, "UNAUTHORIZED", "missing or invalid bearer token")
				if got := rec.Header().Get("WWW-Authenticate"); got != "Bearer" {
					t.Errorf("WWW-Authenticate = %q, want Bearer", got)
				}
			}
		})
	}
}

// TestRequireBearerOffPassesEveryRequest checks that without RequireAuth no Authorization header is needed.
func TestRequireBearerOffPassesEveryRequest(t *testing.T) {
	t.Parallel()
	rec := serve(NewHandler(Config{Service: newFakeService()}), httptest.NewRequest(http.MethodGet, metricsPath, nil))
	assertStatus(t, rec, http.StatusOK)
}

// TestTokensEqual checks the token comparison, including inputs of different lengths.
func TestTokensEqual(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		presented string
		expected  string
		want      bool
	}{
		{name: "equal", presented: "abcdef", expected: "abcdef", want: true},
		{name: "same length, different", presented: "abcdef", expected: "abcdeg", want: false},
		{name: "presented shorter", presented: "abc", expected: "abcdef", want: false},
		{name: "presented longer", presented: "abcdefgh", expected: "abcdef", want: false},
		{name: "presented empty", presented: "", expected: "abcdef", want: false},
		{name: "expected empty", presented: "abcdef", expected: "", want: false},
		{name: "both empty", presented: "", expected: "", want: false},
		{name: "prefix of a longer token", presented: "abc", expected: "abc\x00", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tokensEqual(tt.presented, tt.expected); got != tt.want {
				t.Fatalf("tokensEqual(%q, %q) = %v, want %v", tt.presented, tt.expected, got, tt.want)
			}
		})
	}
}

// TestTokensEqualRejectsSharedFirstDigestByte checks that a wrong token is rejected even when its SHA-256 digest shares
// the first byte with the digest of the right token, so a comparison of only the first byte would accept it.
func TestTokensEqualRejectsSharedFirstDigestByte(t *testing.T) {
	t.Parallel()
	const expected = "0123456789abcdef0123456789abcdef"
	want := sha256.Sum256([]byte(expected))
	for i := 0; ; i++ {
		candidate := fmt.Sprintf("wrong-%d", i)
		if candidate == expected {
			continue
		}
		if sum := sha256.Sum256([]byte(candidate)); sum[0] == want[0] {
			if tokensEqual(candidate, expected) {
				t.Fatalf("tokensEqual(%q, expected) = true; a wrong token with the same first digest byte was accepted", candidate)
			}
			return
		}
	}
}

// TestBearerMatches checks how an Authorization header is split into its scheme and token.
func TestBearerMatches(t *testing.T) {
	t.Parallel()
	tests := []struct {
		header string
		want   bool
	}{
		{header: "Bearer abc", want: true},
		{header: "bearer abc", want: true},
		{header: "  Bearer   abc  ", want: true},
		{header: "Bearerabc", want: false},
		{header: "Digest abc", want: false},
		{header: "", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.header, func(t *testing.T) {
			t.Parallel()
			if got := bearerMatches(tt.header, "abc"); got != tt.want {
				t.Fatalf("bearerMatches(%q) = %v, want %v", tt.header, got, tt.want)
			}
		})
	}
}

// TestAllowedHostsStaysNilSafe checks that a nil extra list yields exactly the loopback names.
func TestAllowedHostsStaysNilSafe(t *testing.T) {
	t.Parallel()
	got := allowedHosts(nil)
	want := map[string]bool{"127.0.0.1": true, "::1": true, "localhost": true}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("allowedHosts(nil) = %v, want %v", got, want)
	}
}
