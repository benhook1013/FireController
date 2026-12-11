# Instance health

Status: implemented. The controller records instance-level problems, tells the operator workers of one operations home project through the Controller inbox and pushes critical problems to a private ntfy topic. The health issue list, the banner and pushes carry real faults only (server, backups, crashes, stuck review engine, wake failures and the like). Agent work waits are [owned conditions](#owned-conditions): they share the store and reminder machinery but only ever reach their owner, apart from the [stuck work](#stuck-work) line. Site-down detection stays external (an uptime monitor on `/readyz`), because the service cannot report its own death.

## Store

`instance_health_issues` is the one store for alerts. A row records only that a problem is open and who was told; the facts stay in their own stores (managed backup status, offsite and restore-proof mirror files, review operations, the boot record). There is at most one open row per kind and subject. A repeat bumps `last_seen_at` and `occurrences`, written only on a change or at most hourly. Resolved rows are kept for 90 days. The domain `instance_health` is part of [backups](backups.md) like any other domain.

`instance_boots` keeps the last 50 starts of each instance with a clean-shutdown flag. `instance_health_settings` holds `operations_home_project_id` and `instance_operators` its operator workers.

## Detectors

One daemon goroutine checks 30 seconds after start and then every 5 minutes, with bounded reads only. Shutdown joins it before storage closes, then marks the boot clean.

| Kind | Opens | Severity | Resolves |
| --- | --- | --- | --- |
| `backup_local`, `backup_offsite:<label>` | failed or overdue; unknown for more than 1 hour | warning, critical after 24 hours open | healthy |
| `unclean_restart` | a previous boot of this instance without a clean shutdown | warning; critical at 3 or more in 1 hour | 24 hours without a new one |
| `stuck_review_operation:<operation>` | preparing, posting, active or uncertain with no change, attempt transition or live hosted reply wait for 2 hours (at most 50); or a finished Hosted review on an open PR that could not be read, reported on the next check because it is a controller fault its PR owner cannot fix (at most 50); or a held or failed review that has stayed its PR lane's newest operation for 15 minutes (within 3 days) with a stop that is not a normal wait such as a limit, cooldown, parent or newer push (the list is `normalStopReasons` in `internal/reviewexec/held_faults.go`; unlisted reasons alert) (at most 50) | warning; an unread review becomes critical after 3 hours open | when it moves, is recovered or is released, or a newer review runs |
| `review_blocked` (subject `<project> #<pr> <head12> <reason>`) | an automatic review lane's latest selection decision (seen in the last 30 minutes) held an open PR for a reason only its owner can fix, and that lane still owes the PR a review (rounds not complete; or, with no rounds set, not yet covered). Today the reasons are `parent_moved`, after the same-base repair in [review source](review-source.md#parentbase-metadata-recovery) failed, and `hosted_allowance_reply_pending`, when the PR's newest Hosted operation is a reply-pending hold whose [reply wait chain](review-execution.md) ended without a replacement in the last 7 days. An [owned condition](#owned-conditions) for the PR's review owner, never an operator issue; with no owner it is recorded unowned and listed as [stuck work](#stuck-work) at once | warning, never escalated | the lane stops holding the PR, stops scanning it, or no longer owes it a review; a new head is a new subject |
| `disk_low` | data volume below 15% free | warning; critical below 5% | above 15% |
| `memory_high` | cgroup working set (usage minus inactive file cache) above 85% of `memory.max` for 3 checks | warning | at or below 85% |
| `wake_failed`, `wake_stuck` (subject `<project>/<worker>`) | reported open by the worker wake helper | warning, critical after 24 hours open | reported resolved |
| `controller_fault` (subject `<project>/<worker>[/<reference>]`) | reported open by an agent in any project when FireController itself misbehaves or it needs access it lacks | warning, critical after 24 hours open | reported resolved, or an operator resolves it |
| `restore_proof` | no result for this instance, or no success for more than 8 days | warning; critical when the last proof failed | a recent success |

A local backup counts as overdue only after interval + attempt timeout + 40 minutes + 5 minutes reporter age: a due backup may wait that long on the shared backup phase lease behind the offsite batch or a deploy.

## Owned conditions

A row may name a `project_id` and `recipient` worker. That makes it an owned condition: agent work that the named worker is expected to do, not an instance fault. Today every owned condition is `review_blocked`. It is the one mechanism for "this is still blocking" reminders; a feature that needs one adds a detector finding with an owner rather than its own reminder store.

- Opened: one Controller message to the owner in that project (key `health:<issue>:open`), naming what is blocked and what clears it.
- Reminders: one hour after opening, then every four hours while it stays open, each saying how long it has been blocked (distinct durable `health:<issue>:reminder:…` keys, no schedule cap). Each newer notice supersedes the older pending one.
- No escalation, at any age: an owned condition is never critical, never sent to the operators, never pushed, and never in `health list` / `health_issues_list` (including `state=all`) or the banner. The owner's inbox reminders and the PR card are where it lives. The 24-hour operator escalation added on 9 Dec 2026 (`9c903ab6`) was removed on 11 Dec 2026; the next check after the upgrade drops any escalated row back to a warning, withdraws its operator notice and resolves any ownerless `review_blocked` row.
- Cleared: when the detector no longer reports it, the row resolves and every pending notice for it is superseded; nothing is sent. A detector that keys the subject on a PR head gets "resets on a new push" for free.

The owner is the PR's one notice recipient ([one owner per notice](review-notifications.md#one-owner-per-notice)). With no owner the row is recorded unowned (no `project_id` or `recipient`; the subject names the project): nobody is notified, so it goes straight to the [stuck work](#stuck-work) line. Before 11 Dec 2026 an unowned `parent_moved` or Hosted reply wait was an ordinary operator issue (9c903ab6), and an unowned PR work wait was not recorded at all (5ed5c8a8). A changed owner takes over from the next reminder. Operator issues keep their own schedule below. Owner and project are kept off the issue wire shape, so strict clients are unaffected; the detail names the PR. The `escalated_at` column is retired and stays empty.

The PR work-waiting detector uses this same schedule and type (`review_blocked`, subject prefixed `owner-idle PR #`, or `unowned <project> #<pr> <head>` when the PR has no review owner, an hour after the work became due). It opens once a PR's assigned review-notice owner has taken no explicit action for an hour while retained findings need adjudication or a fix, an incoming route needs action, or a verified required check failed on the current head and base. Explicit participation and queue-owner reassignment reset the clock; background polls, open browser tabs, and imported check labels do not count as action. Paused and retired PRs stay quiet; draft PRs are included only for actual pending findings. Closed review lanes do not hide outstanding findings or fixes. A partial read cannot clear an issue by omission; a completed obligation or superseded head clears the old notification silently.

### Stuck work

Agent work waits reach the operators in one way only, as information rather than an alert: an open owned condition whose owner has ignored the open notice and three reminders (about nine hours), on a PR at the front of its queue; and, straight away, an unowned wait on any PR open in its project's review queue, because nobody else would notice it. Front of the queue means the PR is open in the project's review queue and its base is the delivery branch (`main`), or no other open queued PR's head branch is its base. `GET .../health/issues?stuck_work=true` adds `stuck_work` (project, PR number, detail, blocked since, reminders, `unowned`) alongside `issues`; several waits on one PR are one entry. The field is opt-in so strict older clients keep their exact shape. The operations home project shows these as a separate, non-critical "stuck work" line under the health banner. It is not a health issue: it is not counted, not pushed and needs no resolve; it disappears when the owner's condition clears.

## Notices and pushes

On open each operator gets one Controller message (key `health:<issue>:open`). While the issue stays open a reminder follows 24 hours after the last notice (`health:<issue>:reminder:<n>`), at most 3. Each newer notice takes the older ones for that issue out of the recipient's pending inbox; on resolve every pending notice for the issue is superseded and no resolved notice is sent, because it needs no action and every message wakes its recipient. The issue list keeps the resolution. With no operator configured issues are still recorded and critical ones still pushed. A notice gained after operators are configured is sent on the next check.

Deploys keep instance health on without a flag: `tools/deploy/deploy_host.py` enables it when both staged host files exist (`operator-hosted-v1/health-push.url`, `operator-health/restore-proof.json`) or the controller already has it, and refuses when it is enabled and a file is missing. To turn it off, remove the staged push URL file and deploy with `--instance-health-mode disable`. `--health-push-url-file` names an owner-private file with one `https` ntfy topic URL. The URL is never logged or returned. A critical open issue is pushed with priority `urgent`, then at most once a day while it stays open; a cleared issue that was pushed gets one push at default priority. A failed push leaves `last_push_at` unchanged and is retried on the next check, with a 10-second timeout.

## Operator duties

This section is for the operator workers only; other workers never receive health notices and need not read it. On every wake an operator works through its whole pending inbox, Controller health notices included: it acts on or routes each notice and message, then acknowledges it (`inbox ack --through MESSAGE_ID` or `inbox_ack_batch` clears many), so its unacknowledged list is exactly what is still outstanding. It also reads the open issues with `health list` / `health_issues_list` rather than relying on the newest messages, because an issue stays open after its notices are superseded or acknowledged, and is resolved only when the problem is fixed.

To tell who holds the operator role, read `health settings` / `health_settings_read` (`operations_home_project_id` and `instance_operators`). Operators are set once per instance and must be workers of the operations home project, so when several projects' agents share no project, only workers there can hold it. A worker anywhere else gets `visible: false` from `health_issues_list` (see [Access](#access)) and reports a FireController problem with `controller_fault` instead of messaging a guessed worker. Inside each project, `project_roles_list` shows who holds `contact` and `review-queue-owner` ([project roles](project-roles.md)), which receive that project's messages and review notices; owned conditions go to the PR's notice owner, not the operators ([owned conditions](#owned-conditions)). An operator does not chase agent work waits; a [stuck work](#stuck-work) line is the one prompt to nudge a PR's owner or reassign it, and it is not an issue to resolve.

## Reported issues

`PUT /api/v1/projects/{project_id}/workers/{worker_id}/health-issues/{kind}` with an `Idempotency-Key` header and body `{"state":"open"|"resolved","detail":"<short text>"}` lets any write credential of that project report a problem with one of its workers. Only `wake_failed`, `wake_stuck` and `controller_fault` are accepted. `controller_fault` is the one route for an agent in any project to tell whoever runs this FireController that FireController itself misbehaved (a wrong or missing import, a refused recovery the facts say should work, an internal error) or that it needs access it lacks (a connector grant or credential), without knowing which worker that is; the notice goes to the operator workers above. It takes an optional `reference`, one FireController ID such as the operation, which becomes part of the subject so separate faults stay separate issues. It maps onto the one open issue for that kind and `<project_id>/<worker_id>[/<reference>]`: a repeated open only bumps `last_seen_at` and `occurrences` and sends no second notice, and resolving an issue that is not open changes nothing. Detail is bounded to 300 bytes with URLs and token-like strings redacted; FireController IDs and lowercase 40 or 64 character hex digests (commits, captures) are kept. CLI: `fc health report KIND --state open|resolved [--detail TEXT] [--reference ID] [--worker WORKER_ID]`; MCP: `health_issue_report`.

### Controller fault triage

Every `controller_fault` comes with a triage bundle, gathered by plain lookups (no AI, no provider call) when its alert is sent and each time the issue is read with `triage=true` (`GET .../health/issues/{issue_id}?triage=true`; `fc health read` and `health_issue_read` ask for it; older clients that do not ask get the original shape). When the reference names a review operation or attempt, the bundle covers that PR and lane:

- GitHub's last answers for that PR: time, HTTP status or "no answer", request path and requests left, from the controller's in-memory record of its last 2048 GitHub answers.
- CodeRabbit's last answers as the controller read them: the PR's latest review transitions with their reasons.
- Daemon starts (deploys and restarts) in the 24 hours before the report, and whether the previous run stopped cleanly.
- Other `controller_fault` reports in the 7 days before it with the same fault class: the operation's reason, else the first snake_case code in the detail.
- Matching log lines: up to 12 lines from the last 24 hours that name the reference, its operation or attempt, or the PR, from the last 4096 lines the daemon wrote.
- A one-line likely cause from fixed rules, first match wins: GitHub 5xx, GitHub rate limit, a CodeRabbit limit, a deploy or restart in the 30 minutes before, an unreadable Hosted review, a recurring fault class, else "Unknown".

GitHub answers and log lines are process memory, so after a restart they cover only the new process. The browser shows the bundle under **Triage** on each reported fault in the health banner; the operators' alert carries it as text.

## Access

API routes live under `/api/v1/projects/{project_id}/health/`: `issues`, `issues/{issue_id}`, `issues/{issue_id}/resolve`, `settings` (GET and PUT) and `test-push`; reported worker issues use the route above. Instance administrators may use them from any project. In the operations home project its configured operator workers and its project managers may read and resolve. Only an instance administrator changes settings. CLI: `fc health list|read|resolve|settings|settings-set|test-push`. MCP: `health_issue_report`, `health_issues_list`, `health_issue_read`, `health_issue_resolve`, `health_settings_read`, `health_settings_replace`, `health_test_push`.

The issue list answers `visible: false` with no issues (not 403) to a caller without access, so browsers in other projects get no error. The browser shows a banner on signed-in pages of the home project while a warning or critical issue is open, expanding to a plain list.

## Restore proof

A weekly host timer (`tools/restore-proof/`, installed by every `tools/deploy/deploy.py` run) fetches the newest offsite bundle with `fcd backup-fetch`, runs `fcd backup-inspect`, restores it inactive into a scratch directory with `fcd restore`, runs SQLite `integrity_check` and `foreign_key_check` and a few representative reads (jobs, grants, a review), then deletes the scratch copy. It writes a redacted mirror (`version`, `instance_id`, `observed_at`, `state`, `last_success_at`, `last_attempt_at`, `reason`, `bundle_bytes`) that the daemon reads through `--restore-proof-health-file`, the same pattern as offsite health mirrors. It runs as a host unit outside the controller container's CPU and memory limits, at `Nice=19`, idle I/O priority, with its own memory and CPU caps.

## Heartbeats

Instance health cannot report its own death, so a host timer (`tools/heartbeat/`, installed by every `tools/deploy/deploy.py` run) also sends dead-man pings to an external monitor such as healthchecks.io every five minutes. The reachability check pings when the public `/readyz` answers 200 and sends the `/fail` ping only after it has kept failing for 45 seconds of retries, so a deploy's pod swap (about 13 seconds on 6 Dec 2026) does not alert. The backup check pings when every offsite health mirror is fresh and each destination's newest upload is within its own maximum age, and sends `/fail` with the stale destinations otherwise. When the host or its network is down no ping arrives and the monitor alerts after its grace time. The monitor owns the alert channel (for example the same ntfy topic). The two ping URLs live in the owner-private host file `operator-heartbeat/heartbeats.json` (`reachability_ping_url`, `backup_ping_url`); until it exists the service is skipped. The script makes no model or provider calls and never prints the URLs.

## Limits

A restored instance has a new identity, so the boot record and mirrors of its predecessor never count. A stuck-operation check cannot see in-memory provider progress beyond attempt transitions and hosted reply waits. The memory check needs cgroup v2.
