# fc-wake

`fc-wake` wakes agent chats on this machine when one of their FireController workers receives a message or a job becomes ready to start. [Worker wake-ups](../../docs/worker-wake.md) owns the contract.

## How it works

The helper is not a worker and has no credential of its own. It finds every worker profile already on this machine (`~/.config/firecontroller/*/profiles.json` and `~/.config/firecontroller/*/*/profiles.json`, once per worker) and holds each worker's own incoming-message stream with that profile, so it sees only what that worker can see. When several profiles bind the same worker (such as a manager login beside the worker's own), it logs a WARNING at start, watches with the first whose stream works, and moves to the next profile when one fails before streaming; that failover also opens a `wake_failed` health issue naming the broken profile. Skip or remove the broken one.

On a `message.sent` or `job.ready` event it waits for the burst to settle (`settle_seconds`, default 20, never longer than three times that), keeps at least `min_interval_seconds` (default 120) between wakes, and holds wakes through `quiet_hours`. It then reads the worker's pause state and wake location from FireController. A paused worker is not woken. Messages already pending when the helper starts do not cause a wake.

| Location kind | Woken when | Delivery |
| --- | --- | --- |
| `codex` | its host is this machine | A busy chat open on the shared Codex app-server (`~/.codex/app-server-control/app-server-control.sock`) is steered with `turn/steer` into its running turn. Otherwise `codex queue --thread`: the process holding the chat (CLI, desktop app or IDE panel) runs it as a new turn after any running turn. A chat the shared app-server has unloaded is resumed there after queueing, so it runs the wake at once instead of when next opened. |
| `claude` | its host is this machine and the session is running | The session's messaging socket from `~/.claude/sessions/<pid>.json`, with its key file. Set `"crossSessionInbound": "accept"` in `~/.claude/settings.json` so sessions do not ask Deliver/Deny. |
| `routine` | this machine holds the routine's token, or lists it in `routine_runs` | `POST /v1/claude_code/routines/{id}/fire`. Make the token at claude.ai/code/routines (routine, Edit, Trigger +, API, Generate token). When the session is replaced, re-pin the same routine; the id and token stay valid. |

## Configuration

`~/.config/firecontroller/wake/config.json` is optional and holds only local settings:

```json
{
  "quiet_hours": {"start": "23:30", "end": "07:00"},
  "routine_tokens": {"trig_...": "/home/me/.config/firecontroller/wake/coordinator.token"},
  "routine_runs": ["trig_..."],
  "skip": ["firemud-dot"],
  "host_wake_profiles": ["my-existing-project-manager"]
}
```

`host` overrides the machine name (default `hostname`), and `skip` lists profile names not to watch. Quiet hours use the machine's local time zone.

`host_wake_profiles` is optional. List one existing local manager profile; it covers every project that login manages, so plugin-only Codex workers need no local profile. Each worker's own Codex claim is served automatically. A second profile is only needed for projects the first login does not manage; a project is never followed twice. `-check` lists each project as ready or skipped without waking a chat; `-test-wake` remains a manual test for named local worker profiles only.

## Run

```sh
GO=/path/to/go tools/wake/install.sh                      # build, install and (re)start the user service
journalctl --user -u fc-wake -f                           # watch wakes
~/.local/lib/firecontroller/wake/fc-wake -check           # each worker and the chat it lives in
~/.local/lib/firecontroller/wake/fc-wake -test-wake NAME  # wake the worker's chat now
```

When `systemctl --user` cannot reach the user service manager (on WSL its control socket `$XDG_RUNTIME_DIR/systemd/private` can be replaced by a dead socket file, and Ubuntu has no user D-Bus unless `dbus-user-session` is installed), `install.sh` stops the running helper instead and lets `Restart=always` start the new binary, then confirms the new process. A changed unit file then waits for the next `daemon-reload` or WSL restart.

A routine bound to a claude.ai project chat is not listed at claude.ai/code/routines, so no token can be made for it. List it in `routine_runs` instead (`"*"` covers every routine a worker claims, for a machine that is the only one holding the login): the helper runs it with this machine's Claude Code login (`POST /v1/code/triggers/{id}/run`, read from `~/.claude/.credentials.json`, never refreshed by the helper). Such a routine accepts no caller text, so the chat gets the routine's stored prompt. An expired login raises `wake_failed`; starting Claude Code refreshes it.

## Start a chat for a new worker

Install or upgrade `fc-wake` before adding a new config field. A managed deploy with `deploy.py` refreshes the installed helper. Then merge `spawn_roots` and the existing manager login into the wake configuration on the launch machine (default `~/.config/firecontroller/wake/config.json`). Run the installed `fc-wake -check` against that config before restarting the user service. The check rejects invalid known values and warns about unknown top-level fields, which the helper ignores. Use the instance and project IDs from the manager's verified `doctor` result.

```json
{
  "host_wake_profiles": ["project-manager"],
  "spawn_roots": {
    "instance_ID/project_ID": ["/work/checkouts/project"]
  }
}
```

Choose existing canonical directories controlled by the operator. Each root admits that directory and its descendants, including worktrees placed under it. The helper follows resolved paths so a symlink outside the roots cannot redirect a launch. Managers who can enqueue work can start the selected runtime under the local user's normal agent configuration. The host name is a destination selector and the configured profile authenticates the host helper to the project. See [worker spawn](../../docs/worker-wake.md#spawn-a-worker) for the one-call CLI/MCP recipe and launch states.

For a manual start of an already provisioned worker, `fc-wake -launch` starts a new chat for a worker, so the human makes no chat and pastes nothing. The first message runs at once; it is normally the worker's onboarding text: who it is, which tools to use, claim wakes with `worker_wake_location_claim`, then read and do its assigned job. See the onboarding skill's "Add a worker for a new chat".

```sh
# Codex: a chat on the shared app-server (codex app-server daemon), shown in the Codex app under its folder's project
fc-wake -launch -cwd /abs/checkout -name "Worker name" -message-file /private/first-message.txt [-model MODEL] [-effort EFFORT]
# Claude Code: a background session with Remote Control, shown in claude.ai/code and the Claude app
fc-wake -launch -kind claude -permission-mode MODE -cwd /abs/trusted/folder -name "Worker name" -message-file /private/first-message.txt [-model MODEL] [-effort EFFORT]
```

It prints `{"kind": ..., "id": ..., "started": true}` once the session is running and exits; the session keeps running. Model, reasoning effort and (Claude) permission mode are fixed when the session starts; omit model and effort for the user's defaults. The first message carries no per-turn overrides and wakes send text only, so nothing later changes the settings.

Claude Code limits: the folder must be one whose trust prompt was accepted (`claude` refuses others), and choose the permission mode the human uses for their other sessions; a background session started in `auto` mode stayed at "starting" in testing (Claude Code 2.1.345). A stopped background session (`claude --bg`) is restarted under its own session id with `claude respawn` and then given the wake; a session that is not a background job is woken only while it runs.
