package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestCheckHostRefusesForeignOrigin checks that a request whose Origin is not a loopback origin of the listener is refused
// with 403 FORBIDDEN_HOST, and that a request without Origin, or with a loopback Origin, is served.
func TestCheckHostRefusesForeignOrigin(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		origin string
		want   int
	}{
		{name: "no origin", origin: "", want: http.StatusOK},
		{name: "loopback origin with a port", origin: "http://127.0.0.1:4242", want: http.StatusOK},
		{name: "localhost origin", origin: "http://localhost", want: http.StatusOK},
		{name: "foreign origin", origin: "http://evil.example", want: http.StatusForbidden},
		{name: "null origin", origin: "null", want: http.StatusForbidden},
		{name: "origin with a path", origin: "http://127.0.0.1/x", want: http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			handler := NewHandler(Config{Service: newFakeService(), CheckHost: true})
			req := httptest.NewRequest(http.MethodGet, livenessPath, nil)
			req.Host = "127.0.0.1:4242"
			if tt.origin != "" {
				req.Header.Set("Origin", tt.origin)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tt.want {
				t.Fatalf("status = %d, want %d; body %s", rec.Code, tt.want, rec.Body.String())
			}
		})
	}
}
