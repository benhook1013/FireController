package mcpadapter

import (
	"context"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Hosts such as Claude Code abort a tool call after about five idle minutes
// without a response or progress, so long waits send progress well inside that.
const progressKeepaliveInterval = 30 * time.Second

// withProgressKeepalive sends MCP progress notifications while a tool call
// runs, but only when the caller supplied a progress token. The notification
// carries no result content; the call's outcome is unchanged.
func withProgressKeepalive(next mcp.ToolHandler, interval time.Duration) mcp.ToolHandler {
	return func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if request == nil || request.Session == nil || request.Params == nil {
			return next(ctx, request)
		}
		token := request.Params.GetProgressToken()
		if token == nil {
			return next(ctx, request)
		}
		notifyCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for n := 1; ; n++ {
				select {
				case <-notifyCtx.Done():
					return
				case <-ticker.C:
					// A failed notification is not a tool failure; the next tick retries.
					_ = request.Session.NotifyProgress(notifyCtx, &mcp.ProgressNotificationParams{ProgressToken: token, Progress: float64(n), Message: "Still waiting."})
				}
			}
		}()
		// Stop before the response is written so no progress follows the result.
		defer func() { cancel(); <-done }()
		return next(ctx, request)
	}
}
