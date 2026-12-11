import { describe, expect, it, vi } from 'vitest';
import { renderToStaticMarkup } from 'react-dom/server';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { WorkspaceContext, type Session } from './workspace';
import { BrowserActionMemory } from './browser-actions';
import {
  ReviewSchedulingBar,
  ReviewPullSchedulingControl,
  ReviewPullScheduleBlock,
  reviewSchedulingKey,
} from './review-scheduling';
import type { ReviewRoundProgress } from './review-progress';

function fixture(writes: boolean, manager: boolean) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const key = ['scheduling', 'project_one'];
  const api = {
    browserCapabilities: { allow_writes: writes, can_edit_presentation: manager },
    reviewScheduling: vi.fn(),
    pullScheduling: vi.fn(),
    workers: vi.fn(),
  };
  const session = {
    api,
    project: { id: 'project_one' },
    worker: null,
    controller: new AbortController(),
    actions: new BrowserActionMemory(),
  } as unknown as Session;
  client.setQueryData(reviewSchedulingKey(key), {
    project_id: 'project_one',
    revision: 1,
    automatic_hosted: true,
    automatic_cli: true,
    authorizing_worker_id: 'worker_original',
    updated_at: '2026-11-01T00:00:00Z',
    reason: 'provider_hold',
    paused_pulls: [
      {
        project_id: 'project_one',
        pull_number: 7,
        revision: 2,
        paused: true,
        reason: 'Prepared <fixes>',
        actor_id: 'principal_one',
        updated_at: '2026-11-01T00:00:00Z',
      },
    ],
  });
  const render = () =>
    renderToStaticMarkup(
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider
          value={{ session, key, home: '/projects/project_one', ready: true, fail: vi.fn(), selectWorker: vi.fn() }}
        >
          <ReviewSchedulingBar />
          <ReviewPullSchedulingControl number={7} />
          <ReviewPullSchedulingControl number={8} />
        </WorkspaceContext.Provider>
      </QueryClientProvider>,
    );
  return { client, api, render };
}
describe('compact review scheduling controls', () => {
  it.each([
    [false, false],
    [true, false],
    [true, true],
  ])('keeps readonly/writer/manager boundaries (%s,%s)', (writes, manager) => {
    const f = fixture(writes, manager);
    try {
      const html = f.render();
      expect(html).toContain('Automatic Hosted: On');
      expect(html).toContain('Automatic CLI: On');
      expect(html).toContain('Provider hold');
      expect(html).toContain('Reviews paused');
      expect(html).toContain('Prepared &lt;fixes&gt;');
      expect(html.includes('<summary>Scheduling</summary>')).toBe(writes);
      expect(html.includes('<summary>Resume reviews</summary>')).toBe(writes);
      expect(html.includes('Authorizing worker')).toBe(writes);
      for (const read of [f.api.reviewScheduling, f.api.pullScheduling, f.api.workers])
        expect(read).not.toHaveBeenCalled();
    } finally {
      f.client.clear();
    }
  });
  it('shows a project-wide Hosted pause on every unpaused PR', () => {
    const f = fixture(false, false);
    const data = f.client.getQueryData<{ automatic_hosted: boolean }>(
      reviewSchedulingKey(['scheduling', 'project_one']),
    );
    f.client.setQueryData(reviewSchedulingKey(['scheduling', 'project_one']), { ...data, automatic_hosted: false });
    try {
      const html = f.render();
      expect(html).toContain('No automatic Hosted reviews will start');
      expect(html.match(/Hosted paused/g)).toHaveLength(1); // PR 8; PR 7 shows its own pause
    } finally {
      f.client.clear();
    }
  });
  it('omits any guessed off/paused state before the shared project read exists', () => {
    const f = fixture(true, true);
    f.client.clear();
    try {
      expect(f.render()).not.toContain('Automatic Hosted: Off');
      expect(f.api.pullScheduling).not.toHaveBeenCalled();
    } finally {
      f.client.clear();
    }
  });
});

describe('per-card Scheduling block', () => {
  const lane = (channel: 'hosted' | 'cli'): ReviewRoundProgress => ({
    channel,
    configured: true,
    revision: 5,
    epoch: 1,
    closed: false,
    minimum: 1,
    maximum: 4,
    taper: 2,
    used: 4,
    dry: 0,
    tapered: false,
    pending: 0,
  });
  const block = (
    writes: boolean,
    channels: ('hosted' | 'cli')[],
    lanes: ReviewRoundProgress[] = [lane('hosted'), lane('cli')],
    runCounts?: { hosted?: number; cli?: number },
  ) => {
    const f = fixture(writes, false);
    const html = renderToStaticMarkup(
      <QueryClientProvider client={f.client}>
        <WorkspaceContext.Provider
          value={{
            session: {
              api: f.api,
              project: { id: 'project_one' },
              worker: null,
              controller: new AbortController(),
              actions: new BrowserActionMemory(),
            } as unknown as Session,
            key: ['scheduling', 'project_one'],
            home: '/projects/project_one',
            ready: true,
            fail: vi.fn(),
            selectWorker: vi.fn(),
          }}
        >
          <ReviewPullScheduleBlock number={7} channels={channels} progress={lanes} runCounts={runCounts} />
        </WorkspaceContext.Provider>
      </QueryClientProvider>,
    );
    f.client.clear();
    return html;
  };
  it('groups priority and pause separately from the three rounds controls for writers', () => {
    const html = block(true, ['hosted', 'cli']);
    expect(html).toContain('<h4 class="review-pull-schedule-title">Scheduling</h4>');
    expect(html).toContain('class="review-split review-rounds-split"');
    // Separate buttons stay grouped under their subheadings.
    expect(html).toMatch(
      />Queue<\/p><div class="review-split">[\s\S]*>Review rounds<\/p><div class="review-split review-rounds-split">/u,
    );
    expect(html).toContain('>Priority</button>');
    expect(html).toContain('<summary>Resume reviews</summary>');
    expect(html.indexOf('<summary aria-label="Close reviews">Close</summary>')).toBeGreaterThan(-1);
    expect(html.indexOf('<summary aria-label="Close reviews">Close</summary>')).toBeLessThan(
      html.indexOf('<summary aria-label="Hosted rounds">Hosted</summary>'),
    );
    expect(html.indexOf('<summary aria-label="Hosted rounds">Hosted</summary>')).toBeLessThan(
      html.indexOf('<summary aria-label="CLI rounds">CLI</summary>'),
    );
    // Each menu offers more rounds, the clean-streak target and closing the lane.
    for (const text of ['Set remaining rounds', 'Clean-streak target', 'Close Hosted lane', 'Close CLI lane'])
      expect(html).toContain(text);
    expect(html).toContain(
      '4 of 4 rounds taken: 4 decided, 0 awaiting adjudication · Rounds used up. Clean-streak target 2.',
    );
    expect(html).not.toContain('not counted');
    // The input counts rounds from now; the live line shows the resulting total.
    expect(html).toContain('New limit: 5 total, so 1 new review can start.');
    expect(html).toContain('1 more beyond 4 done: cap 5 total, minimum 4 total');
  });
  it('breaks rounds taken into decided, awaiting and running work and names uncounted runs', () => {
    const busy = {
      ...lane('hosted'),
      maximum: 33,
      used: 29,
      pending: 3,
      pending_execution: 1,
      pending_adjudication: 2,
    };
    const html = block(true, ['hosted'], [busy], { hosted: 33 });
    expect(html).toContain(
      '32 of 33 rounds taken: 29 decided, 2 awaiting adjudication, 1 queued or running. Clean-streak target 2.',
    );
    // A request held behind a retry wait is queued, not running, and the new
    // limit says it keeps its round rather than that nothing can start.
    const waiting = {
      ...lane('hosted'),
      maximum: 32,
      used: 27,
      pending: 1,
      pending_execution: 1,
      pending_adjudication: 0,
      wait: { paused: false, retry_not_before: '2026-12-06T07:30:00Z' },
    };
    const queued = block(true, ['hosted'], [waiting]);
    expect(queued).toContain('28 of 32 rounds taken: 27 decided, 0 awaiting adjudication, 1 queued.');
    expect(queued).toContain(
      'New limit: 29 total: the 1 review already holding a round keeps it, and 1 more review can start after it.',
    );
    expect(queued).toContain('More rounds beyond the 27 done and 1 pending, up to');
    expect(html).toContain('<p>2 runs not counted</p>');
    // One more is a round beyond the three reviews already holding one.
    expect(html).toContain('1 more beyond 29 done and 3 pending: cap 33 total');
    expect(html).toContain(
      'New limit: 33 total: the 3 reviews already holding a round keep them, and 1 more review can start after them.',
    );
    // Matching counts add no line.
    expect(block(true, ['hosted'], [busy], { hosted: 31 })).not.toContain('not counted');
  });
  it('hides a lane button the PR does not have and all controls for read-only viewers', () => {
    const hostedOnly = block(true, ['hosted']);
    expect(hostedOnly).toContain('<summary aria-label="Hosted rounds">Hosted</summary>');
    expect(hostedOnly).not.toContain('CLI rounds');
    expect(hostedOnly).not.toContain('<summary aria-label="Close reviews">Close</summary>');
    const readonly = block(false, ['hosted', 'cli']);
    expect(readonly).not.toMatch(/aria-label="(?:Hosted|CLI) rounds"|>Priority</u);
    expect(readonly).not.toContain('<summary aria-label="Close reviews">Close</summary>');
    expect(readonly).toContain('Reviews paused');
  });
});
