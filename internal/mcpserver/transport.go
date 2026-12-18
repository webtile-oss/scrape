package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// StreamableHTTPHandler returns the Streamable HTTP endpoint of server, to be mounted at POST /mcp. It runs stateless: each
// request is served on its own, and no session state is kept between requests.
//
// The handler checks neither the Host header nor authentication, so the caller must enforce both before a request reaches
// the handler. The SDK's localhost DNS-rebinding check is therefore disabled: it would refuse a Host that the caller allows.
func StreamableHTTPHandler(server *mcp.Server) http.Handler {
	return mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, DisableLocalhostProtection: true},
	)
}

// RunStdio serves server over newline-delimited JSON-RPC read from in and written to out. It returns when the client
// closes in or the session fails. out receives only JSON-RPC frames. Closing in and out is left to the caller.
//
// Each input line is checked before the SDK reads it. An empty line is skipped. A line that is not valid JSON gets a
// -32700 Parse error, and a line that the SDK would refuse as an invalid request, which ends the session there, gets a
// -32600 Invalid Request. Both are written with id null, or with the request's id when it has a valid one, and the
// session goes on. Such a line never reaches the SDK, so the SDK writes no other response to it.
//
// A JSON array (a batch) gets a -32600 with id null and the message "batch requests are not supported", unless the
// server's initialize result has already named protocol version 2024-11-05 or 2025-03-26, the versions that accept
// batches. The SDK learns the version on another goroutine, so leaving the decision to it can end the session. A batch
// that is allowed is still refused when it repeats a request ID, or uses the ID of a request that is not answered yet,
// because the SDK ends the session on both.
//
// When in ends, RunStdio waits up to stdinDrainTimeout for the requests that it read to be answered and written, so a
// tool call that is still running is not cancelled by the end of input. A request that the client cancels is not waited
// for: the SDK still answers it, with an isError result whose text is INTERNAL_ERROR "internal error", and the tool logs the
// cancellation at debug level.
func RunStdio(ctx context.Context, server *mcp.Server, in io.Reader, out io.Writer) error {
	pending := newPendingRequests()
	session := newNegotiation()
	frames := &responseWriter{out: out, pending: pending, session: session}
	transport := &mcp.IOTransport{
		Reader: io.NopCloser(&requestReader{ctx: ctx, in: in, pending: pending, session: session, frames: frames}),
		Writer: nopWriteCloser{Writer: frames},
	}
	if err := server.Run(ctx, transport); err != nil {
		return fmt.Errorf("serve mcp over stdio: %w", err)
	}
	return nil
}

// JSON-RPC error codes that RunStdio writes for a line it does not pass to the SDK.
const (
	rpcParseError     = -32700
	rpcInvalidRequest = -32600
)

// rpcErrorFrame is one JSON-RPC error response. Its fields keep the order of the JSON-RPC 2.0 examples.
type rpcErrorFrame struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Error   rpcErrorBody    `json:"error"`
}

// rpcErrorBody is the error object of rpcErrorFrame.
type rpcErrorBody struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// errorFrame returns the newline-terminated JSON-RPC error response with the given id, code and message. A nil id is
// written as null.
func errorFrame(id json.RawMessage, code int, message string) []byte {
	data, err := json.Marshal(rpcErrorFrame{JSONRPC: "2.0", ID: id, Error: rpcErrorBody{Code: code, Message: message}})
	if err != nil {
		// The frame holds only a fixed string, an integer and an id that requestID checked, so this cannot happen.
		return nil
	}
	return append(data, '\n')
}

// batchNotSupported is the message of the -32600 response to a batch array that the session does not accept.
const batchNotSupported = "batch requests are not supported"

// lineRejection returns the error response for a line that must not reach the SDK, or nil when the SDK can take the line.
// The line is not empty and has no line break. A line that is not valid JSON is a parse error. A JSON value that
// jsonrpc.DecodeMessage refuses is an invalid request, and so is each element of a batch that it refuses, or an empty
// batch: the SDK refuses every one of them with an error that ends the session. Any other batch is refused unless
// batchesAllowed reports true, and an allowed batch is refused when it repeats a request ID or names one for which
// inFlight reports true. Every other line is left to the SDK.
func lineRejection(line []byte, batchesAllowed func() bool, inFlight func(key string) bool) []byte {
	if !json.Valid(line) {
		return errorFrame(nil, rpcParseError, "Parse error")
	}
	if line[0] == '[' {
		return batchRejection(line, batchesAllowed, inFlight)
	}
	if _, err := jsonrpc.DecodeMessage(line); err != nil {
		return errorFrame(requestID(line), rpcInvalidRequest, "Invalid Request")
	}
	return nil
}

// batchRejection returns the error response for a batch line that must not reach the SDK, or nil; see lineRejection.
func batchRejection(line []byte, batchesAllowed func() bool, inFlight func(key string) bool) []byte {
	var batch []json.RawMessage
	if err := json.Unmarshal(line, &batch); err != nil || len(batch) == 0 {
		return errorFrame(nil, rpcInvalidRequest, "Invalid Request")
	}
	var calls []json.RawMessage
	for _, raw := range batch {
		msg, err := jsonrpc.DecodeMessage(raw)
		if err != nil {
			return errorFrame(nil, rpcInvalidRequest, "Invalid Request")
		}
		if req, ok := msg.(*jsonrpc.Request); ok && req.IsCall() {
			calls = append(calls, raw)
		}
	}
	if !batchesAllowed() {
		return errorFrame(nil, rpcInvalidRequest, batchNotSupported)
	}
	seen := make(map[string]bool, len(calls))
	for _, raw := range calls {
		var wire wireMessage
		if json.Unmarshal(raw, &wire) != nil {
			return errorFrame(nil, rpcInvalidRequest, "Invalid Request")
		}
		key, ok := idKey(wire.ID)
		if !ok {
			continue
		}
		if seen[key] || inFlight(key) {
			return errorFrame(nil, rpcInvalidRequest, "Invalid Request")
		}
		seen[key] = true
	}
	return nil
}

// requestID returns the id of the JSON-RPC message in line as written, when that id is a string or an integer, and nil
// (written as null) otherwise. JSON-RPC allows no other id in an error response to a message that has an id.
func requestID(line []byte) json.RawMessage {
	var probe struct {
		ID any `json:"id"`
	}
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.UseNumber()
	if err := dec.Decode(&probe); err != nil {
		return nil
	}
	switch id := probe.ID.(type) {
	case string:
	case json.Number:
		if _, err := id.Int64(); err != nil {
			return nil
		}
	default:
		return nil
	}
	raw, err := json.Marshal(probe.ID)
	if err != nil {
		return nil
	}
	return raw
}

// nopWriteCloser adds a no-op Close to an io.Writer, so the caller keeps ownership of the stream.
type nopWriteCloser struct {
	io.Writer
}

// Close does nothing.
func (nopWriteCloser) Close() error {
	return nil
}
