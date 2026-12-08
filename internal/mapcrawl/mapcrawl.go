// Package mapcrawl discovers the URLs of a site without a browser. It reads the Sitemap directives of
// robots.txt (or /sitemap.xml when there are none), the sitemaps they name, and the links of the entry page.
//
// Map is discovery only: robots.txt Disallow rules are not enforced.
package mapcrawl

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/publicsuffix"

	"github.com/webtile-oss/scrape/internal/extract"
	"github.com/webtile-oss/scrape/internal/fetcher"
	"github.com/webtile-oss/scrape/internal/netutil"
	"github.com/webtile-oss/scrape/internal/rcerr"
)

const (
	defaultLimit      = 100
	maxLimit          = 1000
	defaultTimeout    = 15 * time.Second
	maxRobotsSitemaps = 10
	maxSitemapFetches = 20
	// maxSitemapDepth is the deepest sitemap index level that is fetched. The sitemaps named by robots.txt
	// or /sitemap.xml are level 0.
	maxSitemapDepth = 2
	maxSitemapLocs  = 50000
	maxSitemapBytes = 32 << 20
	// maxSitemapNesting is the deepest XML element nesting that a sitemap may use. A sitemap nested deeper is an error.
	maxSitemapNesting = 16
	// maxRobotsBytes caps the part of robots.txt that is read. Bytes after it are ignored.
	maxRobotsBytes = 500 << 10
	// maxRobotsLineBytes caps a single robots.txt line. Longer lines are skipped without aborting parsing.
	maxRobotsLineBytes = 64 << 10
	// maxCandidates caps the sitemap URLs buffered before the host, search and limit filters run.
	maxCandidates = 5000
	// maxMarkupBytes caps one XML construct: a text run, a tag, a comment, a CDATA section or a processing
	// instruction. A longer construct is an error, so encoding/xml never buffers more than this for one token.
	maxMarkupBytes = 64 << 10

	sourceSitemap = "sitemap"
	sourcePage    = "page"
)

// Fetcher fetches one URL. *fetcher.Fetcher satisfies it.
type Fetcher interface {
	Fetch(ctx context.Context, req fetcher.Request) (*fetcher.Response, error)
}

// Request describes one discovery run.
type Request struct {
	// URL is the entry page. A URL without a scheme is fetched as https.
	URL string
	// Search keeps only the URLs that contain it, compared case-insensitively. Empty keeps every URL.
	Search string
	// IncludeSubdomains also keeps URLs on other hosts of the registrable domain of the entry host or of its final host after redirects.
	IncludeSubdomains bool
	// Limit caps the number of links. Zero or a negative value means 100; values above 1000 mean 1000.
	Limit int
	// Timeout bounds the whole call. Zero or a negative value means 15 s.
	Timeout time.Duration
}

// Result holds the discovered links.
type Result struct {
	// Links are the absolute http and https URLs without fragments, de-duplicated in first-seen order.
	Links []string
	// Sources lists each source that contributed a link once, in first-seen order. Each value is "sitemap" or "page".
	Sources []string
}

// Map discovers the URLs of the site behind req.URL.
//
// The sitemaps are read first, within 60% of the timeout. The entry page is fetched next, with the time that
// remains. Then the links are filtered. A failed or hanging phase is skipped when another phase found URLs.
//
// It returns the error of the entry page fetch only when no URL was found; a failed sitemap is skipped.
// When nothing is found and no fetch failed, it returns an FETCH_FAILED error.
func Map(ctx context.Context, f Fetcher, req Request) (*Result, error) {
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	entry, err := netutil.NormalizeURL(req.URL)
	if err != nil {
		return nil, err
	}
	c := newCollector(entry, req)
	origin := entry.Scheme + "://" + entry.Host

	collectSitemapPhase(ctx, f, c, origin, timeout/5*3)

	// The final host of the entry page is allowed only after the fetch, so the filters run after it.
	entryResp, entryErr := f.Fetch(ctx, fetcher.Request{URL: entry.String()})
	defer releaseResponse(entryResp)
	if entryErr == nil {
		c.allowHost(entryResp.FinalURL.Hostname())
		entryErr = collectPage(ctx, c, entryResp)
	}
	c.filter()
	switch {
	case len(c.links) > 0:
		return &Result{Links: c.links, Sources: c.sources}, nil
	case entryErr != nil:
		return nil, entryErr
	default:
		return nil, rcerr.New(rcerr.CodeFetchFailed, "no urls discovered")
	}
}

// candidate is a URL found by a source, before the host, search and limit filters.
type candidate struct {
	raw    string
	source string
}

// collector accumulates the filtered, de-duplicated links of one Map call.
type collector struct {
	// hosts are the lower-case hosts that links may name: the entry host and the final host of the entry fetch.
	hosts map[string]bool
	// domains are the registrable domains of hosts. They admit other hosts when includeSubdomains is set.
	domains           map[string]bool
	includeSubdomains bool
	search            string
	limit             int
	// candidates are the unfiltered URLs in discovery order. Sitemap URLs come first, then page links.
	candidates []candidate
	seen       map[string]bool
	links      []string
	sources    []string
	sourceSeen map[string]bool
}

// newCollector returns a collector that filters for the entry URL and the request's options.
func newCollector(entry *url.URL, req Request) *collector {
	limit := req.Limit
	switch {
	case limit <= 0:
		limit = defaultLimit
	case limit > maxLimit:
		limit = maxLimit
	}
	c := &collector{
		hosts:             make(map[string]bool),
		domains:           make(map[string]bool),
		includeSubdomains: req.IncludeSubdomains,
		search:            strings.ToLower(req.Search),
		limit:             limit,
		seen:              make(map[string]bool),
		sourceSeen:        make(map[string]bool),
	}
	c.allowHost(entry.Hostname())
	return c
}

// allowHost admits host and its registrable domain. With IncludeSubdomains, every host of an admitted domain is kept.
func (c *collector) allowHost(host string) {
	host = strings.ToLower(host)
	c.hosts[host] = true
	if domain := registrableDomain(host); domain != "" {
		c.domains[domain] = true
	}
}

// full reports whether the collector holds the limit number of links.
func (c *collector) full() bool {
	return len(c.links) >= c.limit
}

// bufferFull reports whether the candidate buffer holds maxCandidates URLs.
func (c *collector) bufferFull() bool {
	return len(c.candidates) >= maxCandidates
}

// push buffers raw, found by source, for filter.
func (c *collector) push(raw, source string) {
	c.candidates = append(c.candidates, candidate{raw: raw, source: source})
}

// filter adds the buffered candidates in discovery order, as add does.
func (c *collector) filter() {
	for _, cand := range c.candidates {
		c.add(cand.raw, cand.source)
	}
}

// add keeps raw when it is an http or https URL that passes the host and search filters and is not yet present.
//
// The URL loses its fragment and its host is lower-cased. source is recorded only when raw is kept.
func (c *collector) add(raw, source string) {
	if c.full() {
		return
	}
	u, err := url.Parse(raw)
	if err != nil || !isHTTP(u) {
		return
	}
	u.Host = strings.ToLower(u.Host)
	u.Fragment = ""
	u.RawFragment = ""
	if !c.hostAllowed(u.Hostname()) {
		return
	}
	link := u.String()
	if !strings.Contains(strings.ToLower(link), c.search) || c.seen[link] {
		return
	}
	c.seen[link] = true
	c.links = append(c.links, link)
	if !c.sourceSeen[source] {
		c.sourceSeen[source] = true
		c.sources = append(c.sources, source)
	}
}

// hostAllowed reports whether host is an allowed host, or with IncludeSubdomains a host of an allowed registrable domain.
func (c *collector) hostAllowed(host string) bool {
	if c.hosts[host] {
		return true
	}
	if !c.includeSubdomains {
		return false
	}
	domain := registrableDomain(host)
	return domain != "" && c.domains[domain]
}

// registrableDomain returns the eTLD+1 of host. It returns "" for IP literals and for hosts without one,
// so that only the exact host matches them.
func registrableDomain(host string) string {
	if net.ParseIP(host) != nil {
		return ""
	}
	domain, err := publicsuffix.EffectiveTLDPlusOne(host)
	if err != nil {
		return ""
	}
	return domain
}

// sameSite reports whether hosts a and b share a registrable domain. When either has none, the hosts must be equal.
// The comparison ignores case.
func sameSite(a, b string) bool {
	a, b = strings.ToLower(a), strings.ToLower(b)
	da, db := registrableDomain(a), registrableDomain(b)
	if da == "" || db == "" {
		return a == b
	}
	return da == db
}

// isHTTP reports whether u is an absolute http or https URL with a host.
func isHTTP(u *url.URL) bool {
	return (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != ""
}

// robotsSitemaps returns up to maxRobotsSitemaps absolute http or https Sitemap directives from origin's robots.txt.
//
// A robots.txt that cannot be fetched or does not answer 200 OK yields no directives.
func robotsSitemaps(ctx context.Context, f Fetcher, origin string) []string {
	resp, err := fetchOK(ctx, f, origin+"/robots.txt")
	if err != nil {
		return nil
	}
	defer releaseResponse(resp)
	return parseRobotsSitemaps(resp.Body)
}

// parseRobotsSitemaps extracts up to maxRobotsSitemaps absolute http or https Sitemap directives from a robots.txt body.
//
// Bytes after maxRobotsBytes are ignored, and any line longer than maxRobotsLineBytes is skipped cleanly so later
// directives are still read.
func parseRobotsSitemaps(body []byte) []string {
	if len(body) > maxRobotsBytes {
		body = body[:maxRobotsBytes]
	}
	var sitemaps []string
	r := bufio.NewReader(bytes.NewReader(body))
	for {
		line, overlong, eof := readRobotsLine(r, maxRobotsLineBytes)
		if !overlong && len(line) > 0 {
			key, value, ok := strings.Cut(string(line), ":")
			if ok && strings.EqualFold(strings.TrimSpace(key), "sitemap") {
				if u, err := url.Parse(strings.TrimSpace(value)); err == nil && isHTTP(u) {
					sitemaps = append(sitemaps, u.String())
					if len(sitemaps) == maxRobotsSitemaps {
						break
					}
				}
			}
		}
		if eof {
			break
		}
	}
	return sitemaps
}

// readRobotsLine reads the next line from r. Lines longer than maxLen bytes are drained and reported as overlong
// without buffering past maxLen.
func readRobotsLine(r *bufio.Reader, maxLen int) (line []byte, overlong, eof bool) {
	frag, err := r.ReadSlice('\n')
	if !errors.Is(err, bufio.ErrBufferFull) {
		return bytes.TrimRight(frag, "\r\n"), false, err != nil
	}
	var buf []byte
	if len(frag) > maxLen {
		overlong = true
	} else {
		buf = append([]byte(nil), frag...)
	}
	for errors.Is(err, bufio.ErrBufferFull) {
		frag, err = r.ReadSlice('\n')
		if overlong {
			continue
		}
		part := frag
		if !errors.Is(err, bufio.ErrBufferFull) {
			part = bytes.TrimRight(frag, "\r\n")
		}
		if len(part) > maxLen-len(buf) {
			overlong = true
			buf = nil
			continue
		}
		buf = append(buf, part...)
	}
	if overlong {
		return nil, true, err != nil
	}
	return bytes.TrimRight(buf, "\r\n"), false, err != nil
}

// sitemapRef is a sitemap URL queued for fetching together with its index depth.
type sitemapRef struct {
	url   string
	depth int
}

// collectSitemapPhase reads robots.txt and the sitemaps it names, or /sitemap.xml, into c. The phase ends when
// budget has passed, so that the later phases keep the rest of the timeout.
func collectSitemapPhase(ctx context.Context, f Fetcher, c *collector, origin string, budget time.Duration) {
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	roots := robotsSitemaps(ctx, f, origin)
	if len(roots) == 0 {
		roots = []string{origin + "/sitemap.xml"}
	}
	collectSitemaps(ctx, f, c, roots)
}

// collectSitemaps fetches the sitemaps breadth-first, starting from roots, and buffers their page URLs in c.
//
// It stops at maxSitemapFetches attempts, at maxSitemapDepth index levels, when the candidate buffer is full,
// or when ctx is done. A sitemap that fails to fetch or parse is skipped.
func collectSitemaps(ctx context.Context, f Fetcher, c *collector, roots []string) {
	queue := make([]sitemapRef, 0, len(roots))
	for _, root := range roots {
		queue = append(queue, sitemapRef{url: root})
	}
	seen := make(map[string]bool)
	attempts := 0
	for len(queue) > 0 && attempts < maxSitemapFetches && !c.bufferFull() && ctx.Err() == nil {
		ref := queue[0]
		queue = queue[1:]
		if seen[ref.url] {
			continue
		}
		seen[ref.url] = true
		attempts++

		pages, children, err := fetchSitemap(ctx, f, ref.url)
		if err != nil {
			continue
		}
		for _, page := range pages {
			if c.bufferFull() {
				break
			}
			c.push(page, sourceSitemap)
		}
		if ref.depth == maxSitemapDepth {
			continue
		}
		parent, err := url.Parse(ref.url)
		if err != nil {
			continue
		}
		for _, child := range children {
			childURL, err := url.Parse(child)
			if err != nil || !sameSite(parent.Hostname(), childURL.Hostname()) {
				continue
			}
			queue = append(queue, sitemapRef{url: child, depth: ref.depth + 1})
		}
	}
}

// fetchSitemap fetches one sitemap and returns the page and child sitemap locations it lists.
//
// A gzip-compressed body is decompressed while it is parsed. Decompressed data over maxSitemapBytes is an error.
func fetchSitemap(ctx context.Context, f Fetcher, rawURL string) ([]string, []string, error) {
	resp, err := fetchOK(ctx, f, rawURL)
	if err != nil {
		return nil, nil, err
	}
	defer releaseResponse(resp)
	body := resp.Body
	var r io.Reader = bytes.NewReader(body)
	if bytes.HasPrefix(body, []byte{0x1f, 0x8b}) {
		zr, err := gzip.NewReader(r)
		if err != nil {
			return nil, nil, fmt.Errorf("sitemap %s: open gzip: %w", rawURL, err)
		}
		defer func() { _ = zr.Close() }()
		r = zr
	}
	limited := &io.LimitedReader{R: r, N: maxSitemapBytes + 1}
	pages, children, err := parseSitemap(limited)
	if limited.N <= 0 {
		return nil, nil, fmt.Errorf("sitemap %s exceeds %d bytes", rawURL, maxSitemapBytes)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("sitemap %s: %w", rawURL, err)
	}
	return pages, children, nil
}

// parseSitemap streams r as XML and returns the <loc> text of the <url> entries (pages) and of the
// <sitemap> entries (child sitemaps). It reads at most maxSitemapLocs locations. It fails on malformed XML and
// on element nesting deeper than maxSitemapNesting.
func parseSitemap(r io.Reader) ([]string, []string, error) {
	dec := xml.NewDecoder(&markupGuard{r: r})
	var pages, children []string
	// open holds the names of the elements that are open at the current position.
	var open []string
	// loc collects the text of the <loc> element that is open, or is nil outside one. locDepth is its len(open).
	var loc *strings.Builder
	locDepth := 0
	locInURL := false
	locs := 0
	for locs < maxSitemapLocs {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, fmt.Errorf("parse sitemap: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if len(open) == maxSitemapNesting {
				return nil, nil, fmt.Errorf("parse sitemap: element nesting exceeds %d", maxSitemapNesting)
			}
			parent := ""
			if n := len(open); n > 0 {
				parent = open[n-1]
			}
			if t.Name.Local == "loc" && (parent == "url" || parent == "sitemap") {
				loc = &strings.Builder{}
				locInURL = parent == "url"
				locDepth = len(open) + 1
			}
			open = append(open, t.Name.Local)
		case xml.CharData:
			if loc != nil && len(open) == locDepth {
				loc.Write(t)
			}
		case xml.EndElement:
			if loc != nil && len(open) == locDepth {
				locs++
				text := strings.TrimSpace(loc.String())
				if locInURL {
					pages = append(pages, text)
				} else {
					children = append(children, text)
				}
				loc = nil
			}
			if n := len(open); n > 0 {
				open = open[:n-1]
			}
		}
	}
	return pages, children, nil
}

// markupState is the position of markupGuard in the XML grammar.
type markupState uint8

const (
	// markupText is character data between markup.
	markupText markupState = iota
	// markupOpen is the byte just after '<'.
	markupOpen
	// markupTag is a start or end tag. A quoted attribute value inside it is tracked by markupGuard.quote.
	markupTag
	// markupBang follows "<!" until the declaration kind is known.
	markupBang
	// markupComment is the body of <!-- ... -->.
	markupComment
	// markupCDATA is the body of <![CDATA[ ... ]]>.
	markupCDATA
	// markupPI is the body of <? ... ?>.
	markupPI
)

// markupGuard passes reads of r through and fails as soon as one XML construct exceeds maxMarkupBytes.
//
// It is a byte state machine over the constructs that encoding/xml would buffer whole. Text runs end at '<'.
// A tag ends at a '>' that is outside a quoted attribute value, so '<' and '>' inside quotes do not end it.
// A comment ends only at "-->", a CDATA section only at "]]>", and a processing instruction only at "?>".
// Any other "<!" declaration, such as DOCTYPE, fails at once, because sitemaps never use one.
// The byte count restarts at each transition, so a construct is bounded on its own.
type markupGuard struct {
	r     io.Reader
	state markupState
	// count is the number of bytes read since the current construct began.
	count int
	// quote is the quote byte that opened the attribute value being read, or 0 outside one.
	quote byte
	// bang holds the bytes after "<!" while the declaration kind is unknown.
	bang []byte
	// tail holds the last three bytes of a comment, CDATA section or processing instruction.
	tail [3]byte
}

// Read reads from the wrapped reader and fails when a construct is too long or is an unsupported declaration.
func (g *markupGuard) Read(p []byte) (int, error) {
	n, err := g.r.Read(p)
	for _, b := range p[:n] {
		if stepErr := g.step(b); stepErr != nil {
			return n, stepErr
		}
	}
	return n, err
}

// step advances the state machine over one byte.
func (g *markupGuard) step(b byte) error {
	g.count++
	if g.count > maxMarkupBytes {
		return fmt.Errorf("markup construct exceeds %d bytes", maxMarkupBytes)
	}
	switch g.state {
	case markupText:
		if b == '<' {
			g.enter(markupOpen)
		}
	case markupOpen:
		switch b {
		case '!':
			g.enter(markupBang)
		case '?':
			g.enter(markupPI)
		default:
			g.enter(markupTag)
			g.tagByte(b)
		}
	case markupTag:
		g.tagByte(b)
	case markupBang:
		return g.bangByte(b)
	case markupComment:
		g.tail = [3]byte{g.tail[1], g.tail[2], b}
		if g.tail == [3]byte{'-', '-', '>'} {
			g.enter(markupText)
		}
	case markupCDATA:
		g.tail = [3]byte{g.tail[1], g.tail[2], b}
		if g.tail == [3]byte{']', ']', '>'} {
			g.enter(markupText)
		}
	case markupPI:
		g.tail = [3]byte{g.tail[1], g.tail[2], b}
		if [2]byte{g.tail[1], g.tail[2]} == [2]byte{'?', '>'} {
			g.enter(markupText)
		}
	}
	return nil
}

// enter starts construct s and restarts its byte count.
func (g *markupGuard) enter(s markupState) {
	g.state = s
	g.count = 0
	g.quote = 0
	g.bang = g.bang[:0]
	g.tail = [3]byte{}
}

// tagByte advances a start or end tag over b. A '>' outside a quoted attribute value ends the tag.
func (g *markupGuard) tagByte(b byte) {
	switch {
	case g.quote != 0:
		if b == g.quote {
			g.quote = 0
		}
	case b == '"' || b == '\'':
		g.quote = b
	case b == '>':
		g.enter(markupText)
	}
}

// bangByte reads the bytes after "<!" and enters a comment for "--" or a CDATA section for "[CDATA[".
func (g *markupGuard) bangByte(b byte) error {
	g.bang = append(g.bang, b)
	switch s := string(g.bang); {
	case s == "--":
		g.enter(markupComment)
	case s == "[CDATA[":
		g.enter(markupCDATA)
	case strings.HasPrefix("--", s) || strings.HasPrefix("[CDATA[", s):
		// s is still a prefix of a supported declaration.
	default:
		return fmt.Errorf("unsupported markup declaration <!%s", g.bang)
	}
	return nil
}

// collectPage buffers the links of the entry page resp in c when it is an HTML document.
func collectPage(ctx context.Context, c *collector, resp *fetcher.Response) error {
	if resp.ContentType != "text/html" && resp.ContentType != "application/xhtml+xml" {
		return nil
	}
	doc, err := extract.Extract(ctx, extract.Document{
		URL:         resp.FinalURL,
		ContentType: resp.ContentType,
		Body:        resp.Body,
	}, extract.Options{})
	if err != nil {
		return err
	}
	for _, link := range doc.Links {
		c.push(link, sourcePage)
	}
	return nil
}

// fetchOK returns the response of rawURL when the fetch succeeds and the response is 200 OK.
// Callers must release the returned response with releaseResponse; non-200 responses are released here.
func fetchOK(ctx context.Context, f Fetcher, rawURL string) (*fetcher.Response, error) {
	resp, err := f.Fetch(ctx, fetcher.Request{URL: rawURL})
	if err != nil {
		releaseResponse(resp)
		return nil, fmt.Errorf("fetch %s: %w", rawURL, err)
	}
	if resp == nil {
		return nil, fmt.Errorf("fetch %s: empty response", rawURL)
	}
	if resp.Status != http.StatusOK {
		releaseResponse(resp)
		return nil, fmt.Errorf("fetch %s: status %d", rawURL, resp.Status)
	}
	return resp, nil
}

// releaseResponse calls resp.Release when present.
func releaseResponse(resp *fetcher.Response) {
	if resp != nil && resp.Release != nil {
		resp.Release()
	}
}
