import { QueryClient, QueryObserver } from '@tanstack/react-query';
import { refreshProjectMetadata } from './project-metadata';
import { validMetadataPage } from './presentation';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { renderToStaticMarkup } from './detail-markup.test-support';
import { Api } from './api';
import {
  roundProgressAllowance,
  roundProgressState,
  roundProgressStopReason,
  validRoundProgress,
  type ReviewRoundProgress,
} from './review-progress';
import { ReviewProgressView } from './review-progress-view';
import { ReviewOperationWaitBadge, reviewQueueDescription, reviewWaitExpandedForKey } from './review-operation-wait';

const project = { id: 'project_one', name: 'Progress', github_repository_id: 1, repository: 'owner/project' };
const current: ReviewRoundProgress = {
  channel: 'hosted',
  configured: true,
  revision: 3,
  epoch: 2,
  closed: false,
  minimum: 0,
  maximum: 5,
  taper: 1,
  used: 2,
  dry: 0,
  tapered: false,
  pending: 1,
};
const absent: ReviewRoundProgress = {
  channel: 'cli',
  configured: false,
  revision: 0,
  epoch: 0,
  closed: false,
  minimum: 0,
  maximum: 0,
  taper: 0,
  used: 0,
  dry: 0,
  tapered: false,
  pending: 0,
};
const result = {
  project_id: project.id,
  evaluated_at: '2026-10-19T00:00:00Z',
  items: [{ pull_number: 31, channels: [current, absent] }],
};
const clients: Api[] = [];
function json(value: unknown) {
  return new Response(JSON.stringify(value), { headers: { 'content-type': 'application/json' } });
}
async function connected() {
  vi.stubGlobal('location', { origin: 'https://service.example' });
  const api = new Api('private-progress-token', project.id);
  clients.push(api);
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL) =>
      String(input).endsWith('/instance') ? json({ instance_id: 'instance_one' }) : json(project),
    ),
  );
  await api.connect();
  return api;
}
afterEach(() => {
  clients.splice(0).forEach((api) => api.close());
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

describe('current round progress', () => {
  it('uses one bounded GET and binds results to the requested project, pulls and channel order', async () => {
    const api = await connected();
    const fetch = vi.fn(async (_input: RequestInfo | URL, _init?: RequestInit) => json(result));
    vi.stubGlobal('fetch', fetch);
    expect(await api.reviewProgress([31])).toEqual(result);
    expect(fetch).toHaveBeenCalledTimes(1);
    expect(String(fetch.mock.calls[0][0])).toContain('/reviews/rounds/progress?pull_numbers=31');
    expect(fetch.mock.calls[0][1]?.method ?? 'GET').toBe('GET');
    expect(new Headers(fetch.mock.calls[0][1]?.headers).get('X-FC-Operation-Wait')).toBe('5');
    expect(new Headers(fetch.mock.calls[0][1]?.headers).get('X-FC-Review-Queue-Details')).toBe('v3');
  });
  it('refuses invalid selectors before any network request', async () => {
    const api = await connected();
    const fetch = vi.fn();
    vi.stubGlobal('fetch', fetch);
    for (const value of [[], [0], [-1], [1.5], [2147483648], [31, 31], Array.from({ length: 101 }, (_, i) => i + 1)])
      await expect(api.reviewProgress(value)).rejects.toMatchObject({ code: 'invalid_request' });
    expect(fetch).not.toHaveBeenCalled();
  });
  it('distinguishes slot holders, earlier requests and returned results', () => {
    const queue = { holding: [6], ahead: [8, 2] };
    const queued = { ...current, pending_execution: 1, pending_adjudication: 0, queue };
    expect(validRoundProgress(queued, 'hosted')).toBe(true);
    expect(reviewQueueDescription(queue)).toBe('Holding a slot: #6. Ahead in queue: #8, #2.');
    expect(renderToStaticMarkup(<ReviewProgressView value={queued} queued status="3rd in Hosted queue" />)).not.toMatch(
      /review request pending|awaiting review result/u,
    );
    for (const invalid of [
      {},
      { ahead: [1, 1] },
      { ahead: [1], holding: [1] },
      { ahead: [1], more: true },
      { holding: [2], other_project: 'private' },
    ]) {
      expect(validRoundProgress({ ...queued, queue: invalid }, 'hosted')).toBe(false);
    }
  });
  it('refuses malformed or cross-scoped progress instead of displaying invented limits', async () => {
    const api = await connected();
    const badChannels = [
      { ...current, used: 6 },
      { ...current, pending: -1 },
      { ...current, pending: 33 },
      { ...current, epoch: 4 },
      { ...current, taper: 0 },
      { ...current, configured: false },
      { ...absent, maximum: 8 },
    ];
    const bad = [
      { ...result, project_id: 'project_other' },
      { ...result, evaluated_at: 'not-time' },
      { ...result, items: [] },
      { ...result, items: [{ ...result.items[0], pull_number: 32 }] },
      { ...result, items: [{ pull_number: 31, channels: [absent, current] }] },
      ...badChannels.map((channel) => ({ ...result, items: [{ pull_number: 31, channels: [channel, absent] }] })),
    ];
    for (const value of bad) {
      vi.stubGlobal(
        'fetch',
        vi.fn(async () => json(value)),
      );
      await expect(api.reviewProgress([31])).rejects.toMatchObject({ code: 'invalid_response' });
    }
  });
  it('accepts one private Hosted lane holder outside the requested PRs', async () => {
    const api = await connected();
    const attempt = {
      source_attempt_id: `review_attempt_${'a'.repeat(32)}`,
      channel: 'hosted',
      head_sha: 'b'.repeat(40),
      state: 'uncertain',
      reason: 'hosted_finished_inventory_unproven',
      started_at: result.evaluated_at,
      finished_at: '',
      duration_seconds: null,
      source_run_id: '',
      trigger_id: '42',
      provider_review_id: '',
    };
    const hold = { pull_number: 87, attempt };
    const response = { ...result, hosted_lane_hold: hold };
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => json(response)),
    );
    expect(await api.reviewProgress([31])).toEqual(response);
    for (const invalid of [
      { ...hold, pull_number: 0 },
      { ...hold, attempt: { ...attempt, channel: 'cli' } },
      { ...hold, attempt: { ...attempt, state: 'failed' } },
    ]) {
      vi.stubGlobal(
        'fetch',
        vi.fn(async () => json({ ...result, hosted_lane_hold: invalid })),
      );
      await expect(api.reviewProgress([31])).rejects.toMatchObject({ code: 'invalid_response' });
    }
  });
  it('retains the ordinary deadline and cancellation without a second request', async () => {
    const api = await connected();
    vi.useFakeTimers();
    const fetch = vi.fn(
      (_input: RequestInfo | URL, init: RequestInit) =>
        new Promise<Response>((_resolve, reject) => {
          init.signal!.addEventListener('abort', () => reject(new DOMException('aborted', 'AbortError')), {
            once: true,
          });
        }),
    );
    vi.stubGlobal('fetch', fetch);
    const pending = api.reviewProgress([31]).catch((error) => error);
    await vi.advanceTimersByTimeAsync(5000);
    expect(await pending).toMatchObject({ code: 'deadline_exceeded' });
    expect(fetch).toHaveBeenCalledTimes(1);
    const selected = new AbortController();
    const cancelled = api.reviewProgress([31], selected.signal).catch((error) => error);
    selected.abort();
    expect(await cancelled).toMatchObject({ code: 'cancelled' });
    expect(fetch).toHaveBeenCalledTimes(2);
  });
  it('keeps historical run counts separate and does not turn allowance into permission to dispatch', () => {
    const html = renderToStaticMarkup(<ReviewProgressView value={current} />);
    // "Further" counts beyond the pending review, whose own clean result could end the lane.
    expect(html).toContain('Up to 2 further reviews');
    expect(html).not.toContain('of 5 used');
    expect(html).toContain('1 review pending');
    expect(html).toContain('Clean streak 0/1');
    expect(html).not.toMatch(/Ready|Idle|run recorded|coverage/i);
    expect(renderToStaticMarkup(<ReviewProgressView value={absent} />)).toBe('');
    expect(roundProgressState({ ...current, closed: true })).toBe('No reviews remaining');
    expect(roundProgressState({ ...current, tapered: true, dry: 1 })).toBe('No reviews remaining');
    expect(roundProgressState({ ...current, used: 5 })).toBe('No reviews remaining');
    const exact = renderToStaticMarkup(<ReviewProgressView value={{ ...current, minimum: 5 }} />);
    expect(exact).toContain('2 further reviews');
    expect(exact).not.toMatch(/Up to|At least/);
    const unreachable = renderToStaticMarkup(<ReviewProgressView value={{ ...current, taper: 4 }} />);
    expect(unreachable).toContain('2 further reviews');
    expect(unreachable).not.toMatch(/to 2 (more|further)/);
    // 3 rounds left (1 pending) cannot reach a 4-review clean streak.
    expect(unreachable).not.toContain('Clean streak');
    const lastPending = renderToStaticMarkup(
      <ReviewProgressView value={{ ...current, used: 4, pending: 1, dry: 0, taper: 2 }} />,
    );
    expect(lastPending).toContain('No further reviews');
    expect(lastPending).not.toContain('Clean streak');
    expect(
      renderToStaticMarkup(<ReviewProgressView value={{ ...current, used: 4, pending: 1, dry: 1, taper: 2 }} />),
    ).toContain('Clean streak 1/2');
    expect(renderToStaticMarkup(<ReviewProgressView value={{ ...current, minimum: 3, taper: 2 }} />)).toContain(
      '1 to 2 further reviews',
    );
    expect(renderToStaticMarkup(<ReviewProgressView value={{ ...current, pending: 0 }} />)).toContain(
      '1 to 3 more reviews',
    );
    // "Further" only while a review is pending: the count excludes that one.
    expect(
      renderToStaticMarkup(<ReviewProgressView value={{ ...current, maximum_unbounded: true, maximum: 0 }} />),
    ).toContain('Further reviews allowed');
    expect(
      renderToStaticMarkup(<ReviewProgressView value={{ ...current, used: 4, pending: 1 }} fixesDue={1} />),
    ).toContain('No further runs');
  });
  it('renders a minimum-only rule without fabricating an exhausted maximum', async () => {
    const value: ReviewRoundProgress = {
      ...current,
      maximum_unbounded: true,
      maximum: 0,
      minimum: 2001,
      used: 2000,
      dry: 0,
      pending: 0,
    };
    expect(validRoundProgress(value, 'hosted')).toBe(true);
    expect(roundProgressState(value)).toBe('More rounds allowed');
    const html = renderToStaticMarkup(<ReviewProgressView value={value} />);
    expect(html).toContain('At least 1 more review');
    expect(html).toContain('Clean streak 0/1');
    expect(html).not.toMatch(/remaining|of 0 used|Allowance used/u);
    const api = await connected();
    const response = { ...result, items: [{ pull_number: 31, channels: [value, absent] }] };
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => json(response)),
    );
    expect(await api.reviewProgress([31])).toEqual(response);
    expect(roundProgressState({ ...current, maximum: 0, used: 0, maximum_unbounded: false })).toBe(
      'No reviews remaining',
    );
  });
  it('shows a reopened channel as available with its earned streak and unchanged cap', async () => {
    const reopened = { ...current, used: 7, dry: 1, minimum: 7, maximum: 9, tapered: false, pending: 0 };
    expect(validRoundProgress(reopened, 'hosted')).toBe(true);
    expect(roundProgressState(reopened)).toBe('More rounds allowed');
    const html = renderToStaticMarkup(<ReviewProgressView value={reopened} />);
    expect(html).toContain('1 to 2 more reviews');
    expect(html).toContain('Clean streak target met');
    expect(html).not.toMatch(/No reviews remaining|At least/);
    const api = await connected();
    const response = { ...result, items: [{ pull_number: 31, channels: [reopened, absent] }] };
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => json(response)),
    );
    expect(await api.reviewProgress([31])).toEqual(response);
  });
  it('does not present an adopted exhausted allowance as zero completed history', () => {
    const tapered = renderToStaticMarkup(
      <ReviewProgressView value={{ ...current, maximum: 0, used: 0, dry: 1, taper: 1, tapered: true, pending: 0 }} />,
    );
    expect(tapered).toContain('Clean streak met');
    expect(tapered).not.toMatch(/of 0|Clean streak 1\/1/u);
    const exhausted = renderToStaticMarkup(
      <ReviewProgressView value={{ ...current, maximum: 0, used: 0, pending: 0 }} />,
    );
    expect(exhausted).toMatch(/Closed manually|Rounds used up|Clean streak met/u);
    expect(exhausted).not.toMatch(/of 0|Clean streak 0\/1/u);
  });
  it('keeps an added minimum visible when the retained clean streak already meets its target', () => {
    for (const dry of [1, 2]) {
      const value: ReviewRoundProgress = { ...current, minimum: 1, used: 0, dry, taper: 1, tapered: false, pending: 0 };
      expect(validRoundProgress(value, 'hosted')).toBe(true);
      const html = renderToStaticMarkup(<ReviewProgressView value={value} />);
      expect(html).toContain('1 to 5 more reviews');
      expect(html).toContain('Clean streak target met');
      // The streak detail opens on hover, focus or tap.
      expect(html).toContain(
        `${dry} reviews in a row with no accepted findings. This can end reviews once the minimum is met.`,
      );
      expect(html).not.toMatch(/Clean streak [12]\/1|No reviews remaining|Clean streak met/u);
    }
    const pendingStreak = renderToStaticMarkup(
      <ReviewProgressView value={{ ...current, minimum: 1, used: 0, dry: 1, taper: 2, pending: 0 }} />,
    );
    expect(pendingStreak).toContain('Clean streak 1/2');
    expect(pendingStreak).toContain('1 to 5 more reviews');
    expect(pendingStreak).not.toContain('Clean streak target met');
  });
  it('requires an explicit boolean and zero placeholder and rejects unsafe counters', () => {
    const value = {
      ...current,
      maximum_unbounded: true,
      maximum: 0,
      minimum: Number.MAX_SAFE_INTEGER,
      used: Number.MAX_SAFE_INTEGER,
      dry: 0,
    };
    expect(validRoundProgress(value, 'hosted')).toBe(true);
    for (const bad of [
      { ...value, maximum: 1 },
      { ...value, maximum_unbounded: false },
      { ...value, maximum_unbounded: null },
      { ...value, maximum_unbounded: 1 },
      { ...value, used: Number.MAX_SAFE_INTEGER + 1 },
      { ...value, dry: Number.MAX_SAFE_INTEGER + 1 },
      { ...absent, maximum_unbounded: true },
    ])
      expect(validRoundProgress(bad, bad.channel)).toBe(false);
  });

  it('accepts cumulative finite ceilings while retaining safe bounds and comparison guards', async () => {
    const value: ReviewRoundProgress = { ...current, minimum: 1001, maximum: 2001, used: 1000, dry: 2, pending: 0 };
    expect(validRoundProgress(value, 'hosted')).toBe(true);
    const api = await connected();
    const response = { ...result, items: [{ pull_number: 31, channels: [value, absent] }] };
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => json(response)),
    );
    expect(await api.reviewProgress([31])).toEqual(response);
    const edge: ReviewRoundProgress = {
      ...value,
      minimum: Number.MAX_SAFE_INTEGER - 1,
      maximum: Number.MAX_SAFE_INTEGER,
      used: Number.MAX_SAFE_INTEGER - 1,
      dry: 0,
    };
    expect(validRoundProgress(edge, 'hosted')).toBe(true);
    expect(renderToStaticMarkup(<ReviewProgressView value={edge} />)).toContain('1 more review');
    for (const bad of [
      { ...value, maximum: Number.MAX_SAFE_INTEGER + 1 },
      { ...value, minimum: value.maximum + 1 },
      { ...value, used: value.maximum + 1 },
      { ...value, pending: 33 },
      { ...value, epoch: value.revision + 1 },
    ])
      expect(validRoundProgress(bad, 'hosted')).toBe(false);
  });

  it('renders accepted findings resetting a retained streak without resetting cumulative use', () => {
    const value: ReviewRoundProgress = {
      ...current,
      channel: 'cli',
      minimum: 1001,
      maximum: 1002,
      used: 1001,
      dry: 0,
      taper: 1,
      tapered: false,
      pending: 0,
    };
    expect(validRoundProgress(value, 'cli')).toBe(true);
    expect(roundProgressState(value)).toBe('More rounds allowed');
    const html = renderToStaticMarkup(<ReviewProgressView value={value} />);
    expect(html).toContain('1 more review');
    expect(html).toContain('Clean streak 0/1');
    expect(html).not.toMatch(/Clean streak met|Clean streak target met|No reviews remaining/u);
    // One round left cannot reach a 3-review streak, so the streak is hidden.
    expect(renderToStaticMarkup(<ReviewProgressView value={{ ...value, taper: 3 }} />)).not.toContain('Clean streak');
  });

  it('derives the lane label and summary from one state so a stopped lane never offers more reviews', () => {
    // With a current status on line 1, line 2 still leads with the stop.
    const html = renderToStaticMarkup(
      <ReviewProgressView value={{ ...current, used: 5 }} status={<span>Needs adjudication</span>} />,
    );
    expect(html).toContain('>Needs adjudication</span>');
    expect(html).toContain('Rounds used up');
    expect(html).not.toMatch(/more review|Clean streak \d/u);
    const open = renderToStaticMarkup(<ReviewProgressView value={current} status={<span>Queued</span>} />);
    expect(open).toContain('Up to 2 further reviews');
    // Tone follows the state: a met limit reads done, a manual close is muted.
    expect(renderToStaticMarkup(<ReviewProgressView value={{ ...current, used: 5 }} />)).toContain(
      'review-lane-state-ok',
    );
    expect(renderToStaticMarkup(<ReviewProgressView value={{ ...current, closed: true }} />)).toContain(
      'review-lane-state-muted',
    );
  });

  it('shows each channel stop inline as one label', () => {
    const cases: [ReviewRoundProgress, string][] = [
      [{ ...current, closed: true }, 'Closed manually'],
      [{ ...current, tapered: true, dry: 1 }, 'Clean streak met'],
      [{ ...current, used: 5 }, 'Rounds used up'],
      [{ ...current, closed: true, used: 5 }, 'Rounds used up'],
      [{ ...current, closed: true, tapered: true, dry: 1 }, 'Clean streak met'],
    ];
    for (const [value, reason] of cases) {
      const html = renderToStaticMarkup(<ReviewProgressView value={value} />);
      expect(roundProgressState(value)).toBe('No reviews remaining');
      expect(roundProgressAllowance(value)).toBe('No reviews remaining');
      expect(roundProgressStopReason(value)).toBe(reason);
      expect(html).toContain('class="review-lane-state-label review-progress-state"');
      expect(html).toContain(`>${reason}</span>`);
      // A used-up or met limit is never reported as a manual close.
      if (reason !== 'Closed manually') expect(html).not.toContain('Closed manually');
      expect(html).not.toMatch(/<details|No reviews remaining/u);
      expect(html).not.toMatch(/Up to|At least|Clean streak 0\/1|Review closed/);
    }
    expect(roundProgressStopReason(current)).toBeUndefined();
    expect(roundProgressStopReason({ ...current, maximum_unbounded: true, maximum: 0 })).toBeUndefined();
  });
});

describe('pending review stages', () => {
  it('distinguishes result collection from completed results awaiting adjudication', () => {
    const awaiting = renderToStaticMarkup(
      <ReviewProgressView value={{ ...current, pending: 1, pending_execution: 0, pending_adjudication: 1 }} />,
    );
    expect(awaiting).toContain('1 awaiting adjudication');
    expect(awaiting).not.toContain('in flight');
    expect(awaiting).not.toContain('awaiting review result');
    const mixed = renderToStaticMarkup(
      <ReviewProgressView value={{ ...current, pending: 2, pending_execution: 1, pending_adjudication: 1 }} />,
    );
    expect(mixed).toContain('1 awaiting review result');
    expect(mixed).toContain('1 awaiting adjudication');
    expect(mixed).not.toContain('awaiting fixes');
  });
});

describe('operation wait accessibility', () => {
  it('exposes CLI quota details as a keyboard-focusable expandable button', () => {
    const html = renderToStaticMarkup(
      <ReviewOperationWaitBadge
        channel="cli"
        wait={{
          baseline_attempt_id: `review_attempt_${'a'.repeat(32)}`,
          retry_not_before: '2026-11-11T00:00:00Z',
          paused: false,
        }}
      />,
    );
    expect(html).toContain('role="button"');
    expect(html).toContain('aria-expanded="false"');
    expect(html).toContain('tabindex="0"');
    const controlled = /aria-controls="([^"]+)"/u.exec(html)?.[1];
    expect(controlled).toBeTruthy();
    expect(html).toContain(`aria-describedby="${controlled}"`);
    expect(html).toContain(`id="${controlled}"`);
    expect(html).toContain('role="tooltip"');
  });

  it('toggles wait details on Enter and Space and closes them on Escape', () => {
    for (const key of ['Enter', ' ']) {
      expect(reviewWaitExpandedForKey(key, false)).toBe(true);
      expect(reviewWaitExpandedForKey(key, true)).toBe(false);
    }
    expect(reviewWaitExpandedForKey('Escape', true)).toBe(false);
    expect(reviewWaitExpandedForKey('Escape', false)).toBe(false);
    expect(reviewWaitExpandedForKey('ArrowDown', false)).toBeUndefined();
    expect(reviewWaitExpandedForKey('Tab', true)).toBeUndefined();
  });
});

// Configuration refresh updates current queue priority without touching retained history.
describe('configuration event progress refresh', () => {
  it('refreshes open current progress without refreshing history or another session', async () => {
    const client = new QueryClient({
      defaultOptions: { queries: { retry: false, staleTime: Infinity, gcTime: Infinity } },
    });
    const key = ['fc', 'session', 'instance', 'project_one', 'worker'];
    const progressKey = [...key, 'reviews', 'current', 'round-progress', [7]];
    const before: ReviewRoundProgress = { ...current, wait: { paused: false, queue_ahead_pull_number: 4 } };
    const after: ReviewRoundProgress = { ...current, wait: { paused: false, queue_ahead_pull_number: 9 } };
    client.setQueryData(progressKey, before);
    let reads = 0;
    const observer = new QueryObserver(client, {
      queryKey: progressKey,
      queryFn: async () => {
        reads++;
        return after;
      },
    });
    let html = '';
    const render = () => {
      html = renderToStaticMarkup(<ReviewOperationWaitBadge wait={observer.getCurrentResult().data!.wait!} />);
    };
    const stop = observer.subscribe(render);
    render();
    const untouched = [
      [...key, 'reviews', 'snapshot_old', 'run', 'run_one'],
      ['fc', 'other_session', 'instance', 'project_one', 'worker', 'reviews', 'current', 'round-progress', [7]],
      [...key, 'inbox', ''],
    ];
    for (const queryKey of untouched) client.setQueryData(queryKey, 'retained');
    const change = {
      items: [
        { event_type: 'reviews.configured', resource_id: 'project_one', revision: 2, event_cursor: 'event_cursor' },
      ],
      event_cursor: 'page_cursor',
      has_more: false,
    };
    try {
      expect(html).toContain('Behind #4');
      if (!validMetadataPage(change, 25)) throw new Error('configuration event rejected by browser decoder');
      await refreshProjectMetadata(client, key, change, new AbortController().signal);
      expect(reads).toBe(1);
      expect(html).toContain('Behind #9');
      expect(html).not.toContain('Behind #4');
      for (const queryKey of untouched) {
        expect(client.getQueryData(queryKey)).toBe('retained');
        expect(client.getQueryState(queryKey)?.isInvalidated).toBe(false);
      }
    } finally {
      stop();
      client.clear();
    }
  });
});
