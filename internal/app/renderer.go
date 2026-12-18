package app

import (
	"context"

	"github.com/webtile-oss/scrape/internal/browser"
	"github.com/webtile-oss/scrape/internal/pipeline"
)

// browserPool is the part of *browser.Pool that the renderer adapter delegates to.
type browserPool interface {
	Render(ctx context.Context, req browser.RenderRequest) (*browser.RenderResult, error)
	Start(ctx context.Context) error
	Available() error
	Running() bool
}

// poolRenderer implements pipeline.Renderer over a browser pool. The pipeline and the browser package define their
// render types separately, so the adapter converts between them field by field.
type poolRenderer struct {
	pool browserPool
}

// Render converts req to a browser.RenderRequest, renders it, and converts the result back.
func (r *poolRenderer) Render(ctx context.Context, req pipeline.RenderRequest) (*pipeline.RenderResult, error) {
	res, err := r.pool.Render(ctx, browser.RenderRequest{
		URL:                req.URL,
		Headers:            req.Headers,
		Timeout:            req.Timeout,
		WaitFor:            req.WaitFor,
		Mobile:             req.Mobile,
		Screenshot:         req.Screenshot,
		ScreenshotFullPage: req.ScreenshotFullPage,
		BlockMedia:         req.BlockMedia,
	})
	if err != nil {
		return nil, err
	}
	return &pipeline.RenderResult{
		FinalURL:    res.FinalURL,
		StatusCode:  res.StatusCode,
		ContentType: res.ContentType,
		Headers:     res.Headers,
		HTML:        res.HTML,
		Title:       res.Title,
		Screenshot:  res.Screenshot,
		Truncated:   res.Truncated,
		Warnings:    res.Warnings,
	}, nil
}

// CheckHeaders returns the error that the browser refuses rawURL and headers with, before any render. It performs no I/O.
func (r *poolRenderer) CheckHeaders(rawURL string, headers map[string]string) error {
	return browser.CheckHeaders(rawURL, headers)
}

// Start makes sure the pool has a browser process running.
func (r *poolRenderer) Start(ctx context.Context) error {
	return r.pool.Start(ctx)
}

// Available reports whether the pool can launch a browser.
func (r *poolRenderer) Available() error {
	return r.pool.Available()
}

// Running reports whether the pool has a browser process up.
func (r *poolRenderer) Running() bool {
	return r.pool.Running()
}
