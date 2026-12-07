package httpapi

import (
	"reflect"
	"testing"
	"time"

	"github.com/webtile-oss/scrape/internal/mapcrawl"
	"github.com/webtile-oss/scrape/internal/pipeline"
	"github.com/webtile-oss/scrape/internal/rcerr"
	"github.com/webtile-oss/scrape/internal/service"
)

// TestToPipelineDefaults checks the defaults that ToPipeline applies to a request that names only the URL.
func TestToPipelineDefaults(t *testing.T) {
	t.Parallel()
	got, err := ScrapeRequest{URL: "https://example.test/"}.ToPipeline()
	if err != nil {
		t.Fatalf("ToPipeline() error = %v", err)
	}
	want := pipeline.Request{
		URL:                 "https://example.test/",
		Render:              pipeline.RenderAuto,
		OnlyMainContent:     true,
		WaitFor:             0,
		TimeoutMs:           30000,
		MaxChars:            100000,
		RemoveBase64Images:  true,
		SkipTLSVerification: false,
		Mobile:              false,
		ScreenshotFullPage:  false,
		MaxPDFPages:         50,
		Formats:             []string{pipeline.FormatMarkdown},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ToPipeline() = %+v, want %+v", got, want)
	}
}

// TestToPipelineFieldMapping checks that every field of a request that sets all of them reaches the pipeline request.
func TestToPipelineFieldMapping(t *testing.T) {
	t.Parallel()
	req := ScrapeRequest{
		URL:                 "https://example.test/page",
		Formats:             []string{"html", "images", "screenshot"},
		Render:              "browser",
		OnlyMainContent:     ptr(false),
		IncludeTags:         []string{"main"},
		ExcludeTags:         []string{"nav"},
		WaitFor:             ptr(500),
		TimeoutMs:           ptr(4000),
		MaxChars:            ptr(2000),
		RemoveBase64Images:  ptr(false),
		SkipTLSVerification: ptr(true),
		Mobile:              ptr(true),
		Headers:             map[string]string{"X-Test": "1"},
		MaxPDFPages:         ptr(7),
		ScreenshotFullPage:  ptr(true),
	}
	got, err := req.ToPipeline()
	if err != nil {
		t.Fatalf("ToPipeline() error = %v", err)
	}
	want := pipeline.Request{
		URL:                 "https://example.test/page",
		Render:              pipeline.RenderBrowser,
		OnlyMainContent:     false,
		IncludeTags:         []string{"main"},
		ExcludeTags:         []string{"nav"},
		WaitFor:             500,
		TimeoutMs:           4000,
		MaxChars:            2000,
		RemoveBase64Images:  false,
		SkipTLSVerification: true,
		Mobile:              true,
		ScreenshotFullPage:  true,
		Headers:             map[string]string{"X-Test": "1"},
		MaxPDFPages:         7,
		Formats:             []string{"html", "images", "screenshot"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ToPipeline() = %+v, want %+v", got, want)
	}
}

// TestToPipelineRanges checks the boundary values of every numeric field of a scrape request.
func TestToPipelineRanges(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		req     ScrapeRequest
		wantErr bool
	}{
		{name: "waitFor 0", req: ScrapeRequest{URL: "https://example.test/", WaitFor: ptr(0)}},
		{name: "waitFor 30000", req: ScrapeRequest{URL: "https://example.test/", WaitFor: ptr(30000)}},
		{name: "waitFor -1", req: ScrapeRequest{URL: "https://example.test/", WaitFor: ptr(-1)}, wantErr: true},
		{name: "waitFor 30001", req: ScrapeRequest{URL: "https://example.test/", WaitFor: ptr(30001)}, wantErr: true},
		{name: "timeoutMs 999", req: ScrapeRequest{URL: "https://example.test/", TimeoutMs: ptr(999)}, wantErr: true},
		{name: "timeoutMs 1000", req: ScrapeRequest{URL: "https://example.test/", TimeoutMs: ptr(1000)}},
		{name: "timeoutMs 120000", req: ScrapeRequest{URL: "https://example.test/", TimeoutMs: ptr(120000)}},
		{name: "timeoutMs 120001", req: ScrapeRequest{URL: "https://example.test/", TimeoutMs: ptr(120001)}, wantErr: true},
		{name: "maxChars 499", req: ScrapeRequest{URL: "https://example.test/", MaxChars: ptr(499)}, wantErr: true},
		{name: "maxChars 500", req: ScrapeRequest{URL: "https://example.test/", MaxChars: ptr(500)}},
		{name: "maxChars 500000", req: ScrapeRequest{URL: "https://example.test/", MaxChars: ptr(500000)}},
		{name: "maxChars 500001", req: ScrapeRequest{URL: "https://example.test/", MaxChars: ptr(500001)}, wantErr: true},
		{name: "maxPdfPages 0", req: ScrapeRequest{URL: "https://example.test/", MaxPDFPages: ptr(0)}, wantErr: true},
		{name: "maxPdfPages 1", req: ScrapeRequest{URL: "https://example.test/", MaxPDFPages: ptr(1)}},
		{name: "maxPdfPages 500", req: ScrapeRequest{URL: "https://example.test/", MaxPDFPages: ptr(500)}},
		{name: "maxPdfPages 501", req: ScrapeRequest{URL: "https://example.test/", MaxPDFPages: ptr(501)}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := tt.req.ToPipeline()
			assertRequestError(t, err, tt.wantErr, rcerr.CodeInvalidRequest)
		})
	}
}

// assertRequestError fails the test unless err is wantErr-consistent and, when it is an error, carries code.
func assertRequestError(t *testing.T, err error, wantErr bool, code rcerr.Code) {
	t.Helper()
	if !wantErr {
		if err != nil {
			t.Fatalf("ToPipeline() error = %v, want none", err)
		}
		return
	}
	got, ok := rcerr.CodeOf(err)
	if !ok || got != code {
		t.Fatalf("ToPipeline() error = %v, want code %s", err, code)
	}
}

// TestToPipelineFormats checks which format names a scrape request accepts.
func TestToPipelineFormats(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		formats []string
		wantErr bool
	}{
		{name: "markdown", formats: []string{"markdown"}},
		{name: "html", formats: []string{"html"}},
		{name: "rawHtml", formats: []string{"rawHtml"}},
		{name: "links", formats: []string{"links"}},
		{name: "images", formats: []string{"images"}},
		{name: "screenshot", formats: []string{"screenshot"}},
		{name: "all six", formats: []string{"markdown", "html", "rawHtml", "links", "images", "screenshot"}},
		{name: "empty list means markdown", formats: []string{}},
		{name: "json", formats: []string{"json"}, wantErr: true},
		{name: "branding", formats: []string{"branding"}, wantErr: true},
		{name: "wrong case", formats: []string{"Markdown"}, wantErr: true},
		{name: "one bad format among good", formats: []string{"markdown", "json"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := ScrapeRequest{URL: "https://example.test/", Formats: tt.formats}.ToPipeline()
			assertRequestError(t, err, tt.wantErr, rcerr.CodeUnsupportedFormat)
			if !tt.wantErr && len(tt.formats) == 0 && !reflect.DeepEqual(got.Formats, []string{pipeline.FormatMarkdown}) {
				t.Fatalf("Formats = %v, want [markdown]", got.Formats)
			}
		})
	}
}

// TestToPipelineRender checks the render modes that ToPipeline accepts and the default of an empty render.
func TestToPipelineRender(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		render  string
		want    string
		wantErr bool
	}{
		{name: "empty means auto", render: "", want: pipeline.RenderAuto},
		{name: "auto", render: "auto", want: pipeline.RenderAuto},
		{name: "http", render: "http", want: pipeline.RenderHTTP},
		{name: "browser", render: "browser", want: pipeline.RenderBrowser},
		{name: "fast", render: "fast", wantErr: true},
		{name: "wrong case", render: "Auto", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := ScrapeRequest{URL: "https://example.test/", Render: tt.render}.ToPipeline()
			assertRequestError(t, err, tt.wantErr, rcerr.CodeInvalidRequest)
			if !tt.wantErr && got.Render != tt.want {
				t.Fatalf("Render = %q, want %q", got.Render, tt.want)
			}
		})
	}
}

// TestToPipelineURLRequired checks that an empty or blank URL is INVALID_URL.
func TestToPipelineURLRequired(t *testing.T) {
	t.Parallel()
	for _, url := range []string{"", "   "} {
		_, err := ScrapeRequest{URL: url}.ToPipeline()
		assertRequestError(t, err, true, rcerr.CodeInvalidURL)
	}
}

// TestScrapeDataFromResultFillsOnlyRequestedFormats checks that ScrapeDataFromResult copies exactly the requested
// output fields and always the metadata.
func TestScrapeDataFromResultFillsOnlyRequestedFormats(t *testing.T) {
	t.Parallel()
	res := cannedScrapeResult()
	tests := []struct {
		name    string
		formats []string
		want    ScrapeData
	}{
		{
			name:    "markdown",
			formats: []string{"markdown"},
			want:    ScrapeData{Markdown: res.Markdown, Metadata: res.Metadata},
		},
		{
			name:    "html and rawHtml",
			formats: []string{"html", "rawHtml"},
			want:    ScrapeData{HTML: res.HTML, RawHTML: res.RawHTML, Metadata: res.Metadata},
		},
		{
			name:    "links and images",
			formats: []string{"links", "images"},
			want:    ScrapeData{Links: res.Links, Images: res.Images, Metadata: res.Metadata},
		},
		{
			name:    "screenshot passes the data URI through",
			formats: []string{"screenshot"},
			want:    ScrapeData{Screenshot: res.Screenshot, Metadata: res.Metadata},
		},
		{
			name:    "no formats",
			formats: nil,
			want:    ScrapeData{Metadata: res.Metadata},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := ScrapeDataFromResult(res, tt.formats); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("ScrapeDataFromResult() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// TestBatchRequestWireToServiceRequest checks the batch defaults that the REST layer applies before the service call.
func TestBatchRequestWireToServiceRequest(t *testing.T) {
	t.Parallel()
	got := BatchRequestWire{URLs: []string{"https://example.test/"}}.toServiceRequest()
	want := service.BatchRequest{
		URLs:            []string{"https://example.test/"},
		Formats:         []string{pipeline.FormatMarkdown},
		Render:          pipeline.RenderAuto,
		OnlyMainContent: true,
		TimeoutMs:       30000,
		MaxCharsPerPage: 12000,
		SpillToFiles:    false,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("toServiceRequest() = %+v, want %+v", got, want)
	}
}

// TestMapRequestWireToMapRequest checks the map defaults and the limit and timeout ranges.
func TestMapRequestWireToMapRequest(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		req     MapRequestWire
		want    mapcrawl.Request
		wantErr bool
	}{
		{
			name: "defaults",
			req:  MapRequestWire{URL: "https://example.test/"},
			want: mapcrawl.Request{URL: "https://example.test/", Limit: 100, Timeout: 15 * time.Second},
		},
		{name: "limit 0", req: MapRequestWire{URL: "https://example.test/", Limit: ptr(0)}, wantErr: true},
		{
			name: "limit 1",
			req:  MapRequestWire{URL: "https://example.test/", Limit: ptr(1)},
			want: mapcrawl.Request{URL: "https://example.test/", Limit: 1, Timeout: 15 * time.Second},
		},
		{
			name: "limit 1000",
			req:  MapRequestWire{URL: "https://example.test/", Limit: ptr(1000)},
			want: mapcrawl.Request{URL: "https://example.test/", Limit: 1000, Timeout: 15 * time.Second},
		},
		{name: "limit 1001", req: MapRequestWire{URL: "https://example.test/", Limit: ptr(1001)}, wantErr: true},
		{name: "timeoutMs 999", req: MapRequestWire{URL: "https://example.test/", TimeoutMs: ptr(999)}, wantErr: true},
		{
			name: "timeoutMs 1000",
			req:  MapRequestWire{URL: "https://example.test/", TimeoutMs: ptr(1000)},
			want: mapcrawl.Request{URL: "https://example.test/", Limit: 100, Timeout: time.Second},
		},
		{
			name: "timeoutMs 60000",
			req:  MapRequestWire{URL: "https://example.test/", TimeoutMs: ptr(60000)},
			want: mapcrawl.Request{URL: "https://example.test/", Limit: 100, Timeout: time.Minute},
		},
		{name: "timeoutMs 60001", req: MapRequestWire{URL: "https://example.test/", TimeoutMs: ptr(60001)}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := tt.req.toMapRequest()
			if tt.wantErr {
				assertRequestError(t, err, true, rcerr.CodeInvalidRequest)
				return
			}
			if err != nil {
				t.Fatalf("toMapRequest() error = %v", err)
			}
			if got != tt.want {
				t.Fatalf("toMapRequest() = %+v, want %+v", got, tt.want)
			}
		})
	}
}
