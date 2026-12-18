package fetcher

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/webtile-oss/scrape/internal/rcerr"
)

// TestFetchRedirectToCloudMetadataIsBlockedWithAllowPrivate follows a redirect from a page to a cloud metadata endpoint, as
// an address literal and as a name that resolves to one, with private targets allowed. The redirect hop must end in
// SSRF_BLOCKED with the metadata message. Every dial is forwarded to the local test server, so a regression would fetch
// its "credentials" page instead of reaching a real address.
func TestFetchRedirectToCloudMetadataIsBlockedWithAllowPrivate(t *testing.T) {
	t.Parallel()

	for _, location := range []string{"http://169.254.169.254/latest/meta-data/", "http://metadata.example.test/computeMetadata/v1/"} {
		forEachBackend(t, func(t *testing.T, profile string) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/start" {
					w.Header().Set("Location", location)
					w.WriteHeader(http.StatusFound)
					return
				}
				_, _ = w.Write([]byte("credentials"))
			}))
			t.Cleanup(srv.Close)

			resolver := staticResolver{
				"a.example.test":        {netip.MustParseAddr("127.0.0.1")},
				"metadata.example.test": {netip.MustParseAddr("169.254.169.254")},
			}
			f := newTestFetcher(t, profile, Options{
				AllowPrivate: true,
				Resolver:     resolver,
				BaseDialer:   forwardDialer{target: srv.Listener.Addr().String()},
			})
			_, err := f.Fetch(context.Background(), Request{URL: "http://a.example.test:" + portOf(t, srv.Listener.Addr().String()) + "/start"})
			requireCode(t, err, rcerr.CodeSSRFBlocked)
			if !strings.Contains(err.Error(), "cloud metadata endpoint and is always blocked") {
				t.Fatalf("Fetch() error = %v, want the metadata message", err)
			}
		})
	}
}
