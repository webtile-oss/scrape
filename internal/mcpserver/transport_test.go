package mcpserver

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/webtile-oss/scrape/internal/mapcrawl"
)

// TestRunStdioWritesOnlyJSONRPCFrames serves the tools over io.Pipe streams with a real SDK client, performs
// initialize, tools/list and a tool call, and checks that every line the server wrote is one JSON-RPC message.
func TestRunStdioWritesOnlyJSONRPCFrames(t *testing.T) {
	clientToServerR, clientToServerW := io.Pipe()
	serverToClientR, serverToClientW := io.Pipe()
	var frames syncBuffer

	server := NewServer(okService(), "stdio-test")
	served := make(chan error, 1)
	go func() {
		served <- RunStdio(t.Context(), server, clientToServerR, io.MultiWriter(serverToClientW, &frames))
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "stdio-client", Version: "v0.0.1"}, nil)
	session, err := client.Connect(t.Context(), &mcp.IOTransport{Reader: serverToClientR, Writer: clientToServerW}, nil)
	if err != nil {
		t.Fatalf("client.Connect over stdio: %v", err)
	}
	list, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatalf("ListTools over stdio: %v", err)
	}
	names := make([]string, 0, len(list.Tools))
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	if want := []string{"map", "scrape", "scrape_batch"}; !slices.Equal(names, want) {
		t.Errorf("tool names over stdio = %v, want %v", names, want)
	}
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      toolMap,
		Arguments: json.RawMessage(`{"url":"https://example.test/"}`),
	})
	if err != nil {
		t.Fatalf("CallTool over stdio: %v", err)
	}
	if result.IsError {
		t.Fatalf("CallTool over stdio IsError = true, text %s", textOf(t, result))
	}
	if err := session.Close(); err != nil {
		t.Logf("client Close: %v", err)
	}
	if err := <-served; err != nil {
		t.Fatalf("RunStdio: %v", err)
	}

	raw := strings.TrimSuffix(frames.String(), "\n")
	if raw == "" {
		t.Fatal("server wrote no frames")
	}
	lines := strings.Split(raw, "\n")
	// initialize, tools/list and tools/call each produce one response.
	if len(lines) < 3 {
		t.Errorf("server wrote %d frames, want at least 3 responses", len(lines))
	}
	for i, line := range lines {
		var frame map[string]any
		if err := json.Unmarshal([]byte(line), &frame); err != nil {
			t.Errorf("stdout line %d is not JSON: %v\n%s", i, err, line)
			continue
		}
		if frame["jsonrpc"] != "2.0" {
			t.Errorf("stdout line %d is not a JSON-RPC 2.0 frame: %s", i, line)
		}
	}
}

// TestStreamableHTTPHandlerServesTools mounts the handler on a loopback httptest server and checks initialize, tools/list
// and a tool call through an SDK Streamable HTTP client.
func TestStreamableHTTPHandlerServesTools(t *testing.T) {
	t.Parallel()

	httpServer := httptest.NewServer(StreamableHTTPHandler(NewServer(okService(), "http-test")))
	t.Cleanup(httpServer.Close)

	client := mcp.NewClient(&mcp.Implementation{Name: "http-client", Version: "v0.0.1"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: httpServer.URL}, nil)
	if err != nil {
		t.Fatalf("client.Connect over HTTP: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	if info := session.InitializeResult().ServerInfo; info.Name != "webtile-scrape" || info.Title != "Webtile Scrape" || info.WebsiteURL != "https://webtile.sh/scrape/" || info.Version != "http-test" {
		t.Errorf("ServerInfo over HTTP = %+v, want webtile/Webtile/https://webtile.sh http-test", info)
	}

	list, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatalf("ListTools over HTTP: %v", err)
	}
	if len(list.Tools) != 3 {
		t.Errorf("tools over HTTP = %d, want 3", len(list.Tools))
	}

	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      toolMap,
		Arguments: json.RawMessage(`{"url":"https://example.test/"}`),
	})
	if err != nil {
		t.Fatalf("CallTool over HTTP: %v", err)
	}
	if result.IsError {
		t.Fatalf("CallTool over HTTP IsError = true, text %s", textOf(t, result))
	}
	requireMinified(t, textOf(t, result))
}

// stdioInitialize and stdioInitialized are the handshake frames of a client that uses protocol 2025-06-18.
const (
	stdioInitialize  = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"stdio-test","version":"v0.0.1"}}}` + "\n"
	stdioInitialized = `{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n"
)

// TestRunStdioAnswersInFlightCallAfterEndOfInput feeds initialize, initialized and a tools/call to a service that takes
// 300 ms, and closes the input at once. RunStdio must still write the response to the call before it returns, and stdout
// must hold only JSON-RPC frames.
func TestRunStdioAnswersInFlightCallAfterEndOfInput(t *testing.T) {
	t.Parallel()

	svc := okService()
	svc.mapFn = func(context.Context, mapcrawl.Request) (*mapcrawl.Result, error) {
		time.Sleep(300 * time.Millisecond)
		return &mapcrawl.Result{Links: []string{"https://example.test/a"}, Sources: []string{"sitemap"}}, nil
	}
	call := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"map","arguments":{"url":"https://example.test/"}}}` + "\n"
	var out syncBuffer
	err := RunStdio(t.Context(), NewServer(svc, "stdio-test"), strings.NewReader(stdioInitialize+stdioInitialized+call), &out)
	if err != nil {
		t.Fatalf("RunStdio: %v", err)
	}

	raw := strings.TrimSuffix(out.String(), "\n")
	lines := strings.Split(raw, "\n")
	if len(lines) != 2 {
		t.Fatalf("stdout has %d lines, want 2 responses (initialize and the call):\n%s", len(lines), out.String())
	}
	var callResponse struct {
		ID     int             `json:"id"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[1]), &callResponse); err != nil || callResponse.ID != 2 {
		t.Fatalf("second frame = %q, want the response to call 2", lines[1])
	}
	if !strings.Contains(string(callResponse.Result), "https://example.test/a") {
		t.Errorf("call response = %s, want the links of the service", callResponse.Result)
	}
	for i, line := range lines {
		var frame struct {
			JSONRPC string `json:"jsonrpc"`
		}
		if err := json.Unmarshal([]byte(line), &frame); err != nil || frame.JSONRPC != "2.0" {
			t.Errorf("stdout line %d is not a JSON-RPC 2.0 frame: %q", i, line)
		}
	}
}

// TestRunStdioCancelledCallLogsAtDebugOnly cancels a running call from the client. The server must log the cancelled call
// at debug level only, and must not log an error record.
func TestRunStdioCancelledCallLogsAtDebugOnly(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	svc := okService()
	svc.mapFn = func(ctx context.Context, _ mapcrawl.Request) (*mapcrawl.Result, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	var logs syncBuffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	server := NewServerWithLogger(svc, "stdio-test", logger)

	clientToServerR, clientToServerW := io.Pipe()
	serverToClientR, serverToClientW := io.Pipe()
	served := make(chan error, 1)
	go func() {
		served <- RunStdio(t.Context(), server, clientToServerR, serverToClientW)
	}()
	client := mcp.NewClient(&mcp.Implementation{Name: "stdio-client", Version: "v0.0.1"}, nil)
	session, err := client.Connect(t.Context(), &mcp.IOTransport{Reader: serverToClientR, Writer: clientToServerW}, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}

	callCtx, cancelCall := context.WithCancel(t.Context())
	callDone := make(chan error, 1)
	go func() {
		_, err := session.CallTool(callCtx, &mcp.CallToolParams{
			Name:      toolMap,
			Arguments: json.RawMessage(`{"url":"https://example.test/"}`),
		})
		callDone <- err
	}()
	<-started
	cancelCall()
	<-callDone

	// The cancelled call is logged once the service returns, so wait for that record before closing the input.
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(logs.String(), "mcp tool call cancelled") {
		if time.Now().After(deadline) {
			t.Fatalf("no debug record for the cancelled call; log:\n%s", logs.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if strings.Contains(logs.String(), "level=ERROR") {
		t.Errorf("cancelled call logged an error record:\n%s", logs.String())
	}
	if !strings.Contains(logs.String(), "level=DEBUG") {
		t.Errorf("cancelled call did not log at debug level:\n%s", logs.String())
	}

	_ = session.Close()
	_ = clientToServerW.Close()
	if err := <-served; err != nil {
		t.Fatalf("RunStdio: %v", err)
	}
}
