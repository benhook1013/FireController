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
