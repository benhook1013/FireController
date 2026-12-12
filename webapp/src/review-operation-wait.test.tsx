import { afterEach, describe, expect, it, vi } from 'vitest';
import { renderToStaticMarkup } from './detail-markup.test-support';
import {
  ReviewOperationWaitBadge,
  operationWaitLabel,
  validOperationWait,
  type ReviewOperationWait,
} from './review-operation-wait';
import { ReviewProgressView } from './review-progress-view';
import { validRoundProgress, type ReviewRoundProgress } from './review-progress';

const wait: ReviewOperationWait = {
  baseline_attempt_id: `review_attempt_${'a'.repeat(32)}`,
  retry_not_before: '2026-10-30T12:30:00Z',
  paused: false,
};
const progress: ReviewRoundProgress = {
  channel: 'hosted',
  configured: true,
  revision: 4,
  epoch: 1,
  closed: false,
  minimum: 2,
  maximum: 4,
  taper: 2,
  used: 1,
  dry: 0,
  tapered: false,
  pending: 1,
  pending_execution: 1,
  pending_adjudication: 0,
  wait,
};
afterEach(() => vi.useRealTimers());

describe('retained automatic review waiting', () => {
  it('labels future and due deadlines without promising a provider start', () => {
    vi.useFakeTimers();
    vi.setSystemTime('2026-10-30T12:00:00Z');
    expect(operationWaitLabel(wait)).toBe('Rate limit · retry in 30m');
    const future = renderToStaticMarkup(<ReviewOperationWaitBadge wait={wait} />);
    expect(future).toContain('Rate limit · retry in 30m');
    expect(future).toContain('rate limit is used up, so no review has started. FireController checks again in 30m.');
    // Times stay relative to now, never a clock time.
    expect(future).not.toMatch(/\d{1,2}:\d{2}/u);
    expect(future).toContain('data-lane-label-tone="timed"');
    vi.setSystemTime('2026-10-30T12:30:01Z');
    expect(operationWaitLabel(wait)).toBe('Rate limit · retry due');
    expect(renderToStaticMarkup(<ReviewOperationWaitBadge wait={wait} />)).toContain('data-lane-label-tone="timed"');
    expect(operationWaitLabel({ ...wait, paused: true })).toBe('Paused');
    expect(renderToStaticMarkup(<ReviewOperationWaitBadge wait={{ ...wait, paused: true }} />)).toContain(
      'Resume this request to let it run.',
    );
    expect(operationWaitLabel({ paused: false })).toBe('Waiting');
  });
  it('preserves limits/counts without claiming that queued cooldown is a review in flight', () => {
    expect(validRoundProgress(progress, 'hosted')).toBe(true);
    const html = renderToStaticMarkup(<ReviewProgressView value={progress} />);
    expect(html).toContain('1 to 2 further reviews');
    expect(html).toContain('Clean streak 0/2');
    expect(html).not.toMatch(/in flight|awaiting review result|review pending/u);
    const adjudication = renderToStaticMarkup(
      <ReviewProgressView value={{ ...progress, pending: 2, pending_adjudication: 1 }} />,
    );
    expect(adjudication).toContain('1 awaiting adjudication');
    const active = renderToStaticMarkup(<ReviewProgressView value={{ ...progress, wait: undefined }} />);
    expect(active).toContain('1 awaiting review result');
  });
  it('shows CLI quota waiting with the next recheck as the best-guess resume time', () => {
    vi.useFakeTimers();
    vi.setSystemTime('2026-10-30T12:00:00Z');
    const cliProgress: ReviewRoundProgress = { ...progress, channel: 'cli' };
    expect(validRoundProgress(cliProgress, 'cli')).toBe(true);
    // Without a provider estimate, the next quota recheck is the best guess.
    expect(operationWaitLabel(wait, Date.now(), 'cli')).toBe('Quota wait · in 30m');
    const html = renderToStaticMarkup(<ReviewOperationWaitBadge wait={wait} channel="cli" />);
    expect(html).toContain('Quota wait');
    expect(html).toContain('Next quota recheck:');
    expect(html).toContain('Review starts depend on quota at the recheck.');
    expect(html).not.toContain('Rate limit · retry in ');
    expect(html).toContain('data-lane-label-tone="timed"');
    const counts = renderToStaticMarkup(<ReviewProgressView value={cliProgress} />);
    expect(counts).toContain('1 to 2 further reviews');
    expect(counts).not.toContain('awaiting review result');
    expect(operationWaitLabel({ ...wait, paused: true }, Date.now(), 'cli')).toBe('Paused');
    vi.setSystemTime('2026-10-30T12:30:01Z');
    expect(operationWaitLabel(wait, Date.now(), 'cli')).toBe('Quota wait');
  });
  it('requires boolean paused and attributable canonical deadline pairs', () => {
    expect(validOperationWait(wait, 'hosted')).toBe(true);
    expect(validOperationWait({ paused: true }, 'hosted')).toBe(true);
    for (const bad of [
      null,
      {},
      { ...wait, paused: null },
      { ...wait, retry_not_before: 'tomorrow' },
      { ...wait, retry_not_before: null },
      { ...wait, baseline_attempt_id: 'other' },
      { ...wait, private_capture: 'secret' },
      { paused: false, retry_not_before: wait.retry_not_before },
    ])
      expect(validOperationWait(bad, 'hosted')).toBe(false);
    expect(validOperationWait(wait, 'cli')).toBe(true);
    expect(validOperationWait(wait, 'other')).toBe(false);
  });
});

describe('retained CLI full-capacity estimate', () => {
  const allowance = {
    kind: 'cli_exhausted' as const,
    observed_at: '2026-10-30T12:00:00Z',
    remaining: 0,
    limit: 3,
    full_capacity_in_ms: 3600000,
    rolling_window_ms: 86400000,
  };
  it('shows the provider estimate and server recheck as distinct facts, including elapsed and zero estimates', () => {
    vi.useFakeTimers();
    vi.setSystemTime('2026-10-30T12:15:00Z');
    const value = { ...wait, cli_allowance: allowance };
    expect(validOperationWait(value, 'cli')).toBe(true);
    const html = renderToStaticMarkup(<ReviewOperationWaitBadge wait={value} channel="cli" />);
    expect(html).toContain('Provider full-capacity estimate:');
    expect(html).toContain('Next quota recheck:');
    expect(html.match(/class="badge /gu)).toHaveLength(1);
    expect(html).toContain('aria-describedby=');
    expect(html).toContain('tabindex="0"');
    expect(html).toContain('hidden="" role="tooltip"');
    // CodeRabbit's full-capacity estimate (45m) beats the earlier recheck (15m).
    expect(html).toMatch(/<span[^>]+review-quota-label[^>]+>Quota wait · in 45m<\/span>/u);
    expect(html).not.toContain('<button');
    expect(html).toContain('>in 45m</time>');
    expect(html).toContain('>in 15m</time>');
    expect(html).toContain('dateTime="2026-10-30T13:00:00.000Z"');
    expect(html).toContain('Review starts depend on quota at the recheck.');
    expect(html).not.toContain('(past estimate)');
    vi.setSystemTime('2026-10-30T13:15:00Z');
    expect(renderToStaticMarkup(<ReviewOperationWaitBadge wait={value} channel="cli" />)).toContain('(past estimate)');
    const zero = { ...value, cli_allowance: { ...allowance, full_capacity_in_ms: 0 } };
    expect(validOperationWait(zero, 'cli')).toBe(true);
    expect(renderToStaticMarkup(<ReviewOperationWaitBadge wait={zero} channel="cli" />)).toContain('(past estimate)');
    expect(
      renderToStaticMarkup(<ReviewOperationWaitBadge wait={{ ...value, paused: true }} channel="cli" />),
    ).toContain('Retained recheck:');
    expect(renderToStaticMarkup(<ReviewOperationWaitBadge wait={wait} channel="cli" />)).not.toContain(
      'Provider full-capacity estimate:',
    );
  });
  it('requires exact attributable bounded allowance fields and never accepts this on Hosted', () => {
    expect(validOperationWait({ ...wait, cli_allowance: allowance }, 'hosted')).toBe(false);
    expect(validOperationWait({ paused: false, cli_allowance: allowance }, 'cli')).toBe(false);
    for (const change of [
      { observed_at: '2026-02-30T12:00:00Z' },
      { observed_at: 'bad' },
      { remaining: 1 },
      { limit: 0 },
      { limit: 10001 },
      { full_capacity_in_ms: undefined },
      { full_capacity_in_ms: -1 },
      { full_capacity_in_ms: 86400001 },
      { full_capacity_in_ms: 0.5 },
      { rolling_window_ms: 0 },
      { kind: 'other' },
      { extra: 'private' },
    ])
      expect(validOperationWait({ ...wait, cli_allowance: { ...allowance, ...change } }, 'cli')).toBe(false);
  });
});

describe('accepted Hosted queue priority', () => {
  it('shows Behind without a visible countdown and retains the next request countdown', () => {
    const queued = { ...wait, queue_ahead_pull_number: 4 };
    const html = renderToStaticMarkup(<ReviewOperationWaitBadge wait={queued} />);
    expect(html).toContain('Behind #4');
    expect(html).not.toContain('Rate limit · retry in ');
    expect(html).toContain('Earliest recheck:');
    expect(operationWaitLabel(wait, Date.parse('2026-10-30T12:00:00Z'))).toBe('Rate limit · retry in 30m');
    expect(operationWaitLabel({ ...queued, paused: true })).toBe('Paused');
  });
  it('rejects malformed, paused and cross-channel priority hints', () => {
    expect(validOperationWait({ ...wait, queue_ahead_pull_number: 4 }, 'hosted')).toBe(true);
    for (const value of [0, -1, 1.5, 2147483648, '4', null])
      expect(validOperationWait({ ...wait, queue_ahead_pull_number: value }, 'hosted')).toBe(false);
    expect(validOperationWait({ ...wait, queue_ahead_pull_number: 4 }, 'cli')).toBe(false);
    expect(validOperationWait({ ...wait, queue_ahead_pull_number: 4, paused: true }, 'hosted')).toBe(false);
  });
});
