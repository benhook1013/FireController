import { describe, expect, it } from 'vitest';
import { conforms } from './shape';

const attempt = {
  source_attempt_id: 'a1',
  channel: 'cli',
  head_sha: '',
  state: 'completed',
  started_at: '',
  finished_at: '',
  duration_seconds: null,
  source_run_id: '',
  trigger_id: '',
  provider_review_id: '',
};

describe('generated response shapes', () => {
  it('accepts fields a newer service adds and values outside the narrowed unions', () => {
    expect(
      conforms({ ...attempt, added_later: { nested: true }, channel: 'future_channel' }, 'ReviewAttemptSummary'),
    ).toBe(true);
  });
  it('requires non-omitempty fields and accepts omitted optional ones', () => {
    const { trigger_id: _trigger, ...missing } = attempt;
    expect(conforms(missing, 'ReviewAttemptSummary')).toBe(false);
    expect(conforms({ ...attempt, reason: 'provider_limit' }, 'ReviewAttemptSummary')).toBe(true);
  });
  it('checks JSON types, nullability and nested shapes', () => {
    expect(conforms({ ...attempt, duration_seconds: 4 }, 'ReviewAttemptSummary')).toBe(true);
    expect(conforms({ ...attempt, duration_seconds: 1.5 }, 'ReviewAttemptSummary')).toBe(false);
    expect(conforms({ ...attempt, head_sha: null }, 'ReviewAttemptSummary')).toBe(false);
    expect(conforms({ ...attempt, reason: null }, 'ReviewAttemptSummary')).toBe(false);
    const page = { items: [{ id: 'c1', text: 'x', done: false }], job_id: 'j', job_revision: 1, revision: 1 };
    expect(conforms(page, 'JobChecklist')).toBe(true);
    expect(conforms({ ...page, items: [{ id: 'c1', text: 'x', done: 'no' }] }, 'JobChecklist')).toBe(false);
    expect(conforms([], 'JobChecklist')).toBe(false);
  });
});
