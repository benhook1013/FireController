package mcpadapter

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// A long call over stateless Streamable HTTP, the remote connector transport,
// reaches the client as progress only when the caller asked for progress.
func TestProgressKeepaliveOverStatelessHTTP(t *testing.T) {
	server := mcp.NewServer(&mcp.Implementation{Name: "keepalive", Version: "test"}, nil)
	slow := func(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		time.Sleep(120 * time.Millisecond)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "done"}}}, nil
	}
	server.AddTool(&mcp.Tool{Name: "slow", InputSchema: map[string]any{"type": "object"}}, withProgressKeepalive(slow, 20*time.Millisecond))
	endpoint := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}))
	defer endpoint.Close()

	var seen atomic.Int32
	c := mcp.NewClient(&mcp.Implementation{Name: "host", Version: "test"}, &mcp.ClientOptions{ProgressNotificationHandler: func(_ context.Context, request *mcp.ProgressNotificationClientRequest) {
		if request.Params.ProgressToken == "wait-1" {
			seen.Add(1)
		}
	}})
	session, err := c.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: endpoint.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	params := &mcp.CallToolParams{Name: "slow", Arguments: map[string]any{}}
	if _, err := session.CallTool(t.Context(), params); err != nil {
		t.Fatal(err)
	}
	if got := seen.Load(); got != 0 {
		t.Fatalf("progress without a token: %d notifications", got)
	}
	params.SetProgressToken("wait-1")
	result, err := session.CallTool(t.Context(), params)
	if err != nil || result.IsError {
		t.Fatalf("call failed: %v %+v", err, result)
	}
	if got := seen.Load(); got < 2 {
		t.Fatalf("want repeated progress during the call, got %d", got)
	}
}
