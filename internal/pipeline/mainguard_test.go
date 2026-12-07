package pipeline

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestScrapeMainContentGuardFallsBack checks that the main-content guard reaches the envelope for an index page:
// the Markdown keeps the links of every section, and the metadata carries the ratio, the fallback flag, and the
// warning.
func TestScrapeMainContentGuardFallsBack(t *testing.T) {
	t.Parallel()

	body, err := os.ReadFile(filepath.Join("..", "extract", "testdata", "guard", "index.html")) //nolint:gosec // fixed corpus path, not user input.
	if err != nil {
		t.Fatalf("read index fixture: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeHTML(w, http.StatusOK, string(body))
	}))
	t.Cleanup(srv.Close)

	p := newTestPipeline(t)
	res, err := p.Scrape(context.Background(), Request{
		URL:             srv.URL + "/index",
		OnlyMainContent: true,
		Formats:         []string{FormatMarkdown},
	})
	if err != nil {
		t.Fatalf("Scrape() error = %v", err)
	}

	m := res.Metadata
	if !m.MainContentFallback {
		t.Fatalf("MainContentFallback = false, want the guard to fall back (ratio %.4f)", m.MainContentRatio)
	}
	if m.MainContentRatio >= 0.15 {
		t.Fatalf("MainContentRatio = %.4f, want below 0.15", m.MainContentRatio)
	}
	if !strings.Contains(m.Warning, "returned the cleaned page") {
		t.Fatalf("Warning = %q, want the fallback warning", m.Warning)
	}
	for _, section := range []string{"/guides/widget-cache", "/reference/widget-cache", "/tutorials/widget-manifest"} {
		if !strings.Contains(res.Markdown, section) {
			t.Fatalf("Markdown lacks the link %q from its section:\n%s", section, res.Markdown)
		}
	}

	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal metadata: %v", err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("unmarshal metadata: %v", err)
	}
	if ratio, ok := fields["mainContentRatio"].(float64); !ok || ratio != m.MainContentRatio {
		t.Fatalf("envelope mainContentRatio = %v (present %t), want %v", fields["mainContentRatio"], ok, m.MainContentRatio)
	}
}
