# Hosting and HTTPS

**In short:** run `fcd` on one machine with a local data directory. To reach it from other machines, put an HTTPS reverse proxy in front of it; agents and browsers then use the HTTPS address. The rest of this page is the detailed reference.

## Supported boundary

One FireController service serves the API, live event transport and embedded browser. Local and remote installations use the same application and project permissions. Hosting remotely does not make private project data public. The [public project website](public-site.md) implements an explicit opt-in projection; private hosting or a service upgrade alone does not publish project data.

The current daemon accepts only loopback listeners. Remote deployment places a TLS reverse proxy in front of that listener. The Go CLI and local stdio MCP adapter can use an HTTPS service URL in their private profiles; a remote controller does not require a remotely exposed MCP endpoint. See [client binding](agent-client.md) and [MCP configuration](mcp.md#configure-one-agent-binding).

The [container runtime guide](container-runtime.md) provides the supported Linux/amd64 image build, Git HTTPS dependencies and private-volume run configuration. The image’s default command listens on `127.0.0.1:8081`; set the proxy upstream to the daemon’s actual `--listen` address. Native hosted reviews require Git even when no provider CLI is installed.

## A single authoritative installation

Plain HTTP browser connections use HTTP/1.1. Chromium typically limits an origin to six simultaneous connections; each open live view can retain one project stream and another for a selected inbox. Enough simultaneous live views can therefore block further browser navigation even while the API remains healthy. Close extra live views or serve the installation through a TLS proxy that negotiates HTTP/2, which multiplexes those streams. This is a browser transport constraint, independent of project authorization and the eight-session cookie-retention policy. A focused Chromium check reproduced six active HTTP/1.1 project streams blocking a seventh document, with direct API access still successful and navigation recovering after one view closed. The hosted deployment negotiated HTTP/2 in the corresponding check. Ordinary hidden-tab lifecycle behavior and physical-device limits were not established by that experiment.

Run one active service replica with SQLite on the server's local filesystem. One instance can serve multiple projects; each client retains its explicit instance, project, worker and credential binding. Clients use the API rather than opening the database or requiring a server checkout.

An installation may run on one personal computer or an always-on server. Keeping a local development installation does not make it a synchronized replica of a remote instance. Remote clients depend on network availability and latency; local benchmark results do not establish remote response times.

## Certificates belong to deployment infrastructure

Terminate HTTPS in a reverse proxy such as Caddy or an existing Kubernetes ingress. The infrastructure obtains and renews its certificate through its configured certificate manager. FireController does not implement ACME or require a particular hosting provider.

For a public hostname, configure DNS for the intended server and provision a publicly trusted certificate through that infrastructure. Browsers and agents verify the hostname and trust chain normally. A private LAN installation can instead use a private CA, but each accessing device must trust it explicitly. Never disable certificate verification as an installation step.

Keep project authentication enabled behind the proxy. Preserve the public Host header and forward authorization, instance, worker and browser-session selector headers unchanged; do not put credentials in URLs or proxy access logs. Both local and remote access follow the same server authorization checks. Forward Set-Cookie responses and browser cookies without exposing them in logs; the [browser session API](local-api.md#browser-sessions) uses Secure cookies on public hostnames even when the application receives loopback HTTP from its TLS proxy.

For a standalone host where Caddy owns the HTTP/HTTPS ports, the proxy configuration can be:

```caddyfile
controller.example.com {
    reverse_proxy 127.0.0.1:8081 {
        flush_interval -1
    }
}
```

Replace the example hostname with the operator's configured hostname. Existing ingress installations can provide the equivalent routing and certificate lifecycle. In Kubernetes, a proxy in the same pod can reach the daemon's loopback listener while exposing only the proxy through a ClusterIP service. The application data volume belongs only to the controller container. Keep the deployment separate from disposable preview namespaces and cleanup.

## Persistence, streams and updates

Use an owner-private persistent data directory and one controller writer. A deployment update must stop the predecessor before starting its replacement; a one-replica rolling deployment can still overlap writers, so use a replacement strategy that prevents that overlap. Readiness checks use `/readyz`; provider outages do not make local coordination unready.

Before reusing or moving a data directory, stop the predecessor and verify its
locally owned review processes have stopped as well. A replacement running as
PID 1 does not prove termination in the predecessor's process namespace.
A CLI attempt with unproven exit remains held after restart. Recorded exit proof
continues to free account execution capacity, while the attempt retains its PR
reservation until the result is settled. Preserve unreadable captures and inspect
the original attempt; neither a restart nor a filesystem read failure establishes
that it is safe to release the PR. A CLI run that the daemon itself cancelled,
with a recorded exit receipt, is settled automatically without credit.

A container with a read-only root filesystem also needs writable temporary storage for SQLite operations, including startup migrations. Mount a bounded temporary volume at `/tmp`; keep it separate from persistent data and proxy scratch files. The verified container configuration uses a controller-only 64 MiB memory-backed temporary volume while retaining the read-only root filesystem and non-root identity. A health check on an empty database does not prove that migrations of retained data can run under those filesystem constraints.

The implemented browser feed uses SSE over HTTPS. Disable response buffering and allow idle intervals longer than its fifteen-second transport keepalive at every proxy. Verify actual frame delivery through the deployed route; a successful page load alone does not prove streaming. The optional [remote MCP endpoint](remote-mcp.md) requires its own route and installed proxy proof. WebSocket transport remains unimplemented.

## One-command deploy and its settings

`python3 tools/deploy/deploy.py` deploys the clean, pushed `develop` head from the operator's machine over SSH. Concurrent deploys queue on the [machine lock](https://github.com/FireController-FireDevOps/FireController/blob/efcba583b60560da151775f81985013d8e7863c5/tools/ci/README.md#machine-lock); once a deploy holds it, it deploys the current `origin/develop` (which must still contain the commit it was started at), so a queued deploy never rolls back a newer one. It builds the image locally, imports it on the host, and `tools/deploy/deploy_host.py` snapshots the database, rehearses migrations on a copy, swaps the image and verifies it. After a verified deploy the same command brings this machine up to the deployed revision: it rebuilds the fc, fcd and fcmcp clients into `<clients root>/<revision>`, moves `current` to it, installs `~/.local/bin/fctl` pointing to `current/bin/fc`, moves launchers that pinned an older release to `current`, installs the operational skills, prunes old client releases, and rebuilds and restarts the [wake helper](worker-wake.md) when it is installed. Open chats keep their running `fcmcp` and loaded skills until restarted; the command says so. A local step that fails is reported and does not undo the server deploy.

The deployment does not interrupt an active backup. The helper-generation lease and the backup phase lock each have their own 20-minute wait by default; waiting for the former does not consume time from the latter. Set `--backup-lock-wait SECONDS` on `deploy.py` when the deployment's backup policy needs a different bound. A lock timeout stops before snapshot or replacement; wait for the backup and verify the live build before retrying.

`host`, `url` and `instance_file` are required. Every other setup-specific value has a default and can be changed in the JSON settings file, `~/.config/firecontroller/deploy.json` (or `--settings PATH`, or `FIRECONTROLLER_DEPLOY_SETTINGS`). Unknown keys are refused. `--host` still overrides `host`.

| Key | Default | Meaning |
| --- | --- | --- |
| `host` | required | SSH target of the server |
| `deploy_root` | `/root/firecontroller-deploy` | staging folder and deploy lock on the server |
| `data_root` | `/var/lib/firecontroller` | server data: database (`data/`), snapshots, backup helper (`operator-offsite-v1/`), health and restore-proof files |
| `instance_file` | required | file on the server holding the instance ID |
| `url` | required | public origin used to verify the rollout and by the heartbeat `/readyz` check |
| `kubectl` | `["k3s", "kubectl"]` | kubectl command on the server |
| `namespace`, `deployment` | `firecontroller` | Kubernetes namespace and deployment |
| `keep_snapshots` | `2` | pre-deploy database snapshots kept |
| `go` | Go on `PATH`, else newest `~/sdk/go*/go/bin/go` | Go used for the local clients and wake helper |
| `wake_unit` | `~/.config/systemd/user/fc-wake.service` | the wake helper is refreshed only when this unit exists |
| `clients` | see below | local client refresh |

`clients` takes `root` (default `~/.local/lib/firecontroller`; the refresh runs only when `<root>/current` is a link), `launcher_dirs` (default `~/.local/bin` and `~/.config/firecontroller`), `keep` (client releases kept, default 3; a release any launcher still names is never removed) and `skills`, a list of `{client, scope_root, managed}` scopes for `package-clients.py install-skills` (default: the Claude Code links under `~/.claude/skills` when present). For example, a Windows Codex app reached from WSL adds `{"client": "codex-legacy", "scope_root": "/mnt/c/Users/<name>"}`. `plugin` (`{"branch": "plugin", "remote": "origin"}`) publishes the [skills plugin](plugin.md) for each deployed revision and updates this machine's plugin installs; with the plugin installed, drop the matching `skills` scopes.

The SSH push is the current transport. Building the image in CI and having the server pull it from a registry is planned separately.

## Remote MCP route

Install and verify the [exact Nginx location](https://github.com/FireController-FireDevOps/FireController/blob/efcba583b60560da151775f81985013d8e7863c5/examples/remote-mcp.nginx.conf) for the canonical HTTPS host while remote MCP is still disabled in the daemon. Use the installation's loopback daemon port. Keep the outer ingress and proxy on the same Host and body limits, preserve the bearer header, forward `/.well-known/oauth-*` and `/oauth/*` to the daemon for [OAuth sign-in](remote-mcp.md#oauth-sign-in), and disable response buffering for this location. Allow 935 seconds for upstream reads. Sanitize or disable access and diagnostic logging for the route at every hop. A catch-all proxy route can otherwise forward `/mcp` as soon as the daemon enables it.

On the managed development host, use `python3 tools/deploy/deploy.py --remote-mcp-mode enable` after staging the proxy location. The rollout sets `--remote-mcp-origin` to the canonical HTTPS origin without editing the proxy configuration. Routine deployments omit the selector and preserve the existing daemon arguments. For a transport rollback, explicitly block `/mcp` at the proxy, verify denial and run the same deploy with `--remote-mcp-mode disable`. Remove the dedicated route only after the daemon flag is absent and the endpoint is disabled.

Optional [review-result waits](review-execution.md#collecting-review-results) can remain silent for up to 900 seconds. Every proxy must allow that selected wait plus the client/service margin before timing out response headers or upstream reads. For example, a 915-second upstream read timeout accommodates the maximum wait and its five-second request margin. Keep request-upload and header-reading limits independent. SSE keepalives do not protect a separate quiet result-wait request from a shorter proxy timeout.

Before relocating an instance, stop its existing writer, capture a consistent database snapshot and required private files, and verify integrity, identities and retained records at the destination. Switch clients only after destination checks pass and keep the predecessor stopped. A stale predecessor is not a rollback database after new writes reach the destination. The [architecture recovery contract](architecture.md#storage-operations-and-growth) owns disaster restore, credential rotation and fencing; a planned relocation is distinct from disaster restore.

Local [operator backup, inspection, inactive restore and managed scheduling](backups.md) are implemented. Remote/browser backup controls and automatic off-host transfer remain unimplemented. A migration backup does not establish an installed recurring backup policy or off-host durability.

## Startup schema migrations

`fcd --schema-migration-timeout DURATION` selects a positive startup budget of at most `24h`, defaulting to `30s`. The value is validated before filesystem work or operator credential loading. It applies separately to each versioned domain schema installation or upgrade, including that domain's migration statements, metadata update and backfill. Each domain receives a fresh budget; this is not a total daemon startup deadline or a change to base database initialization, live writes, HTTP requests, provider work or backup-command deadlines. The option is process-local and does not change stored configuration. Parent cancellation or an earlier parent deadline still stops the work.

Every domain migration remains one exclusive transaction, with complete retained-authority validation and no intermediate commits. A failed domain rolls back its new schema, derived rows and version metadata together; domains completed earlier in startup may already be committed. The daemon does not listen until all required schemas complete. A timeout after exclusive work begins reports `schema_migration_timeout`; admission or lock contention retains `overloaded`. Preserve the installation and diagnostics for investigation, especially if rollback cannot be confirmed. The timeout alone does not establish corruption.

A valid large retained history can exceed the default. After diagnosing the failure, confirming rollback and checking storage/resources, an operator can retry with an explicit larger budget, for example `fcd --data-dir /private/firecontroller --schema-migration-timeout 10m`. Allow the service manager or orchestrator enough startup time for all domains; the example is not a capacity guarantee. The failed domain restarts from the beginning and reruns all validation, rather than resuming or accepting partial work. Increasing the budget does not repair invalid retained authority, remove records, bypass validation or permit unbounded waits. Preserve the single-writer replacement strategy and the [validated backup and inactive-restore procedure](backups.md) when recovery is needed. Restarting with an unchanged insufficient budget or restoring identical over-budget data can repeat the failure.

## Optional history acquisition

A deployment may enable explicitly selected GitHub history reads with `--history-collection`, using the optional existing `--github-token-file`. This is independent of native review executable catalogs. The service remains the provider owner; clients enqueue selected work and read retained captures. Default deployments perform no collection. Restore holds apply before credentials or worker startup. See the [collection contract](history-collection.md) for bounded work, agent commands and proof limits.

## Proof records

Executed proof, QA and validation records for this contract are in [records/hosting.md](records/hosting.md).
