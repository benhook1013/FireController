package mcpadapter

import (
	"bytes"
	"encoding/json"
	"math"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/benhook1013/FireController/internal/client"
	"github.com/benhook1013/FireController/internal/strictjson"
)

type workersInput struct {
	Limit          *int   `json:"limit,omitempty"`
	Cursor         string `json:"cursor,omitempty"`
	IncludeRetired bool   `json:"include_retired,omitempty"`
}
type pageInput struct {
	Limit  *int   `json:"limit,omitempty"`
	Cursor string `json:"cursor,omitempty"`
}
type jobsInput struct {
	Limit    *int   `json:"limit,omitempty"`
	Cursor   string `json:"cursor,omitempty"`
	WorkerID string `json:"worker_id,omitempty"`
	Status   string `json:"status,omitempty"`
}
type assignedInput struct {
	Limit  *int   `json:"limit,omitempty"`
	Cursor string `json:"cursor,omitempty"`
	Status string `json:"status,omitempty"`
}
type jobInput struct {
	JobID string `json:"job_id"`
}
type historyInput struct {
	JobID  string `json:"job_id"`
	Limit  *int   `json:"limit,omitempty"`
	Cursor string `json:"cursor,omitempty"`
}
type inboxInput struct {
	WorkerID       string `json:"worker_id,omitempty"`
	Limit          *int   `json:"limit,omitempty"`
	Cursor         string `json:"cursor,omitempty"`
	Unread         bool   `json:"unread,omitempty"`
	Unacknowledged bool   `json:"unacknowledged,omitempty"`
}
type inboxEventsInput struct {
	Cursor string `json:"cursor"`
	Limit  *int   `json:"limit,omitempty"`
	WaitMS *int   `json:"wait_ms,omitempty"`
}
type threadInput struct {
	ConversationID string `json:"conversation_id"`
	Limit          *int   `json:"limit,omitempty"`
	Cursor         string `json:"cursor,omitempty"`
}

func invalidArguments() *Diagnostic {
	return diagnostic("invalid_arguments", "Use only the declared tool fields with valid bounded values and required keys or revisions.", "Check this tool's input schema; the startup binding cannot be overridden.")
}

// A JSON escape can take six bytes per decoded byte. A job edit permits
// a 32 KiB brief and 16 KiB of progress text/references in the same request.
// Reserve a fixed 8 KiB for the other bounded fields and JSON structure.
const maxJobEditArguments = 6*((32<<10)+(16<<10)) + (8 << 10)

func parseArguments(name string, data json.RawMessage) (arguments, error) {
	if name == "wait_for_ci" {
		return ciWatchArguments(data)
	}
	var args arguments
	if len(data) == 0 {
		data = []byte("{}")
	}
	bound := 16 << 10
	if mutationTool(name) {
		bound = 256 << 10
	}
	switch name {
	case "job_edit":
		bound = maxJobEditArguments
	case "review_queue_edit":
		bound = (256 << 10) + 1024
	}
	if len(data) > bound || strictjson.Validate(data) != nil {
		return args, invalidArguments()
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil || fields == nil {
		return args, invalidArguments()
	}
	for _, raw := range fields {
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return args, invalidArguments()
		}
	}
	if name == "review_queue_edit" {
		return queueEditArguments(data)
	}
	if name == "review_start" || name == "review_selection_read" {
		return reviewRunArguments(name, data)
	}
	if name == "review_operations_list" {
		return operationListArguments(data)
	}
	if name == "review_operation_control" {
		return operationControlArguments(data)
	}
	if name == "review_operation_read" {
		input, err := operationStatusArguments(data)
		if err != nil {
			return args, err
		}
		args.operationStatus, args.reviewSourceWait = input, input.WaitSeconds
		return args, nil
	}
	if checkpointTool(name) {
		return checkpointArguments(name, data)
	}
	if primaryJobTool(name) {
		return primaryJobArguments(name, data)
	}
	if jobProgressTool(name) {
		return jobProgressArguments(name, data)
	}
	if reviewControlTool(name) {
		return reviewControlArguments(name, data)
	}
	if mutationTool(name) {
		return mutationArguments(name, data)
	}
	if reviewTool(name) {
		return reviewArguments(name, data, fields)
	}
	var limit *int
	var waitMS *int
	var dst any
	switch name {
	case "context", "doctor", "presentation_read":
		dst = &struct{}{}
	case "workers_list":
		dst = new(workersInput)
	case "jobs_list":
		dst = new(jobsInput)
	case "jobs_assigned":
		dst = new(assignedInput)
	case "job_read", "job_checkpoint_latest":
		dst = new(jobInput)
	case "job_history", "job_checkpoint_history":
		dst = new(historyInput)
	case "inbox_list":
		dst = new(inboxInput)
	case "inbox_snapshot":
		dst = new(inboxInput)
	case "inbox_events":
		dst = new(inboxEventsInput)
	case "inbox_thread":
		dst = new(threadInput)
	default:
		return args, invalidArguments()
	}
	if strictjson.Decode(data, dst) != nil {
		return args, invalidArguments()
	}
	switch v := dst.(type) {
	case *workersInput:
		limit, args.cursor, args.includeRetired = v.Limit, v.Cursor, v.IncludeRetired
	case *pageInput:
		limit, args.cursor = v.Limit, v.Cursor
	case *jobsInput:
		limit, args.cursor, args.worker, args.status = v.Limit, v.Cursor, v.WorkerID, v.Status
	case *assignedInput:
		limit, args.cursor, args.status = v.Limit, v.Cursor, v.Status
	case *jobInput:
		args.id = v.JobID
	case *historyInput:
		limit, args.cursor, args.id = v.Limit, v.Cursor, v.JobID
	case *inboxInput:
		if name != "inbox_list" && v.WorkerID != "" {
			return args, invalidArguments()
		}
		args.worker = v.WorkerID
		limit, args.cursor, args.unread, args.unack = v.Limit, v.Cursor, v.Unread, v.Unacknowledged
	case *inboxEventsInput:
		limit, args.cursor, waitMS = v.Limit, v.Cursor, v.WaitMS
	case *threadInput:
		limit, args.cursor, args.id = v.Limit, v.Cursor, v.ConversationID
	}
	if limit != nil {
		if *limit < 1 || *limit > 100 {
			return args, invalidArguments()
		}
		args.limit = *limit
	}
	if _, ok := fields["cursor"]; ok {
		if args.cursor == "" || len(args.cursor) > 4096 || !utf8.ValidString(args.cursor) {
			return args, invalidArguments()
		}
	}
	if name == "inbox_events" {
		if _, ok := fields["cursor"]; !ok || !validEventCursor(args.cursor) {
			return args, invalidArguments()
		}
		if waitMS != nil {
			if *waitMS < 0 || *waitMS > 4000 {
				return args, invalidArguments()
			}
			args.waitMS = *waitMS
		}
	}
	if _, ok := fields["worker_id"]; ok && !validID(args.worker) {
		return args, invalidArguments()
	}
	if _, ok := fields["status"]; ok && !validStatus(args.status) {
		return args, invalidArguments()
	}
	if name == "job_read" || name == "job_history" || name == "job_checkpoint_latest" || name == "job_checkpoint_history" || name == "inbox_thread" {
		if !validID(args.id) {
			return args, invalidArguments()
		}
	}
	return args, nil
}

func mutationTool(name string) bool {
	if name == "review_start" {
		return true
	}
	if name == "job_primary_replace" || name == "job_update_append" || name == "job_checklist_replace" {
		return true
	}
	switch name {
	case "review_checkpoint_publish", "review_checkpoint_recover", "review_finding_route", "review_route_decide", "review_route_fix", "jobs_create", "job_edit", "job_checkpoint_append", "inbox_send", "inbox_seen", "inbox_ack", "review_finding_decide", "review_finding_fix", "review_source_finalize":
		return true
	}
	return false
}

func validKey(value string) bool {
	return client.ValidMutationKey(value)
}
func validStatus(value string) bool {
	return client.ValidStatus(value)
}
func validTitle(value string) bool {
	return value != "" && utf8.ValidString(value) && len(value) <= 240
}

// These transport guards run before client construction. The typed client and
// service still own authorization, normalization, receipts and mutation rules.
func mutationArguments(name string, data json.RawMessage) (arguments, error) {
	var args arguments
	switch name {
	case "job_checkpoint_append":
		var input struct {
			Key                 string   `json:"idempotency_key"`
			JobID               string   `json:"job_id"`
			ExpectedJobRevision int64    `json:"expected_job_revision"`
			Done                string   `json:"done"`
			Next                string   `json:"next"`
			Blocker             string   `json:"blocker,omitempty"`
			Evidence            []string `json:"evidence,omitempty"`
		}
		if strictjson.Decode(data, &input) != nil || !validID(input.JobID) {
			return args, invalidArguments()
		}
		args.checkpoint = client.AppendCheckpointRequest{ExpectedJobRevision: input.ExpectedJobRevision, Done: input.Done, Next: input.Next, Blocker: input.Blocker, Evidence: input.Evidence}
		if client.ValidateCheckpointRequest(args.checkpoint) != nil {
			return args, invalidArguments()
		}
		args.key, args.id = input.Key, input.JobID
	case "jobs_create":
		var input struct {
			Key    string `json:"idempotency_key"`
			Title  string `json:"title"`
			Brief  string `json:"brief,omitempty"`
			Worker string `json:"worker_id,omitempty"`
			Status string `json:"status,omitempty"`
		}
		if strictjson.Decode(data, &input) != nil {
			return args, invalidArguments()
		}
		input.Title = strings.TrimSpace(input.Title)
		input.Worker = strings.TrimSpace(input.Worker)
		if input.Status == "" {
			input.Status = "active"
		}
		if !validTitle(input.Title) || !utf8.ValidString(input.Brief) || len(input.Brief) > 32<<10 || input.Worker != "" && !validID(input.Worker) || !validStatus(input.Status) {
			return args, invalidArguments()
		}
		args.key = input.Key
		args.create = client.CreateJobRequest{Title: input.Title, Brief: input.Brief, WorkerID: input.Worker, Status: input.Status}
	case "job_edit":
		var input struct {
			Key      string          `json:"idempotency_key"`
			ID       string          `json:"job_id"`
			Revision int64           `json:"expected_revision"`
			Title    *string         `json:"title,omitempty"`
			Brief    *string         `json:"brief,omitempty"`
			Worker   *string         `json:"worker_id,omitempty"`
			Status   *string         `json:"status,omitempty"`
			Progress json.RawMessage `json:"progress,omitempty"`
		}
		if strictjson.Decode(data, &input) != nil || !validID(input.ID) || input.Revision < 1 || input.Revision == math.MaxInt64 || input.Title == nil && input.Brief == nil && input.Worker == nil && input.Status == nil && input.Progress == nil {
			return args, invalidArguments()
		}
		if input.Title != nil {
			v := strings.TrimSpace(*input.Title)
			if !validTitle(v) {
				return args, invalidArguments()
			}
			input.Title = &v
		}
		if input.Brief != nil && (!utf8.ValidString(*input.Brief) || len(*input.Brief) > 32<<10) {
			return args, invalidArguments()
		}
		if input.Worker != nil {
			v := strings.TrimSpace(*input.Worker)
			if v != "" && !validID(v) {
				return args, invalidArguments()
			}
			input.Worker = &v
		}
		if input.Status != nil && !validStatus(*input.Status) {
			return args, invalidArguments()
		}
		var progress *client.JobProgressPatch
		if input.Progress != nil {
			var err error
			progress, err = client.DecodeJobProgressPatch(input.Progress)
			if err != nil {
				return args, invalidArguments()
			}
		}
		args.key = input.Key
		args.id = input.ID
		args.edit = client.EditJobRequest{ExpectedRevision: input.Revision, Title: input.Title, Brief: input.Brief, WorkerID: input.Worker, Status: input.Status, Progress: progress}
	case "inbox_send":
		var input struct {
			Key       string `json:"idempotency_key"`
			Recipient string `json:"recipient_worker_id"`
			Body      string `json:"body"`
			Reply     string `json:"reply_to_message_id,omitempty"`
		}
		if strictjson.Decode(data, &input) != nil || !validID(input.Recipient) || input.Reply != "" && !validID(input.Reply) || !utf8.ValidString(input.Body) || strings.TrimSpace(input.Body) == "" || len(input.Body) > 16<<10 {
			return args, invalidArguments()
		}
		args.key = input.Key
		args.send = client.SendMessageRequest{RecipientWorkerID: input.Recipient, Body: input.Body, ReplyToMessageID: input.Reply}
	case "inbox_ack":
		var fields map[string]json.RawMessage
		if json.Unmarshal(data, &fields) != nil {
			return args, invalidArguments()
		}
		if v, ok := fields["worker_id"]; ok {
			var id string
			if json.Unmarshal(v, &id) != nil || !validID(id) {
				return args, invalidArguments()
			}
		}
		var input struct {
			Key    string `json:"idempotency_key"`
			ID     string `json:"message_id"`
			Worker string `json:"worker_id,omitempty"`
		}
		if strictjson.Decode(data, &input) != nil || !validKey(input.Key) || !validID(input.ID) || input.Worker != "" && !validID(input.Worker) {
			return args, invalidArguments()
		}
		args.key, args.id, args.worker = input.Key, input.ID, input.Worker
		return args, nil
	case "inbox_seen":
		var input struct {
			Key string `json:"idempotency_key"`
			ID  string `json:"message_id"`
		}
		if strictjson.Decode(data, &input) != nil || !validID(input.ID) {
			return args, invalidArguments()
		}
		args.key = input.Key
		args.id = input.ID
	}
	if !validKey(args.key) {
		return args, invalidArguments()
	}
	return args, nil
}
func validID(value string) bool {
	return client.ValidID(value)
}

func validEventCursor(value string) bool {
	if value == "" || len(value) > 4096 || !utf8.ValidString(value) || value != strings.TrimSpace(value) {
		return false
	}
	for _, r := range value {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func toolDefinitions() []definition {
	limit := map[string]any{"type": "integer", "minimum": 1, "maximum": 100, "description": "Items in this explicit page; omission uses the service default."}
	cursor := map[string]any{"type": "string", "minLength": 1, "maxLength": 4096, "description": "Continuation cursor from this scoped read."}
	id := map[string]any{"type": "string", "minLength": 1, "maxLength": 128}
	status := map[string]any{"type": "string", "enum": []string{"active", "parked", "blocked", "completed"}}
	key := map[string]any{"type": "string", "minLength": 1, "maxLength": 128, "description": "Explicit printable ASCII idempotency key; retain the same key and request after an unknown outcome. Never generated or automatically retried."}
	title := map[string]any{"type": "string", "minLength": 1, "maxLength": 240, "description": "Nonblank UTF-8 title, at most 240 bytes after trimming surrounding whitespace."}
	brief := map[string]any{"type": "string", "maxLength": 32 << 10, "description": "Explicit UTF-8 brief, at most 32 KiB; empty clears it on edit."}
	workerEdit := map[string]any{"type": "string", "maxLength": 128, "description": "Worker in the bound project; empty clears assignment."}
	workerCreate := map[string]any{"type": "string", "maxLength": 128, "description": "Worker in the bound project; omission or empty leaves the job unassigned."}
	checkpointText := func(max int, required bool) map[string]any {
		value := map[string]any{"type": "string", "maxLength": max, "description": "Exact UTF-8 text; byte limits and the 16 KiB aggregate bound apply. C0 controls except tab, CR and LF, and DEL, are forbidden."}
		if required {
			value["minLength"] = 1
		}
		return value
	}
	schema := func(props map[string]any, required ...string) map[string]any {
		v := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
		if len(required) > 0 {
			v["required"] = required
		}
		return v
	}
	progress := schema(map[string]any{
		"summary":  checkpointText(8<<10, false),
		"next":     checkpointText(8<<10, false),
		"blocker":  checkpointText(4<<10, false),
		"evidence": map[string]any{"type": "array", "maxItems": 10, "items": checkpointText(1024, true)},
	})
	progress["minProperties"] = 1
	progress["description"] = "Edit current progress: omit fields to keep them, use an empty string or evidence array to clear them."
	editSchema := schema(map[string]any{"idempotency_key": key, "job_id": id, "expected_revision": map[string]any{"type": "integer", "minimum": 1, "maximum": int64(math.MaxInt64 - 1)}, "title": title, "brief": brief, "worker_id": workerEdit, "status": status, "progress": progress}, "idempotency_key", "job_id", "expected_revision")
	editSchema["anyOf"] = []any{
		map[string]any{"required": []string{"title"}}, map[string]any{"required": []string{"brief"}},
		map[string]any{"required": []string{"worker_id"}}, map[string]any{"required": []string{"status"}}, map[string]any{"required": []string{"progress"}},
	}
	return append([]definition{
		{"presentation_read", "Read the bound project appearance and metadata watermark explicitly. No ordinary job or inbox call includes settings; no provider work or mutation.", schema(map[string]any{})},
		{"context", "Inspect the immutable local profile configuration; no service verification or credential read.", schema(map[string]any{})},
		{"doctor", "Verify the configured service instance, project and worker without provider work.", schema(map[string]any{})},
		{"workers_list", "Read one compact active-worker page; include_retired explicitly includes retained historical identities.", schema(map[string]any{"limit": limit, "cursor": cursor, "include_retired": map[string]any{"type": "boolean"}})},
		{"jobs_list", "Read one compact job page with explicit optional worker/status filters.", schema(map[string]any{"limit": limit, "cursor": cursor, "worker_id": id, "status": status})},
		{"jobs_assigned", "Read one compact job page assigned to the bound worker; no primary/resume-context claim.", schema(map[string]any{"limit": limit, "cursor": cursor, "status": status})},
		{"job_read", "Read explicit full detail and brief for one job.", schema(map[string]any{"job_id": id}, "job_id")},
		{"job_history", "Read one explicit bounded full-state history page for a job.", schema(map[string]any{"job_id": id, "limit": limit, "cursor": cursor}, "job_id")},
		{"job_checkpoint_append", "Recover an original retained checkpoint receipt using the same principal, binding, key and request. For new progress use job_edit.progress. No automatic retry.", schema(map[string]any{"job_id": id, "idempotency_key": key, "expected_job_revision": map[string]any{"type": "integer", "minimum": 1, "maximum": int64(math.MaxInt64)}, "done": checkpointText(8<<10, true), "next": checkpointText(8<<10, true), "blocker": checkpointText(4<<10, false), "evidence": map[string]any{"type": "array", "maxItems": 10, "items": checkpointText(1024, true)}}, "job_id", "idempotency_key", "expected_job_revision", "done", "next")},
		{"job_checkpoint_latest", "Read the current job revision and latest checkpoint, or explicit null when none exists; the captured checkpoint revision may be older.", schema(map[string]any{"job_id": id}, "job_id")},
		{"job_checkpoint_history", "Read one explicit full checkpoint archive page in descending sequence order; no automatic archive reads.", schema(map[string]any{"job_id": id, "limit": limit, "cursor": cursor}, "job_id")},
		{"inbox_list", "Read one compact preview page for the bound worker, or a recipient selected by worker_id, with project read permission and the acting identity unchanged; never mark seen or acknowledged.", schema(map[string]any{"worker_id": id, "limit": limit, "cursor": cursor, "unread": map[string]any{"type": "boolean"}, "unacknowledged": map[string]any{"type": "boolean"}})},
		{"inbox_snapshot", "Read one bounded compact inbox page and its explicit scoped event cursor; no cursor is saved, no messages are marked seen or acknowledged, and no provider work occurs.", schema(map[string]any{"limit": limit, "cursor": cursor, "unread": map[string]any{"type": "boolean"}, "unacknowledged": map[string]any{"type": "boolean"}})},
		{"inbox_events", "Read one bounded incoming-message event page after an explicit cursor, optionally waiting up to 4000 ms. No cursor is saved, no automatic polling or subscription occurs, messages are never marked seen or acknowledged, and no provider work occurs.", schema(map[string]any{"cursor": map[string]any{"type": "string", "minLength": 1, "maxLength": 4096, "description": "Required explicit cursor from a scoped snapshot or replay page."}, "limit": limit, "wait_ms": map[string]any{"type": "integer", "minimum": 0, "maximum": 4000, "description": "One bounded wait; omission returns immediately."}}, "cursor")},
		{"inbox_thread", "Read one explicit conversation page with full immutable bodies; no receipt-state change.", schema(map[string]any{"conversation_id": id, "limit": limit, "cursor": cursor}, "conversation_id")},
		{"jobs_create", "Create a job in the bound project using an explicit key; return a compact receipt, without rereading brief/history.", schema(map[string]any{"idempotency_key": key, "title": title, "brief": brief, "worker_id": workerCreate, "status": status}, "idempotency_key", "title")},
		{"job_edit", "Edit selected job fields or current progress with an explicit key and expected revision; empty brief/worker clears those fields. No automatic retry.", editSchema},
		{"inbox_send", "Send an immutable message as the bound worker with an explicit key, optionally replying to a message; return a compact receipt.", schema(map[string]any{"idempotency_key": key, "recipient_worker_id": id, "body": map[string]any{"type": "string", "minLength": 1, "maxLength": 16 << 10}, "reply_to_message_id": id}, "idempotency_key", "recipient_worker_id", "body")},
		{"inbox_seen", "Explicitly mark a message seen as its bound recipient worker using the supplied key.", schema(map[string]any{"idempotency_key": key, "message_id": id}, "idempotency_key", "message_id")},
		{"inbox_ack", "Explicitly acknowledge a message, also establishing seen, using the supplied key. Defaults to the bound recipient; an explicit worker_id for another recipient requires project management and keeps the acting identity unchanged.", schema(map[string]any{"worker_id": id, "idempotency_key": key, "message_id": id}, "idempotency_key", "message_id")},
	}, reviewDefinitions()...)
}
