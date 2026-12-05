# Live Browser and Project Presentation

## Implementation status

The service embeds project connection, workers, jobs/full briefs and incoming conversations with live updates. Browser actions follow the signed-in credential automatically. The simplified connection flow passes focused service race tests, all browser checks, actual packaged browser proof and installed HTTPS QA checks. Physical-device behavior and operational cutover remain separate. The [browser guide](browser-guide.md) records its implemented boundary, build and proof limits. The [native review workspace](review-workspace.md) provides stored review queue/history/findings. The [project map](project-map.md) adds revisioned workstreams, return points and explicit job references; its owner records current validation. Revisioned [project appearance and live metadata](project-presentation.md) are implemented with focused and packaged proof; the explicit browser-action boundary below adds messaging and appearance controls. The separate opt-in [public website](public-site.md) implements approved anonymous content and an independent public update feed; its owner records validation and deployment limits. This contract replaces the legacy private refresh/render/publish cycle after a separately reviewed migration.

## Target application

The service serves embedded application assets. The browser reads the same project-scoped API as agents and subscribes to authorized changes. Job, conversation, map, and PR detail routes render from service records rather than generated per-PR HTML files. Opening or refreshing a page does not silently call GitHub or sync provider captures.

Initial views include project selection, worker lanes and history, job detail with current brief and checkpoint, inbox conversations and individual handling actions, project maps, review queue and PR evidence details, and project settings. Loading, disconnected, stale-observation, provider-error, permission, and empty states are explicit. Server-confirmed mutations update the view; an optimistic display cannot claim successful persistence before the receipt.

## Frontend deployment updates

`GET /browser-build.json` (and body-free `HEAD`) is a public, provider-free, `no-store` description of the embedded entry JavaScript and stylesheet fingerprint paths, validated against the embedded files. It exposes no source revision, backend version, session or project data. Backend-only deployments that retain those paths do not cause browser reloads.

Each tab compares this description with the scripts and styles loaded in its current document, including on its first check. Successful public or private stream attachment/reconnection, returning to a visible tab and window focus schedule coalesced checks with five-second request deadlines. There is no deployment polling timer or service worker. Invalid manifests, missing build files and transient rollout failures leave the current application usable until another lifecycle event retries.

When a frontend update is detected, a visible tab reloads its current URL automatically when it has no active draft editor, unsent draft, pending connection or unresolved browser action. Settings compare edits with the loaded or successfully saved draft; populated unchanged controls and navigation/worker selectors are not unsent drafts. Pending and uncertain actions retain their original in-memory recovery context and block both automatic reload and the small **Update available** control. Finish or clear edits and resolve actions to permit the update; the control does not discard work. Ordinary reload/close uses the browser's unsaved-work warning for drafts and unresolved actions.

Before reloading, the existing reading-position mechanism saves stable queue/delivery landmarks and relative offsets. The current history entry also retains queue cursor trails and their snapshot selector, plus the number of loaded Delivery continuations, scoped to the instance, project, session and selected worker. Queue windows retain at most twenty pages; Delivery reconstructs at most twenty expansions from a fresh first page before its reading region becomes ready. Same-path hash navigation copies the visible window into its new entry; returning to an entry restores its own saved window. These selectors and offsets contain no credentials, record bodies, drafts, messages or action recovery keys.

The **Review queue** jump links use `#review-queue-head`, resolved from the current first queue page on navigation or browser reload. Completed and closed entries are skipped; an unknown or unloaded head falls back to the queue heading rather than guessing. These jumps start at the current page and take precedence over saved reading offsets. Once positioned, background data updates preserve the reader's position until another navigation. Explicit `#review-pr-N` links continue to select that specific loaded PR.

**Next** and **Previous** in the review queue and queue history align the new PR list below the header once the replacement page loads, including when Routed Findings appears above the list.

A rejected saved queue cursor returns to the first page with a notice. Failed Delivery reconstruction stops at the successfully loaded prefix and displays the continuation error. When the ready region no longer contains any saved landmark, restoration releases the missing anchor rather than waiting forever. Windows beyond the retained bounds, failed history writes and other noninitial pagers defer updates with instructions to return to the first page or refresh loaded work. The URL, browser session and selected worker restore normally. A tab-local target marker prevents repeated automatic reloads if a rollout serves a stale index. When tab storage is unavailable, the explicit safe update control remains available for an otherwise restorable window. Session expiration and revoked credentials still follow ordinary connection recovery.

## Project presentation

Retain the refined existing dashboard's look and feel as the default wherever the new browser has equivalent structure: red fire theme, typography, hero, compact review pills, worker lanes, and information density. Rebuilding the service is not a reason to redesign those working views. Adapt the presentation where new structure requires it, and verify the result visually at desktop and narrow widths. The defaults remain customizable project settings rather than fixed project identity.

Review summaries and PR history keep Hosted and CLI progression in separate channel groups, with all retained rounds ordered chronologically. Compact pills show found/accepted/routed counts and age, with explicit detail links. Manual and subagent evidence has separate groups. This preserves the ability to see a declining finding trend without mixing independent review cycles. A historical trend does not establish taper or readiness: those labels require the actual configured policy and applicable evidence. Presentation changes must preserve these useful interactions or explain the concrete behavior that requires a different view.

Each project owns its display name, page and section headings, theme colors, and branding configuration. Headings and colors are data-driven settings, not constants tied to an originating project. A profile's project selection does not modify another project's appearance.

Store a versioned, revision-guarded presentation record with semantic theme tokens such as background, surface, text, accent, and status colors. Validate supported values and length bounds; do not accept arbitrary CSS, JavaScript, or HTML. Render names and headings as text. Preserve visible focus, readable contrast, and non-color status labels when customizing colors.

Appearance changes emit project-scoped events. Existing views update without a static rebuild; a fallback theme keeps the app usable if optional presentation fields are absent. Asset upload and logos need bounded sizes, content-type validation, and a separate authorization contract before being implemented.

The browser includes a small “Powered by FireController” attribution linked to the public repository so users can discover and adopt the tool. Project branding remains the primary presentation. Platform attribution does not appear in agent JSON responses or create repetitive tool-output notices.

The [project map contract](project-map.md) owns workstreams, return points, stable phases, history and job references.

The [presentation and project-metadata contract](project-presentation.md) owns the concrete settings, validation, scoped live updates and reset behavior.

## Legacy disk inputs

The inspected current private website documents `status.json` as runtime configuration and `progress.json` as editorial structure, while mutable jobs and map state are already stored in controller SQLite. However, the retained map importer also reads legacy lanes, tasks, next steps, blockers, and brief provenance from a status input. Do not classify all historical status files as configuration-only. The site generates HTML, reads external tracker Markdown, and can synchronize completed hosted-review captures during refresh. This establishes a classification starting point, not a complete inventory of every private file.

Move application-owned map names, phases, descriptions, headings, links, and appearance into revisioned service records. Keep deployment selectors and credentials as protected operator configuration. Treat generated pages as disposable outputs. External tracker integration remains an adapter; a private filesystem path is not portable public project metadata.

A migration inventory must enumerate actual JSON readers and writers, retained data, selected runtime files, and authority before cutover. Preview import is read-only; applying an import is explicit and idempotent, records source provenance, and never overwrites a newer application revision silently. Do not copy private JSON or site source into the public repository without an explicit content and rights decision.

## Privacy and public status

Authenticated project access is the default. Briefs, detailed updates, checkpoints, notes, messages, credentials, session identifiers, and provider captures are private. Public projection is a separate field allowlist with project opt-in, not a JSON dump or an authenticated response with links removed.

Private browser connections use the explicitly attenuated [browser session API](local-api.md#browser-sessions); the [browser guide](browser-guide.md#connect-and-navigate) owns reload, tab isolation and disconnect behavior. Raw API credentials never enter browser storage; only connection metadata is retained per tab.

The [public project website contract](public-site.md) requires the shareable site to consume only the public projection and separate public events; static export remains optional. Private routes, identifiers that reveal private connections, note bodies, and detailed review captures are excluded. Safe Markdown rendering escapes raw HTML and rejects unsafe URL schemes. External images and artifact links require explicit handling rather than unrestricted embedding.

## Explicit browser actions

Signing in automatically enables only the browser actions permitted by the original credential and its current project grants. A reader gets a read-only view. Writers and managers get the controls described in the [browser session API](local-api.md#browser-sessions); that API owns the exact route allowlist. The [project lifecycle contract](project-lifecycle.md) describes the separately guarded project and worker administration actions. Signing in itself performs no mutation, and a session with a read-only ceiling does not gain writes when the original credential is promoted.

Session creation takes only `session_id`; callers do not select permissions. Its response and an authenticated `GET /api/v1/projects/{project_id}/browser-session` return `allow_writes` and `can_edit_presentation` alongside session identity and expiry. The encrypted session pins the initial effective write and administrator-presentation allowances. Effective capabilities are the intersection of those allowances and current credential/grants; promoting a credential later does not broaden an existing session. Reconnect explicitly to gain newly granted controls. The server rechecks credential/grants, expiry and project scope on every operation and inside mutations. UI metadata never grants authority. Resume reads current capabilities rather than silently promoting a tab or relying on stored capability flags.

Cookie-authenticated changes on the supported routes require an exact same-origin `Origin` and reject cross-site fetch metadata. Requests must present the session selector and expected instance; routes requiring worker attribution also need the selected worker. Read requests remain scoped to the current project, including when the browser session can perform supported writes. Forwarding headers do not weaken origin checks or cookie security.

Actions occur only after explicit user interaction. Inbox reads never mark messages seen or handled. Acknowledging establishes both seen and handled state under existing recipient checks. Sending a reply preserves the selected conversation reference. Switching worker/project cancels local action views; no late result can update another scope. Keep the exact key and selected body/worker for uncertain-outcome retry; cancellation or a lost response does not prove that nothing committed. Do not create another idempotency key merely because a response was lost.

A private Settings view edits the complete validated project-presentation record with an observed revision and explicit key. It reports revision conflicts and lets the user reload/reconcile without overwriting another edit. Presentation changes do not publish or edit the separately approved public website. Permission or recipient failures on an action leave an otherwise readable connection intact; expired/revoked credentials or an instance mismatch still end access. Executed functional proof covers explicit attenuation, unsupported routes, CSRF, recipient rules, retry, expiry/revocation and scoped UI behavior. The [browser guide](browser-guide.md) owns the recorded full and packaged validation; installed deployment, human GUI acceptance and migration are separate boundaries.
