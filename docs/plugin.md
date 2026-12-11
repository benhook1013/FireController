# Skills plugin

**In short:** the `firecontroller` plugin installs the three FireController skills (`firecontroller-use`, `firecontroller-reviews`, `firecontroller-onboard`) in Claude Code and Codex and keeps them matched to the server. Install it once per machine; it replaces hand-installed skill copies.

## What it contains

The plugin carries skills only. The MCP connection stays as configured for each worker (a claude.ai or ChatGPT connector, or a bound `fcmcp` launcher), because its URL and worker binding differ per instance and per chat.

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
claude plugin marketplace add benhook1013/FireController#plugin
claude plugin install firecontroller@firecontroller
```

Then turn on auto-update for the marketplace (`/plugin`, Marketplaces tab), or set `"autoUpdate": true` on its `extraKnownMarketplaces` entry in `~/.claude/settings.json`. Third-party marketplaces do not auto-update by default. Claude Code refreshes auto-updating marketplaces in the background of an interactive session; `/reload-plugins` or a new session loads the update. `claude plugin update firecontroller@firecontroller` updates at once.

Codex CLI and the Codex app (both read the same `~/.codex` home; on Windows with WSL agents, the WSL home):

```sh
codex plugin marketplace add benhook1013/FireController --ref plugin
codex plugin add firecontroller@firecontroller
```

Codex does not refresh Git marketplaces by itself. `codex plugin marketplace upgrade firecontroller` updates the marketplace and the installed plugin together; a deploy runs it on the deploying machine. On another machine, run it after a deploy or from a timer. A Codex home the deploying machine cannot run `codex` for, such as a Windows Codex reached from WSL, keeps deploy-managed skill copies instead (a `codex-legacy` scope in the deploy settings' `clients.skills`): they update with every deploy and need no timer. New sessions load the update; open Codex app chats need `codex app-server daemon restart`.

Use your own repository and branch for a self-hosted instance. Remove hand-installed copies of the same skills after installing (for example `~/.claude/skills/firecontroller-*`, `~/.agents/skills/firecontroller-*` or `~/.codex/skills/firecontroller-*`), since hosts list both and do not merge them.
