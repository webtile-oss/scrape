// Package brand defines the Webtile brand identity and standalone Webtile Scrape product metadata.
//
// Centralizing the brand, product, binary, repository, environment prefix, and per-tool directory paths here keeps
// CLI flags, daemon sockets, browser sandboxing, self-updates, and MCP harness registration consistent across the
// codebase without duplicating hardcoded strings.
package brand

import (
	"path/filepath"
	"strings"
)

const (
	// BrandName is the human-readable brand display name shown in MCP metadata and CLI headers.
	BrandName = "Webtile" //nolint:revive // BrandName is the public brand-identity contract.
	// BrandSlug is the canonical lowercase brand directory/namespace slug ("webtile").
	BrandSlug = "webtile" //nolint:revive // BrandSlug is the public brand-identity contract.
	// BrandSiteURL is the canonical brand website URL.
	BrandSiteURL = "https://webtile.sh" //nolint:revive // BrandSiteURL is the public brand-identity contract.
	// SiteURL is the canonical Webtile Scrape product URL advertised in MCP server metadata.
	SiteURL = "https://webtile.sh/scrape/"
	// Tagline is the short description advertised in MCP server metadata and CLI help.
	Tagline = "Single-binary web scraper and native MCP server."
	// BinaryName is the standalone CLI executable name, used on PATH, in installers, and as the MCP server key.
	BinaryName = "webtile-scrape"
	// Repo is the GitHub owner/name repository that publishes releases of the binary.
	Repo = "webtile-oss/scrape"
	// HomebrewTap is the shared Homebrew tap repository under the Webtile organization.
	HomebrewTap = "webtile-oss/tap"
	// ScoopBucketName is the shared Windows Scoop bucket name.
	ScoopBucketName = "webtile-oss"
	// ScoopBucketURL is the shared Windows Scoop bucket repository URL.
	ScoopBucketURL = "https://github.com/webtile-oss/scoop-bucket"
)

// Product describes one shipping capability under the Webtile brand.
type Product struct {
	// ID is the stable lowercase identifier of the product (for example "scrape").
	ID string
	// Name is the short product name (for example "Scrape").
	Name string
	// Title is the branded display title (for example "Webtile Scrape").
	Title string
	// Summary is a concise one-line description of the product.
	Summary string
}

// ProductScrape is the standalone product implemented by this repository.
var ProductScrape = Product{
	ID:      "scrape",
	Name:    "Scrape",
	Title:   "Webtile Scrape",
	Summary: "Single-binary web scraper and native MCP server.",
}

// Products returns a fresh copy of the shipping products in this binary so callers cannot mutate package state.
func Products() []Product {
	return []Product{ProductScrape}
}

// MCPServerName returns the canonical MCP server implementation name and harness registration key ("webtile-scrape").
// Using a product-scoped key keeps standalone Webtile tools from overwriting each other in agent harness configs.
func MCPServerName() string {
	return BinaryName
}

// MCPServerTitle returns the human-readable MCP server title for harness UIs ("Webtile Scrape").
func MCPServerTitle() string {
	return ProductScrape.Title
}

// ToolTitle returns the branded human-readable display title for an MCP tool action (for example "Webtile Scrape").
func ToolTitle(action string) string {
	action = strings.TrimSpace(action)
	if action == "" {
		return BrandName
	}
	return BrandName + " " + action
}

// EnvPrefix returns the environment variable prefix derived from BinaryName ("WEBTILE_SCRAPE_").
func EnvPrefix() string {
	return strings.ReplaceAll(strings.ToUpper(BinaryName), "-", "_") + "_"
}

// ScrubEnvPrefix returns the brand-wide environment variable prefix ("WEBTILE_") scrubbed from browser child processes.
func ScrubEnvPrefix() string {
	return strings.ToUpper(BrandSlug) + "_"
}

// EnvVar returns the full environment variable name for suffix under EnvPrefix.
func EnvVar(suffix string) string {
	return EnvPrefix() + suffix
}

// DirPath returns filepath.Join(base, "webtile", "scrape", elem...), isolating this tool's runtime, config, and cache
// directories cleanly under the Webtile namespace.
func DirPath(base string, elem ...string) string {
	parts := make([]string, 0, 3+len(elem))
	parts = append(parts, base, BrandSlug, ProductScrape.ID)
	parts = append(parts, elem...)
	return filepath.Join(parts...)
}

// ReleaseTagPathPrefix returns the GitHub path prefix of a release page for Repo ("/webtile-oss/scrape/releases/tag/").
func ReleaseTagPathPrefix() string {
	return "/" + Repo + "/releases/tag/"
}

// GoInstallTarget returns the canonical `go install` package target for BinaryName.
func GoInstallTarget() string {
	return "github.com/" + Repo + "/cmd/" + BinaryName + "@latest"
}
