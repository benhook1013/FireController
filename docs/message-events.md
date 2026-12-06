# Incoming Message Events

## Implemented boundary

The loopback API provides a selected worker's compact inbox snapshot and durable incoming-message event replay, with a bounded wait or persistent SSE stream. CLI and MCP expose finite snapshot/replay and bounded waits. The [quiet agent wait](message-wait.md) consumes the persistent transport for one bounded call. HTTP callers can opt into compact job-assignment attention on the incoming message feed. Idle-chat wakeup remains unimplemented. The [architecture](architecture.md#events-and-subscriptions) owns the broader delivery contract.

## Snapshot and replay

Call `GET /api/v1/projects/{project_id}/inbox/{worker_id}/snapshot` with the authenticated binding and matching `X-FC-Worker`. It returns `{inbox, event_cursor}`. The inbox is the existing compact page, with explicit `has_more` and pagination cursor, accepting the same unread/unacknowledged/newest/limit/cursor options. Keep the receipt filters and sort order unchanged across pages, including `newest=true` for every continuation of a newest-first snapshot. It is not a complete resume packet. Read older or additional pages explicitly.

To include Controller notices, send a single `X-FC-Inbox-Origin: controller-v1` header on the first or recovery snapshot, every snapshot continuation page, and subsequent replay or SSE requests. This keeps the snapshot and event projections consistent. A snapshot without the header can omit existing Controller notices while advancing the event cursor past them. Adding the header only on replay does not recover those notices; start with a fresh opted-in snapshot when existing notices are needed.

Authorization, inbox projection and event high-water mark share one read transaction. A concurrent message committed after that snapshot remains reachable through replay. Inbox pagination and event cursors serve different purposes and cannot substitute for one another. When paging, keep the event cursor from the first (or recovery) snapshot for replay. A pagination continuation reads a new snapshot and can return a newer event cursor even though its page excludes newly arrived messages. Do not replace the initial replay cursor with a continuation response’s cursor.

Call `GET /api/v1/projects/{project_id}/message-events?cursor=CURSOR` with the same binding. Optional `limit` is 1–100 (default 20); optional `wait_ms` is 0–4000 (default 0). Optional `include_assignments=true` adds assignment attention; omitted or explicit `false` retains the message-only default. All query fields occur once each, and this option only accepts lowercase `true` or `false`. The response is `{items, cursor, has_more, timed_out}`. Retain the last processed cursor and deduplicate by instance plus event sequence. Repeating a cursor can repeat delivery; it never marks a message seen or acknowledged.

Items contain sequence, project ID, type, resource ID, revision, principal actor, compact payload and timestamp. The feed includes `message.sent`, `message.seen` and `message.acknowledged` for the selected recipient. It omits message bodies and other workers' events. Full bodies require an explicit conversation read. Project sequence gaps caused by filtering are valid. A completed page can advance its cursor across those gaps.

Assignment attention includes compact `job.assigned` and `job.unassigned` events addressed to the selected worker, with the job ID in `resource_id` and no job title or brief. Read the current job separately before acting. The cursor is a position in the shared event history: changing selection only affects the unseen suffix and cannot recover skipped events from an already advanced cursor.

Both the bounded message-events endpoint and its SSE stream accept a single `X-FC-Inbox-Origin: controller-v1` header to include Controller notices alongside ordinary worker messages. Controller notices have `origin_kind: "controller"` in the compact event payload. The default omits those notices, and selecting the view does not change worker authorization or acknowledge an event. The selection applies to the unseen suffix of the cursor; changing the header does not replay notices skipped by an already advanced cursor.

Cursors are signed against instance, principal, project and selected-worker feed. Other bindings or malformed/ahead positions fail. A cursor older than the seven-day replay floor returns `resync_required`; obtain a fresh scoped inbox snapshot and explicitly retrieve remaining pages. Durable messages and receipt state remain available. This slice enforces replay eligibility without physically pruning old event rows.

Assignment consumers should first save the fresh inbox snapshot's `event_cursor`, then reconcile current ownership through the same project's worker-filtered jobs read (`GET /api/v1/projects/{project_id}/jobs?worker_id=WORKER`, paging to completion). Finally replay from the saved cursor with `include_assignments=true`. Use the first snapshot cursor, not one returned by a later inbox page. Taking the cursor before reconciliation leaves concurrent changes from other workers eligible for replay. Assignment attention intentionally excludes changes performed under the same worker identity. Apply successful writes from this client to its local view. Treat replayed assignment events as prompts to refresh current ownership, not as instructions to overwrite it: a delayed assignment must not undo a later local unassignment. To recover changes made by another client acting as the same worker, refresh the worker-filtered jobs read. Attention replay alone is not a complete ownership ledger for a shared worker identity.

## Agent CLI and MCP

The private profile fixes instance, project and recipient worker for these calls:

```sh
fc inbox snapshot --unread
fc inbox events --cursor CURSOR --wait-ms 4000
```

MCP provides `inbox_snapshot` with the same filters/page fields and `inbox_events` with required cursor plus optional limit/wait_ms. Both use the shared typed client and bound worker; invalid tool arguments fail before credential/network work. These are finite explicit reads, not automatic polling or a subscription. See the [MCP guide](mcp.md).

Snapshot accepts the existing inbox filters and page options. Events requires an explicit snapshot/replay cursor and accepts limit plus wait-ms. One call returns one bounded page; no cursor is saved and no automatic polling, seen or acknowledgment occurs. The request retains a five-second budget after the [bounded identity check](agent-client.md#connection-reuse-and-bootstrap-recovery). The typed client rejects incomplete or mis-scoped event pages, unexpected payload fields, invalid ordering and inconsistent timeout/page state.

## Waiting and bounds

Waiting subscribes before the initial durable read, avoiding a lost notification between read and registration. Writes publish coalesced, worker-scoped hints only after commit. Hints trigger another authorized durable read; they do not own delivery state. Exact mutation replay and failed transactions publish no new hint or event. There is no repeated idle SQL or provider polling.

No database transaction remains open while waiting. A hint buffer contains one coalesced signal; slow callers do not block writes or accumulate an event queue. Capacity is shared by waits and streams: 1024 concurrent subscriptions per process and 16 per principal; exhaustion returns `overloaded`. Cancellation releases the wait without changing message state. Each database read has a two-second budget, and the endpoint has a five-second total budget. An expired wait returns a compact empty page with `timed_out: true`, rather than a transport heartbeat.

Credential revocation wakes current waits and causes authorization to be checked again before returning data. Authorization is also rechecked in every replay transaction. One active service process is supported; these in-memory notifications do not establish multi-replica delivery.

## Persistent transport

`GET /api/v1/projects/{project_id}/message-events/stream?cursor=CURSOR` accepts an optional limit, the same `include_assignments` option and the same authenticated worker binding. The separate project metadata stream does not accept this option. `HEAD` is rejected promptly. Authentication and validation failures return ordinary JSON before streaming begins. The initial `message-events` SSE frame confirms readiness, including a possibly empty page; later frames carry bounded pages. Each frame's `id` is its replay cursor. Resume with the last processed cursor, rather than treating successful socket writing as application acknowledgment.

The connection registers once and reads durable changes only on relevant commit notifications. Fifteen-second keepalive comments recheck authorization without scanning message/event history. They stay in the transport layer. A permission, retention or storage failure sends one safe `error` event and closes; cancellation closes quietly. The service shutdown signal closes persistent streams promptly without changing message state, while finite requests retain their bounded graceful drain. Clients reconnect using their last processed cursor after restart. Frames are bounded to 1 MiB, with a two-second deadline covering each write/flush. Idle connections override the normal whole-response write timeout without leaving writes unbounded. A slow consumer cannot block storage transactions or build an unbounded queue.

The browser consumes this endpoint through its own TypeScript fetch client. The [typed client, CLI and MCP wait](message-wait.md) now consume this transport for one bounded call, suppressing readiness, handling-only pages and keepalives until a new incoming-message page or timeout, with temporary disconnects resumed inside that same call's original lifetime. The API does not assert that an installed host can wake an idle agent.

## Proof and limits

Focused race tests cover scoped cursors, filtered gaps, pagination, expiry, commit/wait registration order, failed writes, exact replay, cancellation, capacity release and revocation. A deterministic interleaving commits a public API message while a read snapshot remains open, verifies inbox and watermark exclude that commit, then retrieves it through replay. Actual Linux `fcd` HTTP checks cover project/worker/grant bootstrap, snapshot, send/replay and wait delivery. Provider bootstrap uses a read-only GitHub repository lookup; message events perform no provider work.

An isolated SQLite probe with one million synthetic project events measured a current-cursor store replay median of 0.092 ms after replacing the full-history retention aggregate (370.838 ms before). Replaying a large recent backlog still cost 161.588 ms in that probe. These are store-call measurements on one machine, excluding HTTP/client costs; they do not establish fleet throughput.

Seven packaged MCP event groups passed for discovery, strict arguments, scoped snapshot/replay, filtered paging, concurrent pending wait, cancellation, shared deadline and revocation; see the [MCP proof](mcp.md#proof-and-limitations). Six packaged CLI groups also passed, including twelve invalid-flag cases with zero HTTP, scope/filter/paging/restart replay, cancellation and a measured 5.005-second shared deadline under the then-current total five-second call budget. That historical deadline check does not establish the current bootstrap-plus-operation budget. Four actual `fcd` SSE groups passed for readiness/commit delivery, replay reconnect, revocation/error/EOF and prompt HEAD rejection. Public stream tests additionally cover shutdown cancellation, unchanged recipient state and replay after reattachment, idle write-timeout override, a non-reading native socket, frame bounds and shared capacity.

The embedded browser now consumes this stream; its separate [browser proof](browser-guide.md#proof-and-limits) includes real restart and resumed delivery. The bounded CLI/MCP wait has its own [proof](message-wait.md#executed-proof). These checks do not establish fleet throughput, physical event retention, subscriptions that outlive one call, network/TLS deployment or native agent-host wakeup. The performance acceptance scenarios remain required before those capabilities are claimed.
