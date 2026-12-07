package client

import (
	"reflect"
	"testing"

	"github.com/webtile-oss/scrape/internal/pipeline"
)

// TestScrapeRequestRoundTrip checks that the wire body of a request, decoded by the daemon's ToPipeline, gives back the
// same request for representative requests, including every non-default option and the range limits.
func TestScrapeRequestRoundTrip(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		req  pipeline.Request
	}{
		{name: "every non-default option", req: fullScrapeRequest()},
		{
			name: "minimum numeric limits",
			req: pipeline.Request{
				URL:                "https://example.test/",
				Render:             pipeline.RenderAuto,
				OnlyMainContent:    true,
				TimeoutMs:          1000,
				MaxChars:           500,
				MaxPDFPages:        1,
				RemoveBase64Images: true,
				Formats:            []string{pipeline.FormatMarkdown},
			},
		},
		{
			name: "maximum numeric limits with HTTP rendering",
			req: pipeline.Request{
				URL:                "https://example.test/",
				Render:             pipeline.RenderHTTP,
				OnlyMainContent:    true,
				TimeoutMs:          120000,
				MaxChars:           500000,
				MaxPDFPages:        500,
				WaitFor:            30000,
				RemoveBase64Images: true,
				Formats:            []string{pipeline.FormatHTML, pipeline.FormatRawHTML},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			wire := scrapeRequestFromPipeline(tt.req)
			got, err := wire.ToPipeline()
			if err != nil {
				t.Fatalf("ToPipeline: %v", err)
			}
			if !reflect.DeepEqual(got, tt.req) {
				t.Errorf("ToPipeline(scrapeRequestFromPipeline(req)) =\n%+v\nwant\n%+v", got, tt.req)
			}
		})
	}
}
