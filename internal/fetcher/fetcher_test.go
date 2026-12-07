package fetcher

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/japanese"

	"github.com/webtile-oss/scrape/internal/egress"
	"github.com/webtile-oss/scrape/internal/rcerr"
)

// staticResolver answers DNS lookups from a fixed table.
type staticResolver map[string][]netip.Addr

// LookupNetIP returns the configured addresses for host.
func (r staticResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	addrs, ok := r[host]
	if !ok {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	return addrs, nil
}

// forwardDialer ignores the requested address and connects to target, so fake hostnames reach a local server.
type forwardDialer struct {
	target string
}

// DialContext connects to the fixed target regardless of addr.
func (d forwardDialer) DialContext(ctx context.Context, network, _ string) (net.Conn, error) {
	var dialer net.Dialer
	return dialer.DialContext(ctx, network, d.target)
}

// forEachBackend runs fn as a parallel subtest for the chrome and std backends.
func forEachBackend(t *testing.T, fn func(t *testing.T, profile string)) {
	t.Helper()
	for _, profile := range []string{"chrome", "std"} {
		t.Run(profile, func(t *testing.T) {
			t.Parallel()
			fn(t, profile)
		})
	}
}

// newTestFetcher builds a Fetcher for profile and closes it when the test ends.
func newTestFetcher(t *testing.T, profile string, opts Options) *Fetcher {
	t.Helper()
	opts.TLSProfile = profile
	f, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(f.Close)
	return f
}

// requireCode fails the test unless err carries the rcerr code want.
func requireCode(t *testing.T, err error, want rcerr.Code) {
	t.Helper()
	got, ok := rcerr.CodeOf(err)
	if !ok || got != want {
		t.Fatalf("error = %v, want code %s", err, want)
	}
}

// portOf returns the port of a host:port string.
func portOf(t *testing.T, hostPort string) string {
	t.Helper()
	_, port, err := net.SplitHostPort(hostPort)
	if err != nil {
		t.Fatalf("split %q: %v", hostPort, err)
	}
	return port
}

func TestNewRejectsUnknownProfile(t *testing.T) {
	t.Parallel()

	tests := []struct {
		profile string
		wantErr bool
	}{
		{profile: "", wantErr: false},
		{profile: "chrome", wantErr: false},
		{profile: "firefox", wantErr: false},
		{profile: "std", wantErr: false},
		{profile: "safari", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.profile, func(t *testing.T) {
			t.Parallel()

			f, err := New(Options{TLSProfile: tc.profile})
			if (err != nil) != tc.wantErr {
				t.Fatalf("New(%q) error = %v, wantErr %v", tc.profile, err, tc.wantErr)
			}
			if f != nil {
				f.Close()
			}
		})
	}
}

func TestFetchPlainGET(t *testing.T) {
	t.Parallel()

	forEachBackend(t, func(t *testing.T, profile string) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("hello"))
		}))
		t.Cleanup(srv.Close)

		f := newTestFetcher(t, profile, Options{AllowPrivate: true})
		resp, err := f.Fetch(context.Background(), Request{URL: srv.URL + "/page"})
		if err != nil {
			t.Fatalf("Fetch: %v", err)
		}
		if resp.Status != http.StatusOK || string(resp.Body) != "hello" {
			t.Errorf("status %d body %q, want 200 \"hello\"", resp.Status, resp.Body)
		}
		if resp.ContentType != "text/plain" || resp.FinalURL.Path != "/page" || resp.Redirects != 0 {
			t.Errorf("ContentType %q FinalURL %v Redirects %d", resp.ContentType, resp.FinalURL, resp.Redirects)
		}
	})
}

func TestFetchPlainGETFirefoxProfile(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("firefox hello"))
	}))
	t.Cleanup(srv.Close)

	f := newTestFetcher(t, "firefox", Options{AllowPrivate: true})
	resp, err := f.Fetch(context.Background(), Request{URL: srv.URL + "/page"})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if resp.Status != http.StatusOK || string(resp.Body) != "firefox hello" {
		t.Errorf("status %d body %q, want 200 \"firefox hello\"", resp.Status, resp.Body)
	}
}

func TestFetchHTTPSSkipTLSVerify(t *testing.T) {
	t.Parallel()

	forEachBackend(t, func(t *testing.T, profile string) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("secure"))
		}))
		t.Cleanup(srv.Close)

		f := newTestFetcher(t, profile, Options{AllowPrivate: true})
		resp, err := f.Fetch(context.Background(), Request{URL: srv.URL, SkipTLSVerify: true})
		if err != nil {
			t.Fatalf("Fetch with skip verify: %v", err)
		}
		if string(resp.Body) != "secure" {
			t.Errorf("body %q, want \"secure\"", resp.Body)
		}

		_, err = f.Fetch(context.Background(), Request{URL: srv.URL})
		requireCode(t, err, rcerr.CodeFetchFailed)
	})
}

func TestFetchDecodesContentEncodings(t *testing.T) {
	t.Parallel()

	const payload = "<html><body>compressed payload</body></html>"
	encoders := map[string]func([]byte) ([]byte, error){
		"gzip":    gzipEncode,
		"deflate": zlibEncode,
		"br":      brotliEncode,
		"zstd":    zstdEncode,
	}

	forEachBackend(t, func(t *testing.T, profile string) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			coding := strings.TrimPrefix(r.URL.Path, "/")
			body, err := encoders[coding]([]byte(payload))
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Content-Encoding", coding)
			_, _ = w.Write(body)
		}))
		t.Cleanup(srv.Close)

		f := newTestFetcher(t, profile, Options{AllowPrivate: true})
		for coding := range encoders {
			resp, err := f.Fetch(context.Background(), Request{URL: srv.URL + "/" + coding})
			if err != nil {
				t.Fatalf("%s: Fetch: %v", coding, err)
			}
			if string(resp.Body) != payload {
				t.Errorf("%s: body %q, want %q", coding, resp.Body, payload)
			}
		}
	})
}

func TestFetchDecodesCharset(t *testing.T) {
	t.Parallel()

	sjis, err := japanese.ShiftJIS.NewEncoder().String("日本語テキスト")
	if err != nil {
		t.Fatalf("encode Shift_JIS: %v", err)
	}
	latin1, err := charmap.ISO8859_1.NewEncoder().String("café")
	if err != nil {
		t.Fatalf("encode ISO-8859-1: %v", err)
	}

	forEachBackend(t, func(t *testing.T, profile string) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/sjis":
				w.Header().Set("Content-Type", "text/html; charset=Shift_JIS")
				_, _ = w.Write([]byte(sjis))
			case "/latin1":
				w.Header().Set("Content-Type", "text/html; charset=ISO-8859-1")
				_, _ = w.Write([]byte(latin1))
			}
		}))
		t.Cleanup(srv.Close)

		f := newTestFetcher(t, profile, Options{AllowPrivate: true})
		tests := []struct {
			path, want, wantCharset string
		}{
			{path: "/sjis", want: "日本語テキスト", wantCharset: "shift_jis"},
			{path: "/latin1", want: "café", wantCharset: "windows-1252"},
		}
		for _, tc := range tests {
			resp, err := f.Fetch(context.Background(), Request{URL: srv.URL + tc.path})
			if err != nil {
				t.Fatalf("%s: Fetch: %v", tc.path, err)
			}
			if string(resp.Body) != tc.want || resp.Charset != tc.wantCharset {
				t.Errorf("%s: body %q charset %q, want %q %q", tc.path, resp.Body, resp.Charset, tc.want, tc.wantCharset)
			}
		}
	})
}

func TestFetchRedirectChain(t *testing.T) {
	t.Parallel()

	forEachBackend(t, func(t *testing.T, profile string) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/start" {
				http.Redirect(w, r, "/end", http.StatusMovedPermanently)
				return
			}
			_, _ = w.Write([]byte("end"))
		}))
		t.Cleanup(srv.Close)

		f := newTestFetcher(t, profile, Options{AllowPrivate: true})
		resp, err := f.Fetch(context.Background(), Request{URL: srv.URL + "/start"})
		if err != nil {
			t.Fatalf("Fetch: %v", err)
		}
		if resp.Redirects != 1 || resp.FinalURL.Path != "/end" || string(resp.Body) != "end" {
			t.Errorf("Redirects %d FinalURL %v body %q", resp.Redirects, resp.FinalURL, resp.Body)
		}
	})
}

func TestFetchRedirectLoopFails(t *testing.T) {
	t.Parallel()

	forEachBackend(t, func(t *testing.T, profile string) {
		var hits int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits++
			http.Redirect(w, r, "/loop", http.StatusFound)
		}))
		t.Cleanup(srv.Close)

		f := newTestFetcher(t, profile, Options{AllowPrivate: true})
		_, err := f.Fetch(context.Background(), Request{URL: srv.URL + "/loop"})
		requireCode(t, err, rcerr.CodeFetchFailed)
		if !strings.Contains(err.Error(), "too many redirects") {
			t.Errorf("error %q does not mention too many redirects", err)
		}
		// One initial request plus the 10 followed hops.
		if hits != maxRedirects+1 {
			t.Errorf("server hits = %d, want %d", hits, maxRedirects+1)
		}
	})
}

func TestFetchNon2xxReturnsResponse(t *testing.T) {
	t.Parallel()

	forEachBackend(t, func(t *testing.T, profile string) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("nope"))
		}))
		t.Cleanup(srv.Close)

		f := newTestFetcher(t, profile, Options{AllowPrivate: true})
		resp, err := f.Fetch(context.Background(), Request{URL: srv.URL + "/missing"})
		if err != nil {
			t.Fatalf("Fetch: %v", err)
		}
		if resp.Status != http.StatusNotFound || string(resp.Body) != "nope" {
			t.Errorf("status %d body %q", resp.Status, resp.Body)
		}
	})
}

func TestFetchZipBombFails(t *testing.T) {
	t.Parallel()

	const expanded = 20 << 20
	compressed, err := gzipEncode(make([]byte, expanded))
	if err != nil {
		t.Fatalf("gzip: %v", err)
	}

	forEachBackend(t, func(t *testing.T, profile string) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(compressed)
		}))
		t.Cleanup(srv.Close)

		f := newTestFetcher(t, profile, Options{AllowPrivate: true, MaxBodyBytes: 1 << 20})
		_, err := f.Fetch(context.Background(), Request{URL: srv.URL + "/bomb"})
		requireCode(t, err, rcerr.CodeBodyTooLarge)
	})
}

func TestFetchSSRFDirectPrivateAddress(t *testing.T) {
	t.Parallel()

	forEachBackend(t, func(t *testing.T, profile string) {
		srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {}))
		t.Cleanup(srv.Close)

		f := newTestFetcher(t, profile, Options{AllowPrivate: false})
		_, err := f.Fetch(context.Background(), Request{URL: srv.URL})
		requireCode(t, err, rcerr.CodeSSRFBlocked)
	})
}

func TestFetchSSRFRedirectToPrivateAddress(t *testing.T) {
	t.Parallel()

	forEachBackend(t, func(t *testing.T, profile string) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/start" {
				// The private target is named by the request's Host port, which the test server shares.
				w.Header().Set("Location", "http://127.0.0.1:"+portOf(t, r.Host)+"/")
				w.WriteHeader(http.StatusFound)
				return
			}
			_, _ = w.Write([]byte("private"))
		}))
		t.Cleanup(srv.Close)

		resolver := staticResolver{"a.example.test": {netip.MustParseAddr("93.184.216.34")}}
		f := newTestFetcher(t, profile, Options{
			Resolver:   resolver,
			BaseDialer: forwardDialer{target: srv.Listener.Addr().String()},
		})
		_, err := f.Fetch(context.Background(), Request{URL: "http://a.example.test:" + portOf(t, srv.Listener.Addr().String()) + "/start"})
		requireCode(t, err, rcerr.CodeSSRFBlocked)
	})
}

func TestFetchRedirectToUserinfoURLFails(t *testing.T) {
	t.Parallel()

	forEachBackend(t, func(t *testing.T, profile string) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "http://user:pw@example.com/") //nolint:gosec // fixture credential, never sent
			w.WriteHeader(http.StatusFound)
		}))
		t.Cleanup(srv.Close)

		resolver := staticResolver{"a.example.test": {netip.MustParseAddr("93.184.216.34")}}
		f := newTestFetcher(t, profile, Options{
			Resolver:   resolver,
			BaseDialer: forwardDialer{target: srv.Listener.Addr().String()},
		})
		_, err := f.Fetch(context.Background(), Request{URL: "http://a.example.test:" + portOf(t, srv.Listener.Addr().String()) + "/start"})
		requireCode(t, err, rcerr.CodeInvalidURL)
	})
}

func TestFetchDNSRebindingBlocked(t *testing.T) {
	t.Parallel()

	forEachBackend(t, func(t *testing.T, profile string) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("rebound"))
		}))
		t.Cleanup(srv.Close)

		resolver := staticResolver{
			"rebind.example.test": {netip.MustParseAddr("93.184.216.34"), netip.MustParseAddr("127.0.0.1")},
		}
		f := newTestFetcher(t, profile, Options{
			Resolver:   resolver,
			BaseDialer: forwardDialer{target: srv.Listener.Addr().String()},
		})
		_, err := f.Fetch(context.Background(), Request{URL: "http://rebind.example.test:" + portOf(t, srv.Listener.Addr().String()) + "/"})
		requireCode(t, err, rcerr.CodeSSRFBlocked)
	})
}

func TestFetchCredentialHeadersAcrossRedirects(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		redirectTo string
		wantAuth   string
		wantCookie string
	}{
		{name: "cross registrable domain strips credentials", redirectTo: "b.example.org", wantAuth: "", wantCookie: ""},
		{name: "same site keeps credentials", redirectTo: "c.example.test", wantAuth: "Bearer secret", wantCookie: "sid=1"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			forEachBackend(t, func(t *testing.T, profile string) {
				seen := make(chan http.Header, 1)
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/start" {
						target := "http://" + tc.redirectTo + ":" + portOf(t, r.Host) + "/final"
						w.Header().Set("Location", target)
						w.WriteHeader(http.StatusFound)
						return
					}
					seen <- r.Header.Clone()
					_, _ = w.Write([]byte("final"))
				}))
				t.Cleanup(srv.Close)

				resolver := staticResolver{
					"a.example.test": {netip.MustParseAddr("93.184.216.34")},
					"b.example.org":  {netip.MustParseAddr("93.184.216.34")},
					"c.example.test": {netip.MustParseAddr("93.184.216.34")},
				}
				f := newTestFetcher(t, profile, Options{
					Resolver:   resolver,
					BaseDialer: forwardDialer{target: srv.Listener.Addr().String()},
				})
				port := portOf(t, srv.Listener.Addr().String())
				resp, err := f.Fetch(context.Background(), Request{
					URL:     "http://a.example.test:" + port + "/start",
					Headers: map[string]string{"Authorization": "Bearer secret", "Cookie": "sid=1"},
				})
				if err != nil {
					t.Fatalf("Fetch: %v", err)
				}
				if string(resp.Body) != "final" || resp.Redirects != 1 {
					t.Fatalf("body %q redirects %d", resp.Body, resp.Redirects)
				}
				header := <-seen
				if got := header.Get("Authorization"); got != tc.wantAuth {
					t.Errorf("Authorization = %q, want %q", got, tc.wantAuth)
				}
				if got := header.Get("Cookie"); got != tc.wantCookie {
					t.Errorf("Cookie = %q, want %q", got, tc.wantCookie)
				}
			})
		})
	}
}

func TestFetchTimeoutReturnsUpstreamTimeout(t *testing.T) {
	t.Parallel()

	forEachBackend(t, func(t *testing.T, profile string) {
		srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(10 * time.Second):
			}
		}))
		t.Cleanup(srv.Close)

		f := newTestFetcher(t, profile, Options{AllowPrivate: true})
		_, err := f.Fetch(context.Background(), Request{URL: srv.URL, Timeout: 100 * time.Millisecond})
		requireCode(t, err, rcerr.CodeUpstreamTimeout)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("error %v does not wrap context.DeadlineExceeded", err)
		}
	})
}

func TestFetchRequestHeaderOverrides(t *testing.T) {
	t.Parallel()

	forEachBackend(t, func(t *testing.T, profile string) {
		seen := make(chan http.Header, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seen <- r.Header.Clone()
			_, _ = w.Write([]byte("ok"))
		}))
		t.Cleanup(srv.Close)

		f := newTestFetcher(t, profile, Options{AllowPrivate: true})
		_, err := f.Fetch(context.Background(), Request{
			URL: srv.URL,
			Headers: map[string]string{
				"User-Agent":      "webtile-scrape-test",
				"accept-encoding": "identity",
				"X-Trace":         "abc",
			},
		})
		if err != nil {
			t.Fatalf("Fetch: %v", err)
		}
		header := <-seen
		if got := header.Get("User-Agent"); got != "webtile-scrape-test" {
			t.Errorf("User-Agent = %q, want override", got)
		}
		if got := header.Get("X-Trace"); got != "abc" {
			t.Errorf("X-Trace = %q, want abc", got)
		}
		if got := header.Get("Accept-Encoding"); got != "gzip, deflate, br, zstd" {
			t.Errorf("Accept-Encoding = %q, want default (override ignored)", got)
		}
	})
}

func TestFetchStalledBodyReturnsUpstreamTimeout(t *testing.T) {
	t.Parallel()

	codings := []string{"gzip", "deflate", "br", "zstd", "identity, gzip", "identity, zstd"}
	forEachBackend(t, func(t *testing.T, profile string) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("Content-Encoding", r.URL.Query().Get("coding"))
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}))
		t.Cleanup(srv.Close)

		f := newTestFetcher(t, profile, Options{AllowPrivate: true})
		for _, coding := range codings {
			t.Run(coding, func(t *testing.T) {
				t.Parallel()
				_, err := f.Fetch(context.Background(), Request{
					URL:     srv.URL + "/?coding=" + url.QueryEscape(coding),
					Timeout: 200 * time.Millisecond,
				})
				requireCode(t, err, rcerr.CodeUpstreamTimeout)
			})
		}
	})
}

func TestFetchHostileZstdWindowFails(t *testing.T) {
	t.Parallel()

	codings := []string{"zstd", "identity, zstd", "zstd, identity"}
	forEachBackend(t, func(t *testing.T, profile string) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("Content-Encoding", r.URL.Query().Get("coding"))
			_, _ = w.Write(hostileZstdFrame)
		}))
		t.Cleanup(srv.Close)

		f := newTestFetcher(t, profile, Options{AllowPrivate: true})
		for _, coding := range codings {
			t.Run(coding, func(t *testing.T) {
				t.Parallel()
				_, err := f.Fetch(context.Background(), Request{URL: srv.URL + "/?coding=" + url.QueryEscape(coding)})
				requireCode(t, err, rcerr.CodeFetchFailed)
			})
		}
	})
}

// TestFetchStackedCodingsFails checks that a Content-Encoding listing more codings than maxContentCodings
// is rejected before any decoder allocates. It is not parallel: it reads process-wide allocation counters.
func TestFetchStackedCodingsFails(t *testing.T) {
	const depth = 100
	body := []byte("<html><body>stacked</body></html>")
	for range depth {
		encoded, err := zstdEncode(body)
		if err != nil {
			t.Fatalf("zstd: %v", err)
		}
		body = encoded
	}
	coding := strings.TrimSuffix(strings.Repeat("zstd, ", depth), ", ")

	for _, profile := range []string{"std", "chrome"} {
		t.Run(profile, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				w.Header().Set("Content-Encoding", coding)
				_, _ = w.Write(body)
			}))
			t.Cleanup(srv.Close)

			f := newTestFetcher(t, profile, Options{AllowPrivate: true})
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			_, err := f.Fetch(context.Background(), Request{URL: srv.URL + "/"})
			runtime.ReadMemStats(&after)

			requireCode(t, err, rcerr.CodeFetchFailed)
			const allocLimit = 4 << 20
			if allocated := after.TotalAlloc - before.TotalAlloc; allocated > allocLimit {
				t.Fatalf("Fetch allocated %d bytes for %d stacked codings, want at most %d", allocated, depth, allocLimit)
			}
		})
	}
}

func TestFetchDecodesMultiCodingHeaders(t *testing.T) {
	t.Parallel()

	const payload = "<html><body>multi-coding payload</body></html>"
	gzipped, err := gzipEncode([]byte(payload))
	if err != nil {
		t.Fatalf("gzip: %v", err)
	}
	gzipBrotli, err := brotliEncode(gzipped)
	if err != nil {
		t.Fatalf("brotli: %v", err)
	}
	bodies := map[string][]byte{
		"identity, gzip": gzipped,
		"gzip, br":       gzipBrotli,
	}

	forEachBackend(t, func(t *testing.T, profile string) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			coding := r.URL.Query().Get("coding")
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Content-Encoding", coding)
			_, _ = w.Write(bodies[coding])
		}))
		t.Cleanup(srv.Close)

		f := newTestFetcher(t, profile, Options{AllowPrivate: true})
		for coding := range bodies {
			resp, err := f.Fetch(context.Background(), Request{URL: srv.URL + "/?coding=" + url.QueryEscape(coding)})
			if err != nil {
				t.Fatalf("%s: Fetch: %v", coding, err)
			}
			if string(resp.Body) != payload {
				t.Errorf("%s: body %q, want %q", coding, resp.Body, payload)
			}
		}
	})
}

func TestFetchZipBombCodingsFail(t *testing.T) {
	t.Parallel()

	const expanded = 2 << 20
	zeros := make([]byte, expanded)
	deflated, err := zlibEncode(zeros)
	if err != nil {
		t.Fatalf("deflate: %v", err)
	}
	brotlied, err := brotliEncode(zeros)
	if err != nil {
		t.Fatalf("brotli: %v", err)
	}
	zstded, err := zstdEncode(zeros)
	if err != nil {
		t.Fatalf("zstd: %v", err)
	}
	gzipBrotli, err := gzipEncode(zeros)
	if err != nil {
		t.Fatalf("gzip: %v", err)
	}
	gzipBrotli, err = brotliEncode(gzipBrotli)
	if err != nil {
		t.Fatalf("brotli over gzip: %v", err)
	}
	bombs := map[string][]byte{
		"deflate":  deflated,
		"br":       brotlied,
		"zstd":     zstded,
		"gzip, br": gzipBrotli,
	}

	forEachBackend(t, func(t *testing.T, profile string) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			coding := r.URL.Query().Get("coding")
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("Content-Encoding", coding)
			_, _ = w.Write(bombs[coding])
		}))
		t.Cleanup(srv.Close)

		f := newTestFetcher(t, profile, Options{AllowPrivate: true, MaxBodyBytes: 1 << 20})
		for coding := range bombs {
			_, err := f.Fetch(context.Background(), Request{URL: srv.URL + "/?coding=" + url.QueryEscape(coding)})
			requireCode(t, err, rcerr.CodeBodyTooLarge)
		}
	})
}

func TestFetchPDFBodyCap(t *testing.T) {
	t.Parallel()

	const pdfCap = 32 << 20
	within, err := gzipEncode(make([]byte, pdfCap-(1<<20)))
	if err != nil {
		t.Fatalf("gzip within cap: %v", err)
	}
	beyond, err := gzipEncode(make([]byte, pdfCap+1))
	if err != nil {
		t.Fatalf("gzip beyond cap: %v", err)
	}
	bodies := map[string][]byte{"within": within, "beyond": beyond}

	forEachBackend(t, func(t *testing.T, profile string) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/pdf")
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(bodies[r.URL.Query().Get("size")])
		}))
		t.Cleanup(srv.Close)

		f := newTestFetcher(t, profile, Options{AllowPrivate: true})
		resp, err := f.Fetch(context.Background(), Request{URL: srv.URL + "/?size=within"})
		if err != nil {
			t.Fatalf("PDF within cap: Fetch: %v", err)
		}
		if len(resp.Body) != pdfCap-(1<<20) {
			t.Errorf("PDF within cap: body %d bytes, want %d", len(resp.Body), pdfCap-(1<<20))
		}
		_, err = f.Fetch(context.Background(), Request{URL: srv.URL + "/?size=beyond"})
		requireCode(t, err, rcerr.CodeBodyTooLarge)
	})
}

func TestFetchCharsetOutputBeyondLimitFails(t *testing.T) {
	t.Parallel()

	// Each 0x80 byte decodes from windows-1252 to the three-byte UTF-8 euro sign.
	input := bytes.Repeat([]byte{0x80}, 1<<20)

	forEachBackend(t, func(t *testing.T, profile string) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=windows-1252")
			_, _ = w.Write(input)
		}))
		t.Cleanup(srv.Close)

		f := newTestFetcher(t, profile, Options{AllowPrivate: true, MaxBodyBytes: 1 << 20})
		_, err := f.Fetch(context.Background(), Request{URL: srv.URL + "/euro"})
		requireCode(t, err, rcerr.CodeBodyTooLarge)
	})
}

func TestFetchInitialUserinfoURLFails(t *testing.T) {
	t.Parallel()

	forEachBackend(t, func(t *testing.T, profile string) {
		f := newTestFetcher(t, profile, Options{AllowPrivate: true})
		_, err := f.Fetch(context.Background(), Request{URL: "https://user:pw@example.com/"}) //nolint:gosec // Fixture URL asserting userinfo is rejected, not a credential.
		requireCode(t, err, rcerr.CodeInvalidURL)
	})
}

func TestFetchRedirectToLocalhostFails(t *testing.T) {
	t.Parallel()

	forEachBackend(t, func(t *testing.T, profile string) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/start" {
				w.Header().Set("Location", "http://localhost/")
				w.WriteHeader(http.StatusFound)
				return
			}
			_, _ = w.Write([]byte("localhost"))
		}))
		t.Cleanup(srv.Close)

		resolver := staticResolver{"a.example.test": {netip.MustParseAddr("93.184.216.34")}}
		f := newTestFetcher(t, profile, Options{
			Resolver:   resolver,
			BaseDialer: forwardDialer{target: srv.Listener.Addr().String()},
		})
		_, err := f.Fetch(context.Background(), Request{URL: "http://a.example.test:" + portOf(t, srv.Listener.Addr().String()) + "/start"})
		requireCode(t, err, rcerr.CodeSSRFBlocked)
	})
}

func TestFetchHTTPSSNIAndHTTP2(t *testing.T) {
	t.Parallel()

	forEachBackend(t, func(t *testing.T, profile string) {
		var serverName atomic.Value
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(strconv.Itoa(r.ProtoMajor)))
		}))
		srv.EnableHTTP2 = true
		srv.TLS = &tls.Config{
			GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
				serverName.Store(hello.ServerName)
				return nil, nil
			},
		}
		srv.StartTLS()
		t.Cleanup(srv.Close)

		resolver := staticResolver{"sni.example.test": {netip.MustParseAddr("93.184.216.34")}}
		f := newTestFetcher(t, profile, Options{
			Resolver:   resolver,
			BaseDialer: forwardDialer{target: srv.Listener.Addr().String()},
		})
		resp, err := f.Fetch(context.Background(), Request{URL: "https://sni.example.test/", SkipTLSVerify: true})
		if err != nil {
			t.Fatalf("Fetch: %v", err)
		}
		if string(resp.Body) != "2" {
			t.Errorf("protocol major = %q, want 2 (HTTP/2)", resp.Body)
		}
		if got, _ := serverName.Load().(string); got != "sni.example.test" {
			t.Errorf("SNI = %q, want sni.example.test", got)
		}
	})
}

func TestFetchHTTPSDNSRebindingBlocked(t *testing.T) {
	t.Parallel()

	forEachBackend(t, func(t *testing.T, profile string) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("rebound"))
		}))
		t.Cleanup(srv.Close)

		resolver := staticResolver{"rebind.example.test": {netip.MustParseAddr("127.0.0.1")}}
		f := newTestFetcher(t, profile, Options{Resolver: resolver})
		_, err := f.Fetch(context.Background(), Request{
			URL:           "https://rebind.example.test:" + portOf(t, srv.Listener.Addr().String()) + "/",
			SkipTLSVerify: true,
		})
		requireCode(t, err, rcerr.CodeSSRFBlocked)
	})
}

func TestFetchStalledHandshakeDoesNotBlockOtherOrigin(t *testing.T) {
	t.Parallel()

	// The stalled listener accepts TCP and never answers the TLS handshake.
	stalled, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	accepted := make(chan struct{}, 1)
	var mu sync.Mutex
	var held []net.Conn
	go func() {
		for {
			conn, acceptErr := stalled.Accept()
			if acceptErr != nil {
				return
			}
			mu.Lock()
			held = append(held, conn)
			mu.Unlock()
			select {
			case accepted <- struct{}{}:
			default:
			}
		}
	}()
	t.Cleanup(func() {
		_ = stalled.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, conn := range held {
			_ = conn.Close()
		}
	})

	fast := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("fast"))
	}))
	t.Cleanup(fast.Close)

	f := newTestFetcher(t, "chrome", Options{
		AllowPrivate: true,
		Resolver: staticResolver{
			"slow.example.test": {netip.MustParseAddr("127.0.0.1")},
			"fast.example.test": {netip.MustParseAddr("127.0.0.1")},
		},
	})
	ctx := context.Background()
	slowDone := make(chan error, 1)
	go func() {
		_, fetchErr := f.Fetch(ctx, Request{
			URL:           "https://slow.example.test:" + portOf(t, stalled.Addr().String()) + "/",
			Timeout:       2 * time.Second,
			SkipTLSVerify: true,
		})
		slowDone <- fetchErr
	}()

	select {
	case <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("stalled origin was never dialed")
	}

	resp, err := f.Fetch(ctx, Request{
		URL:           "https://fast.example.test:" + portOf(t, fast.Listener.Addr().String()) + "/",
		Timeout:       time.Second,
		SkipTLSVerify: true,
	})
	if err != nil {
		t.Fatalf("fast origin Fetch behind stalled origin: %v", err)
	}
	if string(resp.Body) != "fast" {
		t.Errorf("fast body %q, want \"fast\"", resp.Body)
	}
	requireCode(t, <-slowDone, rcerr.CodeUpstreamTimeout)
}

// countingEgress is an Options.Egress that dials through forward and resolves names from names, counting both.
type countingEgress struct {
	forward forwardDialer
	names   staticResolver
	dials   atomic.Int32
	lookups atomic.Int32
}

// DialContext counts the dial and connects to the forward target.
func (e *countingEgress) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	e.dials.Add(1)
	return e.forward.DialContext(ctx, network, addr)
}

// LookupNetIP counts the lookup and answers from the name table.
func (e *countingEgress) LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	e.lookups.Add(1)
	return e.names.LookupNetIP(ctx, network, host)
}

func TestNewBaseDialerAndResolverCombinations(t *testing.T) {
	t.Parallel()

	egressOpts := countingEgress{names: staticResolver{}}
	tests := []struct {
		name    string
		opts    Options
		wantErr string
	}{
		{name: "egress alone", opts: Options{Egress: &egressOpts}},
		{name: "egress with BaseDialer", opts: Options{Egress: &egressOpts, BaseDialer: forwardDialer{target: "127.0.0.1:1"}}, wantErr: "Options.Egress cannot be combined"},
		{name: "egress with Resolver", opts: Options{Egress: &egressOpts, Resolver: staticResolver{}}, wantErr: "Options.Egress cannot be combined"},
		{name: "custom BaseDialer without Resolver", opts: Options{BaseDialer: forwardDialer{target: "127.0.0.1:1"}}, wantErr: "a custom BaseDialer requires an explicit Resolver (or use Options.Egress)"},
		{name: "custom BaseDialer with Resolver", opts: Options{BaseDialer: forwardDialer{target: "127.0.0.1:1"}, Resolver: staticResolver{}}},
		{name: "direct BaseDialer without Resolver", opts: Options{BaseDialer: egress.DirectDialer{}}},
		{name: "no dialer and no resolver", opts: Options{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			f, err := New(tt.opts)
			if f != nil {
				t.Cleanup(f.Close)
			}
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("New error = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestFetchUsesEgressForDialsAndLookups(t *testing.T) {
	t.Parallel()

	forEachBackend(t, func(t *testing.T, profile string) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("via egress"))
		}))
		t.Cleanup(srv.Close)

		eg := &countingEgress{
			forward: forwardDialer{target: srv.Listener.Addr().String()},
			names:   staticResolver{"a.example.test": {netip.MustParseAddr("93.184.216.34")}},
		}
		f := newTestFetcher(t, profile, Options{Egress: eg})
		resp, err := f.Fetch(context.Background(), Request{URL: "http://a.example.test:" + portOf(t, srv.Listener.Addr().String()) + "/"})
		if err != nil {
			t.Fatalf("Fetch: %v", err)
		}
		if string(resp.Body) != "via egress" {
			t.Fatalf("body = %q, want %q", resp.Body, "via egress")
		}
		if eg.lookups.Load() == 0 {
			t.Error("Options.Egress resolver was not used for the lookup")
		}
		if eg.dials.Load() == 0 {
			t.Error("Options.Egress dialer was not used for the connection")
		}
	})
}

// portDialer dials the port of each requested address to the listener registered for that port. A Fetcher resolves the
// host of an address first, so the test routes by port alone.
type portDialer map[string]string

// DialContext connects to the listener registered for the port of addr.
func (d portDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	target, ok := d[port]
	if !ok {
		return nil, errors.New("no listener registered for port " + port)
	}
	var dialer net.Dialer
	return dialer.DialContext(ctx, network, target)
}

// headerLog records the headers of the requests that one test server receives, by path. The last request of a path wins.
type headerLog struct {
	mu     sync.Mutex
	byPath map[string]http.Header
}

// record stores the headers of r.
func (l *headerLog) record(r *http.Request) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.byPath == nil {
		l.byPath = make(map[string]http.Header)
	}
	l.byPath[r.URL.Path] = r.Header.Clone()
}

// requireHeader returns the headers of the last request of path, and fails the test when no request of path arrived.
func (l *headerLog) requireHeader(t *testing.T, path string) http.Header {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	h, ok := l.byPath[path]
	if !ok {
		t.Fatalf("no request for %s arrived", path)
	}
	return h
}

func TestFetchCredentialsDropOnHTTPSToHTTPDowngrade(t *testing.T) {
	t.Parallel()

	forEachBackend(t, func(t *testing.T, profile string) {
		var plainLog, tlsLog headerLog
		plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			plainLog.record(r)
			_, _ = w.Write([]byte("plain"))
		}))
		t.Cleanup(plain.Close)
		_, plainPort, err := net.SplitHostPort(plain.Listener.Addr().String())
		if err != nil {
			t.Fatalf("split plain address: %v", err)
		}
		tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tlsLog.record(r)
			switch r.URL.Path {
			case "/start":
				// Downgrade to plain http on the same host name and registrable domain.
				w.Header().Set("Location", "http://a.example.test:"+plainPort+"/final")
				w.WriteHeader(http.StatusFound)
			case "/keep":
				// Stay on https: a relative Location keeps the scheme, host, and port.
				w.Header().Set("Location", "/final")
				w.WriteHeader(http.StatusFound)
			default:
				_, _ = w.Write([]byte("tls"))
			}
		}))
		t.Cleanup(tlsSrv.Close)
		_, tlsPort, err := net.SplitHostPort(tlsSrv.Listener.Addr().String())
		if err != nil {
			t.Fatalf("split TLS address: %v", err)
		}

		resolver := staticResolver{"a.example.test": {netip.MustParseAddr("93.184.216.34")}}
		dialer := portDialer{
			plainPort: plain.Listener.Addr().String(),
			tlsPort:   tlsSrv.Listener.Addr().String(),
		}
		f := newTestFetcher(t, profile, Options{Resolver: resolver, BaseDialer: dialer})

		headers := map[string]string{"Authorization": "Bearer secret", "Cookie": "sid=1"}
		if _, err := f.Fetch(context.Background(), Request{
			URL:           "https://a.example.test:" + tlsPort + "/start",
			Headers:       headers,
			SkipTLSVerify: true,
		}); err != nil {
			t.Fatalf("Fetch(/start): %v", err)
		}
		got := plainLog.requireHeader(t, "/final")
		if got.Get("Authorization") != "" || got.Get("Cookie") != "" {
			t.Errorf("after the https to http downgrade Authorization = %q, Cookie = %q, want none", got.Get("Authorization"), got.Get("Cookie"))
		}

		if _, err := f.Fetch(context.Background(), Request{
			URL:           "https://a.example.test:" + tlsPort + "/keep",
			Headers:       headers,
			SkipTLSVerify: true,
		}); err != nil {
			t.Fatalf("Fetch(/keep): %v", err)
		}
		kept := tlsLog.requireHeader(t, "/final")
		if got := kept.Get("Authorization"); got != "Bearer secret" {
			t.Errorf("https to https Authorization = %q, want the caller value", got)
		}
	})
}

func TestFetchCredentialsIPLiteralHostAndPort(t *testing.T) {
	t.Parallel()

	forEachBackend(t, func(t *testing.T, profile string) {
		var otherLog, sameLog headerLog
		other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			otherLog.record(r)
			_, _ = w.Write([]byte("other"))
		}))
		t.Cleanup(other.Close)
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sameLog.record(r)
			switch r.URL.Path {
			case "/start":
				// Another port of the same IP literal is another site, so the credentials stop here.
				w.Header().Set("Location", other.URL+"/final")
				w.WriteHeader(http.StatusFound)
			case "/keep":
				w.Header().Set("Location", "/final")
				w.WriteHeader(http.StatusFound)
			default:
				_, _ = w.Write([]byte("origin"))
			}
		}))
		t.Cleanup(origin.Close)

		f := newTestFetcher(t, profile, Options{AllowPrivate: true})
		headers := map[string]string{"Authorization": "Bearer secret"}
		if _, err := f.Fetch(context.Background(), Request{URL: origin.URL + "/start", Headers: headers}); err != nil {
			t.Fatalf("Fetch(/start): %v", err)
		}
		if got := otherLog.requireHeader(t, "/final").Get("Authorization"); got != "" {
			t.Errorf("other port of 127.0.0.1 Authorization = %q, want none", got)
		}

		if _, err := f.Fetch(context.Background(), Request{URL: origin.URL + "/keep", Headers: headers}); err != nil {
			t.Fatalf("Fetch(/keep): %v", err)
		}
		if got := sameLog.requireHeader(t, "/final").Get("Authorization"); got != "Bearer secret" {
			t.Errorf("same host and port Authorization = %q, want the caller value", got)
		}
	})
}

func TestFetchCredentialsStayStrippedAfterChainLeavesSite(t *testing.T) {
	t.Parallel()

	forEachBackend(t, func(t *testing.T, profile string) {
		var log headerLog
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			log.record(r)
			_, port, err := net.SplitHostPort(r.Host)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			switch r.URL.Path {
			case "/start":
				w.Header().Set("Location", "http://b.example.org:"+port+"/hop")
				w.WriteHeader(http.StatusFound)
			case "/hop":
				// Leave the site for b.example.org, then return to a.example.test.
				w.Header().Set("Location", "http://a.example.test:"+port+"/final")
				w.WriteHeader(http.StatusFound)
			default:
				_, _ = w.Write([]byte("final"))
			}
		}))
		t.Cleanup(srv.Close)

		resolver := staticResolver{
			"a.example.test": {netip.MustParseAddr("93.184.216.34")},
			"b.example.org":  {netip.MustParseAddr("93.184.216.34")},
		}
		f := newTestFetcher(t, profile, Options{
			Resolver:   resolver,
			BaseDialer: forwardDialer{target: srv.Listener.Addr().String()},
		})
		port := portOf(t, srv.Listener.Addr().String())
		if _, err := f.Fetch(context.Background(), Request{
			URL:     "http://a.example.test:" + port + "/start",
			Headers: map[string]string{"Authorization": "Bearer secret", "Cookie": "sid=1"},
		}); err != nil {
			t.Fatalf("Fetch: %v", err)
		}
		for _, path := range []string{"/hop", "/final"} {
			h := log.requireHeader(t, path)
			if h.Get("Authorization") != "" || h.Get("Cookie") != "" {
				t.Errorf("%s Authorization = %q, Cookie = %q, want stripped", path, h.Get("Authorization"), h.Get("Cookie"))
			}
		}
	})
}
