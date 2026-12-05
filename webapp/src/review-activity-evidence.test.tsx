import { describe, expect, it } from 'vitest';
import { renderToStaticMarkup } from 'react-dom/server';
import {
  validActivityEvidence,
  validRoundProgress,
  type ReviewActivityEvidence,
  type ReviewRoundProgress,
} from './review-progress';
import { reviewAttemptStatus } from './review-attempt-status';
import { ReviewAttemptBadge } from './review-attempt-badge';
import type { ReviewAttemptSummary } from './types';

const id = `review_attempt_${'a'.repeat(32)}`,
  head = 'b'.repeat(40),
  observed = '2026-11-11T09:00:15Z';
const cli: ReviewActivityEvidence = {
  attempt_id: id,
  head_sha: head,
  kind: 'cli_process_spawned',
  observed_at: observed,
  process_started_at: observed,
};
const hosted: ReviewActivityEvidence = {
  attempt_id: id,
  head_sha: head,
  kind: 'hosted_processing_observed',
  observed_at: observed,
  comment_updated_at: '2026-11-11T09:00:10Z',
  source_comment_id: 123,
  provider_run_id: '11111111-2222-4333-8444-555555555555',
  trigger_id: '42',
};
const checkStarted = '2026-11-11T09:00:05Z';
const hostedCheck: ReviewActivityEvidence = {
  attempt_id: id,
  head_sha: head,
  kind: 'hosted_check_observed',
  observed_at: observed,
  trigger_id: '42',
  check_run_id: 77,
  check_started_at: checkStarted,
};
const attempt: ReviewAttemptSummary = {
  source_attempt_id: id,
  head_sha: head,
  channel: 'cli',
  state: 'active',
  started_at: '2026-11-11T09:00:00Z',
  finished_at: '',
  duration_seconds: null,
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
  maximum: 5,
  taper: 2,
  used: 0,
  dry: 0,
  tapered: false,
  pending: 1,
  pending_execution: 1,
  pending_adjudication: 0,
};

describe('current native activity evidence', () => {
  it('accepts only complete channel-specific safe fields', () => {
    expect(validActivityEvidence(cli, 'cli')).toBe(true);
    expect(validActivityEvidence(hosted, 'hosted')).toBe(true);
    expect(validRoundProgress({ ...progress, activity_evidence: cli }, 'cli')).toBe(true);
    expect(validActivityEvidence(cli, 'hosted')).toBe(false);
    expect(validActivityEvidence(hosted, 'cli')).toBe(false);
    for (const change of [
      { attempt_id: 'foreign' },
      { head_sha: 'unknown' },
      { observed_at: '' },
      { observed_at: 'not a date' },
      { kind: 'running' },
    ]) {
      expect(validActivityEvidence({ ...cli, ...change }, 'cli')).toBe(false);
    }
    for (const change of [
      { comment_updated_at: '' },
      { comment_updated_at: '2026-11-11T09:00:16Z' },
      { source_comment_id: 0 },
      { source_comment_id: 1.5 },
      { provider_run_id: 'unknown' },
      { trigger_id: '' },
      { trigger_id: '42\n' },
    ]) {
      expect(validActivityEvidence({ ...hosted, ...change }, 'hosted')).toBe(false);
    }
    for (const field of Object.keys(hosted)) {
      const missing = { ...hosted } as Record<string, unknown>;
      delete missing[field];
      expect(validActivityEvidence(missing, 'hosted')).toBe(false);
    }
  });
  it('shows the actual CLI spawn separately from preparation', () => {
    const status = reviewAttemptStatus(attempt, { ...progress, activity_evidence: cli })!;
    expect(status.activity?.evidence).toEqual(cli);
    const html = renderToStaticMarkup(<ReviewAttemptBadge channel="cli" status={status} />);
    expect(html).toContain('CLI started:');
    expect(html).toContain(`dateTime="${observed}"`);
    expect(html).not.toContain(`dateTime="${attempt.started_at}"`);
    expect(html).toContain('Waiting for the CLI result.');
  });
  it('shows one observed time for Hosted without implying an exact start', () => {
    const status = reviewAttemptStatus(
      { ...attempt, channel: 'hosted', trigger_id: '42' },
      { ...progress, channel: 'hosted', activity_evidence: hosted },
    )!;
    expect(status.activity?.evidence).toEqual(hosted);
    const html = renderToStaticMarkup(<ReviewAttemptBadge channel="hosted" status={status} />);
    expect(html).toContain('Waiting for the Hosted result.');
    expect(html).toContain('CodeRabbit activity seen:');
    expect(html).toContain(`dateTime="${observed}"`);
    expect(html).not.toContain(hosted.comment_updated_at);
    expect(html).not.toContain(`dateTime="${attempt.started_at}"`);
  });
  it('accepts the CodeRabbit check run as Hosted activity', () => {
    expect(validActivityEvidence(hostedCheck, 'hosted')).toBe(true);
    expect(validActivityEvidence(hostedCheck, 'cli')).toBe(false);
    for (const change of [{ check_started_at: '2026-11-11T09:00:16Z' }, { check_run_id: 0 }, { trigger_id: '' }])
      expect(validActivityEvidence({ ...hostedCheck, ...change }, 'hosted')).toBe(false);
    const status = reviewAttemptStatus(
      { ...attempt, channel: 'hosted', trigger_id: '42' },
      { ...progress, channel: 'hosted', activity_evidence: hostedCheck },
    )!;
    expect(status.text).toBe('Reviewing');
    expect(status.activity?.stage).toBe('Running');
    const html = renderToStaticMarkup(<ReviewAttemptBadge channel="hosted" status={status} />);
    expect(html).toContain('CodeRabbit check started:');
    expect(html).toContain(`dateTime="${checkStarted}"`);
    expect(
      reviewAttemptStatus(
        { ...attempt, channel: 'hosted', trigger_id: '43' },
        { ...progress, channel: 'hosted', activity_evidence: hostedCheck },
      )?.activity?.evidence,
    ).toBeUndefined();
  });
  it('does not attach evidence from a different attempt, channel, head, or trigger', () => {
    for (const change of [
      { source_attempt_id: `review_attempt_${'c'.repeat(32)}` },
      { head_sha: 'c'.repeat(40) },
      { channel: 'hosted' as const },
      { started_at: '2026-11-11T10:00:00Z' },
    ]) {
      expect(
        reviewAttemptStatus({ ...attempt, ...change }, { ...progress, activity_evidence: cli })?.activity?.evidence,
      ).toBeUndefined();
    }
    expect(
      reviewAttemptStatus(
        { ...attempt, channel: 'hosted', trigger_id: '43' },
        { ...progress, channel: 'hosted', activity_evidence: hosted },
      )?.activity?.evidence,
    ).toBeUndefined();
    for (const state of ['preparing', 'prepared', 'posting'] as const)
      expect(
        reviewAttemptStatus({ ...attempt, state }, { ...progress, activity_evidence: cli })?.activity?.evidence,
      ).toBeUndefined();
    expect(
      reviewAttemptStatus(attempt, { ...progress, activity_evidence: cli }, undefined, true)?.activity,
    ).toBeUndefined();
    expect(
      reviewAttemptStatus(attempt, { ...progress, activity_evidence: cli, wait: { paused: true } })?.activity,
    ).toBeUndefined();
  });
});
