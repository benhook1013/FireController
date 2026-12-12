# Behaviour Register

**In short:** behaviours Ben decided, each pinned to the test that protects it. A change that breaks or removes one of these tests, or the behaviour it pins, needs Ben's OK first. Name the entry when asking.

This is a lighter cousin of FireMUD's ADRs: one short entry per decided behaviour, no review metadata. [Design decisions](decisions.md) records architecture; this page records product behaviour that agents have broken or removed before. The owning design document still holds the full contract.

## How to add an entry

Add an entry when Ben decides how something should behave. Keep it to: what the rule is, why, the origin commit, and the test that pins it. If no test pins it, write `Gap` and say what is unpinned; do not write a large test just to fill the field. Retire an entry only with Ben's OK, and say which commit replaced it.

## Entries

### B01 Hosted reply wait backs off, then re-asks once

- **Rule:** when a CodeRabbit allowance query gets no reply in time, the lane holds `hosted_allowance_reply_pending` and rechecks without reposting on a 2, 5, 10, 20, 30 minute backoff (the last step repeats, and no check passes the wait's end). The first wait lasts 10 minutes; a silent query is then re-asked once and the re-ask waits 30 minutes. Holds older than 2 hours are not picked up. Only a reply attributed to the waiting query files one replacement request; a stated cooldown defers it; a chain is capped at 3. A chain that ends without a replacement reminds the PR's owner (B02).
- **Why:** CodeRabbit answers late under load. Without the wait a lane stalls forever; without the backoff and cap it reposts queries in a loop.
- **Origin:** 11b39a9f (3 Dec 2026), wrongly removed in c291fe4c, restored in e97163c2 (11 Dec 2026).
- **Pinned by:** `internal/reviewexec/hosted_reply_wait_schedule_test.go`: `TestHostedReplyWaitScheduleIsBensDesign` (steps, 2 hour window, chain cap, 10 and 30 minute waits by value); `internal/reviewruntime/hosted_reply_wait_test.go`: `TestHostedReplyWaitRechecksWithoutRepostAndFilesOneReplacement`, `TestHostedReplyWaitEndsOnHeadChangeDeadlineAndAbandon`, `TestHostedReplyWaitHonoursStatedCooldown`, `TestHostedReplyWaitIgnoresReplyAfterNewerCommand`.

### B02 Blocked work reminds its owner: at once, 1 hour, then every 4 hours

- **Rule:** a review lane blocked on a PR (an owned condition) sends its owner a notice when it opens, a reminder an hour later, then one every four hours. It never escalates to the operator and never turns critical. It clears silently.
- **Why:** the owner is the one who can unblock it; operator escalation of agent work waits was noise.
- **Origin:** 9c903ab6 (9 Dec 2026); 24 hour escalation removed in a375cfd0 (11 Dec 2026).
- **Pinned by:** `internal/instancehealth/instancehealth_test.go`: `TestBlockedReviewRemindsOnlyTheOwner`.

### B03 The health banner shows real faults only

- **Rule:** the health list, banner and phone pushes show real faults. Agent work waits (owned conditions) stay off them. The one exception is an opt-in, non-critical "stuck work" line for an owned wait on a front-of-queue PR that has had at least 3 reminders.
- **Why:** a banner full of normal waits hides the faults that need Ben.
- **Origin:** a375cfd0 (11 Dec 2026).
- **Pinned by:** `internal/instancehealth/instancehealth_test.go`: `TestFaultStopAlertsOnlyForRealFaults`, `TestBlockedReviewRemindsOnlyTheOwner`; `webapp/src/health-banner.test.tsx`: "shows front-of-queue stuck work as its own non-critical line, without health issues".

### B04 A stack is a queue; the merge gate judges only its front PR

- **Rule:** stacked PRs merge one at a time from the front. The merge gate judges each queue's front PR on its own, not the stack as a whole.
- **Why:** Ben merges slices one at a time; judging the whole stack blocked the front PR on work behind it.
- **Origin:** 2aff5903 (11 Dec 2026).
- **Pinned by:** `internal/mergegate/gate_test.go`: `TestMergeGateJudgesOnlyTheFrontPROnItsOwn`, `TestMergeGateHoldsFrontReviewThreadsAndUnqueued`.

### B05 GUI times are relative

- **Rule:** ordinary timestamps in the website show relative ages ("5m ago", "Requested 3m"), never clock times; the precise time is on hover or in source details. Raw kinds, IDs and timestamps stay out of the banner.
- **Why:** a relative age answers "how long has this been waiting" at a glance, in any time zone.
- **Origin:** 70b0f57c (19 Oct 2026, shared `relativeAge`); banner and issue text b8bb19a6 (6 Dec 2026). Contract: [browser experience](browser-experience.md).
- **Pinned by:** `webapp/src/relative-time.test.tsx`: "distinguishes unknown, future, recent and older dates"; `webapp/src/health-banner.test.tsx`: "shows plain labels and relative times, never raw kinds, IDs or timestamps".
- **Gap:** no test checks that other pages (queue cards, lanes, jobs) use relative ages rather than clock times.

### B06 "More" review rounds count beyond pending work

- **Rule:** granting N more Hosted or CLI rounds allows N reviews after every round already taken, including work still queued, running or awaiting adjudication. A minimum of 0 requires nothing more.
- **Why:** that is how people and agents read "more"; the old rule silently swallowed a round into pending work.
- **Origin:** 1e3dc90f (11 Dec 2026).
- **Pinned by:** `internal/reviewexec/round_cumulative_test.go`: `TestRoundCumulativeOneMoreIsBeyondUnfinalizedWork`, `TestRoundCumulativeGrantCountsBeyondPendingAndOriginalKeyReplay`.

### B07 Every unfinished review attempt keeps a pill

- **Rule:** a lane shows a pill for every unfinished attempt, even without a lane hold or with the round closed.
- **Why:** an attempt that vanished from the lane looked finished when it was not.
- **Origin:** 91732d28 (1 Dec 2026).
- **Pinned by:** `webapp/src/review-three-line-pill.test.tsx`: "keeps a pill for every unfinished attempt, even without a lane hold or with the round closed".

### B08 An unreadable CodeRabbit review is shown raw, never read by AI

- **Rule:** when the parser can't read a finished Hosted review, the controller keeps CodeRabbit's raw comments with PR, round, file and line and shows them as "couldn't read" in the tool (`review_hosted_unread_read`, `reviews hosted-unread`) and on the PR page, for the review agent to record by hand. No AI or API key runs in the controller. Each case also becomes a parser fix with a test.
- **Why:** an unread review used to hold its lane with nothing a person or agent could act on.
- **Origin:** b8f35df7 (11 Dec 2026).
- **Pinned by:** `internal/reviewexec/hosted_unread_comments_test.go`: `TestReadUnreadHostedShowsTheRawReview`; `internal/reviewruntime/hosted_unread_comments_test.go`.

### B09 Every controller fault carries a plain-lookup triage bundle

- **Rule:** a `controller_fault` report shows, on its health issue and in its alert, GitHub's and CodeRabbit's last answers for that PR, deploys in the last 24 hours, the same fault earlier this week, matching log lines and a one-line likely cause. Plain lookups only, no AI.
- **Why:** each fault otherwise started with the same manual digging.
- **Origin:** e2ffc953 (11 Dec 2026).
- **Pinned by:** `internal/instancehealth/instancehealth_test.go`: `TestControllerFaultReachesOperatorsFromAnyProject`.

### B10 Auto-restack is silent unless a conflict blocks review

- **Rule:** every queued PR whose parent moved or merged is restacked, parents first, while it still owes a review or a PR owing a review waits behind it. Stacked PRs whose parent moved or merged get the parent merged into their branch (never rebased: a rebase dropped #163 commits on 12 Dec 2026) and are pushed with a lease (the PR is never merged, never over someone else's commits; PRs under review, with pending fixes or freshly pushed are skipped). A clean restack sends nothing. Only a conflict (or a restack failing for an hour) on a PR whose review is blocked reaches its owner, through that PR's one `review_blocked` notice worded as a conflict, on the B02 schedule. Never a health issue or banner entry.
- **Why:** Ben: it is a notice that review is blocked, not stack staleness; a PR that keeps changing must not spam its owner.
- **Origin:** auto-restack commit (12 Dec 2026). The next-in-line-only rule (62bfccee, to spare CI on the runners then shared with FireMUD) stranded #140, #163 and #143 three ways the same day; Ben approved replacing it with restack-all on 12 Dec 2026 now that FC has its own runner pool (one CI run per stale slice).
- **Pinned by:** `internal/reviewexec/restack_test.go`: `TestRestackOnlyAConflictBlocksTheOwner`; `internal/reviewworkspace/restack_test.go`.

### B11 A stale review request is replaced or reported, never silently rebound

- **Rule:** a review request stays pinned to its exact head. A queued, undispatched automatic request whose PR head moved is cancelled as soon as the PR's metadata read shows it, and the scheduler asks for the current head. An explicit request is never moved or cancelled for a new head; it ends held `target_changed` at preparation and its requester is told once to ask again.
- **Why:** a request authorizes one comparison (overrides, quota baselines and markers are bound to it); waiting for its turn lost the lane's slot, and stale explicit requests went unnoticed.
- **Origin:** pinning 61e982b4 and e3e52656 (1-2 Nov 2026); retire and notice added 12 Dec 2026.
- **Pinned by:** `internal/reviewexec/moved_head_retire_test.go`: `TestMovedHeadRetiresOnlyQueuedAutomaticRequests`; `internal/instancehealth/instancehealth_test.go`: `TestStaleExplicitRequestTellsItsRequesterOnce`.

### B12 Wakes are on for every worker, with no manager step

- **Rule:** a worker's own Codex wake claim is served to the machine's host wake helper with no manager opt-in, and one manager login on a machine covers every project it manages. A location claimed for a worker by another worker is never served. Worker rename needs the same write access as worker creation.
- **Why:** worker identity under a shared plugin login is honour-based, so a gate that only stops a dishonest worker adds onboarding friction and no safety. Gates stay where an honest mistake does real damage (credentials, paid reviews, project delete, health settings).
- **Origin:** manager opt-in added in 26f35964 (10 Dec 2026); removed 12 Dec 2026.
- **Pinned by:** `internal/jobs/host_wake_test.go`: `TestHostWakeAttention` (self-claim enrolled without host_wake, claim made for another worker excluded); `internal/server/worker_rename_test.go`: `TestWorkerRenamePreservesIdentityAndRequiresProjectWrite`. Gap: the helper following every managed project is proven live with `fc-wake -check`, not by a test.

### B13 Watched branches are picked at project setup, never derived

- **Rule:** the branches whose head CI raises a `branch_ci_failed` health alert are each project's own explicit list, picked at project setup (usually `main` and `develop`) and changed only by a project writer. Nothing is added automatically, for example from the base branches of queued PRs.
- **Why:** FireController is generic: each project decides which of its branches matter, and a derived list would watch branches nobody chose.
- **Origin:** Ben, 12 Dec 2026, after FireMUD develop broke unnoticed.
- **Pinned by:** `internal/instancehealth/branch_ci_test.go`: `TestWatchedBranchCIAlertsOperators`.

### B14 Hosted dispatch is serial until CodeRabbit confirms the run, then moves on

- **Rule:** automatic Hosted dispatch starts nothing else until CodeRabbit has visibly started the current review (its check run or progress comment for that review's trigger), so the front PR gets the slot on a one-per-hour plan. Once it is confirmed running, the next PR in queue order may ask whether another review can start. A stated CodeRabbit cooldown on any Hosted request of the project holds the whole lane until it ends; a chat cooldown holds every lane on the account and its stopped request retries by itself afterwards.
- **Why:** paid and trial plans allow more than one review at a time; serial one-at-a-time reviews waste them, while a one-per-hour plan must not spam allowance queries.
- **Origin:** Ben, 12 Dec 2026.
- **Pinned by:** `internal/reviewexec/hosted_confirmed_running_test.go`: `TestHostedLaneStaysSerialUntilFrontRunIsConfirmed`, `TestHostedCooldownHoldsTheWholeLane`, `TestHostedChatCooldownHoldsTheLaneThenRetriesTheStoppedFront`; `internal/reviewexec/reservation_scope_test.go`: `TestReservationScopeHostedConfirmedRunReleasesAccount`.

### B15 One request provisions a worker and queues its chat

- **Rule:** a manager can create a worker, set its role, assign a new or existing job and request a Codex or Claude Code chat with one idempotency key. The launch happens on an opted-in host.
- **Why:** handing off work is routine, and a worker, job, role and chat request should not require separate setup calls.
- **Origin:** Ben, 12 Dec 2026.
- **Pinned by:** `internal/jobs/worker_spawn_test.go`: `TestWorkerSpawnProvisionClaimAndReplay`, `TestWorkerSpawnExistingJobGuardAndReassignmentBeforeLaunch`.

### B16 PR race scope follows changed packages and reverse dependencies

- **Rule:** eligible PRs with a qualified base run race tests for changed Go packages and their transitive reverse dependencies. Unqualified selections fall back to full race. Every `develop` push and PR into `main` runs all twelve shards. The required `validate` check on a main-bound PR requires full race on its merge. [CI selection](https://github.com/FireController-FireDevOps/FireController/blob/0eff537f3273f1cdda7c8a3fcbf77bb8e19db5e1/tools/ci/README.md#go-race-scope) defines eligibility.
- **Why:** isolated changes use fewer race runner-minutes while full race still gates `main` and catches unrelated packages on `develop`.
- **Origin:** Ben approved the scope on 12 Dec 2026. This narrows the PR suite introduced in `9f6e2733f` and requires full race where the `01f2eda33` stand-in, `b2a6a10e3` website selection or `8e7b8e1c4` documentation selection could previously avoid it.
- **Pinned by:** `tools/ci/test_go_tests.py` checks the two-tree reverse closure and fallback. `tools/ci/test_development_checks.py` exercises the required validation gate.
