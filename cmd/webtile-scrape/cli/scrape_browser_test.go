package cli

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// scriptFilledPage fills its body with JavaScript 300 ms after the document loads, so only a browser sees the text.
const scriptFilledPage = `<!doctype html>
<html>
<head><title>Script Page</title></head>
<body>
<div id="root"></div>
<script>
setTimeout(function () {
  document.body.innerHTML = '<article><h1>Smoke Heading</h1><p>Filled by script after delay.</p></article>';
}, 300);
</script>
</body>
</html>`

// TestScrapeRenderBrowserSmoke scrapes a page that only JavaScript fills, through the real browser. It runs only when
// WEBTILE_SCRAPE_TEST_BROWSER=1, and uses the binary named by WEBTILE_SCRAPE_BROWSER_BIN or the automatic search. It does not add
// --browser-no-sandbox.
func TestScrapeRenderBrowserSmoke(t *testing.T) {
	if os.Getenv("WEBTILE_SCRAPE_TEST_BROWSER") != "1" {
		t.Skip("set WEBTILE_SCRAPE_TEST_BROWSER=1 to run the real-browser smoke test")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(scriptFilledPage))
	}))
	t.Cleanup(srv.Close)

	var stdout, stderr bytes.Buffer
	code := Execute([]string{"scrape", srv.URL + "/", "--render", "browser", "--allow-private"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Filled by script after delay.") {
		t.Fatalf("stdout = %q, want the text that JavaScript filled in", stdout.String())
	}
}
