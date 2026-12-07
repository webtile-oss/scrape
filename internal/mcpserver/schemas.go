package mcpserver

// scrapeInputSchema is the input schema of scrape, with the same JSON content as docs/API_AND_MCP_SPEC.md
// section 2. The SDK does not validate arguments against it, so the handlers validate them.
const scrapeInputSchema = `{
  "type": "object",
  "required": ["url"],
  "properties": {
    "url": {
      "type": "string",
      "description": "Target URL to scrape. Scheme may be omitted (defaults to https://)."
    },
    "formats": {
      "type": "array",
      "items": {
        "type": "string",
        "enum": ["markdown", "html", "rawHtml", "links", "images", "screenshot"]
      },
      "default": ["markdown"]
    },
    "render": {
      "type": "string",
      "enum": ["auto", "http", "browser"],
      "default": "auto",
      "description": "auto tries native HTTP/2 first and escalates to headless Chromium only when needed; http disables browser fallback; browser forces Chromium."
    },
    "onlyMainContent": {
      "type": "boolean",
      "default": true
    },
    "includeTags": {
      "type": "array",
      "items": { "type": "string" }
    },
    "excludeTags": {
      "type": "array",
      "items": { "type": "string" }
    },
    "waitFor": {
      "type": "integer",
      "minimum": 0,
      "maximum": 30000,
      "description": "Extra milliseconds to wait after DOM settle (implies browser rendering when > 0)."
    },
    "timeoutMs": {
      "type": "integer",
      "minimum": 1000,
      "maximum": 120000,
      "default": 30000
    },
    "maxChars": {
      "type": "integer",
      "minimum": 500,
      "maximum": 500000,
      "default": 100000,
      "description": "Truncates returned markdown/html safely on a UTF-8 boundary to protect agent context windows."
    },
    "removeBase64Images": {
      "type": "boolean",
      "default": true
    },
    "skipTlsVerification": {
      "type": "boolean",
      "default": false
    },
    "mobile": {
      "type": "boolean",
      "default": false
    },
    "headers": {
      "type": "object",
      "additionalProperties": { "type": "string" }
    },
    "maxPdfPages": {
      "type": "integer",
      "minimum": 1,
      "maximum": 500,
      "default": 50
    }
  }
}`

// batchInputSchema is the input schema of scrape_batch, as in docs/API_AND_MCP_SPEC.md section 2.
const batchInputSchema = `{
  "type": "object",
  "required": ["urls"],
  "properties": {
    "urls": {
      "type": "array",
      "items": { "type": "string" },
      "minItems": 1,
      "maxItems": 100
    },
    "formats": {
      "type": "array",
      "items": { "type": "string", "enum": ["markdown", "links", "rawHtml"] },
      "default": ["markdown"]
    },
    "render": {
      "type": "string",
      "enum": ["auto", "http", "browser"],
      "default": "auto"
    },
    "onlyMainContent": { "type": "boolean", "default": true },
    "timeoutMs": { "type": "integer", "minimum": 1000, "maximum": 120000, "default": 30000 },
    "maxCharsPerPage": {
      "type": "integer",
      "minimum": 500,
      "maximum": 100000,
      "default": 12000
    },
    "spillToFiles": {
      "type": "boolean",
      "default": true,
      "description": "When total batch output exceeds 80,000 chars, write full per-page markdown to temporary files and return concise excerpts plus file paths."
    }
  }
}`

// mapInputSchema is the input schema of map, as in docs/API_AND_MCP_SPEC.md section 2.
const mapInputSchema = `{
  "type": "object",
  "required": ["url"],
  "properties": {
    "url": { "type": "string" },
    "search": { "type": "string", "description": "Optional case-insensitive substring filter." },
    "includeSubdomains": { "type": "boolean", "default": false },
    "limit": { "type": "integer", "minimum": 1, "maximum": 1000, "default": 100 },
    "timeoutMs": { "type": "integer", "minimum": 1000, "maximum": 60000, "default": 15000 }
  }
}`
