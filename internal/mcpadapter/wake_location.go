package mcpadapter

import (
	"encoding/json"

	"github.com/benhook1013/FireController/internal/client"
	"github.com/benhook1013/FireController/internal/strictjson"
)

func wakeLocationTool(name string) bool {
	return name == "worker_wake_location_read" || name == "worker_wake_location_claim" || name == "worker_role_read" || name == "worker_role_replace" || name == "project_roles_list" || name == "project_role_set" || name == "project_role_history"
}

func wakeLocationArguments(name string, data json.RawMessage) (arguments, error) {
	var args arguments
	if name == "project_role_set" {
		// worker_id here is the new holder, and empty vacates the role.
		var in struct {
			Key      string  `json:"idempotency_key"`
			Role     string  `json:"role"`
			Worker   *string `json:"worker_id"`
			Revision *int64  `json:"expected_revision"`
		}
		if len(data) > 16<<10 || strictjson.Decode(data, &in) != nil || !validKey(in.Key) || !client.ValidRoleName(in.Role) || in.Worker == nil || *in.Worker != "" && !validID(*in.Worker) || in.Revision == nil || *in.Revision < 0 {
			return args, invalidArguments()
		}
		args.role, args.key = in.Role, in.Key
		args.roleSet = client.SetProjectRoleRequest{ExpectedRevision: *in.Revision, WorkerID: *in.Worker}
		return args, nil
	}
	cleaned, worker, ok := selectedWorkerArguments(data)
	if !ok {
		return args, invalidArguments()
	}
	args.worker = worker
	if len(cleaned) == 0 {
		cleaned = []byte("{}")
	}
	if len(cleaned) > 128<<10 || strictjson.Validate(cleaned) != nil {
		return args, invalidArguments()
	}
	if name == "worker_role_replace" {
		var in struct {
			Key      string  `json:"idempotency_key"`
			Revision *int64  `json:"expected_revision"`
			Body     *string `json:"body"`
		}
		if len(cleaned) > 128<<10 || strictjson.Decode(cleaned, &in) != nil || !validKey(in.Key) || in.Revision == nil || in.Body == nil {
			return args, invalidArguments()
		}
		args.roleBrief = client.ReplaceRoleBriefRequest{ExpectedRevision: *in.Revision, Body: *in.Body}
		if client.ValidateRoleBriefRequest(args.roleBrief) != nil {
			return args, invalidArguments()
		}
		args.key = in.Key
		return args, nil
	}
	if name == "project_role_history" {
		var in struct {
			Role   string `json:"role"`
			Limit  int    `json:"limit,omitempty"`
			Cursor string `json:"cursor,omitempty"`
		}
		if worker != "" || strictjson.Decode(cleaned, &in) != nil || !client.ValidRoleName(in.Role) || in.Limit < 0 || in.Limit > 100 || len(in.Cursor) > 32 {
			return args, invalidArguments()
		}
		args.role = in.Role
		args.limit, args.cursor = in.Limit, in.Cursor
		return args, nil
	}
	if name == "project_roles_list" {
		if worker != "" || strictjson.Decode(cleaned, &struct{}{}) != nil {
			return args, invalidArguments()
		}
		return args, nil
	}
	if name == "worker_wake_location_read" || name == "worker_role_read" {
		if strictjson.Decode(cleaned, &struct{}{}) != nil {
			return args, invalidArguments()
		}
		return args, nil
	}
	var in struct {
		Key      string `json:"idempotency_key"`
		Kind     string `json:"kind"`
		Host     string `json:"host,omitempty"`
		Target   string `json:"target"`
		HostWake bool   `json:"host_wake,omitempty"`
	}
	if strictjson.Decode(cleaned, &in) != nil || !validKey(in.Key) {
		return args, invalidArguments()
	}
	args.wakeLocation = client.WakeLocationClaim{Kind: in.Kind, Host: in.Host, Target: in.Target, HostWake: in.HostWake}
	if client.ValidateWakeLocationClaim(args.wakeLocation) != nil {
		return args, invalidArguments()
	}
	args.key = in.Key
	return args, nil
}

func wakeLocationDefinitions() []definition {
	token := func(max int) map[string]any {
		return map[string]any{"type": "string", "minLength": 1, "maxLength": max, "pattern": "^[A-Za-z0-9._:-]+$"}
	}
	worker := map[string]any{"type": "string", "minLength": 1, "maxLength": 128}
	return []definition{
		{"worker_role_read", "Read the selected same-project worker's (default acting worker) role brief: one free-text 'who I am and how I work' that the worker keeps tidy. Revision 0 means none yet. doctor also returns it.", map[string]any{"type": "object", "properties": map[string]any{"worker_id": worker}, "additionalProperties": false}},
		{"worker_role_replace", "Replace the selected same-project worker's (default acting worker) whole role brief with an explicit expected_revision and idempotency key. One free-text field of at most 8 KiB (light headings like 'Who I am' / 'How I work' are fine). Record standing instructions the human gives this worker here, merged tidily rather than appended forever.", map[string]any{"type": "object", "properties": map[string]any{
			"worker_id":         worker,
			"idempotency_key":   map[string]any{"type": "string", "minLength": 1, "maxLength": 128},
			"expected_revision": map[string]any{"type": "integer", "minimum": 0},
			"body":              map[string]any{"type": "string", "maxLength": 8192},
		}, "required": []string{"idempotency_key", "expected_revision", "body"}, "additionalProperties": false}},
		{"project_roles_list", "List this project's roles: named responsibilities (for example contact, review-queue-owner) each pointing at one worker, with state held, vacant or vacant_holder_retired. Message a role with recipient_worker_id role:NAME (project = role:contact).", map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}},
		{"project_role_set", "Move a role to an active worker of this project (or vacate it with worker_id \"\"), with an explicit expected_revision (0 for a new role) and idempotency key. One change moves every message and notice addressed to the role; history keeps each move. contact receives messages sent to project and notices nobody owns; review-queue-owner receives every review notice.", map[string]any{"type": "object", "properties": map[string]any{
			"role":              map[string]any{"type": "string", "pattern": "^[a-z][a-z0-9-]{0,62}$"},
			"worker_id":         map[string]any{"type": "string", "maxLength": 128},
			"idempotency_key":   map[string]any{"type": "string", "minLength": 1, "maxLength": 128},
			"expected_revision": map[string]any{"type": "integer", "minimum": 0},
		}, "required": []string{"role", "worker_id", "idempotency_key", "expected_revision"}, "additionalProperties": false}},
		{"project_role_history", "Read one role's moves, newest first, one page at a time.", map[string]any{"type": "object", "properties": map[string]any{
			"role":   map[string]any{"type": "string", "pattern": "^[a-z][a-z0-9-]{0,62}$"},
			"limit":  map[string]any{"type": "integer", "minimum": 1, "maximum": 100},
			"cursor": map[string]any{"type": "string", "minLength": 1, "maxLength": 32},
		}, "required": []string{"role"}, "additionalProperties": false}},
		{"worker_wake_location_read", "Read where the selected same-project worker (default bound worker) last said its agent lives, so a local wake helper can wake that chat. Revision 0 means no claim.", map[string]any{"type": "object", "properties": map[string]any{"worker_id": worker}, "additionalProperties": false}},
		{"worker_wake_location_claim", "Say where this worker's agent lives now so FireController messages and job assignments can wake this chat. Call it once at chat start. Codex: kind codex, target $CODEX_THREAD_ID, host from `hostname`. Claude Code: kind claude, target $CLAUDE_CODE_SESSION_ID, host from `hostname`. claude.ai session: kind routine, target the trig_ id of the routine pinned to this session, no host. When the machine has explicitly enabled a project host wake helper, a project manager may opt in their own Codex claim or approve another worker's matching self-claimed location with host_wake=true. The newest claim wins and replaces any other chat; repeating the current claim is unchanged.", map[string]any{"type": "object", "properties": map[string]any{
			"worker_id":       worker,
			"idempotency_key": map[string]any{"type": "string", "minLength": 1, "maxLength": 128},
			"kind":            map[string]any{"type": "string", "enum": []string{"codex", "claude", "routine"}},
			"host":            token(253),
			"target":          token(200),
			"host_wake":       map[string]any{"type": "boolean"},
		}, "required": []string{"idempotency_key", "kind", "target"}, "additionalProperties": false}},
	}
}
