# Agent and Client Contract: proof records

Executed proof, QA and validation records moved out of the [Agent and Client Contract](../agent-client.md) contract. They describe what was checked at the time and are not part of the contract.

## Actual host CLI wait proof

An actual Codex session exercised the unchanged clean `5ba5ed5b7ba620b4b32bfce2cd07c3b701887eea` CLI and daemon through a background shell handle. Two separately bound projects used the same worker display name. Six foreground context, job and inbox reads completed while the original message wait stayed silent. A committed message in the other project left that wait pending; the intended project's incoming message completed the same call with one matching event and `timed_out: false`. Reads and cancellation left both messages unseen and unacknowledged, original-cursor replay matched, and exact-key replay added no durable effects. Every unrelated retained table and both input binaries stayed unchanged; owned processes and private fixture state were cleaned.

The orchestrator explicitly inspected the original handle once to verify silence after the other project's message, then collected its completed result. A second wait returned cancellation exit code 6 without changing durable state. This demonstrates background CLI use in that installed session. It does not establish native MCP concurrency in the host, automatic result injection, delivery across turns, idle wakeup, model token cost or sustained throughput. The [packaged wait checks](https://github.com/FireController-FireDevOps/FireController/blob/0eff537f3273f1cdda7c8a3fcbf77bb8e19db5e1/tools/packagedsmoke/smoke_test.go) and [same-session MCP checks](https://github.com/FireController-FireDevOps/FireController/blob/0eff537f3273f1cdda7c8a3fcbf77bb8e19db5e1/internal/mcpadapter/review_wait_test.go) remain separate SDK/executable proof.

## Installed Codex host long-wait proof

The same bundled Codex app-server binary used by the desktop completed one original quiet synthetic MCP call after 72.07 seconds with a 120-second per-server timeout. Independent configuration and server-status reads completed while it was pending. The thread was ephemeral with no persisted path; no model turn, provider request, worker mutation or real configuration change was used. This proves that the installed host binary can support quiet calls beyond 60 seconds. It does not prove that an already running desktop connection has reloaded new configuration, nor automatic idle-chat wakeup.
