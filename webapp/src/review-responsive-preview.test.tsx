import { afterEach, describe, expect, it, vi } from 'vitest';
import { renderToStaticMarkup } from 'react-dom/server';
import { MemoryRouter } from 'react-router';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { ReviewRunsView } from './review-workspace';
import { PublicReviews } from './public-reviews';
import { WorkspaceContext, type Session } from './workspace';
import type { ReviewRunSummary } from './types';
import type { PublicRound } from './public-site-api';
const sizing = vi.hoisted(() => ({ capacity: 8, measured: true }));
const fixture = vi.hoisted(() => ({ items: [] as ReviewRunSummary[], hasMore: true, busy: false, error: undefined }));
vi.mock('./review-pill-capacity', () => ({
  useReviewPillCapacity: () => ({ ref: { current: null }, capacity: sizing.capacity, measured: sizing.measured }),
}));
vi.mock('./review-archive', async (original) => ({
  ...(await original<typeof import('./review-archive')>()),
  ReviewArchive: class {
    snapshot = () => fixture;
    subscribe = () => () => {};
  },
}));
afterEach(() => {
  fixture.items = [];
  sizing.measured = true;
});
const stamp = '2026-11-01T00:00:00Z';
const rounds = Array.from({ length: 12 }, (_, i): ReviewRunSummary => ({
  id: `run_${i}`,
  source: 'fixture',
  source_run_id: `round_${i}`,
  pull_number: 1,
  channel: 'cli',
  head_sha: 'a'.repeat(40),
  reviewer: 'Reviewer',
  scope: 'Comparison',
  coverage_limits: [],
  outcome: 'completed',
  complete: true,
  attributable: true,
  finalized: true,
  found: i,
  accepted: 0,
  routed: 0,
  fixed: 0,
  started_at: stamp,
  finished_at: stamp,
}));
describe('shared width-sized review previews', () => {
  it.each([
    {
      mode: 'eager',
      total: 2,
      recent: [rounds[4], { ...rounds[3], channel: 'hosted' }, rounds[2]],
      enabled: false,
      shown: [2, 4],
      placeholders: 0,
    },
    {
      mode: 'eager',
      total: 3,
      recent: [rounds[4], { ...rounds[3], outcome: 'failed' }],
      enabled: true,
      shown: [4],
      placeholders: 2,
    },
    { mode: 'nearby', total: 3, recent: [], enabled: false, shown: [], placeholders: 3 },
    { mode: 'nearby', total: 0, recent: [], enabled: false, shown: [], placeholders: 0 },
  ] as const)(
    'uses the retained prefix with $mode loading and $total completed rounds',
    ({ mode, total, recent, enabled, shown, placeholders }) => {
      sizing.capacity = 6;
      const client = new QueryClient();
      const reviewRuns = vi.fn();
      try {
        const session = { api: { reviewRuns }, controller: new AbortController() } as unknown as Session;
        const html = renderToStaticMarkup(
          <MemoryRouter>
            <QueryClientProvider client={client}>
              <WorkspaceContext.Provider
                value={{
                  session,
                  key: ['test'],
                  home: '/projects/test',
                  ready: true,
                  fail: () => {},
                  selectWorker: () => {},
                }}
              >
                <ReviewRunsView
                  summaryPreview={mode}
                  number={1}
                  snapshot="snapshot"
                  head={'a'.repeat(40)}
                  attempts={[]}
                  recentRuns={[...recent]}
                  expected={total}
                  channelTotals={{
                    cli: total,
                    hosted: recent.some((run) => run.channel === 'hosted') ? 1 : 0,
                    manual: 0,
                    subagent: 0,
                  }}
                />
              </WorkspaceContext.Provider>
            </QueryClientProvider>
          </MemoryRouter>,
        );
        const query = client
          .getQueryCache()
          .getAll()
          .find((query) => query.queryKey.includes('cli'))!;
        expect((query.options as { enabled?: boolean }).enabled).toBe(enabled);
        expect([...html.matchAll(/aria-label="Open cli run round_(\d+):/gu)].map((match) => Number(match[1]))).toEqual(
          shown,
        );
        expect(html.match(/review-round-placeholder/gu) ?? []).toHaveLength(placeholders);
        expect(html.includes('role="status"')).toBe(mode === 'eager' && placeholders > 0);
        expect(reviewRuns).not.toHaveBeenCalled();
      } finally {
        client.clear();
      }
    },
  );

  it('keys queue lane rounds by the PR runs, not the project snapshot', () => {
    sizing.capacity = 6;
    const client = new QueryClient();
    const session = { api: { reviewRuns: vi.fn() }, controller: new AbortController() } as unknown as Session;
    const render = (snapshot: string, recent: ReviewRunSummary[]) =>
      renderToStaticMarkup(
        <MemoryRouter>
          <QueryClientProvider client={client}>
            <WorkspaceContext.Provider
              value={{
                session,
                key: ['test'],
                home: '/projects/test',
                ready: true,
                fail: () => {},
                selectWorker: () => {},
              }}
            >
              <ReviewRunsView
                summaryPreview="eager"
                number={1}
                snapshot={snapshot}
                head={'a'.repeat(40)}
                attempts={[]}
                recentRuns={recent}
                expected={4}
                channelTotals={{ cli: 4, hosted: 0, manual: 0, subagent: 0 }}
              />
            </WorkspaceContext.Provider>
          </QueryClientProvider>
        </MemoryRouter>,
      );
    const laneKeys = () =>
      new Set(
        client
          .getQueryCache()
          .getAll()
          .filter((query) => query.queryKey.includes('cli'))
          .map((query) => JSON.stringify(query.queryKey)),
      );
    try {
      render('snapshot_one', [rounds[3], rounds[2]]);
      const first = laneKeys();
      expect(first.size).toBe(1);
      expect([...first][0]).not.toContain('snapshot_one');
      render('snapshot_two', [rounds[3], rounds[2]]);
      expect(laneKeys()).toEqual(first);
      render('snapshot_three', [{ ...rounds[3], accepted: 1 }, rounds[2]]);
      expect(laneKeys().size).toBe(2);
    } finally {
      client.clear();
    }
  });

  it('selects and orders queue lane rounds by review time, not recording order', () => {
    sizing.capacity = 6;
    // A Hosted review published on GitHub days earlier and captured last has
    // the newest recording order, so the stored recent runs list it first.
    const late = {
      ...rounds[9],
      source: 'github-hosted-observer',
      started_at: '2026-11-23T15:12:39Z',
      finished_at: '2026-11-23T15:12:39Z',
    };
    const newer = { ...rounds[8], finished_at: '2026-11-29T10:00:00Z' };
    const older = { ...rounds[7], finished_at: '2026-11-29T09:00:00Z' };
    const render = (client: QueryClient, total: number) =>
      renderToStaticMarkup(
        <MemoryRouter>
          <QueryClientProvider client={client}>
            <WorkspaceContext.Provider
              value={{
                session: { api: { reviewRuns: vi.fn() }, controller: new AbortController() } as unknown as Session,
                key: ['test'],
                home: '/projects/test',
                ready: true,
                fail: () => {},
                selectWorker: () => {},
              }}
            >
              <ReviewRunsView
                summaryPreview="eager"
                number={1}
                snapshot="snapshot"
                head={'a'.repeat(40)}
                attempts={[]}
                recentRuns={[late, newer]}
                expected={total}
                channelTotals={{ cli: total, hosted: 0, manual: 0, subagent: 0 }}
              />
            </WorkspaceContext.Provider>
          </QueryClientProvider>
        </MemoryRouter>,
      );
    const shown = (html: string) =>
      [...html.matchAll(/aria-label="Open cli run round_(\d+):/gu)].map((match) => Number(match[1]));
    const client = new QueryClient();
    try {
      // The stored prefix covers the whole lane: show it oldest to newest.
      expect(shown(render(client, 2))).toEqual([9, 8]);
      client.clear();
      // A longer lane reads the timeline view, newest review time first.
      fixture.items = [newer, older, late];
      const html = render(client, 3);
      const query = client
        .getQueryCache()
        .getAll()
        .find((query) => query.queryKey.includes('cli'))!;
      expect(query.queryKey).toContain('timeline');
      expect(shown(html)).toEqual([9, 7, 8]);
    } finally {
      client.clear();
    }
  });

  it('keeps an unmeasured preview disabled instead of requesting the display fallback', () => {
    sizing.measured = false;
    sizing.capacity = 6;
    const client = new QueryClient();
    try {
      const session = { api: { reviewRuns: vi.fn() }, controller: new AbortController() } as unknown as Session;
      renderToStaticMarkup(
        <MemoryRouter>
          <QueryClientProvider client={client}>
            <WorkspaceContext.Provider
              value={{
                session,
                key: ['test'],
                home: '/projects/test',
                ready: true,
                fail: () => {},
                selectWorker: () => {},
              }}
            >
              <ReviewRunsView
                number={1}
                snapshot="snapshot"
                head={'a'.repeat(40)}
                attempts={[]}
                expected={12}
                channelTotals={{ cli: 12, hosted: 0, manual: 0, subagent: 0 }}
              />
            </WorkspaceContext.Provider>
          </QueryClientProvider>
        </MemoryRouter>,
      );
      const query = client
        .getQueryCache()
        .getAll()
        .find((query) => query.queryKey.includes('cli'))!;
      expect((query.options as { enabled?: boolean }).enabled).toBe(false);
      expect(query.state.fetchStatus).toBe('idle');
      expect(session.api.reviewRuns).not.toHaveBeenCalled();
    } finally {
      client.clear();
    }
  });

  for (const compact of [false, true])
    for (const capacity of [8, 3, 6, 12])
      it(`renders the newest ${capacity} rounds (compact=${compact}), preserving full-history access`, () => {
        sizing.capacity = capacity;
        // Hosted and CLI lanes wide enough for five tiles show six equal slots.
        const shown = capacity >= 5 ? 6 : capacity;
        fixture.items = [...rounds].reverse();
        const client = new QueryClient();
        try {
          const session = { api: { reviewRuns: vi.fn() }, controller: new AbortController() } as unknown as Session;
          const html = renderToStaticMarkup(
            <MemoryRouter>
              <QueryClientProvider client={client}>
                <WorkspaceContext.Provider
                  value={{
                    session,
                    key: ['test'],
                    home: '/projects/test',
                    ready: true,
                    fail: () => {},
                    selectWorker: () => {},
                  }}
                >
                  <ReviewRunsView
                    compact={compact}
                    number={1}
                    snapshot="snapshot"
                    head={'a'.repeat(40)}
                    attempts={[]}
                    expected={12}
                    channelTotals={{ cli: 12, hosted: 0, manual: 0, subagent: 0 }}
                  />
                </WorkspaceContext.Provider>
              </QueryClientProvider>
            </MemoryRouter>,
          );
          expect(
            [...html.matchAll(/aria-label="Open cli run round_(\d+):/gu)].map((match) => Number(match[1])),
          ).toEqual(rounds.slice(-shown).map((run) => run.found));
          expect(html).toContain('12 runs');
          const query = client
            .getQueryCache()
            .getAll()
            .find((query) => query.queryKey.includes('cli'))!;
          expect(query.queryKey.at(-1)).toBe(shown);
          expect((query.options as { enabled?: boolean }).enabled).toBe(true);
          const publicRounds: PublicRound[] = rounds.map((run) => ({
            key: run.id,
            found: run.found,
            accepted: 0,
            routed: 0,
            complete: true,
            observed_at: stamp,
            duration_milliseconds: 0,
          }));
          const published = renderToStaticMarkup(
            <PublicReviews
              reviews={[
                {
                  number: 1,
                  title: 'Published PR',
                  url: 'https://github.com/example/project/pull/1',
                  lifecycle: 'open',
                  hosted: [],
                  cli: publicRounds,
                },
              ]}
            />,
          );
          expect(published.match(/aria-label="Published CLI round:/gu)).toHaveLength(capacity);
          if (capacity < 12) expect(published).toContain('href="#published-history"');
        } finally {
          client.clear();
        }
      });
});
