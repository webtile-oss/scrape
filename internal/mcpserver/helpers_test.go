package mcpserver

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"
	"testing"

	"github.com/webtile-oss/scrape/internal/pipeline"
)

// sortedKeys returns the keys of m in sorted order.
func sortedKeys(m map[string]any) []string {
	return slices.Sorted(maps.Keys(m))
}

// sortedStrings returns a sorted copy of values.
func sortedStrings(values []string) []string {
	return slices.Sorted(slices.Values(values))
}

// sameStrings reports whether a and b hold the same strings in the same order.
func sameStrings(a, b []string) bool {
	return slices.Equal(a, b)
}

// metadataJSONValue returns the generic JSON value of metadata, as a decoded response would show it.
func metadataJSONValue(t *testing.T, metadata pipeline.Metadata) any {
	t.Helper()
	body, err := json.Marshal(metadata)
	if err != nil {
		t.Fatalf("marshal metadata: %v", err)
	}
	var value any
	if err := json.Unmarshal(body, &value); err != nil {
		t.Fatalf("unmarshal metadata: %v", err)
	}
	return value
}

// marshalUnescaped returns the minified JSON text of v with <, > and & left unescaped, as the tool results are sent.
func marshalUnescaped(t *testing.T, v any) string {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		t.Fatalf("encode: %v", err)
	}
	return string(bytes.TrimSuffix(buf.Bytes(), []byte("\n")))
}
