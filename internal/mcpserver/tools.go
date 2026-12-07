package mcpserver

import (
	"encoding/json"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/webtile-oss/scrape/internal/brand"
)

// Tool names. They are part of the wire contract.
const (
	toolScrape = "scrape"
	toolBatch  = "scrape_batch"
	toolMap    = "map"
)

// scrapeTool returns the definition of the scrape tool.
func scrapeTool() *mcp.Tool {
	title := brand.ToolTitle("Scrape")
	return &mcp.Tool{
		Name:        toolScrape,
		Title:       title,
		Description: "Webtile Scrape: fetches one URL and returns clean Markdown or requested formats with honest diagnostic metadata.",
		InputSchema: json.RawMessage(scrapeInputSchema),
		Annotations: readOnlyAnnotations(title),
	}
}

// batchTool returns the definition of the scrape_batch tool.
func batchTool() *mcp.Tool {
	title := brand.ToolTitle("Scrape Batch")
	return &mcp.Tool{
		Name:        toolBatch,
		Title:       title,
		Description: "Webtile Scrape: executes a concurrent scrape storm across up to 100 URLs in a single MCP tool call.",
		InputSchema: json.RawMessage(batchInputSchema),
		Annotations: readOnlyAnnotations(title),
	}
}

// mapTool returns the definition of the map tool.
func mapTool() *mcp.Tool {
	title := brand.ToolTitle("Map")
	return &mcp.Tool{
		Name:        toolMap,
		Title:       title,
		Description: "Webtile Scrape: fast Tier-1 URL discovery for a site (sitemap.xml, robots.txt Sitemap directives, and same-origin <a href> links from the entry page). Never launches Chromium.",
		InputSchema: json.RawMessage(mapInputSchema),
		Annotations: readOnlyAnnotations(title),
	}
}

// readOnlyAnnotations returns the annotations shared by every Webtile Scrape tool: read-only, open-world, not destructive
// and not idempotent, with the given human title.
func readOnlyAnnotations(title string) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{
		Title:           title,
		ReadOnlyHint:    true,
		DestructiveHint: new(false),
		IdempotentHint:  false,
		OpenWorldHint:   new(true),
	}
}
