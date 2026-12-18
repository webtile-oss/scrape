package pipeline

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/webtile-oss/scrape/internal/rcerr"
)

// Renderer renders pages in a headless browser for the Tier 2 path.
//
// The browser pool in internal/browser satisfies Renderer through an adapter in the app layer, which converts
// RenderRequest and RenderResult to and from the browser package types. This package does not import
// internal/browser, so it compiles and tests without a Chromium binary.
type Renderer interface {
	// Render loads req.URL in one browser tab and returns the rendered document.
	Render(ctx context.Context, req RenderRequest) (*RenderResult, error)
	// Available returns nil when a browser binary can be launched and an error otherwise.
	Available() error
	// Running reports whether a browser process is running right now.
	Running() bool
}

// Starter is an optional interface of a Renderer. Start makes sure a browser process is running, launching one when none is
// up, without loading a page. Escalation calls it before it releases the Tier 1 body, so that a launch failure can still
// return the Tier 1 page. A Renderer without this method is started by Render alone.
type Starter interface {
	Start(ctx context.Context) error
}

// HeaderChecker is an optional interface of a Renderer. CheckHeaders returns the error that Render would return for
// rawURL and headers before it uses a browser, so that a request which must use the browser is refused before any
// fetch. A Renderer without this method is not checked.
type HeaderChecker interface {
	CheckHeaders(rawURL string, headers map[string]string) error
}

// browserHeaderError returns the error that the renderer raises for the caller headers of target, or nil when the
// renderer is not a HeaderChecker.
func (p *Pipeline) browserHeaderError(target *url.URL, headers map[string]string) error {
	checker, ok := p.renderer.(HeaderChecker)
	if !ok {
		return nil
	}
	return checker.CheckHeaders(target.String(), headers)
}

// codeFreeMessage returns the message of err without its code, so that a warning can state the reason in prose.
func codeFreeMessage(err error) string {
	var rc *rcerr.Error
	if errors.As(err, &rc) {
		return rc.Message
	}
	return err.Error()
}

// RenderRequest describes one browser render.
type RenderRequest struct {
	// URL is the absolute address to load.
	URL string
	// Headers are the caller headers of the render. Except for Cookie, they reach only the requests that are same-site
	// with URL, and they stop once a redirect chain has left the site. Cookie becomes host-only browser cookies of the
	// requested host. The browser refuses Host, Connection, Content-Length, Transfer-Encoding, Upgrade, Keep-Alive, TE,
	// Trailer and Proxy-* headers, non-ASCII bytes and duplicate names: a forced browser request is then INVALID_REQUEST,
	// and an automatic escalation falls back to the Tier 1 content with a warning.
	Headers map[string]string
	// Timeout bounds the whole render.
	Timeout time.Duration
	// WaitFor is the extra wait after the page settles. Zero means no extra wait.
	WaitFor time.Duration
	// Mobile selects the mobile viewport.
	Mobile bool
	// Screenshot requests a PNG screenshot of the page.
	Screenshot bool
	// ScreenshotFullPage captures the whole page instead of the viewport. It requires Screenshot.
	ScreenshotFullPage bool
	// BlockMedia blocks image, media, font, and stylesheet requests.
	BlockMedia bool
}

// RenderResult is the document a browser render produced.
type RenderResult struct {
	// FinalURL is the address of the page after redirects.
	FinalURL string
	// StatusCode is the HTTP status of the main navigation.
	StatusCode int
	// ContentType is the media type of the main navigation response.
	ContentType string
	// Headers holds the HTTP response headers of the committed main document.
	Headers http.Header
	// HTML is the serialized DOM after the page settled.
	HTML string
	// Title is the document title.
	Title string
	// Screenshot holds PNG bytes when a screenshot was requested, and is empty otherwise.
	Screenshot []byte
	// Truncated reports that HTML is only the start of the serialized document, cut at the browser's capture size cap.
	Truncated bool
	// Warnings are non-fatal conditions of the render, such as a full-page screenshot that was clipped.
	Warnings []string
}
