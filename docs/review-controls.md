# Native Review Evidence Controls

## Boundary

The service exposes retained native CLI and hosted evidence and its decision/fix ledger through project-scoped API, CLI and MCP operations. These controls use the same authorization and private client binding as jobs and messages. They do not start a review, upload a capture or refresh GitHub. Finalizing complete source adjudication automatically queues its compact historical GitHub summary; delivery runs in the background and does not require fixes. See [review summary delivery](review-publication.md). The [execution contract](review-execution.md) owns trusted capture ingestion and provider admission; the [review workspace](review-workspace.md) owns stored browser projections.

The daemon installs the execution/evidence/adjudication and project-policy schemas and registers the local routes. Its default capability set is empty; an explicitly selected private startup catalog enables CLI, hosted or both pipelines described in the execution contract. Adding these controls does not complete native review cutover or change the separately running development executor.

## Explicit reads and stable finding identity

`GET /api/v1/projects/{project_id}/reviews/evidence/{evidence_id}` returns one retained parsed capture with its project, operation/attempt identity, capability fingerprint, channel, exact source anchor, capture checksum/size/timing, outcome, completeness, reviewed paths and findings. All fields use snake_case. It excludes raw stdout/stderr, credentials, operator paths and the duplicate anchor inside the stored ingestion input. This full-detail read is deliberate; ordinary review queue reads do not acquire its finding text.

The channel is explicitly `cli` or `hosted`. Hosted captures additionally expose `hosted` publication metadata: `publication_id`, `provider_attempt_id`, `trigger_comment_id`, `review_ids` and `observed_base_sha`. Each hosted finding has a `source` object containing `source_key`, `fingerprint`, `kind`, `side`, `review_id` and `comment_id`; kinds distinguish `inline`, `outside_diff`, `duplicate` and `additional` source observations. Additional-comment identities are derived from the real attributed review, location and original detail bytes because that provider format has no fingerprint marker; they do not claim a provider inline-comment identity or a verified finding. Standing-summary zero-result evidence instead adds `standing_summary` with `comment_id`, `provider_run_id` and `updated_at`; `publication_id` and `provider_attempt_id` are empty, and `review_ids` and findings are explicit empty arrays. Its real comment identity is retained without inventing a review object. A supported single positive submitted review instead adds `submitted_review` with `provider_run_id` and `acknowledgement_comment_id`, retains its one real GitHub review ID in `review_ids`, and leaves `publication_id` and `provider_attempt_id` empty. It cannot stand in for zero-result or batched evidence. Clients may read a new bounded non-inline provenance label when it retains the same review-bound source key and location contract; service ingestion support remains explicit. These identities describe retained provider evidence, not current review sufficiency. CLI responses omit the hosted objects. Hosted captures do not fabricate a reviewed-file list. Both channels use the same decision, finalization and fix controls below.

Each finding has an immutable, zero-based `finding` index within that evidence record. Select the index returned by the API; do not derive it from a browser row number or an earlier executor's numbering. Evidence IDs use `review_evidence_` followed by 32 lowercase hexadecimal characters. Browser projection run IDs are separate identities and cannot select this ledger.

Retained validation checks immutable structure and binding, rather than comparing historical timestamps with the current wall clock. Clock rollback cannot invalidate evidence or hosted-observation reads, exact capture/observation replay, adjudication, publication, coverage or the retained hosted recovery boundary. A genuinely new capture still rejects a finish time more than five seconds in the future at ingestion; changed replay remains a conflict.

`GET` on the same path plus `/adjudication` returns the current revision, finalized flag, original frozen counts when present and current per-finding decisions/fix references. It does not repeat the source finding text. Both reads require current project read permission, enforce instance binding and perform no domain mutation or provider work. Full responses are bounded to 4 MiB by the typed clients; service-error responses retain their separate 64 KiB limit.

## Guarded writes

Each write requires project write permission, an explicit `Idempotency-Key`, and the current adjudication `expected_revision`. Initial state has revision zero. Successful writes return only `{id,state,revision}` with HTTP 200. Preserve the exact key, request and binding if a response is lost; never generate another key or automatically retry an uncertain mutation.

| Relative POST path | Required JSON fields | Receipt state |
| --- | --- | --- |
| `/decisions` | `expected_revision`, `finding`, `disposition`, `reason` | `adjudicated` |
| `/operational-fixes` | `expected_revision`, `finding`, `expected_digest`, `proof_note` | `operational_fix_recorded` |
| `/fixes` | `expected_revision`, `finding`, `expected_sha`, `fix_sha`, `proof_note` | `fix_recorded` |
| `/corrections` | `expected_revision`, `finding`, `expected_sha`, `reason` | `adjudication_corrected` |
| `/finalization` | `expected_revision` | `finalized` |

Fields are explicit and non-null, including finding zero and an empty `expected_sha` for the first fix reference. Unknown fields and query parameters are rejected. Disposition is `accepted`, `rejected` or `deferred`; [finding routes](review-routes.md) separately create a routed disposition with receiving authority. Replacing an existing routed decision also requires its `expected_route_revision` guard. Reasons and proof notes are bounded to 2048 UTF-8 bytes and follow the ledger's safe-text rules. Commit references are lowercase 40-character SHAs. For a first fix, `expected_sha` is `""` and `fix_sha` names the new fix commit. For a correction, `expected_sha` equals the finding's currently recorded `fix_sha`, while `fix_sha` names its replacement. `expected_sha` is not the current PR head or original reviewed SHA. It guards the current effective fix reference; it does not cause a provider lookup or independently verify that a commit proves the finding fixed.

Operational proof is for verified settings-only or other non-code remediation, never an alternative to supplying the real commit for a code change. The finding stays accepted and the server records `operational_proof` with a SHA-256 digest of the proof note, authenticated actor, and recording time. The digest is a comparison guard, not a commit identity or an independent verification. Use explicit empty `expected_digest` for the first proof, or the retained digest to correct it. It cannot coexist with commit fix fields. Do not include credentials or secret values. Existing routes and code-fix batches retain their commit proof contracts.

Use `fc reviews operational-fix EVIDENCE_ID --key KEY --expect-revision N --finding INDEX --expect-digest= --proof 'Verified operational remediation'` or MCP `review_finding_operational_fix`.

Use `fc reviews correct-fix EVIDENCE_ID --key KEY --expect-revision N --finding INDEX --expect-sha SHA --reason REASON` or MCP `review_finding_correct_fix` to reject a finalized native finding that was accepted and has a recorded commit fix. Read adjudication first for the revision and the current fix SHA. The correction clears the effective fix and records a rejection reason. The private audit retains the previous decision and fix proof. The original capture, frozen counts, and published summary are preserved. Routed findings and operational proof keep their existing controls.

Clients that strictly decode finding responses must be upgraded before recording the first operational proof: older CLI/MCP and browser code cannot faithfully display a fixed finding without a commit. Deploy matching service and browser assets, refresh bound clients, and verify both adjudication and run-detail reads before writing proof. Existing findings without operational proof retain their original wire shape.

Known adjudication guard refusals retain HTTP 409 / `review_conflict` and identify `reason`, `field` and `current_revision`. A `fix_sha_conflict` or `finding_not_accepted` additionally identifies the zero-based `finding`, its `current_fix_sha` and `current_disposition`; `adjudication_revision_conflict` identifies the revision guard. These facts are selected from the authorized current record and exclude proof text and finding narratives. Clients explain the matching guard without suggesting credential changes. A failed atomic batch changes no item; read current state and use a new key for a corrected request. Unknown mutation outcomes still require their exact original key/body.

Finalization requires a settled attempt with eligible retained evidence and a decision for every finding. Eligible evidence is either a complete capture or a [verified partial CLI result](review-execution.md#admission-and-provider-boundaries). It freezes the original source counts, including a valid zero-finding run. Later decision/fix corrections append audit records and retain the original capture and frozen counts. An accepted finding with a fix reference cannot be rejected or deferred silently.

### Deferred findings

`deferred` means the finding is valid but not worth fixing now. Unlike `rejected` (not valid, or far-fetched), it records real work for later. It is a closed decision like a rejection: it carries no fix, never blocks the PR, its review or merge, and is not counted as accepted in source counts or taper. Receiving PRs can defer routed findings the same way with `route-decide`. `GET /api/v1/projects/{project_id}/reviews/deferred` (optional `pull_number`, `limit` 1–100 default 50, `cursor`), CLI `reviews deferred [--pr N]` and MCP `review_deferred_list` page the current deferred findings, newest decision first, across native, Hosted, Subagent and routed decisions; the browser shows them in a collapsed Deferred Findings panel on the review page and each PR page. To collect one, re-decide it as `accepted` and record its fix; it then leaves the list. Finalization establishes source counts; policy sufficiency, fixed findings and merge readiness remain separate facts. Humans perform merges.

An eligible native capture finalizes automatically when its attempt has settled and every retained finding has a decision. The last single decision, batch or route can perform both changes in one revision. An eligible zero-finding capture or a capture already fully decided finalizes when the attempt settles. The transaction freezes the source counts and queues the checkpoint once, including when accepted findings still await fixes.

## Agent attention for pending fixes

Because finalization does not wait for fixes, and a review with undecided findings never finalizes, the results agents already wait on also name the PR's own accepted findings that have neither a fix SHA nor an operational proof, and its own findings with no decision yet. A client sending `X-FC-Own-Pending-Fixes: 1` receives `own_pending_fixes` (the exact count across the current attempt of each of the PR's review operations) and `own_pending_fix_items` (at most five `{evidence_id, finding}` handles) on each CI-watch target and on a single-PR review watch. A client sending `X-FC-Own-Undecided-Findings: 1` likewise receives `own_undecided_findings` and `own_undecided_finding_items` for findings still `unadjudicated`, including every captured finding of retained evidence with no adjudication record yet. Each pair is omitted when zero, unknown or not requested. The read happens after the wait finishes, is best effort, and never changes the CI verdict, wake conditions, finalization or counts. Bound CLI and MCP clients send both headers and add `own_pending_fixes_action` and `own_undecided_findings_action`, which name the handles and the fix or decision controls. Findings routed to the PR from elsewhere are reported separately as [incoming routes](review-routes.md#agent-attention).

Use explicit finalization for an older completed result whose decisions were recorded before automatic finalization. For an already-finalized result it returns a `finalized` receipt at the guarded current revision and retains the original counts and publication. Requests with a stale revision still conflict.

A completed capture can retain provider-reported file coverage limitations. Read those limitations in the run summary or expanded history; they do not alter adjudicated findings, earned rounds or taper. The [provider observation boundary](provider-observations.md) owns source recognition.

## Browser consistency

When a native run has already been published to the stored review workspace, a decision, fix reference or finalization updates its browser projection in the same transaction as the authoritative ledger, audit, event and receipt. A failed projection leaves all of them unchanged. Native publication and corrections must fit the encoded 4 MiB run-detail response budget, including JSON escaping and its final newline. An oversized result returns `workspace_capacity` before commit; captured finding text and retained evidence/history are never truncated. Coverage-warning display follows the bounded native projection in the [review workspace](review-workspace.md). Shorter decision or proof text can fit without replacing captured evidence. The browser shows the new observation on refresh; these controls do not make provider requests.

The native run's original source identity and zero-based finding indexes bind that update. It preserves captured finding text, historical snapshots, imported runs, merged queue history and current PR facts. Finalized source counts remain the original counts even when a later audited correction changes an effective decision or fix. Updating a decision does not claim a fresh provider observation for other PRs.

Evidence without an initial native workspace publication remains usable through the ledger controls. A decision does not invent a browser run or convert imported historical evidence into native execution. The optional configured CLI and hosted drivers perform trusted initial publication from retained evidence, as described in the [execution contract](review-execution.md#evidence-and-the-native-workspace); real CodeRabbit execution through those drivers and operational cutover remain unproven.

## Atomic selected-finding batches

`POST /api/v1/projects/{project_id}/reviews/evidence/{evidence_id}/decisions/batch` and `/fixes/batch` apply one explicitly selected batch under project write authority. Each request has one `expected_revision`, one `Idempotency-Key`, and an `items` array containing 1–100 unique zero-based finding indexes. Unselected findings are unchanged. The complete strict JSON request is bounded to 2 MiB, including escaping; unknown fields, duplicate keys, null required fields and duplicate selected indexes are refused.

A decision item contains explicit `finding`, `disposition` (`accepted`, `rejected` or `deferred`) and nonblank `reason` of at most 2048 UTF-8 bytes. Optional `expected_route_revision` has the same semantics as a single decision: correcting a routed source finding requires its current route revision and cannot supersede a route that already has receiving fix proof. This endpoint does not create routes or exercise receiving-PR decision authority. A fix item contains explicit `finding`, `expected_sha`, `fix_sha` and nonblank `proof_note` of at most 2048 UTF-8 bytes. `expected_sha` is required even when empty; it asserts the currently recorded source fix. The finding must already be accepted. Receiving fixes continue to use the receiving-route controls.

Fix commits require the full 40-character lowercase hexadecimal SHA. The CLI and MCP identify malformed `fix_sha` or nonempty `expected_sha` before reading credentials or contacting the service; batch diagnostics include the zero-based item path, such as `items[1].fix_sha`. Diagnostics do not echo the submitted commit or private proof text. An empty expected SHA remains a valid explicit assertion that no fix is recorded.

All items share one transaction, one adjudication revision, one audit history record and one compact receipt. Browser projection, route supersession, source policy facts, events and the receipt commit together. A bad later entry, stale adjudication/route/SHA guard, changed authorization or projection/event failure leaves no partial batch. Successful decision receipts are `{id,state:"adjudicated_batch",revision}`; fix receipts use `state:"fixes_recorded_batch"`. Audit history records the complete explicit selected input with finding index `-1`, rather than producing a separate adjudication revision for each item. Route supersession retains its own existing route history within the same transaction.

Batch actions preserve immutable captures and previously frozen counts. A decision batch can finalize a newly completed source when it settles the last undecided finding. Later corrections preserve frozen source counts as single actions do. Exact-key replay returns the original compact receipt under current authorization, including after later revisions; changed input under that key conflicts. A lost mutation response requires recovery with that same batch and key. Neither the service nor clients automatically split, retry, infer decisions, supply a shared default reason or accept all findings.

The bound CLI reads a private regular UTF-8 file and validates the complete request before loading its connection or contacting the service:

```sh
fc reviews decide-batch EVIDENCE_ID --file /private/decisions.json --key DECISION_KEY
fc reviews fix-batch EVIDENCE_ID --file /private/fixes.json --key FIX_KEY
```

The decision file is, for example, `{"expected_revision":0,"items":[{"finding":0,"disposition":"accepted","reason":"Verified against source and focused proof."},{"finding":2,"disposition":"rejected","reason":"The stated precondition cannot occur."}]}`. A fix file contains the same envelope with explicit fix items, such as `{"finding":0,"expected_sha":"","fix_sha":"0123456789abcdef0123456789abcdef01234567","proof_note":"Focused test and immutable source reference."}`. Use actual returned revision/index values and a verified fix commit. The adapters emit only the one receipt.

MCP exposes `review_findings_decide` and `review_findings_fix` with `evidence_id`, `idempotency_key`, `expected_revision` and the corresponding explicit bounded `items` array. Argument validation runs before credentials/network work. These tools retain the existing five-second command budget and unknown-outcome recovery rules. Single-finding controls remain available and use the same action validation and transaction-level guards.

## Explicit project policy

`GET /api/v1/projects/{project_id}/reviews/policy` requires project read permission and returns `{project_id,revision,actor_id,recorded_at,policy}`. An unconfigured policy returns `reviews_policy_unconfigured` with HTTP 409; absence never means that review requirements passed.

`POST` to that path requires project write permission, an explicit idempotency key and three non-null JSON fields: `expected_revision`, `required_channels` and `max_review_files`. Initial revision is zero. Required channels are an explicit nonempty unique subset of `cli` and `hosted`. `max_review_files` is zero for no additional project ceiling, or 1–100000 for a project ceiling. It neither asserts a provider's actual limit nor bypasses one. Unknown fields and query parameters are rejected.

Successful configuration returns `{id,state:"policy_configured",revision}` with HTTP 200. Changes retain immutable actor-attributed revisions and a compact event; same-key recovery and stale-revision rejection follow the other guarded writes. New review requests bind the current policy revision without adding a per-call policy flag. Paused channels refuse new requests. Before preparation and admission, a missing, changed, unbound or paused policy holds the original work rather than silently adopting another revision. The final local action guard repeats those checks with current actor, configuration, capability and reservation binding. Exact request-key replay retains its original receipt after policy changes. The concrete drivers check the project file ceiling against their fresh source/file facts. Policy configuration has no CLI/MCP tools; the captured-comparison assessment below is a separate read.

## Captured comparison assessment

`GET /api/v1/projects/{project_id}/reviews/evidence/{evidence_id}/policy` applies current project requirements to the immutable comparison captured by that native evidence record. It accepts no query parameters or caller-supplied source facts. Its compact response contains `project_id`, `evidence_id`, the retained `anchor`, `source:"captured_comparison"`, `policy_revision`, `evaluated_at`, `state` and per-required-channel `{channel,covered,pending}` results. It excludes source findings and raw captures and fits a 16 KiB client response budget.

The service authorizes the project, validates retained native evidence and its original admitted identity, and evaluates current policy and its required channels in one bounded database snapshot. `sufficient` requires complete, finalized native completion with no pending native obligations across any retained head in each required channel. Pending incoming routes hold policy independently of the required-channel selection. Later candidate, base, parent or history movement does not erase earned completion or require another round; the [review contract](reviews.md#pr-and-channel-completion) owns that boundary. Explicit round requirements and stops still apply. [Finding routes](review-routes.md) own the optional incoming count, capacity and reason fields. `held` reports unsatisfied requirements. Absent policy returns `unconfigured`, revision zero and an empty channel list; missing requirements cannot pass vacuously. Merely enabling another channel does not make it required, and pausing execution does not erase existing evidence. Effective decisions and fix references govern obligations while original finalized counts remain unchanged.

The returned anchor identifies the historical comparison actually captured; the result evaluates current PR/channel requirements using earned native completion, required-channel obligations and independent incoming-route holds. It does not relabel that capture as a review of later code, refresh source, establish that the captured comparison remains current on GitHub, assess required CI or unresolved provider threads, or declare merge readiness. Repeated reads can reflect later policy or finding corrections without rewriting the capture. Reads perform no mutation or provider work.

## Bound CLI and MCP

The CLI uses its selected private profile without project or worker flags on each operation:

```sh
fc reviews evidence EVIDENCE_ID
fc reviews adjudication EVIDENCE_ID
fc reviews assess EVIDENCE_ID
fc reviews decide EVIDENCE_ID --key DECISION_KEY --expect-revision 0 --finding 0 --disposition accepted --reason 'Verified against the current source.'
fc reviews fix EVIDENCE_ID --key FIX_KEY --expect-revision REVISION --finding 0 --expect-sha= --fix-sha COMMIT_SHA --proof 'Focused runtime proof and source reference.'
```

Replace the uppercase placeholders with returned identities and the verified commit. The service finalizes source decisions when the completed review has no undecided findings. Recording fixes later preserves the original summary. Read the current revision before recording fix proof.

`reviews evidence --help` and `reviews adjudication --help` explain these reads locally without loading profiles or contacting the service. Native evidence IDs are `review_evidence_` followed by exactly 32 lowercase hexadecimal characters; use the complete ID returned by the original operation. Invalid evidence IDs receive format-specific guidance, without echoing the submitted value.

MCP exposes the read-only `review_policy_assess` tool with `evidence_id`, plus `review_evidence_read`, `review_adjudication_read`, `review_finding_decide`, `review_finding_fix` and `review_source_finalize`. Mutations require the corresponding fields above plus `evidence_id` and `idempotency_key`. Tool schemas describe the zero-based finding index and field bounds. The adapter validates arguments before opening credentials or making a request and retains one five-second command budget. Exact repeats have the same keyed effect; neither adapter retries automatically or selects another project.

These tools record local review evidence. Project instructions and the optional [agent workflow](agent-workflow.md) decide when workers should review, update jobs or hand off.

## Validation boundary

Focused public-handler, typed-client, CLI and actual stdio MCP checks must cover project/read-write isolation, instance mismatch, strict fields, exact keyed replay, stale revisions, guarded fix corrections, retained source counts and bounded failures. Policy handlers also cover administrator authority, explicit empty arrays/zero, immutable revisions and the unconfigured state. Integration checks must verify atomic ledger/projection rollback and retained history. Packaged-service checks must verify daemon registration and actual browser refresh before claiming executable projection consistency. Passing the ledger controls alone does not establish provider dispatch, admission, hosted recovery or native cutover. The execution contract records the separate configured-driver publication proof and remaining live CodeRabbit limits.

## Retained empty collections

A retained zero-finding adjudication is returned as an empty array even if its stored JSON uses `null`. Normalization happens in the ledger read view, does not rewrite stored evidence or history, and applies equally to the API, typed client and local consumers. Focused handler and direct-read tests prove the accepted zero state remains readable without durable writes.

Project-wide channel pauses are removed. Use the single execution pause to stop all review requests, or per-PR channel closure/limits for deliberate local controls. Upgrade retains original policy/configuration history, appends a current policy without channel pauses, and conservatively converts any existing channel stop into the single project execution pause. Historical retained selections still validate their original policy; old records are not rewritten.

## Proof records

Executed proof, QA and validation records for this contract are in [records/review-controls.md](records/review-controls.md).
