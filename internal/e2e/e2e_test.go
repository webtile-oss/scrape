//go:build e2e && linux

// Package e2e runs the built webtile-scrape binary end to end: the daemon on its Unix socket and on TCP, the strict SSRF
// policy, the stdio MCP clients that share one auto-started daemon, the standalone mode, and regression checks of the
// fix rounds. The suite is built only with the e2e tag on Linux; make test-e2e builds the binary and runs it.
package e2e

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/webtile-oss/scrape/internal/brand"
)

// Request targets on the Unix socket. The host name is a placeholder, because a socket has none.
const (
	unixPostScrape = "http://webtile-scrape/v1/scrape"
	unixPostBatch  = "http://webtile-scrape/v1/batch"
	unixPostMap    = "http://webtile-scrape/v1/map"
)

// TestE2EServe starts the built daemon on a Unix socket and on a loopback TCP listener, then checks the socket
// permissions, the REST and health routes, the Host and routing rules, the Streamable HTTP MCP endpoint, and the clean
// shutdown on SIGTERM.
func TestE2EServe(t *testing.T) {
	s := newSandbox(t)
	fx := newFixture(t)
	daemon, tcpAddr := s.startTCPServe(t, true)
	unix := s.unixClient()
	tcp := tcpClient()
	closedURL := "http://" + freeAddr(t) + "/"

	t.Run("serve: unix socket appears", func(t *testing.T) {
		awaitLive(t, daemon, unix, unixLivenessURL)
		info, err := os.Stat(s.socketPath())
		if err != nil {
			t.Fatalf("socket: %v", err)
		}
		if info.Mode().Type() != fs.ModeSocket {
			t.Errorf("%s is not a socket: mode %v", s.socketPath(), info.Mode())
		}
	})

	t.Run("serve: socket mode 0600 and dir mode 0700", func(t *testing.T) {
		info, err := os.Stat(s.socketPath())
		if err != nil {
			t.Fatalf("socket: %v", err)
		}
		dir, err := os.Stat(filepath.Dir(s.socketPath()))
		if err != nil {
			t.Fatalf("socket directory: %v", err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Errorf("socket mode %o, want 600", got)
		}
		if got := dir.Mode().Perm(); got != 0o700 {
			t.Errorf("socket directory mode %o, want 700", got)
		}
	})

	t.Run("unix GET /health/liveness", func(t *testing.T) {
		r := request(t, unix, http.MethodGet, unixLivenessURL, nil, nil)
		expectStatus(t, r, http.StatusOK)
		var health wireHealth
		if decodeJSON(t, r.body, &health) && health.Status != "ok" {
			t.Errorf("status %q, want ok", health.Status)
		}
	})

	t.Run("unix GET /health/readiness", func(t *testing.T) {
		r := request(t, unix, http.MethodGet, "http://webtile-scrape/health/readiness", nil, nil)
		expectStatus(t, r, http.StatusOK)
		var ready wireHealth
		if decodeJSON(t, r.body, &ready) && ready.Status != "ready" {
			t.Errorf("status %q, want ready", ready.Status)
		}
	})

	t.Run("unix POST /v1/scrape static (http tier)", func(t *testing.T) {
		r := request(t, unix, http.MethodPost, unixPostScrape, map[string]any{"url": fx.base + "/static.html"}, nil)
		expectStatus(t, r, http.StatusOK)
		var got wireScrape
		if !decodeJSON(t, r.body, &got) {
			return
		}
		if !strings.Contains(got.Data.Markdown, "Static heading") {
			t.Errorf("markdown lacks the heading: %s", clip([]byte(got.Data.Markdown)))
		}
		if got.Data.Metadata.Engine != "http" {
			t.Errorf("engine %q, want http", got.Data.Metadata.Engine)
		}
	})

	t.Run("unix POST /v1/scrape SPA escalates to browser", func(t *testing.T) {
		s.requireBrowser(t)
		r := request(t, unix, http.MethodPost, unixPostScrape, map[string]any{"url": fx.base + "/spa.html"}, nil)
		expectStatus(t, r, http.StatusOK)
		var got wireScrape
		if !decodeJSON(t, r.body, &got) {
			return
		}
		if !strings.Contains(got.Data.Markdown, "Rendered by script") {
			t.Errorf("markdown lacks the script output: %s", clip([]byte(got.Data.Markdown)))
		}
		if !got.Data.Metadata.Escalated {
			t.Errorf("metadata.escalated is false")
		}
	})

	t.Run("strict JSON: unknown field is 400 INVALID_REQUEST", func(t *testing.T) {
		r := request(t, unix, http.MethodPost, unixPostScrape, map[string]any{"url": fx.base + "/static.html", "bogus": 1}, nil)
		expectError(t, r, http.StatusBadRequest, "INVALID_REQUEST")
	})

	t.Run("404 on unknown route", func(t *testing.T) {
		r := request(t, unix, http.MethodGet, "http://webtile-scrape/nope", nil, nil)
		expectError(t, r, http.StatusNotFound, "INVALID_REQUEST")
	})

	t.Run("405 on wrong method", func(t *testing.T) {
		r := request(t, unix, http.MethodGet, unixPostScrape, nil, nil)
		expectError(t, r, http.StatusMethodNotAllowed, "INVALID_REQUEST")
		if got := r.header.Get("Allow"); got != http.MethodPost {
			t.Errorf("Allow %q, want POST", got)
		}
	})

	t.Run("unix POST /v1/batch counts (2 ok, 1 failed: closed loopback port)", func(t *testing.T) {
		r := request(t, unix, http.MethodPost, unixPostBatch, map[string]any{
			"urls": []string{fx.base + "/static.html", fx.base + "/other.html", closedURL},
		}, nil)
		expectStatus(t, r, http.StatusOK)
		var got wireBatch
		if !decodeJSON(t, r.body, &got) {
			return
		}
		if got.Summary.Total != 3 || got.Summary.Succeeded != 2 || got.Summary.Failed != 1 {
			t.Errorf("summary %+v, want total 3, succeeded 2, failed 1", got.Summary)
		}
	})

	t.Run("unix POST /v1/map", func(t *testing.T) {
		r := request(t, unix, http.MethodPost, unixPostMap, map[string]any{"url": fx.base + "/static.html"}, nil)
		expectStatus(t, r, http.StatusOK)
		if !strings.Contains(string(r.body), "/other.html") {
			t.Errorf("links lack /other.html: %s", clip(r.body))
		}
	})

	t.Run("unix GET /metrics", func(t *testing.T) {
		r := request(t, unix, http.MethodGet, "http://webtile-scrape/metrics", nil, nil)
		expectStatus(t, r, http.StatusOK)
		var metrics map[string]json.RawMessage
		if decodeJSON(t, r.body, &metrics) {
			if _, ok := metrics["totalScrapes"]; !ok {
				t.Errorf("metrics lack totalScrapes: %s", clip(r.body))
			}
		}
	})

	t.Run("tcp GET /health/liveness", func(t *testing.T) {
		expectStatus(t, request(t, tcp, http.MethodGet, "http://"+tcpAddr+tcpLivenessPath, nil, nil), http.StatusOK)
	})

	t.Run("tcp bad Host header is 403", func(t *testing.T) {
		r := request(t, tcp, http.MethodGet, "http://"+tcpAddr+tcpLivenessPath, nil, map[string]string{"Host": "evil.example"})
		expectError(t, r, http.StatusForbidden, "FORBIDDEN_HOST")
	})

	t.Run("tcp POST /v1/scrape on loopback needs no token", func(t *testing.T) {
		r := request(t, tcp, http.MethodPost, "http://"+tcpAddr+"/v1/scrape", map[string]any{"url": fx.base + "/other.html"}, nil)
		expectStatus(t, r, http.StatusOK)
		if !strings.Contains(string(r.body), "Other page") {
			t.Errorf("answer lacks the page text: %s", clip(r.body))
		}
	})

	t.Run("unix POST /mcp initialize", func(t *testing.T) {
		r := request(t, unix, http.MethodPost, "http://webtile-scrape/mcp", map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "initialize",
			"params": map[string]any{
				"protocolVersion": "2025-06-18",
				"capabilities":    map[string]any{},
				"clientInfo":      map[string]any{"name": "e2e", "version": "0"},
			},
		}, map[string]string{"Accept": "application/json, text/event-stream"})
		expectStatus(t, r, http.StatusOK)
		if !strings.Contains(string(r.body), `"name":"`+brand.MCPServerName()+`"`) || !strings.Contains(string(r.body), `"title":"`+brand.MCPServerTitle()+`"`) {
			t.Errorf("initialize answer lacks the server name/title: %s", clip(r.body))
		}
	})

	t.Run("serve: SIGTERM exits 0 and removes the socket", func(t *testing.T) {
		if err := daemon.cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatalf("send SIGTERM: %v", err)
		}
		if !eventually(daemonStopTimeout, daemon.exited) {
			t.Fatalf("serve did not exit within %s; log tail:\n%s", daemonStopTimeout, tail(daemon.logPath))
		}
		if code := daemon.cmd.ProcessState.ExitCode(); code != 0 {
			t.Errorf("serve exit code %d, want 0; log tail:\n%s", code, tail(daemon.logPath))
		}
		if _, err := os.Stat(s.socketPath()); err == nil {
			t.Errorf("socket %s still exists after shutdown", s.socketPath())
		}
	})

	t.Run("no orphan browser afterwards", func(t *testing.T) {
		if !eventually(terminateGrace, func() bool { return len(s.browsers(t)) == 0 }) {
			t.Errorf("browser processes left after the daemon exited: %v", s.browsers(t))
		}
	})
}

// longTmpdirBytes is the length of the TMPDIR that TestE2EBrowserWithLongTmpdir gives its daemon. Chromium cannot make its
// singleton socket under a directory of this length, so the browser must use the runtime directory of the sandbox instead.
const longTmpdirBytes = 90

// browserBaseMax is the longest <runtime>/webtile/scrape/b directory, in bytes, that the browser tier can use for its temporary
// directories. internal/browser refuses a longer base with BROWSER_UNAVAILABLE.
const browserBaseMax = 45

// TestE2EBrowserWithLongTmpdir runs a daemon whose TMPDIR is at least 90 bytes, longer than Chromium's singleton socket
// allows. The browser must start in a fresh directory below <runtime>/webtile/scrape/b, render the SPA page with escalation, and
// leave no Chromium directory behind when the daemon stops. It needs WEBTILE_SCRAPE_E2E_ROOT, a short scratch root that keeps the
// browser base within browserBaseMax bytes.
func TestE2EBrowserWithLongTmpdir(t *testing.T) {
	if os.Getenv(envScratchRoot) == "" {
		t.Skipf("%s is empty: set it to <short writable directory>, so that the browser base fits %d bytes", envScratchRoot, browserBaseMax)
	}
	if !browserTestsEnabled() {
		t.Skipf("needs a real browser: skipped because %s is not 1 (make test-e2e sets it)", envBrowserTest)
	}
	s := newSandbox(t)
	base := filepath.Join(s.runDir, "webtile", "scrape", "b")
	if len(base) > browserBaseMax {
		t.Skipf("the browser base %s is %d bytes, longer than %d: set %s to a shorter directory", base, len(base), browserBaseMax, envScratchRoot)
	}
	fx := newFixture(t)
	tmp := longTempDir(t, s.root, longTmpdirBytes)
	cmd := exec.Command(s.bin, "serve") //nolint:gosec // G204: the binary is the one that make test-e2e built.
	// exec uses the last value of a repeated variable, so these replace the TMPDIR and GOTMPDIR of the sandbox. The fixture
	// is on loopback, so the daemon allows private addresses as the other browser tests do.
	cmd.Env = append(s.env(true), "TMPDIR="+tmp, "GOTMPDIR="+tmp)
	daemon := s.launch(t, "serve", cmd)
	unix := s.unixClient()
	awaitLive(t, daemon, unix, unixLivenessURL)

	t.Run("long TMPDIR: SPA page renders in the browser", func(t *testing.T) {
		r := request(t, unix, http.MethodPost, unixPostScrape, map[string]any{"url": fx.base + "/spa.html"}, nil)
		expectStatus(t, r, http.StatusOK)
		var got wireScrape
		if !decodeJSON(t, r.body, &got) {
			return
		}
		if !strings.Contains(got.Data.Markdown, "Rendered by script") {
			t.Errorf("markdown lacks the script output: %s", clip([]byte(got.Data.Markdown)))
		}
		if !got.Data.Metadata.Escalated {
			t.Errorf("metadata.escalated is false")
		}
	})

	t.Run("long TMPDIR: per-launch directory exists while the daemon runs", func(t *testing.T) {
		for _, entry := range dirEntries(t, base) {
			if entry.IsDir() {
				return
			}
		}
		t.Errorf("no per-launch directory below %s while the daemon runs", base)
	})

	t.Run("long TMPDIR: SIGTERM exits 0 and leaves no Chromium directory", func(t *testing.T) {
		if err := daemon.cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatalf("send SIGTERM: %v", err)
		}
		if !eventually(daemonStopTimeout, daemon.exited) {
			t.Fatalf("serve did not exit within %s; log tail:\n%s", daemonStopTimeout, tail(daemon.logPath))
		}
		if code := daemon.cmd.ProcessState.ExitCode(); code != 0 {
			t.Errorf("serve exit code %d, want 0; log tail:\n%s", code, tail(daemon.logPath))
		}
		if entries := dirEntries(t, base); len(entries) != 0 {
			t.Errorf("entries below %s after the daemon stopped: %v, want none", base, entries)
		}
		var leftover []string
		err := filepath.WalkDir(s.root, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if strings.HasPrefix(d.Name(), "org.chromium.Chromium.") {
				leftover = append(leftover, path)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk the scratch root: %v", err)
		}
		if len(leftover) > 0 {
			t.Errorf("Chromium directories survive the daemon: %q", leftover)
		}
		if !eventually(terminateGrace, func() bool { return len(s.browsers(t)) == 0 }) {
			t.Errorf("browser processes left after the daemon exited: %v", s.browsers(t))
		}
	})
}

// longTempDir creates nested directories with long names below root until the path is at least n bytes, and returns the
// innermost one. The scratch root removes them.
func longTempDir(t testing.TB, root string, n int) string {
	t.Helper()
	dir := root
	for i := 0; len(dir) < n; i++ {
		dir = filepath.Join(dir, "long-tmpdir-segment-"+strconv.Itoa(i)+"-padding-padding")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatalf("create %s: %v", dir, err)
		}
	}
	return dir
}

// dirEntries returns the entries of dir. A directory that does not exist has none.
func dirEntries(t testing.TB, dir string) []fs.DirEntry {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	return entries
}

// TestE2EStrictSSRF starts a daemon without WEBTILE_SCRAPE_ALLOW_PRIVATE and checks that private, loopback, metadata and
// obfuscated targets are refused, that userinfo is an invalid URL, that batches count refusals as failures, and that a
// non-loopback listen address without a token exits with code 2.
func TestE2EStrictSSRF(t *testing.T) {
	s := newSandbox(t)
	fx := newFixture(t)
	daemon, _ := s.startTCPServe(t, false)
	unix := s.unixClient()
	awaitLive(t, daemon, unix, unixLivenessURL)

	cases := []struct {
		label string
		url   string
		code  string
		want  int
	}{
		{label: "metadata address", url: "http://169.254.169.254/latest/meta-data/", code: "SSRF_BLOCKED", want: http.StatusForbidden},
		{label: "loopback fixture", url: fx.base + "/static.html", code: "SSRF_BLOCKED", want: http.StatusForbidden},
		{label: "localhost name", url: "http://localhost:" + fx.port + "/static.html", code: "SSRF_BLOCKED", want: http.StatusForbidden},
		{label: "decimal ip", url: "http://2130706433:" + fx.port + "/static.html", code: "SSRF_BLOCKED", want: http.StatusForbidden},
		{label: "ipv6 mapped", url: "http://[::ffff:127.0.0.1]:" + fx.port + "/static.html", code: "SSRF_BLOCKED", want: http.StatusForbidden},
		{label: "userinfo", url: "http://user:pw@example.com/", code: "INVALID_URL", want: http.StatusBadRequest}, //nolint:gosec // G101: a fake userinfo URL that the daemon must refuse.
	}
	for _, tc := range cases {
		t.Run("strict SSRF: "+tc.label+" refused", func(t *testing.T) {
			r := request(t, unix, http.MethodPost, unixPostScrape, map[string]any{"url": tc.url}, nil)
			expectError(t, r, tc.want, tc.code)
		})
	}

	t.Run("strict batch: every private url counted as failed with SSRF_BLOCKED", func(t *testing.T) {
		r := request(t, unix, http.MethodPost, unixPostBatch, map[string]any{
			"urls": []string{fx.base + "/static.html", "http://10.0.0.1/"},
		}, nil)
		expectStatus(t, r, http.StatusOK)
		var got wireBatch
		if !decodeJSON(t, r.body, &got) {
			return
		}
		if got.Summary.Failed != 2 {
			t.Errorf("summary.failed %d, want 2", got.Summary.Failed)
		}
		if len(got.Results) != 2 {
			t.Fatalf("%d results, want 2", len(got.Results))
		}
		for _, item := range got.Results {
			if item.ErrorCode != "SSRF_BLOCKED" {
				t.Errorf("%s: errorCode %q, want SSRF_BLOCKED", item.URL, item.ErrorCode)
			}
		}
	})

	t.Run("serve --listen 0.0.0.0 without token exits 2", func(t *testing.T) {
		res := s.runCLI(t, s.env(false), "serve", "--listen", "0.0.0.0:0")
		if res.code != 2 {
			t.Errorf("exit code %d, want 2; stderr: %s", res.code, clip([]byte(res.stderr)))
		}
	})

	t.Run("strict daemon stops on SIGTERM with exit 0", func(t *testing.T) {
		if err := daemon.cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatalf("send SIGTERM: %v", err)
		}
		if !eventually(daemonStopTimeout, daemon.exited) {
			t.Fatalf("serve did not exit within %s; log tail:\n%s", daemonStopTimeout, tail(daemon.logPath))
		}
		if code := daemon.cmd.ProcessState.ExitCode(); code != 0 {
			t.Errorf("serve exit code %d, want 0", code)
		}
	})
}

// TestE2EMCP starts two stdio clients of "webtile-scrape mcp" that share one auto-started daemon, and checks the tool list,
// the concurrent browser scrapes, the result shape, the argument errors, the JSON-RPC framing on stdout, the exit at end
// of input, the daemon lifetime, the log location, the browser reap after the idle time, and the stop on SIGTERM.
func TestE2EMCP(t *testing.T) {
	s := newSandbox(t)
	fx := newFixture(t)
	env := s.env(true)

	t.Run("no daemon before mcp", func(t *testing.T) {
		if got := s.autoStartedDaemons(t); len(got) != 0 {
			t.Errorf("auto-started daemons before any mcp client: %v", got)
		}
	})

	a := s.startMCP(t, "mcp-a", env)
	t.Run("mcp A initialize", func(t *testing.T) {
		msg, err := a.initialize()
		if err != nil {
			t.Fatalf("initialize: %v", err)
		}
		if msg.Error != nil {
			t.Fatalf("initialize error %d: %s", msg.Error.Code, msg.Error.Message)
		}
		var result struct {
			ServerInfo struct {
				Name       string `json:"name"`
				Title      string `json:"title"`
				WebsiteURL string `json:"websiteUrl"`
			} `json:"serverInfo"`
		}
		if decodeJSON(t, msg.Result, &result) {
			if result.ServerInfo.Name != "webtile-scrape" {
				t.Errorf("server name %q, want webtile-scrape", result.ServerInfo.Name)
			}
			if result.ServerInfo.Title != "Webtile Scrape" {
				t.Errorf("server title %q, want Webtile Scrape", result.ServerInfo.Title)
			}
			if result.ServerInfo.WebsiteURL != "https://webtile.sh/scrape/" {
				t.Errorf("server websiteUrl %q, want https://webtile.sh/scrape/", result.ServerInfo.WebsiteURL)
			}
		}
	})

	b := s.startMCP(t, "mcp-b", env)
	t.Run("mcp B initialize", func(t *testing.T) {
		msg, err := b.initialize()
		if err != nil {
			t.Fatalf("initialize: %v", err)
		}
		if msg.Error != nil {
			t.Fatalf("initialize error %d: %s", msg.Error.Code, msg.Error.Message)
		}
	})

	t.Run("mcp tools/list has exactly the three tools", func(t *testing.T) {
		msg, err := a.call("tools/list", map[string]any{})
		if err != nil {
			t.Fatalf("tools/list: %v", err)
		}
		var result struct {
			Tools []struct {
				Name  string `json:"name"`
				Title string `json:"title"`
			} `json:"tools"`
		}
		if !decodeJSON(t, msg.Result, &result) {
			return
		}
		wantTitles := map[string]string{
			"map":          "Webtile Map",
			"scrape":       "Webtile Scrape",
			"scrape_batch": "Webtile Scrape Batch",
		}
		names := make([]string, 0, len(result.Tools))
		for _, tool := range result.Tools {
			names = append(names, tool.Name)
			if wantTitle := wantTitles[tool.Name]; tool.Title != wantTitle {
				t.Errorf("tool %q title = %q, want %q", tool.Name, tool.Title, wantTitle)
			}
		}
		slices.Sort(names)
		want := []string{"map", "scrape", "scrape_batch"}
		if !slices.Equal(names, want) {
			t.Errorf("tools %v, want %v", names, want)
		}
	})

	t.Run("exactly one auto-started daemon for two clients", func(t *testing.T) {
		time.Sleep(500 * time.Millisecond)
		if got := s.autoStartedDaemons(t); len(got) != 1 {
			t.Errorf("auto-started daemons %v, want exactly one", got)
		}
	})

	var spaA, spaB toolReply
	t.Run("both clients scrape the SPA concurrently", func(t *testing.T) {
		s.requireBrowser(t)
		var wg sync.WaitGroup
		var errA, errB error
		wg.Add(2)
		go func() {
			defer wg.Done()
			spaA, errA = callTool(a, "scrape", map[string]any{"url": fx.base + "/spa.html"})
		}()
		go func() {
			defer wg.Done()
			spaB, errB = callTool(b, "scrape", map[string]any{"url": fx.base + "/spa.html?x=1"})
		}()
		wg.Wait()
		for name, pair := range map[string]struct {
			reply toolReply
			err   error
		}{"A": {spaA, errA}, "B": {spaB, errB}} {
			if pair.err != nil {
				t.Errorf("client %s: %v", name, pair.err)
				continue
			}
			if pair.reply.isError || !strings.Contains(pair.reply.text(), "Rendered by script") {
				t.Errorf("client %s: isError %v, text %s", name, pair.reply.isError, clip([]byte(pair.reply.text())))
			}
		}
	})

	t.Run("tool result is one text item, no structuredContent", func(t *testing.T) {
		s.requireBrowser(t)
		if len(spaA.content) != 1 || spaA.content[0].Type != "text" {
			t.Errorf("content %+v, want one text item", spaA.content)
		}
		if _, ok := spaA.keys["structuredContent"]; ok {
			t.Errorf("result carries structuredContent")
		}
	})

	t.Run("tool result is minified JSON", func(t *testing.T) {
		s.requireBrowser(t)
		text := []byte(spaA.text())
		if !json.Valid(text) {
			t.Fatalf("result text is not JSON: %s", clip(text))
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, text); err != nil {
			t.Fatalf("compact: %v", err)
		}
		if !bytes.Equal(compact.Bytes(), text) {
			t.Errorf("result text is not minified: %s", clip(text))
		}
	})

	t.Run("one shared browser process tree", func(t *testing.T) {
		s.requireBrowser(t)
		if got := s.browsers(t); len(got) != 1 {
			t.Errorf("browser processes %v, want exactly one", got)
		}
	})

	t.Run("mcp range violation is isError INVALID_REQUEST", func(t *testing.T) {
		r, err := callTool(b, "scrape", map[string]any{"url": fx.base + "/static.html", "timeoutMs": 5})
		if err != nil {
			t.Fatalf("tools/call: %v", err)
		}
		if !r.isError || !strings.Contains(r.text(), "INVALID_REQUEST") {
			t.Errorf("isError %v, text %s; want isError with INVALID_REQUEST", r.isError, clip([]byte(r.text())))
		}
	})

	t.Run("mcp loopback IPv6 allowed by WEBTILE_SCRAPE_ALLOW_PRIVATE only reaches fetch error (not crash)", func(t *testing.T) {
		r, err := callTool(a, "scrape", map[string]any{"url": "http://[::1]:1/"})
		if err != nil {
			t.Fatalf("tools/call: %v", err)
		}
		if !r.isError || !strings.Contains(r.text(), "FETCH_FAILED") {
			t.Errorf("isError %v, text %s; want isError with FETCH_FAILED", r.isError, clip([]byte(r.text())))
		}
	})

	t.Run("mcp batch returns counts", func(t *testing.T) {
		r, err := callTool(a, "scrape_batch", map[string]any{"urls": []string{fx.base + "/static.html", fx.base + "/other.html"}})
		if err != nil {
			t.Fatalf("tools/call: %v", err)
		}
		if r.isError {
			t.Fatalf("batch is an error: %s", clip([]byte(r.text())))
		}
		var got wireBatch
		if decodeJSON(t, []byte(r.text()), &got) && got.Summary.Succeeded != 2 {
			t.Errorf("summary %+v, want succeeded 2", got.Summary)
		}
	})

	t.Run("mcp map discovers links", func(t *testing.T) {
		r, err := callTool(a, "map", map[string]any{"url": fx.base + "/static.html"})
		if err != nil {
			t.Fatalf("tools/call: %v", err)
		}
		if r.isError {
			t.Fatalf("map is an error: %s", clip([]byte(r.text())))
		}
		if !strings.Contains(r.text(), "/other.html") {
			t.Errorf("map links lack /other.html: %s", clip([]byte(r.text())))
		}
	})

	t.Run("mcp clients exit 0 on end of input", func(t *testing.T) {
		codeA := a.finish(t)
		codeB := b.finish(t)
		if codeA != 0 || codeB != 0 {
			t.Errorf("exit codes A %d, B %d, want 0 and 0", codeA, codeB)
		}
	})

	t.Run("mcp stdout has only JSON-RPC lines", func(t *testing.T) {
		for _, c := range []*mcpClient{a, b} {
			for _, line := range c.received {
				var frame struct {
					JSONRPC string `json:"jsonrpc"`
				}
				if err := json.Unmarshal([]byte(line), &frame); err != nil || frame.JSONRPC != "2.0" {
					t.Errorf("%s stdout line is not a JSON-RPC frame: %s", c.proc.name, clip([]byte(line)))
				}
			}
		}
	})

	t.Run("daemon survives its clients", func(t *testing.T) {
		time.Sleep(500 * time.Millisecond)
		if got := s.autoStartedDaemons(t); len(got) != 1 {
			t.Errorf("auto-started daemons %v after the clients exited, want exactly one", got)
		}
	})

	t.Run("daemon log under the (overridden) cache dir", func(t *testing.T) {
		logPath := filepath.Join(s.cacheDir, "webtile", "scrape", "daemon.log")
		if _, err := os.Stat(logPath); err != nil {
			t.Errorf("daemon log: %v", err)
		}
	})

	t.Run("browser reaped after idle", func(t *testing.T) {
		s.requireBrowser(t)
		if !eventually(browserReapTimeout, func() bool { return len(s.browsers(t)) == 0 }) {
			t.Errorf("browser still running %s after the last render: %v", browserReapTimeout, s.browsers(t))
		}
	})

	t.Run("daemon stops on SIGTERM and socket is gone", func(t *testing.T) {
		for _, pid := range s.autoStartedDaemons(t) {
			_ = syscall.Kill(pid, syscall.SIGTERM)
		}
		if !eventually(daemonStopTimeout, func() bool { return len(s.autoStartedDaemons(t)) == 0 }) {
			t.Errorf("auto-started daemon still running after SIGTERM: %v", s.autoStartedDaemons(t))
		}
		if _, err := os.Stat(s.socketPath()); err == nil {
			t.Errorf("socket %s still exists after the daemon stopped", s.socketPath())
		}
	})
}

// TestE2EStandalone runs "webtile-scrape mcp --standalone", which serves the tools in-process with no daemon, and checks that
// it scrapes a page, starts no daemon, and exits 0 at end of input.
func TestE2EStandalone(t *testing.T) {
	s := newSandbox(t)
	fx := newFixture(t)
	c := s.startMCP(t, "mcp-standalone", s.env(true), "--standalone")

	t.Run("mcp --standalone scrapes without a daemon", func(t *testing.T) {
		if _, err := c.initialize(); err != nil {
			t.Fatalf("initialize: %v", err)
		}
		r, err := callTool(c, "scrape", map[string]any{"url": fx.base + "/static.html"})
		if err != nil {
			t.Fatalf("tools/call: %v", err)
		}
		if r.isError || !strings.Contains(r.text(), "Static heading") {
			t.Errorf("isError %v, text %s", r.isError, clip([]byte(r.text())))
		}
		if got := s.autoStartedDaemons(t); len(got) != 0 {
			t.Errorf("standalone started daemons %v", got)
		}
	})

	t.Run("standalone exits 0", func(t *testing.T) {
		if code := c.finish(t); code != 0 {
			t.Errorf("exit code %d, want 0", code)
		}
	})
}
