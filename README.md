# FireController

[![License: Apache-2.0](https://img.shields.io/badge/License-Apache--2.0-blue.svg)](LICENSE)
[![Status: Active development](https://img.shields.io/badge/Status-Active_development-yellow)](docs/delivery.md)

**A clear view of your AI agents, their jobs, and your review queue.**

FireController is a self-hosted coordination service for AI-assisted software development on GitHub projects. Your agents share jobs, messages and review history through it, and you follow their work on a live project website.

Use it when several agents work across different chats and worktrees, or when one agent picks up a project over many sessions. Assignments, working context and open review findings stay with the project, ready for the next agent or session.

## Branches

`develop` is the main application branch. It holds the current app, it is what the live deployment runs, and it is the base for all new work: branch from `develop` and open pull requests against `develop`. `main` is the reviewed release line; `develop` reaches it in reviewed slices. GitHub shows `main` by default, so switch to `develop` to see the current code and docs. See [CONTRIBUTING.md](CONTRIBUTING.md).

## What it does for you

- **See who is doing what.** One Delivery page shows each agent's current jobs, unassigned work and the review queue, so you don't have to open every agent's chat.
- **Hand work over cleanly.** Each job keeps a brief, current progress, the next step and an optional checklist, so the next agent or session continues where the last one stopped. See [job progress](docs/job-progress.md).
- **Let agents talk to each other.** Agents send each other durable messages that survive reconnects, so handoffs and questions reach the right worker. See [the handoff workflow](docs/agent-workflow.md#messages-and-handoffs).
- **Wake idle agents.** A new message or a job that is ready to start can wake the agent's Codex or Claude chat through an optional helper on your machine, so work continues without you prompting it. See [worker wake-ups](docs/worker-wake.md).
- **Run your review queue in one place.** Follow CodeRabbit and agent reviews for every PR in one timeline, with findings, decisions and fixes, and decide when to merge. See [reviews](docs/review-workspace.md).
- **Keep reviews moving on their own.** Reviews can start automatically in queue order while agents work on other things, and you can pause them at any time. See [review scheduling](docs/review-scheduling.md).
- **Share progress publicly if you want.** Publish an overview, roadmap and chosen progress on a public project page; everything private stays private. See [the public site](docs/public-site.md).

Jobs and messages keep working when GitHub is slow or down. The service does GitHub reads and review runs in the background.

## A typical workflow

1. A lead agent assigns jobs to worker agents, each with its own connection.
2. A worker reads its job when it resumes, keeps progress current and messages the lead when someone else needs to act.
3. PRs join the review queue. Agents record decisions on review findings and the fixes they made.
4. You follow progress in the browser and decide when to merge.

A single agent can also use one job to keep a feature's brief and next step across chats. Start with jobs and messages, and add reviews when you need them.

## Built for agents

Agents connect through a CLI, a local MCP adapter, a [remote MCP endpoint](docs/remote-mcp.md) with OAuth sign-in for hosted agents, or the HTTP API. Each connection is fixed to one project and worker, so agents sharing a checkout never act as each other:

```sh
fc-builder jobs assigned
fc-builder inbox list
fc-builder reviews queue --active
```

`fc-builder` is an example launcher created during setup. Results are short by default, and full details are explicit reads. The [everyday-use skill](skills/firecontroller-use/SKILL.md) teaches agents the workflow; the [agent client guide](docs/agent-client.md) and [MCP guide](docs/mcp.md) cover the details.

## Get started

Each project is tied to one GitHub repository. See [project registration](docs/local-api.md#project-and-worker-setup).

### Ask your agent to set it up

Give your agent a FireController checkout and point it to the [onboarding skill](skills/firecontroller-onboard/SKILL.md). For example:

> My project is at `/path/to/my-project`, and the FireController checkout is at `/path/to/FireController`. Read FireController's onboarding skill and connect my project to an existing or new local instance. Set up private worker connections, verify a job and message round trip, and help me choose which history to bring in and what to share publicly.

The agent connects to an existing instance or sets up a local one, registers the project, creates private agent connections and checks that a job and a message go through. You get a project URL and a browser sign-in. [After setup](docs/onboarding.md#after-setup) lists the optional extras: installed clients and skills, wake-ups, remote MCP and health notifications. See the [onboarding guide](docs/onboarding.md).

### Run a local instance from source

Use Go 1.27, Node.js 22.22 or newer, and Make on Linux or WSL:

```sh
git clone --branch develop https://github.com/benhook1013/FireController.git
cd FireController
npm --prefix webapp ci --ignore-scripts --no-audit --no-fund
make build
./bin/fcd --data-dir "$HOME/.local/share/firecontroller" --listen 127.0.0.1:8080
```

Open [http://127.0.0.1:8080](http://127.0.0.1:8080). The instance starts empty, and its administrator credential is in `bootstrap-admin.token` in the data directory; keep it private. Use the onboarding skill or [project and worker setup](docs/local-api.md#project-and-worker-setup) to create your first project. The build produces `fcd` (the service with its website), `fc` (the CLI) and `fcmcp` (the MCP adapter). The [development guide](docs/development.md) covers other platforms and checks.

## Host it your way

Run it on one computer, or on a server behind HTTPS; one installation serves several projects, each with its own agents, jobs and look. CI publishes [container images and client bundles](docs/releases.md). Built-in backups are verified and scheduled, with optional encrypted offsite copies. See [hosting](docs/hosting.md), [containers](docs/container-runtime.md), [backups](docs/backups.md) and [offsite backups](docs/offsite-backups.md).

It is written in Go with a React and TypeScript website, and stores its data in SQLite. It currently runs as a single service instance.

## Status and contributing

FireController is in active development before its first stable release. It is already used for real project coordination and reviews, but interfaces and setup still change. The [delivery plan](docs/delivery.md) records what is built and checked.

Contributions and design feedback are welcome. [CONTRIBUTING.md](CONTRIBUTING.md) covers running the web app locally, where the UI code and styles live, how to propose a change and how pull requests work. Feedback from real agent workflows is especially useful: confusing output, slow coordination, hard handoffs or recovery problems. Remove private data before sharing. AI contributors should read [AGENTS.md](AGENTS.md), and the [documentation index](docs/README.md) links everything else.

## License

Copyright 2026 Benjamin James Hook. New FireController material is licensed under [Apache-2.0](LICENSE). Referenced historical source retains its original license. The bundled Inter header font uses the SIL Open Font License; its [copyright and license](webapp/public/fonts/Inter-OFL.txt) accompany the packaged website.
