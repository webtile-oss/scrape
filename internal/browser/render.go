package browser

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/fetch"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
	"github.com/webtile-oss/scrape/internal/rcerr"
)

const (
	// settlePoll is how often the settle phase samples the page and the pending request count.
	settlePoll = 100 * time.Millisecond
	// settleStable is how long the page text must stay the same, with no pending XHR, fetch or script, to settle.
	settleStable = 500 * time.Millisecond
	// settleCap bounds the settle phase. The render deadline bounds it too.
	settleCap = 5 * time.Second
	// settleExtensions is how many times the settle cap restarts when it runs out while the main frame is still parsing
	// its document, or after the main frame committed a new document. A bot check that solves itself and then navigates
	// to the real page needs this; three caps in a row bound the settle phase to 15 s.
	settleExtensions = 2
	// cleanupTimeout bounds the CDP cleanup of a tab whose context is still open when the render ends. It matches
	// chromedp's own bound for closing a target.
	cleanupTimeout = 5 * time.Second
	// disposeTimeout bounds the disposal of a render's browser context. The disposal runs on the browser's root
	// context, so a stopped browser ends it at once.
	disposeTimeout = 3 * time.Second
	// blockLogWindow is how long a proxy refusal stays in the block log. A render attributes only refusals of its own
	// run, and a render runs for at most 120 s.
	blockLogWindow = 2 * time.Minute
	// blockLogCap bounds the hosts that the block log holds. The oldest host is dropped first.
	blockLogCap = 4096
	// mobileWidth, mobileHeight and mobileScale define the Mobile viewport.
	mobileWidth  = 390
	mobileHeight = 844
	mobileScale  = 3
	// acceptLanguage is the Accept-Language the tab sends. Chromium adds the q value of the English entry itself.
	acceptLanguage = "en-US,en"
	// chromeErrorScheme is the scheme of the page that Chromium shows in a tab after a failed navigation.
	chromeErrorScheme = "chrome-error"
	// clientHintBitness is the bitness that the user agent metadata reports.
	clientHintBitness = "64"
)

// captureHTMLFunction atomically captures the document's location, title, body/loading state and serialized markup from
// an inert copy. For HTML documents it copies every open shadow root into the copy, as a <div data-webtile-scrape-shadow>
// before the host's light children. Shadow content is flattened recursively, so nested open roots are captured too. Closed
// shadow roots are not accessible and are skipped.
//
// The copy is made in a document without a browsing context. Copied images, frames and stylesheets therefore load
// nothing, and the page's subresources are not requested a second time. Non-HTML XML/SVG documents (where document.body
// is null once parsed) are serialized through XMLSerializer instead of inert HTML cloning.
//
// If the document has no body (or no documentElement), the function returns immediately with hasBody: false and s: ""
// without calling inert.importNode.
//
// The function returns an object {url, title, hasBody, loading, s} that stays in the page: the caller reads its metadata
// once and reads s in slices through the object's remote handle, then releases the handle. The function does not cap the
// document. The caller caps the bytes it reads.
const captureHTMLFunction = `(() => {
  const url = location.href;
  const title = document.title || "";
  const loading = document.readyState === "loading";
  const hasBody = !!document.body || (document.contentType !== "text/html" && document.readyState !== "loading" && !!document.documentElement);
  if (!hasBody || !document.documentElement) {
    return { url, title, hasBody: false, loading, s: "" };
  }
  if (!document.body) {
    return { url, title, hasBody: true, loading, s: new XMLSerializer().serializeToString(document.documentElement) };
  }
  const SHADOW_ATTR = "data-webtile-scrape-shadow";
  const inert = document.implementation.createHTMLDocument("");
  const shadowWrapper = (root) => {
    const wrap = inert.createElement("div");
    wrap.setAttribute(SHADOW_ATTR, "");
    for (const child of root.childNodes) {
      wrap.appendChild(flatten(child));
    }
    return wrap;
  };
  const flatten = (node) => {
    const copy = inert.importNode(node, false);
    if (node.nodeType !== Node.ELEMENT_NODE) {
      return copy;
    }
    if (node.shadowRoot) {
      copy.appendChild(shadowWrapper(node.shadowRoot));
    }
    for (const child of node.childNodes) {
      copy.appendChild(flatten(child));
    }
    return copy;
  };
  const annotate = (live, clone) => {
    const liveChildren = Array.from(live.children);
    const cloneChildren = Array.from(clone.children);
    if (live.shadowRoot) {
      clone.insertBefore(shadowWrapper(live.shadowRoot), clone.firstChild);
    }
    for (let i = 0; i < liveChildren.length; i++) {
      annotate(liveChildren[i], cloneChildren[i]);
    }
  };
  const root = inert.importNode(document.documentElement, true);
  annotate(document.documentElement, root);
  const doctype = "<!DOCTYPE html>";
  return { url, title, hasBody: true, loading, s: doctype + root.outerHTML };
})`

// captureHTMLScript returns the expression that atomically captures the document and its metadata. Its value is the
// object {url, title, hasBody, loading, s}, which Runtime.evaluate returns as a remote object.
func captureHTMLScript() string {
	return captureHTMLFunction + "()"
}

// captureChunkUnits is how many UTF-16 code units one read takes from the page. Text that is not astral takes at most
// three bytes of UTF-8 per code unit, so one read holds at most 768 KiB.
const captureChunkUnits = 256 << 10

// documentMetaFunction returns the atomic snapshot metadata and the serialized document's UTF-16 length from the remote
// object that captureHTMLFunction returned.
const documentMetaFunction = `function() {
  return {
    url: this.url,
    title: this.title,
    hasBody: this.hasBody,
    loading: this.loading,
    length: this.s.length,
  };
}`

// documentLengthFunction returns the length of the serialized document of the object it is called on, in UTF-16 code
// units.
const documentLengthFunction = `function() { return this.s.length; }`

// documentSliceFunction returns the text of the code units from start on, at most count of them, of the document of the
// object it is called on. A slice that would end with a high surrogate is one code unit shorter, so that no surrogate
// pair is split. The text is therefore shorter than count when the cut falls inside a pair.
const documentSliceFunction = `function(start, count) {
  let end = Math.min(start + count, this.s.length);
  if (end < this.s.length) {
    const last = this.s.charCodeAt(end - 1);
    if (last >= 0xd800 && last <= 0xdbff) {
      end--;
    }
  }
  return this.s.slice(start, end);
}`

// documentSource reads a serialized document in ranges of UTF-16 code units. The browser reads the document that the
// page holds; tests read an in-memory document.
type documentSource interface {
	// length returns the length of the document in UTF-16 code units.
	length(ctx context.Context) (int, error)
	// slice returns the text of the code units from start on, at most count of them. It may hold fewer code units
	// than count so that no surrogate pair is split.
	slice(ctx context.Context, start, count int) (string, error)
	// release frees the document. readDocument calls it once on every path, and it does not fail.
	release(ctx context.Context)
}

// readDocument reads src from its start in slices of at most chunkUnits code units, and releases src on every path. It
// stops when budget bytes of UTF-8 are held or when src ends. The text ends at a rune boundary, and truncated reports
// that the document continues after it. chunkUnits must be at least 2, so that a slice can always move back over a
// surrogate pair and make progress.
func readDocument(ctx context.Context, src documentSource, budget int64, chunkUnits int) (text string, truncated bool, err error) {
	defer src.release(ctx)
	total, err := src.length(ctx)
	if err != nil {
		return "", false, err
	}
	var out strings.Builder
	out.Grow(int(max(0, min(budget, 3*int64(total)))))
	for read := 0; read < total; {
		room := budget - int64(out.Len())
		if room <= 0 {
			return out.String(), true, nil
		}
		// A code unit takes at most three bytes of UTF-8, so room/3 units never overrun the budget. The read asks for no
		// more than that, so the last read does not pull in text that the budget cannot keep.
		count := min(chunkUnits, total-read, max(2, int(room/3)))
		chunk, err := src.slice(ctx, read, count)
		if err != nil {
			return "", false, err
		}
		units := utf16Len(chunk)
		if units == 0 || units > count {
			return "", false, fmt.Errorf("document slice at %d holds %d code units, want 1 to %d", read, units, count)
		}
		read += units
		if int64(len(chunk)) > room {
			out.WriteString(chunk[:cutAtRuneBoundary(chunk, int(room))])
			return out.String(), true, nil
		}
		out.WriteString(chunk)
	}
	return out.String(), false, nil
}

// cutAtRuneBoundary returns the largest index that is at most limit and does not split a rune of s.
func cutAtRuneBoundary(s string, limit int) int {
	if limit >= len(s) {
		return len(s)
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return limit
}

// utf16Len returns the length of s in UTF-16 code units. A rune above U+FFFF takes two units.
func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		if r > 0xffff {
			n += 2
		} else {
			n++
		}
	}
	return n
}

// captureMeta is the metadata read from the atomic capture object returned by captureHTMLFunction.
type captureMeta struct {
	URL     string `json:"url"`
	Title   string `json:"title"`
	HasBody bool   `json:"hasBody"`
	Loading bool   `json:"loading"`
	Length  int    `json:"length"`
}

// capturedPage is one atomic snapshot of the tab's document and metadata.
type capturedPage struct {
	URL       string
	Title     string
	HasBody   bool
	Loading   bool
	HTML      string
	Truncated bool
}

// captureSource is a documentSource that also exposes the atomic capture metadata.
type captureSource interface {
	documentSource
	meta(ctx context.Context) (captureMeta, error)
}

// readCapturedPage reads the atomic snapshot metadata from src and, when HasBody is true, reads the serialized document
// up to budget UTF-8 bytes. src.release is called exactly once on every exit path.
func readCapturedPage(ctx context.Context, src captureSource, budget int64, chunkUnits int) (capturedPage, error) {
	meta, err := src.meta(ctx)
	if err != nil {
		src.release(ctx)
		return capturedPage{}, err
	}
	if !meta.HasBody {
		src.release(ctx)
		return capturedPage{
			URL:     meta.URL,
			Title:   meta.Title,
			HasBody: false,
			Loading: meta.Loading,
		}, nil
	}
	html, truncated, err := readDocument(ctx, src, budget, chunkUnits)
	if err != nil {
		return capturedPage{}, err
	}
	return capturedPage{
		URL:       meta.URL,
		Title:     meta.Title,
		HasBody:   meta.HasBody,
		Loading:   meta.Loading,
		HTML:      html,
		Truncated: truncated,
	}, nil
}

// pageDocument is a serialized document that the page holds. Its remote object is the object that the capture script
// returned.
type pageDocument struct {
	objectID runtime.RemoteObjectID
	logger   *slog.Logger
	// knownLength caches the UTF-16 length read with meta so length avoids a second CDP round-trip.
	knownLength int
	hasLength   bool
}

// onObject returns the call option that makes a function run on the object of d.
func (d *pageDocument) onObject() chromedp.CallOption {
	return func(p *runtime.CallFunctionOnParams) { p.ObjectID = d.objectID }
}

// meta implements captureSource.
func (d *pageDocument) meta(ctx context.Context) (captureMeta, error) {
	m, err := chromedp.Run(ctx, chromedp.CallFunctionOn[captureMeta](documentMetaFunction, d.onObject()))
	if err != nil {
		return captureMeta{}, err
	}
	d.knownLength = m.Length
	d.hasLength = true
	return m, nil
}

// length implements documentSource.
func (d *pageDocument) length(ctx context.Context) (int, error) {
	if d.hasLength {
		return d.knownLength, nil
	}
	return chromedp.Run(ctx, chromedp.CallFunctionOn[int](documentLengthFunction, d.onObject()))
}

// slice implements documentSource.
func (d *pageDocument) slice(ctx context.Context, start, count int) (string, error) {
	return chromedp.Run(ctx, chromedp.CallFunctionOn[string](documentSliceFunction, d.onObject(), start, count))
}

// release removes the document from the page. It runs on a context that ignores cancellation and is bounded by
// cleanupTimeout, so a render that has ended still releases the document. A failure is logged: the document then lives
// until its tab closes.
func (d *pageDocument) release(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	err := chromedp.Do(ctx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		_, err := cdp.Call(ctx, t, runtime.ReleaseObject, runtime.ReleaseObjectParams{ObjectID: d.objectID})
		return cdpErr(err)
	}))
	if err != nil {
		d.logger.Debug("release captured document", "err", err)
	}
}

// capturePage atomically captures the tab's URL, title, loading/body state and serialized markup, keeping at most
// b.maxBodyBytes bytes of UTF-8. The page holds the capture object until the read ends, however it ends. The
// afterCapture seam runs once the read has ended and the object is released.
func (b *chromeBrowser) capturePage(tabCtx context.Context) (capturedPage, error) {
	obj, err := chromedp.Run(tabCtx, chromedp.Evaluate[*runtime.RemoteObject](captureHTMLScript()))
	if err != nil {
		return capturedPage{}, err
	}
	if obj == nil || obj.ObjectID == "" {
		return capturedPage{}, errors.New("capture script returned no object")
	}
	doc := &pageDocument{objectID: obj.ObjectID, logger: b.logger}
	snap, err := readCapturedPage(tabCtx, doc, b.maxBodyBytes, captureChunkUnits)
	if b.afterCapture != nil {
		b.afterCapture(tabCtx, obj.ObjectID)
	}
	return snap, err
}

// isNavigationCaptureErr reports whether err is a transient CDP evaluation failure caused by a navigation destroying
// the tab's execution context or remote capture object.
func isNavigationCaptureErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"execution context was destroyed",
		"cannot find context with specified id",
		"cannot find default execution context",
		"inspected target navigated",
		"could not find object with given id",
		"navigation is in progress",
		"navigation in progress",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

// captureWithRetry runs capture once and, if a late navigation tore down the execution context (or committed a fresh
// body-less document right after settle returned) while tabCtx is still live, settles once more and retries capture
// once. It returns the failing step name alongside any error.
func captureWithRetry(
	tabCtx context.Context,
	st *tabState,
	settle func(context.Context) error,
	capture func(context.Context) (capturedPage, error),
) (capturedPage, string, error) {
	commits := st.commitCount()
	snap, err := capture(tabCtx)
	shouldRetry := false
	if err != nil {
		shouldRetry = tabCtx.Err() == nil && isNavigationCaptureErr(err)
	} else if !snap.HasBody && !isErrorPage(snap.URL) && st.commitCount() != commits {
		shouldRetry = tabCtx.Err() == nil
	}
	if !shouldRetry {
		if err != nil {
			return capturedPage{}, "capture HTML", err
		}
		return snap, "", nil
	}
	if err := settle(tabCtx); err != nil {
		return capturedPage{}, "settle page", err
	}
	snap, err = capture(tabCtx)
	if err != nil {
		return capturedPage{}, "capture HTML", err
	}
	return snap, "", nil
}

// bodyTextLengthScript returns the text length that the settle phase watches for changes, or -1 while the document is
// still being parsed (readyState "loading") or has no body yet. Valid non-HTML documents (such as XML or SVG, where
// document.body is null) report documentElement's text length once parsed.
const bodyTextLengthScript = `(() => {
  if (document.readyState === "loading") {
    return -1;
  }
  if (document.body) {
    return (document.body.textContent || "").length;
  }
  if (document.contentType !== "text/html" && document.documentElement) {
    return (document.documentElement.textContent || "").length;
  }
  return -1;
})()`

// stillLoadingWarning is the render warning for a document captured while it was still being parsed.
const stillLoadingWarning = "the page was still loading when it was captured; content may be missing"

// blockLog records the last proxy refusal per host, so a render can attribute a failed navigation to the SSRF guard.
// It holds at most blockLogCap hosts, drops a refusal older than blockLogWindow when a new one is recorded, and is
// safe for concurrent use. The zero value is ready to use.
type blockLog struct {
	mu sync.Mutex
	// entries lists the hosts from the oldest refusal to the newest. index finds the entry of a host.
	entries *list.List
	index   map[string]*list.Element
	// now is the clock of the log. Nil means time.Now.
	now func() time.Time
}

// blockEntry is one host in the block log.
type blockEntry struct {
	host string
	code rcerr.Code
	at   time.Time
}

// record stores a refusal of host with code. An empty code marks an ad-block refusal, which no render reports, so it
// is not stored.
func (l *blockLog) record(host string, code rcerr.Code) {
	if code == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.index == nil {
		l.entries = list.New()
		l.index = make(map[string]*list.Element)
	}
	now := time.Now()
	if l.now != nil {
		now = l.now()
	}
	host = strings.ToLower(host)
	if el, ok := l.index[host]; ok {
		l.entries.Remove(el)
		delete(l.index, host)
	}
	l.index[host] = l.entries.PushBack(blockEntry{host: host, code: code, at: now})

	// Entries are ordered by time, so the expired and the oldest ones are at the front.
	for front := l.entries.Front(); front != nil; front = l.entries.Front() {
		ev := front.Value.(blockEntry)
		if now.Sub(ev.at) <= blockLogWindow && l.entries.Len() <= blockLogCap {
			break
		}
		l.entries.Remove(front)
		delete(l.index, ev.host)
	}
}

// since returns the host and code of the SSRF_BLOCKED, EGRESS_UNAVAILABLE or FETCH_FAILED record of any of hosts that
// happened at or after start. ok is false when none of hosts has such a record.
func (l *blockLog) since(hosts []string, start time.Time) (host string, code rcerr.Code, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, h := range hosts {
		el, found := l.index[h]
		if !found {
			continue
		}
		ev := el.Value.(blockEntry)
		if ev.at.Before(start) {
			continue
		}
		if ev.code == rcerr.CodeSSRFBlocked || ev.code == rcerr.CodeEgressUnavailable || ev.code == rcerr.CodeFetchFailed {
			return h, ev.code, true
		}
	}
	return "", "", false
}

// docResponse is a document response seen on the tab.
type docResponse struct {
	loader      cdp.LoaderID
	url         string
	status      int64
	contentType string
	headers     http.Header
}

// tabState is the state that the event handlers of one tab share.
type tabState struct {
	logger    *slog.Logger
	proxyUser string
	proxyPass string
	// revoke removes the render's proxy credential. closeTab calls it first.
	revoke     func()
	blockMedia bool
	screenshot bool
	// origin is the URL that the render requested. Caller headers go only to requests on its site.
	origin *url.URL
	// headers are the caller's extra headers, without Cookie, which becomes cookies of the requested host. They go only
	// to requests on the site of origin.
	headers map[string]string
	// continueAuth answers one authentication challenge over CDP. Render sets it; tests replace it.
	continueAuth func(ctx context.Context, params fetch.ContinueWithAuthParams) error

	domOnce    sync.Once
	domContent chan struct{}

	mu      sync.Mutex
	pending map[network.RequestID]struct{}
	// pendingMainDoc holds the request ids of main-frame document requests still in flight so settle can extend its
	// cap while a late navigation is waiting for response headers.
	pendingMainDoc map[network.RequestID]struct{}
	// paused holds the requests that the tab paused and that no answer has released yet.
	paused map[fetch.RequestID]struct{}
	// tainted is set once a main-frame document request or commit of this render is off the site of origin. It is never
	// cleared, so no later request of the tab gets caller headers, not even one on the site again. Sub-frame and
	// sub-resource requests never set it.
	tainted bool
	// leftSite holds the network ids of the redirect chains that have sent a request off the site of origin. No later
	// request of such a chain gets caller headers, even one that returns to the site.
	leftSite map[network.RequestID]struct{}
	// closing is set when the render starts to close the tab. Every request paused after that is failed.
	closing bool
	docs    []docResponse
	// mainFrame is the frame id of the tab's main frame. Render sets it before the navigation starts.
	mainFrame cdp.FrameID
	// docHosts holds the host of every main-frame document request, redirect hops and client-side navigations
	// included. Sub-frame documents are left out, so that a refused iframe does not fail the render.
	docHosts []string
	// docError is the browser's error text of the last failed document request.
	docError string
	// committed is the loader of the document that the main frame committed last. It is empty before the first commit.
	committed cdp.LoaderID
	// commits counts the main-frame commits of documents other than about:blank. The settle phase extends its cap when a
	// new document commits, as after a bot check that navigates to the real page.
	commits int
}

// handle is the event callback of the tab. It never blocks: commands that answer a paused request run in their
// own goroutine.
func (st *tabState) handle(tabCtx context.Context) func(ev any) {
	return func(ev any) {
		switch e := ev.(type) {
		case *network.EventRequestWillBeSent:
			if e.Type == network.ResourceTypeXHR || e.Type == network.ResourceTypeFetch || e.Type == network.ResourceTypeScript {
				st.mu.Lock()
				st.pending[e.RequestID] = struct{}{}
				st.mu.Unlock()
			}
			if e.Type == network.ResourceTypeDocument && e.Request != nil {
				st.recordMainDocumentRequest(e.RequestID, e.FrameID, e.Request.URL)
			}
		case *network.EventLoadingFinished:
			st.finishRequest(e.RequestID)
		case *network.EventLoadingFailed:
			st.finishRequest(e.RequestID)
			if e.Type == network.ResourceTypeDocument {
				st.recordDocumentError(e.ErrorText)
			}
		case *network.EventResponseReceived:
			if e.Type == network.ResourceTypeDocument && e.Response != nil {
				st.mu.Lock()
				st.docs = append(st.docs, docResponse{
					loader:      e.LoaderID,
					url:         e.Response.URL,
					status:      e.Response.Status,
					contentType: contentTypeOf(e.Response),
					headers:     responseHeadersOf(e.Response.Headers),
				})
				st.mu.Unlock()
			}
		case *page.EventDomContentEventFired:
			st.domOnce.Do(func() { close(st.domContent) })
		case *page.EventFrameNavigated:
			st.recordCommit(e.Frame)
		case *fetch.EventRequestPaused:
			headers := st.requestHeaders(e)
			st.pauseRequest(e.RequestID)
			go st.continueRequest(tabCtx, e, headers)
		case *fetch.EventAuthRequired:
			go st.answerAuth(tabCtx, e)
		}
	}
}

// finishRequest forgets a pending XHR, fetch, script or main-frame document request.
func (st *tabState) finishRequest(id network.RequestID) {
	st.mu.Lock()
	defer st.mu.Unlock()
	delete(st.pending, id)
	delete(st.pendingMainDoc, id)
}

// pendingCount returns the number of XHR, fetch, script and main-frame document requests still in flight.
func (st *tabState) pendingCount() int {
	st.mu.Lock()
	defer st.mu.Unlock()
	return len(st.pending)
}

// hasPendingMainDoc reports whether a main-frame document request is still in flight.
func (st *tabState) hasPendingMainDoc() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return len(st.pendingMainDoc) > 0
}

// setMainFrame records the frame id of the tab's main frame.
func (st *tabState) setMainFrame(frame cdp.FrameID) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.mainFrame = frame
}

// recordMainDocumentRequest stores the host of a document request of frame when frame is the main frame, and taints the
// render when that request is not on the site of origin. A document request of a sub-frame is ignored. An empty host is
// not stored.
func (st *tabState) recordMainDocumentRequest(id network.RequestID, frame cdp.FrameID, rawURL string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if frame != st.mainFrame {
		return
	}
	// A main-frame navigation in flight is pending work for the settle phase, like an XHR: a page that navigates
	// itself (a bot check that solved itself, a script redirect) is not settled until the new document has loaded.
	if st.pending == nil {
		st.pending = make(map[network.RequestID]struct{})
	}
	st.pending[id] = struct{}{}
	if st.pendingMainDoc == nil {
		st.pendingMainDoc = make(map[network.RequestID]struct{})
	}
	st.pendingMainDoc[id] = struct{}{}
	if host := hostOf(rawURL); host != "" {
		st.docHosts = append(st.docHosts, host)
	}
	st.taintIfOffSite(rawURL)
}

// taintIfOffSite sets the render-level taint when rawURL is not on the site of origin under sameSiteRequest. A URL that
// does not parse is off the site. The caller holds st.mu.
func (st *tabState) taintIfOffSite(rawURL string) {
	target, err := url.Parse(rawURL)
	if err != nil || !sameSiteRequest(st.origin, target) {
		st.tainted = true
	}
}

// documentHosts returns the hosts of every document request so far.
func (st *tabState) documentHosts() []string {
	st.mu.Lock()
	defer st.mu.Unlock()
	return append([]string(nil), st.docHosts...)
}

// recordDocumentError keeps the browser's error text of a failed document request.
func (st *tabState) recordDocumentError(text string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.docError = text
}

// failedDocumentText returns the error text of the last failed document request, or a generic text when none is known.
func (st *tabState) failedDocumentText() string {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.docError == "" {
		return "browser error page"
	}
	return st.docError
}

// recordCommit stores the loader of the document that a main-frame navigation committed, and taints the render when the
// committed document is not on the site of origin. A commit of a sub-frame is not stored. The tab's initial about:blank
// document never taints, because it is not a navigation off the site.
func (st *tabState) recordCommit(frame *cdp.Frame) {
	if frame == nil {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if frame.ID != st.mainFrame {
		return
	}
	st.committed = frame.LoaderID
	if frame.URL != aboutBlankURL {
		st.commits++
		st.taintIfOffSite(frame.URL)
	}
}

// commitCount returns the number of main-frame document commits so far.
func (st *tabState) commitCount() int {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.commits
}

// committedDocument returns the response of the document that the main frame committed last. It returns false when no
// document was committed, or when no response of that document was seen.
func (st *tabState) committedDocument() (docResponse, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.committed == "" {
		return docResponse{}, false
	}
	for i := len(st.docs) - 1; i >= 0; i-- {
		if st.docs[i].loader == st.committed {
			doc := st.docs[i]
			doc.headers = doc.headers.Clone()
			return doc, true
		}
	}
	return docResponse{}, false
}

// pauseRequest records a request that the tab paused, until an answer releases it.
func (st *tabState) pauseRequest(id fetch.RequestID) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.paused[id] = struct{}{}
}

// unpauseRequest forgets a paused request that an answer released.
func (st *tabState) unpauseRequest(id fetch.RequestID) {
	st.mu.Lock()
	defer st.mu.Unlock()
	delete(st.paused, id)
}

// pausedAction is the CDP answer continueRequest sends for a paused request.
type pausedAction uint8

const (
	pausedContinue pausedAction = iota
	pausedFail
	pausedEmptyCSS
)

// actionFor decides how the render answers a paused request: ad and analytics hosts fail; under BlockMedia (except
// screenshots) stylesheets receive an empty 200 text/css response so CSS preloaders resolve without a network fetch,
// while images, media, fonts and the favicon fail.
func (st *tabState) actionFor(e *fetch.EventRequestPaused) pausedAction {
	if hostMatchesSuffix(hostOf(e.Request.URL), DefaultBlockedHostSuffixes()) {
		return pausedFail
	}
	if !st.blockMedia || st.screenshot {
		return pausedContinue
	}
	if e.ResourceType == network.ResourceTypeStylesheet {
		return pausedEmptyCSS
	}
	if isMediaResource(e.ResourceType) || isFaviconRequest(e.Request.URL, e.ResourceType) {
		return pausedFail
	}
	return pausedContinue
}

// continueRequest answers a paused request. A request paused after the tab started to close fails so it is never
// released to its origin. Otherwise actionFor decides whether to fail it, fulfill a blocked stylesheet with an empty
// 200 CSS response, or continue it with headers (the header set that requestHeaders chose when the request was paused).
func (st *tabState) continueRequest(tabCtx context.Context, e *fetch.EventRequestPaused, headers []*fetch.HeaderEntry) {
	st.mu.Lock()
	closing := st.closing
	st.mu.Unlock()
	action := pausedFail
	if !closing {
		action = st.actionFor(e)
	}
	err := chromedp.Do(tabCtx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		switch action {
		case pausedFail:
			_, err := cdp.Call(ctx, t, fetch.FailRequest, fetch.FailRequestParams{
				RequestID:   e.RequestID,
				ErrorReason: network.ErrorReasonBlockedByClient,
			})
			return cdpErr(err)
		case pausedEmptyCSS:
			// security: the wildcard Access-Control-Allow-Origin is safe here. This response never leaves the headless tab:
			// it is an empty stylesheet made up in place of the blocked request, with no Access-Control-Allow-Credentials
			// and no data, so a cross-origin <link crossorigin> load succeeds instead of failing the page's CSS preloader.
			_, err := cdp.Call(ctx, t, fetch.FulfillRequest, fetch.FulfillRequestParams{
				RequestID:    e.RequestID,
				ResponseCode: http.StatusOK,
				ResponseHeaders: []*fetch.HeaderEntry{
					{Name: "Content-Type", Value: "text/css; charset=utf-8"},
					{Name: "Access-Control-Allow-Origin", Value: "*"},
				},
			})
			return cdpErr(err)
		default:
			_, err := cdp.Call(ctx, t, fetch.ContinueRequest, fetch.ContinueRequestParams{
				RequestID: e.RequestID,
				Headers:   headers,
			})
			return cdpErr(err)
		}
	}))
	if err != nil {
		st.logger.Debug("answer paused request", "err", err)
		return
	}
	st.unpauseRequest(e.RequestID)
}

// requestHeaders returns the headers that a paused request continues with: the request's own headers with the caller's
// headers merged in, when the request may carry them. Otherwise it returns nil, which keeps the request's own headers
// and adds none of the caller's.
func (st *tabState) requestHeaders(e *fetch.EventRequestPaused) []*fetch.HeaderEntry {
	if len(st.headers) == 0 || !st.admitsCallerHeaders(e) {
		return nil
	}
	return mergeHeaders(e.Request.Headers, st.headers)
}

// admitsCallerHeaders reports whether the paused request e may carry the caller headers. The request must be on the site
// of origin under sameSiteRequest, and the render must not be tainted: a main-frame document of the render has left the
// site, and then no request of the tab is admitted. Otherwise a redirect chain that sends any request off the site is
// marked by network id, and no request of a marked chain is admitted, even one that returns to the site. A request
// without a network id cannot be chained, so it is judged alone.
func (st *tabState) admitsCallerHeaders(e *fetch.EventRequestPaused) bool {
	target, err := url.Parse(e.Request.URL)
	onSite := err == nil && sameSiteRequest(st.origin, target)
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.tainted {
		return false
	}
	if e.NetworkID == "" {
		return onSite
	}
	if !onSite {
		st.leftSite[e.NetworkID] = struct{}{}
	}
	_, left := st.leftSite[e.NetworkID]
	return onSite && !left
}

// closeTab revokes the render's proxy credential, so that no request of the tab can authenticate from now on. Then it
// stops loading and fails every request that is still paused, so that none is released to its origin when the tab
// closes. The CDP cleanup is skipped when tabCtx is already done (the render timed out or was cancelled): its commands
// cannot complete, and chromedp closes the target anyway.
func (st *tabState) closeTab(tabCtx context.Context) {
	st.revoke()
	st.mu.Lock()
	st.closing = true
	ids := make([]fetch.RequestID, 0, len(st.paused))
	for id := range st.paused {
		ids = append(ids, id)
	}
	st.paused = make(map[fetch.RequestID]struct{})
	st.mu.Unlock()
	if tabCtx.Err() != nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(tabCtx), cleanupTimeout)
	defer cancel()
	err := chromedp.Do(ctx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		if _, err := cdp.Call(ctx, t, page.StopLoading, cdp.Empty{}); err != nil {
			st.logger.Debug("stop tab loading", "err", err)
		}
		for _, id := range ids {
			if _, err := cdp.Call(ctx, t, fetch.FailRequest, fetch.FailRequestParams{
				RequestID:   id,
				ErrorReason: network.ErrorReasonBlockedByClient,
			}); err != nil {
				st.logger.Debug("fail paused request at close", "err", err)
			}
		}
		return nil
	}))
	if err != nil {
		st.logger.Debug("close tab", "err", err)
	}
}

// answerAuth supplies the proxy credentials to a proxy challenge and cancels every origin challenge. The proxy password
// therefore never reaches an origin server, and the origin's 401 or 407 page is shown.
func (st *tabState) answerAuth(tabCtx context.Context, e *fetch.EventAuthRequired) {
	response := &fetch.AuthChallengeResponse{Response: fetch.AuthChallengeResponseResponseCancelAuth}
	if e.AuthChallenge != nil && e.AuthChallenge.Source == fetch.AuthChallengeSourceProxy {
		response = &fetch.AuthChallengeResponse{
			Response: fetch.AuthChallengeResponseResponseProvideCredentials,
			Username: st.proxyUser,
			Password: st.proxyPass,
		}
	}
	if err := st.continueAuth(tabCtx, fetch.ContinueWithAuthParams{
		RequestID:             e.RequestID,
		AuthChallengeResponse: response,
	}); err != nil {
		st.logger.Debug("answer auth challenge", "err", err)
	}
}

// sendContinueWithAuth answers one authentication challenge over CDP on the tab of ctx.
func sendContinueWithAuth(ctx context.Context, params fetch.ContinueWithAuthParams) error {
	return chromedp.Do(ctx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		_, err := cdp.Call(ctx, t, fetch.ContinueWithAuth, params)
		return cdpErr(err)
	}))
}

// Render loads req in one fresh incognito browser context and one tab. Both are disposed before Render returns,
// on success, failure, timeout and cancellation alike. chromedp contexts must derive from the browser root, so the
// tab context is not derived from ctx; ctx cancels it through context.AfterFunc.
//
//nolint:contextcheck // see the comment above.
func (b *chromeBrowser) Render(ctx context.Context, req RenderRequest) (*RenderResult, error) {
	started := time.Now()
	runCtx, runCancel := context.WithCancel(b.rootCtx)
	defer runCancel()
	stopCaller := context.AfterFunc(ctx, runCancel)
	defer stopCaller()

	origin, err := url.Parse(req.URL)
	if err != nil {
		return nil, rcerr.New(rcerr.CodeInvalidURL, "URL does not parse")
	}
	cookies, err := cookieParams(origin, req.Headers)
	if err != nil {
		return nil, err
	}

	// The credential authenticates this render's tab at the proxy. closeTab revokes it first; this defer covers the
	// failures before the tab exists, and a second revoke is a no-op.
	proxyUser, proxyPass, revokeProxy := b.proxy.NewCredential()
	defer revokeProxy()

	var browserContextID cdp.BrowserContextID
	if err := chromedp.Do(runCtx, chromedp.Func(func(ctx context.Context, _ *chromedp.Target) error {
		res, err := cdp.Call(ctx, chromedp.FromContext(ctx).Browser, target.CreateBrowserContext, target.CreateBrowserContextParams{})
		browserContextID = res.BrowserContextID
		return cdpErr(err)
	})); err != nil {
		return nil, renderFailure(ctx, b.rootCtx, err, "create browser context")
	}
	defer b.disposeBrowserContext(browserContextID)

	tabCtx, tabCancel := chromedp.NewContext(runCtx, chromedp.WithExistingBrowserContext(browserContextID))
	defer tabCancel()

	st := &tabState{
		logger:         b.logger,
		proxyUser:      proxyUser,
		proxyPass:      proxyPass,
		revoke:         revokeProxy,
		blockMedia:     req.BlockMedia,
		screenshot:     req.Screenshot,
		origin:         origin,
		headers:        withoutCookie(req.Headers),
		continueAuth:   sendContinueWithAuth,
		domContent:     make(chan struct{}),
		pending:        make(map[network.RequestID]struct{}),
		pendingMainDoc: make(map[network.RequestID]struct{}),
		paused:         make(map[fetch.RequestID]struct{}),
		leftSite:       make(map[network.RequestID]struct{}),
		docHosts:       []string{asciiHost(origin.Hostname())},
	}
	if err := chromedp.Listen(tabCtx, st.handle(tabCtx)); err != nil {
		return nil, renderFailure(ctx, b.rootCtx, err, "open tab")
	}
	// Deferred after tabCancel, so it runs first: the paused requests are failed while the tab is still open.
	defer st.closeTab(tabCtx)
	mainFrame, err := b.setupTab(tabCtx, req, cookies)
	if err != nil {
		return nil, renderFailure(ctx, b.rootCtx, err, "set up tab")
	}
	st.setMainFrame(mainFrame)

	var nav page.NavigateResult
	if err := chromedp.Do(tabCtx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		res, err := cdp.Call(ctx, t, page.Navigate, page.NavigateParams{URL: req.URL})
		nav = res
		return cdpErr(err)
	})); err != nil {
		return nil, b.navigationFailure(ctx, err, st, started)
	}
	if nav.ErrorText != "" {
		return nil, b.navigationFailure(ctx, errors.New(nav.ErrorText), st, started)
	}

	select {
	case <-st.domContent:
	case <-tabCtx.Done():
		return nil, renderFailure(ctx, b.rootCtx, tabCtx.Err(), "wait for DOMContentLoaded")
	}
	if err := b.settle(tabCtx, st, req.WaitFor); err != nil {
		return nil, renderFailure(ctx, b.rootCtx, err, "settle page")
	}

	snap, step, err := captureWithRetry(
		tabCtx,
		st,
		func(ctx context.Context) error { return b.settle(ctx, st, req.WaitFor) },
		b.capturePage,
	)
	if err != nil {
		if host, code, ok := b.blocks.since(st.documentHosts(), started); ok {
			doc, hasDoc := st.committedDocument()
			if blockFailsRender(code, "", doc, hasDoc) {
				return nil, blockedError(host, code)
			}
		}
		return nil, renderFailure(ctx, b.rootCtx, err, step)
	}
	doc, hasDoc := st.committedDocument()
	if host, code, ok := b.blocks.since(st.documentHosts(), started); ok && blockFailsRender(code, snap.URL, doc, hasDoc) {
		return nil, blockedError(host, code)
	}
	if isErrorPage(snap.URL) {
		return nil, rcerr.New(rcerr.CodeFetchFailed, "navigation failed: "+st.failedDocumentText())
	}

	result, err := renderResultFromSnapshot(snap, doc, hasDoc)
	if err != nil {
		return nil, err
	}
	if err := attachScreenshot(tabCtx, result, req, fullPageScreenshot, func(ctx context.Context) ([]byte, error) {
		return chromedp.Run(ctx, chromedp.CaptureScreenshot())
	}); err != nil {
		return nil, renderFailure(ctx, b.rootCtx, err, "capture screenshot")
	}
	return result, nil
}

// renderResultFromSnapshot builds a RenderResult from one atomic page snapshot and the committed document metadata.
// It fails with UPSTREAM_TIMEOUT when the snapshot has no body.
func renderResultFromSnapshot(snap capturedPage, doc docResponse, hasDoc bool) (*RenderResult, error) {
	if !snap.HasBody {
		// The main frame had parsed only the head of its document (a navigation that started late, or a parser-blocking
		// script that never finished): there is no page to return.
		return nil, rcerr.New(rcerr.CodeUpstreamTimeout, "the page had not loaded its body when the settle time ran out")
	}
	result := &RenderResult{
		FinalURL:  snap.URL,
		HTML:      snap.HTML,
		Title:     snap.Title,
		Truncated: snap.Truncated,
	}
	if hasDoc {
		result.StatusCode = int(doc.status)
		result.ContentType = doc.contentType
		result.Headers = doc.headers.Clone()
	}
	if snap.Loading {
		result.Warnings = append(result.Warnings, stillLoadingWarning)
	}
	return result, nil
}

// attachScreenshot populates result.Screenshot for req and appends any screenshot warnings to result.Warnings without
// overwriting earlier render warnings such as stillLoadingWarning.
func attachScreenshot(
	tabCtx context.Context,
	result *RenderResult,
	req RenderRequest,
	takeFullPage func(context.Context, float64) ([]byte, []string, error),
	takeViewport func(context.Context) ([]byte, error),
) error {
	if !req.Screenshot {
		return nil
	}
	if req.ScreenshotFullPage {
		png, shotWarnings, err := takeFullPage(tabCtx, deviceScale(req.Mobile))
		if err != nil {
			return err
		}
		result.Screenshot = png
		result.Warnings = append(result.Warnings, shotWarnings...)
		return nil
	}
	png, err := takeViewport(tabCtx)
	if err != nil {
		return err
	}
	result.Screenshot = png
	return nil
}

// setupTab enables the domains the render needs and applies the request's emulation. It returns the frame id of the
// tab's main frame, which is read before the navigation starts so that the first document request can be attributed.
// The caller's Cookie header is set as cookies before the navigation starts. The other caller headers are not set here:
// they are merged into the requests that stay on the site of the URL, when those requests are paused.
func (b *chromeBrowser) setupTab(tabCtx context.Context, req RenderRequest, cookies []*network.CookieParam) (cdp.FrameID, error) {
	var mainFrame cdp.FrameID
	err := chromedp.Do(tabCtx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		if _, err := cdp.Call(ctx, t, page.Enable, page.EnableParams{}); err != nil {
			return cdpErr(err)
		}
		tree, err := cdp.Call(ctx, t, page.GetFrameTree, cdp.Empty{})
		if err != nil {
			return cdpErr(err)
		}
		if tree.FrameTree == nil || tree.FrameTree.Frame == nil {
			return errors.New("cdp: page has no main frame")
		}
		mainFrame = tree.FrameTree.Frame.ID
		if _, err := cdp.Call(ctx, t, network.Enable, network.EnableParams{}); err != nil {
			return cdpErr(err)
		}
		if len(cookies) > 0 {
			if _, err := cdp.Call(ctx, t, network.SetCookies, network.SetCookiesParams{Cookies: cookies}); err != nil {
				return cdpErr(err)
			}
		}
		if _, err := cdp.Call(ctx, t, fetch.Enable, fetch.EnableParams{
			Patterns:           []*fetch.RequestPattern{{URLPattern: "*", RequestStage: fetch.RequestStageRequest}},
			HandleAuthRequests: ptr(true),
		}); err != nil {
			return cdpErr(err)
		}
		if _, err := cdp.Call(ctx, t, emulation.SetUserAgentOverride, emulation.SetUserAgentOverrideParams{
			UserAgent:         b.userAgent,
			AcceptLanguage:    acceptLanguage,
			UserAgentMetadata: b.userAgentMetadata,
		}); err != nil {
			return cdpErr(err)
		}
		if req.Mobile {
			if _, err := cdp.Call(ctx, t, emulation.SetDeviceMetricsOverride, emulation.SetDeviceMetricsOverrideParams{
				Width:             mobileWidth,
				Height:            mobileHeight,
				DeviceScaleFactor: mobileScale,
				Mobile:            true,
			}); err != nil {
				return cdpErr(err)
			}
			if _, err := cdp.Call(ctx, t, emulation.SetTouchEmulationEnabled, emulation.SetTouchEmulationEnabledParams{Enabled: true}); err != nil {
				return cdpErr(err)
			}
		}
		return nil
	}))
	return mainFrame, err
}

// settleConfig holds the timing bounds of settlePage. Production uses defaultSettleConfig; tests shorten them.
type settleConfig struct {
	poll       time.Duration
	stable     time.Duration
	cap        time.Duration
	extensions int
}

var defaultSettleConfig = settleConfig{
	poll:       settlePoll,
	stable:     settleStable,
	cap:        settleCap,
	extensions: settleExtensions,
}

// settle waits until no XHR, fetch, script or main-frame navigation is pending, the document is no longer being
// parsed, and the body text has stayed the same for settleStable, then waits waitFor more. The settle phase stops after
// settleCap; the cap restarts up to settleExtensions times when the main frame committed a new document during it, is
// still parsing one, or has a main-frame document request in flight. The caller's context ends it earlier.
func (b *chromeBrowser) settle(tabCtx context.Context, st *tabState, waitFor time.Duration) error {
	return settlePage(tabCtx, st, waitFor, defaultSettleConfig, func(ctx context.Context) (int, error) {
		return chromedp.Run(ctx, chromedp.Evaluate[int](bodyTextLengthScript))
	})
}

// settlePage implements settle with injectable timing and text-length evaluation so unit tests can exercise
// mid-navigation evaluation errors and cap extensions deterministically.
func settlePage(
	tabCtx context.Context,
	st *tabState,
	waitFor time.Duration,
	cfg settleConfig,
	evalLength func(context.Context) (int, error),
) error {
	capTimer := time.NewTimer(cfg.cap)
	defer capTimer.Stop()
	poll := time.NewTicker(cfg.poll)
	defer poll.Stop()

	lastLength := -2
	stableSince := time.Now()
	commits := st.commitCount()
	extensions := 0
settle:
	for {
		length, err := evalLength(tabCtx)
		loading := false
		if err != nil {
			if tabCtx.Err() != nil {
				return tabCtx.Err()
			}
			// A mid-navigation Evaluate error (e.g. "Execution context was destroyed") means the tab is
			// transitioning documents. Treat it as loading and reset stability so settle never exits early.
			loading = true
			lastLength = -2
			stableSince = time.Now()
		} else {
			if length != lastLength {
				lastLength = length
				stableSince = time.Now()
			}
			loading = length < 0
		}
		if !loading && st.pendingCount() == 0 && time.Since(stableSince) >= cfg.stable {
			break
		}
		select {
		case <-tabCtx.Done():
			return tabCtx.Err()
		case <-capTimer.C:
			// The cap restarts only for a page that is changing documents: a new main-frame commit, a document
			// still being parsed, or a main-frame document request still in flight. A page that keeps polling in
			// the background settles at the first cap as before.
			now := st.commitCount()
			if extensions == cfg.extensions || (now == commits && !loading && !st.hasPendingMainDoc()) {
				break settle
			}
			extensions++
			commits = now
			capTimer.Reset(cfg.cap)
		case <-poll.C:
		}
	}

	if waitFor > 0 {
		wait := time.NewTimer(waitFor)
		defer wait.Stop()
		select {
		case <-tabCtx.Done():
			return tabCtx.Err()
		case <-wait.C:
		}
	}
	return nil
}

// navigationFailure maps a failed or refused top-level navigation to its error. A refusal recorded by the SSRF guard for
// any host the tab requested wins over the browser's own error text.
func (b *chromeBrowser) navigationFailure(ctx context.Context, err error, st *tabState, started time.Time) error {
	if host, code, ok := b.blocks.since(st.documentHosts(), started); ok {
		return blockedError(host, code)
	}
	return renderFailure(ctx, b.rootCtx, fmt.Errorf("navigate: %w", err), "navigation")
}

// disposeBrowserContext removes a browser context after the render. It runs on the browser's root context, not on the
// render context, which may already be done, and it is bounded by disposeTimeout. A stopped browser ends it at once.
func (b *chromeBrowser) disposeBrowserContext(id cdp.BrowserContextID) {
	ctx, cancel := context.WithTimeout(b.rootCtx, disposeTimeout)
	defer cancel()
	if _, err := cdp.Call(ctx, b.browser, target.DisposeBrowserContext, target.DisposeBrowserContextParams{BrowserContextID: id}); err != nil {
		b.logger.Warn("dispose browser context", "err", err)
	}
}

// blockedError reports a proxy record for host that fails a top-level navigation: a refusal of the SSRF guard, or a
// connection the proxy could not make.
func blockedError(host string, code rcerr.Code) error {
	if code == rcerr.CodeFetchFailed {
		return rcerr.New(code, fmt.Sprintf("navigation to %s failed: could not connect", host))
	}
	return rcerr.New(code, fmt.Sprintf("navigation to %s was refused by the browser proxy", host))
}

// blockFailsRender reports whether a proxy block record for a document host should fail a render after settle.
// Security and egress refusals always fail closed. A dial failure (FETCH_FAILED) only fails the render when the main
// frame did not commit a normal document (browser error page, no committed response, or the proxy's 502 error reply),
// so a failed subresource dial to the same host cannot abort a page that already committed.
func blockFailsRender(code rcerr.Code, finalURL string, doc docResponse, hasDoc bool) bool {
	if code != rcerr.CodeFetchFailed {
		return true
	}
	return isErrorPage(finalURL) || !hasDoc || doc.status == http.StatusBadGateway
}

// isErrorPage reports whether a final URL is the browser's own error page, which a failed navigation leaves in the tab.
func isErrorPage(finalURL string) bool {
	u, err := url.Parse(finalURL)
	return err == nil && u.Scheme == chromeErrorScheme
}

// renderFailure maps an error of a render step. A finished caller context wins: a deadline becomes
// UPSTREAM_TIMEOUT and a cancellation returns the context error. A stopped browser becomes FETCH_FAILED.
func renderFailure(ctx, rootCtx context.Context, err error, step string) error {
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return rcerr.Wrap(rcerr.CodeUpstreamTimeout, "render deadline exceeded", err)
	case ctx.Err() != nil:
		return ctx.Err()
	case rootCtx.Err() != nil:
		return rcerr.Wrap(rcerr.CodeFetchFailed, "browser stopped", err)
	}
	return rcerr.Wrap(rcerr.CodeFetchFailed, step+" failed", err)
}

// cdpErr wraps a CDP command error with the "cdp" prefix. It returns nil when err is nil.
func cdpErr(err error) error {
	if err != nil {
		return fmt.Errorf("cdp: %w", err)
	}
	return nil
}

// aboutBlankURL is the URL of the tab's initial document, which Chromium commits before the first navigation.
const aboutBlankURL = "about:blank"

// hostOf returns the host name of a URL in the ASCII form that the browser puts on the wire, or "" when the URL does not
// parse.
func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return asciiHost(u.Hostname())
}

// isMediaResource reports whether a resource type is an image, media file or font.
func isMediaResource(t network.ResourceType) bool {
	switch t {
	case network.ResourceTypeImage, network.ResourceTypeMedia, network.ResourceTypeFont:
		return true
	}
	return false
}

// isFaviconRequest reports whether a request is the browser's automatic fetch of /favicon.ico. Chromium sends it with
// the Other resource type, so the media rule does not match it.
func isFaviconRequest(rawURL string, t network.ResourceType) bool {
	u, err := url.Parse(rawURL)
	return err == nil && t == network.ResourceTypeOther && u.Path == "/favicon.ico"
}

// contentTypeOf returns the Content-Type header of a response, or the browser's MIME type when it has none.
func contentTypeOf(resp *network.Response) string {
	for k, v := range resp.Headers {
		if s, ok := v.(string); ok && strings.EqualFold(k, "Content-Type") {
			return s
		}
	}
	return resp.MimeType
}

// responseHeadersOf converts CDP network.Headers into a canonicalized http.Header copy. CDP joins repeated response
// headers with "\n"; each line is added individually via http.Header.Add. Slice values are expanded the same way.
// Empty keys, HTTP/2 pseudo-headers (":status", etc.), and nil values are skipped.
func responseHeadersOf(raw network.Headers) http.Header {
	if len(raw) == 0 {
		return nil
	}
	out := make(http.Header, len(raw))
	for _, k := range slices.Sorted(maps.Keys(raw)) {
		if strings.TrimSpace(k) == "" || strings.HasPrefix(k, ":") {
			continue
		}
		addCDPHeaderValue(out, k, raw[k])
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// addCDPHeaderValue appends one CDP header entry value (string, string slice, any slice, or scalar) to dst.
func addCDPHeaderValue(dst http.Header, name string, val any) {
	switch v := val.(type) {
	case nil:
		return
	case string:
		addCDPHeaderString(dst, name, v)
	case []string:
		for _, item := range v {
			addCDPHeaderString(dst, name, item)
		}
	case []any:
		for _, item := range v {
			if item == nil {
				continue
			}
			if s, ok := item.(string); ok {
				addCDPHeaderString(dst, name, s)
			} else {
				addCDPHeaderString(dst, name, fmt.Sprint(item))
			}
		}
	default:
		addCDPHeaderString(dst, name, fmt.Sprint(v))
	}
}

// addCDPHeaderString splits a CDP header string on "\n" (stripping any trailing "\r") and adds each value to dst.
func addCDPHeaderString(dst http.Header, name, value string) {
	for line := range strings.SplitSeq(value, "\n") {
		dst.Add(name, strings.TrimSuffix(line, "\r"))
	}
}

// ptr returns a pointer to a copy of v.
func ptr[T any](v T) *T {
	return &v
}
