# Legacy controller adoption

## Implementation status

The offline legacy migration utility and its source converter were removed on 12 Dec 2026 after the one installation finished adopting. The native preview/apply paths below remain, because adopted records and open obligations are live data. Native administrator preview/apply and the bound CLI preserve private source provenance and subsequent native edits or message handling. [Operational review adoption](review-round-controls.md#prepared-operational-adoption) carries remaining limits and original taper state separately from native captured credit. The offline source-helper adapter accepts an explicitly supplied canonical effective-history frame. A separate optional source-owner acquisition command binds sealed source state and captures, audits canonical obligations and confines Git proof writes to an owned scratch clone; neither command establishes a durable source-writer fence. Focused SQLite/HTTP/client and backup proof is recorded at the owners; the combined packaged conversion/application results and their source checkpoints are recorded in the [executed adoption proof](records/legacy-adoption.md#executed-message-and-operational-adoption-proof). Notes, updates, checklists and full prior job histories remain outside the selected path. Prepared review and project-map imports retain their separate guarded application paths. Native backup restore/schema upgrade does not convert a legacy controller. A selected paused-source hosted load has qualified coordination and project content, completed display history, a complete source-owner carried frame, native controls/holds and distinct authenticated worker bindings. Full-data recovery and worker resume remain separate cutover boundaries.

## Selected job snapshot import

The version-one prepared batch contains `version`, positive `repository_id`, explicit `expected_revision`, a stable `source` namespace, sealed `source_sha256` and one to twenty-five `jobs`. Each job contains an opaque unique `source_key`, original `source_revision`, title/brief/status, an explicitly mapped native `worker_id`, original creation/update timestamps and selected checkpoints. There are at most one hundred checkpoints per batch, and the complete normalized apply wrapper fits 256 KiB. Ordinary native text/byte/time constraints apply; a source document that needs summarizing or editing is refused rather than silently rewritten.

This format imports an explicitly selected current job snapshot as native revision 1. Original source revision remains in provenance; this is not a reconstruction of every prior native revision. Selected checkpoints retain their source keys, original text, timestamp and input order. Their native `job_revision` is 1, the selected imported snapshot. A source without recorded checkpoint authors uses the reserved `imported-history` attribution with no actor worker, explicitly meaning unavailable original attribution. It does not guess authors from current assignment. Original named source pointer JSON is retained as inert evidence text when it fits native limits.

`GET /api/v1/projects/{project_id}/coordination/imports` returns the compact current import revision, initially 0. Administrator `POST .../coordination/imports/preview` accepts the prepared batch and returns selected/new/unchanged counts with payload and preview fingerprints. `POST .../coordination/imports/apply` accepts `{preview_sha256,batch}` and an explicit idempotency key. All require current administrator authority and explicit importing-worker context. Preview binds content, instance, project, principal and worker. New apply rechecks repository identity, import revision, worker references and source mappings in the ordinary two-second transaction. It calls no provider.

Stable source identities produce project-bound native job/checkpoint IDs. Source mappings, normalized originals, sealed source digest, original source revision and import actor/time remain private durable provenance. Existing mappings accept identical source items without overwriting later native edits; conflicting items refuse. Same-key exact replay returns the original compact receipt before checking a newer import revision, with current authorization still required. A new-key unchanged import records a receipt without advancing import revision, duplicating records or emitting another event. A changed import commits native records, provenance, revision, receipt and one compact `coordination.imported` metadata event atomically. Active job, inbox and conversation views refresh; historical message-delivery events are never replayed.

The bound administrator commands are:

```sh
fc import state
fc import preview --file /private/import/jobs.json
fc import apply --file /private/import/jobs.json --preview SHA256 --key selected-import-key
```

The CLI checks strict bounded private input before credentials or service access and uses the ordinary five-second client budget. Keep the exact file, fingerprint, key and binding for uncertain-output recovery. These setup operations do not add worker MCP mutation tools or make imported source history native review coverage.

## Selected message import

The existing version-one prepared coordination batch accepts up to one hundred selected messages, optionally alongside twenty-five jobs and one hundred checkpoints, within the same 256 KiB apply budget. Message-only batches contain `jobs: []`. Each message retains its stable source key, original body and creation/handling timestamps, explicit mapped sender/recipient and optional reply source key. Native recipient flags reflect the original known handling state; original handling times remain in private provenance. No author, receipt or acknowledgement is inferred.

A reply parent must be in the selected batch or have an existing retained mapping in the same source namespace. The service resolves bounded selected graphs independently of input order and refuses missing, cyclic, foreign or mismatched participant relationships. Stable project/source identities create native messages and conversations. Preview performs no writes; apply commits jobs/messages, original provenance, revision, receipt and one compact import metadata event together. It emits no historical send, delivery or handling events. Imported pending messages remain visible in deliberate inbox/context reads.

Exact replay preserves the original receipt. A new unchanged batch does not duplicate messages or undo subsequent native acknowledgement. Snapshot validation checks immutable originals and the monotone recipient-state path; inactive restore preserves both original source facts and later native handling. The optional `prepare-messages` converter requires explicit selected IDs, worker mappings and an archive policy for source job/PR annotations unsupported by native message associations. It neither chooses a backlog nor truncates text. Unmapped authors and dependencies refuse; an unknown original author requires its own explicit destination worker mapping.

## Selected completed review history

The optional source-specific `prepare_source_reviews.py` prepares explicitly selected completed, finalized review runs and their known findings from a sealed export. It produces a bounded [additive review transfer](review-import.md#additive-mixed-producer-transfer), independently of effective round-control preparation. A canonical policy frame is not a display-history export: it does not contain finding text, individual decisions or fix proof.

The operator supplies the trusted source package, sealed snapshot, explicit run IDs and offline PR metadata. Loading that package executes trusted source code; the converter never discovers an installation, contacts GitHub or uses credentials. The declared repository identity and PR metadata are operator-supplied facts bound into private provenance, rather than newly verified provider observations. Native preview checks the destination identity and retained metadata before application.

Selected runs retain their source identities, channel, reviewer, scope, genuine completion times and known finding text. Where the source retains original finalized counts, those remain distinct from later effective count corrections. Otherwise the converter preserves canonical exported counts and records that original finalization counts are unavailable; it does not reconstruct them from decision times. Effective source decisions and supported fixes retain their original actors, reasons, times and proof; private provenance preserves correction details. Where later corrections differ from original counts, a coverage note makes that distinction visible without rewriting either fact. Missing or unrepresentable selected facts refuse preparation rather than being shortened or invented. A run declares complete finding coverage only when the retained findings match its exported count. Every transferred PR declares partial coverage.

Attempts, raw captures and receiving-route ledger history stay in the private source archive. They are not required to display the selected runs and findings, and the omissions remain explicit. This import creates neither native captured review credit nor current control settings, and does not resolve old obligations. Effective controls still use their separate settled source-owner acquisition and adoption path. Imported text remains inert data.

The destination's ordinary administrator transfer preview/apply remains the authority for admissibility and conflict handling.

## Proof records

Executed proof, QA and validation records for this contract are in [records/legacy-adoption.md](records/legacy-adoption.md).
