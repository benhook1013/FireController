package mcpadapter

import (
	"context"
	"encoding/json"

	"github.com/FireController-FireDevOps/FireController/internal/strictjson"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const batchTool = "batch"

// maxBatchCalls bounds one batch.
const maxBatchCalls = 25

// batchExcluded are tools that wait or would nest; they stay single calls.
var batchExcluded = map[string]bool{batchTool: true, "wait_for_ci": true, "wait_for_messages": true, "wait_for_reviews": true}

type batchCall struct {
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

type batchItem struct {
	Tool   string `json:"tool"`
	OK     bool   `json:"ok"`
	Result any    `json:"result"`
}

// addBatchTool registers one tool that runs up to 25 calls of other tools in
// order, so a worker can read several messages, close several notes, add a
// stack of PRs to the queue or route several findings in one call. Each call
// is exactly the named tool with its own arguments (including its own
// idempotency_key, project and as_worker), with the same validation,
// authorization and receipts; there is no cross-call transaction.
func addBatchTool(s *mcp.Server, handlers map[string]mcp.ToolHandler, known map[string]bool) {
	known[batchTool] = true
	readOnly, destructive, openWorld := false, true, true
	schema := map[string]any{
		"type": "object", "additionalProperties": false, "required": []string{"calls"},
		"properties": map[string]any{
			"calls": map[string]any{"type": "array", "minItems": 1, "maxItems": maxBatchCalls, "items": map[string]any{
				"type": "object", "additionalProperties": false, "required": []string{"tool"},
				"properties": map[string]any{
					"tool":      map[string]any{"type": "string", "minLength": 1, "maxLength": 64},
					"arguments": map[string]any{"type": "object"},
				},
			}},
			"stop_on_error": map[string]any{"type": "boolean", "description": "Stop at the first failed call (default true); later calls are reported as not run."},
		},
	}
	description := "Run up to 25 calls of other FireController tools in order, in one request: for example read several messages (inbox_message_read), close several notes (note_update), add a stack of PRs (review_queue_add), route several findings (review_finding_route) or update several jobs (job_update). Each call is {tool, arguments} with exactly the arguments that tool takes, including its own idempotency_key (and project/as_worker where that tool needs them); validation, permissions and receipts are the tool's own, and there is no cross-call transaction. Returns one result per call in order. Waiting tools are not allowed."
	s.AddTool(&mcp.Tool{Name: batchTool, Description: description, InputSchema: schema, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: readOnly, IdempotentHint: true, DestructiveHint: &destructive, OpenWorldHint: &openWorld}}, func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var in struct {
			Calls       []batchCall `json:"calls"`
			StopOnError *bool       `json:"stop_on_error,omitempty"`
		}
		raw := request.Params.Arguments
		if len(raw) == 0 || strictjson.Decode(raw, &in) != nil || len(in.Calls) == 0 || len(in.Calls) > maxBatchCalls {
			return resultFailure(invalidArguments()), nil
		}
		for _, call := range in.Calls {
			if batchExcluded[call.Tool] || handlers[call.Tool] == nil {
				return resultFailure(diagnostic("invalid_arguments", "A batch call names an unavailable or waiting tool: "+call.Tool, "Use only non-waiting FireController tools in a batch. No call was run.")), nil
			}
		}
		stop := in.StopOnError == nil || *in.StopOnError
		items := make([]batchItem, 0, len(in.Calls))
		failed := false
		for _, call := range in.Calls {
			if failed && stop {
				items = append(items, batchItem{Tool: call.Tool, Result: map[string]string{"skipped": "an earlier call failed"}})
				continue
			}
			arguments := call.Arguments
			if len(arguments) == 0 {
				arguments = json.RawMessage("{}")
			}
			sub := &mcp.CallToolRequest{Session: request.Session, Params: &mcp.CallToolParamsRaw{Name: call.Tool, Arguments: arguments}, Extra: request.Extra}
			out, err := handlers[call.Tool](ctx, sub)
			if err != nil {
				return nil, err
			}
			item := batchItem{Tool: call.Tool, OK: out != nil && !out.IsError}
			if out != nil {
				item.Result = out.StructuredContent
			}
			failed = failed || !item.OK
			items = append(items, item)
		}
		return result(struct {
			Results []batchItem `json:"results"`
		}{items}, false), nil
	})
}
