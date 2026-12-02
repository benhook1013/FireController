# Embedded Browser Guide

## Implemented boundary

`fcd` serves an authenticated workspace with credential-based browser permissions and a separately published [public project website](public-site.md) from the same origin as its API. The default Delivery homepage shows worker lanes and Unassigned work, open jobs with concise Progress/Next/Blocker previews and links to full details, and a bounded stored review queue. Its merge-head hero uses the first known open PR in queue order, with separate Hosted/CLI summaries; incomplete queue coverage stays explicit. Paginated job management, full briefs and progress, worker details, inboxes and conversations remain separate views. The [native review workspace](review-workspace.md) provides stored queue, PR/run history, findings and fix proof. Incoming messages update through the persistent [message stream](message-events.md). Reads never mark messages seen or acknowledged, edit jobs or contact GitHub. Current operational authority and the frozen predecessor reference site are recorded in [development runtime](delivery.md#development-runtime).

Anonymous `/public/{slug}` routes load only approved content, without a private browser connection; projects are private by default. The [browser design](browser.md) owns the broader target. The editorial Project page at `/map` presents ordered narrative sections, workstreams and return points with safe Markdown and optional progress details. Additional content loads explicitly; a secondary catalogue locates individual entries and archived history. The [project map](project-map.md) owns those records, immutable revisions and deliberately loaded job references. [Project presentation and live metadata](project-presentation.md) add explicit project settings and a separate scoped feed for project settings and affected jobs, workers, notes, map/reference and current stored review views, with packaged proof at that owner. Browser messaging and administrator appearance controls use the credential-derived session authority; incoming-message events keep their independent worker scope. Current job context follows the [job-state contract](job-state.md); earlier checkpoint-display proof below belongs to its pinned historical implementation. Empty presentation overrides preserve the default fire palette and dense responsive layout; configured themes use the validated semantic palette. A small repository attribution remains in the footer.

## Home Screen icons

The shared flame is supplied as an Apple touch PNG and 192/512-pixel manifest icons for mobile Home Screen shortcuts. Both project URLs use the same artwork. The manifest deliberately omits `start_url`, `id`, `scope` and `display`: it supplies icons without replacing the saved project URL or changing launch/navigation mode. No service worker, offline cache or push subscription is introduced. Existing saved shortcuts may need to be re-added to pick up new artwork.

Source PNGs are generated from `webapp/src/flame-ember.svg` with `node webapp/generate-home-icons.mjs` using the existing Playwright Chromium tooling, then included by the ordinary browser build.

## Connect and navigate

Run `fcd`, open its printed loopback address and enter a project handle or ID and a credential with read access to that project. Obtain these through the existing [project setup API](local-api.md#project-and-worker-setup); this slice does not add an onboarding wizard. Each connection verifies the service instance and selected project before loading project data. After verification, the sticky header identifies the loaded project and keeps connection status, Refresh and Sign out available while scrolling.

The sign-in is shared by the whole browser. A new tab, a bookmark or a link from another app opens without asking for the credential again while any tab's session is valid; it reuses that sign-in for the requested project, or opens the signed-in project from the root page. **Sign out** ends the sign-in in every tab. Leaving a project in one tab does not sign out the others.

A personal credential with grants in multiple projects exposes a **Switch project** selector in the header after sign-in. Use it to open another granted workspace without entering the credential again. The new workspace establishes its own project-scoped cookie, permission ceiling and worker selection. Finish or clear drafts and resolve pending actions before switching. If you signed in before project switching was enabled, sign out and sign in again to load the choices. [Operator credential setup and the session contract](local-api.md#browser-sessions) describe grant and expiry behavior.

The credential is used in memory to verify the instance and project and establish a browser session with its currently permitted browser actions. The browser then discards the credential and clears the password field. The service supplies an encrypted HttpOnly cookie with a renewable 24-hour lifetime; the raw API credential is absent from that cookie, URLs, browser storage and query-cache keys. The service automatically enables only the [selected browser actions](browser.md#explicit-browser-actions) permitted by the original credential and current grants. Readers sign in without messaging or settings controls; writers receive messaging controls and administrators also receive appearance settings. There is no permission-mode choice at login.

Per-tab `sessionStorage` retains only the versioned instance/project binding, random session selector, expiry and selected worker ID. It contains no API credential, messages or job content. Saved expiry is informational; reload validates the actual cookie with the service before accepting a connection. A saved binding shows a neutral workspace skeleton immediately, without flashing explanatory text, the login form or cached private content. Successful login and project-route handoffs keep the opening view busy until the matching route is ready, without showing a false connection-failure alert or a fresh login form. A temporary connection failure keeps that binding and offers retry or explicit cancellation; only absent saved access or a terminal authorization failure returns to login. Reload preserves the current project detail route and restores the selected worker after reading the current worker list. Independent tab selectors prevent connections to different projects from replacing each other's cookies. An ordinary reload or component teardown closes requests without logging out. New connections keep up to eight sessions for this instance within its cookie-size budget, expiring the oldest retained sessions when necessary; an evicted tab asks to connect again. This bounds cookies left by closed tabs.

After a verified connection, the browser also retains a bounded recovery record in `localStorage`: the latest public binding metadata for each of up to eight projects. If tab metadata is absent, a matching project ID or friendly handle can recover that selector. An existing tab's own selector always takes precedence. Recovery never stores credentials, permissions or private content and never establishes access without the original valid HttpOnly cookie and current server authorization. Missing, evicted, expired or revoked cookies still require login. Signing out removes every recovery record. A terminal access failure removes the matching record without erasing another project's record or a newer same-project session. If durable storage is unavailable, the ordinary per-tab connection still works.

The supported browser uses an origin-wide Web Lock for requests that write the shared sign-in cookie. Sign-in, switch, tab adoption, renewal and sign-out wait for the prior cookie operation; switch keeps the lock through target verification and cleanup. Use HTTPS or loopback in a browser that supports Web Locks. Without it, an existing session can still be read, but the UI will not issue a cookie-changing request. This coordinates the installed UI tabs, not direct REST clients, tabs on other origins or older UI builds. A lost response still leaves an uncertain outcome; the UI verifies the actual session rather than trusting the response attempt.

Selecting **Sign out**, expired or revoked access, an instance mismatch, or leaving the connected project clears the saved binding and cached data and attempts to expire that session's cookie. A transient network failure preserves the binding for an explicit reconnect. The original credential and project grants are checked on reads and live-stream authorization; revocation therefore terminates access before the cookie's expiry. Visible use renews the selected session with a five-minute throttle; quiet/background traffic does not. Reconnect with a credential after actual expiry or terminal authorization failure. The [browser session API](local-api.md#browser-sessions) owns the transport and cookie contract; [session renewal](browser-session-renewal.md) defines activity, lost-response recovery and its proof boundary.

`/` opens the connection form. Published projects and private workspaces share `/projects/{handle}`; project-ID links resolve to that canonical address. Private routes use that project address as their base:

| Route suffix | View |
| --- | --- |
| Base route | Delivery lanes, independently paged workers/open jobs and compact review overview. |
| `/jobs`, `/jobs/{job_id}` | Job management and full job detail. |
| `/workers`, `/workers/{worker_id}` | Worker roster and coordination details. |
| `/inbox`, `/inbox/{conversation_id}` | Selected worker inbox and conversation. |
| `/reviews`, `/reviews/pulls/{number}`, `/reviews/runs/{run_id}` | Stored queue, PR history and run findings. |
| `/map` | Editorial Project page, with an explicitly opened catalogue/archive. |
| `/map/entries/{entry_id}`, `/map/entries/{entry_id}/history/{revision}` | Current entry and immutable captured revision. |
| `/notes`, `/notes/{note_id}`, `/notes/{note_id}/history/{revision}` | Filtered notes/history, note detail and immutable revision. |
| `/settings` | Project appearance controls for sessions with that permission. |

Anonymous routes are `/public/{slug}` and `/public/{slug}/history/{revision}?generation={generation}`. Review drill-down links retain an optional `snapshot` query for historical consistency. Entry and note revision histories open from their detail views; they are not separate history-list routes.

The worker picker and incoming-feed sidebar belong to Inbox and conversation views. Selecting a roster worker opens its inbox; worker changes cancel the previous inbox requests/subscription and clear their cache without changing credentials, assignments or server state. Jobs defaults to Open and All workers, with its own worker/status filters independent of the inbox selection. Delivery and other project-wide pages do not gain that inbox sidebar. Project-scoped read access permits conversation reads within the project, as documented by the API.

Jobs retains the selected status and optional worker filter in its URL. Opening a job and choosing **Back to jobs**, using browser Back/Forward, or reloading preserves those filters. Direct job links without filters return to the default open-jobs view for all workers; inbox actor selection does not filter that list.

Job detail uses one atomic [current job read](job-state.md#default-reads) for the full brief, current progress, remaining checklist/counts and compact pending attached notes. It reuses that initial note page; further pages preserve exact-job scope. An optional audience-facing summary is read separately and does not replace the private brief or publish itself. There is no latest-checkpoint read or separate narrative-update workflow. Progress history loads only after opening it and remains cursor-paged; closing it stops that active view. Evidence references remain escaped plain text rather than executable or automatically opened links.

Native run details include an explicit **Assess captured comparison** panel for the current local review requirements. Opening it reads the [captured-comparison assessment](review-controls.md#captured-comparison-assessment); closing cancels its request, and reopening reads again. Imported history has no assessment control. The panel shows the returned captured target and observation time separately from policy evaluation; it does not verify current GitHub source, CI or merge readiness. Closed panels and ordinary queue reads perform no assessment request.

Job details show the remaining read-only ordered [checklist](job-progress.md) and completion totals from the same job snapshot. Opening the full checklist loads completed items; its history is a further explicit read. Archives load one page only when opened; closing cancels that view and removes it from refresh, and reopening reads current stored data. A separately fetched checklist or summary with a different job revision prompts a refresh without hiding the standing brief. Brief, progress and checklist text use the shared safe Markdown renderer; evidence references remain escaped plain text.

Refresh rereads project appearance and active stored-data queries. There is no timer-based JSON polling, focus-triggered refresh or provider refresh. The project feed invalidates affected jobs, workers, notes, map/reference and current stored review views. Initial attachment and automatic reconnection update the header indicator without inserting an extra notice; a closed feed retains the stale-data notice and explicit reconnect control. It cancels pre-event reads before refetching active views, marks inactive views stale without opening them and coalesces overlapping changes, including a reconnect backlog, into one refresh. Captured historical review snapshots and immutable individual revisions remain fixed. Incoming messages retain their separate worker-scoped feed; each indicator describes its own connection. An expired project replay cursor refreshes current visible project views from a new watermark before replay resumes.

## Live delivery and failures

The browser takes an atomic inbox snapshot and its event cursor, then opens authenticated same-origin fetch SSE. The cursor advances once a valid page is accepted. View refreshes run beside the feed: a failed, slow or oversized view read shows on that view and never disconnects or replays the feed. Changes that arrive during a refresh merge into one follow-up refresh. Committed events invalidate relevant active inbox/conversation reads; transport keepalive comments do not trigger reads or appear as activity.

Ordinary API reads share a five-second budget per operation. Response sizes belong to the service: the browser applies one 16 MiB guard matching the service response ceiling rather than per-view limits. Response validation checks the fields, scope and value types a view needs; fields added by a newer service are ignored and service-owned text limits are not re-checked, so additive service changes do not break an open tab. Response types and their field/type shapes are generated from the service's Go response structs by `make browser-types` (`tools/browsertypes`); `make browser-check` fails when the committed output is stale. `webapp/src/api.ts` adds only what a view needs beyond that: binding to the requested project, worker, job or snapshot, the closed value sets views switch on, page continuity and event-stream order. Counts, revisions, text format, timestamps and other cross-field rules belong to the service and are not re-checked. Stream connection headers have a five-second budget; an established stream stays open with its own cancellation signal. The parser bounds frames to 1 MiB and validates UTF-8, scope, metadata shape and cursor identity. It rejects malformed events rather than exposing arbitrary response text.

After a transient disconnect, the view shows reconnecting and retries stream attachment at capped delays of one, two, four and ten seconds. The last processed cursor survives those attempts in memory. Expired replay requires a fresh snapshot before resubscribing. Access errors terminate delivery and clear the session. A stream with no traffic for 45 seconds is reattached; routine server keepalives keep a healthy idle connection open. Canceling or disconnecting never acknowledges messages.

Project, worker and connection nonce scope query keys. Old-context results cannot populate a new view. Editorial prose uses safe Markdown; other returned text is escaped by React. Raw HTML, external images, inline scripts and unrestricted styles are not executed or loaded. Embedded responses set a same-origin content security policy. Unknown API paths and unavailable assets remain JSON errors rather than receiving application HTML.

## Updates after deployment

Tabs detect changed frontend JavaScript or styles on live-feed reconnect, window focus and return to visibility, then reload their current address when safe. Reading positions, signed-in sessions and selected workers restore through the existing tab-local mechanisms. Backend-only deployments do not reload the frontend.

A small **Update available** control appears while editing, sending or recovering an uncertain action. Finish or clear the draft and resolve pending actions before updating. The control observes the same guard as automatic updates and cannot silently discard that work. Checks are event-driven, bounded and tolerant of temporary deployment failures. The [browser contract](browser.md#frontend-deployment-updates) owns detection, storage and loop-prevention details.

Focused Go and browser checks cover deployment detection, write/draft safety, bounded window retention and replay failures. Actual packaged Chromium checks at 1440px and 390px preserve a signed-in session, selected worker, queue page two, expanded Delivery window and exact reading offset after hash navigation, Back navigation and an automatic build-change reload, with no extra login or JavaScript errors. Separate deployment checks cover stale-index loop suppression and deferred drafts. These synthetic loopback checks do not establish installed rollout behavior or physical-phone lifecycle behavior.

## Build and packaging

The client uses React, TypeScript, React Router’s data router and TanStack Query. Vite builds a client-only application; there is no Node server at runtime. Exact dependency versions and the browser lockfile are committed in `webapp/`.

Install both lockfiles and run the repository checks:

```sh
npm ci --ignore-scripts --no-audit --no-fund
npm --prefix webapp ci --ignore-scripts --no-audit --no-fund
make check build
```

Use Node.js 22.22 or newer for development. `make check` type-checks the app and runs focused API/SSE tests alongside Go race/vet and documentation checks. `make build` (or `make browser-build`) writes the browser build to `internal/webui/assets`, which `fcd` embeds. That output is generated, not committed: only a `.gitkeep` placeholder is tracked, and the build restores it. The [Dockerfile](../Dockerfile) builds the browser from the locked `webapp` sources in a Node stage, so images and deployments never depend on a local build, and CI builds it before checks and native packaging that need it. Renovate webapp updates therefore need no asset regeneration. Source maps and package manifests are not served. Bundled notices are available at `/third-party-licenses.txt`.

A direct `go build ./cmd/fcd` or `go install` without a browser build still compiles; that `fcd` answers browser routes with `503 browser_unavailable` until it is rebuilt after `make browser-build`. The development Vite proxy targets `127.0.0.1:8080`; Vite results do not substitute for embedded-service browser proof.

## Browser coordination views

[Worker and note views](browser-coordination.md) provide explicit pause/focus reads and histories, selected note bodies and immutable revisions. Pending notes appear near the top of worker details, worker inboxes and job details. Scoped Notes history remains reachable even when there are no pending notes; it opens the secondary filtered notes view. These remain read-only and update through scoped project changes or the visible-data refresh; opening a note does not change its status. The owning contract records their separate validation and remaining limits.

## Browser session validation

The session addition passes TypeScript and seventy-five focused browser tests, including cookie-only finite/SSE requests, strict connection/logout response validation, bounded failures, fresh resume after cancellation, corrupt/expired/mismatched storage rejection, transient reconnect retention and removal of stale worker metadata after a failed save. Real SQLite/handler race tests cover read-only sessions derived from read/write/admin credentials, project and tab isolation, expiry, tampering, ambiguous authentication, same-origin checks, public-proxy cookie flags, restart continuity and original credential revocation. Short-heartbeat message-stream tests verify that expiry and revoked grants end delivery and release subscriber capacity. Connect and logout do not change domain records or invoke providers.

These focused checks do not by themselves establish packaged React lifecycle behavior or deployment correctness. Hands-on reload, route/worker restoration, disconnect and remote HTTPS checks must use the packaged service; report their tested source and results with the release rather than treating the earlier browser runs as proof of later session changes.

## Quiet session restoration

Reloading a tab with a saved connection shows a neutral workspace skeleton while the service verifies the existing cookie. The login form is absent during that check, and no private workspace is shown before verification. A temporary connection failure keeps the saved connection and offers **Retry connection** or **Cancel connection**. A terminal authorization failure clears the saved binding and returns to login. Successful restoration reuses the session and selected worker rather than creating another login.

The same binary passed the six cases over installed trusted HTTPS with no domain or provider writes. A fresh backup was independently inspected before the update; installed schema, data, identity, captures and proxy configuration remained unchanged. These checks use controlled 503/401 responses for frontend recovery behavior and viewport emulation, not real elapsed expiry, physical-phone qualification or operational cutover.

## Explicit changes and uncertain results

Sign in with the project credential. A read-only credential gives a view-only connection; a write credential automatically shows send/reply and recipient **Mark seen** and **Acknowledge** controls. Reading alone changes neither state. Administrator-enabled sessions also show **Settings** for the full project presentation. Settings edits use the observed revision and preserve another editor's changes through visible conflicts; they never publish private appearance to the approved public website.

Inbox and conversation headers show known worker names, with exact identities available in tooltips and accessible text. Names reuse the selected worker and the existing project-scoped worker page without additional lookups; an unknown or unloaded worker keeps its ID.

Action controls keep the original key, body and selected worker after an uncertain response. Use the offered exact retry rather than submitting another action. Recovery details stay in this tab's memory; message drafts and keys are not stored in browser storage. Route and worker changes inside the project retain unresolved intents. Leaving the project or disconnecting asks before discarding unresolved work, and reload/close uses the browser's unsaved-work warning. Confirming that discard or closing the process loses the local recovery context; it does not cancel or reverse a committed server action. Completed actions do not require this warning. Permission/recipient refusal leaves readable views available.

## Proof records

Executed proof, QA and validation records for this contract are in [records/browser-guide.md](records/browser-guide.md).
