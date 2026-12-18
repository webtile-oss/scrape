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

// TestRunStdioAnswersAroundMalformedLines feeds the input of a Windows client that sends an invalid escape, and a line that
// is not JSON, between valid requests. The server must stay alive, answer the valid requests, write one parse error for each
// bad line, and return nil at end of input.
func TestRunStdioAnswersAroundMalformedLines(t *testing.T) {
	t.Parallel()

	input := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"x","version":"0"}}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{"p":"C:\Users"}}
{"jsonrpc":"2.0","id":3,"method":"tools/list"}
not json at all
{"jsonrpc":"2.0","id":4,"method":"tools/list"}
`
	var out syncBuffer
	if err := RunStdio(t.Context(), NewServer(okService(), "stdio-test"), strings.NewReader(input), &out); err != nil {
		t.Fatalf("RunStdio returned %v at end of input, want nil", err)
	}

	answered := make(map[string]bool)
	parseErrors := 0
	for _, line := range strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n") {
		var frame struct {
			ID    json.RawMessage `json:"id"`
			Error *struct {
				Code int `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(line), &frame); err != nil {
			t.Fatalf("stdout line is not JSON: %q", line)
		}
		if frame.Error != nil {
			if frame.Error.Code != rpcParseError || string(frame.ID) != "null" {
				t.Errorf("error frame = %s, want -32700 with id null", line)
			}
			parseErrors++
			continue
		}
		answered[string(frame.ID)] = true
	}
	for _, id := range []string{"1", "3", "4"} {
		if !answered[id] {
			t.Errorf("no response to id %s; stdout:\n%s", id, out.String())
		}
	}
	if parseErrors != 2 {
		t.Errorf("parse errors = %d, want 2; stdout:\n%s", parseErrors, out.String())
	}
}

// TestRunStdioRejectsFatalJSONRPCShapes sends each JSON value that the SDK refuses with an error that ends the session. Each
// must get a -32600 Invalid Request, with the request's id when it has one, and the session must answer the requests that
// follow it.
func TestRunStdioRejectsFatalJSONRPCShapes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		line   string
		wantID string
	}{
		{name: "number", line: `123`, wantID: "null"},
		{name: "string", line: `"x"`, wantID: "null"},
		{name: "empty object", line: `{}`, wantID: "null"},
		{name: "no method and no id", line: `{"jsonrpc":"2.0"}`, wantID: "null"},
		{name: "empty batch", line: `[]`, wantID: "null"},
		{name: "batch with a number", line: `[1]`, wantID: "null"},
		{name: "wrong version with id", line: `{"jsonrpc":"1.0","id":5,"method":"tools/list"}`, wantID: "5"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			input := stdioInitialize + stdioInitialized + tt.line + "\n" +
				`{"jsonrpc":"2.0","id":3,"method":"tools/list"}` + "\n"
			var out syncBuffer
			if err := RunStdio(t.Context(), NewServer(okService(), "stdio-test"), strings.NewReader(input), &out); err != nil {
				t.Fatalf("RunStdio returned %v, want nil", err)
			}

			var rejected, answeredLast bool
			for _, line := range strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n") {
				var frame struct {
					ID    json.RawMessage `json:"id"`
					Error *struct {
						Code int `json:"code"`
					} `json:"error"`
				}
				if err := json.Unmarshal([]byte(line), &frame); err != nil {
					t.Fatalf("stdout line is not JSON: %q", line)
				}
				if frame.Error != nil {
					if frame.Error.Code != rpcInvalidRequest || string(frame.ID) != tt.wantID {
						t.Errorf("error frame = %s, want -32600 with id %s", line, tt.wantID)
					}
					rejected = true
				}
				if string(frame.ID) == "3" && frame.Error == nil {
					answeredLast = true
				}
			}
			if !rejected {
				t.Errorf("no -32600 error frame; stdout:\n%s", out.String())
			}
			if !answeredLast {
				t.Errorf("the request after the line was not answered; stdout:\n%s", out.String())
			}
		})
	}
}

// TestRunStdioAcceptsLongLine sends a valid request whose line is 2 MiB long, which the SDK accepts, and checks that it is
// answered. Lines longer than the SDK's frame limit still end the input with the SDK's error.
func TestRunStdioAcceptsLongLine(t *testing.T) {
	t.Parallel()

	padding := strings.Repeat("a", 2<<20)
	call := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"map","arguments":{"url":"https://example.test/"}},"meta":{"pad":"` + padding + `"}}` + "\n"
	var out syncBuffer
	if err := RunStdio(t.Context(), NewServer(okService(), "stdio-test"), strings.NewReader(stdioInitialize+stdioInitialized+call), &out); err != nil {
		t.Fatalf("RunStdio returned %v, want nil", err)
	}
	if !strings.Contains(out.String(), `"id":2`) {
		t.Errorf("the 2 MiB request was not answered; stdout has %d bytes", len(out.String()))
	}
}

// stdioFrame is the part of an output frame that the batch tests read.
type stdioFrame struct {
	ID    json.RawMessage `json:"id"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// stdioFrames splits the output of RunStdio into its frames. A batch response line yields one frame per element.
func stdioFrames(t *testing.T, out string) []stdioFrame {
	t.Helper()
	var frames []stdioFrame
	for _, line := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") {
			var batch []stdioFrame
			if err := json.Unmarshal([]byte(line), &batch); err != nil {
				t.Fatalf("stdout batch line is not JSON: %q", line)
			}
			frames = append(frames, batch...)
			continue
		}
		var frame stdioFrame
		if err := json.Unmarshal([]byte(line), &frame); err != nil {
			t.Fatalf("stdout line is not JSON: %q", line)
		}
		frames = append(frames, frame)
	}
	return frames
}

// TestRunStdioRefusesBatchOnModernProtocol sends a batch on a 2025-06-18 session, where the SDK refuses batches with an error
// that ends the session when it already knows the version. The line checks must answer the batch with -32600 and keep the
// session, every time: the test runs 50 sessions to show that the answer does not depend on goroutine timing.
func TestRunStdioRefusesBatchOnModernProtocol(t *testing.T) {
	t.Parallel()

	batch := `[{"jsonrpc":"2.0","id":7,"method":"tools/list"}]` + "\n"
	after := `{"jsonrpc":"2.0","id":42,"method":"tools/list"}` + "\n"
	for run := range 50 {
		var out syncBuffer
		input := stdioInitialize + stdioInitialized + batch + after
		if err := RunStdio(t.Context(), NewServer(okService(), "stdio-test"), strings.NewReader(input), &out); err != nil {
			t.Fatalf("run %d: RunStdio returned %v, want nil", run, err)
		}
		var refused, answered7, answered42 bool
		for _, frame := range stdioFrames(t, out.String()) {
			switch {
			case frame.Error != nil:
				if frame.Error.Code != rpcInvalidRequest || string(frame.ID) != "null" || frame.Error.Message != batchNotSupported {
					t.Fatalf("run %d: error frame = %+v (id %s), want -32600 %q with id null", run, *frame.Error, frame.ID, batchNotSupported)
				}
				refused = true
			case string(frame.ID) == "7":
				answered7 = true
			case string(frame.ID) == "42":
				answered42 = true
			}
		}
		if !refused || answered7 || !answered42 {
			t.Fatalf("run %d: refused=%v answered7=%v answered42=%v, want the batch refused and id 42 answered; stdout:\n%s",
				run, refused, answered7, answered42, out.String())
		}
	}
}

// TestRunStdioRefusesBatchBeforeInitializeResult sends a batch as the first line, before any initialize result names a
// protocol version. It must be refused with -32600, and the session must go on.
func TestRunStdioRefusesBatchBeforeInitializeResult(t *testing.T) {
	t.Parallel()

	input := `[{"jsonrpc":"2.0","id":7,"method":"ping"}]` + "\n" + stdioInitialize
	var out syncBuffer
	if err := RunStdio(t.Context(), NewServer(okService(), "stdio-test"), strings.NewReader(input), &out); err != nil {
		t.Fatalf("RunStdio returned %v, want nil", err)
	}
	var refused, initialized bool
	for _, frame := range stdioFrames(t, out.String()) {
		if frame.Error != nil && frame.Error.Message == batchNotSupported && string(frame.ID) == "null" {
			refused = true
		}
		if string(frame.ID) == "1" && frame.Error == nil {
			initialized = true
		}
	}
	if !refused || !initialized {
		t.Fatalf("refused=%v initialized=%v, want both; stdout:\n%s", refused, initialized, out.String())
	}
}

// legacyBatchSession starts RunStdio on a pipe, completes a 2024-11-05 handshake and waits until the initialize result is
// written, so that the version that accepts batches is known. It returns the input writer, the output, and the channel
// that receives the result of RunStdio.
func legacyBatchSession(t *testing.T) (io.WriteCloser, *syncBuffer, <-chan error) {
	t.Helper()
	inR, inW := io.Pipe()
	out := &syncBuffer{}
	served := make(chan error, 1)
	go func() { served <- RunStdio(t.Context(), NewServer(okService(), "stdio-test"), inR, out) }()
	t.Cleanup(func() { _ = inW.Close() })

	legacy := strings.Replace(stdioInitialize, "2025-06-18", "2024-11-05", 1)
	if _, err := io.WriteString(inW, legacy); err != nil {
		t.Fatalf("write initialize: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(out.String(), `"protocolVersion":"2024-11-05"`) {
		if time.Now().After(deadline) {
			t.Fatalf("no 2024-11-05 initialize result; stdout:\n%s", out.String())
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := io.WriteString(inW, stdioInitialized); err != nil {
		t.Fatalf("write initialized: %v", err)
	}
	return inW, out, served
}

// TestRunStdioAcceptsBatchOnLegacyProtocol sends a batch after the initialize result named 2024-11-05, a version that
// accepts batches. The SDK must answer it as a batch, and nothing may be refused.
func TestRunStdioAcceptsBatchOnLegacyProtocol(t *testing.T) {
	t.Parallel()

	in, out, served := legacyBatchSession(t)
	lines := `[{"jsonrpc":"2.0","id":7,"method":"tools/list"},{"jsonrpc":"2.0","id":8,"method":"tools/list"}]` + "\n" +
		`{"jsonrpc":"2.0","id":42,"method":"tools/list"}` + "\n"
	if _, err := io.WriteString(in, lines); err != nil {
		t.Fatalf("write batch: %v", err)
	}
	_ = in.Close()
	if err := <-served; err != nil {
		t.Fatalf("RunStdio returned %v, want nil", err)
	}
	answered := make(map[string]bool)
	for _, frame := range stdioFrames(t, out.String()) {
		if frame.Error != nil {
			t.Fatalf("error frame %+v with id %s, want none; stdout:\n%s", *frame.Error, frame.ID, out.String())
		}
		answered[string(frame.ID)] = true
	}
	for _, id := range []string{"7", "8", "42"} {
		if !answered[id] {
			t.Errorf("no response to id %s; stdout:\n%s", id, out.String())
		}
	}
}

// TestRunStdioRefusesBatchWithRepeatedID sends, on a session that accepts batches, a batch that repeats a request ID. The
// SDK ends the session on it, so the line checks must answer it with -32600 and keep the session.
func TestRunStdioRefusesBatchWithRepeatedID(t *testing.T) {
	t.Parallel()

	in, out, served := legacyBatchSession(t)
	lines := `[{"jsonrpc":"2.0","id":7,"method":"tools/list"},{"jsonrpc":"2.0","id":7,"method":"tools/list"}]` + "\n" +
		`{"jsonrpc":"2.0","id":42,"method":"tools/list"}` + "\n"
	if _, err := io.WriteString(in, lines); err != nil {
		t.Fatalf("write batch: %v", err)
	}
	_ = in.Close()
	if err := <-served; err != nil {
		t.Fatalf("RunStdio returned %v, want nil", err)
	}
	var refused, answered42 bool
	for _, frame := range stdioFrames(t, out.String()) {
		if frame.Error != nil && frame.Error.Code == rpcInvalidRequest && string(frame.ID) == "null" {
			refused = true
		}
		if string(frame.ID) == "42" && frame.Error == nil {
			answered42 = true
		}
	}
	if !refused || !answered42 {
		t.Fatalf("refused=%v answered42=%v, want both; stdout:\n%s", refused, answered42, out.String())
	}
}
