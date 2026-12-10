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
  it('groups all round controls inside the card before the lanes', () => {
    const html = render(true);
    expect(html).not.toContain('review-queue-schedule');
    const card = html.indexOf('class="review-queue-content"');
    const facts = html.indexOf('class="review-pull-facts"');
    const block = html.indexOf('aria-label="Scheduling for PR #7"');
    const hostedLane = html.indexOf('aria-label="Hosted CodeRabbit"');
    const close = html.indexOf('<summary aria-label="Close reviews">Close</summary>');
    const hosted = html.indexOf('<summary aria-label="Hosted rounds">Hosted</summary>');
    const cliLane = html.indexOf('aria-label="CLI CodeRabbit"');
    const cli = html.indexOf('<summary aria-label="CLI rounds">CLI</summary>');
    expect(card).toBeGreaterThan(-1);
    const order = [card, facts, block, close, hosted, cli, hostedLane, cliLane];
    expect(order.every((index) => index >= 0)).toBe(true);
    expect(order).toEqual([...order].sort((a, b) => a - b));
    expect(html.indexOf('>Priority</button>')).toBeGreaterThan(block);
    expect(html.indexOf('>Priority</button>')).toBeLessThan(hostedLane);
    expect(html).toContain('>Queue</p>');
    expect(html).toContain('>Review rounds</p>');
  });
  it('leaves out a lane the project has not set up', () => {
    const html = render(true, progress, ['hosted']);
    expect(html).toContain('aria-label="Hosted CodeRabbit"');
    expect(html).toContain('<summary aria-label="Hosted rounds">Hosted</summary>');
    expect(html).not.toContain('aria-label="CLI CodeRabbit"');
    expect(html).not.toContain('<summary aria-label="CLI rounds">CLI</summary>');
  });
  it('shows read-only viewers no rounds buttons', () => {
    const html = render(false);
    expect(html).not.toMatch(/aria-label="(?:Hosted|CLI) rounds"|>Priority</u);
    expect(html).not.toContain('<summary aria-label="Close reviews">Close</summary>');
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
