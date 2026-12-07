package mcpserver

import (
	"context"
	"fmt"
	"io"
	"net/http"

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
// When in ends, RunStdio waits up to stdinDrainTimeout for the requests that it read to be answered and written, so a
// tool call that is still running is not cancelled by the end of input. A request that the client cancels is not waited
// for: the SDK still answers it, with an isError result whose text is INTERNAL_ERROR "internal error", and the tool logs the
// cancellation at debug level.
func RunStdio(ctx context.Context, server *mcp.Server, in io.Reader, out io.Writer) error {
	pending := newPendingRequests()
	transport := &mcp.IOTransport{
		Reader: io.NopCloser(&requestReader{ctx: ctx, in: in, pending: pending}),
		Writer: nopWriteCloser{Writer: &responseWriter{out: out, pending: pending}},
	}
	if err := server.Run(ctx, transport); err != nil {
		return fmt.Errorf("serve mcp over stdio: %w", err)
	}
	return nil
}

// nopWriteCloser adds a no-op Close to an io.Writer, so the caller keeps ownership of the stream.
type nopWriteCloser struct {
	io.Writer
}

// Close does nothing.
func (nopWriteCloser) Close() error {
	return nil
}
