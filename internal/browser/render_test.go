package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/fetch"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/webtile-oss/scrape/internal/rcerr"
)

// newTabState returns a tab state for a render of the URL origin with the given caller headers. continueAuth records the
// authentication answers it receives.
func newTabState(t *testing.T, origin string, headers map[string]string, answers *[]fetch.ContinueWithAuthParams) *tabState {
	t.Helper()
	originURL, err := url.Parse(origin)
	if err != nil {
		t.Fatalf("parse origin %q: %v", origin, err)
	}
	return &tabState{
		logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		proxyUser:      proxyUsername,
		proxyPass:      "proxy-secret",
		revoke:         func() {},
		origin:         originURL,
		headers:        headers,
		domContent:     make(chan struct{}),
		pending:        make(map[network.RequestID]struct{}),
		pendingMainDoc: make(map[network.RequestID]struct{}),
		paused:         make(map[fetch.RequestID]struct{}),
		leftSite:       make(map[network.RequestID]struct{}),
		docHosts:       []string{hostOf(origin)},
		continueAuth: func(_ context.Context, params fetch.ContinueWithAuthParams) error {
			*answers = append(*answers, params)
			return nil
		},
	}
}

// TestAnswerAuthChallengeSource checks that only a proxy challenge gets the proxy credentials. Every origin challenge,
// including one without a challenge record, is cancelled, so the proxy password never reaches an origin.
func TestAnswerAuthChallengeSource(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		challenge *fetch.AuthChallenge
		want      fetch.AuthChallengeResponse
	}{
		{
			name:      "proxy challenge gets the proxy credentials",
			challenge: &fetch.AuthChallenge{Source: fetch.AuthChallengeSourceProxy},
			want: fetch.AuthChallengeResponse{
				Response: fetch.AuthChallengeResponseResponseProvideCredentials,
				Username: proxyUsername,
				Password: "proxy-secret",
			},
		},
		{
			name:      "origin challenge is cancelled",
			challenge: &fetch.AuthChallenge{Source: fetch.AuthChallengeSourceServer},
			want:      fetch.AuthChallengeResponse{Response: fetch.AuthChallengeResponseResponseCancelAuth},
		},
		{
			name: "challenge without a record is cancelled",
			want: fetch.AuthChallengeResponse{Response: fetch.AuthChallengeResponseResponseCancelAuth},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var answers []fetch.ContinueWithAuthParams
			st := newTabState(t, "http://site.example/", nil, &answers)
			st.answerAuth(context.Background(), &fetch.EventAuthRequired{RequestID: "auth-1", AuthChallenge: tt.challenge})
			if len(answers) != 1 {
				t.Fatalf("answers = %d, want one ContinueWithAuth", len(answers))
			}
			if answers[0].RequestID != "auth-1" {
				t.Fatalf("RequestID = %q, want auth-1", answers[0].RequestID)
			}
			if got := answers[0].AuthChallengeResponse; *got != tt.want {
				t.Fatalf("AuthChallengeResponse = %+v, want %+v", *got, tt.want)
			}
		})
	}
}

func TestBlockLogSinceReportsRefusedHost(t *testing.T) {
	t.Parallel()

	var log blockLog
	start := time.Now()
	log.record("Internal.Example", rcerr.CodeSSRFBlocked)
	log.record("ads.example", "")

	if host, code, ok := log.since([]string{"internal.example"}, start); !ok || host != "internal.example" || code != rcerr.CodeSSRFBlocked {
		t.Fatalf("since(internal.example) = %q, %s, %t; want internal.example SSRF_BLOCKED", host, code, ok)
	}
	if _, _, ok := log.since([]string{"ads.example"}, start); ok {
		t.Fatal("since(ads.example) reported an ad-block refusal, which no render reports")
	}
	if _, _, ok := log.since([]string{"other.example"}, start); ok {
		t.Fatal("since(other.example) reported a host that was never refused")
	}
	if _, _, ok := log.since([]string{"internal.example"}, time.Now().Add(time.Hour)); ok {
		t.Fatal("since() reported a refusal from before the render started")
	}
}

// TestBlockLogSkipsAdBlockRefusals checks that an ad-block refusal, which carries no code, is not stored at all.
func TestBlockLogSkipsAdBlockRefusals(t *testing.T) {
	t.Parallel()

	var log blockLog
	log.record("ads.example", "")
	if len(log.index) != 0 {
		t.Fatalf("block log holds %d hosts after an ad-block refusal, want 0", len(log.index))
	}
}

// TestBlockLogDropsEntriesOlderThanWindow checks the two-minute window. An entry exactly as old as the window is kept,
// and an older one is dropped when the next refusal is recorded.
func TestBlockLogDropsEntriesOlderThanWindow(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_000_000, 0)
	log := blockLog{now: func() time.Time { return now }}
	log.record("old.example", rcerr.CodeSSRFBlocked)

	now = now.Add(blockLogWindow)
	log.record("mid.example", rcerr.CodeSSRFBlocked)
	if _, _, ok := log.since([]string{"old.example"}, time.Time{}); !ok {
		t.Fatal("entry exactly at the window was dropped")
	}

	now = now.Add(time.Second)
	log.record("new.example", rcerr.CodeSSRFBlocked)
	if _, _, ok := log.since([]string{"old.example"}, time.Time{}); ok {
		t.Fatal("entry older than the window survived a new record")
	}
	if got := len(log.index); got != 2 {
		t.Fatalf("hosts after the window = %d, want 2 (mid and new)", got)
	}
}

// TestBlockLogRecordRefreshesHost checks that a host recorded again becomes the newest entry, so the cap drops another
// host first.
func TestBlockLogRecordRefreshesHost(t *testing.T) {
	t.Parallel()

	now := time.Unix(0, 0)
	log := blockLog{now: func() time.Time { return now }}
	for i := range blockLogCap {
		now = now.Add(time.Millisecond)
		log.record(fmt.Sprintf("host%d.example", i), rcerr.CodeSSRFBlocked)
	}
	now = now.Add(time.Millisecond)
	log.record("host0.example", rcerr.CodeSSRFBlocked)
	now = now.Add(time.Millisecond)
	log.record("extra.example", rcerr.CodeSSRFBlocked)

	if _, _, ok := log.since([]string{"host0.example"}, time.Time{}); !ok {
		t.Fatal("the refreshed host was dropped before an older host")
	}
	if _, _, ok := log.since([]string{"host1.example"}, time.Time{}); ok {
		t.Fatal("the oldest host survived the cap")
	}
}

// TestBlockLogLongRunSimulation records 100000 distinct hosts. The map must never hold more than blockLogCap hosts, the
// newest hosts must remain, and a long silence must empty the log at the next record.
func TestBlockLogLongRunSimulation(t *testing.T) {
	t.Parallel()

	const hosts = 100000
	now := time.Unix(0, 0)
	log := &blockLog{now: func() time.Time { return now }}
	for i := range hosts {
		now = now.Add(time.Millisecond)
		log.record(fmt.Sprintf("host%d.example", i), rcerr.CodeSSRFBlocked)
		if n := len(log.index); n > blockLogCap {
			t.Fatalf("after %d records the block log holds %d hosts, want at most %d", i+1, n, blockLogCap)
		}
	}
	if got := log.entries.Len(); got != len(log.index) {
		t.Fatalf("list holds %d entries but the index holds %d hosts", got, len(log.index))
	}
	if _, _, ok := log.since([]string{fmt.Sprintf("host%d.example", hosts-1)}, time.Time{}); !ok {
		t.Fatal("the newest host was dropped")
	}
	if _, _, ok := log.since([]string{"host0.example"}, time.Time{}); ok {
		t.Fatal("the oldest host survived 100000 records")
	}

	now = now.Add(3 * time.Minute)
	log.record("fresh.example", rcerr.CodeSSRFBlocked)
	if got := len(log.index); got != 1 {
		t.Fatalf("hosts after three minutes of silence = %d, want 1", got)
	}
}

// TestCloseTabRevokesWhenTabIsDone checks that a closing tab whose context is already done revokes its credential and
// returns without the CDP cleanup, which cannot complete on a finished tab.
func TestCloseTabRevokesWhenTabIsDone(t *testing.T) {
	t.Parallel()

	var answers []fetch.ContinueWithAuthParams
	st := newTabState(t, "http://site.example/", nil, &answers)
	revoked := 0
	st.revoke = func() { revoked++ }
	tabCtx, cancel := context.WithCancel(context.Background())
	cancel()

	st.closeTab(tabCtx)
	if revoked != 1 {
		t.Fatalf("revoke calls = %d, want 1", revoked)
	}
	if !st.closing {
		t.Fatal("closing = false after closeTab")
	}
}

func TestIsErrorPage(t *testing.T) {
	t.Parallel()

	tests := []struct {
		url  string
		want bool
	}{
		{url: "chrome-error://chromewebdata/", want: true},
		{url: "https://site.example/", want: false},
		{url: "http://site.example/chrome-error", want: false},
		{url: "%zz", want: false},
	}
	for _, tt := range tests {
		if got := isErrorPage(tt.url); got != tt.want {
			t.Fatalf("isErrorPage(%q) = %t, want %t", tt.url, got, tt.want)
		}
	}
}

func TestIsFaviconRequest(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		url  string
		typ  network.ResourceType
		want bool
	}{
		{name: "favicon of type Other", url: "https://site.example/favicon.ico", typ: network.ResourceTypeOther, want: true},
		{name: "favicon typed as an image is media, not favicon", url: "https://site.example/favicon.ico", typ: network.ResourceTypeImage, want: false},
		{name: "other path of type Other", url: "https://site.example/api", typ: network.ResourceTypeOther, want: false},
		{name: "favicon.png is not the favicon", url: "https://site.example/favicon.png", typ: network.ResourceTypeOther, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := isFaviconRequest(tt.url, tt.typ); got != tt.want {
				t.Fatalf("isFaviconRequest(%q, %s) = %t, want %t", tt.url, tt.typ, got, tt.want)
			}
		})
	}
}

// TestTabStateRecordsOnlyMainFrameDocumentHosts checks that only a document request of the main frame is attributed.
// A refused sub-frame or sub-resource must not be counted, so that the render succeeds.
func TestTabStateRecordsOnlyMainFrameDocumentHosts(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		frame cdp.FrameID
		typ   network.ResourceType
		url   string
		want  []string
	}{
		{name: "main frame document is recorded", frame: "main", typ: network.ResourceTypeDocument, url: "http://redirect.example/hop", want: []string{"site.example", "redirect.example"}},
		{name: "sub-frame document is not recorded", frame: "child", typ: network.ResourceTypeDocument, url: "https://127.0.0.1/", want: []string{"site.example"}},
		{name: "sub-resource of the main frame is not recorded", frame: "main", typ: network.ResourceTypeImage, url: "http://127.0.0.1/a.png", want: []string{"site.example"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var answers []fetch.ContinueWithAuthParams
			st := newTabState(t, "http://site.example/", nil, &answers)
			st.setMainFrame("main")
			st.handle(context.Background())(&network.EventRequestWillBeSent{
				RequestID: "req-1",
				FrameID:   tt.frame,
				Type:      tt.typ,
				Request:   &network.Request{URL: tt.url},
			})
			if got := st.documentHosts(); !slices.Equal(got, tt.want) {
				t.Fatalf("documentHosts() = %q, want %q", got, tt.want)
			}
		})
	}
}

// pausedRequest returns a paused request of type typ for url, with the given request headers.
func pausedRequest(url string, typ network.ResourceType, headers network.Headers) *fetch.EventRequestPaused {
	return &fetch.EventRequestPaused{
		RequestID:    "req-1",
		Request:      &network.Request{URL: url, Headers: headers},
		ResourceType: typ,
	}
}

func TestTabStateRefusesAdHostsAndMediaUnderBlockMedia(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		blockMedia bool
		screenshot bool
		req        *fetch.EventRequestPaused
		want       pausedAction
	}{
		{name: "ad host is refused", req: pausedRequest("https://ads.doubleclick.net/x", network.ResourceTypeScript, nil), want: pausedFail},
		{name: "ad host stylesheet is refused even under BlockMedia", blockMedia: true, req: pausedRequest("https://ads.doubleclick.net/a.css", network.ResourceTypeStylesheet, nil), want: pausedFail},
		{name: "image is refused under BlockMedia", blockMedia: true, req: pausedRequest("https://site.example/a.png", network.ResourceTypeImage, nil), want: pausedFail},
		{name: "image is kept without BlockMedia", req: pausedRequest("https://site.example/a.png", network.ResourceTypeImage, nil), want: pausedContinue},
		{name: "image is kept for a screenshot", blockMedia: true, screenshot: true, req: pausedRequest("https://site.example/a.png", network.ResourceTypeImage, nil), want: pausedContinue},
		{name: "stylesheet receives empty CSS under BlockMedia", blockMedia: true, req: pausedRequest("https://site.example/app.css", network.ResourceTypeStylesheet, nil), want: pausedEmptyCSS},
		{name: "stylesheet is kept without BlockMedia", req: pausedRequest("https://site.example/app.css", network.ResourceTypeStylesheet, nil), want: pausedContinue},
		{name: "stylesheet is kept for a screenshot", blockMedia: true, screenshot: true, req: pausedRequest("https://site.example/app.css", network.ResourceTypeStylesheet, nil), want: pausedContinue},
		{name: "favicon is refused under BlockMedia", blockMedia: true, req: pausedRequest("https://site.example/favicon.ico", network.ResourceTypeOther, nil), want: pausedFail},
		{name: "favicon is kept without BlockMedia", req: pausedRequest("https://site.example/favicon.ico", network.ResourceTypeOther, nil), want: pausedContinue},
		{name: "script is kept under BlockMedia", blockMedia: true, req: pausedRequest("https://site.example/app.js", network.ResourceTypeScript, nil), want: pausedContinue},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var answers []fetch.ContinueWithAuthParams
			st := newTabState(t, "http://site.example/", nil, &answers)
			st.blockMedia = tt.blockMedia
			st.screenshot = tt.screenshot
			if got := st.actionFor(tt.req); got != tt.want {
				t.Fatalf("actionFor() = %d, want %d", got, tt.want)
			}
		})
	}
}

// TestTabStateRequestHeadersStayOnSite checks that caller headers join only the requests on the site of the requested
// URL, and that a request elsewhere keeps its own headers alone.
func TestTabStateRequestHeadersStayOnSite(t *testing.T) {
	t.Parallel()

	own := network.Headers{"Accept": "*/*"}
	caller := map[string]string{"Authorization": "Basic dXNlcjpwYXNz"}
	tests := []struct {
		name    string
		origin  string
		headers map[string]string
		req     *fetch.EventRequestPaused
		want    bool
	}{
		{name: "same host gets the caller headers", origin: "http://site.example/", headers: caller, req: pausedRequest("http://site.example/", network.ResourceTypeDocument, own), want: true},
		{name: "same registrable domain gets the caller headers", origin: "http://site.example/", headers: caller, req: pausedRequest("http://cdn.site.example/a.css", network.ResourceTypeStylesheet, own), want: true},
		{name: "other site gets none", origin: "http://site.example/", headers: caller, req: pausedRequest("http://other.example/t.png", network.ResourceTypeImage, own)},
		{name: "IP literal neighbour gets none", origin: "http://127.0.0.1/", headers: caller, req: pausedRequest("http://127.0.0.2/", network.ResourceTypeDocument, own)},
		{name: "no caller headers means no override", origin: "http://site.example/", req: pausedRequest("http://site.example/", network.ResourceTypeDocument, own)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var answers []fetch.ContinueWithAuthParams
			st := newTabState(t, tt.origin, tt.headers, &answers)
			got := st.requestHeaders(tt.req)
			if (got != nil) != tt.want {
				t.Fatalf("requestHeaders() = %+v, want an override %t", got, tt.want)
			}
			if tt.want && !hasHeader(got, "Authorization", "Basic dXNlcjpwYXNz") {
				t.Fatalf("requestHeaders() = %+v, want the caller Authorization header", got)
			}
		})
	}
}

// pausedHop returns a paused request of a navigation chain: its network id names the chain, as Chromium reports it.
func pausedHop(url string, networkID network.RequestID) *fetch.EventRequestPaused {
	e := pausedRequest(url, network.ResourceTypeDocument, network.Headers{"Accept": "*/*"})
	e.NetworkID = networkID
	return e
}

// TestTabStateCallerHeadersStopAtChainLeavingSite checks the redirect chains of one render. A chain that sends a request
// off the site of the requested URL never gets caller headers again, even when a later hop returns to the site. A new
// chain, a sibling host of the same registrable domain and a request without a network id are judged on their own.
func TestTabStateCallerHeadersStopAtChainLeavingSite(t *testing.T) {
	t.Parallel()

	caller := map[string]string{"Authorization": "Basic dXNlcjpwYXNz"}
	tests := []struct {
		name   string
		origin string
		steps  []struct {
			req  *fetch.EventRequestPaused
			want bool
		}
	}{
		{
			name:   "leaving the site and returning stays stripped",
			origin: "http://site.example/",
			steps: []struct {
				req  *fetch.EventRequestPaused
				want bool
			}{
				{req: pausedHop("http://site.example/go", "chain-a"), want: true},
				{req: pausedHop("http://other.example/bounce", "chain-a"), want: false},
				{req: pausedHop("http://site.example/back?x=1", "chain-a"), want: false},
			},
		},
		{
			name:   "a new navigation is judged alone",
			origin: "http://site.example/",
			steps: []struct {
				req  *fetch.EventRequestPaused
				want bool
			}{
				{req: pausedHop("http://other.example/bounce", "chain-b"), want: false},
				{req: pausedHop("http://site.example/", "chain-c"), want: true},
			},
		},
		{
			name:   "a sibling host of the registrable domain keeps the headers",
			origin: "http://site.example/",
			steps: []struct {
				req  *fetch.EventRequestPaused
				want bool
			}{
				{req: pausedHop("http://site.example/go", "chain-d"), want: true},
				{req: pausedHop("http://www.site.example/bounce", "chain-d"), want: true},
				{req: pausedHop("http://site.example/back", "chain-d"), want: true},
			},
		},
		{
			name:   "a downgrade to http leaves the site for the chain",
			origin: "https://site.example/",
			steps: []struct {
				req  *fetch.EventRequestPaused
				want bool
			}{
				{req: pausedHop("https://site.example/go", "chain-e"), want: true},
				{req: pausedHop("http://site.example/plain", "chain-e"), want: false},
				{req: pausedHop("https://site.example/back", "chain-e"), want: false},
			},
		},
		{
			name:   "a request without a network id is judged alone",
			origin: "http://site.example/",
			steps: []struct {
				req  *fetch.EventRequestPaused
				want bool
			}{
				{req: pausedHop("http://other.example/", ""), want: false},
				{req: pausedHop("http://site.example/", ""), want: true},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var answers []fetch.ContinueWithAuthParams
			st := newTabState(t, tt.origin, caller, &answers)
			for _, step := range tt.steps {
				got := st.requestHeaders(step.req) != nil
				if got != step.want {
					t.Fatalf("requestHeaders(%s, network %q) override = %t, want %t", step.req.Request.URL, step.req.NetworkID, got, step.want)
				}
			}
		})
	}
}

// hasHeader reports whether entries holds name with value.
func hasHeader(entries []*fetch.HeaderEntry, name, value string) bool {
	for _, e := range entries {
		if e.Name == name && e.Value == value {
			return true
		}
	}
	return false
}

// TestCaptureHTMLScriptReturnsDocumentObject checks that the capture script atomically returns {url, title, hasBody,
// loading, s}, guards against a missing body or null documentElement before calling inert.importNode, supports
// non-HTML XML/SVG documents, and takes no cap: the cap applies to the bytes that the read takes.
func TestCaptureHTMLScriptReturnsDocumentObject(t *testing.T) {
	t.Parallel()

	script := captureHTMLScript()
	for _, want := range []string{
		`const hasBody = !!document.body || (document.contentType !== "text/html" && document.readyState !== "loading" && !!document.documentElement);`,
		`if (!hasBody || !document.documentElement)`,
		`return { url, title, hasBody: false, loading, s: "" };`,
		`return { url, title, hasBody: true, loading, s: doctype + root.outerHTML };`,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("capture script lacks %q", want)
		}
	}
	guardIdx := strings.Index(script, "if (!hasBody || !document.documentElement)")
	importIdx := strings.Index(script, "inert.importNode(document.documentElement, true)")
	if guardIdx < 0 || importIdx < 0 || guardIdx >= importIdx {
		t.Fatalf("null documentElement guard (idx %d) must run before inert.importNode (idx %d)", guardIdx, importIdx)
	}
	if !strings.HasSuffix(script, "})()") {
		t.Fatalf("capture script is not an immediately invoked function: suffix %q", script[max(0, len(script)-12):])
	}
	if !strings.Contains(bodyTextLengthScript, `document.contentType !== "text/html"`) || !strings.Contains(bodyTextLengthScript, `document.documentElement.textContent`) {
		t.Fatalf("bodyTextLengthScript does not support non-HTML XML/SVG documents: %q", bodyTextLengthScript)
	}
}

// TestCaptureHTMLScriptSerializesInertCopy guards the capture script against cloning live nodes. A clone of a live
// element starts loading its subresources again, so the script copies into a document without a browsing context.
func TestCaptureHTMLScriptSerializesInertCopy(t *testing.T) {
	t.Parallel()

	script := captureHTMLScript()
	if strings.Contains(script, "cloneNode") {
		t.Fatal("capture script clones live nodes, which reloads their subresources")
	}
	if !strings.Contains(script, "createHTMLDocument") {
		t.Fatal("capture script does not serialize from an inert document")
	}
}

// memDocument is an in-memory documentSource. Its slice follows the rule of the page script: a slice that would end with a
// high surrogate is one code unit shorter.
type memDocument struct {
	units []uint16
	// lengthErr fails length when set.
	lengthErr error
	// sliceFailAt is the start from which slice fails. A negative value never fails.
	sliceFailAt int
	// emptySlice makes slice return no text.
	emptySlice bool
	// released counts the calls of release.
	released int
}

// newMemDocument returns an in-memory document of text whose slices never fail.
func newMemDocument(text string) *memDocument {
	return &memDocument{units: utf16.Encode([]rune(text)), sliceFailAt: -1}
}

// length implements documentSource.
func (d *memDocument) length(context.Context) (int, error) {
	if d.lengthErr != nil {
		return 0, d.lengthErr
	}
	return len(d.units), nil
}

// slice implements documentSource.
func (d *memDocument) slice(_ context.Context, start, count int) (string, error) {
	if d.sliceFailAt >= 0 && start >= d.sliceFailAt {
		return "", errors.New("slice failed")
	}
	if d.emptySlice {
		return "", nil
	}
	end := min(start+count, len(d.units))
	if end < len(d.units) && d.units[end-1] >= 0xd800 && d.units[end-1] <= 0xdbff {
		end--
	}
	return string(utf16.Decode(d.units[start:end])), nil
}

// release implements documentSource.
func (d *memDocument) release(context.Context) {
	d.released++
}

// TestReadDocument checks the read loop of the capture against an in-memory document. The budget counts UTF-8 bytes, the
// text ends at a rune boundary, no surrogate pair is split between two slices, and the document is released once.
func TestReadDocument(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		text       string
		budget     int64
		chunkUnits int
		want       string
		wantCut    bool
	}{
		{name: "whole document under budget", text: "中文字符", budget: 100, chunkUnits: 2, want: "中文字符"},
		{name: "exact budget is not truncated", text: "中文字符", budget: 12, chunkUnits: 2, want: "中文字符"},
		{name: "budget one byte short drops the last rune", text: "中文字符", budget: 11, chunkUnits: 2, want: "中文字", wantCut: true},
		{name: "cut at a rune boundary between chunks", text: "中文字符", budget: 7, chunkUnits: 2, want: "中文", wantCut: true},
		{name: "one-byte budget on CJK keeps nothing", text: "中文字符", budget: 1, chunkUnits: 2, want: "", wantCut: true},
		{name: "one-byte budget on ASCII keeps one byte", text: "abc", budget: 1, chunkUnits: 2, want: "a", wantCut: true},
		{name: "empty document", text: "", budget: 10, chunkUnits: 2, want: ""},
		{name: "emoji pairs at chunk boundaries stay whole", text: "a😀b😀c", budget: 100, chunkUnits: 2, want: "a😀b😀c"},
		{name: "emoji pair across a chunk of three units moves back", text: "ab😀", budget: 100, chunkUnits: 3, want: "ab😀"},
		{name: "budget cut inside an emoji keeps the rune before it", text: "a😀b", budget: 4, chunkUnits: 2, want: "a", wantCut: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			src := newMemDocument(tt.text)
			got, cut, err := readDocument(context.Background(), src, tt.budget, tt.chunkUnits)
			if err != nil {
				t.Fatalf("readDocument() error = %v", err)
			}
			if got != tt.want || cut != tt.wantCut {
				t.Fatalf("readDocument() = %q, %t; want %q, %t", got, cut, tt.want, tt.wantCut)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("readDocument() = %q, which is not valid UTF-8", got)
			}
			if src.released != 1 {
				t.Fatalf("released %d times, want 1", src.released)
			}
		})
	}
}

// TestReadDocumentReleasesOnError checks that the document is released when the read fails in the middle, when its
// length cannot be read, and when a slice holds no code units, and that the failure is returned.
func TestReadDocumentReleasesOnError(t *testing.T) {
	t.Parallel()

	midRead := newMemDocument("中文字符中文字符")
	midRead.sliceFailAt = 4
	noLength := newMemDocument("中文")
	noLength.lengthErr = errors.New("no length")
	noProgress := newMemDocument("中文")
	noProgress.emptySlice = true

	tests := []struct {
		name string
		src  *memDocument
	}{
		{name: "read fails in the middle", src: midRead},
		{name: "length cannot be read", src: noLength},
		{name: "slice holds no code units", src: noProgress},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if _, _, err := readDocument(context.Background(), tt.src, 1<<20, 4); err == nil {
				t.Fatal("readDocument() error = nil, want a failure")
			}
			if tt.src.released != 1 {
				t.Fatalf("released %d times, want 1", tt.src.released)
			}
		})
	}
}

// TestUTF16LenAndRuneCut checks the unit count and the rune cut that the read loop relies on.
func TestUTF16LenAndRuneCut(t *testing.T) {
	t.Parallel()

	lengths := []struct {
		s    string
		want int
	}{
		{s: "", want: 0},
		{s: "abc", want: 3},
		{s: "中文", want: 2},
		{s: "a😀中", want: 4},
	}
	for _, tt := range lengths {
		if got := utf16Len(tt.s); got != tt.want {
			t.Fatalf("utf16Len(%q) = %d, want %d", tt.s, got, tt.want)
		}
	}

	cuts := []struct {
		s     string
		limit int
		want  int
	}{
		{s: "中文", limit: 4, want: 3},
		{s: "中文", limit: 3, want: 3},
		{s: "中文", limit: 6, want: 6},
		{s: "abc", limit: 2, want: 2},
		{s: "abc", limit: 10, want: 3},
		{s: "中", limit: 1, want: 0},
		{s: "中", limit: 0, want: 0},
	}
	for _, tt := range cuts {
		if got := cutAtRuneBoundary(tt.s, tt.limit); got != tt.want {
			t.Fatalf("cutAtRuneBoundary(%q, %d) = %d, want %d", tt.s, tt.limit, got, tt.want)
		}
	}
}

// TestTabStateCommittedDocumentIsLastMainFrameCommit checks that the status and the content type come from the document
// that the main frame committed last. A response that was not committed, and a commit of a sub-frame, do not count.
func TestTabStateCommittedDocumentIsLastMainFrameCommit(t *testing.T) {
	t.Parallel()

	var answers []fetch.ContinueWithAuthParams
	st := newTabState(t, "http://site.example/", nil, &answers)
	st.setMainFrame("main")
	deliver := st.handle(context.Background())
	response := func(loader cdp.LoaderID, status int64, contentType string) *network.EventResponseReceived {
		return &network.EventResponseReceived{
			Type:     network.ResourceTypeDocument,
			LoaderID: loader,
			Response: &network.Response{URL: "http://site.example/", Status: status, Headers: network.Headers{"Content-Type": contentType}},
		}
	}

	deliver(response("loader-a", 200, "text/html; charset=utf-8"))
	deliver(&page.EventFrameNavigated{Frame: &cdp.Frame{ID: "main", LoaderID: "loader-a"}})
	if doc, ok := st.committedDocument(); !ok || doc.status != 200 {
		t.Fatalf("committedDocument() after the first commit = %+v, %t; want status 200", doc, ok)
	}

	deliver(response("loader-b", 404, "text/html; charset=us-ascii"))
	if doc, _ := st.committedDocument(); doc.status != 200 {
		t.Fatalf("committedDocument() before the second commit = status %d, want 200", doc.status)
	}
	deliver(&page.EventFrameNavigated{Frame: &cdp.Frame{ID: "main", LoaderID: "loader-b"}})
	deliver(response("loader-c", 500, "text/html"))
	deliver(&page.EventFrameNavigated{Frame: &cdp.Frame{ID: "child", ParentID: "main", LoaderID: "loader-c"}})

	doc, ok := st.committedDocument()
	if !ok || doc.status != 404 || doc.contentType != "text/html; charset=us-ascii" {
		t.Fatalf("committedDocument() = %+v, %t; want status 404 and the content type of loader-b", doc, ok)
	}
}

// TestBlockLogSinceReportsFailedConnection checks that a FETCH_FAILED record of a document host is reported like a
// refusal, and that its error says the connection failed.
func TestBlockLogSinceReportsFailedConnection(t *testing.T) {
	t.Parallel()

	var log blockLog
	start := time.Now()
	log.record("Down.Example", rcerr.CodeFetchFailed)

	host, code, ok := log.since([]string{"down.example"}, start)
	if !ok || host != "down.example" || code != rcerr.CodeFetchFailed {
		t.Fatalf("since(down.example) = %q, %s, %t; want down.example FETCH_FAILED", host, code, ok)
	}
	err := blockedError(host, code)
	if got, _ := rcerr.CodeOf(err); got != rcerr.CodeFetchFailed {
		t.Fatalf("blockedError() code = %s, want FETCH_FAILED", got)
	}
	if want := "navigation to down.example failed: could not connect"; !strings.Contains(err.Error(), want) {
		t.Fatalf("blockedError() = %q, want it to contain %q", err.Error(), want)
	}
}

// TestPoolRenderRejectsInvalidHeaderBeforeLaunch checks that a refused header fails before any browser starts.
func TestPoolRenderRejectsInvalidHeaderBeforeLaunch(t *testing.T) {
	t.Parallel()

	var l fakeLauncher
	p := newFakePool(t, &l, time.Hour)
	_, err := p.Render(context.Background(), RenderRequest{URL: "http://site.example/", Headers: map[string]string{"Host": "evil.example"}})
	if code, _ := rcerr.CodeOf(err); code != rcerr.CodeInvalidRequest {
		t.Fatalf("Render() error = %v, want INVALID_REQUEST", err)
	}
	if n := l.launches.Load(); n != 0 {
		t.Fatalf("launches = %d, want none for a refused header", n)
	}
}

// TestPoolRenderRejectsMalformedCookieBeforeLaunch checks that a malformed Cookie pair fails before any browser starts,
// and that the error names the header without its value.
func TestPoolRenderRejectsMalformedCookieBeforeLaunch(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		cookie string
	}{
		{name: "pair without equals", cookie: "secret-value-xyz"},
		{name: "empty name", cookie: "a=b; =secret-value-xyz"},
		{name: "control character", cookie: "a=b\x01secret-value-xyz"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var l fakeLauncher
			p := newFakePool(t, &l, time.Hour)
			_, err := p.Render(context.Background(), RenderRequest{URL: "http://site.example/", Headers: map[string]string{"Cookie": tt.cookie}})
			if code, _ := rcerr.CodeOf(err); code != rcerr.CodeInvalidRequest {
				t.Fatalf("Render() error = %v, want INVALID_REQUEST", err)
			}
			if strings.Contains(err.Error(), "secret-value-xyz") {
				t.Fatalf("error %q contains the cookie value", err)
			}
			if n := l.launches.Load(); n != 0 {
				t.Fatalf("launches = %d, want none for a malformed cookie", n)
			}
		})
	}
}

// TestPoolRenderRejectsCookieOnExactHostBeforeLaunch checks that a caller Cookie for a host without a registrable domain
// fails before any browser starts.
func TestPoolRenderRejectsCookieOnExactHostBeforeLaunch(t *testing.T) {
	t.Parallel()

	var l fakeLauncher
	p := newFakePool(t, &l, time.Hour)
	_, err := p.Render(context.Background(), RenderRequest{URL: "http://127.0.0.1:8080/", Headers: map[string]string{"Cookie": "sid=secret-value-xyz"}})
	if code, _ := rcerr.CodeOf(err); code != rcerr.CodeInvalidRequest {
		t.Fatalf("Render() error = %v, want INVALID_REQUEST", err)
	}
	if strings.Contains(err.Error(), "secret-value-xyz") {
		t.Fatalf("error %q contains the cookie value", err)
	}
	if n := l.launches.Load(); n != 0 {
		t.Fatalf("launches = %d, want none for a cookie on an exact host", n)
	}
}

func TestNewPoolDefaultsMaxBodyBytes(t *testing.T) {
	t.Parallel()

	p, err := NewPool(PoolConfig{Dialer: unusedDialer{}, ProfileRoot: t.TempDir(), Env: testPoolEnv()})
	if err != nil {
		t.Fatalf("NewPool() error = %v", err)
	}
	if p.cfg.MaxBodyBytes != 15<<20 {
		t.Fatalf("MaxBodyBytes = %d, want 15 MiB", p.cfg.MaxBodyBytes)
	}
}

// taintedOf reports the render-level taint of st.
func taintedOf(st *tabState) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.tainted
}

// TestTabStateTaintsOnlyOnMainFrameOffSiteRequests checks which requests set the render-level taint. A main-frame document
// request off the site of origin sets it. A sub-frame document and a sub-resource of the main frame never do, and a
// main-frame document on the site does not.
func TestTabStateTaintsOnlyOnMainFrameOffSiteRequests(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		frame cdp.FrameID
		typ   network.ResourceType
		url   string
		want  bool
	}{
		{name: "main frame document off the site taints", frame: "main", typ: network.ResourceTypeDocument, url: "http://other.example/bounce", want: true},
		{name: "main frame document on the site keeps the render clean", frame: "main", typ: network.ResourceTypeDocument, url: "http://www.site.example/back", want: false},
		{name: "sub-frame document off the site does not taint", frame: "child", typ: network.ResourceTypeDocument, url: "http://other.example/frame", want: false},
		{name: "sub-resource off the site does not taint", frame: "main", typ: network.ResourceTypeImage, url: "http://other.example/t.png", want: false},
		{name: "script off the site does not taint", frame: "main", typ: network.ResourceTypeScript, url: "http://other.example/app.js", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var answers []fetch.ContinueWithAuthParams
			st := newTabState(t, "http://site.example/", map[string]string{"Authorization": "Basic dXNlcjpwYXNz"}, &answers)
			st.setMainFrame("main")
			st.handle(context.Background())(&network.EventRequestWillBeSent{
				RequestID: "req-1",
				FrameID:   tt.frame,
				Type:      tt.typ,
				Request:   &network.Request{URL: tt.url},
			})
			if got := taintedOf(st); got != tt.want {
				t.Fatalf("tainted = %t after %s, want %t", got, tt.url, tt.want)
			}
		})
	}
}

// TestTabStateTaintIsNeverCleared checks that once a main-frame request has left the site, no later request of the tab
// gets caller headers: not a request on the site, not a sub-resource on the site, and not a document that returns to the
// site.
func TestTabStateTaintIsNeverCleared(t *testing.T) {
	t.Parallel()

	var answers []fetch.ContinueWithAuthParams
	caller := map[string]string{"Authorization": "Basic dXNlcjpwYXNz"}
	st := newTabState(t, "http://site.example/", caller, &answers)
	st.setMainFrame("main")
	deliver := st.handle(context.Background())

	deliver(&network.EventRequestWillBeSent{RequestID: "bounce", FrameID: "main", Type: network.ResourceTypeDocument, Request: &network.Request{URL: "http://other.example/bounce"}})
	deliver(&network.EventRequestWillBeSent{RequestID: "back", FrameID: "main", Type: network.ResourceTypeDocument, Request: &network.Request{URL: "http://site.example/back"}})
	deliver(&network.EventRequestWillBeSent{RequestID: "img", FrameID: "main", Type: network.ResourceTypeImage, Request: &network.Request{URL: "http://site.example/a.png"}})
	deliver(&page.EventFrameNavigated{Frame: &cdp.Frame{ID: "main", URL: "http://site.example/back"}})

	if !taintedOf(st) {
		t.Fatal("tainted = false after a main-frame document left the site, want true")
	}
	for _, url := range []string{"http://site.example/api", "http://site.example/a.png", "http://other.example/x"} {
		if st.requestHeaders(pausedRequest(url, network.ResourceTypeFetch, network.Headers{"Accept": "*/*"})) != nil {
			t.Fatalf("requestHeaders(%s) carries caller headers after the render was tainted", url)
		}
	}
}

// TestTabStateCommitTaintsOffSiteDocument checks that a main-frame commit off the site taints the render, and that the
// initial about:blank document of the tab does not.
func TestTabStateCommitTaintsOffSiteDocument(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		origin string
		url    string
		want   bool
	}{
		{name: "initial about:blank document does not taint", origin: "http://site.example/", url: aboutBlankURL, want: false},
		{name: "commit on the site does not taint", origin: "http://site.example/", url: "http://site.example/", want: false},
		{name: "commit off the site taints", origin: "http://site.example/", url: "http://other.example/", want: true},
		{name: "commit downgraded to http taints an https origin", origin: "https://site.example/", url: "http://site.example/", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var answers []fetch.ContinueWithAuthParams
			st := newTabState(t, tt.origin, map[string]string{"Authorization": "Basic dXNlcjpwYXNz"}, &answers)
			st.setMainFrame("main")
			st.handle(context.Background())(&page.EventFrameNavigated{Frame: &cdp.Frame{ID: "main", LoaderID: "loader-a", URL: tt.url}})
			if got := taintedOf(st); got != tt.want {
				t.Fatalf("tainted = %t after commit of %s, want %t", got, tt.url, tt.want)
			}
		})
	}
}

// recordingDocument is a memDocument that records the unit count that each slice request asks for.
type recordingDocument struct {
	*memDocument
	requested []int
}

// slice implements documentSource and records count before it delegates to memDocument.
func (d *recordingDocument) slice(ctx context.Context, start, count int) (string, error) {
	d.requested = append(d.requested, count)
	return d.memDocument.slice(ctx, start, count)
}

// TestReadDocumentChunksAtDefaultCap reads an 18 MiB CJK document, above the default 15 MiB cap, with the production chunk
// size. Every slice request asks for at most 256 KiB of UTF-16 units and the largest asks for exactly that, at least 20
// reads happen, and the text is cut at the cap on a rune boundary. The leading ASCII byte moves the cap inside a rune, so
// the cut must step back over it. A chunk that grows fails the request-size check.
func TestReadDocumentChunksAtDefaultCap(t *testing.T) {
	t.Parallel()

	const chunkCap = 256 << 10
	const cjkRunes = 6 << 20
	text := "a" + strings.Repeat("中", cjkRunes)
	src := &recordingDocument{memDocument: newMemDocument(text)}

	got, cut, err := readDocument(context.Background(), src, defaultMaxBodyBytes, captureChunkUnits)
	if err != nil {
		t.Fatalf("readDocument() error = %v", err)
	}
	if !cut {
		t.Fatal("truncated = false, want true for 18 MiB under a 15 MiB cap")
	}
	if len(src.requested) < 20 {
		t.Fatalf("slice requests = %d, want at least 20 reads of the document", len(src.requested))
	}
	largest := 0
	for i, n := range src.requested {
		if n > chunkCap {
			t.Fatalf("slice request %d asks for %d UTF-16 units, want at most %d", i, n, chunkCap)
		}
		largest = max(largest, n)
	}
	if largest != chunkCap {
		t.Fatalf("largest slice request = %d units, want the production chunk of %d", largest, chunkCap)
	}
	if len(got) > defaultMaxBodyBytes {
		t.Fatalf("len(text) = %d bytes, want at most the %d-byte cap", len(got), defaultMaxBodyBytes)
	}
	if !utf8.ValidString(got) || !strings.HasPrefix(text, got) {
		t.Fatal("text is not a valid UTF-8 prefix of the document")
	}
	// 1 ASCII byte plus n runes of 3 bytes: the largest such length within the cap is 1 + 3*5242879.
	if want := 1 + 3*5242879; len(got) != want {
		t.Fatalf("len(text) = %d bytes, want %d: the cut must step back to the rune boundary", len(got), want)
	}
}

// TestTabStatePendingTracksScriptRequests checks that in-flight script requests are counted by pendingCount alongside
// XHR and fetch, and cleared when loading finishes or fails, so settle waits for dynamic module chunks.
func TestTabStatePendingTracksScriptRequests(t *testing.T) {
	t.Parallel()

	var answers []fetch.ContinueWithAuthParams
	st := newTabState(t, "http://site.example/", nil, &answers)
	deliver := st.handle(context.Background())

	deliver(&network.EventRequestWillBeSent{RequestID: "s1", Type: network.ResourceTypeScript, Request: &network.Request{URL: "http://site.example/chunk.js"}})
	deliver(&network.EventRequestWillBeSent{RequestID: "s2", Type: network.ResourceTypeScript, Request: &network.Request{URL: "http://site.example/missing.js"}})
	if got := st.pendingCount(); got != 2 {
		t.Fatalf("pendingCount() after two scripts started = %d, want 2", got)
	}

	deliver(&network.EventLoadingFinished{RequestID: "s1"})
	if got := st.pendingCount(); got != 1 {
		t.Fatalf("pendingCount() after one script finished = %d, want 1", got)
	}

	deliver(&network.EventLoadingFailed{RequestID: "s2", Type: network.ResourceTypeScript, ErrorText: "net::ERR_ABORTED"})
	if got := st.pendingCount(); got != 0 {
		t.Fatalf("pendingCount() after both scripts settled = %d, want 0", got)
	}
}

// TestBlockFailsRender checks that SSRF and egress refusals always fail closed, while a FETCH_FAILED proxy record fails
// the render only when the main frame did not commit a normal document.
func TestBlockFailsRender(t *testing.T) {
	t.Parallel()

	okDoc := docResponse{url: "http://site.example/", status: 200, contentType: "text/html"}
	proxyErrDoc := docResponse{url: "http://site.example/", status: 502, contentType: "text/plain; charset=utf-8"}
	notFoundDoc := docResponse{url: "http://site.example/", status: 404, contentType: "text/html"}

	tests := []struct {
		name     string
		code     rcerr.Code
		finalURL string
		doc      docResponse
		hasDoc   bool
		want     bool
	}{
		{name: "SSRF refusal always fails closed", code: rcerr.CodeSSRFBlocked, finalURL: "http://site.example/", doc: okDoc, hasDoc: true, want: true},
		{name: "egress refusal always fails closed", code: rcerr.CodeEgressUnavailable, finalURL: "http://site.example/", doc: okDoc, hasDoc: true, want: true},
		{name: "fetch failed on chrome error page fails", code: rcerr.CodeFetchFailed, finalURL: "chrome-error://chromewebdata/", doc: okDoc, hasDoc: true, want: true},
		{name: "fetch failed without committed document fails", code: rcerr.CodeFetchFailed, finalURL: "http://site.example/", hasDoc: false, want: true},
		{name: "fetch failed on proxy 502 reply fails", code: rcerr.CodeFetchFailed, finalURL: "http://site.example/", doc: proxyErrDoc, hasDoc: true, want: true},
		{name: "fetch failed after committed 200 does not fail", code: rcerr.CodeFetchFailed, finalURL: "http://site.example/", doc: okDoc, hasDoc: true, want: false},
		{name: "fetch failed after committed 404 does not fail", code: rcerr.CodeFetchFailed, finalURL: "http://site.example/", doc: notFoundDoc, hasDoc: true, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := blockFailsRender(tt.code, tt.finalURL, tt.doc, tt.hasDoc); got != tt.want {
				t.Fatalf("blockFailsRender(%s, %q, status=%d, hasDoc=%t) = %t, want %t", tt.code, tt.finalURL, tt.doc.status, tt.hasDoc, got, tt.want)
			}
		})
	}
}

// TestTabStatePendingMainDoc checks that only main-frame document requests set hasPendingMainDoc, that sub-frame
// documents and XHR/fetch/script requests do not, and that both EventLoadingFinished and EventLoadingFailed clear it.
func TestTabStatePendingMainDoc(t *testing.T) {
	t.Parallel()

	var answers []fetch.ContinueWithAuthParams
	st := newTabState(t, "http://site.example/", nil, &answers)
	st.setMainFrame("main")
	deliver := st.handle(context.Background())

	if st.hasPendingMainDoc() {
		t.Fatal("hasPendingMainDoc() = true before any request")
	}

	// Sub-frame document and non-document requests must not mark a main-frame navigation in flight.
	deliver(&network.EventRequestWillBeSent{RequestID: "sub-doc", FrameID: "child", Type: network.ResourceTypeDocument, Request: &network.Request{URL: "http://site.example/frame"}})
	deliver(&network.EventRequestWillBeSent{RequestID: "xhr-1", FrameID: "main", Type: network.ResourceTypeXHR, Request: &network.Request{URL: "http://site.example/api"}})
	deliver(&network.EventRequestWillBeSent{RequestID: "script-1", FrameID: "main", Type: network.ResourceTypeScript, Request: &network.Request{URL: "http://site.example/app.js"}})
	if st.hasPendingMainDoc() {
		t.Fatal("hasPendingMainDoc() = true for sub-frame document and subresources, want false")
	}
	if got := st.pendingCount(); got != 2 {
		t.Fatalf("pendingCount() = %d, want 2 (xhr and script)", got)
	}

	// Main-frame document requests (including redirect hops reusing the same RequestID) set hasPendingMainDoc.
	deliver(&network.EventRequestWillBeSent{RequestID: "doc-1", FrameID: "main", Type: network.ResourceTypeDocument, Request: &network.Request{URL: "http://site.example/hop1"}})
	deliver(&network.EventRequestWillBeSent{RequestID: "doc-1", FrameID: "main", Type: network.ResourceTypeDocument, Request: &network.Request{URL: "http://site.example/hop2"}})
	deliver(&network.EventRequestWillBeSent{RequestID: "doc-2", FrameID: "main", Type: network.ResourceTypeDocument, Request: &network.Request{URL: "http://site.example/next"}})
	if !st.hasPendingMainDoc() {
		t.Fatal("hasPendingMainDoc() = false with two main-frame document requests in flight")
	}
	if got := st.pendingCount(); got != 4 {
		t.Fatalf("pendingCount() = %d, want 4", got)
	}

	// Clearing one leaves the other in flight.
	deliver(&network.EventLoadingFinished{RequestID: "doc-1"})
	if !st.hasPendingMainDoc() {
		t.Fatal("hasPendingMainDoc() = false while doc-2 is still in flight")
	}

	// Loading failure clears the remaining main-frame document request.
	deliver(&network.EventLoadingFailed{RequestID: "doc-2", Type: network.ResourceTypeDocument, ErrorText: "net::ERR_ABORTED"})
	if st.hasPendingMainDoc() {
		t.Fatal("hasPendingMainDoc() = true after all main-frame document requests ended")
	}
	if got := st.pendingCount(); got != 2 {
		t.Fatalf("pendingCount() = %d, want 2 remaining subresources", got)
	}
}

// TestSettlePageMidNavigationEvaluateError checks B1: when Evaluate fails mid-navigation while tabCtx is still active,
// settle treats the page as loading, resets stableSince, and never breaks out early on the error.
func TestSettlePageMidNavigationEvaluateError(t *testing.T) {
	t.Parallel()

	var answers []fetch.ContinueWithAuthParams
	st := newTabState(t, "http://site.example/", nil, &answers)
	st.setMainFrame("main")
	deliver := st.handle(context.Background())
	// Hold a pending XHR briefly so the first stable readings accumulate past cfg.stable, reproducing the race where
	// pending drops to 0 right as the navigation destroys the old execution context.
	deliver(&network.EventRequestWillBeSent{RequestID: "xhr-1", FrameID: "main", Type: network.ResourceTypeXHR, Request: &network.Request{URL: "http://site.example/solve"}})

	cfg := settleConfig{
		poll:       5 * time.Millisecond,
		stable:     20 * time.Millisecond,
		cap:        250 * time.Millisecond,
		extensions: 2,
	}

	var calls atomic.Int32
	var sawNewDoc atomic.Bool
	eval := func(context.Context) (int, error) {
		n := calls.Add(1)
		switch {
		case n <= 6:
			return 100, nil
		case n == 7:
			// XHR finished and navigation immediately destroys execution context.
			deliver(&network.EventLoadingFinished{RequestID: "xhr-1"})
			return 0, errors.New("Execution context was destroyed")
		case n <= 10:
			return 0, errors.New("Cannot find context with specified id")
		default:
			sawNewDoc.Store(true)
			return 100, nil // Same length as old doc; must still wait cfg.stable after recovery.
		}
	}

	err := settlePage(context.Background(), st, 0, cfg, eval)
	if err != nil {
		t.Fatalf("settlePage() error = %v", err)
	}
	if !sawNewDoc.Load() {
		t.Fatalf("settlePage() exited early on Evaluate error after %d calls without waiting for new document", calls.Load())
	}
	if got := calls.Load(); got < 14 {
		t.Fatalf("settlePage() settled after only %d calls; expected stability wait after recovery", got)
	}
}

// TestSettlePageReturnsContextErrorWhenTabDone checks that an Evaluate error after tabCtx cancellation returns
// tabCtx.Err() immediately instead of treating it as a transient mid-navigation error.
func TestSettlePageReturnsContextErrorWhenTabDone(t *testing.T) {
	t.Parallel()

	var answers []fetch.ContinueWithAuthParams
	st := newTabState(t, "http://site.example/", nil, &answers)

	tabCtx, cancel := context.WithCancel(context.Background())
	var calls atomic.Int32
	eval := func(context.Context) (int, error) {
		calls.Add(1)
		cancel()
		return 0, errors.New("context canceled")
	}

	err := settlePage(tabCtx, st, 0, settleConfig{poll: 5 * time.Millisecond, stable: 20 * time.Millisecond, cap: time.Second, extensions: 2}, eval)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("settlePage() error = %v, want context.Canceled", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("eval calls = %d, want 1", got)
	}
}

// TestSettlePageExtendsCapForPendingMainDoc checks #14: when capTimer fires with loading == false and commits unchanged
// while a main-frame document request is still in flight, settle extends the cap instead of breaking out early.
func TestSettlePageExtendsCapForPendingMainDoc(t *testing.T) {
	t.Parallel()

	var answers []fetch.ContinueWithAuthParams
	st := newTabState(t, "http://site.example/", nil, &answers)
	st.setMainFrame("main")
	deliver := st.handle(context.Background())
	deliver(&network.EventRequestWillBeSent{RequestID: "nav-1", FrameID: "main", Type: network.ResourceTypeDocument, Request: &network.Request{URL: "http://site.example/real"}})

	cfg := settleConfig{
		poll:       5 * time.Millisecond,
		stable:     15 * time.Millisecond,
		cap:        40 * time.Millisecond,
		extensions: 2,
	}

	// Finish the main-frame document request after the first cap (65ms > 40ms) but well within the first extension.
	var docLoaded atomic.Bool
	go func() {
		time.Sleep(65 * time.Millisecond)
		docLoaded.Store(true)
		deliver(&network.EventLoadingFinished{RequestID: "nav-1"})
	}()

	var sawLoaded atomic.Bool
	eval := func(context.Context) (int, error) {
		if docLoaded.Load() {
			sawLoaded.Store(true)
			return 500, nil
		}
		return 50, nil
	}

	if err := settlePage(context.Background(), st, 0, cfg, eval); err != nil {
		t.Fatalf("settlePage() error = %v", err)
	}
	if !sawLoaded.Load() {
		t.Fatal("settlePage() broke at the first cap instead of extending while a main-frame document request was in flight")
	}
}

// TestSettlePageDoesNotExtendCapForXHROnly checks that an endless background XHR (with no pending main-frame document
// request, no new commit, and loading == false) still stops at the first cap without consuming extensions.
func TestSettlePageDoesNotExtendCapForXHROnly(t *testing.T) {
	t.Parallel()

	var answers []fetch.ContinueWithAuthParams
	st := newTabState(t, "http://site.example/", nil, &answers)
	st.setMainFrame("main")
	deliver := st.handle(context.Background())
	deliver(&network.EventRequestWillBeSent{RequestID: "xhr-poll", FrameID: "main", Type: network.ResourceTypeXHR, Request: &network.Request{URL: "http://site.example/poll"}})

	cfg := settleConfig{
		poll:       5 * time.Millisecond,
		stable:     15 * time.Millisecond,
		cap:        50 * time.Millisecond,
		extensions: 2,
	}

	started := time.Now()
	err := settlePage(context.Background(), st, 0, cfg, func(context.Context) (int, error) { return 42, nil })
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("settlePage() error = %v", err)
	}
	// With 2 extensions, extending would wait ~150ms. Stopping at the first cap finishes around 50ms.
	if elapsed >= 120*time.Millisecond {
		t.Fatalf("settlePage() took %v for XHR-only pending request, want break at first cap (~50ms)", elapsed)
	}
}

// TestSettlePageCapsExtensionsWhenMainDocNeverFinishes checks that even with a perpetually pending main-frame document
// request, settle stops after cfg.extensions restarts rather than hanging forever.
func TestSettlePageCapsExtensionsWhenMainDocNeverFinishes(t *testing.T) {
	t.Parallel()

	var answers []fetch.ContinueWithAuthParams
	st := newTabState(t, "http://site.example/", nil, &answers)
	st.setMainFrame("main")
	st.handle(context.Background())(&network.EventRequestWillBeSent{
		RequestID: "stuck-nav",
		FrameID:   "main",
		Type:      network.ResourceTypeDocument,
		Request:   &network.Request{URL: "http://site.example/stuck"},
	})

	cfg := settleConfig{
		poll:       5 * time.Millisecond,
		stable:     10 * time.Millisecond,
		cap:        25 * time.Millisecond,
		extensions: 2,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	started := time.Now()
	if err := settlePage(ctx, st, 0, cfg, func(context.Context) (int, error) { return 10, nil }); err != nil {
		t.Fatalf("settlePage() error = %v", err)
	}
	if elapsed := time.Since(started); elapsed < 60*time.Millisecond {
		t.Fatalf("settlePage() exited in %v, want at least 2 extensions (~75ms)", elapsed)
	}
}

// TestResponseHeadersOf checks conversion of CDP network.Headers into canonicalized http.Header, including nil/empty
// inputs, case-insensitivity, newline-separated multi-value headers, slices, pseudo-headers and nil values.
func TestResponseHeadersOf(t *testing.T) {
	t.Parallel()

	if got := responseHeadersOf(nil); got != nil {
		t.Fatalf("responseHeadersOf(nil) = %v, want nil", got)
	}
	if got := responseHeadersOf(network.Headers{}); got != nil {
		t.Fatalf("responseHeadersOf(empty) = %v, want nil", got)
	}
	if got := responseHeadersOf(network.Headers{":status": "200", "": "ignored", "   ": "ignored", "x-nil": nil}); got != nil {
		t.Fatalf("responseHeadersOf(skipped-only) = %v, want nil", got)
	}

	raw := network.Headers{
		":status":      "403",
		"x-datadome":   "protected",
		"cf-mitigated": "challenge",
		"RETRY-AFTER":  "120",
		"set-cookie":   "a=1; Path=/\nb=2; HttpOnly",
		"x-crlf":       "one\r\ntwo",
		"x-slice":      []string{"s1", "s2\ns3"},
		"x-any-slice":  []any{"a1", nil, 42, "a2\na3"},
		"x-num":        200,
		"x-dup":        "lower",
		"X-Dup":        "upper",
		"x-nil":        nil,
	}
	got := responseHeadersOf(raw)
	if got == nil {
		t.Fatal("responseHeadersOf() = nil, want non-nil http.Header")
	}
	if _, exists := got[":status"]; exists {
		t.Fatal("HTTP/2 pseudo-header :status was not skipped")
	}
	if got.Get("X-DataDome") != "protected" {
		t.Errorf("Get(X-DataDome) = %q, want protected", got.Get("X-DataDome"))
	}
	if got.Get("CF-Mitigated") != "challenge" {
		t.Errorf("Get(CF-Mitigated) = %q, want challenge", got.Get("CF-Mitigated"))
	}
	if got.Get("Retry-After") != "120" {
		t.Errorf("Get(Retry-After) = %q, want 120", got.Get("Retry-After"))
	}
	if want := []string{"a=1; Path=/", "b=2; HttpOnly"}; !slices.Equal(got.Values("Set-Cookie"), want) {
		t.Errorf("Values(Set-Cookie) = %q, want %q", got.Values("Set-Cookie"), want)
	}
	if want := []string{"one", "two"}; !slices.Equal(got.Values("X-Crlf"), want) {
		t.Errorf("Values(X-Crlf) = %q, want %q", got.Values("X-Crlf"), want)
	}
	if want := []string{"s1", "s2", "s3"}; !slices.Equal(got.Values("X-Slice"), want) {
		t.Errorf("Values(X-Slice) = %q, want %q", got.Values("X-Slice"), want)
	}
	if want := []string{"a1", "42", "a2", "a3"}; !slices.Equal(got.Values("X-Any-Slice"), want) {
		t.Errorf("Values(X-Any-Slice) = %q, want %q", got.Values("X-Any-Slice"), want)
	}
	if got.Get("X-Num") != "200" {
		t.Errorf("Get(X-Num) = %q, want 200", got.Get("X-Num"))
	}
	// Deterministic key ordering puts "X-Dup" (ASCII 'X' < 'x') before "x-dup".
	if want := []string{"upper", "lower"}; !slices.Equal(got.Values("X-Dup"), want) {
		t.Errorf("Values(X-Dup) = %q, want %q", got.Values("X-Dup"), want)
	}
	if _, exists := got[http.CanonicalHeaderKey("x-nil")]; exists {
		t.Fatal("nil header value should not be added")
	}
}

// TestTabStateCommittedDocumentHeadersAreCloned checks that committedDocument exposes the committed main-frame
// document's response headers and returns a copy so caller mutations do not race with or alter tabState.
func TestTabStateCommittedDocumentHeadersAreCloned(t *testing.T) {
	t.Parallel()

	var answers []fetch.ContinueWithAuthParams
	st := newTabState(t, "http://site.example/", nil, &answers)
	st.setMainFrame("main")
	deliver := st.handle(context.Background())

	deliver(&network.EventResponseReceived{
		Type:     network.ResourceTypeDocument,
		LoaderID: "loader-1",
		Response: &network.Response{
			URL:    "http://site.example/",
			Status: http.StatusTooManyRequests,
			Headers: network.Headers{
				"content-type": "text/html; charset=utf-8",
				"retry-after":  "30",
				"x-datadome":   "protected",
			},
		},
	})
	deliver(&page.EventFrameNavigated{Frame: &cdp.Frame{ID: "main", LoaderID: "loader-1", URL: "http://site.example/"}})

	doc, ok := st.committedDocument()
	if !ok {
		t.Fatal("committedDocument() = false, want true")
	}
	if doc.headers.Get("Retry-After") != "30" || doc.headers.Get("X-DataDome") != "protected" {
		t.Fatalf("committed headers = %v, want Retry-After=30 and X-DataDome=protected", doc.headers)
	}

	// Mutating the returned copy must not affect stored state.
	doc.headers.Set("Retry-After", "999")
	doc2, ok := st.committedDocument()
	if !ok || doc2.headers.Get("Retry-After") != "30" {
		t.Fatalf("subsequent committedDocument() Retry-After = %q, want 30", doc2.headers.Get("Retry-After"))
	}
}

// memCaptureSource is an in-memory captureSource for offline tests of readCapturedPage.
type memCaptureSource struct {
	*memDocument
	metaVal captureMeta
	metaErr error
	sliced  bool
}

func (m *memCaptureSource) meta(context.Context) (captureMeta, error) {
	if m.metaErr != nil {
		return captureMeta{}, m.metaErr
	}
	return m.metaVal, nil
}

func (m *memCaptureSource) slice(ctx context.Context, start, count int) (string, error) {
	m.sliced = true
	return m.memDocument.slice(ctx, start, count)
}

// TestReadCapturedPageAndPayloadParsing checks atomic capture JSON metadata decoding and readCapturedPage behavior
// across normal HTML, empty-body head-only documents, non-HTML XML/SVG documents, still-loading documents, and errors.
func TestReadCapturedPageAndPayloadParsing(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		rawMetaJSON string
		body        string
		wantURL     string
		wantTitle   string
		wantHasBody bool
		wantLoading bool
		wantHTML    string
		wantSliced  bool
	}{
		{
			name:        "complete HTML document",
			rawMetaJSON: `{"url":"https://site.example/a","title":"Page A","hasBody":true,"loading":false,"length":36}`,
			body:        `<!DOCTYPE html><html><body>hi</body></html>`,
			wantURL:     "https://site.example/a",
			wantTitle:   "Page A",
			wantHasBody: true,
			wantLoading: false,
			wantHTML:    `<!DOCTYPE html><html><body>hi</body></html>`,
			wantSliced:  true,
		},
		{
			name:        "empty body head-only document skips slice",
			rawMetaJSON: `{"url":"https://site.example/stuck","title":"Stuck","hasBody":false,"loading":true,"length":0}`,
			body:        "",
			wantURL:     "https://site.example/stuck",
			wantTitle:   "Stuck",
			wantHasBody: false,
			wantLoading: true,
			wantHTML:    "",
			wantSliced:  false,
		},
		{
			name:        "XML/SVG document without HTML body",
			rawMetaJSON: `{"url":"https://site.example/icon.svg","title":"","hasBody":true,"loading":false,"length":58}`,
			body:        `<svg xmlns="http://www.w3.org/2000/svg"><text>hi</text></svg>`,
			wantURL:     "https://site.example/icon.svg",
			wantTitle:   "",
			wantHasBody: true,
			wantLoading: false,
			wantHTML:    `<svg xmlns="http://www.w3.org/2000/svg"><text>hi</text></svg>`,
			wantSliced:  true,
		},
		{
			name:        "still-loading HTML document with partial body",
			rawMetaJSON: `{"url":"https://site.example/slow","title":"Slow","hasBody":true,"loading":true,"length":41}`,
			body:        `<!DOCTYPE html><html><body>partial</body></html>`,
			wantURL:     "https://site.example/slow",
			wantTitle:   "Slow",
			wantHasBody: true,
			wantLoading: true,
			wantHTML:    `<!DOCTYPE html><html><body>partial</body></html>`,
			wantSliced:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var meta captureMeta
			if err := json.Unmarshal([]byte(tt.rawMetaJSON), &meta); err != nil {
				t.Fatalf("json.Unmarshal(%q) error = %v", tt.rawMetaJSON, err)
			}
			src := &memCaptureSource{memDocument: newMemDocument(tt.body), metaVal: meta}
			snap, err := readCapturedPage(context.Background(), src, 1<<20, 64)
			if err != nil {
				t.Fatalf("readCapturedPage() error = %v", err)
			}
			if snap.URL != tt.wantURL || snap.Title != tt.wantTitle || snap.HasBody != tt.wantHasBody || snap.Loading != tt.wantLoading || snap.HTML != tt.wantHTML {
				t.Fatalf("snap = %+v, want URL=%q Title=%q HasBody=%t Loading=%t HTML=%q", snap, tt.wantURL, tt.wantTitle, tt.wantHasBody, tt.wantLoading, tt.wantHTML)
			}
			if src.sliced != tt.wantSliced {
				t.Fatalf("sliced = %t, want %t", src.sliced, tt.wantSliced)
			}
			if src.released != 1 {
				t.Fatalf("released = %d, want 1", src.released)
			}
		})
	}

	t.Run("meta error releases object once", func(t *testing.T) {
		t.Parallel()

		src := &memCaptureSource{memDocument: newMemDocument("unused"), metaErr: errors.New("Execution context was destroyed")}
		if _, err := readCapturedPage(context.Background(), src, 1<<20, 64); err == nil {
			t.Fatal("readCapturedPage() error = nil, want failure")
		}
		if src.released != 1 {
			t.Fatalf("released = %d, want 1", src.released)
		}
	})
}

// TestRenderResultFromSnapshotAndWarningPreservation checks B3 and atomic result construction: empty body maps to
// UPSTREAM_TIMEOUT, headers are populated and cloned, XML/SVG succeeds, and full-page screenshot warnings append to
// stillLoadingWarning rather than overwriting it.
func TestRenderResultFromSnapshotAndWarningPreservation(t *testing.T) {
	t.Parallel()

	t.Run("empty body returns UPSTREAM_TIMEOUT", func(t *testing.T) {
		t.Parallel()
		_, err := renderResultFromSnapshot(capturedPage{URL: "https://site.example/", HasBody: false, Loading: true}, docResponse{}, false)
		if code, _ := rcerr.CodeOf(err); code != rcerr.CodeUpstreamTimeout {
			t.Fatalf("error = %v, want UPSTREAM_TIMEOUT", err)
		}
	})

	t.Run("XML/SVG snapshot succeeds with headers", func(t *testing.T) {
		t.Parallel()
		hdrs := http.Header{"Content-Type": {"image/svg+xml"}, "X-Trace": {"abc"}}
		doc := docResponse{status: http.StatusOK, contentType: "image/svg+xml", headers: hdrs}
		snap := capturedPage{
			URL:     "https://site.example/icon.svg",
			HasBody: true,
			HTML:    `<svg xmlns="http://www.w3.org/2000/svg"><text>ok</text></svg>`,
		}
		res, err := renderResultFromSnapshot(snap, doc, true)
		if err != nil {
			t.Fatalf("renderResultFromSnapshot() error = %v", err)
		}
		if res.StatusCode != 200 || res.ContentType != "image/svg+xml" || res.Headers.Get("X-Trace") != "abc" || res.HTML != snap.HTML {
			t.Fatalf("result = %+v", res)
		}
		if len(res.Warnings) != 0 {
			t.Fatalf("Warnings = %q, want none", res.Warnings)
		}
	})

	t.Run("full-page screenshot warnings preserve stillLoadingWarning", func(t *testing.T) {
		t.Parallel()
		snap := capturedPage{
			URL:     "https://site.example/slow",
			Title:   "Slow",
			HasBody: true,
			Loading: true,
			HTML:    "<!DOCTYPE html><html><body>partial</body></html>",
		}
		res, err := renderResultFromSnapshot(snap, docResponse{status: 200, contentType: "text/html"}, true)
		if err != nil {
			t.Fatalf("renderResultFromSnapshot() error = %v", err)
		}
		err = attachScreenshot(
			context.Background(),
			res,
			RenderRequest{Screenshot: true, ScreenshotFullPage: true},
			func(context.Context, float64) ([]byte, []string, error) {
				return []byte("png-bytes"), []string{"screenshot clipped to 800x16384 CSS px"}, nil
			},
			func(context.Context) ([]byte, error) {
				t.Fatal("viewport screenshot should not be called for full-page request")
				return nil, nil
			},
		)
		if err != nil {
			t.Fatalf("attachScreenshot() error = %v", err)
		}
		wantWarnings := []string{stillLoadingWarning, "screenshot clipped to 800x16384 CSS px"}
		if !slices.Equal(res.Warnings, wantWarnings) {
			t.Fatalf("Warnings = %q, want %q", res.Warnings, wantWarnings)
		}
		if string(res.Screenshot) != "png-bytes" {
			t.Fatalf("Screenshot = %q, want png-bytes", res.Screenshot)
		}
	})

	t.Run("full-page screenshot with no warnings still preserves stillLoadingWarning", func(t *testing.T) {
		t.Parallel()
		snap := capturedPage{URL: "https://site.example/slow", HasBody: true, Loading: true, HTML: "<html><body>x</body></html>"}
		res, err := renderResultFromSnapshot(snap, docResponse{}, false)
		if err != nil {
			t.Fatalf("renderResultFromSnapshot() error = %v", err)
		}
		err = attachScreenshot(
			context.Background(),
			res,
			RenderRequest{Screenshot: true, ScreenshotFullPage: true},
			func(context.Context, float64) ([]byte, []string, error) {
				return []byte("png"), nil, nil
			},
			nil,
		)
		if err != nil {
			t.Fatalf("attachScreenshot() error = %v", err)
		}
		if want := []string{stillLoadingWarning}; !slices.Equal(res.Warnings, want) {
			t.Fatalf("Warnings = %q, want %q", res.Warnings, want)
		}
	})
}

// TestCaptureWithRetry checks single retry on execution-context-destroyed / navigation-in-progress errors and post-settle
// commit races, and verifies retries are strictly bounded to one and skipped when tabCtx is done.
func TestCaptureWithRetry(t *testing.T) {
	t.Parallel()

	t.Run("retries once on execution context destroyed error", func(t *testing.T) {
		t.Parallel()
		var answers []fetch.ContinueWithAuthParams
		st := newTabState(t, "http://site.example/", nil, &answers)

		settleCalls := 0
		captureCalls := 0
		snap, step, err := captureWithRetry(
			context.Background(),
			st,
			func(context.Context) error {
				settleCalls++
				return nil
			},
			func(context.Context) (capturedPage, error) {
				captureCalls++
				if captureCalls == 1 {
					return capturedPage{}, errors.New("Execution context was destroyed")
				}
				return capturedPage{URL: "http://site.example/final", Title: "Final", HasBody: true, HTML: "<html><body>ok</body></html>"}, nil
			},
		)
		if err != nil || step != "" {
			t.Fatalf("captureWithRetry() = %+v, step=%q, err=%v; want success", snap, step, err)
		}
		if settleCalls != 1 || captureCalls != 2 {
			t.Fatalf("settleCalls=%d, captureCalls=%d; want 1, 2", settleCalls, captureCalls)
		}
		if snap.URL != "http://site.example/final" || snap.Title != "Final" {
			t.Fatalf("snap = %+v, want final page", snap)
		}
	})

	t.Run("fails after one retry if second capture also errors", func(t *testing.T) {
		t.Parallel()
		var answers []fetch.ContinueWithAuthParams
		st := newTabState(t, "http://site.example/", nil, &answers)

		settleCalls := 0
		captureCalls := 0
		_, step, err := captureWithRetry(
			context.Background(),
			st,
			func(context.Context) error { settleCalls++; return nil },
			func(context.Context) (capturedPage, error) {
				captureCalls++
				return capturedPage{}, errors.New("Cannot find context with specified id")
			},
		)
		if err == nil || step != "capture HTML" {
			t.Fatalf("step=%q, err=%v; want capture HTML error", step, err)
		}
		if settleCalls != 1 || captureCalls != 2 {
			t.Fatalf("settleCalls=%d, captureCalls=%d; want 1, 2", settleCalls, captureCalls)
		}
	})

	t.Run("does not retry when tabCtx is done", func(t *testing.T) {
		t.Parallel()
		var answers []fetch.ContinueWithAuthParams
		st := newTabState(t, "http://site.example/", nil, &answers)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		settleCalls := 0
		_, step, err := captureWithRetry(
			ctx,
			st,
			func(context.Context) error { settleCalls++; return nil },
			func(context.Context) (capturedPage, error) {
				return capturedPage{}, errors.New("Execution context was destroyed")
			},
		)
		if err == nil || step != "capture HTML" {
			t.Fatalf("step=%q, err=%v; want capture HTML error", step, err)
		}
		if settleCalls != 0 {
			t.Fatalf("settleCalls = %d, want 0 when tabCtx is done", settleCalls)
		}
	})

	t.Run("does not retry on non-navigation error", func(t *testing.T) {
		t.Parallel()
		var answers []fetch.ContinueWithAuthParams
		st := newTabState(t, "http://site.example/", nil, &answers)

		settleCalls := 0
		_, step, err := captureWithRetry(
			context.Background(),
			st,
			func(context.Context) error { settleCalls++; return nil },
			func(context.Context) (capturedPage, error) {
				return capturedPage{}, errors.New("capture script returned no object")
			},
		)
		if err == nil || step != "capture HTML" {
			t.Fatalf("step=%q, err=%v; want capture HTML error", step, err)
		}
		if settleCalls != 0 {
			t.Fatalf("settleCalls = %d, want 0 for non-navigation error", settleCalls)
		}
	})

	t.Run("retries once if a new commit landed with no body between settle and capture", func(t *testing.T) {
		t.Parallel()
		var answers []fetch.ContinueWithAuthParams
		st := newTabState(t, "http://site.example/", nil, &answers)
		st.setMainFrame("main")

		settleCalls := 0
		captureCalls := 0
		snap, _, err := captureWithRetry(
			context.Background(),
			st,
			func(context.Context) error { settleCalls++; return nil },
			func(context.Context) (capturedPage, error) {
				captureCalls++
				if captureCalls == 1 {
					st.recordCommit(&cdp.Frame{ID: "main", LoaderID: "loader-new", URL: "http://site.example/new"})
					return capturedPage{URL: "http://site.example/new", HasBody: false, Loading: true}, nil
				}
				return capturedPage{URL: "http://site.example/new", HasBody: true, HTML: "<html><body>loaded</body></html>"}, nil
			},
		)
		if err != nil {
			t.Fatalf("captureWithRetry() error = %v", err)
		}
		if settleCalls != 1 || captureCalls != 2 || !snap.HasBody {
			t.Fatalf("settleCalls=%d captureCalls=%d snap=%+v; want single retry succeeding", settleCalls, captureCalls, snap)
		}
	})

	t.Run("does not retry on body-less page when no new commit occurred", func(t *testing.T) {
		t.Parallel()
		var answers []fetch.ContinueWithAuthParams
		st := newTabState(t, "http://site.example/", nil, &answers)

		settleCalls := 0
		snap, _, err := captureWithRetry(
			context.Background(),
			st,
			func(context.Context) error { settleCalls++; return nil },
			func(context.Context) (capturedPage, error) {
				return capturedPage{URL: "http://site.example/stuck", HasBody: false, Loading: true}, nil
			},
		)
		if err != nil {
			t.Fatalf("captureWithRetry() error = %v", err)
		}
		if settleCalls != 0 || snap.HasBody {
			t.Fatalf("settleCalls=%d snap=%+v; want no retry on unchanged stuck page", settleCalls, snap)
		}
	})
}

func TestIsNavigationCaptureErr(t *testing.T) {
	t.Parallel()

	tests := []struct {
		err  error
		want bool
	}{
		{err: nil, want: false},
		{err: errors.New("Execution context was destroyed"), want: true},
		{err: errors.New("cdp: Cannot find context with specified id (-32000)"), want: true},
		{err: errors.New("Inspected target navigated or closed"), want: true},
		{err: errors.New("Could not find object with given id"), want: true},
		{err: errors.New("navigation is in progress"), want: true},
		{err: errors.New("browser crashed"), want: false},
		{err: context.DeadlineExceeded, want: false},
	}
	for _, tt := range tests {
		if got := isNavigationCaptureErr(tt.err); got != tt.want {
			t.Errorf("isNavigationCaptureErr(%v) = %t, want %t", tt.err, got, tt.want)
		}
	}
}
