import { renderToStaticMarkup } from 'react-dom/server';
import { describe, expect, it } from 'vitest';
import { HealthBannerView, healthIssueLabel } from './health-banner';
import type { HealthIssueList } from './api';

describe('health banner', () => {
  it('shows plain labels and relative times, never raw kinds, IDs or timestamps', () => {
    const firstSeen = new Date(Date.now() - 3 * 3600000).toISOString();
    const list = {
      visible: true,
      operations_home_project_id: 'project_home',
      operators_configured: true,
      issues: [
        {
          id: 'issue_1',
          kind: 'stuck_review_operation',
          subject: 'review_operation_0123456789abcdef0123456789abcdef',
          severity: 'warning',
          state: 'open',
          first_seen_at: firstSeen,
          last_seen_at: firstSeen,
          occurrences: 1,
          detail: 'FireMUD PR #3525: a Hosted review that finished 2 days ago could not be read.',
          reminders: 0,
        },
      ],
    } as unknown as HealthIssueList;
    const html = renderToStaticMarkup(<HealthBannerView list={list} projectID="project_home" />);
    const text = html.replace(/<[^>]+>/g, '');
    expect(text).toContain('Review needs attention.');
    expect(text).not.toContain('review_operation_');
    expect(text).not.toContain('stuck_review_operation');
    expect(text).not.toContain(firstSeen);
    expect(text).toContain('3h 0m ago');
  });

  it('shows front-of-queue stuck work as its own non-critical line, without health issues', () => {
    const since = new Date(Date.now() - 10 * 3600000).toISOString();
    const list = {
      visible: true,
      operations_home_project_id: 'project_home',
      operators_configured: true,
      issues: [],
      stuck_work: [
        {
          project_id: 'project_x',
          project_name: 'FireMUD',
          pull_number: 7,
          detail: 'FireMUD PR #7 at aaaaaaaaaaaa still needs attention: decide findings.',
          since,
          reminders: 3,
        },
      ],
    } as unknown as HealthIssueList;
    const html = renderToStaticMarkup(<HealthBannerView list={list} projectID="project_home" />);
    const text = html.replace(/<[^>]+>/g, '');
    expect(html).toContain('stuck-work');
    expect(html).not.toContain('health-banner-critical');
    expect(text).toContain('1 PR has stuck work');
    expect(text).toContain('owner reminded 3+ times');
    expect(text).not.toContain('instance health issue');
    expect(text).toContain('10h 0m ago');
  });

  it('keeps only an offsite backup label as subject', () => {
    expect(healthIssueLabel({ kind: 'backup_offsite', subject: 'b2' })).toBe('Offsite backup (b2)');
    expect(healthIssueLabel({ kind: 'wake_failed', subject: 'project_x/worker_y' })).toBe('Worker wake failed');
    expect(healthIssueLabel({ kind: 'something_new', subject: '' })).toBe('Instance issue');
  });
});
