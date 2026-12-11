import { describe, expect, it } from 'vitest';
import { reviewAttemptCause, reviewAttemptStatus } from './review-attempt-status';
import type { ReviewAttemptSummary } from './types';
import type { ReviewRoundProgress } from './review-progress';

const attempt: ReviewAttemptSummary = {
  source_attempt_id: 'attempt',
  channel: 'cli',
  head_sha: 'a'.repeat(40),
  state: 'failed',
  reason: 'admission_changed',
  started_at: '2026-11-01T00:00:00Z',
  finished_at: '2026-11-01T00:00:20Z',
  duration_seconds: 20,
  source_run_id: '',
  trigger_id: '',
  provider_review_id: '',
};
const progress: ReviewRoundProgress = {
  channel: 'cli',
  configured: true,
  revision: 1,
  epoch: 1,
  closed: false,
  minimum: 0,
  maximum: 7,
  taper: 2,
  used: 6,
  dry: 0,
  tapered: false,
  pending: 0,
  pending_execution: 0,
  pending_adjudication: 0,
};

describe('attempt activity is separate from a PR review verdict', () => {
  it('shows unresolved process attention, retaining diagnostics without a Failed verdict', () => {
    const value = reviewAttemptStatus(attempt, progress, { text: 'Up next' });
    expect(value).toMatchObject({ text: 'Last stop · Admission changed', kind: 'history' });
    expect(value?.description).toContain('The review attempt stopped');
    expect(value?.description).toContain('No pending recovery is recorded');
    expect(value?.description).toContain('failed (admission_changed)');
    expect(progress.used).toBe(6);
    expect(attempt.reason).toBe('admission_changed');
  });
  it('does not infer retry from head movement, queue position, missing progress or combined pending counts', () => {
    expect(
      reviewAttemptStatus({ ...attempt, head_sha: 'b'.repeat(40) }, undefined, { text: 'Up next' })?.description,
    ).toContain('Current recovery status is unavailable');
    expect(
      reviewAttemptStatus(attempt, {
        ...progress,
        pending: 1,
        pending_execution: undefined,
        pending_adjudication: undefined,
      }),
    ).toMatchObject({ text: 'Pending' });
  });
  it('uses the reason on a stopped comparison until a newer current check explains the lane', () => {
    const stopped = { ...attempt, state: 'held' as const, reason: 'predecessor_parent_moved' };
    const current = { text: 'Up next', checkedAt: '2026-11-01T00:00:21Z' };
    expect(reviewAttemptStatus(stopped, progress, { ...current, checkedAt: stopped.started_at })?.text).toBe(
      'Last stop · Stale ancestor base',
    );
    expect(reviewAttemptStatus(stopped, progress, current)).toMatchObject({
      text: 'Up next',
      description: expect.stringContaining('earlier in the stack had a stale base'),
    });
    expect(reviewAttemptStatus({ ...stopped, trigger_id: '1234' }, progress, current)?.text).toBe(
      'Last stop · Stale ancestor base',
    );
    expect(reviewAttemptStatus({ ...stopped, reason: 'future_scheduler_stop' }, progress)?.text).toBe(
      'Last stop · Future scheduler stop',
    );
  });
  it('uses explicit execution and adjudication stages instead of the older failure', () => {
    expect(reviewAttemptStatus(attempt, { ...progress, pending: 1, pending_execution: 1 })).toMatchObject({
      text: 'Queued',
    });
    expect(reviewAttemptStatus(attempt, { ...progress, pending: 1, pending_adjudication: 1 })).toEqual({
      text: 'Needs adjudication',
    });
    expect(reviewAttemptStatus(undefined, { ...progress, pending: 1, pending_execution: 1 })).toMatchObject({
      text: 'Queued',
    });
  });
  it('defers to actual provider waits or pause without claiming a running retry', () => {
    for (const paused of [false, true])
      expect(
        reviewAttemptStatus(attempt, {
          ...progress,
          pending: 1,
          pending_execution: 1,
          wait: {
            paused,
            baseline_attempt_id: `review_attempt_${'a'.repeat(32)}`,
            retry_not_before: '2026-11-02T00:00:00Z',
          },
        }),
      ).toBeUndefined();
  });
  it('names a stopped Hosted allowance check and lets a verified cooldown take precedence', () => {
    const held = {
      ...attempt,
      channel: 'hosted' as const,
      state: 'held' as const,
      reason: 'hosted_allowance_unproven',
    };
    const hostedProgress = { ...progress, channel: 'hosted' as const };
    expect(reviewAttemptStatus(held, hostedProgress)).toMatchObject({ text: 'Allowance unverified' });
    const pending = { ...held, reason: 'hosted_allowance_reply_pending' };
    expect(reviewAttemptStatus(pending, hostedProgress)).toMatchObject({
      text: 'Allowance reply missing',
    });
    const replyWait = {
      operation_id: `review_operation_${'b'.repeat(32)}`,
      attempt_id: pending.source_attempt_id,
      state: 'waiting' as const,
      checks: 1,
      next_check_at: new Date(Date.now() + 4.5 * 60000).toISOString(),
      deadline_at: new Date(Date.now() + 3600000).toISOString(),
    };
    expect(reviewAttemptStatus(pending, { ...hostedProgress, reply_wait: replyWait })).toMatchObject({
      text: 'Waiting for CodeRabbit · recheck in 5m',
    });
    const retained = { text: 'Not scheduled', checkedAt: '2026-11-01T00:00:21Z' };
    const waiting = { ...hostedProgress, reply_wait: replyWait };
    expect(reviewAttemptStatus(pending, waiting, retained, false, pending.head_sha)?.text).toMatch(
      /^Waiting for CodeRabbit/u,
    );
    expect(reviewAttemptStatus(pending, waiting, retained, false, 'b'.repeat(40))?.text).toBe('Not scheduled');
    expect(
      reviewAttemptStatus(pending, {
        ...hostedProgress,
        reply_wait: { ...replyWait, state: 'expired', next_check_at: undefined },
      }),
    ).toMatchObject({ text: 'CodeRabbit didn’t reply', kind: 'attention' });
    expect(
      reviewAttemptStatus(pending, {
        ...hostedProgress,
        reply_wait: { ...replyWait, state: 'expired', next_check_at: undefined, outcome: 'generation_limit' },
      }),
    ).toMatchObject({ text: 'Allowance retry limit reached', kind: 'attention' });
    expect(reviewAttemptStatus({ ...held, trigger_id: '1234' }, hostedProgress)).toMatchObject({
      text: 'Last stop · Hosted allowance unproven',
    });
    expect(
      reviewAttemptStatus(held, {
        ...hostedProgress,
        wait: {
          paused: false,
          baseline_attempt_id: `review_attempt_${'a'.repeat(32)}`,
          retry_not_before: '2026-11-02T00:00:00Z',
        },
      }),
    ).toBeUndefined();
  });
  it('shows an exact failed CLI quota lookup before an already selected comparison', () => {
    const held = { ...attempt, state: 'held' as const, reason: 'allowance_provider_lookup_failed' };
    const retained = { text: 'Not scheduled', checkedAt: '2026-11-01T00:00:21Z' };
    expect(reviewAttemptStatus(held, progress, retained, false, held.head_sha)).toMatchObject({
      text: 'CLI quota check failed',
      description: 'CodeRabbit’s quota lookup failed. The review did not start.',
    });
    expect(reviewAttemptStatus(held, progress, retained, false, 'b'.repeat(40))?.text).toBe('Not scheduled');
    expect(reviewAttemptStatus(held, { ...progress, closed: true }, retained, false, held.head_sha)?.text).toBe(
      'Closed',
    );
  });
  it('distinguishes preparation from active execution without using the current head as a cancellation signal', () => {
    for (const state of ['prepared', 'posting', 'active'] as const) {
      expect(reviewAttemptStatus({ ...attempt, state, reason: undefined, finished_at: '' }, progress)).toMatchObject({
        text: state === 'active' ? 'Reviewing' : 'Starting',
        activity: { startedAt: attempt.started_at },
      });
    }
    // Preparation runs the limit check; nothing is requested yet, so there is no activity.
    const checking = reviewAttemptStatus(
      { ...attempt, state: 'preparing', reason: undefined, finished_at: '' },
      progress,
    );
    expect(checking?.activity).toBeUndefined();
    expect(checking?.text).toBe(attempt.channel === 'hosted' ? 'Checking rate limit' : 'Checking quota');
    expect(reviewAttemptStatus({ ...attempt, state: 'active' }, progress)).toBeUndefined();
  });
  it('does not hide an uncertain provider outcome behind a new request, adjudication or closure', () => {
    for (const change of [
      {},
      { pending: 1, pending_execution: 1 },
      { pending: 1, pending_adjudication: 1 },
      { closed: true },
      { wait: { paused: false } },
    ]) {
      expect(reviewAttemptStatus({ ...attempt, state: 'uncertain' }, { ...progress, ...change })).toMatchObject({
        text: 'Needs agent attention',
        kind: 'attention',
      });
    }
  });
  it('explains a stopped dependency attempt without inventing an automatic retry', () => {
    const result = reviewAttemptStatus({ ...attempt, state: 'held', reason: 'predecessor_unfinished' }, progress);
    expect(result?.text).toBe('Last stop · Dependency hold');
    expect(result?.description).toContain('No retry is confirmed');
    expect(
      reviewAttemptStatus(
        { ...attempt, state: 'held', reason: 'predecessor_unfinished' },
        { ...progress, pending: 1, pending_execution: 1 },
      )?.text,
    ).toBe('Queued');
  });
  it('keeps merged/closed history quiet and closed grants separate from unfinished activity', () => {
    expect(reviewAttemptStatus(attempt, progress, { text: 'Up next' }, true)).toMatchObject({
      text: 'Past attempt',
      kind: 'history',
    });
    expect(reviewAttemptStatus({ ...attempt, state: 'active', finished_at: '' }, progress, undefined, true)?.text).toBe(
      'Past attempt',
    );
    expect(reviewAttemptStatus(attempt, { ...progress, closed: true })).toEqual({ text: 'Closed' });
    expect(
      reviewAttemptStatus({ ...attempt, state: 'active', finished_at: '' }, { ...progress, closed: true })?.text,
    ).toBe('Reviewing');
    expect(reviewAttemptStatus({ ...attempt, state: 'completed' }, progress, undefined, true)).toBeUndefined();
    expect(reviewAttemptStatus({ ...attempt, state: 'uncertain' }, progress, undefined, true)?.description).toContain(
      'provider outcome remains unconfirmed',
    );
  });
  it('keeps cancelled and unknown states distinct and resumes normal position after completion', () => {
    expect(reviewAttemptStatus({ ...attempt, state: 'cancelled' }, progress)).toMatchObject({
      text: 'Attempt cancelled',
      kind: 'history',
    });
    expect(reviewAttemptStatus({ ...attempt, state: 'unknown' }, progress)).toMatchObject({
      text: 'Status unknown',
      kind: 'attention',
    });
    expect(reviewAttemptStatus({ ...attempt, state: 'completed' }, progress, { text: 'Up next' })).toEqual({
      text: 'Up next',
    });
  });
});

describe('visible attempt reasons', () => {
  it.each([
    ['admission_changed', 'Review eligibility changed before start'],
    ['predecessor_unfinished', 'Waiting for earlier PR work'],
    ['hosted_finished_inventory_unproven', 'CodeRabbit finished. FireController could not verify all findings.'],
    [
      'hosted_finished_incomplete',
      'CodeRabbit finished but FireController couldn’t read the review. The review agent records it by hand.',
    ],
    ['allowance_exhausted', 'Included CLI quota was exhausted'],
    ['constructor', 'Constructor'],
    ['new_safe_reason', 'New safe reason'],
  ])('explains %s without hiding the diagnostic', (reason, cause) => {
    const value = { ...attempt, reason };
    expect(reviewAttemptCause(value)).toBe(cause);
    const status = reviewAttemptStatus(value, progress);
    expect(status?.cause).toBe(cause);
    expect(status?.description).toContain(reason);
  });
  it('makes absent reasons explicit and keeps a past failure separate from pending recovery', () => {
    expect(reviewAttemptStatus({ ...attempt, reason: undefined }, progress)?.cause).toBe('No reason was recorded');
    expect(reviewAttemptStatus({ ...attempt, state: 'uncertain', reason: undefined }, progress)?.cause).toBe(
      'The provider outcome is unconfirmed',
    );
    expect(reviewAttemptStatus(attempt, { ...progress, pending: 1, pending_execution: 1 })?.cause).toBeUndefined();
    expect(reviewAttemptStatus({ ...attempt, state: 'completed', reason: undefined }, progress)?.cause).toBeUndefined();
  });
});

it('does not infer that a changed source prevented provider execution', () => {
  const value = reviewAttemptStatus({ ...attempt, state: 'uncertain', reason: 'source_changed' }, progress);
  expect(value?.cause).toBe('The review comparison changed');
  expect(value?.cause).not.toContain('before start');
  expect(value?.description).toContain('provider outcome is unconfirmed');
});

describe('cancelled queued waits do not become current process attention', () => {
  const held = {
    ...attempt,
    source_attempt_id: `review_attempt_${'a'.repeat(32)}`,
    state: 'held' as const,
    reason: 'allowance_exhausted',
  };
  const cancelled_wait = {
    baseline_attempt_id: held.source_attempt_id,
    head_sha: held.head_sha,
    cancelled_at: '2026-11-01T00:01:00Z',
  };
  const current = { ...progress, cancelled_wait };
  it('shows no current badge for the exact unused held baseline while preserving full history', () => {
    const before = JSON.stringify({ held, current });
    const value = reviewAttemptStatus(held, current, { text: 'Up next' });
    expect(value).toBeUndefined();
    expect(reviewAttemptStatus(held, current, undefined, true)).toMatchObject({
      text: 'Past attempt',
      kind: 'history',
    });
    expect(reviewAttemptStatus(held, current, undefined, true)?.description).toContain('held (allowance_exhausted)');
    expect(JSON.stringify({ held, current })).toBe(before);
    expect(
      reviewAttemptStatus(
        { ...held, channel: 'hosted', reason: 'hosted_allowance_cooldown' },
        { ...current, channel: 'hosted' },
      ),
    ).toBeUndefined();
  });
  it('does not hide unrelated, newer, dispatched or unknown failures using a cancelled request', () => {
    for (const change of [
      { source_attempt_id: `review_attempt_${'c'.repeat(32)}` },
      { head_sha: 'b'.repeat(40) },
      { channel: 'hosted' as const },
      { state: 'failed' as const },
      { state: 'rate_limited' as const },
      { state: 'uncertain' as const },
      { reason: 'capture_retention_failed' },
      { reason: undefined },
      { source_run_id: 'review_evidence_retained' },
      { trigger_id: '42' },
      { provider_review_id: 'provider-review' },
      { finished_at: '' },
      { finished_at: 'invalid' },
      { finished_at: '2026-11-01T00:02:00Z' },
    ])
      expect(reviewAttemptStatus({ ...held, ...change }, current)?.text).toMatch(
        /^(Last stop · |Needs agent attention$)/u,
      );
    expect(reviewAttemptStatus({ ...held, state: 'unknown' }, current)?.text).toBe('Status unknown');
    expect(
      reviewAttemptStatus(held, { ...current, cancelled_wait: { ...cancelled_wait, baseline_attempt_id: 'invalid' } })
        ?.text,
    ).toBe('Last stop · Allowance exhausted');
    expect(
      reviewAttemptStatus(held, { ...current, pending_execution: undefined, pending_adjudication: undefined })?.text,
    ).toBe('Last stop · Allowance exhausted');
    expect(reviewAttemptStatus(held, progress)?.text).toBe('Last stop · Allowance exhausted');
  });
  it('keeps actual waiting, newer execution, adjudication and closure ahead of cancelled history', () => {
    expect(reviewAttemptStatus(held, { ...current, wait: { paused: true } })).toBeUndefined();
    expect(reviewAttemptStatus(held, { ...current, pending: 1, pending_execution: 1 })?.text).toBe('Queued');
    expect(reviewAttemptStatus(held, { ...current, pending: 1, pending_adjudication: 1 })?.text).toBe(
      'Needs adjudication',
    );
    expect(reviewAttemptStatus({ ...held, state: 'active', finished_at: '' }, current)?.text).toBe('Reviewing');
    expect(reviewAttemptStatus(held, { ...current, closed: true })?.text).toBe('Closed');
  });
});

describe('activity timing describes evidence, not inferred provider start', () => {
  const active = { ...attempt, state: 'active' as const, reason: undefined, finished_at: '' };
  it('keeps the preparation time available without implying execution', () => {
    const result = reviewAttemptStatus(active)!;
    expect(result.activity?.startedAt).toBe(active.started_at);
    expect(result.activity?.explanation).toBe('Waiting for confirmation that the review started.');
  });
  it('distinguishes a sent Hosted request from unconfirmed delivery', () => {
    const hosted = { ...active, channel: 'hosted' as const, trigger_id: '42' };
    expect(reviewAttemptStatus(hosted)).toMatchObject({
      text: 'Reviewing',
      activity: { explanation: 'Review requested. Waiting for CodeRabbit to report progress.' },
    });
    expect(reviewAttemptStatus({ ...hosted, trigger_id: '' })?.activity?.explanation).toBe(
      'Waiting for confirmation that the review started.',
    );
  });
  it.each(['', 'invalid'])('does not invent unknown or invalid attempt timing: %s', (started_at) => {
    expect(reviewAttemptStatus({ ...active, started_at })?.activity?.startedAt).toBe('');
  });
  it('distinguishes preparation and sending a request', () => {
    for (const state of ['prepared', 'posting'] as const) {
      const result = reviewAttemptStatus({ ...active, state, channel: 'hosted' })!;
      expect(result.text).toBe('Starting');
      expect(result.activity?.stage).toBe('Sending');
      expect(result.activity?.explanation).toBe(
        state === 'posting'
          ? 'Sending the review request to CodeRabbit.'
          : 'Limit confirmed. Sending the review request.',
      );
    }
    for (const channel of ['hosted', 'cli'] as const) {
      const result = reviewAttemptStatus({ ...active, state: 'preparing', channel })!;
      expect(result).toEqual({
        text: channel === 'hosted' ? 'Checking rate limit' : 'Checking quota',
        description: expect.stringContaining('No review has started.'),
      });
    }
  });
  it('does not attach current-activity details to old or finished attempts', () => {
    expect(reviewAttemptStatus(active, progress, undefined, true)?.activity).toBeUndefined();
    expect(reviewAttemptStatus({ ...active, finished_at: attempt.finished_at }, progress)?.activity).toBeUndefined();
    expect(reviewAttemptStatus(active, { ...progress, wait: { paused: true } })?.activity).toBeUndefined();
  });
});

it('keeps a settled partial CLI attempt in history and shows only the current queue status', () => {
  const settled = { ...attempt, state: 'failed' as const, reason: 'cli_partial_settled' };
  expect(reviewAttemptStatus(settled, progress)).toBeUndefined();
  expect(reviewAttemptStatus(settled, progress, { text: 'Up next' })).toEqual({ text: 'Up next' });
  expect(reviewAttemptStatus(settled, progress, undefined, true)).toBeUndefined();
  expect(reviewAttemptStatus(settled, { ...progress, pending: 1, pending_execution: 1 })).toEqual({
    text: 'Queued',
    cause: undefined,
    description: undefined,
  });
  expect(reviewAttemptCause(settled)).toBe('The CLI review ended without full coverage');
});

it('shows a GitHub preparation stop only when no current request supersedes it', () => {
  const held = { ...attempt, state: 'held' as const, reason: 'preparation_source_resolution_provider_rate_limited' };
  expect(reviewAttemptStatus(held, progress)).toMatchObject({
    text: 'Last stop · GitHub rate limit',
    cause: 'GitHub rate limit. The review did not start.',
  });
  expect(reviewAttemptStatus(held, { ...progress, pending: 1, pending_execution: 1 })).toEqual({ text: 'Queued' });
  const source_retry = {
    attempt_id: held.source_attempt_id,
    observed_at: held.started_at,
    retry_not_before: held.finished_at,
    sequence: 1,
  };
  expect(reviewAttemptStatus({ ...held, reason: 'source_rate_limit_wait' }, progress)).toBeUndefined();
  expect(reviewAttemptStatus(held, { ...progress, source_retry })).toEqual({ text: 'Queued' });
  expect(reviewAttemptStatus(held, { ...progress, source_retry, wait: { paused: true } })).toBeUndefined();
  expect(
    reviewAttemptStatus({ ...held, state: 'preparing', finished_at: '' }, { ...progress, source_retry }),
  ).toMatchObject({ text: 'Checking quota' });
  expect(
    reviewAttemptStatus({ ...held, state: 'active', finished_at: '' }, { ...progress, source_retry }),
  ).toMatchObject({ text: 'Reviewing' });
});

it('shows the PR’s own fixes when the channel front advances', () => {
  const completed = { ...attempt, state: 'completed' as const };
  expect(reviewAttemptStatus(completed, { ...progress, fixes_pending: true })).toMatchObject({ text: 'Fixes pending' });
  expect(reviewAttemptStatus(completed, progress)).toBeUndefined();
  expect(reviewAttemptStatus(completed, { ...progress, fixes_pending: true }, undefined, true)).toBeUndefined();
});

it('shows retained partial decisions independently of completed-round occupancy', () => {
  const partial = { ...progress, used: 0, pending: 0, retained_adjudication_pending: true };
  for (const state of ['failed', 'cancelled', 'rate_limited'] as const) {
    expect(reviewAttemptStatus({ ...attempt, state }, partial)?.text).toBe('Needs adjudication');
  }
  expect(
    reviewAttemptStatus(attempt, { ...partial, retained_adjudication_pending: false, fixes_pending: true })?.text,
  ).toBe('Fixes pending');
  expect(partial.pending).toBe(0);
  expect(partial.used).toBe(0);
});

it.each(['cli', 'hosted'] as const)(
  'retains exact grant semantics and unresolved diagnostics for %s caps',
  (channel) => {
    const completed = { ...attempt, channel, state: 'completed' as const };
    expect(reviewAttemptStatus(completed, { ...progress, channel, used: 7 })?.text).toBe('Cap reached');
    expect(
      reviewAttemptStatus(completed, { ...progress, channel, used: 7, closed: true }, { text: 'Not scheduled' }),
    ).toMatchObject({ text: 'Cap reached', description: 'Rounds used up (your limit). Set more rounds to continue.' });
    expect(reviewAttemptStatus(completed, { ...progress, channel, closed: true })?.text).toBe('Closed');
    expect(
      reviewAttemptStatus(completed, { ...progress, channel, maximum_unbounded: true, maximum: 0 })?.text,
    ).not.toBe('Cap reached');
    expect(reviewAttemptStatus(completed, { ...progress, channel, configured: false, maximum: 0 })?.text).not.toBe(
      'Cap reached',
    );
    for (const grant of [{ used: 7 }, { tapered: true }]) {
      expect(reviewAttemptStatus({ ...attempt, channel }, { ...progress, channel, ...grant })?.text).toBe(
        'Last stop · Admission changed',
      );
      expect(
        reviewAttemptStatus({ ...attempt, channel, state: 'uncertain' }, { ...progress, channel, ...grant })?.text,
      ).toBe('Needs agent attention');
    }
  },
);

it.each([
  ['hosted', 'hosted_allowance_cooldown', 'Hosted cooldown'],
  ['cli', 'allowance_exhausted', 'CLI quota exhausted'],
] as const)(
  'shows missing progress rather than attention after an unused %s allowance check',
  (channel, reason, cause) => {
    const checked = {
      ...attempt,
      channel,
      state: 'held' as const,
      reason,
      source_run_id: '',
      trigger_id: '',
      provider_review_id: '',
      finished_at: '2026-10-30T12:00:00Z',
    };
    expect(reviewAttemptStatus(checked)).toMatchObject({
      text: 'Status unavailable',
      description: expect.stringContaining(cause),
    });
    expect(reviewAttemptStatus({ ...checked, state: 'uncertain' })?.text).toBe('Needs agent attention');
  },
);
