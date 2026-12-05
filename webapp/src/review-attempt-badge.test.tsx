import { describe, expect, it } from 'vitest';
import { renderToStaticMarkup } from 'react-dom/server';
import { ReviewAttemptBadge } from './review-attempt-badge';
import { reviewAttemptStatus } from './review-attempt-status';
import type { ReviewAttemptSummary } from './types';

const attempt: ReviewAttemptSummary = {
  source_attempt_id: 'attempt',
  channel: 'hosted',
  head_sha: 'a'.repeat(40),
  state: 'active',
  started_at: '2026-11-01T00:00:00Z',
  finished_at: '',
  duration_seconds: null,
  source_run_id: '',
  trigger_id: '42',
  provider_review_id: '',
};

describe('accessible attempt activity details', () => {
  it('exposes channel-specific timing through a focusable badge and described tooltip', () => {
    const html = renderToStaticMarkup(<ReviewAttemptBadge channel="hosted" status={reviewAttemptStatus(attempt)!} />);
    expect(html).toContain('role="button" tabindex="0"');
    expect(html).toContain('aria-label="hosted execution: Reviewing"');
    expect(html).toContain('aria-expanded="false"');
    expect(html).toContain('hidden="" role="tooltip"');
    const id = html.match(/aria-describedby="([^"]+)"/u)![1];
    expect(html).toContain(`aria-controls="${id}"`);
    expect(html).toContain(`id="${id}"`);
    expect(html).toContain('dateTime="2026-11-01T00:00:00Z"');
    expect(html).toContain('Preparation began:');
    expect(html).toContain('Review requested. Waiting for CodeRabbit to report progress.');
    expect(html.match(/<time\b/gu)).toHaveLength(1);
  });
  it('keeps unknown timing explicit and does not invent a time element', () => {
    const html = renderToStaticMarkup(
      <ReviewAttemptBadge
        channel="cli"
        status={reviewAttemptStatus({ ...attempt, channel: 'cli', started_at: '' })!}
      />,
    );
    expect(html).toContain('Waiting for confirmation that the review started.');
    expect(html).not.toContain('<time');
  });
  it('shows the last stop reason with a tap detail', () => {
    const status = reviewAttemptStatus({
      ...attempt,
      state: 'failed',
      finished_at: '2026-11-01T00:01:00Z',
      reason: 'process_not_started',
    })!;
    const html = renderToStaticMarkup(<ReviewAttemptBadge channel="hosted" status={status} />);
    expect(html).toContain(
      'Last stop<span class="review-detail-gap"> · </span><span class="review-detail-soft">Process not started</span>',
    );
    // Phone users tap for the detail a mouse hover shows.
    expect(html).toContain('review-attempt-history');
    expect(html).toMatch(/role="button" tabindex="0"/u);
    expect(html).toContain('role="tooltip"');
    expect(html).toContain('The review process could not start');
  });
});
