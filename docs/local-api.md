# Local Coordination API

## Implemented boundary

`fcd` serves scoped projects, workers, access grants, basic jobs and durable messages. The CLI implements local `version`/`context` and the profile-bound [read commands](development.md#read-only-agent-commands). The [explicit-key CLI mutations](development.md#explicit-agent-mutations) cover jobs, checkpoints, progress, focus, pause, notes and messages. The [stdio MCP adapter](mcp.md) exposes read and explicit-key mutation tools against these same endpoints. The [incoming-message event API](message-events.md) supplies scoped snapshot/replay, bounded waits and a persistent SSE transport. The [embedded browser](browser-guide.md) displays projects, jobs/checkpoint details, read-only checklists and narrative updates, workers, live incoming conversations and stored review queue, PR and run views. [Current job progress](#edit-current-job-progress) is edited on the job. [Job checkpoints](job-checkpoints.md) retain immutable historical records and original append receipts. The [review workspace](review-workspace.md) implements observation appends for project managers and instance administrators, with scoped read routes. Optional [native review execution](review-execution.md) and explicit [source refresh and observed policy](review-source.md) use separate project-scoped routes and owned background workers. [Deferred notes](notes.md) add explicit scoped reminder/source reads and guarded mutations. The scoped project feed updates current stored views; explicit opt-in browser messaging and administrator appearance controls use attenuated session authority; a backup API remains a separate boundary. The [public project website](public-site.md) uses administrator publication routes and independent anonymous reads/events.

The [architecture](architecture.md) owns target behavior. This page describes the current implementation and its limits.

## Start and connect

Build with `make build`, then run:

```sh
./bin/fcd --data-dir /private/firecontroller --listen 127.0.0.1:8080
```

The service creates an owner-only data directory when absent and stores its database and `bootstrap-admin.token` there. Existing Unix directories and credential files must have owner-only permissions. Startup prints one compact listening record with the address and instance ID; it never prints the credential. Ordinary restart preserves instance identity and retained state. Unknown newer database versions are refused before schema changes.

The daemon supports only loopback listeners. Remote HTTPS access through deployment-owned reverse proxies has [hosted proof](hosting.md#executed-deployment-proof); the daemon does not terminate TLS itself. SQLite must use local storage, with one active service process; network-mounted databases and multiple active replicas are unsupported.

Clients send `Authorization: Bearer <credential>` on API requests. Project creation and project listing require instance administration. Project access management accepts explicit project-management grants or an instance administrator. Project clients receive explicit `read`, `write` and `manage` permissions; `manage` implies read and write, while a writer is not implicitly a manager. `X-FC-Worker` selects an existing worker in the request's project for attribution; it never grants permission. Sending messages and changing seen/ack state require that worker selection.

The authenticated `GET /api/v1/instance` returns the durable instance ID. Bound clients supply `X-FC-Instance` on every request; a mismatch returns `instance_mismatch` before domain reads, writes or provider work, including replacement after a client handshake. Missing headers remain supported for explicit administrative bootstrap. The local `fc context` command only reports configuration.

### Browser sessions

The embedded browser derives an explicitly attenuated session after its bearer-authenticated instance/project handshake; read-only is the default. CLI and MCP clients retain their existing bearer transport. `POST /api/v1/projects/{project_id}/browser-session` requires one non-connector bearer credential with read access to the project, the matching `X-FC-Instance` header, no browser-session selector and a strict body with `session_id` (32 lowercase hexadecimal characters) and optional boolean `allow_writes` (default false). A missing or invalid bearer credential returns `401 unauthorized`. A connector credential that otherwise passes the scope checks returns `403 forbidden` before project switching is considered. On success, the endpoint returns `session_id`, `instance_id`, `project_id`, absolute RFC3339 UTC `expires_at`, `allow_writes` and `can_edit_presentation`, plus a 24-hour encrypted and authenticated HttpOnly SameSite=Strict cookie. That cookie contains the originating credential hash, not the raw credential, and is bound to the selected project. With `project_switching` omitted or false, requesting writes without current write permission returns `403 forbidden` without setting a session cookie. Use the canonical project ID or stable handle for this exchange; a public publication slug alone is not a credential-exchange address. Session creation creates no domain receipt or event and calls no provider. Creation optionally accepts boolean `project_switching` (default false). When requested and eligible projects fit in the bounded cookie, POST and subsequent GET may also return their `id`, `handle` and `name` in `projects`. Discovery is bounded, so this is not a complete inventory of the credential’s project access. GET rechecks only the projects captured at creation. If a captured alternate project is no longer readable, GET omits it. If revoking the selected project's grant leaves the credential active, GET on its browser-session endpoint returns `403 forbidden`. If revocation removes the credential's last active grant, the credential itself is revoked and GET returns `401 unauthorized`. Neither error includes a shortened project list. Use a fresh bearer handshake to connect to another project you can still read. The `name` is a display label, not an authoritative project name: an empty or invalid UTF-8 name, or one over 4,096 UTF-8 bytes, is replaced by the returned `handle`. If no alternate fits, the selected project still receives its ordinary session. With `project_switching: true`, an otherwise eligible project and credential receive a read-only cookie and `allow_writes: false` when writes are requested without current write permission, even if no alternate fits. If the selected stored project ID is not eligible for a browser session, creation returns `400 validation_failed` without setting a cookie. Resolving the project by stable handle or enabling `project_switching` does not change this check.

HTTPS deployments use a Secure, host-only `__Host-fc-browser-{session_id}` cookie at `/`. Only literal localhost or loopback HTTP origins use `fc-local-browser-{session_id}` without Secure. Forwarding headers never weaken cookie security. The deployment must preserve the public Host header; HTTPS termination belongs to [hosting infrastructure](hosting.md). Successful connection retains at most eight valid session cookies issued by this instance, within a 6 KiB cookie-header budget. The new connection is always kept; older retained sessions are expired as needed. Closing a tab without Disconnect therefore cannot grow this instance’s cookie header indefinitely. Other instances’ undecodable cookies and unrelated applications’ cookies are left alone. An evicted tab must connect again; ordinary reload preserves its retained session.

Session reads send exactly one `X-FC-Browser-Session` selector and its matching cookie, with the expected instance header and optional worker selector. Authorization plus a session selector is rejected; cookies without the selector do not authenticate requests. GET/HEAD requests retain project-read attenuation, including the verified instance handshake. With explicit write approval, the cookie-authenticated project mutation allowlist is `PUT .../presentation` and `POST .../messages`, `.../messages/{message_id}/seen`, `.../messages/{message_id}/ack`, `.../reviews/scheduling`, `.../reviews/pulls/{number}/scheduling`, `.../workers/{worker_id}/rename` and `.../workers/{worker_id}/retire` ([guarded worker retirement](worker-retirement.md)). This allowlist does not register handlers or grant permission. This checkpoint does not mount the two review-scheduling routes or the worker-rename route; allowlisting them does not make them callable. Each mounted mutation still requires an exact same-origin Origin and the handler’s current project permission. The retirement preview, `GET .../workers/{worker_id}/retirement`, uses read scope and is available to read-only sessions without a mutation Origin check. Other project mutations do not use this cookie transport. Encrypted initial write/management allowances intersect current grants; later credential promotion does not broaden an existing session. `GET` on the browser-session endpoint requires the cookie plus selector and returns the same six current identity/capability fields and, when available, the optional project list. Current credential revocation, grants, project binding and absolute expiry are enforced again during authorization, including active message streams. Durable instance signing material permits sessions to survive service restart; replacing the instance does not silently rebind them.

`DELETE` on the same endpoint takes the selector header and exactly `{}`, with no bearer header, and expires only that selector's cookie. The response is `{"session_id":"<selected session>","logged_out":true}`. Clearing works for an expired or missing cookie and never revokes the original credential. POST and DELETE reject a supplied mismatched Origin or cross-site fetch metadata and do not enable cross-origin access. See [browser connection behavior](browser-guide.md#connect-and-navigate) for per-tab storage, reload and disconnect semantics.

This checkpoint mounts creation, inspection, and sign-out only; it does not expose dedicated session renewal or project-switch HTTP endpoints. Clients that need to connect to another project must create a new project-bound session with the bearer handshake. Clients sharing one cookie jar must serialize requests that update that jar. The cookie count and byte caps still apply to other retained sessions. A normal sign-out expires the selected cookie and does not revoke its originating credential.

Every mutation requires one `Idempotency-Key` of at most 128 bytes. Retain the same key, normalized request and worker attribution when retrying an uncertain outcome. Exact replay returns the original receipt after checking current access; it does not report current resource state. Changed request or worker under that key conflicts. A new key creates a new mutation and enforces the current revision where required. Revoked credentials cannot replay old receipts.

Receipt keys include their originating instance. Startup upgrades base schema version one to version two in one exclusive transaction, preserving existing receipt fingerprints and response bytes; retained restore metadata identifies the predecessor for supported inactive copies. Reads and writes use the current instance's receipt namespace. This does not activate an inactive restore or permit an adapter to relabel an old retry after rebind; [restore](backups.md#inactive-restore) owns that boundary.

## Project and worker setup

| Endpoint | Request or result |
| --- | --- |
| `POST /api/v1/projects` | Administrator sends `{name, repository}` using `owner/repository`; returns compact project receipt. |
| `GET /api/v1/projects` | Administrator reads a bounded project page. |
| `GET /api/v1/projects/{project_id}` | Scoped project detail. |
| `POST /api/v1/projects/{project_id}/workers` | Scoped write sends `{name}`; returns compact worker receipt. |
| `GET /api/v1/projects/{project_id}/workers` | Scoped bounded worker page. |
| `GET /api/v1/projects/{project_id}/workers/{worker_id}` | Scoped worker detail. |
| `POST /api/v1/projects/{project_id}/credentials` | Project manager or instance administrator sends `{token_sha256, permissions}`; returns credential/principal IDs and project ID. |
| `PUT /api/v1/projects/{project_id}/credentials/{credential_id}` | Project manager or instance administrator sends `{expected_permissions, permissions}` with an idempotency key; stale permissions return `credential_permissions_changed`. |
| `DELETE /api/v1/projects/{project_id}/credentials/{credential_id}` | Project manager or instance administrator revokes access; requires an idempotency key. |

For a project client, generate a high-entropy secret privately and register its lowercase SHA-256 hex digest, with permissions such as `["read", "write"]`. Keep the raw secret in the client's protected credential file. The service stores its hash; API receipts do not return the raw secret. Each registered credential currently establishes a separate principal.

Project creation explicitly verifies GitHub's stable repository ID with a five-second deadline, before opening a write transaction. One repository has one project owner within an instance, including aliases or renames. Verification failure leaves no project. A GitHub 404 returns `repository_not_found` because the repository is absent or inaccessible to the configured credential; transport failures, rate limits and other provider failures return `provider_unavailable`. Optional `--github-token-file PATH` supplies a private operator credential; public repository verification can use unauthenticated GitHub access. Exact retained project-create retries and changed-request conflicts avoid another provider request. Ordinary job/message operations never call GitHub.

## Basic jobs

Routes below are relative to `/api/v1/projects/{project_id}`.

| Endpoint | Request or result |
| --- | --- |
| `POST /jobs` | `{title, brief, worker_id?, status?}`; returns `{id, revision, outcome}`. |
| `GET /jobs` | Compact page; optional `worker_id` and `status` filters. |
| `GET /jobs/{job_id}` | Explicit full detail, including brief. |
| `PATCH /jobs/{job_id}` | Required `expected_revision` plus selected `title`, `brief`, `worker_id`, `status`, `blocked_by` or `progress`; compact receipt. |
| `GET /jobs/{job_id}/history` | Explicit bounded revision history with retained job fields and progress where recorded; blocker IDs are current-only. |

Statuses are `active`, `parked`, `blocked` and `completed`; creation defaults to `active`. Title is bounded to 240 bytes and brief to 32 KiB. Assignments reference workers in the selected project. Creation starts revision 1. A guarded edit atomically changes the job, appends history/event metadata and stores its receipt; a losing revision race writes none of them. An empty worker ID clears an assignment on edit.

### Edit job prerequisites

On job PATCH, `blocked_by` replaces the entire prerequisite list with an array of up to 20 unique job IDs from the same project. Omit it to leave the list unchanged, or send `[]` to clear it. Unknown jobs, self-dependencies, and cycles are rejected. If an edit would leave the job `active` while any prerequisite is still open, the service stores it as `blocked` instead. The compact receipt does not include the resulting status; read the job to confirm it. Clearing the list does not itself mark a blocked job active; request `status: "active"` in the same edit if that is the intended status.

A blocked job with configured prerequisites returns to `active` when its last open prerequisite completes, even if it was explicitly marked blocked. Use `parked` for a hold that must survive prerequisite completion. Reopening a completed prerequisite changes each of its active direct dependents to `blocked` and advances each changed dependent's revision in the same transaction. An edit using a previously read dependent revision can then return `revision_conflict`.

### Edit current job progress

Send a normal job PATCH with the current `expected_revision`, an `Idempotency-Key`, and a `progress` object containing at least one of `summary`, `next`, `blocker`, and `evidence`. An empty object returns `empty_edit` even when another job field changes. Omitted members keep their current values. An empty string clears a text member and `[]` clears evidence; `null` is not accepted for the object or its members. Summary and next are each limited to 8 KiB and blocker to 4 KiB. Evidence allows at most ten nonblank references of up to 1,024 bytes each. The combined stored text and references must fit in 16 KiB. Text fields and evidence references reject C0 controls (U+0000–U+001F) except tab, carriage return and line feed, and reject DEL (U+007F).

Use `fc jobs edit ID --key KEY --expect-revision N --progress '{"summary":"Worked through the queue"}'`, or send the same progress object in MCP `job_edit` with its required job ID, revision and key. For a larger CLI edit, replace inline `--progress` with `--progress-file PATH` (a regular JSON file up to 128 KiB). It uses the same validation and sends the edit under the same single revision guard and key.

A changed progress value advances the job revision and records history atomically with other fields in the same edit. If nothing changes, the receipt reports `unchanged` at the existing revision. A stale revision returns `revision_conflict` without writing. Retry an uncertain edit with its original key and body.

## Job checkpoints

[Job checkpoints](job-checkpoints.md) retain guarded historical records independently of job state. That page owns latest/archive reads, legacy append receipt replay, content limits and client commands. Use [current job progress](#edit-current-job-progress) for new progress.

## Job updates and checklist

[Job progress](job-progress.md) documents retained narrative-update receipt replay and explicit archive reads, plus independently versioned checklist replacement/current/history routes. Neither operation changes the job brief or its revision history. Legacy append receipt replay and checklist replacement both require an explicit idempotency key. For retained append replay, reuse the original request, including its original job revision; checklist replacement requires the current job and checklist revisions.

## Durable messages

| Endpoint | Request or result |
| --- | --- |
| `POST /messages` | `{recipient_worker_id, body, reply_to_message_id?}`; compact `{id, conversation_id, outcome}` receipt. |
| `GET /inbox/{worker_id}` | Compact previews and seen/ack state; optional `unread=true` and `unacknowledged=true` filters. |
| `GET /conversations/{conversation_id}` | Explicit chronological full-body page with root/reply identities. |
| `POST /messages/{message_id}/seen` | Strict `{}` body; only the selected actual recipient can mark seen. |
| `POST /messages/{message_id}/ack` | Strict object with optional recipient `worker_id`, defaulting to the acting worker. Acknowledging for another recipient requires current project management and preserves the acting worker. Atomically establishes seen. See [guarded retirement](#project-management-and-guarded-retirement). |

Sender, recipient and reply references must belong to the selected project. Body is nonblank UTF-8, bounded to 16 KiB. Inbox previews contain at most 160 Unicode runes with explicit `preview_truncated`. Replies preserve conversation identity, and pages use a durable insertion sequence rather than timestamp ordering alone.

Reads leave seen/ack state unchanged. New-key transitions that are already satisfied return `unchanged`; exact-key replays return their original outcome. Message text, recipient state, compact receipts and event metadata commit atomically. Event payloads do not include message bodies. Project read permission currently allows reading that project's inboxes/conversations; worker selection restricts attribution and recipient transitions, not visibility within an authorized project.

## Output, limits and errors

Lists return `{items, cursor?, has_more}` with default 20 and maximum 100 items. The cursor is omitted on the final page. Cursors are signed and bound to the instance, principal, project, route/filter and order. Job history and conversations require explicit reads; no mutation echoes the submitted brief or message body. Requests use strict JSON objects with declared, exactly cased fields, unique keys and valid Unicode, bounded to 256 KiB by default. Job PATCH allows up to 384 KiB including JSON escaping; its individual field limits still apply.

Errors use compact JSON `{error: {code, message, details?}, request_id}`. Authentication/access failures are `unauthorized` or `forbidden`; malformed JSON, common query/cursor validation and inbox input use `validation_failed`. Job input errors include `invalid_title`, `invalid_brief`, `invalid_status`, `invalid_revision`, `empty_edit`, `invalid_filter`, `invalid_cursor`, `invalid_query` and `idempotency_key_required`. Unavailable resources/capabilities are `not_found`; retry-body and revision conflicts include `idempotency_conflict`, `revision_conflict` and `checklist_revision_conflict`. A validated legacy append request with no retained receipt returns `job_append_retired` (HTTP 410); see [legacy replay](job-progress.md#current-compatibility). Duplicate setup returns `repository_already_configured` (with `details.project_id` identifying the existing owner), `worker_already_configured` or `credential_already_configured`. SQL details and credentials are excluded. Callers should inspect the code and retain the same key after an uncertain write; do not blindly create a new key.

Foreground mutations have separate two-second bounds for writer admission and transaction execution, up to four seconds in total. An earlier caller deadline still applies to both phases. Background writes keep a shared two-second bound. SQLite lock contention returns `overloaded` with no internal retry; retry using the same key after contention clears. Health/readiness are `/healthz` and `/readyz`; readiness depends on local storage rather than provider availability. These limits do not establish production throughput or a deadline for arbitrary filesystem I/O.

See [development proof](development.md) for executed checks and unproven boundaries.

## Domain schema startup

Jobs and inbox schemas have separate ordered migration versions stored in instance metadata. Startup applies only missing migrations under the same exclusive transaction as their version records and refuses a newer domain version before running its DDL. Failed migrations roll back their schema changes and version updates together. The original unversioned domain tables enter this sequence at version zero using their idempotent initial DDL; this does not validate an arbitrarily modified database. Use a compatible binary for a newer schema rather than deleting version records. Migration checks run before serving requests, never during ordinary reads or writes.

The [native review workspace](review-workspace.md) owns observation appends for project managers and instance administrators, and project-scoped queue/PR/run read routes. [Prepared review import](review-import.md) adds an explicit preview/apply flow for administrators and project managers with `manage` permission against that same observation transaction. Queue/PR/run reads and import preview read indexed stored evidence; observation and apply are guarded writes. None of these handlers performs provider refresh or job/message effects.

The [source refresh contract](review-source.md) owns its explicit POST, operation read and observed-policy read. Its short default wait returns a completed result directly where possible, with a pending receipt only when the work remains active; ordinary review reads never trigger that refresh.

## Worker primary job

[Worker primary focus](worker-focus.md) owns the scoped current, guarded replacement and explicit history routes. Focus is optional and independent of job status; reassignment clears the old worker’s selection atomically. These reads do not load the selected brief or a resume packet automatically.

## Worker pause

[Worker pause state](worker-pause.md) owns the scoped current, guarded replacement and explicit history routes. Pause is independent of job status, primary focus and execution. Reads never fetch jobs or history automatically.

## Deferred notes

[Deferred notes](notes.md) own `POST /notes`, `GET /notes`, `GET` and `PATCH /notes/{note_id}`, `GET /notes/{note_id}/history` and `GET /notes/{note_id}/history/{revision}`. Routes use the existing project prefix and authorization. Current/list reads do not load archives; compact history and selected full revisions require explicit reads. Status-only patches do not require resubmitting the body. Notes never consume themselves or change jobs, focus, pause or messages.

## Job resume context

[Job resume context](job-context.md) uses `GET /jobs/{job_id}` for the current brief, progress, checklist, and pending job notes. Read the worker inbox and event cursor separately when needed. The retired combined context route is not available.

## Project management and guarded retirement

A project manager can grant a new credential with `POST /api/v1/projects/{project_id}/credentials`, change an existing active non-administrator grant with `PUT /api/v1/projects/{project_id}/credentials/{credential_id}`, or revoke that project's grant with DELETE. All mutations require an explicit idempotency key. Grant accepts `{token_sha256, permissions}`; the lowercase SHA-256 digest is supplied instead of a raw secret. PUT requires complete `expected_permissions` and `permissions` arrays. Unique read/write/manage values normalize in that order, with manage implying read/write. Mismatched current permissions return `credential_permissions_changed` and only the selected grant's current permission set. A no-op returns `unchanged`; an update preserves credential/principal identity and records old/new permissions. Foreign, revoked and instance-administrator credentials are unavailable to this route.

Revocation clears only this project's grant. Another active project grant remains usable; the credential is marked revoked only when none remain. Exact-key receipt replay retains the original result but still requires current management authority. Self-demotion or revocation cannot recover a privileged receipt. No grant operation creates instance authority. Initial and changed review capability binding remain operator-only; a manager may reconfigure an already bound capability within the project.

Native CLI and MCP offer policy read/configuration, execution configuration, worker creation and credential grant/update/revoke. Policy replacement requires the complete existing `paused_channels` field as well as required channels and the revision. Execution replacement retains the current nonempty queue contract. The [retirement API](worker-retirement.md) adds preview, guarded retirement, active/archive lists and explicit manager-on-behalf acknowledgement without changing the acting identity.

The browser’s project-management ceiling intersects the encrypted initial management grant with current grants. The browser transport allowlist does not register a handler or waive that handler’s project permission and transaction guards.
