# Browser Coordination Views

## Implementation status

The [Delivery and Project website](browser-experience.md) defines the selected overview redesign. Delivery restores worker lanes with assigned jobs and a project-wide review queue; these contextual detail views remain secondary navigation.

Contextual pending panels replace primary Notes navigation. Focused browser tests cover pending-only scope, cancellation and safe previews; actual packaged Chromium exercises the panels and explicit resolution. The historical checkpoints below cover the preceding catalogue and detail routes.

Read-only browser views over the existing [notes](notes.md), [worker pause](worker-pause.md) and [primary-job focus](worker-focus.md) contracts are implemented. TypeScript, focused client/component tests, actual packaged-browser proof and full integrated validation pass at the checkpoints below. This slice changes no domain state, assignment, message handling or provider behavior. Those historical proof checkpoints do not establish operational cutover; current operational authority is recorded in [development runtime](delivery.md#development-runtime).

## Explicit reads

An explicit worker-details route loads that worker's identity, current pause and current primary-job reference in the connected project. It displays pause and its literal reason as an explicit coordination choice, never inferred presence. Primary focus links to the selected job without loading its brief automatically. Default unpaused and absent-focus states remain clear. Worker lists gain a separate details link without changing their existing inbox selection or adding pause/focus requests per listed worker. Pause and primary-job histories load only when opened, one newest-first page at a time.

Anyone with project write access can rename a worker from its details page. The [scoped rename operation](local-api.md#project-and-worker-setup) preserves the worker’s identity and linked work.

Pending notes appear near the top of their job details, worker details and selected worker inbox, below identity and before the main content. These contextual panels show only that entity’s pending notes, five previews per explicit page. Job details reuse the initial note page embedded in the atomic job read; later pages use the same exact-job selection and cursor. A worker panel selects notes attached directly to that worker; it does not pull notes from assigned jobs. A note attached to both a worker and a job appears in both contexts. Reading never resolves a note. Consumed or dismissed notes leave the pending panel and remain available through its secondary notes/history link. Settled empty panels disappear while a quiet scoped Notes history link remains reachable; archives are read only when explicitly opened. Loading and failed reads never claim there are no notes.

Notes have no primary navigation tab. The secondary notes browser retains project-scoped searches, note details and immutable history. An explicit job selects all notes attached to it, regardless of note worker target or current assignment; worker and assignment filters apply only without a job selection. Phase, kind and status narrow either selection. Optional assigned-jobs expansion requires a worker selector and broadens only worker discovery. Filter changes reset pagination. Notes do not imply ownership through assignment and never become inbox messages or standing instructions.

The secondary `notes` heading uses the project presentation record. Adding this view introduces no separate branding configuration or translation system.

Secondary catalogue pages show twenty compact previews with explicit truncation and next/previous navigation; they never expand full bodies or archives automatically. Selected note pages display the exact current body, all scope selectors, kind/status and dismissal reason. An opened history shows compact attributed rows; selecting one revision fetches its immutable full content with a historical label and a link to current state. Opening or refreshing a note never consumes or dismisses it.

Every query binds the existing connection nonce, instance and project, plus the selected resource and effective filters. Resource or filter changes remount their paging state. Old connection work is cancelled and cannot populate a new project's view. Responses must validate identities, required fields, known enums, safe revisions (positive for notes and history entries; zero allowed only for default current pause/focus state), bounded text/previews and paging before rendering. Unknown, malformed and foreign results fail visibly. Full note bodies and reasons use the shared safe Markdown renderer; previews remain escaped text. Raw HTML and external images are disabled, and rendered text supplies no execution authority.

Worker and note reads use the existing finite cancellation and response budgets. No automatic provider refresh, JSON polling, note consumption or new live feed is added. Existing message and project metadata feeds retain their narrow scopes; these views update through the explicit visible-data refresh and scoped project changes. Inactive histories and other worker details are not fetched. The existing project theme, typography and responsive components remain the default.

## Proof boundary

Focused browser-client tests must cover route/filter encoding and local validation before fetch, strict current/compact/history/full-revision parsing, malformed or foreign facts, escaped text and independent focus/pause revisions. Component tests cover literal current versus historical rendering, truncation and scope labels. Actual packaged Chromium proof must exercise read-only connection, deliberate paging/history selection, worker/job deep links, explicit refresh after controlled mutations, reload and project switching, narrow-screen bounds and unchanged domain/message state. Record failures honestly; simulation tests do not establish React lifecycle, real cookies or visual acceptance.

## Proof records

Executed proof, QA and validation records for this contract are in [records/browser-coordination.md](records/browser-coordination.md).
