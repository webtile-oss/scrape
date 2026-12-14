package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// TestDaemonShutdownRoute checks POST /v1/daemon/shutdown: absent without Config.Shutdown, behind the Bearer check, JSON
// only (so a cross-site form post cannot reach it), and 202 before the callback runs.
func TestDaemonShutdownRoute(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	h := NewHandler(Config{Service: newFakeService(), AuthToken: "tok", RequireAuth: true, Shutdown: func() { calls.Add(1) }})
	post := func(contentType, auth, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, shutdownPath, strings.NewReader(body))
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		return serve(h, req)
	}
	assertStatus(t, post("application/json", "", "{}"), http.StatusUnauthorized)
	if rec := post("application/x-www-form-urlencoded", "Bearer tok", "a=b"); rec.Code < 400 {
		t.Fatalf("form-encoded shutdown = %d, want a refusal", rec.Code)
	}
	if calls.Load() != 0 {
		t.Fatalf("refused requests must not shut down the daemon")
	}
	rec := post("application/json", "Bearer tok", "{}")
	assertStatus(t, rec, http.StatusAccepted)
	if !strings.Contains(rec.Body.String(), "stopping") || calls.Load() != 1 {
		t.Fatalf("shutdown answer %q, calls %d", rec.Body.String(), calls.Load())
	}

	without := NewHandler(Config{Service: newFakeService()})
	req := httptest.NewRequest(http.MethodPost, shutdownPath, strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	assertStatus(t, serve(without, req), http.StatusNotFound)
}
