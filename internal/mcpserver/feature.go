package mcpserver

import (
	"context"
	"encoding/json"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/webtile-oss/scrape/internal/brand"
)

// ToolFunc runs one MCP tool with its raw JSON arguments. It returns the JSON-serializable envelope sent as the tool's
// text content, or an error (rcerr errors keep their code and message; other errors become generic INTERNAL_ERROR).
type ToolFunc func(ctx context.Context, arguments json.RawMessage) (any, error)

// ToolSpec pairs an MCP tool definition with the ToolFunc that executes it. The server wraps every ToolSpec automatically
// with panic recovery, unescaped minified JSON encoding, error mapping, and session notice attachment.
type ToolSpec struct {
	// Tool is the MCP tool metadata and input schema advertised by tools/list.
	Tool *mcp.Tool
	// Handler executes the tool call and returns the response envelope or error.
	Handler ToolFunc
}

// Feature is a pluggable set of MCP tools contributed by a Webtile product.
type Feature interface {
	// Name returns the stable lowercase identifier of the feature (for example "scrape").
	Name() string
	// Tools returns the tools exposed by this feature in registration order.
	Tools() []ToolSpec
}

// scrapeFeature provides the Webtile Scrape MCP toolset: scrape, scrape_batch, and map.
type scrapeFeature struct {
	backend Backend
}

// ScrapeFeature returns the default Webtile Scrape MCP feature backed by backend.
func ScrapeFeature(backend Backend) Feature {
	return scrapeFeature{backend: backend}
}

// Name returns the product identifier of Webtile Scrape ("scrape").
func (scrapeFeature) Name() string {
	return brand.ProductScrape.ID
}

// Tools returns the three Webtile Scrape tools in deterministic order.
func (f scrapeFeature) Tools() []ToolSpec {
	return []ToolSpec{
		{Tool: scrapeTool(), Handler: scrapeCall(f.backend)},
		{Tool: batchTool(), Handler: batchCall(f.backend)},
		{Tool: mapTool(), Handler: mapCall(f.backend)},
	}
}
