# fc-wake

`fc-wake` wakes an agent session on this machine when one of its FireController workers receives a message or a job assignment. It is a local operator helper. The service does not change, and nothing is deployed.

## How it works

The helper is not a worker and has no credential of its own. For each configured worker it loads that worker's existing private profile (the `profiles.json` its `fc` launcher uses) and holds the worker's own [incoming-message stream](../../docs/message-events.md#persistent-transport), so it sees only what that worker can see. One configuration can span projects.

On a `message.sent` or `job.assigned` event for the worker it waits for the burst to settle (`settle_seconds`, default 20, never longer than three times that), keeps at least `min_interval_seconds` (default 120) between wakes, holds wakes through `quiet_hours` and delivers one at the end, and skips the wake while the worker's coordination pause is on. Messages already pending when the helper starts do not cause a wake. The wake text names the worker and counts and only asks the agent to read its inbox and assigned jobs. Message state stays in FireController.

Each worker has exactly one delivery target:

| Target | Config | Delivery |
| --- | --- | --- |
| Codex chat | `"codex_thread": "<thread id or exact name>"` | `codex queue`. The process holding the chat (CLI, desktop app or IDE panel) runs it as a new turn after any running turn. A chat nobody has open runs it when opened. The chat needs at least one turn. |
| Local Claude Code session | `"claude_session": {"session_id": "..."}` or `{"name": "..."}` | The session's messaging socket listed in `~/.claude/sessions/<pid>.json`, authenticated with its key file. Set `"crossSessionInbound": "accept"` in `~/.claude/settings.json` so sessions do not ask Deliver/Deny. A session that is not running is skipped. |
| claude.ai session | `"routine": {"id": "trig_...", "token_file": "..."}` | Fires a routine that posts into that session, via `POST /v1/claude_code/routines/{id}/fire`. Make the token at claude.ai/code/routines (routine, Edit, Trigger +, API, Generate token). When the session is replaced, re-pin the same routine to the new session; the id and token stay valid. Fires count against the routine's hourly limit. |

## Configuration

`~/.config/firecontroller/wake/config.json` is the only store of the worker-to-session mapping:

```json
{
  "quiet_hours": {"start": "23:00", "end": "07:00"},
  "workers": [
    {"name": "firemud-dispatch", "profiles_file": "/home/me/.config/firecontroller/firemud/dispatch/profiles.json", "profile": "firemud-dispatch", "codex_thread": "Dispatch"},
    {"name": "firecontroller-claude", "profiles_file": "/home/me/.config/firecontroller/firecontroller/claude/profiles.json", "profile": "firecontroller-claude", "routine": {"id": "trig_...", "token_file": "/home/me/.config/firecontroller/wake/coordinator.token"}}
  ]
}
```

Quiet hours use the machine's local time zone. Several workers can share one target.

## Run

```sh
GO=/path/to/go tools/wake/install.sh          # build, install and (re)start the user service
journalctl --user -u fc-wake -f               # watch wakes
~/.local/lib/firecontroller/wake/fc-wake -check            # validate config and profiles
~/.local/lib/firecontroller/wake/fc-wake -test-wake NAME   # deliver one wake to NAME's target now
```
