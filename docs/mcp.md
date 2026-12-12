# Local MCP Tools

The daemon also supports opt-in [Streamable HTTP with dedicated worker-bound credentials](remote-mcp.md), issued by hand or through OAuth sign-in.

## Implemented boundary

`fcmcp` exposes the tools listed below over local stdio using the official [Go MCP SDK](https://github.com/modelcontextprotocol/go-sdk), pinned to v1.8.0. Tools call the shared typed HTTP client. The service owns authentication, project scope, permission checks, cursors and storage; the adapter never shells out to `fc`; explicit review requests authorize service-owned background provider work. Both CLI and MCP job/message and review-evidence mutations use the same typed client and API. [Unified job state](job-state.md) supplies one guarded update and one default working-context read; progress history is explicit. The [quiet message wait](message-wait.md) owns a persistent incoming stream for one bounded call. The [remote MCP contract](remote-mcp.md) defines the implemented Streamable HTTP surface, with static connector tokens or OAuth sign-in. Automatic chat wakeups remain unimplemented.

[Worker pause](worker-pause.md) is explicit coordination state and does not stop agents or change jobs, focus, messages or review execution.

[Default job reads](job-state.md#default-reads) return the selected brief, current progress, remaining checklist and compact pending job notes. Worker inbox, pause and focus use their own tools.

[Deferred notes](notes.md) own reminder/source scope, explicit consumption, compact previews and immutable revisions. Note operations perform no provider work. Default job reads include only compact pending notes attached to that exact job; full note bodies remain explicit.

Execution tool arguments and recovery are owned by [review execution](review-execution.md#bound-execution-tools).

[PR following](review-notifications.md) supplies durable merged/closed inbox notices independently of an active review wait. Ordinary explicit work follows automatically; optional `review_following_read` and `review_following_update` control only the bound worker's preference.

## Server instructions

The MCP server supplies the same short guidance on stdio and Streamable HTTP through the SDK's `initialize` and `server/discover` responses. The Go build embeds the canonical [everyday-use skill](../skills/firecontroller-use/SKILL.md), and the adapter sends only its marked core. It covers bound work, job updates, native CI waits, and where to find the separate review skill. It carries no installation data or project-specific policy. SDK tests compare the wire instructions with the marked skill section and exercise both handshakes. Tool schemas remain the authority for accepted arguments.

Use the [matching client bundle](releases.md#native-client-bundles) for the full local skills. Whether a host exposes or acts on the server instructions needs its own session check. See [remote connector qualification](remote-mcp.md#build-deployment-and-completion-proof).

## Configure one agent binding

Build with `make build`. Configure the host to launch this command with this agent's private profile:

```sh
/path/to/bin/fcmcp --profiles-file /private/profiles.json --profile project-builder
```

A repeatable process `FC_PROFILE` can replace the profile argument. The default profile file and credential-reference rules match the [CLI](development.md#private-profile-file). This connection keeps its startup instance/project/worker binding. There is no per-tool profile selector or workspace-wide current worker. Different grants or agent identities use separately bound processes/connections. Restart explicitly to select another binding.

Startup validates configuration without opening the credential or contacting the service. Initialization, discovery and local `context` also need no credential or network. Service calls load the selected protected credential and verify the bound instance before the scoped operation, using the [client bootstrap and operation budgets](agent-client.md#state-and-reconnect-semantics). An explicitly longer `review_start`, `review_selection_read`, `review_request`, `review_operation_read`, `review_source_refresh`, `review_checkpoint_publish` or `review_checkpoint_recover` wait and the quiet message wait use the [selected wait and bootstrap budgets](agent-client.md#quiet-asynchronous-waiting); they do not change other tool deadlines. Set a separate host deadline for [longer CI waits](#tools-and-output). Argument validation precedes credential and network access. Each actual MCP session owns a lazy finite-request connection pool, released when that session closes. Every service tool call still reloads the protected credential and performs authenticated instance verification; the pool retains only transport connections. Separate sessions have separate pools. Long message/provider waits retain their owned transport clones, so they do not occupy the finite-request pool.

`job_update` discovery presents one typed object with explicit selectors, guard and editable fields. It does not use root object-union alternatives. Progress text belongs inside `progress`, for example `"progress":{"summary":"Current result","next":"Next action"}`; `brief` is a separate top-level string. Omitted fields remain unchanged. Local validation identifies the invalid declared field or nested progress member, reports UTF-8 byte bounds without echoing authored text, and confirms that no request was sent.

The combined `job_update` body supports the API's 384 KiB encoded JSON limit, including escaped brief and progress text. Its tool arguments allow a further 1 KiB for selectors and the idempotency key; the stdio frame allows a further 16 KiB for the protocol envelope. Finding-decision/fix batches allow 2 MiB plus 1 KiB of selectors; the stdio frame allows a further 16 KiB. Native project-management documents retain the typed client/API document budgets (at most 256 KiB), with 1 KiB for their outer selectors and key. Other mutations retain their 256 KiB argument limit and ordinary reads retain 16 KiB. These transport allowances do not increase field or API body limits. A valid atomic CLI update can therefore be recovered through MCP using the same content and key without splitting it into new writes.

## Tools and output

| Tool | Input and result |
| --- | --- |
| `review_following_read` | Required pull_number; own worker's preference/revision and current enrolled scope, without provider work. |
| `review_following_update` | Required pull_number, expected_revision, following and idempotency_key; own worker follow/mute, with persistent explicit opt-out and no ownership or queue change. |
| `context` | No fields; configured local identity plus running client source revision/state, without service verification. |
| `presentation_read` | Explicit bound-project appearance snapshot and project-metadata watermark; no provider work or mutation. |
| `doctor` | No fields; verified instance/project/worker identity, current worker pause, effective [operator variables](operator-variables.md) as `operator_variables` and running client source revision/state. |
| `var_read` | Optional key; without it every effective [operator variable](operator-variables.md), with it one key's effective value and its instance and project entries. Read-only. |
| `health_issues_list` | Optional `all` and `limit`; open [instance health](instance-health.md) issues, or recent issues of every state. Read-only. |
| `health_issue_read` | `issue_id`; one instance health issue. Read-only. |
| `health_issue_resolve` | `issue_id`, `note`, `idempotency_key`; closes an open issue by hand and supersedes its pending notices. |
| `health_settings_read` | No input; operations home project, operator workers and whether a push topic is configured. Read-only. |
| `health_settings_replace` | `home_project`, `operators`, `idempotency_key`; instance administrators only. |
| `health_issue_report` | `kind` (`controller_fault`, `wake_failed` or `wake_stuck`), `state` (`open` or `resolved`), optional `detail`, optional `reference` (one FireController ID, `controller_fault` only), `idempotency_key`; opens or resolves the bound worker's one issue of that kind and reference. `controller_fault` is how an agent in any project tells whoever runs FireController that FireController misbehaved or that the agent needs access it lacks. |
| `health_test_push` | `idempotency_key`; sends one test phone push, at most once a minute. |
| `workers_list` | Optional limit/cursor; one compact worker page. |
| `worker_pause_read` | Optional worker_id in the bound project; defaults to the acting worker. Reads explicit pause, reason and independent revision without switching identity. |
| `worker_pause_history` | Optional same-project worker_id/limit/cursor; one explicit newest-first pause-history page. Worker selection does not change the actor. |
| `worker_role_read` | Optional same-project worker_id; the worker's role brief, revision 0 when none. |
| `worker_role_replace` | Optional same-project worker_id plus idempotency_key, expected_revision and body; replaces the worker's whole role brief. See [worker role brief](worker-role.md). |
| `project_roles_list` | No arguments; lists the project's roles with holder and state. See [project roles](project-roles.md). |
| `project_role_set` | role, worker_id (empty vacates), idempotency_key and expected_revision; moves a role. |
| `project_role_history` | role plus optional limit and cursor; the role's changes, newest first. |
| `worker_wake_location_read` | Optional same-project worker_id; the worker's current wake location, revision 0 when unclaimed. |
| `worker_wake_location_claim` | Optional same-project worker_id plus idempotency_key, kind, host and target; says which chat the worker's agent lives in so a local wake helper can wake it. Newest claim wins. See [worker wake-ups](worker-wake.md). |
| `jobs_list` | Optional worker_id/status/limit/cursor; one compact job page. |
| `jobs_assigned` | Optional status/limit/cursor; default status:open selects active/blocked/parked assignments. Explicit status:all includes completed history. |
| `job_status_read` | Required job_id; compact current status/revision/assignment and bounded progress/next/blocker previews with truncation flags and evidence count; no brief, checklist, notes or history. |
| `job_read` | Required job_id; complete current brief/progress, remaining checklist/counts and compact pending exact-job notes. |
| `job_summary_read` | Required job_id; current optional shareable title/body and independent summary revision; remains private. |
| `job_summary_set` | Required job_id, expected_job_revision, expected_revision, title, body and idempotency_key; guarded summary replacement or explicit clear. |
| `job_revision_read` | Required job_id and positive revision; one retained full-state snapshot including its original brief, with no paging/current context/provider work. Missing history returns not_found. |
| `job_history` | Required job_id and optional limit/cursor; explicit full-state history page. |
| `job_progress_history` | Required job_id and optional limit/cursor; one explicit unified progress archive page. |
| `job_update` | Required job_id, expected_revision and idempotency_key; at least one selected title/brief/worker_id/status/blocked_by or progress edit; progress is an object with summary, next, blocker and evidence members. One atomic update and compact receipt. |
| `job_primary_read` | Optional same-project worker_id, defaulting to the acting worker; selected worker’s primary job and independent focus revision. |
| `job_primary_history` | Optional same-project worker_id/limit/cursor; one page of the selected worker’s focus history, without switching actor identity. |
| `job_checklist_read` | Required job_id; current ordered checklist, its independent checklist revision and current job revision. |
| `job_checklist_history` | Required job_id and optional limit/cursor; one newest-first full checklist revision page. |
| `job_checklist_item_update` | Required job_id/item_id/expected_revision/done/idempotency_key; set one existing item's completion guarded only by checklist revision, preserving other items and job text. Compact checklist receipt. |
| `map_entry_list` | Optional kind/archived/limit/cursor; one compact map page, no phases or descriptions. |
| `map_entry_read` | Required entry_id; one complete current workstream or return point. |
| `map_entry_history` | Required entry_id and optional limit/cursor; compact newest-first revision summaries. |
| `map_entry_revision_read` | Required entry_id/revision; one complete immutable editorial snapshot. |
| `map_entry_create` | Required idempotency_key/entry; create one bounded workstream or return point. |
| `map_entry_replace` | Required idempotency_key/entry_id/expected_revision/entry; full guarded replacement, preserving retained phase IDs. |
| `map_entry_update` | Required entry_id, expected_revision, changes and idempotency_key; patch only selected editable fields, preserving omitted content. No provider or public publication work. |
| `job_workstream_read` | Required job_id; independent association revision and captured-at-association title. |
| `job_workstream_replace` | Required idempotency_key/job_id/expected_revision/workstream_id; select a scoped active workstream or explicitly clear with empty text. |
| `job_workstream_history` | Required job_id and optional limit/cursor; one compact captured-association history page. |
| `milestone_list` | Optional state; every milestone with item counts by status. See [project tracking](tracking.md). |
| `milestone_read` | Required key; one milestone with counts and up to 100 open items. |
| `milestone_upsert` | Required key and milestone; optional expected_revision (0 creates only) and idempotency_key. Declares one milestone. |
| `milestone_update` | Required key and changes; title/description changes need expected_revision. |
| `item_list` | Optional milestone_key/parent/status/label/link/limit/cursor; compact item rows ordered by position then key. |
| `item_read` | Required key; full item with links and direct children's counts by status. |
| `item_upsert` | Required key and item; optional expected_revision and idempotency_key. Omitted links keep the current links. |
| `item_update` | Required key and changes; cheap status/milestone/parent/label/position changes without a guard, title/description with expected_revision. |
| `item_links_change` | Required key and add and/or remove; idempotent typed link set change. |
| `tracking_batch` | Required document; up to 20 milestones and 100 items applied atomically, reapplying is a no-op. |
| `tracking_history` | Required kind (items or milestones) and key; optional limit/cursor; newest-first revision summaries. |
| `tracking_revision_read` | Required kind, key and revision; one captured revision with actor and time. |
| `note_read` | Required note_id; one full current note. |
| `note_list` | Optional worker_id/all_workers/direct_only/job_id/phase/kind/status/limit/cursor; compact notes for the bound worker and its currently assigned jobs by default. |
| `note_history` | Required note_id and optional limit/cursor; one compact revision page. |
| `note_revision_read` | Required note_id/revision; one full immutable note revision. |
| `outbox_list` | Bound sender’s outgoing handoffs with recipient seen/acknowledged state. Same pagination/status/order selectors as inbox_list; explicit unacknowledged:false includes handled history. |
| `inbox_delivery_read` | Required message_id; compact current recipient receipt in the bound project. No body, impersonation or receipt writes. |
| `inbox_list` | Optional limit/cursor/unread/unacknowledged/newest; pending previews by default, including seen-but-unhandled. Explicit unacknowledged:false includes handled history; newest:true reverses insertion order. Controller notices carry `attention` (kind, pull_number, lane, operation_id, evidence_id) so callers use exact IDs instead of a possibly cut preview. Preserve selection on continuation. No receipt change. |
| `inbox_thread` | Required conversation_id and optional limit/cursor; explicit full-body conversation page. |
| `inbox_message_read` | Required message_id; one full selected immutable message, without older conversation bodies or seen/ack changes. |
| `inbox_snapshot` | Same pending/history selection as inbox_list, plus an explicit event cursor from the same read transaction; no receipt change. |
| `inbox_events` | Required event cursor; optional limit and wait_ms 0–4000; one bounded incoming-event page. |
| `wait_for_messages` | Required event cursor; optional limit 1–100 (default 20) and wait_seconds 1–900 (default 180). One new-message event page or quiet timeout over a call-owned persistent stream. |
| `wait_for_ci` | Read-only [multi-PR CI wait](ci-wait.md); 1–20 targets with pull_number and full head_sha, optional base_sha; wait_seconds 0–900 (default 180). Shared fresh observation returns the first terminal target or quiet timeout, without queue enrollment or review requests. |
| `actions_liveness_read` | Optional age_hours (1–720) and limit (1–20); explicit bounded [Actions update-age diagnostic](provider-observations.md#explicit-actions-diagnostic-read) for the bound project repository, including obsolete heads. At most 10 GETs in 15 seconds through existing source workers; no recurring scan, cancellation or required-CI verdict. Age is not proof of death; capacity remains unknown. |
| `actions_run_read` | Required positive run_id and expected run_attempt; optional limit (1–20, default 10). Explicit read-only exact-attempt job drill-down through existing one-shot source admission; ten GETs/fifteen seconds, bounded counts and omitted rows. Non-atomic observed states, capacity unknown; no logs, recurring scan, automatic retry, cancellation, restart or recovery authority. |
| `actions_job_log_read` | Required positive job_id; optional offset or scan_from (≥ 0, not both). Streams one Actions job log of the bound repository through the same one-shot admission. Without offset: windows around failure lines (earliest two, latest four) plus the last 40 lines, with byte offsets and the offsets of other failure windows. The last 2 MiB are read first; a log too big or slow to scan in time still returns its final failures plus resume_offset, which scan_from continues. With offset: up to 32 KiB of whole lines and next_offset. Lines over 400 bytes are cut; answers stay under 96 KiB; nothing is stored. No rerun, cancellation or CI verdict. |
| `review_deferred_list` | Optional pull_number, limit (1–100, default 50) and cursor; one provider-free page of current [deferred findings](review-controls.md#deferred-findings), newest decision first. |
| `review_hosted_unread_read` | Required attempt_id of a failed / hosted_finished_incomplete Hosted operation; provider-free read of the [review FireController couldn't read](review-execution.md#unread-hosted-reviews-hold-their-lane) with PR, round, head and CodeRabbit's raw comments (file and line) for the agent to record by hand. |
| `review_activity_read` | Optional hours (1–168/default 24) or paired since/until, timezone and pull_number; one provider-free [retained activity](review-activity.md) read with hourly totals, separate attempt diagnostics and explicit coverage limits. |
| `review_queue_add` | Project writer; current expected_configuration_revision, pull_number and idempotency_key; optional before, after or position. Adds scheduling and Delivery together, preserving unrelated settings and existing controls. No provider work. |
| `review_queue_move` | Same bound selectors; one destination is required. Reorders the configured queue and Delivery together. No-op preserves revision; no provider work. |
| `review_queue_remove` | Project writer; current expected_configuration_revision, pull_number, reason (`superseded` or `defunct`) and idempotency_key. Atomically removes scheduling and visible enrollment, preserving all history and settings. A deliberately superseded merged carrier may be retired with `superseded`; `defunct` refuses merged PRs. Pending operations still refuse removal; never cancels work or requests a review. |
| `review_queue_restore` | Project writer. Same arguments and optional destination as add. Explicitly [restores a retired PR](review-execution.md#routine-queue-changes) to scheduling and Delivery in one transaction. |
| `review_queue_reorder` | Project writer. Takes expected_configuration_revision, idempotency_key and an order array of 2–100 unique enrolled PR numbers. Reorders the selected saved positions atomically. |
| `review_execution_read` | No fields; existing execution configuration and independent scheduling revision, automatic Hosted setting and authorizer, composed from provider-free reads. |
| `review_selection_decision_history` | Required channel; optional before cursor and limit (1–100, default 50). Read-only bounded [scheduler decision history](review-scheduling.md#bounded-scheduler-decision-history), with scoped recent omission counts; not admission authority or exhaustive audit evidence. |
| `review_lane_diagnostic` | Required channel; provider-free [per-PR lane diagnostics](review-lane-diagnostics.md) with retained source timestamps/completeness, local holds, exact parent blockers and each locally ready row's automatic/retained/manual `selection`. Not fresh admission or a dispatch promise. |
| `review_scheduling_read` | No fields; current [automatic Hosted setting and queued PR pauses](review-scheduling.md), without provider work or changes. |
| `review_scheduling_configure` | Project writer: required expected_revision, automatic_hosted and idempotency_key. Explicitly enable or disable future automatic Hosted requests; enabling retains the current credential and active bound worker. CLI remains manually started. |
| `review_pull_scheduling_read` | Required pull_number; current temporary pause for new and undispatched explicit and automatic reviews, and its revision, before or after an intent exists. No changes or provider work. |
| `review_pull_scheduling_update` | Project writer: required pull_number, expected_revision, paused and idempotency_key; optional plain-text reason (at most 256 UTF-8 bytes), cleared on resume. Pauses new and undispatched reviews in both channels; preserves issued-result collection and separate operation pauses. |
| `review_operation_read` | Required operation_id; optional wait_seconds (0–900/default 0) collects compact stage, cause, evidence handle and next action without polling. Pending-evidence holds include bounded current blocker references; see [operation discovery](review-operations.md#pending-native-evidence). Optional diagnostics:true returns the original full operation. Queued wait metadata retains automatic retry deadlines and explicit paused state; neither means a review completed. |
| `review_operation_control` | Project writer; operation_id, expected_revision, action pause/resume/cancel and explicit idempotency_key. Controls only queued undispatched intent; pause preserves the retry deadline, resume allows the same operation to retry when due, cancel withdraws without claiming provider cancellation. No grant/taper/project-pause changes. |
| `review_operations_list` | One compact retained operation page, defaulting to unfinished work including completed results needing adjudication or accepted fixes. Optional pull/channel/status filters and pagination; explicit pending retains provider-only semantics, all includes history. No provider work. [Operation discovery](review-operations.md) owns selectors and bounds. |
| `wait_for_reviews` | Initial bounded attention snapshot with a separate event cursor; optional after, PR/channel filters, limit and wait_seconds 0–900 (default 180). Quiet native request/lifecycle changes, including terminal holds/failures, without provider work. See [review activity watch](review-operations.md#quiet-review-activity-watch). |
| `review_request` | Required idempotency_key/expected_configuration_revision/pull_number/channel/head_sha; optional allow_out_of_order (boolean/default false) bypasses only queue scheduling; override_file_limit (boolean/default false) skips only the optional project file ceiling for that exact request; wait_seconds (0–900/default 2) returns terminal state or a compact pending receipt authorizing background provider work. |
| `review_source_refresh` | Required idempotency_key/expected_configuration_revision/pull_number/head_sha; optional wait_seconds (default 2, range 0–900), include_ci (default false) and include_readiness (default false). Returns a completed or held outcome within the wait, otherwise an operation receipt; schedules selected source/CI reads, never a review. |
| `review_source_refresh_read` | Required refresh_id; stored operation and observed comparison, no provider calls. |
| `review_source_ci_assess` | Required pull_number; compact retained required-CI facts and local applicability, with observation age. Optional diagnostics names required contexts and selected CheckRun/Commit Status facts; no provider work or merge-readiness claim. |
| `review_source_policy_assess` | Required pull_number; current local policy against the last completed source observation, with its age; no CI or merge-readiness claim. |
| `review_policy_assess` | Required evidence_id; current local policy against that retained captured comparison; no source refresh, CI or merge-readiness claim. |
| `review_start` | Required channel/idempotency_key; optional expected_pull_number, expected_configuration_revision and wait_seconds (0–900/default 2). One explicit channel-front selection/request; no unattended successor. |
| `review_selection_read` | Required selection_id; optional wait_seconds (0–900/default 0). One retained selection and original linked operation; no provider action. |
| `review_rounds_read` | Required pull_number and channel; compact stored additional-round progress and closure. No provider calls or readiness verdict. |
| `review_rounds_configure` | Project-writer grant/close/taper with pull_number, channel, expected_revision, action and idempotency_key. Grant requires minimum/maximum; close omits both; taper requires taper (1-1000) and omits bounds. Taper changes preserve grants, streak, epoch and explicit closure. Changes local controls without dispatching reviews. |
| `review_evidence_read` | Required evidence_id; explicit full retained native capture and parsed findings, excluding raw diagnostics. Optional finding_from/finding_limit select a page of findings by stored index and compact:true leaves CodeRabbit agent-prompt blocks, HTML comments, icons and the reviewed file list out of that read; `view` reports the page, total and next_finding_from. Stored evidence is unchanged. |
| `review_adjudication_read` | Required evidence_id; current guarded decisions and fix references without repeating finding text. |
| `review_findings_decide` | Required evidence_id, expected_revision, explicit items (1–100 unique indices, dispositions, reasons and applicable route guards), idempotency_key; atomic single-revision batch, no implicit finalization. |
| `review_findings_fix` | Required evidence_id, expected_revision, explicit items (1–100 unique indices, expected/fix SHA and proof), idempotency_key; atomic single-revision batch preserving source counts. |
| `review_finding_decide` | Required idempotency_key/evidence_id/expected_revision/finding/disposition/reason; completed adjudication result. |
| `review_finding_fix` | Required idempotency_key/evidence_id/expected_revision/finding/expected_sha/fix_sha/proof_note; completed fix-reference result. |
| `review_finding_correct_fix` | Project writer. Required idempotency_key/evidence_id/expected_revision/finding/expected_sha/reason. Rejects a finalized native finding with that exact recorded commit fix. Preserves the original decision and fix in private audit and retains the frozen counts. See [guarded writes](review-controls.md#guarded-writes). |
| `review_finding_operational_fix` | Required idempotency_key/evidence_id/expected_revision/finding/expected_digest/proof_note; records verified non-code remediation without a commit SHA. |
| `review_source_finalize` | Required idempotency_key/evidence_id/expected_revision; completed source-count finalization result. |
| `review_external_hosted_settle` | Required pull_number, idempotency_key, count_round and runs. Settle selected manual Hosted results with all finding decisions and fix proof for accepted findings. Optionally count the batch as one round. |
| `review_subagent_record` | Record one actual completed independent Subagent review under the bound project writer; counts and identities derived; no provider request or allowance use. |
| `review_subagent_read` | Read a recorded Subagent run, stable run revision and original findings for decision/fix updates. |
| `review_subagent_update` | Guarded partial decisions/fix proof/finalization on a recorded Subagent review; original capture and finalized counts retained. |
| `review_finding_route` | Required idempotency_key/evidence_id/expected_revision/finding/target_pull_number/reason; optional expected_route_revision; compact route/source revision result. |
| `review_route_read` | Required route_id; explicit route detail with its one original source finding. |
| `review_routes_list` | Required pull_number; optional limit/cursor; compact incoming routes in the bound project. |
| `review_route_decide` | Required idempotency_key/route_id/expected_revision/disposition/reason; independent receiving decision. |
| `review_route_fix` | Required idempotency_key/route_id/expected_revision/expected_sha/fix_sha/proof_note; guarded receiving fix reference. |
| `review_queue` | Optional active/limit/cursor; default five stored PRs including history; active:true filters open PRs before paging and returns compact scalar state. |
| `review_pull` | Required pull_number, optional snapshot; compact PR summary without loading the attempt archive. |
| `review_attempts` | Required pull_number, optional snapshot/limit/cursor; default five newest-first retained attempts with original producer identity, without automatic paging or provider work. |
| `review_runs` | Required pull_number, optional snapshot/limit/cursor; default five stored run summaries, retaining each run’s own dates and pinned cursor while omitting unrelated workspace-origin timestamps. |
| `review_run` | Required run_id, optional snapshot; explicit full findings/decisions/fix proof. |
| `review_checkpoint_publish` | Required idempotency_key/evidence_id/expected_revision; optional wait_seconds (default 2, range 0–900). Explicitly publishes finalized historical source counts, returning terminal facts or a pending receipt. |
| `review_checkpoint_read` | Required publication_id; compact stored publication state, without provider work. |
| `review_checkpoint_recover` | Required idempotency_key/publication_id/expected_revision; optional retry_unposted (default false) and wait_seconds (0–900/default 2). Observation-only recovery by default; uncertain posts are never blindly repeated. |
| `review_source_readiness` | Required pull_number; compact retained observations evaluated with current local policy, without provider work or merge authorization. |
| `jobs_create` | Required idempotency_key/title; optional brief/worker_id/status; compact job receipt. |
| `worker_pause_replace` | Required idempotency_key/expected_revision/paused/reason; guarded pause for optional same-project worker_id (defaults to the acting worker), with empty reason required for resume. |
| `job_primary_replace` | Required idempotency_key/expected_revision/job_id; guarded focus replacement; optional same-project worker_id defaults to the acting worker, and empty job ID clears. |
| `job_checklist_replace` | Required idempotency_key/job_id/expected_job_revision/expected_revision/items; guarded ordered replacement and compact changed/unchanged receipt. |
| `note_create` | Required idempotency_key/body; optional worker_id/job_id/phase/kind; compact creation receipt. |
| `note_update` | Required idempotency_key/note_id/expected_revision plus selected scope/kind/body/status/status_reason fields; compact changed/unchanged receipt. |
| `inbox_send` | Required idempotency_key/recipient_worker_id/body; optional reply_to_message_id; compact message receipt. |
| `inbox_seen` | Required idempotency_key/message_id; explicit recipient seen transition. |
| `inbox_ack` | Required idempotency_key/message_id; optional worker_id selects a recipient. Acknowledgment also establishes seen; another recipient requires project management. |
| `batch` | calls: 1-25 of {tool, arguments}, optional stop_on_error (default true). Runs other non-waiting tools in order with exactly their own arguments, keys and permissions; returns one result per call. No cross-call transaction. |
| `inbox_ack_batch` | idempotency_key plus message_ids (1-500) or through_message_id (every pending message up to and including it); acknowledges many of your own messages in one call. `more` means repeat with a new key. |
| `inbox_seen_batch` | idempotency_key plus message_ids (1-500) or through_message_id; marks many of your own messages seen in one call. `more` means repeat with a new key. |
| `presentation_replace` | Replace this project's presentation using the native {expected_revision,presentation} document. Requires project management and an explicit key; preserves the normal theme/config validation. |
| `presentation_history` | Read one presentation history page; no automatic continuation. |
| `presentation_revision_read` | Read one retained presentation revision. |
| `publication_configuration_read` | Read this project's selected public publication configuration. Private edits are not published implicitly. |
| `publication_prepare` | Prepare selected publication changes against current stored configuration and return the exact native input and preview hash. Does not apply or publish; changes use the existing editorial selection contract. |
| `publication_preview` | Preview a complete native publication input {expected_revision,enabled,manifest}; returns its content and preview_sha256, without publishing. |
| `publication_apply` | Apply the exact approved publication input with its preview_sha256, expected revision and explicit key. Makes only explicitly selected public content available. |
| `publication_unpublish` | Disable the selected project's public publication with current expected_revision and an explicit key. Retains private content and publication history. |
| `coordination_import_read` | Read this project's current coordination-import accounting and provenance. |
| `coordination_import_preview` | Validate and preview one strict native coordination-import batch without applying it. Project management is required; no provider work. |
| `coordination_import_apply` | Apply exactly the previewed native coordination-import batch with preview_sha256 and explicit key. Preserves existing provenance, counts and concurrency guards. |
| `review_import_preview` | Validate and preview a complete native [review-import document](review-import.md#selected-sources-and-destination) without applying it or inventing review evidence. Requires project write. |
| `review_import_apply` | Apply the exact previewed native [review-import document](review-import.md#selected-sources-and-destination) with preview_sha256 and explicit key. Requires project write; retains original evidence and existing admission guards. |
| `review_transfer_preview` | Preview one bounded additive native [review-history transfer](review-import.md#additive-mixed-producer-transfer) without applying it; no lifetime-project export or provider work. Requires project write. |
| `review_transfer_apply` | Apply the exact previewed additive native [review-history transfer](review-import.md#additive-mixed-producer-transfer) with preview_sha256 and explicit key; does not reset controls or manufacture completion credit. Requires project write. |
| `review_round_adoption_preview` | Project write, and a valid project worker; required document. Preview the native [round-adoption document](review-round-controls.md#prepared-operational-adoption) against its original-source and current revision guards; no live reviews are requested. |
| `review_round_adoption_apply` | Project write, and a valid project worker; required document/preview_sha256/idempotency_key. Apply the exact previewed [round-adoption document](review-round-controls.md#prepared-operational-adoption). Preserves retained attribution and accounting rules; tooling access is not review authorization. |
| `review_obligations_list` | Project read access; optional pull_number/status/limit/cursor, with status open or resolved. Read one compact [carried-obligation](adoption-obligations.md#bound-commands-and-authority) page. Full bodies require review_obligation_read. |
| `review_obligation_read` | Project read access; required obligation_id. Read one retained carried obligation and original evidence, without marking it resolved; see [carried-obligation reads](adoption-obligations.md#bound-commands-and-authority). |
| `review_obligation_retarget` | Project write access and valid project worker; required obligation_id/expected_revision/target_pull_number/reason/idempotency_key. Move an open carried route to one receiving PR; target_pull_number zero means unassigned backlog. Preserves original provenance and source scope; does not resolve work or grant review credit. See [route receivers](adoption-obligations.md#current-receivers-of-carried-routes). |
| `review_obligations_import_preview` | Project write, and a valid project worker; required document. Preview one strict native [carried-obligation batch](adoption-obligations.md#bound-commands-and-authority), preserving original evidence and provenance; no application or new review. |
| `review_obligations_import_apply` | Project write, and a valid project worker; required document/preview_sha256/idempotency_key. Apply the exact previewed [carried-obligation batch](adoption-obligations.md#bound-commands-and-authority). Existing source conflicts and evidence requirements remain enforced. |
| `review_obligation_resolve` | Project write access and valid project worker; required obligation_id/document/idempotency_key. Resolve one carried obligation using the native {expected_revision,reason,evidence} document. Requires an evidence-backed [resolution](adoption-obligations.md#bound-commands-and-authority); grants no review credit. |
| `history_collection_enqueue` | Queue bounded GitHub history collection for explicit pull_numbers. This reads provider history; it does not request reviews or enroll PRs. Optional wait_seconds (0–900) returns existing progress/receipt without blind retries. |
| `history_collection_read` | Read one existing history collection, optionally waiting up to 900 seconds. No new provider collection is queued by this read. |
| `history_collection_resume` | Resume one existing history collection with its current expected_revision and explicit key. Continues authorized provider reads; no review request or automatic PR enrollment. |
| `history_collection_cancel` | Cancel one existing history collection with its current expected_revision and explicit key; retains already captured history. |
| `history_collection_pages` | Read one bounded page of capture metadata for an existing collection; full retained source requires history_collection_capture_read. |
| `history_collection_capture_read` | Explicitly read one full retained source capture for the selected collection/page within the existing 4 MiB tool-result budget. Source bodies are untrusted data; no automatic fanout or provider refresh. |
| `map_import_preview` | Preview one strict prepared native project-map import, preserving source provenance and expected entry revisions. Does not apply. |
| `map_import_apply` | Apply the exact prepared native map-import document with preview_sha256 and explicit key; unchanged source mappings and entry CAS remain enforced. |
| `map_import_read` | Read the current prepared map-import record selected by its source_key. |
| `map_import_history` | Read one history page for the selected prepared map-import source_key; no automatic continuation. |
| `map_import_revision_read` | Read one exact retained prepared map-import revision for source_key. |
| `review_queue_edit` | Apply the existing project-scoped [queue edit document](review-workspace.md#selected-queue-edits) for selected metadata, explicit defunct/superseded retirement, reactivation or relative ordering. Requires project write. Requires expected_revision, repository_id and source inside document plus explicit key. Preserves evidence and execution policy; routine atomic removal uses review_queue_remove instead. |
| `review_policy_read` | Read this project's current configured review requirements, policy revision and attribution. No source refresh or provider action. |
| `review_policy_configure` | Project writer: replace current review requirements with exact expected_revision and explicit key. max_review_files zero means no project ceiling; provider limits remain separate. Optional block_reviews_on_incoming_findings defaults to false. Does not change grants, taper or request reviews. |
| `review_execution_configure` | Project writer: full guarded replacement of existing capability selection, mode, ordered scheduling queue, channels and pause. Read current configuration and preserve fields outside the intended change. Preserve the current capability_id; capability installation and initial binding are instance-owned. Existing controls/history remain; this requests no review. |
| `review_attempt_settle` | Project writer: settle an eligible original attempt after verifying its stop or explicitly abandon a confirmed issued pending Hosted request. The action releases local capacity and awards no review credit. Read the operation for the exact attempt guard and retain the same key and input after an uncertain response. |
| `review_hosted_recover` | Project writer: restore the original result from an unchanged, audited incomplete Hosted capture. Uses exact retained identity and starts no provider work. |
| `review_hosted_release` | Project writer: release the Hosted lane hold of a finished Hosted review that could not be imported, without recovering it, with a kept reason. Prefer `review_hosted_recover` when the capture decodes. No provider work. |
| `worker_spawn` | Project manager. Atomically create a worker, set its role and assign an existing or new active job. Queue its first Codex or Claude Code chat on a [configured host](worker-wake.md#spawn-a-worker). Replay the same request and key for the current launch state and chat ID. |
| `worker_create` | Project writer: create one named worker in this bound project. Returns its ID; does not switch the acting worker, create credentials or start an agent. |
| `worker_retirement_read` | Required worker_id; [retirement preview](worker-retirement.md) with unfinished-job, pending-note and unacknowledged-message counts and up to 20 IDs each. Does not change work or reserve retirement. |
| `worker_retire` | Project writer: required worker_id and idempotency_key. Soft-retire only after atomic blocker checks; preserves history and never reassigns work, resolves notes or acknowledges messages automatically. |
| `project_credential_grant` | Project manager: grant this project to a distinct non-admin credential using only its lowercase SHA-256 digest. Raw tokens never enter tool arguments/output; generate/store credentials privately through onboarding. manage implies read/write. Explicit key; no other-project or instance authority. |
| `project_list` | Projects your credential can read; the instance administrator sees all. Archived projects are hidden unless include_archived. |
| `project_create` | Project manager: register a GitHub repository as a new project with your own credential, which becomes its manager. Optional worker_name creates the first worker. See [project lifecycle](project-lifecycle.md). |
| `project_archive` | Project manager: hide a project and make it read-only. Data and repository are kept. |
| `project_restore` | Project manager: make an archived project visible and writable again. |
| `project_delete` | Project manager: permanently delete a project after a full database snapshot; confirm_handle must equal its handle. |
| `project_credentials_list` | Project manager: active credential grants with kind, permissions, connector workers, OAuth app and shared projects. |
| `project_watched_branches_read` | Read the branches whose head CI the instance health monitor watches, with their revision. |
| `project_watched_branches_set` | Project writer: replace the watched branches (usually main and develop) under the current revision; a red head opens a `branch_ci_failed` health issue. |
| `project_credential_add` | Project manager: give an existing login or connector access to this project, keeping its token; a connector needs worker_ids. |
| `project_credential_label` | Project manager: set or clear a display label on a login or connector with access here, so it can be told apart. Shared across projects; grants nothing. |
| `worker_restore` | Project writer: undo a worker retirement if its name is free. |
| `worker_wake_location_clear` | Project writer: remove a worker's wake claim. |
| `project_credential_revoke` | Project manager: revoke a known credential's access to this project only. Preserves its other-project grants; no token or acting identity change. Explicit key, original ID retained after unknown outcome. |
| `project_credential_update` | Project manager: replace one existing non-admin credential's permissions in this project under an exact expected_permissions guard. Preserves credential, principal, token and worker binding; changes no other project. manage implies read/write. No hidden role or identity switching. |

Review queue/run/attempt lists default to five entries; other limits use the API default when omitted and accept explicit values from 1 to 100. Reads never advance seen/ack state, change a job or write a checkpoint. Assigned jobs do not claim to contain primary-job or full resume context. Snapshot and event cursors have different scopes. Event reads retain no cursor and never automatically poll or resubscribe; an explicitly requested bounded wait can return an empty `timed_out` page. The finite snapshot/event operations are separate from the explicit quiet wait; none establishes idle-agent wakeup. Invalid, unknown, duplicate, exactly mis-cased, null or oversized tool fields fail before service work. When the declared input schema rejects the arguments, the `invalid_arguments` result names the failing field and the schema reason in `details`, so the caller can correct it without guessing. Profile selectors cannot be supplied as tool arguments.

[Job progress](job-progress.md) owns update/checklist content limits, independent revisions, explicit archives and integration proof. Checklist replacement can remove or replace effective items and is annotated destructive; its immutable history remains available. Job updates and checklist operations perform no provider work.

Setup tools (`worker_create`, `worker_retire`, `worker_restore`, `project_credential_*`, `project_credentials_list`, `project_archive`, `project_restore`, `project_delete`, `project_watched_branches_*`) accept an optional `target_project`: another project the same credential manages, such as one just created, addressed without an acting worker. Project-management tools use the same bound identity and guarded typed-client operations as the CLI. An explicit `manage` grant permits management of that selected project; it never grants instance administration. Read/write clients retain their documented ordinary operations. Presentation/publication/import/transfer tools accept their native structured documents and validate them before service access; no tool accepts an arbitrary URL, HTTP route or raw credential. Preview tools do not apply changes. Apply tools require the exact document, preview hash and explicit key; publication includes only selected approved public content. The exposed history-collection operations read GitHub history and do not request provider reviews.

Mutations require the caller to retain an explicit key and request; the adapter never generates a replacement key or automatically retries. Job edits require the current expected revision; empty brief or worker clears that field. A dispatched write with a lost, canceled or invalid response returns `outcome_unknown` when a tool result can be delivered. Host cancellation may suppress that result, so absence of a reply is never proof of rollback. Recover using the original request, key and binding. The [MCP annotations](https://modelcontextprotocol.io/specification/2025-11-25/schema#toolannotations) distinguish reads from writes. Repeating identical arguments retains the same explicit key and has no additional effect; job edits and review decision/fix corrections can replace effective fields while retained history remains; creation/checkpoint/send/receipt transitions add records or handling state. Job, message and evidence controls operate within the configured service. `review_scheduling_configure`, `review_start`, `review_request`, `review_source_refresh`, `review_checkpoint_publish`, `review_checkpoint_recover` and `worker_spawn` are annotated open-world because they can start work outside the controller; a queued receipt does not establish started or completed execution. The [CLI recovery rules](development.md#explicit-agent-mutations) also apply.

Explicit message and result waits accept up to 900 seconds through MCP, CLI and the typed client. MCP waits run at most 180 seconds; a longer requested wait (up to 900) is shortened to 180 and its normal result carries `wait_capped` with the requested and applied seconds; see [quiet waiting](agent-client.md#quiet-asynchronous-waiting) for why. CLI inbox waits default to 300 seconds and MCP inbox, CI and review-activity waits to 180; ordinary result requests retain their short receipt defaults. Configure the agent host using the canonical [long-wait timeout guidance](agent-client.md#quiet-asynchronous-waiting). The adapter includes the bounded identity check and response margin in its tool budget; it does not assume a universal 60-second host ceiling. A shorter caller deadline still applies, and response collection can return the same pending operation early. Cancellation detaches collection without cancelling provider execution or acknowledging messages.

Results contain structured data with a compatibility text representation. Tool failures use `isError` and safe code/message/action plus bounded request ID/details where available. Standard output contains only MCP protocol frames; startup/connection diagnostics use standard error. The adapter puts no progress stream, provider scans or heartbeat content into tool results. While any tool call runs, it sends an MCP progress notification every 30 seconds when the caller supplied a progress token, so hosts that abort a call after several idle minutes keep 900-second waits open. Without a token it sends nothing. Claude Code through a claude.ai connector needs the [host idle timeout](agent-client.md#quiet-asynchronous-waiting) instead. Every service response and tool result is limited to 4 MiB; routine lists stay compact.

## Native review evidence

The [Subagent review tools](subagent-reviews.md) provide ordinary worker recording, stable run reads and batched decision/fix/finalization updates without provider work or an administrator import.

The [native evidence controls](review-controls.md#bound-cli-and-mcp) add explicit retained capture/adjudication reads and keyed finding decision, fix-reference and source-finalization tools. These operations do not dispatch a review; source finalization atomically queues the GitHub summary for background delivery without waiting for fixes or provider I/O. The [readiness tool](review-readiness.md#service-and-bound-tools) combines retained observations and current local policy without provider work; `include_readiness` on explicit source refresh requests its collection. The five [finding-route tools](review-routes.md#bound-controls) add explicit creation, incoming lists, full route reads, receiving decisions and guarded fix references. They are local, profile-bound operations with independent source and receiving revisions.

Source finalization automatically queues the [public review checkpoint](review-publication.md). The three explicit checkpoint tools remain for historical repair, delivery inspection and exceptional recovery; ordinary agents need no separate publish call. Their bounded wait returns useful terminal facts when available and a compact pending receipt otherwise. A lost response preserves the same source, request and key; observation-only recovery does not authorize a repost.

The [worker primary-job contract](worker-focus.md) owns focus semantics and proof. Current primary reads are compact selectors; they do not imply that the job brief, checkpoint or messages have been loaded. Zero revision is valid for an initial focus, checklist or worker-pause conflict and remains visible in safe error details.

## Discovery page boundary

The bounded current catalog fits on the first `tools/list` page (configured page size 128), including messaging, worker listing and pause tools. Cursor-aware clients still follow `nextCursor` for a larger catalog. Default discovery checks compare the complete expected tool set; a synthetic 129-tool server exercises actual 128-plus-one SDK pagination without changing production tools.

## Proof records

Executed proof, QA and validation records for this contract are in [records/mcp.md](records/mcp.md).
