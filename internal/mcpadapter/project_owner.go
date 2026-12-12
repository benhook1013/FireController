package mcpadapter

import (
	"bytes"
	"context"
	"encoding/json"
	"math"

	"github.com/FireController-FireDevOps/FireController/internal/client"
	"github.com/FireController-FireDevOps/FireController/internal/strictjson"
	"github.com/FireController-FireDevOps/FireController/internal/workerspawn"
)

type ownerManagementInvocation struct {
	name, key, id string
	project       string
	archived      bool
	confirm       string
	create        client.CreateProjectRequest
	add           client.AddProjectCredentialRequest
	policy        client.ConfigureReviewPolicyRequest
	execution     client.ConfigureReviewExecutionRequest
	settlement    client.SettleReviewAttemptRequest
	recovery      client.RecoverHostedReviewRequest
	unreadRelease client.ReleaseUnreadHostedRequest
	worker        client.CreateWorkerRequest
	spawn         workerspawn.Request
	grant         client.GrantProjectCredentialRequest
	update        client.UpdateProjectCredentialRequest
	control       client.ReviewOperationControl
	watched       client.ReplaceWatchedBranchesRequest
}

func ownerManagementTool(name string) bool {
	switch name {
	case "review_operation_control", "review_policy_read", "review_policy_configure", "review_execution_configure", "review_attempt_settle", "review_hosted_recover", "review_hosted_release", "worker_create", "worker_spawn", "worker_retirement_read", "worker_retire", "project_credential_grant", "project_credential_revoke", "project_credential_update", "project_list", "project_create", "project_archive", "project_restore", "project_delete", "project_credentials_list", "project_credential_add", "project_credential_label", "worker_restore", "worker_wake_location_clear", "project_watched_branches_read", "project_watched_branches_set":
		return true
	}
	return false
}
func ownerManagementWrite(name string) bool {
	return ownerManagementTool(name) && name != "review_policy_read" && name != "worker_retirement_read" && name != "project_list" && name != "project_credentials_list" && name != "project_watched_branches_read"
}
func ownerManagementDestructive(name string) bool {
	return ownerManagementWrite(name) && name != "worker_create" && name != "project_credential_grant" && name != "project_create" && name != "project_credential_add" && name != "project_credential_label" && name != "project_restore" && name != "worker_restore"
}

// targetProjectTool lists tools that accept target_project: another project
// the same credential manages, addressed without an acting worker.
func targetProjectTool(name string) bool {
	switch name {
	case "review_execution_configure", "worker_create", "worker_retire", "worker_restore", "project_credential_label", "project_credential_grant", "project_credential_revoke", "project_credential_update", "project_credential_add", "project_credentials_list", "project_archive", "project_restore", "project_delete", "project_watched_branches_read", "project_watched_branches_set":
		return true
	}
	return false
}
func ownerDecode(raw json.RawMessage, out any, required ...string) bool {
	if len(raw) == 0 {
		raw = []byte("{}")
	}
	if strictjson.Decode(raw, out) != nil {
		return false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return false
	}
	for _, v := range fields {
		if bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			return false
		}
	}
	for _, k := range required {
		if _, ok := fields[k]; !ok {
			return false
		}
	}
	return true
}
func ownerManagementArguments(name string, raw json.RawMessage) (arguments, error) {
	var args arguments
	in := &ownerManagementInvocation{name: name}
	maxBytes := 32 << 10
	if name == "worker_spawn" {
		maxBytes = workerspawn.MaxRequestBytes + 1024
	}
	if len(raw) > maxBytes {
		return args, invalidArguments()
	}
	if name == "worker_retirement_read" {
		var input struct {
			Worker string `json:"worker_id"`
		}
		if !ownerDecode(raw, &input, "worker_id") || !validID(input.Worker) {
			return args, invalidArguments()
		}
		in.id = input.Worker
		args.ownerManagement = in
		return args, nil
	}
	if name == "review_policy_read" {
		if !ownerDecode(raw, &struct{}{}) {
			return args, invalidArguments()
		}
		args.ownerManagement = in
		return args, nil
	}
	if name == "project_list" {
		var input struct {
			IncludeArchived bool `json:"include_archived"`
		}
		if !ownerDecode(raw, &input) {
			return args, invalidArguments()
		}
		in.archived = input.IncludeArchived
		args.ownerManagement = in
		return args, nil
	}
	if name == "project_credentials_list" || name == "project_watched_branches_read" {
		var input struct {
			TargetProject string `json:"target_project"`
		}
		if !ownerDecode(raw, &input) || input.TargetProject != "" && !validID(input.TargetProject) {
			return args, invalidArguments()
		}
		in.project = input.TargetProject
		args.ownerManagement = in
		return args, nil
	}
	if strictjson.Validate(raw) != nil {
		return args, invalidArguments()
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return args, invalidArguments()
	}
	if json.Unmarshal(fields["idempotency_key"], &in.key) != nil || !validKey(in.key) {
		return args, invalidArguments()
	}
	delete(fields, "idempotency_key")
	if targetProjectTool(name) {
		if raw, ok := fields["target_project"]; ok {
			if json.Unmarshal(raw, &in.project) != nil || !validID(in.project) {
				return args, invalidArguments()
			}
			delete(fields, "target_project")
		}
	}
	idField := ""
	switch name {
	case "review_operation_control":
		idField = "operation_id"
	case "review_attempt_settle", "review_hosted_recover", "review_hosted_release":
		idField = "attempt_id"
	case "worker_retire", "worker_restore":
		idField = "worker_id"
	case "project_credential_add", "project_credential_label":
		idField = "credential_id"
	case "project_credential_revoke", "project_credential_update":
		idField = "credential_id"
	}
	if idField != "" {
		if json.Unmarshal(fields[idField], &in.id) != nil || !validID(in.id) {
			return args, invalidArguments()
		}
		delete(fields, idField)
	}
	body, _ := json.Marshal(fields)
	valid := false
	switch name {
	case "review_operation_control":
		valid = ownerDecode(body, &in.control, "expected_revision", "action") && client.ValidateReviewOperationControl(in.id, in.control) == nil
	case "review_policy_configure":
		valid = ownerDecode(body, &in.policy, "expected_revision", "required_channels", "max_review_files") && client.ValidateConfigureReviewPolicy(in.policy) == nil
	case "review_execution_configure":
		valid = ownerDecode(body, &in.execution, "expected_revision", "capability_id", "mode", "queue", "channels", "paused") && client.ValidateConfigureReviewExecution(in.execution) == nil
	case "review_attempt_settle":
		valid = ownerDecode(body, &in.settlement, "expected_revision", "expected_repository_id", "expected_head_sha", "expected_external_id", "external_action_stopped", "reason", "evidence_reference") && client.ValidateSettleReviewAttempt(in.id, in.settlement) == nil
	case "review_hosted_recover":
		valid = ownerDecode(body, &in.recovery, "expected_revision", "operation_id", "capability_id", "repository_id", "head_sha", "external_id", "capture_sha256") && client.ValidateRecoverHostedReview(in.id, in.recovery) == nil
	case "review_hosted_release":
		valid = ownerDecode(body, &in.unreadRelease, "expected_revision", "operation_id", "reason") && client.ValidateReleaseUnreadHosted(in.id, in.unreadRelease) == nil
	case "worker_spawn":
		valid = ownerDecode(body, &in.spawn, "name", "role_brief", "host", "kind", "cwd") && in.spawn.Valid()
	case "worker_create":
		valid = ownerDecode(body, &in.worker, "name") && client.ValidateCreateWorker(in.worker) == nil
	case "project_credential_grant":
		valid = ownerDecode(body, &in.grant, "token_sha256", "permissions") && (fields["connector_worker_id"] == nil || validID(in.grant.ConnectorWorkerID)) && client.ValidateGrantProjectCredential(in.grant) == nil
	case "worker_retire", "project_credential_revoke", "worker_restore", "project_archive", "project_restore":
		valid = ownerDecode(body, &struct{}{})
	case "project_create":
		valid = ownerDecode(body, &in.create, "name", "repository") && client.ValidateCreateProject(in.create) == nil
	case "project_watched_branches_set":
		valid = ownerDecode(body, &in.watched, "expected_revision", "branches") && in.watched.ExpectedRevision >= 0 && client.ValidWatchedBranches(in.watched.Branches)
	case "project_delete":
		var input struct {
			ConfirmHandle string `json:"confirm_handle"`
		}
		valid = ownerDecode(body, &input, "confirm_handle") && input.ConfirmHandle != ""
		in.confirm = input.ConfirmHandle
	case "project_credential_label":
		var input struct {
			Label string `json:"label"`
		}
		valid = ownerDecode(body, &input, "label") && client.ValidateCredentialLabel(in.id, input.Label) == nil
		in.confirm = input.Label
	case "project_credential_add":
		valid = ownerDecode(body, &in.add, "permissions") && client.ValidateAddProjectCredential(in.id, in.add) == nil
	case "worker_wake_location_clear":
		var input struct {
			WorkerID string `json:"worker_id"`
		}
		valid = ownerDecode(body, &input) && (input.WorkerID == "" || validID(input.WorkerID))
		in.id = input.WorkerID
	case "project_credential_update":
		valid = ownerDecode(body, &in.update, "expected_permissions", "permissions") && client.ValidateUpdateProjectCredential(in.id, in.update) == nil
	}
	if !valid {
		return args, invalidArguments()
	}
	args.ownerManagement = in
	return args, nil
}
func executeOwnerManagement(ctx context.Context, c *client.Client, in *ownerManagementInvocation) (any, error) {
	if in.project != "" {
		var err error
		if c, err = c.ForProject(in.project); err != nil {
			return nil, err
		}
	}
	switch in.name {
	case "project_list":
		return c.ListProjects(ctx, in.archived, client.PageOptions{Limit: 100})
	case "project_create":
		return c.CreateProject(ctx, in.key, in.create)
	case "project_archive":
		return c.ArchiveProject(ctx, in.key)
	case "project_restore":
		return c.RestoreProject(ctx, in.key)
	case "project_delete":
		return c.DeleteProject(ctx, in.key, in.confirm)
	case "project_credentials_list":
		return c.ProjectCredentials(ctx)
	case "project_watched_branches_read":
		return c.WatchedBranches(ctx)
	case "project_watched_branches_set":
		return c.ReplaceWatchedBranches(ctx, in.key, in.watched)
	case "project_credential_add":
		return c.AddProjectCredential(ctx, in.key, in.id, in.add)
	case "project_credential_label":
		return c.LabelProjectCredential(ctx, in.key, in.id, in.confirm)
	case "worker_restore":
		return c.RestoreWorker(ctx, in.key, in.id)
	case "worker_wake_location_clear":
		if in.id != "" {
			return c.ClearWakeLocation(ctx, in.key, in.id)
		}
		return c.ClearWakeLocation(ctx, in.key)
	case "review_operation_control":
		return c.ControlReviewOperation(ctx, in.key, in.id, in.control)
	case "review_policy_read":
		return c.ReviewPolicy(ctx)
	case "review_policy_configure":
		return c.ConfigureReviewPolicy(ctx, in.key, in.policy)
	case "review_execution_configure":
		return c.ConfigureReviewExecution(ctx, in.key, in.execution)
	case "review_attempt_settle":
		return c.SettleReviewAttempt(ctx, in.key, in.id, in.settlement)
	case "review_hosted_recover":
		return c.RecoverHostedReview(ctx, in.key, in.id, in.recovery)
	case "review_hosted_release":
		return c.ReleaseUnreadHosted(ctx, in.key, in.id, in.unreadRelease)
	case "worker_retirement_read":
		return c.WorkerRetirement(ctx, in.id)
	case "worker_retire":
		return c.RetireWorker(ctx, in.key, in.id)
	case "worker_spawn":
		return c.SpawnWorker(ctx, in.key, in.spawn)
	case "worker_create":
		return c.CreateWorker(ctx, in.key, in.worker)
	case "project_credential_grant":
		return c.GrantProjectCredential(ctx, in.key, in.grant)
	case "project_credential_revoke":
		return c.RevokeProjectCredential(ctx, in.key, in.id)
	case "project_credential_update":
		return c.UpdateProjectCredential(ctx, in.key, in.id, in.update)
	}
	return nil, invalidArguments()
}
func ownerManagementDefinitions() []definition {
	text := func(max int) map[string]any { return map[string]any{"type": "string", "maxLength": max} }
	integer := func(min, max int64) map[string]any {
		return map[string]any{"type": "integer", "minimum": min, "maximum": max}
	}
	strEnum := func(values ...string) map[string]any { return map[string]any{"type": "string", "enum": values} }
	channels := map[string]any{"type": "array", "minItems": 1, "maxItems": 2, "uniqueItems": true, "items": strEnum("cli", "hosted")}
	permissions := map[string]any{"type": "array", "minItems": 1, "maxItems": 3, "uniqueItems": true, "items": strEnum("read", "write", "manage"), "contains": strEnum("read", "manage")}
	key := text(128)
	key["minLength"] = 1
	revision := integer(0, math.MaxInt64-1)
	sha := text(40)
	sha["pattern"] = "^[a-f0-9]{40}$"
	var defs []definition
	add := func(name, desc string, props map[string]any, required ...string) {
		schema := map[string]any{"type": "object", "additionalProperties": false, "properties": props}
		if len(required) > 0 {
			schema["required"] = required
		}
		defs = append(defs, definition{name, desc, schema})
	}
	operationID := text(49)
	operationID["pattern"] = "^review_operation_[a-f0-9]{32}$"
	add("review_operation_control", "Project writer: abandon_reply_wait ends the automatic CodeRabbit reply recheck of a held hosted_allowance_reply_pending operation so one fresh request can post a new query; the operation and its revision stay unchanged. Otherwise pause, resume or cancel only a queued undispatched operation using its current revision and an explicit key. Pause preserves the retry deadline; resume retries this same operation when due. Cancel withdraws intent, never an issued provider request. Posting/active/uncertain work refuses. No changes to grants, taper, findings or project pause. Pause/resume cannot edit head or out-of-order intent. For an authorized comparison/order change, cancel while still queued with current guards; after success, use a fresh current-head/config request/key. Respect any known cooldown because a replacement does not inherit the canceled timer. allow_out_of_order bypasses predecessor dependencies only, not earlier queued Hosted priority. Held target_changed needs a qualified current open comparison and fresh authorized request/key, respecting known cooldowns.", map[string]any{"operation_id": operationID, "expected_revision": integer(1, math.MaxInt64-1), "action": strEnum("pause", "resume", "cancel", "abandon_reply_wait"), "idempotency_key": key}, "operation_id", "expected_revision", "action", "idempotency_key")
	add("review_policy_read", "Read this project's current configured review requirements, policy revision and attribution. No source refresh or provider action.", map[string]any{})
	roundBounds := map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{"minimum": integer(0, 1000), "maximum": integer(1, 1000)}, "required": []string{"minimum", "maximum"}}
	roundDefaults := map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{"hosted": roundBounds, "cli": roundBounds}, "required": []string{"hosted", "cli"}}
	add("review_policy_configure", "Project writer: replace current review requirements with exact expected_revision and explicit key. max_review_files zero means no project ceiling; provider limits remain separate. Optional block_reviews_on_incoming_findings defaults to false and controls review starts, independently of merge readiness. Optional round_defaults sets hosted/cli minimum and maximum for newly initialized PR controls only; omission uses product defaults. Existing controls and taper are unchanged; no review request. See docs/review-round-controls.md.", map[string]any{"idempotency_key": key, "expected_revision": revision, "required_channels": channels, "max_review_files": integer(0, 100000), "round_defaults": roundDefaults, "block_reviews_on_incoming_findings": map[string]any{"type": "boolean"}}, "idempotency_key", "expected_revision", "required_channels", "max_review_files")
	add("review_execution_configure", "Project writer: full guarded replacement of existing capability selection, mode, ordered scheduling queue, channels and pause. Read current configuration and preserve fields outside the intended change. Preserve the current capability_id; capability installation and initial binding are instance-owned. Existing controls/history remain; this requests no review.", map[string]any{"idempotency_key": key, "expected_revision": revision, "capability_id": text(128), "mode": strEnum("independent", "stacked"), "queue": map[string]any{"type": "array", "uniqueItems": true, "items": integer(1, 2147483647)}, "channels": channels, "paused": map[string]any{"type": "boolean"}}, "idempotency_key", "expected_revision", "capability_id", "mode", "queue", "channels", "paused")
	add("review_attempt_settle", "Project writer: settle eligible attempts with a verified external stop (external_action_stopped:true), or explicitly abandon a confirmed issued pending Hosted request without claiming it stopped (false). The server checks eligibility. Read review_operation_read with its default compact view for attempt_id and settlement_target; use attempt_revision as expected_revision. These guard facts prove neither eligibility nor termination. Preserve exact guards and explicit reason/evidence. Local settlement does not stop a provider, invent evidence, automatically retry, award completion credit or request another review. Preserve original history and trigger identity for late-result pickup.", map[string]any{"idempotency_key": key, "attempt_id": text(128), "expected_revision": integer(1, math.MaxInt64-1), "expected_repository_id": integer(1, math.MaxInt64), "expected_head_sha": sha, "expected_external_id": text(128), "external_action_stopped": map[string]any{"type": "boolean", "description": "Required explicit choice: true asserts an independently verified external stop; false requests operator abandonment only for a confirmed issued pending Hosted request and makes no stop claim."}, "reason": text(1024), "evidence_reference": text(1024)}, "idempotency_key", "attempt_id", "expected_revision", "expected_repository_id", "expected_head_sha", "expected_external_id", "external_action_stopped", "reason", "evidence_reference")
	digest := text(64)
	digest["pattern"] = "^[a-f0-9]{64}$"
	add("review_hosted_recover", "Project writer: recover an original Hosted result from the unchanged capture of an audited incomplete release. Read review_operation_read and use its attempt_id and hosted_recovery_target. This uses retained evidence and starts no provider work. Use the original key after an unknown outcome.", map[string]any{"idempotency_key": key, "attempt_id": text(128), "expected_revision": integer(3, math.MaxInt64-1), "operation_id": operationID, "capability_id": text(128), "repository_id": integer(1, math.MaxInt64), "head_sha": sha, "external_id": text(128), "capture_sha256": digest}, "idempotency_key", "attempt_id", "expected_revision", "operation_id", "capability_id", "repository_id", "head_sha", "external_id", "capture_sha256")
	add("review_hosted_release", "Project writer: release the Hosted lane hold of a finished Hosted review that could not be imported (failed / hosted_finished_incomplete) without recovering it. Prefer review_hosted_recover whenever review_operation_read shows a hosted_recovery_target that decodes. Use the operation's attempt_id and the attempt revision as expected_revision, with a reason that is kept. The findings stay unread; no provider work. Use the original key after an unknown outcome.", map[string]any{"idempotency_key": key, "attempt_id": text(128), "expected_revision": integer(3, math.MaxInt64-1), "operation_id": operationID, "reason": text(1024)}, "idempotency_key", "attempt_id", "expected_revision", "operation_id", "reason")
	add("worker_retirement_read", "Read a worker retirement preview: unfinished assigned jobs, pending direct/assigned-job notes and unacknowledged messages, with total counts and up to 20 IDs each. Reassign/finish jobs, reassign/resolve notes and explicitly acknowledge messages first; no automatic changes. Preview is not a reservation.", map[string]any{"worker_id": text(128)}, "worker_id")
	add("worker_retire", "Project writer: retire one worker after atomic unfinished-job, pending-note and unacknowledged-message checks. One-way, preserves historical references; never reassigns work, acknowledges messages, deletes credentials or changes acting identity. Use retirement preview first. Exact-key replay is retained; no automatic mutation retry.", map[string]any{"worker_id": text(128), "idempotency_key": key}, "worker_id", "idempotency_key")
	add("worker_spawn", "Project manager: create a worker, set its role, assign an active job and queue its first Codex or Claude Code chat on an opted-in host. Supply job_id with expected_revision, or title with brief. Replay the exact request and key for the latest launch state and chat ID.", map[string]any{
		"idempotency_key": key, "name": text(200), "role_brief": text(workerspawn.MaxRoleBrief),
		"job_id": text(128), "expected_revision": integer(1, math.MaxInt64-1), "title": text(240), "brief": text(workerspawn.MaxJobBrief),
		"host": text(253), "kind": strEnum("codex", "claude"), "cwd": text(4096), "model": text(128), "effort": text(32),
		"permission_mode": strEnum("default", "acceptEdits", "plan", "dontAsk", "auto"), "extra_instructions": text(workerspawn.MaxExtraInstructions),
	}, "idempotency_key", "name", "role_brief", "host", "kind", "cwd")

	add("worker_create", "Project writer: create one named worker in this bound project. Returns its ID; does not switch the acting worker, create credentials or start an agent.", map[string]any{"idempotency_key": key, "name": text(200)}, "idempotency_key", "name")
	add("project_credential_grant", "Project manager: grant this project to a distinct non-admin credential using only its lowercase SHA-256 digest. Raw tokens never enter tool arguments/output; generate/store credentials privately through onboarding. manage implies read/write. Select connector_worker_id to bind one active worker immutably. Explicit key; no other-project or instance authority.", map[string]any{"idempotency_key": key, "token_sha256": digest, "permissions": permissions, "connector_worker_id": text(128)}, "idempotency_key", "token_sha256", "permissions")
	target := text(128)
	target["description"] = "Optional: another project ID your credential manages (such as one just created), addressed without an acting worker. Omit for this project."
	branch := text(200)
	branch["minLength"] = 1
	branchList := map[string]any{"type": "array", "maxItems": 10, "uniqueItems": true, "items": branch}
	workerList := map[string]any{"type": "array", "minItems": 1, "maxItems": 16, "uniqueItems": true, "items": text(128)}
	add("project_list", "List projects your credential can read (the instance administrator sees all). Archived projects are hidden unless include_archived.", map[string]any{"include_archived": map[string]any{"type": "boolean"}})
	add("project_create", "Project manager: register a GitHub repository as a new project with your own (non-connector) credential, which becomes its manager. Optional worker_name creates the first worker. One repository belongs to one project. See docs/project-lifecycle.md.", map[string]any{"idempotency_key": key, "name": text(200), "repository": text(140), "handle": text(63), "worker_name": text(200), "watched_branches": branchList}, "idempotency_key", "name", "repository")
	add("project_watched_branches_read", "Read this project's watched branches: the branches whose head CI the instance health monitor watches, with the revision to pass when replacing them.", map[string]any{"target_project": target})
	add("project_watched_branches_set", "Project writer: replace the watched branches (zero to ten plain names, usually main and develop) under the current expected_revision (0 if never set). A watched branch whose head CI goes red opens a branch_ci_failed health issue for the operators; it clears when the head is green or the branch is unwatched. See docs/instance-health.md#watched-branch-ci.", map[string]any{"idempotency_key": key, "expected_revision": revision, "branches": branchList, "target_project": target}, "idempotency_key", "expected_revision", "branches")
	add("project_archive", "Project manager: hide a project and make it read-only for everyone, keeping all data and its repository. project_restore undoes it.", map[string]any{"idempotency_key": key, "target_project": target}, "idempotency_key")
	add("project_restore", "Project manager: make an archived project visible and writable again.", map[string]any{"idempotency_key": key, "target_project": target}, "idempotency_key")
	add("project_delete", "Project manager: permanently delete a project and every record in it, freeing its repository. confirm_handle must equal the project's handle. The server snapshots the whole database first. Credentials left with no project are revoked.", map[string]any{"idempotency_key": key, "confirm_handle": text(63), "target_project": target}, "idempotency_key", "confirm_handle")
	add("project_credentials_list", "Project manager: list active credential grants (kind personal or connector, permissions, connector workers, OAuth app, other shared projects) to find a credential_id.", map[string]any{"target_project": target})
	add("project_credential_add", "Project manager: give an existing login or connector (including an OAuth app) access to this project, keeping its token. Allowed for your own credential or one in another project you manage. A connector needs worker_ids (or [\"*\"] for all workers); a personal login takes none.", map[string]any{"idempotency_key": key, "credential_id": text(128), "permissions": permissions, "worker_ids": workerList, "target_project": target}, "idempotency_key", "credential_id", "permissions")
	add("project_credential_label", "Project manager: set a display label (1-80 characters, empty clears it) on a login or connector that has access here, so it can be told apart in project_credentials_list. Shared across projects; grants nothing.", map[string]any{"idempotency_key": key, "credential_id": text(128), "label": text(80), "target_project": target}, "idempotency_key", "credential_id", "label")
	add("worker_restore", "Project writer: undo a worker retirement if no active worker has its name.", map[string]any{"idempotency_key": key, "worker_id": text(128), "target_project": target}, "idempotency_key", "worker_id")
	add("worker_wake_location_clear", "Project writer: remove a worker's wake claim (default: the acting worker) so wakes stop until the next claim.", map[string]any{"idempotency_key": key, "worker_id": text(128)}, "idempotency_key")
	add("project_credential_revoke", "Project manager: revoke a known credential's access to this project only. Preserves its other-project grants; no token or acting identity change. Explicit key, original ID retained after unknown outcome.", map[string]any{"idempotency_key": key, "credential_id": text(128)}, "idempotency_key", "credential_id")
	add("project_credential_update", "Project manager: replace one existing non-admin credential's permissions in this project under an exact expected_permissions guard. Preserves credential, principal, token and worker binding; changes no other project. manage implies read/write. No hidden role or identity switching.", map[string]any{"idempotency_key": key, "credential_id": text(128), "expected_permissions": permissions, "permissions": permissions}, "idempotency_key", "credential_id", "expected_permissions", "permissions")
	for _, d := range defs {
		if targetProjectTool(d.name) {
			props := d.schema["properties"].(map[string]any)
			if _, ok := props["target_project"]; !ok {
				props["target_project"] = target
			}
		}
	}
	return defs
}
