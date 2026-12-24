package testutil

import (
	"context"
	"net"
	"net/http"
	"slices"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const ClientName = "test-client"

type bearerTransport struct {
	token string
	// base is set only at construction; RoundTrip never writes it, so
	// concurrent requests through one client stay race-free.
	base http.RoundTripper
}

func (t *bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+t.token)
	return t.base.RoundTrip(req)
}

// HTTPClient returns a client that sends Authorization: Bearer <token> on
// every request.
func HTTPClient(token string) *http.Client {
	return &http.Client{Transport: &bearerTransport{token: token, base: http.DefaultTransport}}
}

// FreePort returns host:port for a free port on 127.0.0.1, releasing the port
// again as soon as it is bound.
func FreePort(t testing.TB) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

// ConnectLegacy connects to the bridge URL using the legacy initialize
// handshake with protocol version 2025-11-25.
func ConnectLegacy(ctx context.Context, url, token string, copts *mcp.ClientOptions) (*mcp.Client, *mcp.ClientSession, error) {
	return connect(ctx, url, token, copts, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
}

// ConnectModern connects to the bridge URL using the modern server/discover
// flow, falling back to initialize when the peer does not answer the probe.
func ConnectModern(ctx context.Context, url, token string, copts *mcp.ClientOptions) (*mcp.Client, *mcp.ClientSession, error) {
	return connect(ctx, url, token, copts, nil)
}

func connect(ctx context.Context, url, token string, copts *mcp.ClientOptions, sopts *mcp.ClientSessionOptions) (*mcp.Client, *mcp.ClientSession, error) {
	client := mcp.NewClient(&mcp.Implementation{Name: ClientName, Version: "0.0.1"}, copts)
	transport := &mcp.StreamableClientTransport{Endpoint: url, HTTPClient: HTTPClient(token)}
	cs, err := client.Connect(ctx, transport, sopts)
	if err != nil {
		return nil, nil, err
	}
	return client, cs, nil
}

func ToolNamesOf(tools []*mcp.Tool) []string {
	names := make([]string, len(tools))
	for i, t := range tools {
		names[i] = t.Name
	}
	slices.Sort(names)
	return names
}

func Text(t testing.TB, res *mcp.CallToolResult) string {
	t.Helper()
	if res == nil {
		t.Fatal("nil tool result")
	}
	if len(res.Content) == 0 {
		t.Fatal("tool result has no content")
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("first content block is %T, want *mcp.TextContent", res.Content[0])
	}
	return tc.Text
}

func Call(t testing.TB, ctx context.Context, cs *mcp.ClientSession, name string, args map[string]any) string {
	t.Helper()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("call tool %s: %v", name, err)
	}
	return Text(t, res)
}
