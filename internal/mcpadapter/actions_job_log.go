package mcpadapter

import (
	"bytes"
	"encoding/json"

	"github.com/FireController-FireDevOps/FireController/internal/client"
	"github.com/FireController-FireDevOps/FireController/internal/strictjson"
)

func actionsJobLogArguments(raw json.RawMessage) (arguments, error) {
	var args arguments
	if len(raw) == 0 || len(raw) > 4096 || strictjson.Decode(raw, &args.actionsJobLog) != nil {
		return args, invalidArguments()
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return args, invalidArguments()
	}
	for _, value := range fields {
		if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return args, invalidArguments()
		}
	}
	if client.ValidateActionsJobLogOptions(args.actionsJobLog) != nil {
		return args, invalidArguments()
	}
	return args, nil
}
func actionsJobLogDefinition() definition {
	return definition{"actions_job_log_read", "Read one GitHub Actions job log of the bound project repository without downloading it yourself. Without offset: windows around failure lines (##[error], FAILURE:, What went wrong, FAILED, error:) — the earliest two and latest four — plus the last 40 lines, with byte offsets; offsets of other failure windows are listed. The end of the log is read first; when a log is too big or slow to scan in time, the answer still has the final failures and resume_offset, the first unscanned byte: pass it as scan_from to scan the rest for failures, or as offset to page it. With offset: up to 32 KiB of whole lines from that byte offset and next_offset to continue. Lines over 400 bytes are cut. The log is streamed, never stored; one read at a time per instance, shared with the other Actions diagnostics. Read-only: no rerun, cancellation or CI verdict. Find job IDs with actions_run_read.", map[string]any{"type": "object", "additionalProperties": false, "required": []string{"job_id"}, "properties": map[string]any{"job_id": map[string]any{"type": "integer", "minimum": 1}, "offset": map[string]any{"type": "integer", "minimum": 0}, "scan_from": map[string]any{"type": "integer", "minimum": 0}}}}
}
