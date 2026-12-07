package mcpserver

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// hostRewriteTransport sends every request with the Host header host, as a client behind a name would.
type hostRewriteTransport struct {
	host string
	base http.RoundTripper
}

// RoundTrip implements http.RoundTripper. It sends a copy of req with Host set to the configured name.
func (tr hostRewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Host = tr.host
	return tr.base.RoundTrip(clone)
}

// TestStreamableHTTPHandlerAcceptsAllowedHostWhenReachedDirectly checks that the handler itself accepts a Host name that
// the daemon allows. The request reaches the handler over loopback, which is where the SDK's localhost check would refuse
// a foreign Host. Initialize must succeed, because the handler leaves Host rules to its caller.
func TestStreamableHTTPHandlerAcceptsAllowedHostWhenReachedDirectly(t *testing.T) {
	t.Parallel()

	httpServer := httptest.NewServer(StreamableHTTPHandler(NewServer(okService(), "host-test")))
	t.Cleanup(httpServer.Close)

	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	httpClient := &http.Client{Transport: hostRewriteTransport{host: "allowed.example", base: transport}}

	client := mcp.NewClient(&mcp.Implementation{Name: "host-client", Version: "v0.0.1"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: httpServer.URL, HTTPClient: httpClient}, nil)
	if err != nil {
		t.Fatalf("client.Connect with Host allowed.example: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	if info := session.InitializeResult().ServerInfo; info.Name != "webtile-scrape" || info.Version != "host-test" {
		t.Errorf("ServerInfo with Host allowed.example = %s %s, want webtile host-test", info.Name, info.Version)
	}
}
