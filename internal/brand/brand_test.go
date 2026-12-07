package brand

import (
	"path/filepath"
	"reflect"
	"testing"
)

func TestBrandConstants(t *testing.T) {
	t.Parallel()

	if BrandName != "Webtile" {
		t.Errorf("BrandName = %q, want %q", BrandName, "Webtile")
	}
	if BrandSlug != "webtile" {
		t.Errorf("BrandSlug = %q, want %q", BrandSlug, "webtile")
	}
	if BrandSiteURL != "https://webtile.sh" {
		t.Errorf("BrandSiteURL = %q, want %q", BrandSiteURL, "https://webtile.sh")
	}
	if SiteURL != "https://webtile.sh/scrape/" {
		t.Errorf("SiteURL = %q, want %q", SiteURL, "https://webtile.sh/scrape/")
	}
	if Tagline != "Single-binary web scraper and native MCP server." {
		t.Errorf("Tagline = %q, want %q", Tagline, "Single-binary web scraper and native MCP server.")
	}
	if BinaryName != "webtile-scrape" {
		t.Errorf("BinaryName = %q, want %q", BinaryName, "webtile-scrape")
	}
	if Repo != "webtile-oss/scrape" {
		t.Errorf("Repo = %q, want %q", Repo, "webtile-oss/scrape")
	}
}

func TestProductsReturnsFreshCopy(t *testing.T) {
	t.Parallel()

	want := []Product{{
		ID:      "scrape",
		Name:    "Scrape",
		Title:   "Webtile Scrape",
		Summary: "Single-binary web scraper and native MCP server.",
	}}
	first := Products()
	if !reflect.DeepEqual(first, want) {
		t.Fatalf("Products() = %+v, want %+v", first, want)
	}
	first[0].ID = "mutated"
	first[0].Title = "Mutated"

	second := Products()
	if !reflect.DeepEqual(second, want) {
		t.Fatalf("Products() after caller mutation = %+v, want %+v", second, want)
	}
	if ProductScrape != want[0] {
		t.Fatalf("ProductScrape = %+v, want %+v", ProductScrape, want[0])
	}
}

func TestHelpers(t *testing.T) {
	t.Parallel()

	if got := MCPServerName(); got != "webtile-scrape" {
		t.Errorf("MCPServerName() = %q, want %q", got, "webtile-scrape")
	}
	if got := MCPServerTitle(); got != "Webtile Scrape" {
		t.Errorf("MCPServerTitle() = %q, want %q", got, "Webtile Scrape")
	}
	tests := []struct {
		action string
		want   string
	}{
		{action: "Scrape", want: "Webtile Scrape"},
		{action: "Scrape Batch", want: "Webtile Scrape Batch"},
		{action: "Map", want: "Webtile Map"},
		{action: "  Scrape  ", want: "Webtile Scrape"},
		{action: "", want: "Webtile"},
		{action: "   ", want: "Webtile"},
	}
	for _, tt := range tests {
		if got := ToolTitle(tt.action); got != tt.want {
			t.Errorf("ToolTitle(%q) = %q, want %q", tt.action, got, tt.want)
		}
	}
	if got := EnvPrefix(); got != "WEBTILE_SCRAPE_" {
		t.Errorf("EnvPrefix() = %q, want %q", got, "WEBTILE_SCRAPE_")
	}
	if got := ScrubEnvPrefix(); got != "WEBTILE_" {
		t.Errorf("ScrubEnvPrefix() = %q, want %q", got, "WEBTILE_")
	}
	if got := EnvVar("BROWSER_BIN"); got != "WEBTILE_SCRAPE_BROWSER_BIN" {
		t.Errorf("EnvVar(%q) = %q, want %q", "BROWSER_BIN", got, "WEBTILE_SCRAPE_BROWSER_BIN")
	}
	if got, want := DirPath("/var/cache", "run", "daemon.sock"), filepath.Join("/var/cache", "webtile", "scrape", "run", "daemon.sock"); got != want {
		t.Errorf("DirPath() = %q, want %q", got, want)
	}
	if got := ReleaseTagPathPrefix(); got != "/webtile-oss/scrape/releases/tag/" {
		t.Errorf("ReleaseTagPathPrefix() = %q, want %q", got, "/webtile-oss/scrape/releases/tag/")
	}
	if got := GoInstallTarget(); got != "github.com/webtile-oss/scrape/cmd/webtile-scrape@latest" {
		t.Errorf("GoInstallTarget() = %q, want %q", got, "github.com/webtile-oss/scrape/cmd/webtile-scrape@latest")
	}
}
