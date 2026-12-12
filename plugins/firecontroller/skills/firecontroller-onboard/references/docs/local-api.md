# Local Coordination API

## Implemented boundary

`fcd` serves scoped projects, workers, access grants, basic jobs and durable messages. The CLI implements local `version`/`context` and the profile-bound [read commands](development.md#read-only-agent-commands). The [explicit-key CLI mutations](development.md#explicit-agent-mutations) cover jobs and their current progress, checklists, focus, pause, notes and messages. The [stdio MCP adapter](mcp.md) exposes read and explicit-key mutation tools against these same endpoints. The [incoming-message event API](message-events.md) supplies scoped snapshot/replay, bounded waits and a persistent SSE transport. The [embedded browser](browser-guide.md) displays projects, jobs/checkpoint details, read-only checklists and narrative updates, workers, live incoming conversations and stored review queue, PR and run views. [Job checkpoints](job-checkpoints.md) provide immutable progress records through the same API and agent clients. The [review workspace](review-workspace.md) implements project-management observation and scoped read routes. Optional [native review execution](review-execution.md) and explicit [source refresh and observed policy](review-source.md) use separate project-scoped routes and owned background workers. [Deferred notes](notes.md) add explicit scoped reminder/source reads and guarded mutations. The scoped project feed updates current stored views; browser messaging and administrator appearance controls use credential-derived attenuated session authority; a backup API remains a separate boundary. The [public project website](public-site.md) uses administrator publication routes and independent anonymous reads/events.

The [architecture](architecture.md) owns target behavior. This page describes the current implementation and its limits.

[PR inbox notifications](review-notifications.md) own durable Controller merged/closed messages and the bound-worker `GET`/`PUT /reviews/pulls/{pull_number}/following` preference route. Ordinary explicit PR work follows automatically; explicit unfollow persists without changing queue enrollment or review authority.

## Start and connect

Build with `make build`, then run:

```sh
./bin/fcd --data-dir /private/firecontroller --listen 127.0.0.1:8080
```

The service creates an owner-only data directory when absent and stores its database and `bootstrap-admin.token` there. Existing Unix directories and credential files must have owner-only permissions. Startup prints one compact listening record with the address and instance ID; it never prints the credential. Ordinary restart preserves instance identity and retained state. Unknown newer database versions are refused before schema changes.

The daemon supports only loopback listeners. Remote HTTPS access through deployment-owned reverse proxies has [hosted proof](records/hosting.md#executed-deployment-proof); the daemon does not terminate TLS itself. SQLite must use local storage, with one active service process; network-mounted databases and multiple active replicas are unsupported.

Clients send `Authorization: Bearer <credential>` on API requests. Administrative project creation, project listing, and access management require the bootstrap administrator. Project clients receive explicit `read` and/or `write` grants. `X-FC-Worker` selects an existing worker in the request's project for attribution; it never grants permission. Sending messages and changing seen/ack state require that worker selection.

The authenticated `GET /api/v1/instance` returns the durable instance ID. Bound clients supply `X-FC-Instance` on every request; a mismatch returns `instance_mismatch` before domain reads, writes or provider work, including replacement after a client handshake. Missing headers remain supported for explicit administrative bootstrap. The local `fc context` command only reports configuration.

The global-administrator-only `/api/v1/operator/deployment-drain` supports GET status, POST `{}` to begin a process-local dispatch drain, and DELETE to abandon it. It is an operator deployment control, separate from project pauses and agent workflows; the [release guide](releases.md#bounded-kubernetes-rollout) owns its lifecycle and bounded rollout behavior.

### API discovery

`GET /api/v1` accepts the same bearer authentication as `/api/v1/instance`. It returns `routes`, a sorted list of explicit `method` and `path` templates for supported v1 client operations and public project reads. When a template uses `{project_id}`, clients can supply a project handle or ID. For example, `GET /api/v1/projects/firemud/jobs` is the job list for handle `firemud`.

The route index contains static capability metadata. Each operation continues to enforce its existing project scope and permissions. The index lists explicit methods, omits implicit `HEAD` behavior, and excludes administrative operations, internal browser-session endpoints, compatibility routes and provider hooks. Route registrations select discovery visibility when mounted.

### Browser sessions

The embedded browser derives an explicitly attenuated session after its bearer-authenticated instance/project handshake. Browser actions derive automatically from the credential and current grants. CLI and MCP clients retain their existing bearer transport. `POST /api/v1/projects/{project_id}/browser-session` requires one bearer credential, the matching `X-FC-Instance` header, no browser-session selector and a strict body with `session_id` (32 lowercase hexadecimal characters) and optional boolean `project_switching`. It returns `session_id`, `instance_id`, `project_id`, absolute RFC3339 UTC `expires_at`, `allow_writes` and `can_edit_presentation`, plus a renewable 24-hour encrypted and authenticated HttpOnly SameSite=Strict cookie. The cookie contains the originating credential hash. Session creation creates no domain receipt or event and calls no provider.

HTTPS deployments use a Secure, host-only `__Host-fc-browser-{session_id}` cookie at `/`. Only literal localhost or loopback HTTP origins use `fc-local-browser-{session_id}` without Secure. Forwarding headers never weaken cookie security. The deployment must preserve the public Host header; HTTPS termination belongs to [hosting infrastructure](hosting.md). Successful connection retains at most eight valid session cookies issued by this instance, within a 6 KiB cookie-header budget. The new connection is always kept; older retained sessions are expired as needed. Closing a tab without Disconnect therefore cannot grow this instance’s cookie header indefinitely. Other instances’ undecodable cookies and unrelated applications’ cookies are left alone. An evicted tab must connect again; ordinary reload preserves its retained session.

Session reads send exactly one `X-FC-Browser-Session` selector and its matching cookie, with the expected instance header and optional worker selector. Authorization plus a session selector is rejected. Cookies without the selector do not authenticate requests. GET/HEAD requests retain project-read attenuation, including the verified instance handshake. Effective write access permits message send/seen/ack, guarded worker retirement, review scheduling and per-PR pause settings, queue sorting and priority, per-PR Hosted/CLI round grants, closure and taper, and the explicitly supported project-management actions such as presentation replacement and worker renaming. Each mutation requires an exact same-origin Origin and the handler’s current project permission. The session grants no administrative listing, provider dispatch, publication, job or access changes. Encrypted initial write/management allowances intersect current grants. Later credential promotion does not broaden an existing session. `GET` on the browser-session endpoint requires the cookie plus selector and returns the current identity and capabilities for resume. Current credential revocation, grants, project binding and absolute expiry are enforced again during authorization, including active message streams. Durable instance signing material permits sessions to survive service restart.

When `project_switching` is true, the cookie also retains the initially granted project IDs and capability ceilings for up to eight projects, including the current workspace (even when that is the only one). The sign-in's project list is those saved grants, with their saved ceilings, followed by any project the credential came to read after signing in, at its current ceiling, up to eight in all; a project the credential no longer reads drops out. The response includes the currently authorized choices as `projects` entries with `id`, `handle` and `name`. `POST /browser-session/switch` under the current project prefix requires a current browser cookie and selector, exact instance and same-origin Origin, and `{project_id, session_id}` with one of the listed target IDs and a new session selector. It rechecks access and returns a new cookie scoped to that target, with that target's ceiling from the list and the source expiry. The source cookie remains usable until the client confirms the handoff. Each cookie still authorizes regular routes for its one project. The switch cannot use a connector token or carry an acting worker into the target.

`POST /browser-session/renew` under the same project prefix takes exactly `{}` and the existing selector/cookie/instance binding, with mandatory exact same-origin Origin and no bearer credential. It rechecks read access, keeps the selector and original encrypted permission ceilings, replaces only its cookie and returns the current identity and capabilities. It writes no domain state or receipt. The [renewal contract](browser-session-renewal.md) owns activity admission, informational expiry metadata and recovery.

A browser signs in once. `POST /api/v1/browser-session/adopt` or `POST /api/v1/projects/{project_id}/browser-session/adopt` gives a tab without its own selector a session from the browser-wide sign-in. It takes `{session_id}` with a new selector, an exact same-origin Origin, no bearer and no selector header. The service verifies the freshest session cookie of this instance that the request carries and issues a new tab cookie for the requested project, or the sign-in's own project without one. The project must be in that sign-in's project list, as for switching. Expiry is copied, never extended, and the response matches the switch response. Without a valid sign-in it returns 401; an ungranted or unknown project returns 403.

`DELETE` on the same endpoint takes the selector header and `{}` or `{"all_sessions":true}`, with no bearer header. `{}` expires only that selector's cookie, which a tab uses when it leaves a project. `{"all_sessions":true}` is the explicit Sign out: it also expires every other session cookie of this instance, so the whole browser is signed out. The response is `{"session_id":"<selected session>","logged_out":true}`. Clearing works for an expired or missing cookie and never revokes the original credential. POST and DELETE reject a supplied mismatched Origin or cross-site fetch metadata and do not enable cross-origin access. See [browser connection behavior](browser-guide.md#connect-and-navigate) for per-tab storage, reload and disconnect semantics.

### Mutation keys and retries

Every mutation requires one `Idempotency-Key` of at most 128 bytes. Retain the same key, normalized request and worker attribution when retrying an uncertain outcome. Exact replay returns the original receipt after checking current access; it does not report current resource state. Changed request or worker under that key conflicts. A new key creates a new mutation and enforces the current revision where required. Revoked credentials cannot replay old receipts.

Receipt keys include their originating instance. The default receipt retention is 30 days from creation (not the last replay). Once a retention pass removes a receipt, reusing its key is a new request, subject to current authorization and revision checks. Before retrying an uncertain request beyond the horizon, verify whether its effect already happened; do not assume the service will deduplicate it.

Startup upgrades older base schemas in one exclusive transaction, preserving receipt origins, fingerprints and response bytes. Version three timestamps existing receipts at migration, so they get the full horizon. Retained restore metadata identifies the predecessor for supported inactive copies. Reads and writes use the current instance's receipt namespace. This does not activate an inactive restore or permit an adapter to relabel an old retry after rebind; [restore](backups.md#inactive-restore) owns that boundary.

## Project and worker setup

| Endpoint | Request or result |
| --- | --- |
| `POST /api/v1/projects` | Administrator, or a personal credential that manages a project, sends `{name, repository, handle?, worker_name?}` using `owner/repository`; returns compact project receipt. A non-administrator creator becomes the new project's manager. See [project lifecycle](project-lifecycle.md). |
| `GET /api/v1/projects` | Bounded project page: all projects for the administrator, otherwise those the credential holds a grant in. Archived projects need `include_archived=true`. |
| `GET /api/v1/projects/{project_id}` | Scoped project detail. |
| `POST /api/v1/projects/{project_id}/workers` | Scoped write sends `{name}`; returns compact worker receipt. |
| `POST /api/v1/projects/{project_id}/workers/spawn` | A project writer creates a worker, sets its role, assigns one active job and queues a host launch. See [worker spawn](worker-wake.md#spawn-a-worker). |
| `GET /api/v1/projects/{project_id}/workers` | Scoped bounded worker page, configured pins first then alphabetical name/ID order; see [worker ordering](project-presentation.md#worker-ordering). |
| `GET /api/v1/projects/{project_id}/workers/{worker_id}` | Scoped worker detail. |
| `GET/PUT /api/v1/projects/{project_id}/vars...` | [Operator variables](operator-variables.md): effective list, one key, guarded or last-write-wins administrator writes and per-scope history. |
| `GET/PUT/PATCH/POST /api/v1/projects/{project_id}/tracking/...` | [Project tracking](tracking.md): milestones, items, typed links, batch declarations and per-record history, with an optional revision guard. |
| `POST /api/v1/projects/{project_id}/workers/{worker_id}/rename` | Project write permission, like worker creation. Send `{expected_name,name}` with an idempotency key. Worker creation and rename require a unique display name among active workers in the project. Returns `{id,name}`. A stale name, active duplicate or retired target returns a conflict. The worker ID and its references are preserved. |
| `GET /api/v1/projects/{project_id}/credentials` | Project manager lists active credential grants. See [project lifecycle](project-lifecycle.md#adding-an-existing-login-or-connector). |
| `POST /api/v1/projects/{project_id}/credentials/{credential_id}` | Project manager adds an existing credential with `{permissions, worker_ids?}`, keeping its token. See [project lifecycle](project-lifecycle.md#adding-an-existing-login-or-connector). |
| `PUT /api/v1/projects/{project_id}/credentials/{credential_id}/label` | Project manager sets `{label}` (1-80 characters, empty clears) on a credential with access here. See [project lifecycle](project-lifecycle.md#labels). |
| `POST /api/v1/projects/{project_id}/archive`, `/restore` | Project manager archives (hidden, read-only) or restores the project. See [project lifecycle](project-lifecycle.md#archive-and-restore). |
| `DELETE /api/v1/projects/{project_id}` | Project manager deletes the project after a snapshot, with `{confirm_handle}`. See [project lifecycle](project-lifecycle.md#delete). |
| `POST /api/v1/projects/{project_id}/workers/{worker_id}/restore` | Project writer undoes a worker retirement. |
| `POST /api/v1/projects/{project_id}/credentials` | Project manager or instance administrator sends `{token_sha256, permissions}` with optional `connector_worker_id`; returns credential/principal IDs and project ID, plus the worker binding for a connector. |
| `PUT /api/v1/projects/{project_id}/credentials/{credential_id}/workers` | Project manager or instance administrator replaces the workers an existing connector credential may act as in this project, for hand-made connector tokens that Connected apps does not list. Sends `{expected_worker_ids, worker_ids}`: one to sixteen distinct active workers, or `["*"]` for all workers including new ones. A stale `expected_worker_ids` returns `409 connector_workers_changed` with `current_worker_ids`. Token, principal and permissions are kept. Requires an idempotency key. |
| `POST /api/v1/operator/connector-credentials` | Instance administrator issues one non-admin Remote MCP credential with a bounded set of explicit [project and worker bindings](remote-mcp.md#operator-setup). Requires an idempotency key. |
| `POST /api/v1/operator/browser-credentials` | Instance administrator issues one ordinary personal credential from `{token_sha256, projects:[{project_id, permissions}]}` for two to sixteen explicit grants. Requires an idempotency key. Project permissions use the existing `read`, `write`, and `manage` roles. |
| `PUT /api/v1/projects/{project_id}/credentials/{credential_id}` | Project manager or instance administrator changes an existing active project grant with `{expected_permissions, permissions}` and an explicit idempotency key, preserving its credential and principal. |
| `DELETE /api/v1/projects/{project_id}/credentials/{credential_id}` | Project manager or instance administrator revokes only this project's access; requires an idempotency key. A credential with another active project grant remains usable there. |

For a project client, generate a high-entropy secret privately and register its lowercase SHA-256 hex digest, with permissions such as `["read", "write"]`. Keep the raw secret in the client's protected credential file. The service stores its hash; API receipts do not return the raw secret. Each registered credential currently establishes a separate principal. If supplied, `connector_worker_id` selects an active worker in the grant project in the same transaction. The resulting [connector credential](remote-mcp.md#worker-bound-credentials) requires the bound project and acting worker on native project requests and cannot create browser sessions.

Permission sets contain unique `read`, `write` and `manage` values. `manage` implies `read` and `write`; normalized sets use that order. PUT compares the complete normalized `expected_permissions` against the existing active non-administrator grant. A mismatch returns `credential_permissions_changed` with the current permission set only to an authorized manager of that project; a foreign, revoked or administrator credential is unavailable. An accepted change records the old and new permissions and returns `{id, project_id, outcome, permissions}`; exact-key replay retains the original receipt and still requires current management authority. No grant or change can make a project client an instance administrator.

Project creation explicitly verifies GitHub's stable repository ID with a five-second deadline, before opening a write transaction. One repository has one project owner within an instance, including aliases or renames. Verification failure leaves no project. A GitHub 404 returns `repository_not_found` because the repository is absent or inaccessible to the configured credential; transport failures, rate limits and other provider failures return `provider_unavailable`. Optional `--github-token-file PATH` supplies a private operator credential; public repository verification can use unauthenticated GitHub access. Exact retained project-create retries and changed-request conflicts avoid another provider request. Ordinary job/message operations never call GitHub.

## Basic jobs

Routes below are relative to `/api/v1/projects/{project_id}`.

| Endpoint | Request or result |
| --- | --- |
| `POST /jobs` | `{title, brief, worker_id?, status?}`; returns `{id, revision, outcome}`. |
| `GET /jobs` | Compact page; optional `worker_id` and `status` filters. |
| `GET /jobs/{job_id}` | Full current brief/progress, remaining checklist/counts and compact pending exact-job notes. |
| `PATCH /jobs/{job_id}` | Required `expected_revision` plus selected `title`, `brief`, `worker_id`, `status` or partial `progress`; compact receipt. |
| `GET /jobs/{job_id}/history` | Explicit bounded revision history with retained full job state. |
| `GET /jobs/{job_id}/history/{revision}` | One exact retained full job state, including its original brief, or not_found. No current context or history paging. |
| `GET /jobs/{job_id}/progress/history` | Explicit bounded history of progress changes. |

The list-only `status=open` filter selects `active`, `blocked` and `parked` jobs in that priority order, with IDs ordered within each status across pages. It supports the same optional worker filter; cursors remain bound to the selected filters. Omitted or specific-status filters retain ID ordering. `open` is not a stored job status and mutations refuse it. The CLI and `jobs_list`/`jobs_assigned` MCP reads accept the same filter.

Statuses are `active`, `parked`, `blocked` and `completed`; creation defaults to `active`. Title is bounded to 240 bytes and brief to 32 KiB. Assignments reference workers in the selected project. Creation starts revision 1. A guarded edit atomically changes the job, appends history/event metadata and stores its receipt; a losing revision race writes none of them. An empty worker ID clears an assignment on edit.

## Current job progress

[Job state](job-state.md) owns the current `summary`, `next`, `blocker` and `evidence` record, partial-update/clear semantics, limits and existing-data conversion. One guarded PATCH changes selected job fields and progress atomically. Historical checkpoint and narrative-update records remain read-only source archives, rather than alternative normal write surfaces.

## Job checklist

[Job checklists](job-progress.md) owns optional independently versioned checklist replacement/current/history and single-item completion routes. These deliberate changes preserve the brief and current progress, with explicit mutation keys and current revision guards.

## Durable messages

Controller notifications are one-way root messages with optional wire `origin_kind:"controller"` and empty `sender_worker_id` (NULL in storage). They use ordinary selected reads and seen/acknowledgment; public replies return `controller_message_one_way` (409). `X-FC-Inbox-Origin: controller-v1` opts readers into Controller data across inbox/context, message/conversation/delivery and event reads. Headerless readers retain the worker-only projection, filtered before paging; inbox cursors bind that selection. After opting in, obtain a fresh snapshot to discover retained unacknowledged notices even if an older worker-only feed cursor already advanced past their events. The [incoming feed](message-events.md) owns transport delivery and acknowledgment semantics.

| Endpoint | Request or result |
| --- | --- |
| `POST /messages` | `{recipient_worker_id, body, reply_to_message_id?}`; compact `{id, conversation_id, outcome}` receipt. |
| `GET /inbox/{worker_id}` | Compact previews and seen/ack state; optional `unread=true` and `unacknowledged=true` filters; `newest=true` selects newest-first insertion order. Preserve filters/order with the cursor. |
| `GET /conversations/{conversation_id}` | Explicit chronological full-body page with root/reply identities. |
| `POST /messages/{message_id}/seen` | Strict `{}` body; only the selected actual recipient can mark seen. |
| `GET /messages/{message_id}` | One full immutable message in the bound project; no older conversation bodies or seen/ack changes. |
| `POST /messages/{message_id}/ack` | Strict object with optional recipient `worker_id`, defaulting to the acting worker. Acknowledging for another recipient requires current project management and preserves the acting worker. Atomically establishes seen. |
| `POST /messages/seen`, `POST /messages/ack` | Many of the acting worker's own messages in one transaction: `message_ids` (1-500, distinct) or `through_message_id` (every pending message up to and including it, in delivery order, at most 500 per call). Returns `{changed, unchanged, ids, more, outcome}`; `more` means repeat with a new key. Each changed message gets the same event as the single call. |

Sender, recipient and reply references must belong to the selected project. Body is nonblank UTF-8, bounded to 16 KiB. Inbox previews contain at most 160 Unicode runes with explicit `preview_truncated`. Replies preserve conversation identity, and pages use a durable insertion sequence rather than timestamp ordering alone.

Reads leave seen/ack state unchanged. New-key transitions that are already satisfied return `unchanged`; exact-key replays return their original outcome. Message text, recipient state, compact receipts and event metadata commit atomically. Event payloads do not include message bodies. Project read permission currently allows reading that project's inboxes/conversations; worker selection restricts attribution and recipient transitions, not visibility within an authorized project.

## Output, limits and errors

Every JSON response is capped at 16 MiB encoded; a larger response fails with `response_too_large` instead of being sent. JSON responses are gzip-compressed for clients that send `Accept-Encoding: gzip` (browsers do; the Go client and MCP adapter do not ask); event streams are never compressed. Lists return `{items, cursor?, has_more}` with default 20 and maximum 100 items. Job-state history additionally stops before its 4 MiB encoded response budget; a shorter nonfinal page retains complete entries and a continuation cursor. The cursor is omitted on the final page. Cursors are signed and bound to the instance, principal, project, route/filter and order. Job history and conversations require explicit reads; no mutation echoes the submitted brief or message body. Requests use strict JSON objects with declared, exactly cased fields, unique keys and valid Unicode, bounded to 256 KiB except the combined job PATCH's 384 KiB encoded-body limit.

Errors use compact JSON `{error: {code, message, details?}, request_id}`. Authentication/access failures are `unauthorized` or `forbidden`; malformed JSON, common query/cursor validation and inbox input use `validation_failed`. Jobs also return the specific input codes `invalid_title`, `invalid_brief`, `invalid_status`, `invalid_revision`, `empty_edit`, `invalid_filter`, `invalid_cursor`, `invalid_query` and `idempotency_key_required`. Unavailable resources/capabilities are `not_found`; retry-body and revision conflicts are `idempotency_conflict` and `revision_conflict`. Duplicate setup returns `repository_already_configured` (with `details.project_id` identifying the existing owner), `worker_already_configured` or `credential_already_configured`. SQL details and credentials are excluded. Callers should inspect the code and retain the same key after an uncertain write; do not blindly create a new key.

Writes use the bounded admission and transaction budgets defined by the [storage contract](architecture.md#storage-operations-and-growth). SQLite lock contention returns `overloaded` with no internal retry; retry using the same key after contention clears. Health/readiness are `/healthz` and `/readyz`; readiness depends on local storage rather than provider availability. These limits do not establish production throughput or a deadline for arbitrary filesystem I/O.

See [development proof](development.md) for executed checks and unproven boundaries.

## Domain schema startup

Jobs and inbox schemas have separate ordered migration versions stored in instance metadata. Startup applies only missing migrations under the same exclusive transaction as their version records and refuses a newer domain version before running its DDL. Failed migrations roll back their schema changes and version updates together. The original unversioned domain tables enter this sequence at version zero using their idempotent initial DDL; this does not validate an arbitrarily modified database. Use a compatible binary for a newer schema rather than deleting version records. Migration checks run before serving requests, never during ordinary reads or writes.

The [native review workspace](review-workspace.md#administrator-observations) owns observation appends for project writers, and project-scoped queue/PR/run read routes. [Prepared review import](review-import.md#selected-sources-and-destination) adds an explicit project-write preview/apply flow against that same observation transaction. Queue/PR/run reads and import preview read indexed stored evidence; observation and apply are guarded writes. None of these handlers performs provider refresh or job/message effects.

The [source refresh contract](review-source.md) owns its explicit POST, operation read and observed-policy read. Its short default wait returns a completed result directly where possible, with a pending receipt only when the work remains active; ordinary review reads never trigger that refresh.

The [prepared coordination import](legacy-adoption.md) owns administrator preview/apply for selected jobs/checkpoints and historical messages. [Prepared operational adoption](review-round-controls.md#prepared-operational-adoption) owns the separate round-setting preview/apply routes and source provenance. These deliberate setup operations perform no provider work and do not manufacture review credit or historical delivery events.

## Worker primary job

[Worker primary focus](worker-focus.md) owns the scoped current, guarded replacement and explicit history routes. Focus is optional and independent of job status; reassignment clears the old worker’s selection atomically. These reads do not load the selected brief or a resume packet automatically.

## Worker pause

[Worker pause state](worker-pause.md) owns the scoped current, guarded replacement and explicit history routes. Pause is independent of job status, primary focus and execution. Reads never fetch jobs or history automatically.

## Deferred notes

[Deferred notes](notes.md) own `POST /notes`, `GET /notes`, `GET` and `PATCH /notes/{note_id}`, `GET /notes/{note_id}/history` and `GET /notes/{note_id}/history/{revision}`. Routes use the existing project prefix and authorization. Current/list reads do not load archives; compact history and selected full revisions require explicit reads. Status-only patches do not require resubmitting the body. Notes never consume themselves or change jobs, focus, pause or messages.

## Default job context

[Job state](job-state.md#default-reads) owns the complete working context returned by the ordinary job-detail route. It includes the current job's brief/progress, unfinished checklist items/counts and one compact pending-note page attached to that job. Required current text is never truncated. Further note pages, full note bodies, worker coordination and inbox reads remain deliberate. There is no separate `/jobs/{job_id}/context` route and no provider work during these reads.

## Sent handoff discovery

`GET /api/v1/projects/{project_id}/outbox/{worker_id}` reads one bounded page of that sender’s messages, including recipient identity and current recipient seen/acknowledged state. It shares inbox status/order selectors and preview bounds, but signed pagination cursors are direction-specific. `GET /api/v1/projects/{project_id}/messages/{message_id}/delivery` reads `id`, `sender_worker_id`, `recipient_worker_id`, `seen`, `acknowledged` and the optional Controller origin described above. Both require the existing project read authority and perform no writes or provider work; a missing receipt record is unavailable, never invented as unread. Seen remains recipient-only; acknowledgment also permits the explicit project-manager action above without changing the acting worker. Bound CLI/MCP tools select their own sender for discovery and do not require another worker’s connection.

## Explicit Actions diagnostic

`POST /api/v1/projects/{project_id}/reviews/actions-liveness/observe` is a bounded project-read operation through the existing supervised source workers. It requires strict `age_hours` and `limit` JSON fields and returns compact ephemeral facts, not a durable operation receipt. The [owning provider contract](provider-observations.md#explicit-actions-diagnostic-read) defines admission, current-identity checks, bounds and refusal semantics. It does not schedule scans or authorize cancellation/recovery; ordinary stored views remain provider-free.

`POST /api/v1/projects/{project_id}/reviews/actions-run/observe` adds an explicitly selected exact-run/expected-attempt job read through the same one-shot source admission. The [selected-run contract](provider-observations.md#exact-selected-run-job-diagnostic) owns its strict fields, witnesses, bounds and non-authorizing output. No recurring observer, provider mutation or recovery authority is added.
