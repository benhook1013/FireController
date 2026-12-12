# Skills plugin

**In short:** the `firecontroller` plugin installs the three FireController skills (`firecontroller-use`, `firecontroller-reviews`, `firecontroller-onboard`) in Claude Code and Codex and keeps them matched to the server. Install it once per machine; it replaces hand-installed skill copies.

## What it contains

For Claude Code the plugin carries skills only; the MCP connection stays as configured for each worker (a claude.ai connector or a bound `fcmcp` launcher), because its URL and worker binding differ per instance and per chat. For Codex the skills go into the account plugin that already carries the connector, so one plugin holds both.

`tools/release/package-clients.py build-plugin --source REVISION --output DIR` writes the marketplace for one exact revision. The skills are the same self-contained copies the [client bundle](releases.md#install-local-skills) installs: links to `docs/` point at release-matched copies inside each skill. The tree holds:

- `.claude-plugin/marketplace.json` for Claude Code, and `.agents/plugins/marketplace.json` for Codex, both listing one plugin, `firecontroller`.
- `plugins/firecontroller/` with `.claude-plugin/plugin.json`, `.codex-plugin/plugin.json` and `skills/`.
- `source.json` naming the source revision.

The version is `0.1.<commit count>`, so every new revision is a newer version for hosts that compare versions. Hosts namespace the skills as `firecontroller:firecontroller-use` and so on.

## Publishing

With `"plugin": {"branch": "plugin"}` in the [deploy settings](hosting.md#one-command-deploy-and-its-settings), every verified deploy builds the plugin for the deployed revision and pushes it as a new commit on that branch (`remote` defaults to `origin`). The branch holds only the generated marketplace, so plugin skills always match the live server. An unchanged tree pushes nothing. The same deploy then updates this machine's Claude Code and Codex installs of the marketplace. A failure is reported and does not undo the deploy.

## Install

Claude Code:

```sh
claude plugin marketplace add FireController-FireDevOps/FireController#plugin
claude plugin install firecontroller@firecontroller
```

Then turn on auto-update for the marketplace (`/plugin`, Marketplaces tab), or set `"autoUpdate": true` on its `extraKnownMarketplaces` entry in `~/.claude/settings.json`. Third-party marketplaces do not auto-update by default. Claude Code refreshes auto-updating marketplaces in the background of an interactive session; `/reload-plugins` or a new session loads the update. `claude plugin update firecontroller@firecontroller` updates at once.

Codex (CLI, app and IDE, on any machine signed in to the account): the skills ride in the operator's account plugin, the App-backed plugin that already carries the FireController connector. With `"codex_account_plugin": "<plugin_id>"` in the deploy settings' `plugin` object, a deploy whose skills or docs changed builds an overlay archive (`package-clients.py account-plugin-archive`: the plugin's name, app and interface kept, version `<major>.<minor>.<commit count>`, the three skills added) and uploads it with one `codex exec` through Plugin Creator's `update_plugin`. That tool must be allowed without a prompt in the deploying machine's `~/.codex/config.toml`:

```toml
[apps.connector_openai_plugin_creator.tools.update_plugin]
approval_mode = "approve"
```

Codex installs sync the account plugin when a session starts and list the skills as `<plugin name>:firecontroller-use` and so on. Open Codex app chats need `codex app-server daemon restart`. The git marketplace above also works for Codex (`codex plugin marketplace add OWNER/REPO --ref plugin`), but Codex never refreshes it on its own, so use it only without an account plugin.

Use your own repository and branch for a self-hosted instance. Remove hand-installed copies of the same skills after installing (for example `~/.claude/skills/firecontroller-*`, `~/.agents/skills/firecontroller-*` or `~/.codex/skills/firecontroller-*`), since hosts list both and do not merge them.
