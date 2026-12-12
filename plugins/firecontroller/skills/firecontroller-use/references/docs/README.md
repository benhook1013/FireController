# Design and Delivery

**In short:** this is the index of FireController's design and feature documents. For a quick start, read the [README](https://github.com/FireController-FireDevOps/FireController/blob/efcba583b60560da151775f81985013d8e7863c5/README.md), the [onboarding guide](onboarding.md) and the [browser guide](browser-guide.md) first. The rest of this page is the detailed reference.

## Implementation status

The service implements project-scoped jobs, durable messages and native CLI/hosted review orchestration, with profile-bound CLI and MCP clients. The embedded browser provides jobs, workers, conversations and review inspection; see the [local API](local-api.md), [browser guide](browser-guide.md) and [execution contract](review-execution.md) for exact boundaries. The [delivery plan](delivery.md) records proof and unfinished work. This project now uses the native service for development coordination and reviews; the former website remains a frozen visual reference. Actual own-project CLI/Hosted completion, finalization, browser publication and same-attempt recovery are recorded at the execution owner; the selected installation and bounded qualification are recorded in the delivery plan. GUI feedback continues through ordinary iteration rather than a completion gate.

## Documents

- [Shared project experience](shared-project-experience.md): friendly addresses, one public/private entry point, linked approved summaries and text-first agent onboarding.
- [Job summaries](job-summaries.md): optional audience-facing prose with independent revision/history and explicit publication selection.
- [Everyday-use skill](../../SKILL.md): existing worker connections, context recovery and handoffs.
- [Review skill](../../../firecontroller-reviews/SKILL.md): existing review-tool mechanics, loaded separately from ordinary coordination.

- [Worker contact](worker-presence.md): authenticated agent calls and quiet waits, separate from job state and model progress.

- [Delivery and Project website](browser-experience.md): default worker lanes and review queue, merge-head hero and flexible editorial project presentation.

- [Legacy adoption](legacy-adoption.md): optional source-specific tooling, selected retention and guarded native historical coordination imports, with explicit implementation gaps.
- [Unfinished adoption obligations](adoption-obligations.md): native source-bound finding, route and unsettled-result holds, explicit resolution and minimum-only policy; source-owner export and installed cutover proof remain separate.
- [Stored review fronts](review-fronts.md): bounded verified source frames, current local channel assessment and honest browser front/queued/closed labels.
- [Automatic GitHub observation](github-observation.md): service-owned PR/CI updates and pickup of Hosted reviews started directly on GitHub, independent of review requests.
- [PR inbox notifications](review-notifications.md): durable review-ready and PR merge/close messages, automatic worker following and persistent opt-out.
- [Per-PR review rounds](review-round-controls.md): retained round limits, taper, channel closure and independent queue scheduling for adoption.
- [Review scheduling](review-scheduling.md): optional automatic Hosted/CLI requests and per-PR pauses over ordinary admission and execution.
- [Public project website](public-site.md): shareable project showcase, publication selection and the public/private field boundary.
- [Project presentation and metadata](project-presentation.md): selected appearance records, semantic theme validation and isolated live project updates.
- [Operator variables](operator-variables.md): opaque administrator-set key/value strings, instance-wide with optional project overrides, read by agents and shown by `doctor`.
- [Project map](project-map.md): revisioned workstreams, return points and explicit job references, with implementation status at the owner.
- [Project tracking](tracking.md): milestones, status-bearing items and typed links with cheap keyed writes and an optional revision guard.
- [Browser session renewal](browser-session-renewal.md): activity-based cookie renewal, scoped authority and lost-response recovery.
- [Browser guide](browser-guide.md): embedded UI, connection privacy and build/proof limits.
- [Browser coordination views](browser-coordination.md): explicit note/history and worker pause/focus views over the existing read contracts.
- [Development](development.md): implemented profile-bound CLI reads/mutations, build/check commands, and current proof limits.
- [Database retention](database-retention.md): archived history windows, receipt expiry, bounded local maintenance and dry-run qualification.
- [Managed backups](backups.md): verified local bundles, managed scheduling/retention and inactive restore, with activation limits.
- [Operator artifact retention](https://github.com/FireController-FireDevOps/FireController/blob/efcba583b60560da151775f81985013d8e7863c5/tools/deploy/artifact-retention.md): opt-in bounded cleanup of verified redundant local operation copies, with producer/consumer leases; separate from backup retention and not automatically installed.
- [Offsite backups](offsite-backups.md): optional rclone transfer, independent retention, private connection setup and verified recovery.
- [Instance health](instance-health.md): detected instance problems, operator inbox notices, critical phone pushes and the weekly restore proof.
- [Provider resumption](provider-resumption.md): explicit operator reconciliation, retained-work abandonment and release after restore; implementation and proof status are recorded at that owner.
- [Build publication and deployment](releases.md): tested GHCR images, native client bundles and explicit rollout limits.
- [Skills plugin](plugin.md): install the FireController skills in Claude Code and Codex and keep them matched to the server.
- [Container runtime](container-runtime.md): Linux/amd64 image, Git HTTPS dependencies, private volumes and optional operator review capabilities.
- [Hosting and HTTPS](hosting.md): local/remote deployment, infrastructure-owned certificates, persistence and executed hosted proof.
- [Quiet agent message wait](message-wait.md): selected bounded CLI/MCP subscription behavior, output and host proof limits.
- [Incoming message events](message-events.md): scoped inbox snapshots, replay and bounded waits.
- [Local MCP tools](mcp.md): bound read/write stdio tools and protocol/host proof limits.
- [Remote MCP](remote-mcp.md): opt-in Streamable HTTP, worker-bound credentials, and Claude.ai qualification.
- [Project management](local-api.md): explicit project-scoped management grants, bound credential administration and supported operation discovery; [architecture](architecture.md#projects-and-actors) keeps instance administration separate.
- [Local API](local-api.md): implemented coordination endpoints, bootstrap and limits.
- [Retained review history](review-history-growth.md): lifetime growth, original producers, immutable versions and bounded transfer/read requirements.
- [Project review activity](review-activity.md): one provider-free read of hourly Hosted/CLI totals, ended-attempt diagnostics and retained-history coverage.
- [Native review workspace](review-workspace.md): stored queue, PR/run history, findings, fix proof and explicit project-management observations.
- [Public review checkpoints](review-publication.md): automatically queued finalized source summaries, durable posting intent and recovery without blind reposting.
- [Observed review readiness](review-readiness.md): explicit thread/merge-state collection and provider-free combined assessment.
- [Required CI observations](review-ci.md): explicit collection, current workflow identity and compact stored assessment.
- [Provider observations](provider-observations.md): bounded raw reads, parent/history lookup and Hosted format decoding, separate from native persistence.
- [Waiting for CI](ci-wait.md): quiet multi-PR waits for pinned comparisons, final-branch gates and shared webhook observation.
- [Subagent reviews](subagent-reviews.md): normal worker recording, guarded findings/fix updates and shared review history without provider execution.
- [Native review evidence controls](review-controls.md): explicit retained capture reads, guarded finding decisions, fix references and source finalization.
- [Same-project finding routes](review-routes.md): immutable source counts, receiving decisions/fix proof, guarded rerouting and incoming-policy holds.
- [Ended review settlement](hosted-settlement.md): guarded project-writer recovery after verified external termination or explicit Hosted abandonment, preserving evidence and preventing automatic reposts.
- [Operation discovery](review-operations.md): bounded provider-free recovery of pending operations and lost receipts.
- [Native review execution](review-execution.md): durable operations, provider adapters, isolated workspaces and the remaining dispatch/cutover boundary.
- [Source preparation retries](source-preparation-retry-design.md): bounded retained rate-limit waits, shared credential throttling and backup/helper compatibility.
- [Source refresh and observed policy](review-source.md): explicit background source reads, retained observations and provider-free policy assessment.
- [Job state](job-state.md): one current progress record, partial updates, default working-context reads and existing-data conversion.
- [Job checklists](job-progress.md): optional ordered plans with guarded history.
- [Project lifecycle](project-lifecycle.md): manager-run project registration, sharing existing logins and connectors, archive, restore and delete with a snapshot.
- [Worker retirement](worker-retirement.md): guarded retirement after unfinished jobs, notes and messages are settled, with retained history.
- [Worker pause state](worker-pause.md): explicit coordination pause independent of job status, focus and execution.
- [Worker wake-ups](worker-wake.md): where each worker's agent lives, and the local helper that wakes it.
- [Project roles](project-roles.md): named responsibilities (contact, review-queue-owner, any slug) that each point at one worker; message a role or a job.
- [Worker role brief](worker-role.md): one standing free-text 'who I am and how I work' per worker, loaded by doctor.
- [Worker primary job](worker-focus.md): selected optional resume-focus contract, independent of concurrent jobs and status.
- [Deferred notes](notes.md): scoped reminder/source records, compact reads and guarded history; the owning contract records validation status.
- [Suggested agent workflow](agent-workflow.md): optional working practices for project instructions and a usage skill, separate from tool contracts.
- [Product scope](product.md) defines the requirements.
- [Architecture](architecture.md) owns service boundaries, project isolation, storage, and provider observation rules.
- [Agent and client contract](agent-client.md) owns profiles, tool calls, subscriptions, cancellation and reconnect semantics.
- [AI usability](ai-usability.md) owns output budgets, agent interaction patterns, and attention-cost proof.
- [Prepared map import](map-import.md): additive map preview/application, stable source mappings and private provenance/history.
- [Selected history collection](history-collection.md): bounded GitHub acquisition, durable source captures and explicit resume; implementation and proof status are recorded at the owner.
- [Prepared review import](review-import.md): scoped project-management preview/apply of complete exports or bounded additive mixed-producer batches, with explicit implementation and proof status.
- [Onboarding](onboarding.md) owns AI-guided project setup and historical import; the bundled [onboarding skill](https://github.com/FireController-FireDevOps/FireController/blob/efcba583b60560da151775f81985013d8e7863c5/skills/firecontroller-onboard/SKILL.md) guides the supported setup.
- [Review orchestration](reviews.md) owns reusable review invariants and configurable policy.
- [Acceptance and performance](acceptance.md) defines observable proof requirements.
- [Inherited evidence](inherited-evidence.md) records source provenance and disposition of existing behavior and tests.
- [Source-pass adjudication](source-review.md) records independent extraction coverage and the main worker's evidence-backed decisions.
- [Design decisions](decisions.md) records the selected technical direction and remaining implementation selection work.
- [Behaviour register](behaviour-register.md) lists behaviours Ben decided, each pinned to a test; breaking one needs Ben's OK.
- [Delivery plan](delivery.md) records implementation sequence and actual validation status.
- [Proof records](records) keep each contract's past executed proof, QA upgrades and validation narratives, linked from that contract's last section. They are history, not contract text.

Public documentation must not contain live messages, private job briefs, credentials, installed user paths, or provider captures. Historical code references use the pinned public source snapshot.
