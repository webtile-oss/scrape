package client

import (
	"time"

	"github.com/webtile-oss/scrape/internal/httpapi"
	"github.com/webtile-oss/scrape/internal/mapcrawl"
	"github.com/webtile-oss/scrape/internal/pipeline"
	"github.com/webtile-oss/scrape/internal/service"
)

// scrapeRequestFromPipeline returns the wire body that asks the daemon for req. It is the inverse of
// httpapi.ScrapeRequest.ToPipeline: ToPipeline(scrapeRequestFromPipeline(req)) equals req for every request that the
// daemon accepts with the same meaning. Integer fields that are zero or negative are left out, because the pipeline reads
// zero as "use the default" and so does the daemon. Boolean fields are always sent, because some of their daemon
// defaults are true.
func scrapeRequestFromPipeline(req pipeline.Request) httpapi.ScrapeRequest {
	return httpapi.ScrapeRequest{
		URL:                 req.URL,
		Formats:             req.Formats,
		Render:              req.Render,
		OnlyMainContent:     new(req.OnlyMainContent),
		IncludeTags:         req.IncludeTags,
		ExcludeTags:         req.ExcludeTags,
		WaitFor:             positiveInt(req.WaitFor),
		TimeoutMs:           positiveInt(req.TimeoutMs),
		MaxChars:            positiveInt(req.MaxChars),
		RemoveBase64Images:  new(req.RemoveBase64Images),
		SkipTLSVerification: new(req.SkipTLSVerification),
		Mobile:              new(req.Mobile),
		Headers:             req.Headers,
		MaxPDFPages:         positiveInt(req.MaxPDFPages),
		ScreenshotFullPage:  new(req.ScreenshotFullPage),
	}
}

// batchRequestFromService returns the wire body that asks the daemon for req. Zero integers are left out so that the
// daemon applies its batch defaults.
func batchRequestFromService(req service.BatchRequest) httpapi.BatchRequestWire {
	return httpapi.BatchRequestWire{
		URLs:            req.URLs,
		Formats:         req.Formats,
		Render:          req.Render,
		OnlyMainContent: new(req.OnlyMainContent),
		TimeoutMs:       positiveInt(req.TimeoutMs),
		MaxCharsPerPage: positiveInt(req.MaxCharsPerPage),
		SpillToFiles:    new(req.SpillToFiles),
	}
}

// mapRequestFromMapcrawl returns the wire body that asks the daemon for req. Timeout is sent in milliseconds. A zero
// or negative Limit and a zero Timeout are left out, so the daemon applies its defaults, which mapcrawl also applies.
func mapRequestFromMapcrawl(req mapcrawl.Request) httpapi.MapRequestWire {
	return httpapi.MapRequestWire{
		URL:               req.URL,
		Search:            req.Search,
		IncludeSubdomains: new(req.IncludeSubdomains),
		Limit:             positiveInt(req.Limit),
		TimeoutMs:         durationMs(req.Timeout),
	}
}

// resultFromScrapeData returns the pipeline result that holds the fields of data.
func resultFromScrapeData(data httpapi.ScrapeData) *pipeline.Result {
	return &pipeline.Result{
		Markdown:   data.Markdown,
		HTML:       data.HTML,
		RawHTML:    data.RawHTML,
		Links:      data.Links,
		Images:     data.Images,
		Screenshot: data.Screenshot,
		Metadata:   data.Metadata,
	}
}

// positiveInt returns a pointer to v, or nil when v is zero or negative.
func positiveInt(v int) *int {
	if v <= 0 {
		return nil
	}
	return &v
}

// durationMs returns d in whole milliseconds as a pointer, or nil when d is zero or negative.
func durationMs(d time.Duration) *int {
	if d <= 0 {
		return nil
	}
	ms := int(d / time.Millisecond) //nolint:gosec // G115: a timeout is at most a few minutes, far below the int range.
	return &ms
}
