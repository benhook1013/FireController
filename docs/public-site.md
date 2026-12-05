# Public Project Website

**In short:** a project manager can publish a public page for a project, with an overview, roadmap and selected progress and review summaries, that anyone can open without signing in. Projects stay private until published, and private briefs, messages, notes and finding text are never shown. The rest of this page is the detailed reference.

## Implementation status

The service implements project-manager-controlled publication, a separate anonymous current/history API and public event stream, and an embedded public browser. Projects remain private until explicitly published. Both selected installed publications are now enabled from previewed exact map and job-summary revisions, with an optional derived worker lane. Focused SQLite, HTTP, SSE, backup and browser tests, full repository validation, packaged CLI/browser checks and actual installed anonymous/authenticated browser checks pass at the checkpoints below. This document owns the selected public/private boundary. The [browser contract](browser.md) owns the shared presentation and private application.

## Editorial presentation

Approved descriptions and ordered project-map selections render as safe Markdown narrative sections using the same prose presentation as the private [Project page](browser-experience.md#editorial-project-page). Generic sections need no phase/status/checklist fields. Empty optional editorial collections do not leave empty template cards. Publication preserves the selected public array order; private map position/content changes never republish implicitly. Raw HTML, arbitrary CSS and automatic external image/embed requests remain unavailable. Public field bounds, explicit approval, snapshot history and the allowlist below are unchanged.

## Sharing a project

One hosted service serves a public project website and the authenticated workspace at the same canonical `/projects/{handle}` address, as defined by the [shared experience](shared-project-experience.md). A project manager or instance administrator opts into publication and selects a stable public slug; projects remain private until then. The project root needs no account, API credential or browser session when published. A header Sign in action opens private content at that project address; Sign out returns to the public view. Protected detail routes retain their sign-in destination. Legacy `/public/{slug}` links and retained public history remain navigable. Anonymous `GET /api/v1/public/project-locations/{address}` resolves only an enabled published handle, existing project ID or publication slug to `{slug}`; it exposes no private IDs or unpublished project inventory.

Multi-project hosting does not make every project discoverable. Public slugs are unique across the instance, including unpublished projects, and cannot take another project's handle. Claims and replacements commit atomically; an existing or concurrent claim is rejected without changing either project’s publication. Disabling publication preserves the configured slug reservation. Only an explicit project-manager publication update can replace a project’s slug; replacement releases the previous slug, its legacy URL returns not found until explicitly selected by another publication, and no redirect is created. Changing the project display name does not change its configured slug or handle. Retain the slug when shared links must stay tied to the same project.

Retain the default fire theme, compact channel-separated review progression, responsive layouts and Powered by FireController attribution. Public navigation includes project overview, selected map/progress, and selected review queue/history. Merged PRs remain visible as completed history. Publication is application state; viewing or refreshing the public site never calls GitHub or launches a review.

Public worker lanes and summary cards reuse the private Delivery lane/card presentation; only selected approved labels, headlines, status and milestones are supplied. Inbox links, private job detail, presence and unpublished job fields are not part of anonymous output. Public review rows, channel lanes and round pills use the same presentation components as the private review queue. Anonymous data remains a distinct allowlisted projection: reuse layout and styling without invoking private workspace reads, exposing finding bodies or inventing unavailable CI, review-front or round-policy facts. Both views show at most six recent pills per channel with the same responsive one-row desktop and three-column phone layout, relative ages and lifecycle colours. Additional approved history remains available through the published-revision browser; it does not imply a complete provider archive.

## Loading and refresh

Initial public-address resolution and snapshot loading use the same dimensionally stable public-page skeleton at desktop and narrow widths. Loading is announced accessibly without visible transient prose, a spinner or a retry button. A failed initial request offers retry; retry clears the failure while pending. Refresh retains the last good snapshot until its replacement is ready. An unavailable publication keeps the existing not-found or same-address sign-in behavior. Published-history loading uses a compact placeholder. These presentation states do not change publication, authentication or provider boundaries.

## Field boundary

| Area | Public when explicitly selected | Authenticated workspace only |
| --- | --- | --- |
| Project identity | Approved display name, tagline, description, headings, theme and external project links | Instance/project connection identifiers, private repository bindings, access and provider configuration |
| Project map | Published workstream/return-point titles, descriptions, phases, status and approved links | Draft entries, unpublished revisions, internal triggers, import/source provenance and private links |
| Progress and worker lanes | Approved public lane labels, assignment headlines, broad status and milestones | Worker/principal/session IDs, pause reasons, focus context, inbox counts, job briefs, full updates, checkpoints and private checklist/evidence content |
| Review queue | Selected PR number, approved title, lifecycle, public GitHub link and stored observation time | Private repository destinations, executor settings, account quota, reservations and recovery diagnostics |
| Review progression | Hosted and CLI rounds grouped separately, observed times, known duration, finalized found/accepted/routed counts and honest completeness labels | Raw captures, finding bodies, adjudication reasons/actors, routed fix details and private artifacts |
| History | Explicitly published map/progress revisions and selected review-summary history | Prior private edits, drafts and author attribution |
| Controls | Public navigation, stored-data refresh/reconnect and sign-in | Messages, seen/acknowledge, edits/settings, review requests, provider refresh, import, backup and access management |

A familiar field name does not make its contents safe. PR titles, descriptions, worker labels and URLs may contain private information. The public DTO contains only approved public values; it never serializes the authenticated response and removes a few fields afterward. A shared project-read credential is not public access: it also grants access to private coordination.

## Publication and updates

The private manifest optionally selects `job_refs: [{key, job_id, summary_revision}]`, `map_refs: [{key, entry_id, revision}]` and `worker_refs: [{key, worker_id, label}]`. Exact source revisions pin approved prose; current enrolled job status and assignment can update mechanically. Job references reuse [optional summaries](job-summaries.md), never private briefs. Map references reuse only the selected title, description and state, with an archived marker when appropriate; they exclude private where/next/trigger text, links and provenance. A worker lane uses its explicitly approved public label, with headline/status from the first selected job currently assigned to it and up to twenty selected job titles as milestones; no matching selected jobs means idle with empty prose. Manifest order chooses priority. Generic authored cards and lanes remain supported. Combined static/linked limits are one hundred map cards, one hundred progress cards and fifty worker lanes, with globally unique public keys. References and source revisions stay in authenticated configuration and backups, never in anonymous DTOs or history. Missing, cleared or foreign sources refuse publication rather than falling back to private fields.

A project manager or instance administrator previews and applies the revision-guarded publication manifest, including changes to its selected sections, public item references and enabled state. The project manager or instance administrator approves each selected editorial revision or supplies its explicitly authored public summary in the manifest; this flow grants no independent editorial role publication authority. Editing a private source later does not silently publish that edit. Preview shows the resulting anonymous fields and links before apply; changed approved editorial/title/link inputs require another preview. Private review-workspace revisions alone do not invalidate that preview. Exact apply retries are idempotent. Explicit unpublishing also requires project-management authority.

A project manager or instance administrator explicitly enrolls a PR through the publication manifest. An enrolled PR may follow new stored lifecycle and finalized summary/count observations without manual approval of every review round. Its approved public title and repository link stay fixed until deliberately changed by a project manager or instance administrator. Enrollment never exposes raw findings, private execution diagnostics or draft editorial content. Any future automatic enrollment is a separately selected project policy, not an implicit effect of enabling the project website.

Public references resolve only inside the published projection. Do not expose private snapshot IDs, internal record IDs or links to briefs, notes, conversations and captures. Public URLs allow safe HTTP(S) project destinations and render as links rather than automatic embeds; preview must make each destination visible. Publication cannot claim that a user-approved external URL is publicly accessible or safe merely because its scheme is allowed.

Public revision, freshness timestamps, live delivery and cursors belong to the published projection. Never copy a private workspace revision, snapshot ID or recorded time: internal attempts can advance those without changing any public fact. Public live delivery has its own authorized-by-publication feed and cursor namespace. Only a change to the published projection emits public activity. A private message, draft edit or internal review attempt must not generate public events, change their metadata or delivery cadence, or introduce sequence gaps. This isolates the public feed's logical activity; it does not guarantee anonymous HTTP or stream latency isolation from shared resource contention. Replay and bounded reconnect read only retained public projections. A public refresh is a stored-data read, not a provider refresh.

Unpublishing immediately rejects subsequent anonymous data, history and event requests and terminates active public delivery. Initially use no-store responses so browser/proxy caches do not continue serving unpublished content. Content already viewed or copied cannot be recalled. Restored installations retain the inactive recovery boundary; publication is not permission to start serving restored data before activation.

## Publication API and administration

Publication requires a project manager or instance administrator credential; project `read` or `write` grants alone do not authorize it; an explicit project `manage` grant does. For CLI use, select a profile binding that credential to the intended instance, project and worker. Read `GET /api/v1/projects/{project_id}/publication`. The initial configuration has revision zero, publication disabled and no manifest. A complete approved input contains `expected_revision`, `enabled` and `manifest`; omitted editorial sections normalize to empty collections. The manifest contains the public slug, validated project presentation, description, approved links, map/progress cards, worker lanes and explicitly enrolled PR numbers with approved titles and GitHub URLs.

`POST /publication/preview` returns the normalized manifest, current eligible summary content and `preview_sha256`. `PUT /publication` accepts the same approved input plus that hash and an explicit `Idempotency-Key`. The hash binds the normalized editorial input and selected actor/project/worker, not a private review snapshot. Apply checks the configuration revision; exact retained retries return the original outcome even after later changes. First publication, re-enabling or changing the slug starts a new public generation. Existing private credentials never appear in public links.

`POST /publication/unpublish` accepts `expected_revision` and an explicit `Idempotency-Key`; no preview or complete manifest is needed to withdraw access. Publishing is optional and administrative. Routine agent reads and job/message mutations do not include manifests or public content.

## Agent setup commands

Use the existing bound profile with an explicit project `manage` grant, or a deliberately selected instance-administrator profile. Read/write-only worker grants do not permit publication:

```sh
fc --profile project-admin publication read
fc --profile project-admin publication preview --file /private/publication.json
fc --profile project-admin publication apply --file /private/publication.json --preview-sha256 SHA256_FROM_PREVIEW --key publish-website-1
fc --profile project-admin publication unpublish --expect-revision 1 --key withdraw-website-1
```

The JSON file is the complete approved input, including the observed configuration revision. Select an absolute owner-private regular file of at most 256 KiB; symlinks and unsupported file kinds are refused before loading credentials or contacting the service. Preview also reserves the eventual apply-hash wrapper space. The CLI uses the ordinary five-second service budget and returns compact outcomes for writes. Keep the exact selected file, preview hash, key and binding for uncertain-outcome recovery. Preview content is an explicit full read; routine commands never append it.

A minimal file can select the default fire presentation with a deliberate public name, for example:

```json
{
  "expected_revision": 0,
  "enabled": true,
  "manifest": {
    "slug": "my-project",
    "presentation": { "name": "My project" },
    "description": "Public development progress"
  }
}
```

Preview shows normalized empty sections and the default presentation. Add only text and destinations intended for anonymous readers. Publishing a private source's title or content requires that explicit selection; importing it privately does not imply permission to publish it.

## Compact linked-publication preparation

For an already configured publication, prefer a short linked-record edit plan over copying the whole publication document. `fc publication prepare --file /private/changes.json --output /private/prepared-publication.json` checks the current configuration revision, preserves unmentioned approved content and calls the ordinary server preview. It writes the exact resulting complete input into a new owner-private file without overwriting an existing path. It returns a compact selection receipt with `expected_revision`, `preview_sha256` and `prepared_file`; it does not publish, enable a disabled site or change its slug.

The plan is at most 8 KiB and its compact receipt at most 16 KiB. It contains required `expected_revision` and optional `description`, `job_refs`, `map_refs`, `worker_refs` or `reviews` edits. Each collection uses `upsert` and `remove` lists: reference upserts carry their ordinary key and explicit source revision, removals identify public keys, while review edits use PR numbers. Existing entries retain order, replacements stay in place and new selections append in plan order. Absent selections to remove, conflicting identities, null or unknown fields are refused. A job selection pins an authored shareable summary; a map selection pins that entry's approved description. Worker selections derive headlines and milestones from selected jobs. No private brief, message or latest unselected revision is substituted.

For example, select one existing summary without repeating any unrelated public prose:

```json
{
  "expected_revision": 7,
  "job_refs": {
    "upsert": [{ "key": "current-work", "job_id": "job_0123456789abcdef0123456789abcdef", "summary_revision": 2 }]
  }
}
```

Inspect the compact selection receipt; an explicit `publication preview --file /private/prepared-publication.json` exposes the full preview when needed. Publish deliberately with the existing `publication apply --file /private/prepared-publication.json --preview-sha256 HASH --key KEY`. Retain that exact prepared file, hash and key after an uncertain apply; preparing against newer state is a different action, not recovery. Ordinary workers need no extra public-maintenance step. Standalone public editorial cards remain available for genuinely independent content rather than a parallel copy of jobs or Project entries.

## Anonymous transport and retention

The canonical browser root is `/projects/{handle}`, with sign-in opening the private workspace at that same address as defined by the [shared experience](shared-project-experience.md). Legacy `/public/{slug}` and `/public/{slug}/history/{revision}?generation={generation}` routes remain valid. Anonymous public transport omits credentials and never mounts the private session or query cache.

Anonymous stored reads use `/api/v1/public/projects/{slug}`, `/history` and `/history/{revision}?generation={generation}`. Current responses carry a public generation/revision, publication time, cursor and approved content. History pages contain only public revision/time summaries. An unknown or disabled publication returns an opaque not-found response. Retained history is bounded to the current generation's last 1,000 snapshots and seven days; the current snapshot remains available. Merged PRs remain in the selected queue. Each current channel shows a bounded summary window; older rounds remain in the private archive, and retained published revisions can show earlier public windows. The seven-day/1,000-snapshot retention is not a lossless lifetime public round archive.

`/events?cursor={cursor}` supplies only public revision/time/cursor hints after committed changes. Attachment subscribes before replay; duplicate hints and keepalive comments cause no activity or JSON reads. Expired retention requires a new current snapshot. Bounded reconnect does not poll JSON on a timer. A connection closed by unpublication cannot use its old generation to read history after re-enabling.

Review projection is part of the authoritative review write transaction. An invalid or over-budget optional projection preserves the private review write and last good public snapshot, recording only a private `refresh_error`. Snapshot construction and notification marking share the same savepoint: a missing notification collector during offline recovery also rolls back only the optional projection. A later ordinary write can rebuild it and publish the hint after commit; no public revision advances without its owning notification boundary. A public refresh reads that retained snapshot without provider calls. Backups preserve the approved settings and public snapshots; inactive restores serve no public data. Explicit coordination activation restores access to an enabled retained publication, while disabled publications stay disabled.

## Bounded review windows

CLI and Hosted selection are independent. The current projection reads at most 100 eligible finalized/completed summaries plus one overflow probe per channel for each enrolled PR. Approved summaries retained in the preceding current-generation publication are merged by opaque round key, so private omission does not withdraw visible merged history or a known history-outside-view flag. Incoming same-key facts can correct the safe summary; approved titles and links remain editorial values. Source selection starts with a derived current-run index constrained by project, PR and channel, whose partial eligibility index includes only completed, finalized runs. It selects at most 101 positions before point-joining their authoritative current references and immutable scalar versions; sparse or absent channels do not scan the other channel’s lifetime runs. Every selected row, including the overflow probe, must agree with its authoritative PR, position, channel, outcome and finalization. Disagreement refuses the optional projection rather than exposing an unfinalized run. No capture bodies or provider work participate.

Candidate selection uses descending retained run position. After merging with the preceding public window, the builder sorts candidates by observed instant ascending, with unknown times last and opaque public keys breaking ties, then keeps up to the final 100 entries per channel. This is a bounded window over selected candidates, not a guarantee of the latest 100 completion times across all private history.

Each channel displays at most 100 rounds. The whole approved content retains its 256 KiB encoded limit; if needed, the builder removes oldest displayed rounds from the largest channel windows until it fits, preserving every selected PR and approved editorial section. Known completion times and deterministic undated-key ordering remain distinct; unknown times do not acquire fabricated chronology. A channel shortened by source selection or output budgeting sets `cli_has_more` or `hosted_has_more`. These optional booleans disclose only selected eligible public summaries. They are not private attempt counts, native coverage or a completeness claim about provider history. If editorial content plus honest coverage flags cannot fit even with empty windows, the existing optional-projection refusal preserves the private write and last good public view.

The browser identifies a shortened window without presenting its first item as lifetime round one. Its history link opens the existing published-revision browser. Earlier revisions may show earlier public windows; the complete private review archive and public snapshot retention remain separate. Unpublish, generation changes and explicit enrollment withdrawal retain their existing access boundaries.

Both canonical historical decoders use the strict retained-content builder, never the current-window trimmer. False coverage flags are omitted, preserving genuine predecessor canonical JSON bytes. Current-window construction validates the bounded union before trimming and computes encoded-budget changes from individual round bytes, rather than serializing the whole project after every removal. Unchanged eligible facts must leave public bytes, revision, publication time, cursor and hints unchanged.

Focused model, adapter, service and browser checks cover overflow, channel independence, omission/correction, old canonical snapshots, encoded byte accounting, exact safe fields, private-only quiet behavior and generation isolation. Trusted archive fixtures test source selection beyond current native admission limits; they do not prove those limits are removed. Backup roundtrips and the expanded actual Chromium workload are recorded below. This source boundary is not an installed upgrade or operational cutover.

Focused normal/race checks now pass for the pure window model (race 1.678 seconds), indexed source adapter including existing actual privacy/hooks (race 8.162 seconds), and the complete public-site service group (race 3.478 seconds). Canonical backup roundtrips pass normally and under race (12.921 seconds), preserving genuine prior no-flag JSON and newer limited snapshots through inactive restore; seven resealed malformed-flag bundles are refused before destination writes. Browser type checking and 310 unit tests pass. The complete Go suite also passed without race; full CI remains separate.

## Proof records

Executed proof, QA and validation records for this contract are in [records/public-site.md](records/public-site.md).
