import { describe, expect, it } from 'vitest';
import { retainedReviewProgress } from './review-progress-view';
import type { ReviewProgress } from './review-progress';

const pull = (number: number, head = 'a') => ({
  number,
  head_sha: head.repeat(40),
  base_sha: 'b'.repeat(40),
  base_ref: 'main',
});
const comparison = (head: string) => JSON.stringify([head.repeat(40), 'b'.repeat(40), 'main']);
const item = (number: number) => ({ pull_number: number, channels: [] });

describe('retainedReviewProgress', () => {
  const previous = {
    scope: 'scope',
    project_id: 'project',
    evaluated_at: 'then',
    items: new Map([
      [1, { comparison: comparison('a'), item: item(1) }],
      [2, { comparison: comparison('a'), item: item(2) }],
    ]),
  };

  it('keeps unchanged PRs while a changed page loads and drops a changed head', () => {
    const kept = retainedReviewProgress('scope', [pull(1), pull(2, 'c'), pull(3)], undefined, previous);
    expect(kept?.items).toEqual([item(1)]);
  });

  it('never crosses a workspace scope and prefers the fresh read', () => {
    expect(retainedReviewProgress('other', [pull(1)], undefined, previous)).toBeUndefined();
    const fresh: ReviewProgress = { project_id: 'project', evaluated_at: 'now', items: [item(2)] };
    expect(retainedReviewProgress('scope', [pull(1), pull(2)], fresh, previous)).toEqual(fresh);
  });
});
