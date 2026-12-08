package mapcrawl

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/webtile-oss/scrape/internal/fetcher"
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

// failEntry is a Fetcher that fails every fetch of entry and forwards all other fetches.
type failEntry struct {
	Fetcher
	entry string
}

// Fetch returns an FETCH_FAILED error for the entry URL.
func (f failEntry) Fetch(ctx context.Context, req fetcher.Request) (*fetcher.Response, error) {
	if req.URL == f.entry {
		return nil, rcerr.New(rcerr.CodeFetchFailed, "entry refused")
	}
	return f.Fetcher.Fetch(ctx, req)
}

// route serves body with contentType. Every "{base}" in body becomes the base URL of the request host.
func route(contentType, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		_, _ = io.WriteString(w, strings.ReplaceAll(body, "{base}", "http://"+r.Host)) //nolint:gosec // r.Host only fills fixed test fixtures, never a live page.
	}
}

// gzipRoute serves body gzip-compressed with the octet-stream media type. "{base}" is replaced as in route.
func gzipRoute(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		_, _ = io.WriteString(zw, strings.ReplaceAll(body, "{base}", "http://"+r.Host))
		_ = zw.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(buf.Bytes())
	}
}

// status answers every request with code and an empty body.
func status(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(code)
	}
}

// routeServer serves the routes by URL path; unknown paths answer 404.
func routeServer(t *testing.T, routes map[string]http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h, ok := routes[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// newTestFetcher builds a real Fetcher that may reach loopback addresses and closes it when the test ends.
func newTestFetcher(t *testing.T, opts fetcher.Options) *fetcher.Fetcher {
	t.Helper()
	opts.AllowPrivate = true
	f, err := fetcher.New(opts)
	if err != nil {
		t.Fatalf("fetcher.New: %v", err)
	}
	t.Cleanup(f.Close)
	return f
}

// urlset returns a sitemap urlset listing locs. Locs may contain "{base}".
func urlset(locs ...string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`)
	for _, loc := range locs {
		fmt.Fprintf(&b, "<url><loc>%s</loc></url>", loc)
	}
	b.WriteString("</urlset>")
	return b.String()
}

// sitemapIndex returns a sitemap index listing child sitemap locations. Locations may contain "{base}".
func sitemapIndex(locs ...string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><sitemapindex xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`)
	for _, loc := range locs {
		fmt.Fprintf(&b, "<sitemap><loc>%s</loc></sitemap>", loc)
	}
	b.WriteString("</sitemapindex>")
	return b.String()
}

// htmlLinks returns an HTML page whose anchors point at hrefs.
func htmlLinks(hrefs ...string) string {
	var b strings.Builder
	b.WriteString("<!doctype html><html><body>")
	for _, href := range hrefs {
		fmt.Fprintf(&b, `<a href="%s">link</a>`, href)
	}
	b.WriteString("</body></html>")
	return b.String()
}

func TestMapDiscovery(t *testing.T) {
	t.Parallel()

	const xmlType = "application/xml"
	const htmlType = "text/html; charset=utf-8"
	tests := []struct {
		name        string
		routes      map[string]http.HandlerFunc
		request     Request
		want        []string
		wantSources []string
	}{
		{
			name: "robots sitemap directives",
			routes: map[string]http.HandlerFunc{
				"/robots.txt": route("text/plain", "User-agent: *\nDisallow: /private\n"+
					"Sitemap: {base}/maps/a.xml\r\nsitemap: {base}/maps/b.xml\n"+
					"Sitemap: ftp://example.test/x.xml\n"),
				"/maps/a.xml":  route(xmlType, urlset("{base}/one", "{base}/two")),
				"/maps/b.xml":  route(xmlType, urlset("{base}/three")),
				"/sitemap.xml": route(xmlType, urlset("{base}/never")),
			},
			want:        []string{"{base}/one", "{base}/two", "{base}/three"},
			wantSources: []string{"sitemap"},
		},
		{
			name: "falls back to sitemap.xml when robots.txt is missing",
			routes: map[string]http.HandlerFunc{
				"/sitemap.xml": route(xmlType, urlset("{base}/one")),
			},
			want:        []string{"{base}/one"},
			wantSources: []string{"sitemap"},
		},
		{
			name: "falls back to sitemap.xml when robots.txt has no sitemap",
			routes: map[string]http.HandlerFunc{
				"/robots.txt":  route("text/plain", "User-agent: *\nDisallow: /x\n"),
				"/sitemap.xml": route(xmlType, urlset("{base}/one")),
			},
			want:        []string{"{base}/one"},
			wantSources: []string{"sitemap"},
		},
		{
			name: "sitemap index with two children",
			routes: map[string]http.HandlerFunc{
				"/sitemap.xml": route(xmlType, sitemapIndex("{base}/c1.xml", "{base}/c2.xml")),
				"/c1.xml":      route(xmlType, urlset("{base}/one")),
				"/c2.xml":      route(xmlType, urlset("{base}/two")),
			},
			want:        []string{"{base}/one", "{base}/two"},
			wantSources: []string{"sitemap"},
		},
		{
			name: "gzip sitemap",
			routes: map[string]http.HandlerFunc{
				"/sitemap.xml": gzipRoute(urlset("{base}/gz")),
			},
			want:        []string{"{base}/gz"},
			wantSources: []string{"sitemap"},
		},
		{
			name: "gzip sitemap over the decompressed cap is skipped",
			routes: map[string]http.HandlerFunc{
				"/sitemap.xml": gzipRoute("<urlset><url><loc>{base}/bomb</loc></url>" +
					strings.Repeat(" ", maxSitemapBytes) + "</urlset>"),
				"/": route(htmlType, htmlLinks("/page")),
			},
			want:        []string{"{base}/page"},
			wantSources: []string{"page"},
		},
		{
			name: "page links only",
			routes: map[string]http.HandlerFunc{
				"/": route(htmlType, htmlLinks("/a", "/b#frag", "/a", "https://other.example/x",
					"http://localhost/x", "mailto:me@example.test", "javascript:void(0)")),
			},
			want:        []string{"{base}/a", "{base}/b"},
			wantSources: []string{"page"},
		},
		{
			name: "search filter is case-insensitive",
			routes: map[string]http.HandlerFunc{
				"/sitemap.xml": route(xmlType, urlset("{base}/Docs/intro", "{base}/blog/post")),
			},
			request:     Request{Search: "DOCS"},
			want:        []string{"{base}/Docs/intro"},
			wantSources: []string{"sitemap"},
		},
		{
			name: "limit keeps the first links",
			routes: map[string]http.HandlerFunc{
				"/sitemap.xml": route(xmlType, urlset("{base}/1", "{base}/2", "{base}/3", "{base}/4", "{base}/5")),
			},
			request:     Request{Limit: 3},
			want:        []string{"{base}/1", "{base}/2", "{base}/3"},
			wantSources: []string{"sitemap"},
		},
		{
			name: "dedupe keeps first-seen order and sources",
			routes: map[string]http.HandlerFunc{
				"/sitemap.xml": route(xmlType, urlset("{base}/one", "{base}/two", "{base}/one#x")),
				"/":            route(htmlType, htmlLinks("/three", "/two", "/four#y", "/one")),
			},
			want:        []string{"{base}/one", "{base}/two", "{base}/three", "{base}/four"},
			wantSources: []string{"sitemap", "page"},
		},
		{
			name: "page sources are omitted when the sitemap fills the limit",
			routes: map[string]http.HandlerFunc{
				"/sitemap.xml": route(xmlType, urlset("{base}/one", "{base}/two")),
				"/":            route(htmlType, htmlLinks("/three")),
			},
			request:     Request{Limit: 2},
			want:        []string{"{base}/one", "{base}/two"},
			wantSources: []string{"sitemap"},
		},
		{
			name: "sitemap locations that are not absolute http URLs are dropped",
			routes: map[string]http.HandlerFunc{
				"/sitemap.xml": route(xmlType, urlset("ftp://example.test/x", "javascript:alert(1)",
					"/relative", "{base}/ok")),
			},
			want:        []string{"{base}/ok"},
			wantSources: []string{"sitemap"},
		},
		{
			name: "failing sitemaps are skipped when the page works",
			routes: map[string]http.HandlerFunc{
				"/robots.txt": route("text/plain", "Sitemap: {base}/down.xml\nSitemap: {base}/bad.xml\n"),
				"/down.xml":   status(http.StatusInternalServerError),
				"/bad.xml":    route(xmlType, "<urlset><url><loc>{base}/lost</loc></url>"),
				"/":           route(htmlType, htmlLinks("/a")),
			},
			want:        []string{"{base}/a"},
			wantSources: []string{"page"},
		},
		{
			name: "page links are resolved against the final URL",
			routes: map[string]http.HandlerFunc{
				"/":      route(htmlType, htmlLinks("sub/leaf", "/root")),
				"/sub/x": route(htmlType, htmlLinks()),
			},
			want:        []string{"{base}/sub/leaf", "{base}/root"},
			wantSources: []string{"page"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			srv := routeServer(t, tc.routes)
			req := tc.request
			req.URL = srv.URL + "/"
			res, err := Map(context.Background(), newTestFetcher(t, fetcher.Options{}), req)
			if err != nil {
				t.Fatalf("Map: %v", err)
			}
			want := make([]string, len(tc.want))
			for i, w := range tc.want {
				want[i] = strings.ReplaceAll(w, "{base}", srv.URL)
			}
			if !slices.Equal(res.Links, want) {
				t.Errorf("Links = %v, want %v", res.Links, want)
			}
			if !slices.Equal(res.Sources, tc.wantSources) {
				t.Errorf("Sources = %v, want %v", res.Sources, tc.wantSources)
			}
		})
	}
}

func TestMapIncludeSubdomains(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		subdomains  bool
		want        []string
		wantSources []string
	}{
		{
			name:        "same host only",
			subdomains:  false,
			want:        []string{"http://www.example.test/about"},
			wantSources: []string{"page"},
		},
		{
			name:       "registrable domain hosts",
			subdomains: true,
			want: []string{
				"http://blog.example.test/sm",
				"http://blog.example.test/post",
				"http://www.example.test/about",
			},
			wantSources: []string{"sitemap", "page"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			srv := routeServer(t, map[string]http.HandlerFunc{
				"/sitemap.xml": route("application/xml", urlset("http://blog.example.test/sm", "http://other.test/sm2")),
				"/": route("text/html", htmlLinks("http://blog.example.test/post", "http://other.test/x",
					"http://www.example.test/about")),
			})
			// Every hostname resolves to the loopback test server, whatever port the request names.
			target := strings.TrimPrefix(srv.URL, "http://")
			f := newTestFetcher(t, fetcher.Options{
				Resolver: staticResolver{
					"www.example.test":  {netip.MustParseAddr("127.0.0.1")},
					"blog.example.test": {netip.MustParseAddr("127.0.0.1")},
					"other.test":        {netip.MustParseAddr("127.0.0.1")},
				},
				BaseDialer: forwardDialer{target: target},
			})
			res, err := Map(context.Background(), f, Request{
				URL:               "http://www.example.test/",
				IncludeSubdomains: tc.subdomains,
			})
			if err != nil {
				t.Fatalf("Map: %v", err)
			}
			if !slices.Equal(res.Links, tc.want) {
				t.Errorf("Links = %v, want %v", res.Links, tc.want)
			}
			if !slices.Equal(res.Sources, tc.wantSources) {
				t.Errorf("Sources = %v, want %v", res.Sources, tc.wantSources)
			}
		})
	}
}

func TestMapLimitBounds(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		urls    int
		limit   int
		wantLen int
	}{
		{name: "zero means 100", urls: 150, limit: 0, wantLen: 100},
		{name: "above 1000 means 1000", urls: 1100, limit: 5000, wantLen: 1000},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			locs := make([]string, tc.urls)
			for i := range locs {
				locs[i] = fmt.Sprintf("{base}/page-%d", i)
			}
			srv := routeServer(t, map[string]http.HandlerFunc{
				"/sitemap.xml": route("application/xml", urlset(locs...)),
			})
			res, err := Map(context.Background(), newTestFetcher(t, fetcher.Options{}), Request{
				URL:   srv.URL + "/",
				Limit: tc.limit,
			})
			if err != nil {
				t.Fatalf("Map: %v", err)
			}
			if len(res.Links) != tc.wantLen {
				t.Errorf("len(Links) = %d, want %d", len(res.Links), tc.wantLen)
			}
		})
	}
}

func TestMapRobotsSitemapDirectiveCap(t *testing.T) {
	t.Parallel()

	routes := map[string]http.HandlerFunc{}
	var robots strings.Builder
	var want []string
	for i := range 12 {
		path := fmt.Sprintf("/m/%d.xml", i)
		fmt.Fprintf(&robots, "Sitemap: {base}%s\n", path)
		routes[path] = route("application/xml", urlset(fmt.Sprintf("{base}/u%d", i)))
		if i < maxRobotsSitemaps {
			want = append(want, fmt.Sprintf("{base}/u%d", i))
		}
	}
	routes["/robots.txt"] = route("text/plain", robots.String())
	srv := routeServer(t, routes)

	res, err := Map(context.Background(), newTestFetcher(t, fetcher.Options{}), Request{URL: srv.URL + "/"})
	if err != nil {
		t.Fatalf("Map: %v", err)
	}
	for i := range want {
		want[i] = strings.ReplaceAll(want[i], "{base}", srv.URL)
	}
	if !slices.Equal(res.Links, want) {
		t.Errorf("Links = %v, want %v", res.Links, want)
	}
}

func TestMapSitemapDepthLimit(t *testing.T) {
	t.Parallel()

	srv := routeServer(t, map[string]http.HandlerFunc{
		"/sitemap.xml": route("application/xml", sitemapIndex("{base}/d1.xml")),
		"/d1.xml":      route("application/xml", sitemapIndex("{base}/d2.xml")),
		"/d2.xml":      route("application/xml", sitemapIndex("{base}/d3.xml")),
		"/d3.xml":      route("application/xml", urlset("{base}/deep")),
		"/":            route("text/html", htmlLinks("/top")),
	})
	res, err := Map(context.Background(), newTestFetcher(t, fetcher.Options{}), Request{URL: srv.URL + "/"})
	if err != nil {
		t.Fatalf("Map: %v", err)
	}
	want := []string{srv.URL + "/top"}
	if !slices.Equal(res.Links, want) {
		t.Errorf("Links = %v, want %v", res.Links, want)
	}
}

func TestMapSitemapFetchCap(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/sitemap.xml" && !strings.HasPrefix(r.URL.Path, "/s/") {
			http.NotFound(w, r)
			return
		}
		attempts.Add(1)
		// Every index lists five children, so an unbounded walk would never end.
		locs := make([]string, 5)
		for k := range locs {
			locs[k] = fmt.Sprintf("http://%s/s/%d-%d.xml", r.Host, time.Now().UnixNano(), k)
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, sitemapIndex(locs...))
	}))
	t.Cleanup(srv.Close)

	_, err := Map(context.Background(), newTestFetcher(t, fetcher.Options{}), Request{URL: srv.URL + "/"})
	requireCode(t, err, rcerr.CodeFetchFailed)
	if got := attempts.Load(); got != maxSitemapFetches {
		t.Errorf("sitemap fetch attempts = %d, want %d", got, maxSitemapFetches)
	}
}

func TestMapNothingFoundIsFetchFailed(t *testing.T) {
	t.Parallel()

	srv := routeServer(t, map[string]http.HandlerFunc{
		"/": route("text/html", htmlLinks("/elsewhere/only")),
	})
	_, err := Map(context.Background(), newTestFetcher(t, fetcher.Options{}), Request{
		URL:    srv.URL + "/",
		Search: "nothing-matches",
	})
	requireCode(t, err, rcerr.CodeFetchFailed)
}

func TestMapEntryFailure(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		sitemap  bool
		wantErr  bool
		wantLink []string
	}{
		{name: "not fatal when sitemap URLs were found", sitemap: true, wantLink: []string{"{base}/one"}},
		{name: "fatal when nothing was found", sitemap: false, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			routes := map[string]http.HandlerFunc{}
			if tc.sitemap {
				routes["/sitemap.xml"] = route("application/xml", urlset("{base}/one"))
			}
			srv := routeServer(t, routes)
			entry := srv.URL + "/"
			f := failEntry{Fetcher: newTestFetcher(t, fetcher.Options{}), entry: entry}

			res, err := Map(context.Background(), f, Request{URL: entry})
			if tc.wantErr {
				requireCode(t, err, rcerr.CodeFetchFailed)
				return
			}
			if err != nil {
				t.Fatalf("Map: %v", err)
			}
			want := []string{srv.URL + "/one"}
			if !slices.Equal(res.Links, want) {
				t.Errorf("Links = %v, want %v", res.Links, want)
			}
		})
	}
}

func TestMapTimeoutIsRespected(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)

	start := time.Now()
	_, err := Map(context.Background(), newTestFetcher(t, fetcher.Options{}), Request{
		URL:     srv.URL + "/",
		Timeout: 200 * time.Millisecond,
	})
	elapsed := time.Since(start)
	requireCode(t, err, rcerr.CodeUpstreamTimeout)
	if elapsed > 5*time.Second {
		t.Errorf("Map took %v, want it to return near the 200ms timeout", elapsed)
	}
}

func TestMapRejectsInvalidURL(t *testing.T) {
	t.Parallel()

	_, err := Map(context.Background(), nil, Request{URL: "ftp://example.test/"})
	requireCode(t, err, rcerr.CodeInvalidURL)
}

func TestParseSitemapLocCap(t *testing.T) {
	t.Parallel()

	var b strings.Builder
	b.WriteString("<urlset>")
	for range maxSitemapLocs + 5 {
		b.WriteString("<url><loc>http://example.test/p</loc></url>")
	}
	b.WriteString("</urlset>")
	pages, children, err := parseSitemap(strings.NewReader(b.String()))
	if err != nil {
		t.Fatalf("parseSitemap: %v", err)
	}
	if len(pages) != maxSitemapLocs || len(children) != 0 {
		t.Errorf("pages = %d, children = %d, want %d and 0", len(pages), len(children), maxSitemapLocs)
	}
}

// bodyFetcher answers every fetch with status 200 and body.
type bodyFetcher struct {
	body []byte
}

// Fetch returns the fixed body with status 200 OK.
func (f bodyFetcher) Fetch(_ context.Context, _ fetcher.Request) (*fetcher.Response, error) {
	return &fetcher.Response{Status: http.StatusOK, Body: f.body}, nil
}

// totalAllocDelta runs fn and returns the bytes allocated while it ran. It must not run in parallel with other tests.
func totalAllocDelta(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// TestParseSitemapNestingCap checks that element nesting up to maxSitemapNesting parses and one level more fails.
func TestParseSitemapNestingCap(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		depth   int
		wantErr bool
	}{
		{name: "at the cap", depth: maxSitemapNesting},
		{name: "one past the cap", depth: maxSitemapNesting + 1, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			doc := strings.Repeat("<a>", tc.depth) + strings.Repeat("</a>", tc.depth)
			_, _, err := parseSitemap(strings.NewReader(doc))
			if (err != nil) != tc.wantErr {
				t.Fatalf("parseSitemap error = %v, wantErr %t", err, tc.wantErr)
			}
		})
	}
}

// TestFetchSitemapHostileNestingIsBounded fetches a gzip sitemap of 32 MiB of nested elements. It must fail
// without allocating the whole document.
func TestFetchSitemapHostileNestingIsBounded(t *testing.T) {
	var raw bytes.Buffer
	zw := gzip.NewWriter(&raw)
	_, _ = io.WriteString(zw, "<urlset>")
	_, _ = io.WriteString(zw, strings.Repeat("<a>", (32<<20)/3))
	_ = zw.Close()

	var err error
	delta := totalAllocDelta(func() {
		_, _, err = fetchSitemap(context.Background(), bodyFetcher{body: raw.Bytes()}, "http://example.test/hostile.xml.gz")
	})
	if err == nil {
		t.Fatal("fetchSitemap succeeded for a 32 MiB nested sitemap, want an error")
	}
	if delta > 64<<20 {
		t.Errorf("allocated %d bytes, want under %d", delta, 64<<20)
	}
}

// TestRobotsSitemapsBoundedBody checks that robots.txt is read only up to maxRobotsBytes and without splitting the whole body.
func TestRobotsSitemapsBoundedBody(t *testing.T) {
	t.Run("15 MiB of newlines", func(t *testing.T) {
		body := bytes.Repeat([]byte("\n"), 15<<20)
		var got []string
		delta := totalAllocDelta(func() {
			got = robotsSitemaps(context.Background(), bodyFetcher{body: body}, "http://example.test")
		})
		if got != nil {
			t.Errorf("robotsSitemaps = %v, want none", got)
		}
		if delta > 4<<20 {
			t.Errorf("allocated %d bytes, want under %d", delta, 4<<20)
		}
	})

	t.Run("directives after the cap are ignored", func(t *testing.T) {
		var b bytes.Buffer
		b.WriteString("Sitemap: http://example.test/in.xml\n")
		b.Write(bytes.Repeat([]byte("\n"), maxRobotsBytes))
		b.WriteString("Sitemap: http://example.test/out.xml\n")
		got := robotsSitemaps(context.Background(), bodyFetcher{body: b.Bytes()}, "http://example.test")
		want := []string{"http://example.test/in.xml"}
		if !slices.Equal(got, want) {
			t.Errorf("robotsSitemaps = %v, want %v", got, want)
		}
	})
}

// TestMapHostFilter checks which hosts links may name: the entry host and the final host of the entry fetch.
func TestMapHostFilter(t *testing.T) {
	t.Parallel()

	t.Run("apex redirects to www", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Host == "example.test" && r.URL.Path == "/":
				http.Redirect(w, r, "http://www.example.test/", http.StatusMovedPermanently)
			case r.Host == "www.example.test" && r.URL.Path == "/":
				w.Header().Set("Content-Type", "text/html")
				_, _ = io.WriteString(w, htmlLinks("/about"))
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)

		f := newHostTestFetcher(t, srv.URL)
		res, err := Map(context.Background(), f, Request{URL: "http://example.test/"})
		if err != nil {
			t.Fatalf("Map: %v", err)
		}
		want := []string{"http://www.example.test/about"}
		if !slices.Equal(res.Links, want) {
			t.Errorf("Links = %v, want %v", res.Links, want)
		}
	})

	t.Run("sitemap index child on another domain is never fetched", func(t *testing.T) {
		t.Parallel()

		// The foreign child lists a URL on the entry host. It must not appear, because the child is never fetched.
		var foreignRequests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/xml")
			switch {
			case r.Host == "www.example.test" && r.URL.Path == "/sitemap.xml":
				_, _ = io.WriteString(w, sitemapIndex("http://other.test/foreign.xml", "http://www.example.test/own.xml"))
			case r.Host == "www.example.test" && r.URL.Path == "/own.xml":
				_, _ = io.WriteString(w, urlset("http://www.example.test/own"))
			case r.Host == "other.test":
				foreignRequests.Add(1)
				_, _ = io.WriteString(w, urlset("http://www.example.test/foreign-entry"))
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)

		f := newHostTestFetcher(t, srv.URL)
		res, err := Map(context.Background(), f, Request{URL: "http://www.example.test/", IncludeSubdomains: true})
		if err != nil {
			t.Fatalf("Map: %v", err)
		}
		if got := foreignRequests.Load(); got != 0 {
			t.Errorf("requests to other.test = %d, want 0", got)
		}
		want := []string{"http://www.example.test/own"}
		if !slices.Equal(res.Links, want) {
			t.Errorf("Links = %v, want %v", res.Links, want)
		}
	})
}

// TestSameSite checks that host comparison ignores case and needs the same registrable domain.
func TestSameSite(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		a, b string
		want bool
	}{
		{name: "same host", a: "example.com", b: "example.com", want: true},
		{name: "mixed case host", a: "EXAMPLE.com", b: "example.com", want: true},
		{name: "mixed case subdomain", a: "WWW.Example.COM", b: "blog.example.com", want: true},
		{name: "other domain", a: "EXAMPLE.com", b: "other.com", want: false},
		{name: "no registrable domain, equal case-insensitively", a: "LOCALHOST", b: "localhost", want: true},
		{name: "no registrable domain, different", a: "LOCALHOST", b: "example", want: false},
		{name: "IP literal, equal", a: "127.0.0.1", b: "127.0.0.1", want: true},
		{name: "IP literal, different", a: "127.0.0.1", b: "127.0.0.2", want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := sameSite(tc.a, tc.b); got != tc.want {
				t.Errorf("sameSite(%q, %q) = %t, want %t", tc.a, tc.b, got, tc.want)
			}
		})
	}
}

// TestMapPhaseBudgets checks that one failing phase does not hide the URLs that the other phases found.
func TestMapPhaseBudgets(t *testing.T) {
	t.Parallel()

	hang := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	})
	tests := []struct {
		name     string
		routes   map[string]http.HandlerFunc
		want     []string
		wantSrcs []string
	}{
		{
			name: "hanging entry page still returns the sitemap links",
			routes: map[string]http.HandlerFunc{
				"/sitemap.xml": route("application/xml", urlset("{base}/one", "{base}/two")),
				"/":            hang,
			},
			want:     []string{"{base}/one", "{base}/two"},
			wantSrcs: []string{"sitemap"},
		},
		{
			name: "hanging robots.txt still returns the page links",
			routes: map[string]http.HandlerFunc{
				"/robots.txt": hang,
				"/":           route("text/html", htmlLinks("/a")),
			},
			want:     []string{"{base}/a"},
			wantSrcs: []string{"page"},
		},
		{
			name: "sitemap links come before page links",
			routes: map[string]http.HandlerFunc{
				"/sitemap.xml": route("application/xml", urlset("{base}/s")),
				"/":            route("text/html", htmlLinks("/p")),
			},
			want:     []string{"{base}/s", "{base}/p"},
			wantSrcs: []string{"sitemap", "page"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			srv := routeServer(t, tc.routes)
			res, err := Map(context.Background(), newTestFetcher(t, fetcher.Options{}), Request{
				URL:     srv.URL + "/",
				Timeout: time.Second,
			})
			if err != nil {
				t.Fatalf("Map: %v", err)
			}
			want := make([]string, len(tc.want))
			for i, w := range tc.want {
				want[i] = strings.ReplaceAll(w, "{base}", srv.URL)
			}
			if !slices.Equal(res.Links, want) {
				t.Errorf("Links = %v, want %v", res.Links, want)
			}
			if !slices.Equal(res.Sources, tc.wantSrcs) {
				t.Errorf("Sources = %v, want %v", res.Sources, tc.wantSrcs)
			}
		})
	}
}

// TestMapApexRedirectWithPhases checks that the host of the entry page's final URL is allowed after the phase split.
func TestMapApexRedirectWithPhases(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Host == "example.test" && r.URL.Path == "/":
			http.Redirect(w, r, "http://www.example.test/", http.StatusMovedPermanently)
		case r.URL.Path == "/sitemap.xml" && (r.Host == "example.test" || r.Host == "www.example.test"):
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, urlset("http://www.example.test/map"))
		case r.Host == "www.example.test" && r.URL.Path == "/":
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, htmlLinks("/about"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	res, err := Map(context.Background(), newHostTestFetcher(t, srv.URL), Request{URL: "http://example.test/"})
	if err != nil {
		t.Fatalf("Map: %v", err)
	}
	want := []string{"http://www.example.test/map", "http://www.example.test/about"}
	if !slices.Equal(res.Links, want) {
		t.Errorf("Links = %v, want %v", res.Links, want)
	}
}

// TestParseSitemapMarkupCap checks that a start tag up to maxMarkupBytes parses and one byte more fails.
func TestParseSitemapMarkupCap(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		attr    int
		wantErr bool
	}{
		{name: "ordinary attributes", attr: 100},
		{name: "attribute run over the cap", attr: maxMarkupBytes, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			doc := `<urlset x="` + strings.Repeat("a", tc.attr) + `"><url><loc>http://example.test/p</loc></url></urlset>`
			pages, _, err := parseSitemap(strings.NewReader(doc))
			if (err != nil) != tc.wantErr {
				t.Fatalf("parseSitemap error = %v, wantErr %t", err, tc.wantErr)
			}
			if !tc.wantErr && len(pages) != 1 {
				t.Errorf("pages = %v, want one page", pages)
			}
		})
	}
}

// TestMarkupGuard checks the construct rules of markupGuard on small inputs.
func TestMarkupGuard(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		doc     string
		wantErr string
	}{
		{name: "tag with plain attributes", doc: `<a b="c" d='e'>x</a>`},
		{name: "gt inside double quotes", doc: `<a b=">">x</a>`},
		{name: "gt inside single quotes", doc: `<a b='>'>x</a>`},
		{name: "other quote inside a quoted value", doc: `<a b='"' c="'">x</a>`},
		{name: "lt inside quotes", doc: `<a b="<x>">y</a>`},
		{name: "short quoted value with gt", doc: `<a b="` + strings.Repeat("x>", 1000) + `">y</a>`},
		{name: "quoted value with gt over the cap", doc: `<a b="` + strings.Repeat("x>", 40000) + `">y</a>`, wantErr: "exceeds"},
		{name: "quote inside comment", doc: `<!-- it's "quoted" -->`},
		{name: "dashes inside comment", doc: `<!-- a -- b -->`},
		{name: "gt and lt inside comment", doc: `<!--<>-->`},
		{name: "empty comment", doc: `<!---->`},
		{name: "end of tag inside comment is text", doc: `<!-- -> ->`},
		{name: "cdata with brackets", doc: `<![CDATA[ ]] > ]]>`},
		{name: "cdata end in text run is text", doc: `<a>]]></a>`},
		{name: "processing instruction", doc: `<?xml-stylesheet type="text/xsl" href="/s.xsl"?>`},
		{name: "empty processing instruction", doc: `<??>`},
		{name: "doctype is rejected", doc: `<!DOCTYPE x [<!ENTITY e "y">]><x/>`, wantErr: "unsupported markup declaration"},
		{name: "unknown declaration is rejected", doc: `<!-x>`, wantErr: "unsupported markup declaration"},
		{name: "unterminated tag quote over the cap", doc: `<a b="` + strings.Repeat("a>", maxMarkupBytes), wantErr: "exceeds"},
		{name: "text run over the cap", doc: strings.Repeat("x", maxMarkupBytes+1), wantErr: "exceeds"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := io.ReadAll(&markupGuard{r: strings.NewReader(tc.doc)})
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("markupGuard error = %v, want none", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("markupGuard error = %v, want it to contain %q", err, tc.wantErr)
			}
		})
	}
}

// TestParseSitemapHostileMarkupIsBounded parses 30 MiB documents whose one construct is hostile. Each must fail
// without allocating the whole construct. The subtests are not parallel, because totalAllocDelta reads global memory stats.
func TestParseSitemapHostileMarkupIsBounded(t *testing.T) {
	const size = 30 << 20
	tests := []struct {
		name string
		doc  func() string
	}{
		{name: "single start tag without gt", doc: func() string {
			return `<urlset x="` + strings.Repeat("a", size) + `">`
		}},
		{name: "start tag with gt in every attribute value", doc: func() string {
			return `<urlset x="` + strings.Repeat("a>", size/2) + `">`
		}},
		{name: "unterminated attribute value", doc: func() string {
			return `<urlset x="` + strings.Repeat("a>", size/2)
		}},
		{name: "comment with lt and gt alternating", doc: func() string {
			return `<urlset><!--` + strings.Repeat("<>", size/2) + `--></urlset>`
		}},
		{name: "cdata section", doc: func() string {
			return `<urlset><![CDATA[` + strings.Repeat("x", size) + `]]></urlset>`
		}},
		{name: "processing instruction", doc: func() string {
			return `<urlset><?` + strings.Repeat("x", size) + `?></urlset>`
		}},
		{name: "character data without lt", doc: func() string {
			return `<urlset>` + strings.Repeat("x", size) + `</urlset>`
		}},
		{name: "doctype with internal subset", doc: func() string {
			return `<!DOCTYPE urlset [<!ENTITY e "` + strings.Repeat("y", size) + `">]><urlset/>`
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			doc := tc.doc()
			var err error
			delta := totalAllocDelta(func() {
				_, _, err = parseSitemap(strings.NewReader(doc))
			})
			if err == nil {
				t.Fatal("parseSitemap succeeded for a hostile document, want an error")
			}
			if delta > 64<<20 {
				t.Errorf("allocated %d bytes, want under %d", delta, 64<<20)
			}
		})
	}
}

// TestParseSitemapNormalMarkup checks that legitimate markup that markupGuard inspects still parses.
func TestParseSitemapNormalMarkup(t *testing.T) {
	t.Parallel()

	doc := `<?xml version="1.0" encoding="UTF-8"?>
<?xml-stylesheet type="text/xsl" href="/main-sitemap.xsl"?>
<!-- Created by an SEO plugin <tags> > "quoted" -->
<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9" note="a>b">
<url><loc><![CDATA[http://example.test/cdata]]></loc></url>
<url><loc>http://example.test/plain</loc></url>
</urlset>`
	pages, _, err := parseSitemap(strings.NewReader(doc))
	if err != nil {
		t.Fatalf("parseSitemap: %v", err)
	}
	want := []string{"http://example.test/cdata", "http://example.test/plain"}
	if !slices.Equal(pages, want) {
		t.Errorf("pages = %v, want %v", pages, want)
	}
}

// TestFetchSitemapHugeStartTagIsBounded fetches gzip sitemaps whose single start tag carries 30 MiB of
// attributes. The hostile one must fail without allocating the whole tag, and a normal one must still parse.
func TestFetchSitemapHugeStartTagIsBounded(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		wantErr bool
	}{
		{
			name: "normal sitemap",
			body: urlset("http://example.test/ok"),
		},
		{
			name:    "30 MiB start tag",
			body:    `<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9" x="` + strings.Repeat("a", 30<<20) + `"><url><loc>http://example.test/huge</loc></url></urlset>`,
			wantErr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var raw bytes.Buffer
			zw := gzip.NewWriter(&raw)
			_, _ = io.WriteString(zw, tc.body)
			_ = zw.Close()

			var pages []string
			var err error
			delta := totalAllocDelta(func() {
				pages, _, err = fetchSitemap(context.Background(), bodyFetcher{body: raw.Bytes()}, "http://example.test/huge.xml.gz")
			})
			if (err != nil) != tc.wantErr {
				t.Fatalf("fetchSitemap error = %v, wantErr %t", err, tc.wantErr)
			}
			if tc.wantErr && delta > 64<<20 {
				t.Errorf("allocated %d bytes, want under %d", delta, 64<<20)
			}
			if !tc.wantErr && !slices.Equal(pages, []string{"http://example.test/ok"}) {
				t.Errorf("pages = %v, want the normal sitemap's page", pages)
			}
		})
	}
}

// newHostTestFetcher returns a Fetcher that resolves example.test and other.test to the server at serverURL.
func newHostTestFetcher(t *testing.T, serverURL string) *fetcher.Fetcher {
	t.Helper()
	target := strings.TrimPrefix(serverURL, "http://")
	return newTestFetcher(t, fetcher.Options{
		Resolver: staticResolver{
			"example.test":     {netip.MustParseAddr("127.0.0.1")},
			"www.example.test": {netip.MustParseAddr("127.0.0.1")},
			"other.test":       {netip.MustParseAddr("127.0.0.1")},
		},
		BaseDialer: forwardDialer{target: target},
	})
}

// requireCode fails the test unless err carries the rcerr code want.
func requireCode(t *testing.T, err error, want rcerr.Code) {
	t.Helper()
	got, ok := rcerr.CodeOf(err)
	if !ok || got != want {
		t.Fatalf("error = %v, want code %s", err, want)
	}
}

// FuzzParseSitemap feeds arbitrary sitemap bodies from untrusted sites to parseSitemap. It must not panic, must stop
// at maxSitemapLocs locations, and must refuse nesting deeper than maxSitemapNesting.
func FuzzParseSitemap(f *testing.F) {
	f.Add(`<?xml version="1.0"?><urlset><url><loc>https://a.example/1</loc></url></urlset>`)
	f.Add(`<sitemapindex><sitemap><loc>https://a.example/s.xml</loc></sitemap></sitemapindex>`)
	f.Add(`<!DOCTYPE x [<!ENTITY a "aaaa">]><urlset><url><loc>&a;</loc></url></urlset>`)
	f.Add(strings.Repeat("<a>", 40) + strings.Repeat("</a>", 40))
	f.Add(`<urlset><url><loc><![CDATA[https://a.example/]]></loc><loc>x</loc></url></urlset>`)
	f.Fuzz(func(t *testing.T, body string) {
		pages, children, err := parseSitemap(strings.NewReader(body))
		if err != nil {
			return
		}
		if len(pages)+len(children) > maxSitemapLocs {
			t.Fatalf("parseSitemap returned %d locations, more than %d", len(pages)+len(children), maxSitemapLocs)
		}
	})
}

// countingBudget is a fetcher.BodyReserver that tracks active bytes and concurrent reservations.
type countingBudget struct {
	mu        sync.Mutex
	inUse     int64
	active    int
	maxActive int
	granted   int
}

type countingReservation struct {
	b        *countingBudget
	size     int64
	released bool
}

func (b *countingBudget) Reserve(_ context.Context, n int64) (fetcher.BodyReservation, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.inUse += n
	b.active++
	b.granted++
	b.maxActive = max(b.maxActive, b.active)
	return &countingReservation{b: b, size: n}, nil
}

func (r *countingReservation) Grow(_ context.Context, extra int64) error {
	r.b.mu.Lock()
	defer r.b.mu.Unlock()
	r.b.inUse += extra
	r.size += extra
	return nil
}

func (r *countingReservation) Release() {
	r.b.mu.Lock()
	defer r.b.mu.Unlock()
	if r.released {
		return
	}
	r.released = true
	r.b.inUse -= r.size
	r.b.active--
}

// TestMapReleasesBodyBudget checks that Map releases every BodyReservation across robots.txt, nested sitemaps,
// non-200 responses, and the entry page, and releases each robots/sitemap response before fetching the next.
func TestMapReleasesBodyBudget(t *testing.T) {
	t.Parallel()

	const xmlType = "application/xml"
	const htmlType = "text/html; charset=utf-8"

	tests := []struct {
		name    string
		routes  map[string]http.HandlerFunc
		wantErr bool
	}{
		{
			name: "robots nested sitemaps 404 sitemap and 200 entry page",
			routes: map[string]http.HandlerFunc{
				"/robots.txt": route("text/plain", "Sitemap: {base}/index.xml\nSitemap: {base}/missing.xml\n"),
				"/index.xml":  route(xmlType, sitemapIndex("{base}/child1.xml", "{base}/child2.xml")),
				"/child1.xml": route(xmlType, urlset("{base}/s1")),
				"/child2.xml": status(http.StatusInternalServerError),
				"/":           route(htmlType, htmlLinks("/page1")),
			},
		},
		{
			name: "404 robots 404 sitemap and 404 entry page",
			routes: map[string]http.HandlerFunc{
				"/": status(http.StatusNotFound),
			},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			srv := routeServer(t, tc.routes)
			budget := &countingBudget{}
			f := newTestFetcher(t, fetcher.Options{BodyReserver: budget})

			res, err := Map(context.Background(), f, Request{URL: srv.URL + "/"})
			if (err != nil) != tc.wantErr {
				t.Fatalf("Map error = %v, wantErr %t", err, tc.wantErr)
			}
			if !tc.wantErr && len(res.Links) == 0 {
				t.Fatal("Map returned no links")
			}

			budget.mu.Lock()
			inUse, active, maxActive, granted := budget.inUse, budget.active, budget.maxActive, budget.granted
			budget.mu.Unlock()

			if granted == 0 {
				t.Fatal("expected at least one body reservation")
			}
			if inUse != 0 || active != 0 {
				t.Fatalf("body budget leaked: inUse=%d active=%d (granted=%d), want 0", inUse, active, granted)
			}
			if maxActive > 1 {
				t.Fatalf("maxActive reservations = %d, want 1 (each response released before next fetch)", maxActive)
			}
		})
	}
}

// TestRobotsSitemapsSkipsOverlongLines checks that a line longer than 64 KiB in robots.txt is skipped cleanly instead
// of aborting scanning and dropping later Sitemap directives.
func TestRobotsSitemapsSkipsOverlongLines(t *testing.T) {
	t.Parallel()

	longLine := "Disallow: /" + strings.Repeat("a", maxRobotsLineBytes+4096) + "\n"
	mediumLine := "Sitemap: http://example.test/" + strings.Repeat("b", 5000) + ".xml\n"
	body := longLine +
		"Sitemap: http://example.test/after-long.xml\r\n" +
		mediumLine +
		"Disallow: /" + strings.Repeat("c", maxRobotsLineBytes+100) + "\n" +
		"Sitemap: http://example.test/final-no-newline.xml"

	got := parseRobotsSitemaps([]byte(body))
	want := []string{
		"http://example.test/after-long.xml",
		"http://example.test/" + strings.Repeat("b", 5000) + ".xml",
		"http://example.test/final-no-newline.xml",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("parseRobotsSitemaps = %v, want %v", got, want)
	}
}

// FuzzRobotsSitemaps feeds arbitrary robots.txt bodies to parseRobotsSitemaps. It must not panic, must respect
// maxRobotsSitemaps, and must return only absolute http(s) URLs with a host.
func FuzzRobotsSitemaps(f *testing.F) {
	f.Add([]byte("User-agent: *\nSitemap: https://example.test/sitemap.xml\n"))
	f.Add([]byte(strings.Repeat("x", 70<<10) + "\nSitemap: https://example.test/after.xml"))
	f.Add([]byte("Sitemap: ftp://example.test/a.xml\r\nsitemap: http://example.test/b.xml\r\n"))
	f.Add([]byte(strings.Repeat("Sitemap: https://example.test/s.xml\n", 15)))
	f.Add([]byte(""))
	f.Fuzz(func(t *testing.T, body []byte) {
		got := parseRobotsSitemaps(body)
		if len(got) > maxRobotsSitemaps {
			t.Fatalf("got %d sitemaps, want at most %d", len(got), maxRobotsSitemaps)
		}
		for _, raw := range got {
			u, err := url.Parse(raw)
			if err != nil || !isHTTP(u) {
				t.Fatalf("returned non-HTTP URL %q (err=%v)", raw, err)
			}
		}
	})
}

// FuzzMapCollector feeds arbitrary candidate URLs, search filters, and host rules into collector.add.
func FuzzMapCollector(f *testing.F) {
	f.Add("https://www.example.test/a", "docs", true, 5, "https://docs.example.test/intro#top\nhttps://WWW.EXAMPLE.TEST/docs\nftp://example.test/x\njavascript:alert(1)")
	f.Add("http://127.0.0.1:8080/", "", false, 0, "http://127.0.0.1:8080/a#1\nhttp://127.0.0.1:8080/a#2\nhttp://127.0.0.2:8080/b")
	f.Add("https://example.test/", "q", false, 2000, "https://example.test/Q?a=1\nhttps://sub.example.test/q\n/relative")
	f.Fuzz(func(t *testing.T, entryRaw, search string, includeSubdomains bool, limit int, lines string) {
		entry, err := url.Parse(entryRaw)
		if err != nil || !isHTTP(entry) {
			entry, _ = url.Parse("https://www.example.test/")
		}
		c := newCollector(entry, Request{
			Search:            search,
			IncludeSubdomains: includeSubdomains,
			Limit:             limit,
		})
		for i, line := range strings.Split(lines, "\n") {
			src := sourceSitemap
			if i%2 == 1 {
				src = sourcePage
			}
			c.add(line, src)
		}
		if len(c.links) > c.limit {
			t.Fatalf("len(links) = %d, exceeds limit %d", len(c.links), c.limit)
		}
		if (len(c.links) == 0) != (len(c.sources) == 0) {
			t.Fatalf("links=%d sources=%d mismatch", len(c.links), len(c.sources))
		}
		seen := make(map[string]bool, len(c.links))
		lowerSearch := strings.ToLower(search)
		for _, link := range c.links {
			if seen[link] {
				t.Fatalf("duplicate link %q", link)
			}
			seen[link] = true
			if strings.Contains(link, "#") {
				t.Fatalf("link %q contains fragment", link)
			}
			u, err := url.Parse(link)
			if err != nil || !isHTTP(u) {
				t.Fatalf("invalid link %q (err=%v)", link, err)
			}
			if u.Host != strings.ToLower(u.Host) {
				t.Fatalf("host %q is not lower-case", u.Host)
			}
			if !c.hostAllowed(u.Hostname()) {
				t.Fatalf("host %q should not have been allowed", u.Hostname())
			}
			if !strings.Contains(strings.ToLower(link), lowerSearch) {
				t.Fatalf("link %q does not match search %q", link, lowerSearch)
			}
		}
	})
}
