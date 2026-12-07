package pipeline

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/webtile-oss/scrape/internal/rcerr"
)

func TestCookieBlocksBrowser(t *testing.T) {
	t.Parallel()

	cookie := map[string]string{"Cookie": "sid=abc"}
	tests := []struct {
		name    string
		headers map[string]string
		target  string
		want    bool
	}{
		{name: "registrable domain", headers: cookie, target: "https://www.example.com/a", want: false},
		{name: "test tld host", headers: cookie, target: "http://ok.test/", want: false},
		{name: "second level suffix", headers: cookie, target: "https://a.example.co.uk/", want: false},
		{name: "ipv4 literal", headers: cookie, target: "http://127.0.0.1:8080/", want: true},
		{name: "ipv6 literal", headers: cookie, target: "http://[::1]:8080/", want: true},
		{name: "localhost", headers: cookie, target: "http://localhost:3000/", want: true},
		{name: "subdomain of localhost", headers: cookie, target: "http://app.localhost/", want: true},
		{name: "single label", headers: cookie, target: "http://intranet/", want: true},
		{name: "single label with trailing dot", headers: cookie, target: "http://intranet./", want: true},
		{name: "lowercase header name", headers: map[string]string{"cookie": "a=b"}, target: "http://intranet/", want: true},
		{name: "no cookie header", headers: map[string]string{"X-Api-Key": "k"}, target: "http://intranet/", want: false},
		{name: "no headers", headers: nil, target: "http://127.0.0.1/", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			u, err := url.Parse(tt.target)
			if err != nil {
				t.Fatalf("parse %q: %v", tt.target, err)
			}
			if got := cookieBlocksBrowser(tt.headers, u); got != tt.want {
				t.Fatalf("cookieBlocksBrowser(%v, %q) = %t, want %t", tt.headers, tt.target, got, tt.want)
			}
		})
	}
}

// TestScrapeRefusesCookieForBrowserOnlyRequestsWithoutRegistrableDomain checks that a request that must use the browser
// is INVALID_REQUEST when it carries a Cookie for a host without a registrable domain, before any fetch or render.
func TestScrapeRefusesCookieForBrowserOnlyRequestsWithoutRegistrableDomain(t *testing.T) {
	t.Parallel()

	srv := newSite(t)
	renderer := &fakeRenderer{}
	p := newRoutingPipeline(t, srv.srv, Options{Renderer: renderer})
	headers := map[string]string{"Cookie": "sid=SECRETVALUE"}

	tests := []struct {
		name string
		req  Request
	}{
		{name: "forced browser", req: Request{URL: "http://intranet/page", Render: RenderBrowser, Headers: headers}},
		{name: "wait for", req: Request{URL: "http://intranet/page", WaitFor: 200, Headers: headers}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := p.Scrape(context.Background(), tt.req)
			if code, _ := rcerr.CodeOf(err); code != rcerr.CodeInvalidRequest {
				t.Fatalf("Scrape() code = %q (%v), want %q", code, err, rcerr.CodeInvalidRequest)
			}
			if strings.Contains(err.Error(), "SECRETVALUE") {
				t.Fatalf("error message echoes the cookie value: %v", err)
			}
		})
	}
	if got := renderer.calls.Load(); got != 0 {
		t.Fatalf("renderer calls = %d, want 0", got)
	}

	// A registrable domain is accepted and reaches the renderer.
	ok := Request{URL: "http://ok.test/page", Render: RenderBrowser, Headers: headers}
	if _, err := p.Scrape(context.Background(), ok); err != nil {
		t.Fatalf("Scrape(registrable domain) error = %v", err)
	}
	if got := renderer.calls.Load(); got != 1 {
		t.Fatalf("renderer calls = %d, want 1", got)
	}
}

// TestScrapeAutoEscalationKeepsTier1ContentWhenCookieCannotUseBrowser checks that an automatic escalation does not fail
// when the caller Cookie cannot be used in the browser: the Tier 1 content comes back with a warning and no render.
func TestScrapeAutoEscalationKeepsTier1ContentWhenCookieCannotUseBrowser(t *testing.T) {
	t.Parallel()

	mux := http.NewServeMux()
	mux.HandleFunc("/spa", func(w http.ResponseWriter, _ *http.Request) {
		writeHTML(w, http.StatusOK, spaShellPage)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	renderer := &fakeRenderer{}
	p := newRoutingPipeline(t, srv, Options{Renderer: renderer})

	res, err := p.Scrape(context.Background(), Request{URL: "http://intranet/spa", Headers: map[string]string{"Cookie": "sid=abc"}})
	if err != nil {
		t.Fatalf("Scrape() error = %v", err)
	}
	if res.Metadata.Engine != engineHTTP {
		t.Fatalf("engine = %q, want %q", res.Metadata.Engine, engineHTTP)
	}
	const want = "the caller Cookie cannot be used in the browser for this host"
	if !strings.Contains(res.Metadata.Warning, want) {
		t.Fatalf("warning = %q, want it to contain %q", res.Metadata.Warning, want)
	}
	if got := renderer.calls.Load(); got != 0 {
		t.Fatalf("renderer calls = %d, want 0", got)
	}

	// Without the Cookie the same page escalates to the browser.
	res, err = p.Scrape(context.Background(), Request{URL: "http://intranet/spa"})
	if err != nil {
		t.Fatalf("Scrape(no cookie) error = %v", err)
	}
	if res.Metadata.Engine != engineBrowser {
		t.Fatalf("engine without cookie = %q, want %q", res.Metadata.Engine, engineBrowser)
	}
}
