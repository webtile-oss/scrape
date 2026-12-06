package browser

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"slices"
	"strings"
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
		logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		proxyUser:  proxyUsername,
		proxyPass:  "proxy-secret",
		revoke:     func() {},
		origin:     originURL,
		headers:    headers,
		domContent: make(chan struct{}),
		pending:    make(map[network.RequestID]struct{}),
		paused:     make(map[fetch.RequestID]struct{}),
		leftSite:   make(map[network.RequestID]struct{}),
		docHosts:   []string{hostOf(origin)},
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

// TestCaptureHTMLScriptReturnsDocumentObject checks that the capture script returns an object whose property s holds the
// serialized document, and that the script takes no cap: the cap applies to the bytes that the read takes.
func TestCaptureHTMLScriptReturnsDocumentObject(t *testing.T) {
	t.Parallel()

	script := captureHTMLScript()
	if !strings.Contains(script, "return { s: doctype + root.outerHTML };") {
		t.Fatal("capture script does not return the document in the property s")
	}
	if !strings.HasSuffix(script, "})()") {
		t.Fatalf("capture script is not an immediately invoked function: suffix %q", script[max(0, len(script)-12):])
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
