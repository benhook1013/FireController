import { describe, expect, it, vi } from 'vitest';
import { renderToStaticMarkup } from 'react-dom/server';
import { MemoryRouter } from 'react-router';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { WorkspaceContext, type Session } from './workspace';
import { BrowserActionMemory } from './browser-actions';
import { ReviewQueueRow } from './review-workspace';
import { reviewSchedulingKey, reviewQueuePriorityKey } from './review-scheduling';
import type { ReviewProgressItem } from './review-progress';
import type { ReviewPullSummary } from './types';

// Server rendering has no viewport; pretend the card is 900px or narrower.
vi.mock('./review-scheduling', async (original) => ({
  ...(await original<typeof import('./review-scheduling')>()),
  useInCardSchedule: () => true,
}));

const key = ['in-card', 'project'];
const pull: ReviewPullSummary = {
  number: 7,
  title: 'Change 7',
  state: 'open',
  head_sha: 'a'.repeat(40),
  base_ref: 'main',
  base_sha: 'b'.repeat(40),
  ci_state: 'success',
  mergeability: 'mergeable',
  complete: true,
  run_count: 0,
  run_counts: { hosted: 0, cli: 0, subagent: 0, manual: 0 },
  attempt_count: 0,
  recent_runs: [],
  latest_attempts: [],
};
const progress: ReviewProgressItem = {
  pull_number: 7,
  channels: (['hosted', 'cli'] as const).map((channel) => ({
    channel,
    configured: true,
    revision: 1,
    epoch: 1,
    closed: false,
    minimum: 0,
    maximum: 5,
    taper: 2,
    used: 0,
    dry: 0,
    tapered: false,
    pending: 0,
  })),
};

function render(writes: boolean, lanes: ReviewProgressItem = progress, channels?: ('hosted' | 'cli')[]) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  client.setQueryData(reviewSchedulingKey(key), {
    project_id: 'project',
    revision: 1,
    automatic_hosted: true,
    automatic_cli: true,
    updated_at: '2026-12-05T00:00:00Z',
    paused_pulls: [],
  });
  client.setQueryData(reviewQueuePriorityKey(key), { project_id: 'project', revision: 1, priority_pulls: [] });
  const session = {
    api: { browserCapabilities: { allow_writes: writes }, reviewRuns: vi.fn(), pullScheduling: vi.fn() },
    project: { id: 'project', repository: 'example/project' },
    worker: null,
    controller: new AbortController(),
    actions: new BrowserActionMemory(),
  } as unknown as Session;
  try {
    return renderToStaticMarkup(
      <MemoryRouter>
        <QueryClientProvider client={client}>
          <WorkspaceContext.Provider
            value={{ session, key, home: '/projects/project', ready: true, fail: vi.fn(), selectWorker: vi.fn() }}
          >
            <ReviewQueueRow pull={pull} snapshot="snapshot" order={{ index: 0 }} progress={lanes} channels={channels} />
          </WorkspaceContext.Provider>
        </QueryClientProvider>
      </MemoryRouter>,
    );
  } finally {
    client.clear();
  }
}

describe('Scheduling inside the card at 900px or less', () => {
  it('puts Priority | Pause under the pills and each rounds button in its own lane', () => {
    const html = render(true);
    expect(html).not.toContain('review-queue-schedule');
    const card = html.indexOf('class="review-queue-content"');
    const facts = html.indexOf('class="review-pull-facts"');
    const block = html.indexOf('aria-label="Scheduling for PR #7"');
    const hostedLane = html.indexOf('aria-label="Hosted CodeRabbit"');
    const hosted = html.indexOf('<summary>Hosted rounds</summary>');
    const cliLane = html.indexOf('aria-label="CLI CodeRabbit"');
    const cli = html.indexOf('<summary>CLI rounds</summary>');
    expect(card).toBeGreaterThan(-1);
    const order = [card, facts, block, hostedLane, hosted, cliLane, cli];
    expect(order).toEqual([...order].sort((a, b) => a - b));
    expect(html.indexOf('>Priority</button>')).toBeGreaterThan(block);
    expect(html.indexOf('>Priority</button>')).toBeLessThan(hostedLane);
    expect(html.match(/class="review-pull-schedule review-lane-rounds"/gu)).toHaveLength(2);
    // A lone Priority | Pause pair needs no subheading.
    expect(html).not.toMatch(/>(Queue|Rounds)<\/p>/u);
  });
  it('says a lane is not set up instead of showing it empty with no rounds button', () => {
    const html = render(true, progress, ['hosted']);
    expect(html).toContain('<summary>Hosted rounds</summary>');
    expect(html).not.toContain('<summary>CLI rounds</summary>');
    expect(html.indexOf('CLI reviews are not set up for this project.')).toBeGreaterThan(
      html.indexOf('aria-label="CLI CodeRabbit"'),
    );
    expect(html).not.toContain('Hosted reviews are not set up');
  });
  it('shows read-only viewers no rounds buttons', () => {
    const html = render(false);
    expect(html).not.toMatch(/rounds<\/summary>|>Priority</u);
    expect(html).not.toContain('review-lane-rounds');
  });
  it('shows a manually closed lane in the finished tone', () => {
    const closed = { ...progress, channels: progress.channels.map((lane) => ({ ...lane, used: 1, closed: true })) };
    const html = render(true, closed);
    const states = [...html.matchAll(/class="review-current-progress review-lane-state ([a-z-]+)"[\s\S]*?<\/div>/gu)];
    expect(states.map((match) => [match[1], match[0].includes('Closed manually')])).toEqual([
      ['review-lane-state-ok', true],
      ['review-lane-state-ok', true],
    ]);
  });
});
