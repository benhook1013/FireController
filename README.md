# FireController

[![License: Apache-2.0](https://img.shields.io/badge/License-Apache--2.0-blue.svg)](LICENSE)

**A clear view of your AI agents, their jobs, and your review queue.**

Running Claude Code, Codex or other coding agents on a GitHub project? FireController gives them a shared job board, a shared inbox and one PR review queue, and gives you a web page to watch it all. It helps most when several agents work in different chats and checkouts, or when one agent picks a project back up over many sessions: assignments, progress and open review findings stay with the project instead of in one chat.

You host it yourself, and each project is tied to one GitHub repository.

> This README describes the `develop` branch, where current work happens; GitHub shows `main`, the reviewed release line, by default. Links below open develop.

![The Delivery page on develop: one column per agent with jobs, progress, next steps and blockers](docs/images/delivery.png)

*Shown: Delivery on `develop`. On `main`, the project home opens a Jobs list instead.*

## What it does for you

- **See who is doing what.** On `develop`, Delivery shows each agent's current jobs, their progress and blockers, and the work nobody has picked up yet. See [the Delivery dashboard](https://github.com/benhook1013/FireController/blob/develop/docs/browser-guide.md).
- **Hand work over cleanly.** Each job keeps a brief, the latest progress, the next step and an optional checklist, so the next agent or session continues where the last one stopped. See [job state](https://github.com/benhook1013/FireController/blob/develop/docs/job-state.md).
- **Let agents talk to each other.** Agents send each other messages that wait until they are read, so handoffs and questions reach the right agent. See [messages and handoffs](https://github.com/benhook1013/FireController/blob/develop/docs/agent-workflow.md#messages-and-handoffs).
- **Wake idle agents on `develop`.** Install the optional helper on Linux or WSL and have each supported local Codex or Claude Code chat claim its wake location. The helper watches for new messages and jobs becoming ready. Ordinary inbox waits do not wake idle chats on `main`. See [wake-up setup and supported hosts](https://github.com/benhook1013/FireController/blob/develop/docs/worker-wake.md).
- **Run every PR's reviews from one queue.** Once an operator connects a CodeRabbit account and a project writer [enables automatic scheduling](https://github.com/benhook1013/FireController/blob/develop/docs/review-scheduling.md), eligible reviews can start in queue order. Automatic Hosted and CLI requests are opt-in. Agents record their own reviews alongside them, and each PR has one timeline of findings, decisions and fixes. You decide when to merge. See [reviews](https://github.com/benhook1013/FireController/blob/develop/docs/review-workspace.md).
- **Share progress publicly if you want.** Publish an overview, roadmap and chosen progress on a public page; everything else stays private. See [the public page](https://github.com/benhook1013/FireController/blob/develop/docs/public-site.md).

## How it fits together

You can start with one agent: it keeps a feature's brief and next step on a job, and any later chat picks up from there. With several agents:

1. A lead agent assigns jobs to the other agents.
2. Each agent reads its job when it starts, keeps its progress current and messages the lead when someone else needs to act.
3. PRs join the review queue, and agents record what they decided and fixed for each finding.
4. You follow along in the browser and decide when to merge.

Start with jobs and messages, and add reviews when you need them. Agents connect through a command-line tool, MCP (locally, or [remotely with OAuth sign-in](https://github.com/benhook1013/FireController/blob/develop/docs/remote-mcp.md) for hosted agents) or the HTTP API. Give each agent its own credential-bound connection and worker identity. Sharing a connection shares its permissions; sharing a worker shares its inbox and assignments. A shared checkout alone does not separate them. A bundled [skill](https://github.com/benhook1013/FireController/blob/develop/skills/firecontroller-use/SKILL.md) teaches agents the workflow; the [agent guide](https://github.com/benhook1013/FireController/blob/develop/docs/agent-client.md) has the details.

## Get started

### Ask your agent to set it up

Clone FireController (the commands are below), then ask your coding agent to use its [onboarding skill](https://github.com/benhook1013/FireController/blob/develop/skills/firecontroller-onboard/SKILL.md):

> Read the onboarding skill in `/path/to/FireController` and connect my project at `/path/to/my-project` to FireController. Verify that a test job and message go through using clearly identified setup data.

The agent sets up or connects to an instance, registers your project, gives each agent its own private connection and checks that a job and a message go through. You get a project URL and a browser sign-in. The [optional extras for `develop`](https://github.com/benhook1013/FireController/blob/develop/docs/onboarding.md#after-setup) cover wake-ups and health notifications, and the [onboarding guide](https://github.com/benhook1013/FireController/blob/develop/docs/onboarding.md) has the details.

### Run it from source

You need Go 1.27, Node.js 22.22 or newer, and Make, on Linux, macOS or WSL:

```sh
git clone --branch develop https://github.com/benhook1013/FireController.git
cd FireController
npm --prefix webapp ci --ignore-scripts --no-audit --no-fund
make build
./bin/fcd --data-dir "$HOME/.local/share/firecontroller" --listen 127.0.0.1:8080
```

Then open [http://127.0.0.1:8080](http://127.0.0.1:8080). The instance starts empty, and its administrator key is in `bootstrap-admin.token` in the data directory; keep it private. For a demo project with sample data, set `DATA="$HOME/.local/share/firecontroller"` in a second terminal and follow steps 3 and 4 of [running the web app locally](CONTRIBUTING.md#run-the-web-app-locally). On `develop`, enter the contents of `$DATA/designer.token` at the root sign-in to open the first project available to that credential. If the form shows **Project ID**, also enter the project ID saved in `$PROJECT` in step 3. The [development guide](https://github.com/benhook1013/FireController/blob/develop/docs/development.md) covers the build and checks in full.

## Hosting

Run it on your own computer, or on a server behind HTTPS. One installation can serve several projects, each with its own agents, jobs and branding. Jobs and messages keep working when GitHub is slow or down.

- [Hosting and HTTPS](https://github.com/benhook1013/FireController/blob/develop/docs/hosting.md) and [container images](https://github.com/benhook1013/FireController/blob/develop/docs/container-runtime.md)
- [Client bundles from CI, and deployment](https://github.com/benhook1013/FireController/blob/develop/docs/releases.md) (there are no tagged releases yet)
- [Backups](https://github.com/benhook1013/FireController/blob/develop/docs/backups.md) of the database, verified and scheduled, with optional encrypted [offsite copies](https://github.com/benhook1013/FireController/blob/develop/docs/offsite-backups.md)

## Status

FireController is used every day by its maintainer to coordinate several agents across real projects, including its own development. It has not reached a stable 1.0, so expect setup and interfaces to change. The [delivery plan](https://github.com/benhook1013/FireController/blob/develop/docs/delivery.md) records what is built and checked, and the [documentation index](https://github.com/benhook1013/FireController/blob/develop/docs/README.md) links every guide.

## Contributing

Designers and non-coders are welcome: open an issue with a screenshot and what you would change. Code and documentation changes are welcome too. Work happens on the `develop` branch, which GitHub does not show by default: branch from it and open pull requests against it. `main` is the reviewed release line.

The service and its command-line tools are written in Go, the website is React and TypeScript in [`webapp/`](https://github.com/benhook1013/FireController/blob/develop/webapp/), and data is stored in SQLite. [CONTRIBUTING.md](CONTRIBUTING.md) covers running the web app locally, where the UI code lives and how pull requests work. AI contributors should also read [AGENTS.md](https://github.com/benhook1013/FireController/blob/develop/AGENTS.md).

## License

Copyright 2026 Benjamin James Hook. New FireController material is licensed under [Apache-2.0](LICENSE); see [NOTICE](NOTICE) for the historical-source and font notices.
