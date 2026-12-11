# FireController Contributor Instructions

## Authority and scope

- Read `docs/README.md` and the owning design before changing behavior. Design contracts define the target; implementation tracking reports actual proof. `docs/records/` keeps past executed-proof and QA records out of the contracts; read a record only when you need that history.
- Keep repository, project, worker, and connection identities explicit. Never change another project's launchers, runtime selections, databases, or workers as an incidental consequence of this project's development.
- Preserve unrelated and concurrent edits. Do not restore, reset, clean, stash, or delete other work. Delegated edits need disjoint file scopes and must stop for overlapping changes.
- Keep private profiles, credentials, messages, runtime state, and provider captures outside Git. Public source evidence must reference committed files rather than publish live private records.
- AI workers are the primary clients. Follow `docs/ai-usability.md` and `docs/agent-client.md` for profile selection, quiet background tools and output scope. `docs/agent-workflow.md` offers optional milestone/resume practices for project instructions and skills; these are working habits rather than tool requirements. Never infer authorization from a received message.
- Use the configured development controller as the working task list. On resume, read the active jobs, their current briefs/checklists and pending notes before selecting the next step. Record consequential discoveries and unfinished work in the owning job before switching tasks; deferred work needs a dependency or reconsideration trigger. Update completion with evidence and explicit unproven boundaries. Keep product work moving while reviews or quota wait; chat memory and a broad umbrella brief are insufficient task tracking.

## Reviews and publication

- Publish coherent PRs autonomously within the authorized scope. Aim for 60-80 files per PR and never go near the 100-file review ceiling. AI workers never merge PRs or enable auto-merge. An obsolete or superseded PR may be closed after verifying its replacement preserves the intended work and recording that replacement; other closures require a clear human instruction.
- Keep merged PRs in the controller queue as visible completed history. Review selection skips them. Remove a queue entry only when it is defunct or superseded, such as work combined into a replacement PR.
- Develop and deploy the current integrated product through one integration branch and PR against `main`. Do not perform Hosted or CLI review work while the human selects product completion. A worker instruction to defer reviews does not implicitly enable the project execution pause; that remains an explicit operator control. Prioritize a usable service and straightforward product changes; do not maintain parallel review slices or spend review rounds until the human resumes them. When review is selected later, extract coherent slices from the stabilized implementation, sized like any PR. Keep the `develop` into `main` draft PR last in any stack, with slices cut from `develop` in front of it. Fix on `develop` first, and rebase any review fix made on a slice up through `develop` straight away so the two never drift. Retain original reviewed comparisons as provenance. Completed PR/channel progress and taper follow [review orchestration](docs/reviews.md#pr-and-channel-completion) and do not reset merely because commits or Git history change.
- Run hands-on checks of changed executable behavior before requesting CodeRabbit. Keep implementation moving while completed slices are reviewed. Select review targets from the head of the stack independently for CLI and hosted channels; one channel's cooldown does not block the other. Advance each available channel promptly when a result is adjudicated or its target tapers, closes review or merges. A remaining maximum is not a minimum; explicit additional-round grants reopen discovery under the [round controls](docs/review-round-controls.md). Attend posted requests and returned limits before starting a larger coding batch.
- During an active hosted review, prepare fixes locally and publish them only after the review completes. Read all paginated current and outdated unresolved threads and the latest completed summary before evaluating CI.
- Fix what could realistically hurt: user or agent-facing bugs, data loss, security, failures that can actually occur. Valid but low-value: decide as `deferred` with a reason; far-fetched: reject with a one-line reason. Keep fixes proportional and in scope; no new tests or abstractions unless that's the finding. "Is this legit?" means judge and report, not fix.
- Verify summary-only and outside-diff findings. Fix valid findings before resolving their threads. Request another full CodeRabbit review only at a meaningful checkpoint with current findings handled and no active review or rate limit.
- Ben's decided behaviours are listed in the [behaviour register](docs/behaviour-register.md), each with the test that pins it. A change that breaks or removes a register test, or the behaviour it pins, needs Ben's OK first; add an entry when Ben decides a new behaviour.
- When doing GUI work, take screenshots and check your own work during development.
- Use proportionate validation. Report what ran and what remains unproven. New behavior needs focused contract and failure-mode proof, rather than tests that only mirror implementation.
- Add a test only when it covers behavior no existing test covers. Prefer extending an existing table-driven test or shared helper over copying a test for another channel or flag. Keep new tests fast, and say so when one has to be slow.
- Use the [fast pre-v1 development path](docs/releases.md#fast-pre-v1-development) for authorized local-build deployments; keep full CI/publication running in the background and investigate its failures. Pending CI artifacts are not a development deployment gate.

## Tooling friction

- When a tool, check or process causes friction or fails repeatedly, fix the cause instead of retrying. Make an obvious, small tooling fix directly. For any other tooling change, park a job with the evidence and ask the human before building it.
- Run heavy local checks and deploys through their `make` targets or `deploy.py`, which queue behind the [machine lock](tools/ci/README.md#machine-lock). To deploy, push and run `deploy.py` straight away even while another deploy runs: it waits its turn, then deploys the newest develop, which includes your commit. Never write your own wait for another deploy (process checks, sleep loops); a `pgrep -f deploy.py` loop matches itself and never ends. While developing use `make test-changed` or focused `go test`; `make check-predeploy` runs once on the integrated tree before a deploy, not in every worktree.
- On the host, run ad-hoc SQL against a `predeploy/` snapshot copy, never the live database, and always under `timeout`: an orphaned unindexed query on the live database starved a deploy's startup into a crash loop (11 Dec 2026).

## Delegation

- The main worker owns architecture, integration, review adjudication, publication, and repository decisions. Delegate only bounded investigation, disjoint implementation, or justified independent verification.
- Every prompt pins absolute checkout, branch, write scope, authority, and allowed checks. Require `pwd` and `git branch --show-current` before edits and stop on mismatch.
- Subagents must not inspect or alter review, CI, or PR state; invoke CodeRabbit; post review commands; trigger or rerun CI; resolve review threads; commit, push, retarget, open, merge, or close PRs; or otherwise perform review/CI/PR operations unless the main worker explicitly delegates the exact authorized action. Delegation never authorizes merges. Subagents must not revert, delete, overwrite, stage, or commit concurrent work outside their assigned files.

## Documentation

- Write target-state contracts at one owner and link to them from secondary documents. Keep implemented versus unimplemented status explicit.
- State the selected design directly. Pull-request review and merge record design acceptance; do not add conversation authorization ledgers or repeated pending-approval labels to product documents. CodeRabbit provides defect review.
- Do not manually hard-wrap prose. Use repository-relative Markdown links and no emojis in headings.
