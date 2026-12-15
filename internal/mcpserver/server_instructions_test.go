package mcpserver

import (
	"strings"
	"testing"
)

// TestDefaultInstructionsFrontLoadTheTriggers checks that the first 220 characters of the server instructions name the
// tools and say when to use them. Codex 0.177 cuts the deferred tool summary at about 250 characters, so whatever comes
// later may never reach the model.
func TestDefaultInstructionsFrontLoadTheTriggers(t *testing.T) {
	t.Parallel()
	head := DefaultInstructions
	if len([]rune(head)) > 220 {
		head = string([]rune(head)[:220])
	}
	for _, want := range []string{"scrape", "scrape_batch", "map", "Markdown", "curl", "web fetch", "PDFs"} {
		if !strings.Contains(head, want) {
			t.Errorf("the first 220 characters of the instructions lack %q:\n%s", want, head)
		}
	}
	if n := len([]rune(DefaultInstructions)); n > 220 {
		t.Errorf("the default instructions are %d characters; keep them within 220 so that nothing is cut", n)
	}
}
