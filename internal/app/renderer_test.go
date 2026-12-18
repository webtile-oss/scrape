package app

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/webtile-oss/scrape/internal/browser"
	"github.com/webtile-oss/scrape/internal/pipeline"
	"github.com/webtile-oss/scrape/internal/rcerr"
)

// fakeBrowserPool records the request of the last Render call and answers with a fixed result.
type fakeBrowserPool struct {
	got     browser.RenderRequest
	result  *browser.RenderResult
	err     error
	avail   error
	running bool
}

func (f *fakeBrowserPool) Render(_ context.Context, req browser.RenderRequest) (*browser.RenderResult, error) {
	f.got = req
	return f.result, f.err
}

func (f *fakeBrowserPool) Start(context.Context) error {
	return nil
}

func (f *fakeBrowserPool) Available() error {
	return f.avail
}

func (f *fakeBrowserPool) Running() bool {
	return f.running
}

// TestPoolRendererConvertsEveryField checks that a render request reaches the pool with every field set, and that every
// field of the pool's result reaches the pipeline.
func TestPoolRendererConvertsEveryField(t *testing.T) {
	t.Parallel()

	in := pipeline.RenderRequest{
		URL:                "https://example.com/page",
		Headers:            map[string]string{"X-Test": "value"},
		Timeout:            7 * time.Second,
		WaitFor:            250 * time.Millisecond,
		Mobile:             true,
		Screenshot:         true,
		ScreenshotFullPage: true,
		BlockMedia:         true,
	}
	wantReq := browser.RenderRequest{
		URL:                "https://example.com/page",
		Headers:            map[string]string{"X-Test": "value"},
		Timeout:            7 * time.Second,
		WaitFor:            250 * time.Millisecond,
		Mobile:             true,
		Screenshot:         true,
		ScreenshotFullPage: true,
		BlockMedia:         true,
	}
	headers := http.Header{"Retry-After": {"15"}, "X-Datadome": {"protected"}}
	pool := &fakeBrowserPool{result: &browser.RenderResult{
		FinalURL:    "https://example.com/final",
		StatusCode:  203,
		ContentType: "text/html; charset=utf-8",
		Headers:     headers,
		HTML:        "<html>body</html>",
		Title:       "Title",
		Screenshot:  []byte("png"),
		Truncated:   true,
		Warnings:    []string{"screenshot clipped to 800x600 CSS px"},
	}}
	r := &poolRenderer{pool: pool}

	got, err := r.Render(context.Background(), in)
	if err != nil {
		t.Fatalf("Render() error = %v", err)
	}
	if !reflect.DeepEqual(pool.got, wantReq) {
		t.Fatalf("pool request = %+v, want %+v", pool.got, wantReq)
	}
	want := &pipeline.RenderResult{
		FinalURL:    "https://example.com/final",
		StatusCode:  203,
		ContentType: "text/html; charset=utf-8",
		Headers:     headers,
		HTML:        "<html>body</html>",
		Title:       "Title",
		Screenshot:  []byte("png"),
		Truncated:   true,
		Warnings:    []string{"screenshot clipped to 800x600 CSS px"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Render() = %+v, want %+v", got, want)
	}
}

// TestPoolRendererPassesErrorsAndDelegates checks that a render error is returned unchanged and that Available and
// Running report the pool's answers.
func TestPoolRendererPassesErrorsAndDelegates(t *testing.T) {
	t.Parallel()

	boom := errors.New("render failed")
	availErr := errors.New("no binary")
	pool := &fakeBrowserPool{err: boom, avail: availErr, running: true}
	r := &poolRenderer{pool: pool}

	if _, err := r.Render(context.Background(), pipeline.RenderRequest{URL: "https://example.com"}); !errors.Is(err, boom) {
		t.Fatalf("Render() error = %v, want %v", err, boom)
	}
	if err := r.Available(); !errors.Is(err, availErr) {
		t.Fatalf("Available() error = %v, want %v", err, availErr)
	}
	if !r.Running() {
		t.Fatal("Running() = false, want the pool's true")
	}
}

// TestPoolRendererCheckHeadersReportsTheBrowserRefusal checks that the adapter answers a header check with the browser's
// own error, without calling the pool.
func TestPoolRendererCheckHeadersReportsTheBrowserRefusal(t *testing.T) {
	t.Parallel()

	pool := &fakeBrowserPool{}
	r := &poolRenderer{pool: pool}
	const rawURL = "https://example.com/page"

	refused := map[string]string{"Proxy-Foo": "SECRET-proxy-value"}
	err := r.CheckHeaders(rawURL, refused)
	if code, _ := rcerr.CodeOf(err); code != rcerr.CodeInvalidRequest {
		t.Fatalf("CheckHeaders() error = %v, want INVALID_REQUEST", err)
	}
	if want := browser.CheckHeaders(rawURL, refused); want == nil || err.Error() != want.Error() {
		t.Fatalf("CheckHeaders() error = %v, want the browser's %v", err, want)
	}
	if strings.Contains(err.Error(), "SECRET-proxy-value") {
		t.Fatalf("error %q contains a header value", err)
	}
	if pool.got.URL != "" {
		t.Fatalf("pool received a render for %q, want no render", pool.got.URL)
	}

	if err := r.CheckHeaders(rawURL, map[string]string{"X-Api-Key": "k"}); err != nil {
		t.Fatalf("CheckHeaders(valid headers) error = %v, want nil", err)
	}
}
