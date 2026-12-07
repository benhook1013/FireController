# Worker wake-ups

**In short:** when one of your agents gets a new message, or one of its jobs becomes ready to start, FireController can wake that agent's chat so it picks the work up without you typing anything. It works with Codex chats, Claude Code sessions and claude.ai routines; a ChatGPT dot is woken by the server itself through [remote MCP events](remote-mcp.md#events). To use it, run the [wake helper](../tools/wake/README.md) on the machine where the chats run, and have each chat claim its wake-ups once when it starts. The rest of this page is the detailed reference.

## Implementation status

The wake location store, its API, typed client and MCP tools are implemented. The local helper `fc-wake` in [tools/wake](../tools/wake/README.md) wakes Codex chats, Claude Code sessions and claude.ai sessions. Sharing one plugin login across several workers is not implemented yet.

## Wake location

A worker's wake location says which chat its agent lives in now. It holds `kind`, `host` and `target`:

| Kind | Host | Target |
| --- | --- | --- |
| `codex` | the machine (`hostname`) | the Codex thread id (`$CODEX_THREAD_ID`) |
| `claude` | the machine (`hostname`) | the Claude Code session id (`$CLAUDE_CODE_SESSION_ID`) |
| `routine` | none | the id (`trig_...`) of a claude.ai routine that posts into the session |

Values use letters, digits and `. _ - :` only. The agent claims its location itself, usually once at chat start, with MCP `worker_wake_location_claim` or `PUT /api/v1/projects/{project_id}/workers/{worker_id}/wake-location` (body `{kind, host, target}`, `Idempotency-Key` required, write access). The newest claim wins and replaces any other chat; repeating the current claim returns `unchanged`. `GET` on the same path (read access) returns `{worker_id, revision, kind, host, target, claimed_at}`; revision 0 means no claim. Claims keep the current value only, in `worker_wake_locations` (jobs schema 11), and record the acting principal and worker. Nothing is shown in the browser. CLI: `workers wake-claim [WORKER_ID] --kind KIND [--host HOST] --target TARGET --key KEY`. `DELETE` on the same path (write access, `Idempotency-Key` required; MCP `worker_wake_location_clear`, CLI `workers wake-clear`) removes the claim so no chat is woken until the next claim; clearing an unclaimed worker returns `unchanged`.

## Waking

A wake helper on a machine watches the workers whose profiles it holds, through each worker's own [incoming-message stream](message-events.md#persistent-transport). On a message, or a job of that worker becoming ready to start (`job.ready`: active; see [message events](message-events.md)), it reads the worker's pause state and wake location. It wakes a `codex` or `claude` chat only when the host is its own machine, and a `routine` only when it holds that routine's token or lists it in `routine_runs` (run with the machine's Claude Code login; see `tools/wake/README.md`), so helpers on several machines never compete for one worker. A paused worker is not woken. The wake text only asks the agent to read its inbox and assigned jobs; it carries no instructions and changes no message state.

A chat that has never claimed its location is not woken. A worker used from several chats wakes only the chat that claimed last, so only the chat meant to receive wakes claims; a short-lived chat that shares its worker with a main chat does not.

## Wake rule

- A wake follows only new messages and jobs becoming ready to start. Required CI finishing on a PR the worker owns arrives as a [Controller message](review-notifications.md), so it wakes once per head result. Assigning a parked, blocked or completed job wakes nobody; the worker is woken when someone else sets it active or its last blocker completes. Nothing repeats because messages stay unread.
- A burst becomes one wake: the helper waits for 20 seconds of quiet, at most 60 seconds from the first event, then sends one wake with the counts. Wakes for one worker are at least 2 minutes apart.
- The helper saves each worker's event position (`~/.local/state/fc-wake/cursors.json`) and resumes from it after reconnects and restarts, so events while the network, the machine, the helper or FireController was away still count, and a restart never re-wakes for the same messages. A worker seen for the first time (with the state file already present) gets one wake for its unread backlog; a fresh install only records positions. A replay older than seven days restarts from a fresh snapshot without a backlog wake.
- A busy Claude Code session is woken at once; Claude Code hands the message to the running turn at its next step. A busy Codex chat open on the shared Codex app-server (the managed daemon behind `~/.codex/app-server-control/app-server-control.sock`) is steered: the helper sends `turn/steer` with the running turn's id, and Codex adds the wake to that turn at its next step. Any other Codex chat (idle, held by another Codex process such as the direct WSL connection or an IDE panel, or a turn Codex refuses to steer) gets the wake through its queue, run as a new turn after the current one. The shared app-server runs a loaded chat's queue by itself, but it unloads a chat once the Codex app lets go of it and then leaves the queue until something resumes the chat, so after queueing the helper resumes an unloaded chat there (`thread/resume`, then `thread/unsubscribe`) and the wake starts within about a second. The queue stays the only copy of the wake, so it runs once and after any turn that started meanwhile (checked live on 6 December 2026). A Codex chat whose queue still holds an earlier FireController wake gets no second queued one; the helper keeps the counts and tries again every 2 minutes.
- The Codex app reaches the shared app-server through remote control: `codex app-server daemon enable-remote-control`, the direct WSL connection's "Allow connections" switched off (it shares the WSL Codex identity and otherwise holds the remote registration), the direct WSL connection itself turned off, and chats opened from the Remote entry. Checked live on 5 December 2026.
- Paused workers: no wake while paused. Quiet hours are optional (`quiet_hours` in the helper config, off by default); during them one wake is sent when they end.
- Codex keeps a queued wake waiting after the user presses Stop (or a turn is interrupted), even across reopening the chat, until the next message typed into it; a chat that was only closed takes its wake when opened, without a click (both checked on the CLI and in the IDE, 4 December 2026). The helper never re-queues. A queued Codex wake still waiting after `stuck_minutes` (default 30) raises one `wake_stuck` problem for the worker, cleared when the wake is taken.
- A delivery that fails (session not running, deleted chat, rejected routine token, error after retries) raises one `wake_failed` problem for the worker, cleared by the next successful wake. A worker that has not claimed a chat, or lives on another machine, is not a problem.
- Problems are reported to [instance health issues](instance-health.md) with the worker's own credential (`PUT .../workers/{worker_id}/health-issues/{wake_failed|wake_stuck}`), one open issue per worker and kind, and also written to the helper's log (`journalctl --user -u fc-wake`).
