package browser

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
)

const (
	// maxScreenshotCSSHeight caps a full-page capture at this many CSS pixels of height.
	maxScreenshotCSSHeight = 16384
	// maxScreenshotDevicePixels caps a full-page capture at this many device pixels: width x height x scale squared.
	maxScreenshotDevicePixels = 12000000
	// maxScreenshotBytes caps the encoded PNG of a full-page capture. A larger PNG is dropped.
	maxScreenshotBytes = 24 << 20
)

// screenshotCapture captures PNG bytes of a tab. A nil clip captures the viewport. A non-nil clip captures that
// rectangle of the page at scale 1, including the part beyond the viewport.
type screenshotCapture func(ctx context.Context, clip *page.Viewport) ([]byte, error)

// fullPageClip returns the clip of a full-page capture of a page width x height CSS pixels, rendered at device scale
// scale. The clip is the page reduced to maxScreenshotCSSHeight rows and to maxScreenshotDevicePixels device pixels.
// When the page is wider than the device-pixel budget allows, the clip is narrowed too. The bool reports whether the
// clip is smaller than the page.
func fullPageClip(width, height, scale float64) (page.Viewport, bool) {
	fullWidth := max(math.Floor(width), 1)
	fullHeight := max(math.Floor(height), 1)
	area := math.Floor(maxScreenshotDevicePixels / (scale * scale))
	w := min(fullWidth, area)
	h := min(fullHeight, maxScreenshotCSSHeight, math.Floor(area/w))
	return page.Viewport{Width: w, Height: h, Scale: 1}, w < fullWidth || h < fullHeight
}

// captureFullPage captures the whole page of width x height CSS pixels at device scale scale through capture. The
// clip follows fullPageClip, and a clipped capture adds a warning. A PNG larger than maxScreenshotBytes is dropped
// with a warning, and the returned bytes are then nil.
func captureFullPage(ctx context.Context, width, height, scale float64, capture screenshotCapture) ([]byte, []string, error) {
	clip, clipped := fullPageClip(width, height, scale)
	png, err := capture(ctx, &clip)
	if err != nil {
		return nil, nil, err
	}
	var warnings []string
	if clipped {
		warnings = append(warnings, fmt.Sprintf("screenshot clipped to %.0fx%.0f CSS px", clip.Width, clip.Height))
	}
	if len(png) > maxScreenshotBytes {
		return nil, append(warnings, "screenshot exceeds 24 MiB and was omitted"), nil
	}
	return png, warnings, nil
}

// fullPageScreenshot captures the whole page of the tab under the screenshot caps. The page size comes from
// Page.getLayoutMetrics. scale is the device scale factor the tab renders at.
func fullPageScreenshot(tabCtx context.Context, scale float64) ([]byte, []string, error) {
	var width, height float64
	err := chromedp.Do(tabCtx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		metrics, err := cdp.Call(ctx, t, page.GetLayoutMetrics, cdp.Empty{})
		if err != nil {
			return cdpErr(err)
		}
		if metrics.CSSContentSize == nil {
			return errors.New("layout metrics have no content size")
		}
		width = metrics.CSSContentSize.Width
		height = metrics.CSSContentSize.Height
		return nil
	}))
	if err != nil {
		return nil, nil, err
	}
	return captureFullPage(tabCtx, width, height, scale, captureTabPNG)
}

// captureTabPNG captures a PNG of the tab through Page.captureScreenshot. It reaches past the viewport, so a clip may
// cover the whole scrollable page.
func captureTabPNG(ctx context.Context, clip *page.Viewport) ([]byte, error) {
	var data []byte
	err := chromedp.Do(ctx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		res, err := cdp.Call(ctx, t, page.CaptureScreenshot, page.CaptureScreenshotParams{
			Format:                page.CaptureScreenshotFormatPng,
			Clip:                  clip,
			FromSurface:           ptr(true),
			CaptureBeyondViewport: ptr(true),
		})
		if err != nil {
			return cdpErr(err)
		}
		data = res.Data
		return nil
	}))
	if err != nil {
		return nil, err
	}
	return data, nil
}

// deviceScale returns the device scale factor of a render: the mobile viewport's scale, or 1.
func deviceScale(mobile bool) float64 {
	if mobile {
		return mobileScale
	}
	return 1
}
