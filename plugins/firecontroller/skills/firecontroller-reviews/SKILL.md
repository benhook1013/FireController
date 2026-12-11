---
name: firecontroller-reviews
description: Use an existing FireController connection to enroll or inspect PRs, run authorized reviews, adjudicate findings and retain fix evidence. Use for FireController review work; ordinary jobs/messages use firecontroller-use and installation uses firecontroller-onboard.
---

# FireController review tools

Use the supplied worker-bound connection and the project's existing authorization, review settings and workflow. Read [native review operations](references/operations.md) when entering review work or recovering missing operational context. It covers queue add/move, compact inspection, durable operation waits, finding batches, finalization, allowance holds and independent Subagent results.

For stalled, failed or held work, read [operational recovery](references/recovery.md) before declaring the task blocked. It distinguishes original-operation collection, release-matched recovery of a released Hosted result, a fresh authorized request and the narrow order/file overrides. When asked to recover the original result, verify its immutable evidence and supported same-attempt route before spending another round; a fresh review is not that repair.

For project-wide hourly Hosted/CLI activity, use `reviews activity` / `review_activity_read`; no per-PR aggregation is needed. See [activity coverage](references/docs/review-activity.md) when interpreting totals or undated history.

For newly created automatic requests or project/PR/channel activity without a known operation ID, use `reviews watch` / `wait_for_reviews`; load [quiet review activity watch](references/docs/review-operations.md#quiet-review-activity-watch) for initial snapshot, separate event cursor and host-delivery limits.

A PR is not done while its own findings are undecided or accepted without a fix, or findings routed to it from other PRs are open; a finalized review does not mean its fixes are in. `ci-wait` / `wait_for_ci` and single-PR `reviews watch` / `wait_for_reviews` report them as `own_undecided_findings`, `own_pending_fixes` and `incoming_routes_pending`, each with a matching `_action` line. Automated reviewers flag eagerly; fix what could realistically cause harm, keep fixes proportional, and follow the project's own fix policy (e.g. AGENTS.md). Give every decision a reason. A valid finding not worth fixing now is `deferred`, not `rejected` (reserved for invalid or far-fetched findings): deferred is closed, never blocks the PR, and `reviews deferred` / `review_deferred_list` collects them later. Decide own findings with `reviews decide` / `review_finding_decide` and record their fixes with `reviews fix` / `review_finding_fix`; decide routes with `reviews route-decide` / `review_route_decide` and record their fixes with `reviews route-fix` / `review_route_fix`.

For optional automatic Hosted scheduling or pausing new reviews on a PR, load [scheduling controls](references/docs/review-scheduling.md). These are explicit project/PR controls, separate from ordinary requests and worker pauses.

This skill describes existing tool mechanics. It does not select project priorities, pipeline depth, merge authority or new review-train strategy. Those remain in the human's instructions and project workflow. Tool availability never authorizes a review request, allowance query, new grant or pause change. A project instruction to defer reviews remains in force.

Keep the original request/key and comparison identity after an unknown outcome. A posted trigger is not proof of execution, and a pending receipt is not completion. Use retained evidence and supported waits instead of duplicating provider actions or narrating repeated status reads. Finding decisions and fix references have distinct meanings; finalized counts remain attached to their original review.

Read large evidence in pages: `review_evidence_read` with `finding_from`/`finding_limit` and `compact: true` keeps each result under host tool-output limits, while the default read stays the full stored text. To hand findings to helpers or scripts, write them to a file (for example `fc reviews evidence EVIDENCE_ID > file`) instead of retyping finding text.

For exact argument schemas, prefer discovered MCP tools or local operation help. Matching-release [execution](references/docs/review-execution.md), [evidence controls](references/docs/review-controls.md), [round controls](references/docs/review-round-controls.md) and [Subagent reviews](references/docs/subagent-reviews.md) own the contracts. Do not load all of them for an ordinary operation. Reuse relevant guidance already in context; reread only when missing or when the selected operation needs another reference.

Ordinary explicit PR work automatically follows review-ready and PR merge/close inbox notices. Use a review-ready notice’s original evidence handle (the listed `attention.evidence_id`, never an ID copied from a cut preview) to inspect the result; it does not mean adjudication or fixes are complete. For deliberate follow/unfollow preferences, read [PR inbox notifications](references/docs/review-notifications.md); preferences belong only to the bound worker and an explicit mute survives later work. Notifications grant no ownership or permission to merge.

## Stack updates

After a review fix, push only the PR you changed. Leave descendants on the recorded `parent_moved` hold rather than rebasing or pushing them after each fix. Restack the needed descendants once, as one batch, when the next PR is due for merge or its review requires the parent change. Each PR must pass required CI on its own new head before handoff. This avoids rerunning full CI across the stack after every fix.
