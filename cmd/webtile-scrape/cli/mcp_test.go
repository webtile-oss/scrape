package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/webtile-oss/scrape/internal/client"
	"github.com/webtile-oss/scrape/internal/config"
	"github.com/webtile-oss/scrape/internal/daemon"
	"github.com/webtile-oss/scrape/internal/httpapi"
	"github.com/webtile-oss/scrape/internal/mapcrawl"
	"github.com/webtile-oss/scrape/internal/mcpserver"
	"github.com/webtile-oss/scrape/internal/metrics"
	"github.com/webtile-oss/scrape/internal/pipeline"
	"github.com/webtile-oss/scrape/internal/service"
)

// mcpMaxSocketPathBytes is the longest socket path that the kernel accepts, less the terminating byte.
const mcpMaxSocketPathBytes = 100

// mcpCommandTimeout bounds every wait on the command in these tests.
const mcpCommandTimeout = 15 * time.Second

// mcpRuntimeTools are the tool names that the MCP server must list.
var mcpRuntimeTools = []string{"scrape", "scrape_batch", "map"}

// mcpSocketPath returns a socket path that the kernel accepts. The path under a private temporary directory is used when it
// is short enough; otherwise a short directory under GOTMPDIR is created. When the test ends, the socket and the lock file
// are removed by their exact paths, and then the directory, which must be empty by then.
func mcpSocketPath(t *testing.T) string {
	t.Helper()
	path := filepath.Join(mcpPrivateTempDir(t), "m.sock")
	if len(path) <= mcpMaxSocketPathBytes {
		return path
	}
	dir, err := os.MkdirTemp(os.Getenv("GOTMPDIR"), "s")
	if err != nil {
		t.Fatalf("create short socket directory: %v", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // G302: a directory needs the owner execute bit; 0700 is the private mode.
		t.Fatalf("restrict socket directory %s: %v", dir, err)
	}
	t.Cleanup(func() {
		_ = os.Remove(filepath.Join(dir, "m.sock"))      //nolint:gosec // G703: dir is the directory that MkdirTemp just created for this test.
		_ = os.Remove(filepath.Join(dir, "daemon.lock")) //nolint:gosec // G703: dir is the directory that MkdirTemp just created for this test.
		_ = os.Remove(dir)                               //nolint:gosec // G703: dir is the directory that MkdirTemp just created for this test.
	})
	return filepath.Join(dir, "m.sock")
}

// mcpPrivateTempDir returns a temporary directory with mode 0700, which the daemon requires of the directory that holds its
// socket and lock. t.TempDir creates its subdirectories with the umask applied, so the mode is set explicitly.
func mcpPrivateTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // G302: a directory needs the owner execute bit; 0700 is the private mode.
		t.Fatalf("restrict temporary directory %s: %v", dir, err)
	}
	return dir
}

// isolateMCPRuntime points the runtime and cache directories at fresh temporary directories. The tests must not run in
// parallel with each other, because they change the package-level seams.
func isolateMCPRuntime(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
}

// mcpGetenv returns a getenv function that reads values; a missing key reads as empty.
func mcpGetenv(values map[string]string) func(string) string {
	return func(key string) string {
		return values[key]
	}
}

// mcpDiscardLogger returns a logger that discards its output.
func mcpDiscardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// mcpFakeService is a service.Service that records the URLs it scrapes and answers every scrape with a fixed page.
type mcpFakeService struct {
	mu       sync.Mutex
	scrapes  []string
	batchFn  func(context.Context, service.BatchRequest) (*service.BatchResult, error)
	mapFn    func(context.Context, mapcrawl.Request) (*mapcrawl.Result, error)
	readyDoc service.Readiness
}

// Scrape records the URL and answers with a page whose markdown holds markup characters.
func (f *mcpFakeService) Scrape(_ context.Context, req pipeline.Request) (*pipeline.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scrapes = append(f.scrapes, req.URL)
	return &pipeline.Result{Markdown: "# Fake <page> & more"}, nil
}

// Batch answers with the batch function, or with an empty result.
func (f *mcpFakeService) Batch(ctx context.Context, req service.BatchRequest) (*service.BatchResult, error) {
	if f.batchFn != nil {
		return f.batchFn(ctx, req)
	}
	return &service.BatchResult{}, nil
}

// Map answers with the map function, or with an empty result.
func (f *mcpFakeService) Map(ctx context.Context, req mapcrawl.Request) (*mapcrawl.Result, error) {
	if f.mapFn != nil {
		return f.mapFn(ctx, req)
	}
	return &mapcrawl.Result{}, nil
}

// Health reports a live service.
func (f *mcpFakeService) Health() service.Health {
	return service.Health{Status: "ok", Version: "test"}
}

// Ready returns the configured readiness document.
func (f *mcpFakeService) Ready() service.Readiness {
	return f.readyDoc
}

// Metrics returns an empty snapshot.
func (f *mcpFakeService) Metrics() metrics.Snapshot {
	return metrics.Snapshot{}
}

// scrapedURLs returns a copy of the URLs scraped so far.
func (f *mcpFakeService) scrapedURLs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.scrapes)
}

// startMCPDaemon runs the daemon on a loopback ephemeral TCP port and on socketPath, serving svc through the REST handler.
// The daemon stops when parent ends or when the test ends. It returns once both listeners are up. It reports failure through
// its error, so the spawn fake can call it.
func startMCPDaemon(parent context.Context, t *testing.T, socketPath string, svc service.Service) error {
	t.Helper()
	return startMCPDaemonWith(parent, t, socketPath, httpapi.NewHandler(httpapi.Config{Service: svc, Logger: mcpDiscardLogger()}))
}

// startMCPDaemonWith is startMCPDaemon with the handler that both listeners serve.
func startMCPDaemonWith(parent context.Context, t *testing.T, socketPath string, handler http.Handler) error {
	t.Helper()
	spillRoot := filepath.Join(t.TempDir(), "spill")
	runCtx, cancel := context.WithCancel(parent)
	listening := make(chan struct{}, 1)
	runDone := make(chan struct{})
	var runErr error
	go func() {
		defer close(runDone)
		runErr = daemon.Run(runCtx, daemon.Options{
			Listen:      "127.0.0.1:0",
			SocketPath:  socketPath,
			SpillRoot:   spillRoot,
			Logger:      mcpDiscardLogger(),
			OnListening: func(_, _ string) { listening <- struct{}{} },
		}, handler, handler)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-runDone:
		case <-time.After(30 * time.Second):
			t.Error("fake daemon did not stop")
		}
	})
	select {
	case <-listening:
		return nil
	case <-runDone:
		return fmt.Errorf("fake daemon returned before listening: %w", runErr)
	case <-time.After(10 * time.Second):
		return errors.New("fake daemon did not listen")
	}
}

// withMCPSpawn replaces the daemon spawn for the rest of the test.
func withMCPSpawn(t *testing.T, spawn func(ctx context.Context, exe string, args []string, env []string, logPath string) error) {
	t.Helper()
	prev := mcpSpawn
	t.Cleanup(func() { mcpSpawn = prev })
	mcpSpawn = spawn
}

// withStandaloneBackend replaces the in-process backend factory for the rest of the test.
func withStandaloneBackend(t *testing.T, build func(ctx context.Context, cfg config.Config, logger *slog.Logger) (mcpserver.Backend, func() error, error)) {
	t.Helper()
	prev := newStandaloneBackend
	t.Cleanup(func() { newStandaloneBackend = prev })
	newStandaloneBackend = build
}

// frameRecorder forwards every write to w and keeps a copy, so a test can check every byte that the command wrote to
// stdout.
type frameRecorder struct {
	w   io.Writer
	mu  sync.Mutex
	buf bytes.Buffer
}

// Write records p and forwards it to the wrapped writer.
func (r *frameRecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	r.buf.Write(p)
	r.mu.Unlock()
	return r.w.Write(p)
}

// String returns everything written so far.
func (r *frameRecorder) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.String()
}

// requireOnlyJSONRPCFrames fails the test unless every line of stdout is one JSON-RPC 2.0 object.
func requireOnlyJSONRPCFrames(t *testing.T, stdout string) {
	t.Helper()
	if stdout == "" {
		t.Fatal("stdout is empty; the server wrote no frames")
	}
	for line := range strings.SplitSeq(strings.TrimSuffix(stdout, "\n"), "\n") {
		var frame struct {
			JSONRPC string `json:"jsonrpc"`
		}
		if err := json.Unmarshal([]byte(line), &frame); err != nil || frame.JSONRPC != "2.0" {
			t.Errorf("stdout line %q is not a JSON-RPC 2.0 frame", line)
		}
	}
}

// connectMCP connects an MCP client to the command over the pipes and returns its session.
func connectMCP(t *testing.T, stdinW *io.PipeWriter, stdoutR *io.PipeReader) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "v0.0.1"}, nil)
	session, err := client.Connect(t.Context(), &mcp.IOTransport{Reader: stdoutR, Writer: stdinW}, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	return session
}

// requireToolNames fails the test unless the session lists exactly the three Webtile Scrape tools.
func requireToolNames(t *testing.T, session *mcp.ClientSession) {
	t.Helper()
	result, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	var names []string
	for _, tool := range result.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	want := slices.Clone(mcpRuntimeTools)
	slices.Sort(want)
	if !reflect.DeepEqual(names, want) {
		t.Errorf("tools = %v, want %v", names, want)
	}
}

// TestMCPStdioOverDaemon runs the command with a daemon that the spawn fake starts. It checks the spawned command line,
// the MCP handshake and tool list, a scrape that reaches the daemon's service through the socket, that stdout holds only
// JSON-RPC frames, and that the command exits 0 when the client closes stdin.
func TestMCPStdioOverDaemon(t *testing.T) {
	isolateMCPRuntime(t)
	sock := mcpSocketPath(t)
	svc := &mcpFakeService{}
	var spawnedArgs []string
	withMCPSpawn(t, func(ctx context.Context, _ string, args []string, _ []string, _ string) error {
		spawnedArgs = append([]string(nil), args...)
		return startMCPDaemon(ctx, t, sock, svc)
	})

	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	stdout := &frameRecorder{w: stdoutW}
	var stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- executeMCP(t.Context(), []string{"--socket", sock, "--listen", "127.0.0.1:0"}, mcpGetenv(nil), stdinR, stdout, &stderr)
		_ = stdoutW.Close()
	}()

	session := connectMCP(t, stdinW, stdoutR)
	requireToolNames(t, session)
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "scrape",
		Arguments: json.RawMessage(`{"url":"https://example.test/page"}`),
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if result.IsError {
		t.Fatalf("CallTool returned isError: %v", result.Content)
	}
	if len(result.Content) != 2 {
		t.Fatalf("len(Content) = %d, want 2 (metadata envelope + raw markdown)", len(result.Content))
	}
	mdBlock, ok := result.Content[1].(*mcp.TextContent)
	if !ok || mdBlock.Text != "# Fake <page> & more" {
		t.Errorf("markdown block = %v, want the raw markdown from the daemon's service", result.Content)
	}
	if got := svc.scrapedURLs(); !slices.Equal(got, []string{"https://example.test/page"}) {
		t.Errorf("daemon service scraped %v, want the requested URL", got)
	}

	_ = session.Close()
	_ = stdinW.Close()
	code := waitMCPExit(t, done)
	if code != exitOK {
		t.Fatalf("exit code = %d, want %d; stderr: %s", code, exitOK, stderr.String())
	}
	wantArgs := []string{"serve", "--auto-started", "--socket", sock, "--listen", "off"}
	if !reflect.DeepEqual(spawnedArgs, wantArgs) {
		t.Errorf("spawned args = %q, want %q", spawnedArgs, wantArgs)
	}
	requireOnlyJSONRPCFrames(t, stdout.String())
}

// TestMCPReportsAttachFailureInToolResults checks that the server keeps serving when the daemon cannot be started: the
// tools are listed, a tool call returns the start failure as its error text (what the harness shows), and a later call
// attaches once the daemon can start.
func TestMCPReportsAttachFailureInToolResults(t *testing.T) {
	isolateMCPRuntime(t)
	sock := mcpSocketPath(t)
	svc := &mcpFakeService{}
	var fail atomic.Bool
	fail.Store(true)
	withMCPSpawn(t, func(ctx context.Context, _ string, _ []string, _ []string, _ string) error {
		if fail.Load() {
			return errors.New("no such binary")
		}
		return startMCPDaemon(ctx, t, sock, svc)
	})

	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	var stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- executeMCP(t.Context(), []string{"--socket", sock}, mcpGetenv(nil), stdinR, stdoutW, &stderr)
		_ = stdoutW.Close()
	}()

	session := connectMCP(t, stdinW, stdoutR)
	requireToolNames(t, session)
	call := func() *mcp.CallToolResult {
		t.Helper()
		res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "scrape", Arguments: json.RawMessage(`{"url":"https://example.test/page"}`)})
		if err != nil {
			t.Fatalf("CallTool: %v", err)
		}
		return res
	}
	res := call()
	text, _ := res.Content[0].(*mcp.TextContent)
	if !res.IsError || text == nil || !strings.Contains(text.Text, "cannot reach the shared webtile-scrape daemon") || !strings.Contains(text.Text, "no such binary") {
		t.Fatalf("tool result = %+v, want an error naming the start failure", res.Content)
	}

	fail.Store(false)
	if res := call(); res.IsError {
		t.Fatalf("second call should attach once the daemon starts: %+v", res.Content)
	}
	_ = session.Close()
	_ = stdinW.Close()
	if code := waitMCPExit(t, done); code != exitOK {
		t.Fatalf("exit code = %d; stderr: %s", code, stderr.String())
	}
}

// waitMCPExit waits for the command to return and returns its exit code.
func waitMCPExit(t *testing.T, done <-chan int) int {
	t.Helper()
	select {
	case code := <-done:
		return code
	case <-time.After(mcpCommandTimeout):
		t.Fatalf("the mcp command did not return within %s", mcpCommandTimeout)
		return 0
	}
}

// TestMCPStandaloneServesWithoutDaemon runs --standalone with a fake backend. It checks that no daemon is spawned, that
// the tools are listed, that stdout holds only JSON-RPC frames, and that the command exits 0 at the end of input.
func TestMCPStandaloneServesWithoutDaemon(t *testing.T) {
	isolateMCPRuntime(t)
	var built atomic.Bool
	withStandaloneBackend(t, func(context.Context, config.Config, *slog.Logger) (mcpserver.Backend, func() error, error) {
		built.Store(true)
		return &mcpFakeService{}, func() error { return nil }, nil
	})
	var spawns atomic.Int32
	withMCPSpawn(t, func(context.Context, string, []string, []string, string) error {
		spawns.Add(1)
		return errors.New("standalone must not spawn a daemon")
	})

	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	stdout := &frameRecorder{w: stdoutW}
	var stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- executeMCP(t.Context(), []string{"--standalone"}, mcpGetenv(nil), stdinR, stdout, &stderr)
		_ = stdoutW.Close()
	}()

	session := connectMCP(t, stdinW, stdoutR)
	requireToolNames(t, session)
	_ = session.Close()
	_ = stdinW.Close()
	if code := waitMCPExit(t, done); code != exitOK {
		t.Fatalf("exit code = %d, want %d; stderr: %s", code, exitOK, stderr.String())
	}
	if !built.Load() {
		t.Error("the standalone backend was not built")
	}
	if n := spawns.Load(); n != 0 {
		t.Errorf("standalone spawned %d daemons, want none", n)
	}
	requireOnlyJSONRPCFrames(t, stdout.String())
}

// TestMCPCancelEndsServer checks that cancelling the context, as a signal does, ends the server with exit code 0.
func TestMCPCancelEndsServer(t *testing.T) {
	isolateMCPRuntime(t)
	withStandaloneBackend(t, func(context.Context, config.Config, *slog.Logger) (mcpserver.Backend, func() error, error) {
		return &mcpFakeService{}, func() error { return nil }, nil
	})
	stdinR, stdinW := io.Pipe()
	t.Cleanup(func() { _ = stdinW.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	var stdout, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- executeMCP(ctx, []string{"--standalone"}, mcpGetenv(nil), stdinR, &stdout, &stderr)
	}()
	cancel()
	if code := waitMCPExit(t, done); code != exitOK {
		t.Fatalf("exit code = %d after cancel, want %d; stderr: %s", code, exitOK, stderr.String())
	}
}

// TestMCPFlagAndEnvPrecedence checks that flags override WEBTILE_SCRAPE_* variables, that variables override the defaults, and
// that an explicit empty flag still wins over its variable.
func TestMCPFlagAndEnvPrecedence(t *testing.T) {
	isolateMCPRuntime(t)
	defaultSocket := daemon.DefaultSocketPath()
	tests := []struct {
		name string
		args []string
		env  map[string]string
		want mcpSettings
	}{
		{
			name: "defaults",
			want: mcpSettings{socket: defaultSocket, listen: mcpDefaultListen},
		},
		{
			name: "variables override defaults",
			env: map[string]string{
				mcpEnvSocket:    "/env/s.sock",
				mcpEnvListen:    "127.0.0.1:5555",
				mcpEnvAuthToken: "env-token",
			},
			want: mcpSettings{socket: "/env/s.sock", listen: "127.0.0.1:5555", authToken: "env-token"},
		},
		{
			name: "flags override variables",
			args: []string{"--socket", "/flag/s.sock", "--listen", "127.0.0.1:6666", "--auth-token", "flag-token"},
			env: map[string]string{
				mcpEnvSocket:    "/env/s.sock",
				mcpEnvListen:    "127.0.0.1:5555",
				mcpEnvAuthToken: "env-token",
			},
			want: mcpSettings{socket: "/flag/s.sock", listen: "127.0.0.1:6666", authToken: "flag-token"},
		},
		{
			name: "explicit empty flag wins over its variable",
			args: []string{"--socket", ""},
			env:  map[string]string{mcpEnvSocket: "/env/s.sock"},
			want: mcpSettings{socket: "", listen: mcpDefaultListen},
		},
		{
			name: "standalone and tcp flags",
			args: []string{"--standalone", "--tcp"},
			want: mcpSettings{standalone: true, tcp: true, socket: defaultSocket, listen: mcpDefaultListen},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fs := flag.NewFlagSet("webtile-scrape mcp", flag.ContinueOnError)
			fs.SetOutput(io.Discard)
			values := bindMCPFlags(fs)
			if err := fs.Parse(tt.args); err != nil {
				t.Fatalf("Parse(%q): %v", tt.args, err)
			}
			got := values.resolve(fs, mcpGetenv(tt.env))
			if got != tt.want {
				t.Errorf("settings = %+v\nwant %+v", got, tt.want)
			}
		})
	}
}

// TestMCPSettingsValidate checks which settings are refused before anything starts.
func TestMCPSettingsValidate(t *testing.T) {
	tests := []struct {
		name    string
		s       mcpSettings
		wantErr bool
	}{
		{name: "loopback without token", s: mcpSettings{listen: "127.0.0.1:4242"}},
		{name: "non-loopback needs a token", s: mcpSettings{listen: "0.0.0.0:4242"}, wantErr: true},
		{name: "non-loopback with a token", s: mcpSettings{listen: "0.0.0.0:4242", authToken: "t"}},
		{name: "standalone ignores listen", s: mcpSettings{standalone: true, listen: "0.0.0.0:4242"}},
		{name: "unparseable listen", s: mcpSettings{listen: "garbage"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.s.validate()
			if (err != nil) != tt.wantErr {
				t.Errorf("validate(%+v) = %v, wantErr %v", tt.s, err, tt.wantErr)
			}
		})
	}
}

// TestMCPExitCodes checks the exit codes of the usage errors (2), a daemon that cannot be reached (1) and a standalone
// backend that cannot be built (1). None of these runs starts a server.
func TestMCPExitCodes(t *testing.T) {
	t.Run("bad flag", func(t *testing.T) {
		isolateMCPRuntime(t)
		var stdout, stderr bytes.Buffer
		code := executeMCP(t.Context(), []string{"--no-such-flag"}, mcpGetenv(nil), strings.NewReader(""), &stdout, &stderr)
		if code != exitUsage {
			t.Errorf("exit code = %d, want %d", code, exitUsage)
		}
		if stdout.Len() != 0 {
			t.Errorf("stdout = %q, want nothing", stdout.String())
		}
	})

	t.Run("non-loopback without token", func(t *testing.T) {
		isolateMCPRuntime(t)
		var spawns atomic.Int32
		withMCPSpawn(t, func(context.Context, string, []string, []string, string) error {
			spawns.Add(1)
			return nil
		})
		var stdout, stderr bytes.Buffer
		code := executeMCP(t.Context(), []string{"--listen", "0.0.0.0:4242"}, mcpGetenv(nil), strings.NewReader(""), &stdout, &stderr)
		if code != exitUsage {
			t.Errorf("exit code = %d, want %d; stderr: %s", code, exitUsage, stderr.String())
		}
		if !strings.Contains(stderr.String(), "--auth-token") {
			t.Errorf("stderr %q does not name --auth-token", stderr.String())
		}
		if n := spawns.Load(); n != 0 {
			t.Errorf("spawns = %d, want none for a non-loopback address", n)
		}
	})

	t.Run("daemon cannot be reached", func(t *testing.T) {
		isolateMCPRuntime(t)
		withMCPSpawn(t, func(context.Context, string, []string, []string, string) error {
			return errors.New("no such binary")
		})
		var stdout, stderr bytes.Buffer
		code := executeMCP(t.Context(), []string{"--tcp", "--listen", "127.0.0.1:0"}, mcpGetenv(nil), strings.NewReader(""), &stdout, &stderr)
		if code != exitOK {
			t.Errorf("exit code = %d, want %d; stderr: %s", code, exitOK, stderr.String())
		}
		if !strings.Contains(stderr.String(), "no such binary") {
			t.Errorf("stderr %q does not carry the start failure", stderr.String())
		}
		if stdout.Len() != 0 {
			t.Errorf("stdout = %q, want nothing", stdout.String())
		}
	})

	t.Run("standalone backend fails", func(t *testing.T) {
		isolateMCPRuntime(t)
		withStandaloneBackend(t, func(context.Context, config.Config, *slog.Logger) (mcpserver.Backend, func() error, error) {
			return nil, nil, errors.New("no fetcher")
		})
		var stdout, stderr bytes.Buffer
		code := executeMCP(t.Context(), []string{"--standalone"}, mcpGetenv(nil), strings.NewReader(""), &stdout, &stderr)
		if code != exitFailure {
			t.Errorf("exit code = %d, want %d; stderr: %s", code, exitFailure, stderr.String())
		}
	})
}

// TestExecuteDispatchesMCP checks that the top-level dispatch hands "mcp" to the mcp command. An unknown flag makes the
// command exit 2 while it parses its flags, before it reads stdin, resolves the environment or starts anything.
func TestExecuteDispatchesMCP(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Execute([]string{"mcp", "--no-such-flag"}, &stdout, &stderr)
	if code != exitUsage {
		t.Fatalf("exit code = %d, want %d; stderr: %s", code, exitUsage, stderr.String())
	}
	if !strings.Contains(stderr.String(), "no-such-flag") {
		t.Errorf("stderr %q does not name the unknown flag", stderr.String())
	}
	if stdout.Len() != 0 {
		t.Errorf("stdout = %q, want nothing", stdout.String())
	}
}

// closeAfterAnswer answers every request with Connection: close, so that the client keeps no idle connection to a daemon that
// stops. A pooled connection to a stopped daemon would make the next call fail after its request was sent, which is not an
// unreachable daemon.
func closeAfterAnswer(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "close")
		h.ServeHTTP(w, r)
	})
}

// restartableDaemons is the spawn fake of the restart tests. Every spawn starts a daemon on sock, and stopCurrent stops the
// daemon that was started last.
type restartableDaemons struct {
	t      *testing.T
	sock   string
	svc    service.Service
	spawns atomic.Int32
	mu     sync.Mutex
	stops  []context.CancelFunc
}

// spawn counts the spawn and starts a daemon that runs until stopCurrent is called or the test ends.
func (d *restartableDaemons) spawn(spawnCtx context.Context, _ string, _ []string, _ []string, _ string) error {
	d.spawns.Add(1)
	ctx, stop := context.WithCancel(context.WithoutCancel(spawnCtx))
	d.mu.Lock()
	d.stops = append(d.stops, stop)
	d.mu.Unlock()
	handler := httpapi.NewHandler(httpapi.Config{Service: d.svc, Logger: mcpDiscardLogger()})
	return startMCPDaemonWith(ctx, d.t, d.sock, closeAfterAnswer(handler))
}

// stopCurrent stops the daemon that was started last and waits until its socket file is gone.
func (d *restartableDaemons) stopCurrent(t *testing.T) {
	t.Helper()
	d.mu.Lock()
	stop := d.stops[len(d.stops)-1]
	d.mu.Unlock()
	stop()
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, err := os.Lstat(d.sock)
		if errors.Is(err, fs.ErrNotExist) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("socket %s is still there after the daemon stopped", d.sock)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestMCPRestartsDaemonThatStopped stops the daemon between two calls of one stdio session. The second call must succeed
// after exactly one more spawn, and a third call must not spawn again.
func TestMCPRestartsDaemonThatStopped(t *testing.T) {
	isolateMCPRuntime(t)
	sock := mcpSocketPath(t)
	svc := &mcpFakeService{}
	daemons := &restartableDaemons{t: t, sock: sock, svc: svc}
	withMCPSpawn(t, daemons.spawn)

	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	stdout := &frameRecorder{w: stdoutW}
	var stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- executeMCP(t.Context(), []string{"--socket", sock, "--listen", "127.0.0.1:0"}, mcpGetenv(nil), stdinR, stdout, &stderr)
		_ = stdoutW.Close()
	}()

	session := connectMCP(t, stdinW, stdoutR)
	scrape := func() {
		t.Helper()
		result, err := session.CallTool(t.Context(), &mcp.CallToolParams{
			Name:      "scrape",
			Arguments: json.RawMessage(`{"url":"https://example.test/page"}`),
		})
		if err != nil {
			t.Fatalf("CallTool: %v", err)
		}
		if result.IsError {
			t.Fatalf("CallTool returned isError: %v", result.Content)
		}
	}
	scrape()
	if n := daemons.spawns.Load(); n != 1 {
		t.Fatalf("spawns before the stop = %d, want 1", n)
	}

	daemons.stopCurrent(t)
	scrape()
	if n := daemons.spawns.Load(); n != 2 {
		t.Errorf("spawns after the restart = %d, want exactly one more than the first start", n)
	}
	scrape()
	if n := daemons.spawns.Load(); n != 2 {
		t.Errorf("spawns after a third call = %d, want no further spawn", n)
	}
	if got := svc.scrapedURLs(); len(got) != 3 {
		t.Errorf("daemon scrapes = %d, want 3", len(got))
	}

	_ = session.Close()
	_ = stdinW.Close()
	if code := waitMCPExit(t, done); code != exitOK {
		t.Fatalf("exit code = %d, want %d; stderr: %s", code, exitOK, stderr.String())
	}
	requireOnlyJSONRPCFrames(t, stdout.String())
}

// deadSocketClient returns a client whose socket file does not exist, so that every call fails to dial.
func deadSocketClient(t *testing.T) *client.Client {
	t.Helper()
	c, err := client.New(client.Options{SocketPath: filepath.Join(mcpPrivateTempDir(t), "gone.sock"), Logger: mcpDiscardLogger()})
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}
	return c
}

// TestDaemonBackendRetriesOnlyOnce checks that a call whose retry also finds the daemon unreachable fails with that error,
// after exactly one restart.
func TestDaemonBackendRetriesOnlyOnce(t *testing.T) {
	t.Parallel()

	var restarts atomic.Int32
	b := newDaemonBackend(deadSocketClient(t), func(context.Context) (*client.Client, error) {
		restarts.Add(1)
		return deadSocketClient(t), nil
	})
	_, err := b.Scrape(t.Context(), pipeline.Request{URL: "https://example.test/"})
	if !errors.Is(err, client.ErrDaemonUnreachable) {
		t.Fatalf("Scrape error = %v, want one that matches ErrDaemonUnreachable", err)
	}
	if n := restarts.Load(); n != 1 {
		t.Errorf("restarts = %d, want exactly 1", n)
	}
}

// TestDaemonBackendDoesNotRetryAnsweredFailures checks that a daemon that answers with an error is not restarted.
func TestDaemonBackendDoesNotRetryAnsweredFailures(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	live, err := client.New(client.Options{BaseURL: srv.URL, Logger: mcpDiscardLogger()})
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}
	var restarts atomic.Int32
	b := newDaemonBackend(live, func(context.Context) (*client.Client, error) {
		restarts.Add(1)
		return live, nil
	})
	_, err = b.Map(t.Context(), mapcrawl.Request{URL: "https://example.test/"})
	if err == nil || errors.Is(err, client.ErrDaemonUnreachable) {
		t.Fatalf("Map error = %v, want the daemon's failure", err)
	}
	if n := restarts.Load(); n != 0 {
		t.Errorf("restarts = %d, want none for a daemon that answered", n)
	}
}

// TestDaemonBackendConcurrentCallsRestartOnce checks that calls that fail at the same time after the daemon exits share one
// restart.
func TestDaemonBackendConcurrentCallsRestartOnce(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(httpapi.NewHandler(httpapi.Config{Service: &mcpFakeService{}, Logger: mcpDiscardLogger()}))
	t.Cleanup(srv.Close)
	var restarts atomic.Int32
	b := newDaemonBackend(deadSocketClient(t), func(context.Context) (*client.Client, error) {
		restarts.Add(1)
		time.Sleep(50 * time.Millisecond)
		return client.New(client.Options{BaseURL: srv.URL, Logger: mcpDiscardLogger()})
	})

	const callers = 4
	errs := make(chan error, callers)
	for range callers {
		go func() {
			_, err := b.Scrape(t.Context(), pipeline.Request{URL: "https://example.test/"})
			errs <- err
		}()
	}
	for range callers {
		if err := <-errs; err != nil {
			t.Errorf("concurrent Scrape: %v", err)
		}
	}
	if n := restarts.Load(); n != 1 {
		t.Errorf("restarts = %d, want exactly 1 for %d concurrent calls", n, callers)
	}
}

// TestMCPForwardsExplicitRuntimeFlags checks that the shared runtime flags that were set explicitly reach the spawned daemon
// as --name=value arguments, and that flags that were not set are not forwarded.
func TestMCPForwardsExplicitRuntimeFlags(t *testing.T) {
	isolateMCPRuntime(t)
	sock := mcpSocketPath(t)
	svc := &mcpFakeService{}
	var spawnedArgs []string
	withMCPSpawn(t, func(ctx context.Context, _ string, args []string, _ []string, _ string) error {
		spawnedArgs = slices.Clone(args)
		return startMCPDaemon(ctx, t, sock, svc)
	})

	var stderr bytes.Buffer
	code := executeMCP(t.Context(), []string{"--socket", sock, "--allow-private", "--max-http", "1"}, mcpGetenv(nil), strings.NewReader(""), io.Discard, &stderr)
	if code != exitOK {
		t.Fatalf("exit code = %d, want %d; stderr: %s", code, exitOK, stderr.String())
	}
	want := []string{"serve", "--auto-started", "--socket", sock, "--listen", "off", "--allow-private=true", "--max-http=1"}
	if !reflect.DeepEqual(spawnedArgs, want) {
		t.Errorf("spawned args = %q\nwant %q", spawnedArgs, want)
	}
}

// TestMCPWarnsWhenDaemonAlreadyRuns checks that runtime flags given to an mcp command that finds a running daemon produce one
// warning naming the flags, and never their values.
func TestMCPWarnsWhenDaemonAlreadyRuns(t *testing.T) {
	isolateMCPRuntime(t)
	sock := mcpSocketPath(t)
	if err := startMCPDaemon(t.Context(), t, sock, &mcpFakeService{}); err != nil {
		t.Fatal(err)
	}
	var spawns atomic.Int32
	withMCPSpawn(t, func(context.Context, string, []string, []string, string) error {
		spawns.Add(1)
		return errors.New("a running daemon must not be spawned over")
	})

	var stderr bytes.Buffer
	code := executeMCP(t.Context(), []string{"--socket", sock, "--browser-bin", "/secret/chrome-bin"}, mcpGetenv(nil), strings.NewReader(""), io.Discard, &stderr)
	if code != exitOK {
		t.Fatalf("exit code = %d, want %d; stderr: %s", code, exitOK, stderr.String())
	}
	if n := spawns.Load(); n != 0 {
		t.Errorf("spawns = %d, want none", n)
	}
	logged := stderr.String()
	if !strings.Contains(logged, "level=WARN") || !strings.Contains(logged, "browser-bin") || !strings.Contains(logged, "cannot take effect") {
		t.Errorf("stderr %q lacks the warning that names browser-bin", logged)
	}
	if strings.Contains(logged, "/secret/chrome-bin") {
		t.Errorf("stderr %q echoes the flag value", logged)
	}
}

// TestMCPStartupProbeOfRemoteDaemonIsBounded checks that a remote daemon that accepts connections and never answers fails
// the mcp command with exit code 1 within the probe timeout, and that no daemon is started for it.
func TestMCPStartupProbeOfRemoteDaemonIsBounded(t *testing.T) {
	isolateMCPRuntime(t)
	prev := remoteProbeTimeout
	remoteProbeTimeout = 200 * time.Millisecond
	t.Cleanup(func() { remoteProbeTimeout = prev })

	// 0.0.0.0 is not a loopback address, so the command takes the remote path, and a dial to it reaches this listener.
	ln, err := net.Listen("tcp", "0.0.0.0:0") //nolint:gosec // G102: a test listener on the wildcard address, so the command sees a non-loopback address; it answers nothing and lives for this test.
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("listen address: %v", err)
	}
	var held []net.Conn
	var heldMu sync.Mutex
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			heldMu.Lock()
			held = append(held, conn)
			heldMu.Unlock()
		}
	}()
	t.Cleanup(func() {
		heldMu.Lock()
		defer heldMu.Unlock()
		for _, conn := range held {
			_ = conn.Close()
		}
	})

	var spawns atomic.Int32
	withMCPSpawn(t, func(context.Context, string, []string, []string, string) error {
		spawns.Add(1)
		return errors.New("a non-loopback daemon must not be started")
	})
	// The probe timeout is 200 ms, so the command must return within a few seconds. A regression that leaves the probe
	// unbounded fails here at the channel, not at the 10 minute limit of go test.
	var stdout, stderr bytes.Buffer
	start := time.Now()
	codes := make(chan int, 1)
	go func() {
		codes <- executeMCP(t.Context(), []string{"--listen", "0.0.0.0:" + port, "--auth-token", "x"}, mcpGetenv(nil), strings.NewReader(""), &stdout, &stderr)
	}()
	var code int
	select {
	case code = <-codes:
	case <-time.After(5 * time.Second):
		t.Fatal("the startup probe of the remote daemon did not return within 5s: the probe is not bounded")
	}
	if code != exitFailure {
		t.Fatalf("exit code = %d, want %d; stderr: %s", code, exitFailure, stderr.String())
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("the probe took %s, want it bounded by the probe timeout", elapsed)
	}
	if !strings.Contains(stderr.String(), "daemon at") {
		t.Errorf("stderr %q does not name the remote daemon", stderr.String())
	}
	if n := spawns.Load(); n != 0 {
		t.Errorf("spawns = %d, want none for a non-loopback address", n)
	}
}

// TestMCPPassesAuthTokenToStartedTCPDaemon checks that the token of a TCP daemon that this command starts reaches the daemon
// as WEBTILE_SCRAPE_AUTH_TOKEN in its environment, and that the token never appears in the command line of the daemon or in the
// command's output. The token comes from the flag or from the variable.
func TestMCPPassesAuthTokenToStartedTCPDaemon(t *testing.T) {
	const token = "tcp-secret-token"
	tests := []struct {
		name string
		args []string
		env  map[string]string
	}{
		{name: "token flag", args: []string{"--tcp", "--listen", "127.0.0.1:0", "--auth-token", token}},
		{name: "token variable", args: []string{"--tcp", "--listen", "127.0.0.1:0"}, env: map[string]string{mcpEnvAuthToken: token}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateMCPRuntime(t)
			var spawnedArgs, spawnedEnv []string
			withMCPSpawn(t, func(_ context.Context, _ string, args, env []string, _ string) error {
				spawnedArgs = slices.Clone(args)
				spawnedEnv = slices.Clone(env)
				return errors.New("stop after recording the spawn")
			})
			var stdout, stderr bytes.Buffer
			code := executeMCP(t.Context(), tt.args, mcpGetenv(tt.env), strings.NewReader(""), &stdout, &stderr)
			if code != exitOK {
				t.Fatalf("exit code = %d, want %d; stderr: %s", code, exitOK, stderr.String())
			}
			if want := []string{mcpEnvAuthToken + "=" + token}; !reflect.DeepEqual(spawnedEnv, want) {
				t.Errorf("spawned env = %q, want %q", spawnedEnv, want)
			}
			for _, arg := range spawnedArgs {
				if strings.Contains(arg, token) {
					t.Errorf("spawned argument %q carries the token", arg)
				}
			}
			if strings.Contains(stderr.String(), token) || strings.Contains(stdout.String(), token) {
				t.Errorf("command output carries the token: stderr %q", stderr.String())
			}
		})
	}
}

// TestMCPSpawnsWithoutTokenEnvironment checks that a daemon started without a token gets no environment entry, and that a
// daemon on the Unix socket gets none even when a token is set, because it listens on no TCP port.
func TestMCPSpawnsWithoutTokenEnvironment(t *testing.T) {
	tests := []struct {
		name string
		args func(t *testing.T) []string
	}{
		{name: "tcp without token", args: func(*testing.T) []string { return []string{"--tcp", "--listen", "127.0.0.1:0"} }},
		{name: "socket with token", args: func(t *testing.T) []string {
			return []string{"--socket", mcpSocketPath(t), "--auth-token", "unused-on-socket"}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateMCPRuntime(t)
			var spawnedEnv []string
			var spawns atomic.Int32
			withMCPSpawn(t, func(_ context.Context, _ string, _, env []string, _ string) error {
				spawns.Add(1)
				spawnedEnv = slices.Clone(env)
				return errors.New("stop after recording the spawn")
			})
			var stdout, stderr bytes.Buffer
			code := executeMCP(t.Context(), tt.args(t), mcpGetenv(nil), strings.NewReader(""), &stdout, &stderr)
			if code != exitOK {
				t.Fatalf("exit code = %d, want %d; stderr: %s", code, exitOK, stderr.String())
			}
			if n := spawns.Load(); n != 1 {
				t.Fatalf("spawns = %d, want 1", n)
			}
			if len(spawnedEnv) != 0 {
				t.Errorf("spawned env = %q, want none", spawnedEnv)
			}
		})
	}
}

// TestMCPWarnsWhenTCPDaemonAlreadyRunsWithToken checks that a token given to an mcp command that finds a running TCP daemon
// produces a warning that names --auth-token and never the token, and that nothing is spawned.
func TestMCPWarnsWhenTCPDaemonAlreadyRunsWithToken(t *testing.T) {
	isolateMCPRuntime(t)
	const token = "running-daemon-token"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"ok","version":"test"}`)
	}))
	t.Cleanup(srv.Close)
	var spawns atomic.Int32
	withMCPSpawn(t, func(context.Context, string, []string, []string, string) error {
		spawns.Add(1)
		return errors.New("a running daemon must not be spawned over")
	})

	var stdout, stderr bytes.Buffer
	code := executeMCP(t.Context(), []string{"--tcp", "--listen", strings.TrimPrefix(srv.URL, "http://"), "--auth-token", token},
		mcpGetenv(nil), strings.NewReader(""), &stdout, &stderr)
	if code != exitOK {
		t.Fatalf("exit code = %d, want %d; stderr: %s", code, exitOK, stderr.String())
	}
	if n := spawns.Load(); n != 0 {
		t.Errorf("spawns = %d, want none", n)
	}
	logged := stderr.String()
	if !strings.Contains(logged, "level=WARN") || !strings.Contains(logged, "auth-token") {
		t.Errorf("stderr %q lacks the warning that names --auth-token", logged)
	}
	if strings.Contains(logged, token) {
		t.Errorf("stderr %q echoes the token", logged)
	}
}

// TestDaemonBackendDoesNotRetryAfterRequestWasSent checks that a daemon which reads a request and then resets the connection
// is reached, so the call is not repeated and the daemon is not started again: the retry is for a daemon that could not be
// reached at all, before any request bytes were sent.
func TestDaemonBackendDoesNotRetryAfterRequestWasSent(t *testing.T) {
	t.Parallel()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var connections atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			connections.Add(1)
			buf := make([]byte, 4096)
			_, _ = conn.Read(buf)
			if tcp, ok := conn.(*net.TCPConn); ok {
				_ = tcp.SetLinger(0)
			}
			_ = conn.Close()
		}
	}()
	live, err := client.New(client.Options{BaseURL: "http://" + ln.Addr().String(), Logger: mcpDiscardLogger()})
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}
	var restarts atomic.Int32
	b := newDaemonBackend(live, func(context.Context) (*client.Client, error) {
		restarts.Add(1)
		return live, nil
	})
	_, err = b.Scrape(t.Context(), pipeline.Request{URL: "https://example.test/"})
	if err == nil || errors.Is(err, client.ErrDaemonUnreachable) {
		t.Fatalf("Scrape error = %v, want the failure of a request that was sent", err)
	}
	if n := restarts.Load(); n != 0 {
		t.Errorf("restarts = %d, want none after the request was sent", n)
	}
	if n := connections.Load(); n != 1 {
		t.Errorf("connections = %d, want exactly 1: the request must not be sent again", n)
	}
}

func TestMCPForwardsEgressRuntimeFlags(t *testing.T) {
	isolateMCPRuntime(t)
	sock := mcpSocketPath(t)
	svc := &mcpFakeService{}
	var spawnedArgs []string
	withMCPSpawn(t, func(ctx context.Context, _ string, args []string, _ []string, _ string) error {
		spawnedArgs = slices.Clone(args)
		return startMCPDaemon(ctx, t, sock, svc)
	})

	wgPath := "/custom/wg.conf"
	var stderr bytes.Buffer
	code := executeMCP(t.Context(), []string{"--socket", sock, "--egress", "wireguard", "--wg-config", wgPath}, mcpGetenv(nil), strings.NewReader(""), io.Discard, &stderr)
	if code != exitOK {
		t.Fatalf("exit code = %d, want %d; stderr: %s", code, exitOK, stderr.String())
	}
	want := []string{"serve", "--auto-started", "--socket", sock, "--listen", "off", "--egress=wireguard", "--wg-config=" + wgPath}
	if !reflect.DeepEqual(spawnedArgs, want) {
		t.Errorf("spawned args = %q\nwant %q", spawnedArgs, want)
	}
}

func TestMCPStandaloneBadWGConfigExits2WithoutSecrets(t *testing.T) {
	isolateMCPRuntime(t)

	clientKeys := newCLITestWGKeys(t)
	peerKeys := newCLITestWGKeys(t)
	pskKeys := newCLITestWGKeys(t)
	missingPath := filepath.Join(t.TempDir(), "missing.conf")

	cases := []struct {
		name    string
		skipWin bool
		path    string
	}{
		{name: "missing wg config", path: missingPath},
		{name: "loose 0644 permissions", skipWin: true, path: writeCLITestWGConfig(t, 0o644, clientKeys, peerKeys, pskKeys, "127.0.0.1:51820")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.skipWin && runtime.GOOS == "windows" {
				t.Skip("POSIX file permissions are not enforced on windows")
			}
			var stdout, stderr bytes.Buffer
			code := executeMCP(t.Context(), []string{"--standalone", "--egress", "wireguard", "--wg-config", tc.path}, mcpGetenv(nil), strings.NewReader(""), &stdout, &stderr)
			if code != exitUsage {
				t.Fatalf("exit code = %d, want %d; stderr: %s", code, exitUsage, stderr.String())
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout = %q, want empty", stdout.String())
			}
			assertNoWGSecrets(t, stderr.String(), clientKeys, peerKeys, pskKeys)
		})
	}
}

func TestMCPEgressFailClosedAgainstExistingDaemon(t *testing.T) {
	const wantMismatch = `the running daemon uses egress "direct" but this command requires "wireguard"; stop it (systemctl --user stop webtile-scrape, or kill the serve process) or start it with --egress wireguard`

	t.Run("mismatch with --egress wireguard fails closed", func(t *testing.T) {
		isolateMCPRuntime(t)
		sock := mcpSocketPath(t)
		if err := startMCPDaemon(t.Context(), t, sock, &mcpFakeService{readyDoc: service.Readiness{Ready: true, EgressMode: "direct"}}); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		code := executeMCP(t.Context(), []string{"--socket", sock, "--egress", "wireguard"}, mcpGetenv(nil), strings.NewReader(""), &stdout, &stderr)
		if code != exitOK {
			t.Fatalf("exit code = %d, want %d (stderr %q)", code, exitOK, stderr.String())
		}
		if stdout.Len() != 0 {
			t.Errorf("stdout = %q, want empty", stdout.String())
		}
		if !strings.Contains(strings.ReplaceAll(stderr.String(), `\"`, `"`), wantMismatch) {
			t.Fatalf("stderr = %q, want %q", stderr.String(), wantMismatch)
		}
	})

	t.Run("env-only WEBTILE_SCRAPE_EGRESS=wireguard fails closed against a direct daemon", func(t *testing.T) {
		isolateMCPRuntime(t)
		sock := mcpSocketPath(t)
		if err := startMCPDaemon(t.Context(), t, sock, &mcpFakeService{readyDoc: service.Readiness{Ready: true, EgressMode: "direct"}}); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		code := executeMCP(t.Context(), []string{"--socket", sock}, mcpGetenv(map[string]string{"WEBTILE_SCRAPE_EGRESS": "wireguard"}), strings.NewReader(""), &stdout, &stderr)
		if code != exitOK {
			t.Fatalf("exit code = %d, want %d (stderr %q)", code, exitOK, stderr.String())
		}
		if !strings.Contains(strings.ReplaceAll(stderr.String(), `\"`, `"`), wantMismatch) {
			t.Fatalf("stderr = %q, want %q", stderr.String(), wantMismatch)
		}
	})

	t.Run("matching wireguard daemon proceeds", func(t *testing.T) {
		isolateMCPRuntime(t)
		sock := mcpSocketPath(t)
		svc := &mcpFakeService{readyDoc: service.Readiness{Ready: true, EgressMode: "wireguard"}}
		if err := startMCPDaemon(t.Context(), t, sock, svc); err != nil {
			t.Fatal(err)
		}
		stdinR, stdinW := io.Pipe()
		stdoutR, stdoutW := io.Pipe()
		stdout := &frameRecorder{w: stdoutW}
		var stderr bytes.Buffer
		done := make(chan int, 1)
		go func() {
			done <- executeMCP(t.Context(), []string{"--socket", sock, "--egress", "wireguard"}, mcpGetenv(nil), stdinR, stdout, &stderr)
			_ = stdoutW.Close()
		}()
		session := connectMCP(t, stdinW, stdoutR)
		res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
			Name:      "scrape",
			Arguments: json.RawMessage(`{"url":"https://example.test/wg"}`),
		})
		if err != nil || res.IsError {
			t.Fatalf("CallTool = (%v, %v), want success", res, err)
		}
		_ = session.Close()
		_ = stdinW.Close()
		if code := waitMCPExit(t, done); code != exitOK {
			t.Fatalf("exit code = %d, want %d; stderr: %s", code, exitOK, stderr.String())
		}
		requireOnlyJSONRPCFrames(t, stdout.String())
	})

	t.Run("readiness query failure fails closed", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			handler http.HandlerFunc
		}{
			{
				name: "500 readiness",
				handler: func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/health/liveness":
						_, _ = io.WriteString(w, `{"status":"ok","version":"test"}`)
					case "/health/readiness":
						w.WriteHeader(http.StatusInternalServerError)
					}
				},
			},
			{
				name: "broken readiness JSON",
				handler: func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/health/liveness":
						_, _ = io.WriteString(w, `{"status":"ok","version":"test"}`)
					case "/health/readiness":
						_, _ = io.WriteString(w, `{bad`)
					}
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				isolateMCPRuntime(t)
				sock := mcpSocketPath(t)
				if err := startMCPDaemonWith(t.Context(), t, sock, tc.handler); err != nil {
					t.Fatal(err)
				}
				var stdout, stderr bytes.Buffer
				code := executeMCP(t.Context(), []string{"--socket", sock, "--egress", "wireguard"}, mcpGetenv(nil), strings.NewReader(""), &stdout, &stderr)
				if code != exitOK {
					t.Fatalf("exit code = %d, want %d; stderr: %s", code, exitOK, stderr.String())
				}
				if stdout.Len() != 0 {
					t.Errorf("stdout = %q, want empty", stdout.String())
				}
			})
		}
	})

	t.Run("started-by-us skips readiness check", func(t *testing.T) {
		isolateMCPRuntime(t)
		sock := mcpSocketPath(t)
		var readinessHits atomic.Int32
		withMCPSpawn(t, func(ctx context.Context, _ string, _ []string, _ []string, _ string) error {
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/health/liveness" {
					_, _ = io.WriteString(w, `{"status":"ok","version":"test"}`)
					return
				}
				if r.URL.Path == "/health/readiness" {
					readinessHits.Add(1)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				httpapi.NewHandler(httpapi.Config{Service: &mcpFakeService{}, Logger: mcpDiscardLogger()}).ServeHTTP(w, r)
			})
			return startMCPDaemonWith(ctx, t, sock, handler)
		})
		var stderr bytes.Buffer
		code := executeMCP(t.Context(), []string{"--socket", sock, "--egress", "wireguard"}, mcpGetenv(nil), strings.NewReader(""), io.Discard, &stderr)
		if code != exitOK {
			t.Fatalf("exit code = %d, want %d; stderr: %s", code, exitOK, stderr.String())
		}
		if hits := readinessHits.Load(); hits != 0 {
			t.Errorf("readiness hits = %d, want 0 when daemon was started by this call", hits)
		}
	})

	t.Run("direct-wanted with wireguard daemon proceeds", func(t *testing.T) {
		isolateMCPRuntime(t)
		sock := mcpSocketPath(t)
		svc := &mcpFakeService{readyDoc: service.Readiness{Ready: true, EgressMode: "wireguard"}}
		if err := startMCPDaemon(t.Context(), t, sock, svc); err != nil {
			t.Fatal(err)
		}
		var stderr bytes.Buffer
		code := executeMCP(t.Context(), []string{"--socket", sock, "--egress", "direct"}, mcpGetenv(nil), strings.NewReader(""), io.Discard, &stderr)
		if code != exitOK {
			t.Fatalf("exit code = %d, want %d; stderr: %s", code, exitOK, stderr.String())
		}
	})

	t.Run("remote daemon enforces wireguard readiness", func(t *testing.T) {
		isolateMCPRuntime(t)

		startRemote := func(t *testing.T, h http.Handler) string {
			t.Helper()
			// Bind wildcard so daemon.IsLoopback treats the address as remote, just like TestMCPStartupProbeOfRemoteDaemonIsBounded.
			ln, err := net.Listen("tcp", "0.0.0.0:0") //nolint:gosec // G102: test-only non-loopback listener for remote daemon path.
			if err != nil {
				t.Fatalf("listen: %v", err)
			}
			srv := httptest.NewUnstartedServer(h)
			_ = srv.Listener.Close()
			srv.Listener = ln
			srv.Start()
			t.Cleanup(srv.Close)
			_, port, err := net.SplitHostPort(ln.Addr().String())
			if err != nil {
				t.Fatalf("split addr: %v", err)
			}
			return "0.0.0.0:" + port
		}

		directAddr := startRemote(t, httpapi.NewHandler(httpapi.Config{
			Service:     &mcpFakeService{readyDoc: service.Readiness{Ready: true, EgressMode: "direct"}},
			AuthToken:   "tok",
			RequireAuth: true,
			Logger:      mcpDiscardLogger(),
		}))
		var stdout, stderr bytes.Buffer
		code := executeMCP(t.Context(), []string{"--listen", directAddr, "--auth-token", "tok", "--egress", "wireguard"}, mcpGetenv(nil), strings.NewReader(""), &stdout, &stderr)
		if code != exitFailure {
			t.Fatalf("remote mismatch exit code = %d, want %d (stderr %q)", code, exitFailure, stderr.String())
		}
		if !slices.Contains(strings.Split(strings.TrimSuffix(stderr.String(), "\n"), "\n"), "webtile-scrape: "+wantMismatch) {
			t.Fatalf("remote mismatch stderr = %q, want line %q", stderr.String(), "webtile-scrape: "+wantMismatch)
		}

		failAddr := startRemote(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/health/liveness":
				_, _ = io.WriteString(w, `{"status":"ok","version":"test"}`)
			case "/health/readiness":
				w.WriteHeader(http.StatusInternalServerError)
			}
		}))
		stdout.Reset()
		stderr.Reset()
		code = executeMCP(t.Context(), []string{"--listen", failAddr, "--auth-token", "tok", "--egress", "wireguard"}, mcpGetenv(nil), strings.NewReader(""), &stdout, &stderr)
		if code != exitFailure {
			t.Fatalf("remote readiness error exit code = %d, want %d (stderr %q)", code, exitFailure, stderr.String())
		}

		wgAddr := startRemote(t, httpapi.NewHandler(httpapi.Config{
			Service:     &mcpFakeService{readyDoc: service.Readiness{Ready: true, EgressMode: "wireguard"}},
			AuthToken:   "tok",
			RequireAuth: true,
			Logger:      mcpDiscardLogger(),
		}))
		stdout.Reset()
		stderr.Reset()
		code = executeMCP(t.Context(), []string{"--listen", wgAddr, "--auth-token", "tok", "--egress", "wireguard"}, mcpGetenv(nil), strings.NewReader(""), &stdout, &stderr)
		if code != exitOK {
			t.Fatalf("remote match exit code = %d, want %d (stderr %q)", code, exitOK, stderr.String())
		}
	})
}

// TestMCPLazyDaemonNotSpawnedOnListTools verifies that default Unix-socket MCP mode does not spawn a
// persistent background daemon during initialize + tools/list (e.g. pi mcp list --json in a scrubbed
// env), and spawns the daemon lazily on the first actual tools/call (FLT-014).
func TestMCPLazyDaemonNotSpawnedOnListTools(t *testing.T) {
	isolateMCPRuntime(t)
	sock := mcpSocketPath(t)
	svc := &mcpFakeService{}
	var spawns atomic.Int32
	withMCPSpawn(t, func(ctx context.Context, _ string, _ []string, _ []string, _ string) error {
		spawns.Add(1)
		return startMCPDaemon(ctx, t, sock, svc)
	})

	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	var stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- executeMCP(t.Context(), []string{"--socket", sock}, mcpGetenv(nil), stdinR, stdoutW, &stderr)
		_ = stdoutW.Close()
	}()

	session := connectMCP(t, stdinW, stdoutR)
	toolsRes, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(toolsRes.Tools) != len(mcpRuntimeTools) {
		t.Fatalf("ListTools count = %d, want %d", len(toolsRes.Tools), len(mcpRuntimeTools))
	}
	if got := spawns.Load(); got != 0 {
		t.Fatalf("daemon spawned %d times on initialize+ListTools, want 0", got)
	}

	// First real tool call MUST lazily start the daemon and succeed.
	callRes, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "scrape",
		Arguments: map[string]any{"url": "https://example.com"},
	})
	if err != nil {
		t.Fatalf("CallTool scrape: %v", err)
	}
	if callRes.IsError {
		t.Fatalf("CallTool scrape returned isError=true")
	}
	if got := spawns.Load(); got != 1 {
		t.Fatalf("daemon spawned %d times after first CallTool, want 1", got)
	}

	_ = session.Close()
	_ = stdinW.Close()
	if code := <-done; code != exitOK {
		t.Fatalf("exit code = %d, want %d; stderr=%q", code, exitOK, stderr.String())
	}
}
