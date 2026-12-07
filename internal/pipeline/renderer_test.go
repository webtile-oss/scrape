package pipeline

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/webtile-oss/scrape/internal/rcerr"
)

// headerCheckRenderer is a Renderer that also implements HeaderChecker, with a configured answer.
type headerCheckRenderer struct {
	*fakeRenderer
	checkErr error
}

// CheckHeaders returns the configured error.
func (r headerCheckRenderer) CheckHeaders(_ string, _ map[string]string) error {
	return r.checkErr
}

// renderOnly hides every method of a renderer but the Renderer interface, so it is not a HeaderChecker.
type renderOnly struct {
	Renderer
}

// errHeaderRefused is the error of a renderer that refuses a Proxy-* header. Its message names the header, not its value.
var errHeaderRefused = rcerr.New(rcerr.CodeInvalidRequest, `header "Proxy-Foo" cannot be set for a browser render`)

// TestScrapeHeaderChecker checks the HeaderChecker rules: a request that forces the browser fails with the checker's
// error before any fetch or render, and an automatic escalation keeps the Tier 1 page with a warning. A renderer without
// the method is not checked.
func TestScrapeHeaderChecker(t *testing.T) {
	t.Parallel()

	const secret = "SECRET-proxy-value"
	proxyHeaders := map[string]string{"Proxy-Foo": secret}
	tests := []struct {
		name        string
		path        string
		req         Request
		checkErr    error
		noChecker   bool
		wantCode    rcerr.Code
		wantEngine  string
		wantRenders int64
		wantHits    int64
		wantWarning string
	}{
		{
			name:     "forced browser refused by the checker",
			path:     "/page",
			req:      Request{Render: RenderBrowser, Headers: proxyHeaders},
			checkErr: errHeaderRefused,
			wantCode: rcerr.CodeInvalidRequest,
		},
		{
			name:     "waitFor refused by the checker",
			path:     "/page",
			req:      Request{WaitFor: 200, Headers: proxyHeaders},
			checkErr: errHeaderRefused,
			wantCode: rcerr.CodeInvalidRequest,
		},
		{
			name:        "forced browser accepted by the checker",
			path:        "/page",
			req:         Request{Render: RenderBrowser},
			wantEngine:  engineBrowser,
			wantRenders: 1,
		},
		{
			name:        "forced browser with a renderer without the checker",
			path:        "/page",
			req:         Request{Render: RenderBrowser, Headers: proxyHeaders},
			noChecker:   true,
			wantEngine:  engineBrowser,
			wantRenders: 1,
		},
		{
			name:        "auto escalation refused by the checker keeps tier 1",
			path:        "/spa",
			req:         Request{Headers: proxyHeaders},
			checkErr:    errHeaderRefused,
			wantEngine:  engineHTTP,
			wantHits:    1,
			wantWarning: `browser escalation recommended (spa_shell) but the request headers cannot be used in the browser: header "Proxy-Foo" cannot be set for a browser render`,
		},
		{
			name:        "auto escalation accepted by the checker",
			path:        "/spa",
			req:         Request{Headers: map[string]string{"X-Api-Key": "k"}},
			wantEngine:  engineBrowser,
			wantRenders: 1,
			wantHits:    1,
		},
		{
			name:        "auto escalation with a renderer without the checker",
			path:        "/spa",
			req:         Request{Headers: proxyHeaders},
			noChecker:   true,
			wantEngine:  engineBrowser,
			wantRenders: 1,
			wantHits:    1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var hits atomic.Int64
			mux := http.NewServeMux()
			mux.HandleFunc("/page", func(w http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				writeHTML(w, http.StatusOK, articlePage)
			})
			mux.HandleFunc("/spa", func(w http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				writeHTML(w, http.StatusOK, spaShellPage)
			})
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)

			fake := &fakeRenderer{}
			var renderer Renderer = headerCheckRenderer{fakeRenderer: fake, checkErr: tt.checkErr}
			if tt.noChecker {
				renderer = renderOnly{Renderer: fake}
			}
			p := newRoutingPipeline(t, srv, Options{Renderer: renderer})

			req := tt.req
			req.URL = "http://ok.test" + tt.path
			res, err := p.Scrape(context.Background(), req)
			if tt.wantCode != "" {
				if code, _ := rcerr.CodeOf(err); code != tt.wantCode || !errors.Is(err, tt.checkErr) {
					t.Fatalf("Scrape() error = %v, want the checker error with %s", err, tt.wantCode)
				}
				if strings.Contains(err.Error(), "SECRET") {
					t.Fatalf("error %q contains a header value", err)
				}
			} else {
				if err != nil {
					t.Fatalf("Scrape() error = %v", err)
				}
				if res.Metadata.Engine != tt.wantEngine {
					t.Fatalf("Engine = %q, want %q", res.Metadata.Engine, tt.wantEngine)
				}
				if res.Metadata.Warning != tt.wantWarning {
					t.Fatalf("Warning = %q, want %q", res.Metadata.Warning, tt.wantWarning)
				}
				if strings.Contains(res.Metadata.Warning, secret) {
					t.Fatalf("Warning %q contains a header value", res.Metadata.Warning)
				}
			}
			if got := fake.calls.Load(); got != tt.wantRenders {
				t.Fatalf("renderer calls = %d, want %d", got, tt.wantRenders)
			}
			if got := hits.Load(); got != tt.wantHits {
				t.Fatalf("site hits = %d, want %d", got, tt.wantHits)
			}
		})
	}
}
