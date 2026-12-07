package client

import (
	"errors"
	"net/http"
	"testing"

	"github.com/webtile-oss/scrape/internal/rcerr"
)

// TestStatusErrorKeepsKnownCodes checks that a failed answer with a known rcerr code keeps the code and message.
func TestStatusErrorKeepsKnownCodes(t *testing.T) {
	t.Parallel()

	for code := range knownCodes {
		t.Run(string(code), func(t *testing.T) {
			t.Parallel()

			body := []byte(`{"success":false,"code":"` + string(code) + `","error":"detail for ` + string(code) + `"}`)
			err := statusError(http.StatusBadRequest, body)
			var rc *rcerr.Error
			if !errors.As(err, &rc) {
				t.Fatalf("statusError = %T %v, want an rcerr error", err, err)
			}
			if rc.Code != code || rc.Message != "detail for "+string(code) {
				t.Errorf("statusError = %s %q, want %s %q", rc.Code, rc.Message, code, "detail for "+string(code))
			}
		})
	}
}

// TestStatusErrorMapsUnknownAnswersToInternal checks that an unknown code, a body that is not an ErrorResponse and a
// missing code all become INTERNAL_ERROR, and that the message names the status but never the body.
func TestStatusErrorMapsUnknownAnswersToInternal(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		body string
	}{
		{name: "unknown code", body: `{"success":false,"code":"TEAPOT","error":"secret detail"}`},
		{name: "missing code", body: `{"success":false,"error":"secret detail"}`},
		{name: "not JSON", body: `<html>secret detail</html>`},
		{name: "empty body", body: ``},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := statusError(http.StatusBadGateway, []byte(tt.body))
			var rc *rcerr.Error
			if !errors.As(err, &rc) {
				t.Fatalf("statusError = %T %v, want an rcerr error", err, err)
			}
			if rc.Code != rcerr.CodeInternal {
				t.Errorf("code = %s, want INTERNAL_ERROR", rc.Code)
			}
			if rc.Message != "daemon answered HTTP 502" {
				t.Errorf("message = %q, want the status and nothing else", rc.Message)
			}
		})
	}
}
