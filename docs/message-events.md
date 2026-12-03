# Incoming Message Events

## Implemented boundary

The loopback API provides a selected worker's compact inbox snapshot and durable incoming-message event replay, with a bounded wait or persistent SSE stream. The incoming feed also supports compact job-assignment attention through HTTP `include_assignments=true`; ordinary typed-client, CLI and MCP event/wait calls select it automatically. Existing HTTP callers that omit the option retain message-only results. The [quiet agent wait](message-wait.md) consumes the persistent transport for one bounded call. Assignment attention changes no inbox storage or recipient receipt state. Idle-chat wakeup remains unproved. The [architecture](architecture.md#events-and-subscriptions) owns the broader delivery contract.

## Snapshot and replay

Call `GET /api/v1/projects/{project_id}/inbox/{worker_id}/snapshot` with the authenticated binding and matching `X-FC-Worker`. It returns `{inbox, event_cursor}`. The inbox is the existing compact page, with explicit `has_more` and pagination cursor, accepting the same unread/unacknowledged/limit/cursor filters. It is not a complete resume packet. Read older or additional pages explicitly.

To include Controller notices, send a single `X-FC-Inbox-Origin: controller-v1` header on the first or recovery snapshot, every snapshot continuation page, and subsequent replay or SSE requests. This keeps the snapshot and event projections consistent. A snapshot without the header can omit existing Controller notices while advancing the event cursor past them. Adding the header only on replay does not recover those notices; start with a fresh opted-in snapshot when existing notices are needed.

Authorization, inbox projection and event high-water mark share one read transaction. A concurrent message committed after that snapshot remains reachable through replay. Inbox pagination and event cursors serve different purposes and cannot substitute for one another. When paging, keep the event cursor from the first (or recovery) snapshot for replay. A pagination continuation reads a new snapshot and can return a newer event cursor even though its page excludes newly arrived messages. Do not replace the initial replay cursor with a continuation response’s cursor.

Call `GET /api/v1/projects/{project_id}/message-events?cursor=CURSOR` with the same binding. Optional `limit` is 1–100 (default 20); optional `wait_ms` is 0–4000 (default 0). Query fields occur once each. The response is `{items, cursor, has_more, timed_out}`. Retain the last processed cursor and deduplicate by instance plus event sequence. Repeating a cursor can repeat delivery; it never marks a message seen or acknowledged.

Items contain sequence, project ID, type, resource ID, revision, principal actor, compact payload and timestamp. By default HTTP includes `message.sent`, `message.seen` and `message.acknowledged` for the selected recipient. Optional `include_assignments=true` also includes `job.assigned` and `job.unassigned` addressed to that worker; explicit `false` retains the default. The option occurs at most once and accepts only `true` or `false`. The feed omits message bodies, job titles/briefs and other workers' events. Full message bodies use `inbox read MESSAGE_ID` / MCP `inbox_message_read` for one selected message, or an explicit conversation read for surrounding context. Assignment events identify the job in `resource_id` and its changed revision; read the current job explicitly before acting. Reads never mark messages seen or acknowledged. Project sequence gaps caused by filtering are valid. A completed page can advance its cursor across those gaps.

Job creation with an assignee and actual reassignment/unassignment append attention events in the same ownership transaction. The previous worker receives `job.unassigned` and the new worker receives `job.assigned`, except that a bound worker performing the change receives no self-notification. Routine progress, status and unchanged ownership edits produce no assignment event. Payloads contain only `recipient_worker_id` and optional `sender_worker_id` for the bound acting worker; administrator actions without a bound worker omit the sender. Assignment events have no `conversation_id` and manufacture no inbox message. A notification is coordination context, not new authorization or a completion instruction.

Cursors are signed against instance, principal, project and selected-worker feed. The cursor is a position in shared project history, independent of `include_assignments`: selection applies only to its unseen suffix. Enabling assignment attention after a message-only page advanced past an assignment does not replay or credit that earlier assignment. Use current assigned-job discovery for existing work. Other bindings or malformed/ahead positions fail. A cursor older than the seven-day replay floor returns `resync_required`; obtain a fresh scoped inbox snapshot and explicitly retrieve remaining pages. Durable messages, jobs and receipt state remain available. This slice enforces replay eligibility without physically pruning old event rows.

## Agent CLI and MCP

The private profile fixes instance, project and recipient worker for these calls:

```sh
fc inbox snapshot --unread
fc inbox events --cursor CURSOR --wait-ms 4000
```

Agent CLI/MCP snapshot defaults to current pending attention, including seen-but-unhandled messages. The [Controller notice projection](review-notifications.md#current-inbox-attention) excludes superseded status notices without changing recipient receipts. CLI `--all` or explicit MCP `unacknowledged:false` selects history. The raw HTTP snapshot and typed-client filters remain unchanged. Inbox pagination cursors bind the effective filter; preserve the selection on continuation. Event replay cursors remain independent of inbox selection.

MCP provides `inbox_snapshot` with the same filters/page fields and `inbox_events` with required cursor plus optional limit/wait_ms. Both use the shared typed client and bound worker; invalid tool arguments fail before credential/network work. Typed `MessageEvents`, CLI `inbox events` and MCP `inbox_events` include assignment attention automatically, without another required argument or separate polling loop. These are finite explicit reads, not automatic polling or a subscription. See the [MCP guide](mcp.md).

Snapshot accepts the existing inbox filters and page options. Both inbox list and snapshot default to durable insertion order, oldest first. Optional `newest=true` (CLI `--newest`, MCP `newest:true`) reverses that order to find recent pending messages without marking older work handled. Inbox cursors bind both the filters and order; retain that selection on continuation. New arrivals during a newest-first traversal belong to a fresh read or the independent event feed, rather than being inserted into its older-page continuation. `--unread` narrows pending selection to unseen messages; it does not include all unhandled work. For subsequent arrivals, retain `event_cursor` and use events or wait without rescanning the older pending backlog. `inbox list --help` and `inbox snapshot --help` explain these selections offline. Events requires an explicit snapshot/replay cursor and accepts limit plus wait-ms. One call returns one bounded page; no cursor is saved and no automatic polling, seen or acknowledgment occurs. A five-second total budget covers identity verification and the request. The typed client rejects incomplete or mis-scoped event pages, unexpected payload fields, invalid ordering and inconsistent timeout/page state.

## Waiting and bounds

Waiting subscribes before the initial durable read, avoiding a lost notification between read and registration. Writes publish coalesced, worker-scoped hints only after commit. Hints trigger another authorized durable read; they do not own delivery state. Exact mutation replay and failed transactions publish no new hint or event. There is no repeated idle SQL or provider polling.

No database transaction remains open while waiting. A hint buffer contains one coalesced signal; slow callers do not block writes or accumulate an event queue. Capacity is shared by waits and streams: 1024 concurrent subscriptions per process and 16 per principal; exhaustion returns `overloaded`. Cancellation releases the wait without changing message state. Each database read has a two-second budget, and the endpoint has a five-second total budget. An expired wait returns a compact empty page with `timed_out: true`, rather than a transport heartbeat.

Credential revocation wakes current waits and causes authorization to be checked again before returning data. Authorization is also rechecked in every replay transaction. One active service process is supported; these in-memory notifications do not establish multi-replica delivery.

## Persistent transport

`GET /api/v1/projects/{project_id}/message-events/stream?cursor=CURSOR` accepts an optional limit, the same `include_assignments=true|false` selection and the same authenticated worker binding. The project metadata stream does not accept this option. `HEAD` is rejected promptly. Authentication and validation failures return ordinary JSON before streaming begins. The initial `message-events` SSE frame confirms readiness, including a possibly empty page; later frames carry bounded pages. Each frame's `id` is its replay cursor. Resume with the last processed cursor, rather than treating successful socket writing as application acknowledgment.

The connection registers once and reads durable changes only on relevant commit notifications. Fifteen-second keepalive comments recheck authorization without scanning message/event history. They stay in the transport layer. A permission, retention or storage failure sends one safe `error` event and closes; cancellation closes quietly. The service shutdown signal closes persistent streams promptly without changing message state, while finite requests retain their bounded graceful drain. Clients reconnect using their last processed cursor after restart; the bounded agent wait does so within its original call budget under its [reconnection contract](message-wait.md#lifetime-and-bounds). Frames are bounded to 1 MiB, with a two-second deadline covering each write/flush. Idle connections override the normal whole-response write timeout without leaving writes unbounded. A slow consumer cannot block storage transactions or build an unbounded queue.

The browser consumes this endpoint through its own TypeScript fetch client. The [typed client, CLI and MCP wait](message-wait.md) consume this transport with assignment attention enabled for one bounded call, suppressing empty readiness, handling-only pages and keepalives until an incoming send, assignment change or timeout. The API does not assert that an installed host can wake an idle agent.

## Proof records

Executed proof, QA and validation records for this contract are in [records/message-events.md](records/message-events.md).
