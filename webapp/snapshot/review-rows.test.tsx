// Deterministic snapshot of PR queue rows: one row for each real state on
// develop, rendered from fixed data at a fixed time and compared with
// review-rows.snap.txt. It runs in `make browser-snapshot` (also part of
// `make test-changed` when webapp/ changed, `make check` and CI), never in
// check-predeploy, so it cannot hold up a deploy.
//
// Update on purpose: `make browser-snapshot UPDATE=1`, then read the diff of
// review-rows.snap.txt before committing it.
//
// Review on or after 26 Dec 2026 (Ben, 12 Dec): count real regressions this
// caught against updates that were only intended changes. Keep it if it
// caught anything real; otherwise simplify or remove it. One row per state.
import { afterAll, beforeAll, expect, it, vi } from 'vitest';
import { renderToStaticMarkup } from '../src/detail-markup.test-support';
import { MemoryRouter } from 'react-router';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { WorkspaceContext, type Session } from '../src/workspace';
import { ReviewQueueView, reviewQueueQuery } from '../src/review-workspace';
import { reviewProgressQuery } from '../src/review-progress-view';
import type { ReviewFronts } from '../src/review-fronts';
import type { HostedLaneHold, ReviewProgressItem, ReviewRoundProgress } from '../src/review-progress';
import type { ReviewPullSummary, ReviewQueue } from '../src/types';

const now = '2026-12-12T06:00:00Z';
const head = 'a'.repeat(40);
const base = 'b'.repeat(40);
const key = ['fc', 'snapshot'];

const pull = (number: number, extra: Partial<ReviewPullSummary> = {}): ReviewPullSummary => ({
  number,
  title: `Change ${number}`,
  state: 'open',
  head_sha: head,
  base_ref: 'develop',
  base_sha: base,
  ci_state: 'success',
  mergeability: 'mergeable',
  merge_status: { state: 'ready', reason: 'github_clean' },
  complete: true,
  run_count: 0,
  run_counts: { hosted: 0, cli: 0, subagent: 0, manual: 0 },
  attempt_count: 0,
  recent_runs: [],
  latest_attempts: [],
  ...extra,
});
const lane = (channel: 'hosted' | 'cli', extra: Partial<ReviewRoundProgress> = {}): ReviewRoundProgress => ({
  channel,
  configured: true,
  revision: 1,
  epoch: 1,
  closed: false,
  minimum: 0,
  maximum: 5,
  taper: 2,
  used: 1,
  dry: 0,
  tapered: false,
  pending: 0,
  pending_execution: 0,
  pending_adjudication: 0,
  ...extra,
});
const both = (extra: Partial<ReviewRoundProgress> = {}) => [lane('hosted', extra), lane('cli', extra)];
// The front sits at #1; every row below is behind it unless it is #1.
const frontQueue = [1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12];
const priority = (pull_number: number) => ({ pull_number, head_sha: head, base_sha: base, base_ref: 'develop' });
const fronts = (frontPull = 1): ReviewFronts => ({
  project_id: 'project',
  configured: true,
  repository_id: 1,
  configuration_revision: 1,
  policy_revision: 1,
  snapshot_id: 'snapshot',
  queue: frontQueue,
  channels: (['hosted', 'cli'] as const).map((channel) => ({
    channel,
    state: 'ready' as const,
    pull_number: frontPull,
    head_sha: head,
    base_sha: base,
    base_ref: 'develop',
    queued_priority: priority(frontPull),
  })),
});
const hold: HostedLaneHold = {
  pull_number: 11,
  attempt: {
    source_attempt_id: `review_attempt_${'c'.repeat(32)}`,
    channel: 'hosted',
    head_sha: head,
    state: 'active',
    started_at: '2026-12-12T05:40:00Z',
    finished_at: '',
    duration_seconds: 0,
    source_run_id: '',
    trigger_id: '',
    provider_review_id: '',
  },
};
const queuedSince = '2026-12-12T05:46:00Z';

type Row = {
  name: string;
  pull: ReviewPullSummary;
  progress: ReviewProgressItem['channels'];
  hold?: HostedLaneHold;
  incoming?: number;
  // The fronts read failed, as while the service restarts during a deploy.
  noFronts?: boolean;
};
// Each row is one state that exists on develop; the comment cites where it is drawn.
const rows: Row[] = [
  {
    // review-fronts.ts:396 "Review front"; review-workspace.tsx:969 priority tab;
    // review-workspace.tsx:2363 "1st in <channel> queue · age".
    name: 'Review front, priority, queued lanes',
    pull: pull(1, { priority: true }),
    progress: both({ pending: 1, pending_execution: 1, queue: { ahead_count: 0 }, queued_since: queuedSince }),
  },
  {
    // review-attempt-status.ts "Waiting for FireController update": queued while dispatch drains for a controller deploy.
    name: 'Queued lanes waiting for a FireController update',
    pull: pull(25, {}),
    progress: both({ pending: 1, pending_execution: 1, queued_since: queuedSince, deployment_draining: true }),
  },
  {
    // review-fronts.ts:404 "Review queue"; CI pending; merge waiting on hooks.
    name: 'Review queue, CI pending, merge hooks',
    pull: pull(2, {
      ci_state: 'pending',
      mergeability: 'unknown',
      merge_status: { state: 'pending', reason: 'github_has_hooks' },
      observation: { state: 'current', ci_gate_state: 'pending', ci_error: 'ci_required_checks_pending' },
    }),
    progress: both({ pending: 1, pending_execution: 1, queue: { ahead_count: 2 }, queued_since: queuedSince }),
  },
  {
    // review-fronts.ts:373 "Review closed"; review-progress.ts:413 "Closed manually".
    name: 'Review closed, closed manually, CI failed, conflicts',
    pull: pull(3, {
      ci_state: 'failure',
      mergeability: 'conflicting',
      merge_status: { state: 'blocked', reason: 'github_dirty' },
    }),
    progress: both({ closed: true }),
  },
  {
    // review-progress.ts:411 "Rounds used up"; review-workspace.tsx:627 "Auto-merge: <state>".
    name: 'Rounds used up, auto-merge ready',
    pull: pull(4, {
      merge_status: {
        state: 'ready',
        reason: 'github_clean',
        auto_merge: { method: 'squash', enabled_by: 'octo-cat' },
      },
    }),
    progress: both({ used: 5, maximum: 5 }),
  },
  {
    // review-workspace.tsx:627 auto-merge with GitHub's blocked state; CI not required.
    name: 'Auto-merge blocked, CI not required',
    pull: pull(5, {
      ci_state: 'not_required',
      mergeability: 'conflicting',
      merge_status: {
        state: 'blocked',
        reason: 'github_blocked',
        auto_merge: { method: 'merge', enabled_by: 'octo-cat', enabled_at: '2026-12-12T04:00:00Z' },
      },
    }),
    progress: both(),
  },
  {
    // review-workspace.tsx:2384-2393: to adjudicate, with a later review held behind #4.
    name: 'To adjudicate, next review waits',
    pull: pull(6, { stack_waits: [{ channel: 'cli', pull_number: 4, reason: 'pull_draft' }] }),
    progress: [lane('hosted'), lane('cli', { pending: 1, pending_adjudication: 1 })],
  },
  {
    // review-workspace.tsx:2390 (327798838): the pending review uses the last round, so no
    // "Next review waits" line beside "No further reviews" (#142 CLI, 12 Dec 2026).
    name: 'To adjudicate, last round pending',
    pull: pull(7, { stack_waits: [{ channel: 'cli', pull_number: 4, reason: 'pull_draft' }] }),
    progress: [lane('hosted'), lane('cli', { used: 4, pending: 1, pending_adjudication: 1 })],
  },
  {
    // review-workspace.tsx:2435 "Stale parent · #N" (alert); review-workspace.tsx:1999 stack
    // wait "Waiting · #N" for other holds.
    name: 'Stale parent and stack wait',
    pull: pull(8, {
      parent_pull_number: 1,
      base_ref: 'feature/one',
      stack_waits: [
        { channel: 'hosted', pull_number: 1, reason: 'parent_moved' },
        { channel: 'cli', pull_number: 1, reason: 'pull_draft' },
      ],
    }),
    progress: both(),
  },
  {
    // review-workspace.tsx:2360 "Waiting for #N Hosted" while another PR holds the Hosted lane.
    name: 'Waiting for #N Hosted',
    pull: pull(9),
    progress: both(),
    hold,
  },
  {
    // review-fronts.ts:343 incoming findings keep a closed PR in view.
    name: 'Rounds used up with incoming findings',
    pull: pull(10),
    progress: both({ used: 5, maximum: 5 }),
    incoming: 2,
  },
  {
    // review-fronts.ts:332 (a1d388dd2): closure still shows while the fronts read fails
    // (FireMUD #3547 and #3436 lost "Review closed" on 12 Dec 2026).
    name: 'Rounds used up while the fronts read fails',
    pull: pull(11),
    progress: both({ used: 5, maximum: 5 }),
    noFronts: true,
  },
];

function render(row: Row): string {
  const session = {
    api: {},
    controller: new AbortController(),
    project: { repository: 'example/project' },
  } as unknown as Session;
  // Nothing is fetched: every read is the fixed data set below or stays unloaded.
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false, enabled: false, queryFn: () => new Promise(() => {}) } },
  });
  const queue: ReviewQueue = {
    items: [row.pull],
    has_more: false,
    configured: true,
    project_id: 'project',
    snapshot_id: 'snapshot',
    revision: 1,
    source: 'stored',
    observed_at: now,
    recorded_at: now,
  };
  client.setQueryData(reviewQueueQuery(session, key, 'recent').queryKey, queue);
  if (!row.noFronts) client.setQueryData([...key, 'reviews', 'current', 'fronts'], fronts());
  client.setQueryData(reviewProgressQuery(session, key, queue.items).queryKey, {
    project_id: 'project',
    evaluated_at: now,
    items: [{ pull_number: row.pull.number, channels: row.progress, incoming_routes_pending: row.incoming }],
    hosted_lane_hold: row.hold,
  });
  try {
    return renderToStaticMarkup(
      <MemoryRouter>
        <QueryClientProvider client={client}>
          <WorkspaceContext.Provider
            value={{ session, key, home: '/projects/project', selectWorker: () => {}, fail: () => {}, ready: true }}
          >
            <ReviewQueueView />
          </WorkspaceContext.Provider>
        </QueryClientProvider>
      </MemoryRouter>,
    );
  } finally {
    client.clear();
  }
}

const voids = new Set(['br', 'hr', 'img', 'input', 'meta', 'link', 'wbr']);
const entities: Record<string, string> = { amp: '&', lt: '<', gt: '>', quot: '"', '#x27': "'", '#39': "'", nbsp: ' ' };
// Visible text pieces in document order; hidden tooltips are left out, and a
// pill's tone follows its text as {tone}.
function visible(html: string): string[] {
  const pieces: string[] = [];
  const stack: { hidden: boolean; tone?: string }[] = [];
  for (const [, close, name, attrs, text] of html.matchAll(/<(\/?)([a-zA-Z0-9]+)([^>]*)>|([^<]+)/gu)) {
    if (text !== undefined) {
      if (stack.some((s) => s.hidden)) continue;
      const value = text.replace(/&([#a-z0-9]+);/giu, (m, e: string) => entities[e] ?? m).trim();
      if (value) pieces.push(value);
    } else if (close) {
      const top = stack.pop();
      if (top?.tone && !stack.some((s) => s.hidden) && pieces.length) pieces[pieces.length - 1] += ` {${top.tone}}`;
    } else if (!voids.has(name.toLowerCase()) && !attrs.endsWith('/')) {
      const tone = /data-(?:lane-label-)?tone="([^"]+)"/u.exec(attrs)?.[1];
      stack.push({ hidden: /\shidden(?:=|\s|$)/u.test(attrs), tone });
    }
  }
  return pieces;
}

function describeRow(html: string, number: number): string {
  const row = new RegExp(`<li id="review-pr-${number}"[\\s\\S]*?</li>`, 'u').exec(html)?.[0];
  if (!row) return '  (row missing)';
  const body = row.split('<div class="review-row-footer-controls"')[0];
  const [top, ...lanes] = body.split(/(?=<section class="review-lane"[ >])/u);
  const [heading, facts = ''] = top.split('<div class="review-pull-facts"');
  const tone = (chunk: string) => /review-lane-state-([a-z]+)/u.exec(chunk)?.[1] ?? 'none';
  return [
    `  heading: ${visible(heading).join(' | ')}`,
    `  strip: ${visible('<div' + facts.split('<section class="review-history"')[0]).join(' | ')}`,
    ...lanes.map((chunk) => {
      const [title, ...rest] = visible(chunk);
      return `  ${title} [${tone(chunk)}]: ${rest.join(' | ')}`;
    }),
  ].join('\n');
}

beforeAll(() => {
  vi.useFakeTimers({ toFake: ['Date'] });
  vi.setSystemTime(new Date(now));
});
afterAll(() => vi.useRealTimers());

it('renders every PR queue row state as saved', async () => {
  const text = rows.map((row) => `## ${row.name}\n${describeRow(render(row), row.pull.number)}`).join('\n\n') + '\n';
  await expect(text).toMatchFileSnapshot('review-rows.snap.txt');
});
