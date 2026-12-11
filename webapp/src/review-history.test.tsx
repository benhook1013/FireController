import { describe, expect, it, vi } from 'vitest';
import { renderToStaticMarkup } from 'react-dom/server';
import { MemoryRouter, Route, Routes } from 'react-router';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { ApiError } from './api';
import {
  InlineReviewFindings,
  ReviewHistoryGroups,
  ReviewHistoryRow,
  ReviewRunsView,
  ReviewAcceptedCounts,
  ReviewRunView,
  reviewDuration,
} from './review-workspace';
import { WorkspaceContext, type Session } from './workspace';
import type { ReviewRunDetail, ReviewRunSummary } from './types';

const key = ['fc', 'connection', 'instance', 'project', 'actor'];
const snapshot = 'snapshot-one';
const run = (id: string, channel: ReviewRunSummary['channel'] = 'cli'): ReviewRunSummary => ({
  id,
  channel,
  source: 'producer-a',
  pull_number: 27,
  source_run_id: `original-${id}`,
  head_sha: 'head',
  reviewer: 'Reviewer',
  scope: 'Selected comparison',
  outcome: 'completed',
  complete: true,
  attributable: true,
  finalized: true,
  found: 2,
  accepted: 1,
  routed: 1,
  fixed: 0,
  started_at: '2026-10-18T00:00:00Z',
  finished_at: '2026-10-18T00:01:00Z',
  coverage_limits: [],
});
const detail = (value: ReviewRunSummary): ReviewRunDetail => ({
  project_id: 'project',
  revision: 1,
  snapshot_id: snapshot,
  source: 'publisher',
  observed_at: '2026-10-18T00:02:00Z',
  recorded_at: '2026-10-18T00:02:01Z',
  pull_number: 27,
  run: value,
  findings: [
    {
      source_finding_id: 'finding',
      title: '**Literal title**',
      detail:
        'Private **finding**\n\n- Useful step\n\n[unsafe](javascript:alert(1)) ![remote](https://outside.invalid/pixel)',
      severity: 'low',
      disposition: 'accepted',
      decision_reason: 'Verified *reason*.',
      actor: 'Builder',
      decided_at: '2026-10-18T00:03:00Z',
      fix_sha: '',
      proof_note: '`proof`',
      resolved_at: '2026-10-18T00:04:00Z',
    },
  ],
});
function markup(
  node: React.ReactNode,
  seed?: { value: ReviewRunDetail; error?: ApiError; selectedKey?: readonly string[]; runView?: boolean },
) {
  const read = vi.fn();
  const session = {
    project: { id: 'project', repository: 'example/project' },
    controller: new AbortController(),
    api: { reviewRun: read },
  } as unknown as Session;
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  if (seed) {
    const queryKey = [
      ...(seed.selectedKey ?? key),
      'reviews',
      seed.value.snapshot_id,
      seed.runView ? 'run' : 'inline-run',
      seed.value.run.id,
    ];
    client.setQueryData(queryKey, seed.value);
    if (seed.runView) client.setQueryData([...key, 'reviews', snapshot, 'pull', 27], { pull: { head_sha: 'head' } });
    if (seed.error) client.getQueryCache().find({ queryKey })!.setState({ status: 'error', error: seed.error });
  }
  try {
    const html = renderToStaticMarkup(
      <MemoryRouter initialEntries={seed?.runView ? [`/runs/${seed.value.run.id}?snapshot=${snapshot}`] : undefined}>
        <QueryClientProvider client={client}>
          <WorkspaceContext.Provider
            value={{ session, key, home: '/projects/project', ready: true, fail: () => {}, selectWorker: () => {} }}
          >
            {seed?.runView ? (
              <Routes>
                <Route path="/runs/:runId" element={node} />
              </Routes>
            ) : (
              node
            )}
          </WorkspaceContext.Provider>
        </QueryClientProvider>
      </MemoryRouter>,
    );
    expect(read).not.toHaveBeenCalled();
    return html;
  } finally {
    client.clear();
  }
}

describe('per-PR inline retained review history', () => {
  it('renders decision and fix times as relative time elements with their exact recorded instants', () => {
    const value = run('dated');
    const html = markup(<InlineReviewFindings number={27} run={value} snapshot={snapshot} />, { value: detail(value) });
    expect(html).toContain('dateTime="2026-10-18T00:03:00Z"');
    expect(html).toContain('dateTime="2026-10-18T00:04:00Z"');
    expect(html).toContain('Resolved: <time');
  });

  it('shows typed compact summaries, start age and pinned secondary links without exposing cached findings before expansion', () => {
    const value = run('second');
    const html = markup(<ReviewHistoryRow number={27} run={value} snapshot={snapshot} head="head" />, {
      value: detail(value),
    });
    expect(html).toContain('>CodeRabbit CLI</span>');
    expect(html).toContain('Found: <strong>2</strong>');
    expect(html).toContain('Accepted: <strong>1</strong>');
    expect(html).toContain('Routed: <strong>1</strong>');
    expect(html).toContain('dateTime="2026-10-18T00:00:00Z"');
    expect(html).toContain('aria-expanded="false"');
    expect(html).toContain('snapshot=snapshot-one');
    expect(html).toContain('Run details ↗');
    expect(html).not.toContain('Private');
    expect(html).not.toContain('review-history-findings"><');
    expect(html).not.toMatch(/Ready to merge|Round 1/u);
  });
  it.each([
    [true, 0, 'Finished'],
    [true, 2, 'Fixes pending'],
    [false, 0, 'Needs adjudication'],
  ] as const)('places status before unchanged start age and duration (%s, %s)', (finalized, pending, status) => {
    const value = { ...run('status-row'), finalized, current_accepted: 1, current_pending_fixes: pending };
    const html = markup(<ReviewHistoryRow number={27} run={value} snapshot={snapshot} head="head" />);
    const age = html.slice(html.indexOf('class="review-history-age"'), html.indexOf('class="review-history-counts"'));
    expect(age).toContain(`>${status}</span> · <time`);
    expect(age).toContain('dateTime="2026-10-18T00:00:00Z"');
    expect(age).toContain('</time> <span class="review-history-duration">· 1m 0s');
    expect(html).toContain('aria-describedby="review-history-findings-status-row-summary"');
    expect(html).toContain('<div class="review-history-flags"></div>');
  });
  it('ends the heading line with the stated file count, and shows none when unknown', () => {
    const many = markup(
      <ReviewHistoryRow number={27} run={{ ...run('files'), files: 42 }} snapshot={snapshot} head="head" />,
    );
    const age = many.slice(many.indexOf('class="review-history-age"'), many.indexOf('class="review-history-counts"'));
    expect(age).toMatch(
      /review-history-duration">· 1m 0s<\/span> <span class="review-history-files"[^>]*>· 42 files<\/span><\/span>/u,
    );
    const one = markup(
      <ReviewHistoryRow number={27} run={{ ...run('file'), files: 1 }} snapshot={snapshot} head="head" />,
    );
    expect(one).toContain('>· 1 file</span>');
    expect(markup(<ReviewHistoryRow number={27} run={run('none')} snapshot={snapshot} head="head" />)).not.toContain(
      'review-history-files',
    );
  });
  it('interleaves channels in supplied chronology and numbers each channel across a partial newest prefix', () => {
    const items = [
      run('last'),
      run('hosted', 'hosted'),
      { ...run('previous'), source: 'producer-b', source_run_id: 'original-first' },
      run('manual', 'manual'),
    ];
    const html = markup(
      <ReviewHistoryGroups
        number={27}
        runs={items}
        snapshot={snapshot}
        head="head"
        partial
        loading={false}
        failed={false}
        channelTotals={{ hosted: 5, cli: 8, manual: 1, subagent: 0 }}
      />,
    );
    const positions = ['manual', 'previous', 'hosted', 'last'].map((id) => html.indexOf(`data-run-id="${id}"`));
    expect(positions.every((value, index) => index === 0 || value > positions[index - 1])).toBe(true);
    for (const label of ['CodeRabbit CLI #8', 'CodeRabbit CLI #7', 'CodeRabbit Hosted #5', 'Manual #1'])
      expect(html).toContain(label);
    expect(html).not.toContain('original-first');
    expect(html.match(/<ul class="review-history-run-list">/gu)).toHaveLength(1);
  });
  it('keeps capitalized Subagent Reviews in queue lanes and compact Subagent round labels in the mixed timeline', () => {
    const totals = { hosted: 0, cli: 0, manual: 0, subagent: 1 };
    const history = markup(
      <ReviewHistoryGroups
        number={27}
        runs={[run('subagent', 'subagent')]}
        snapshot={snapshot}
        head="head"
        partial={false}
        loading={false}
        failed={false}
        channelTotals={totals}
      />,
    );
    const lanes = markup(
      <ReviewRunsView number={27} snapshot={snapshot} head="head" attempts={[]} expected={1} channelTotals={totals} />,
    );
    expect(history).toContain('Subagent #1');
    expect(lanes).toContain('<h4>Subagent Reviews</h4>');
    expect(lanes).not.toContain('Subagent reviews');
  });
  it('shows captured accepted severities without fabricating missing breakdowns', () => {
    const value = {
      ...run('counts'),
      accepted: 4,
      accepted_severity: { critical: 1, major: 1, minor: 1, trivial: 0, unknown: 1, complete: true },
    };
    const html = markup(<ReviewAcceptedCounts run={value} />);
    for (const text of ['Critical', 'Major / Minor / Trivial', 'severity unknown']) expect(html).toContain(text);
    expect(html).toContain('4 accepted · Major / Minor / Trivial');
    expect(html).toContain('Accepted: <strong>1/1/0</strong>');
    expect(html).not.toContain('review-severity-high');
    const incomplete = markup(
      <ReviewAcceptedCounts run={{ ...value, accepted_severity: { ...value.accepted_severity, complete: false } }} />,
    );
    expect(incomplete).toContain('Accepted: <strong>4</strong>');
    expect(incomplete).not.toContain('Major');
  });
  it('shows the current accepted count after a captured finding is later rejected', () => {
    const value = {
      ...run('rejected-later'),
      found: 1,
      accepted: 1,
      current_accepted: 0,
      current_pending_fixes: 0,
      accepted_severity: { critical: 0, major: 1, minor: 0, trivial: 0, unknown: 0, complete: true },
    };
    const counts = markup(<ReviewAcceptedCounts run={value} />);
    expect(counts).toContain('Accepted: <strong>0</strong>');
    expect(counts).toContain('1 accepted when this run was captured; 0 still accepted after later decisions');
    expect(counts).not.toContain('1/0/0');
    const unchanged = markup(<ReviewAcceptedCounts run={{ ...value, current_accepted: 1 }} />);
    expect(unchanged).toContain('Accepted: <strong>1/0/0</strong>');
    // A later route moves a finding out of Accepted: split and Routed follow current decisions.
    const routedLater = {
      ...value,
      found: 3,
      accepted: 3,
      routed: 0,
      current_accepted: 2,
      current_routed: 1,
      accepted_severity: { critical: 0, major: 1, minor: 2, trivial: 0, unknown: 0, complete: true },
      current_accepted_severity: { critical: 0, major: 0, minor: 2, trivial: 0, unknown: 0, complete: true },
    };
    const row = markup(<ReviewHistoryRow number={27} run={routedLater} snapshot={snapshot} head="head" />);
    expect(row).toContain('Accepted: <strong>0/2/0</strong>');
    expect(row).toContain('(was 3)');
    expect(row).toContain('Routed: <strong>1</strong>');
    expect(markup(<ReviewRunView />, { value: detail(routedLater), runView: true })).toContain(
      'Accepted: 2 (was 3) · Routed: 1',
    );
  });
  it('withholds interim accepted totals and severity partitions until finalization while preserving found counts', () => {
    const value = {
      ...run('interim'),
      finalized: false,
      found: 7,
      accepted: 4,
      routed: 3,
      accepted_severity: { critical: 1, major: 1, minor: 1, trivial: 0, unknown: 1, complete: true },
    };
    const before = JSON.stringify(value);
    const counts = markup(<ReviewAcceptedCounts run={value} />);
    const row = markup(<ReviewHistoryRow number={27} run={value} snapshot={snapshot} head="head" />);
    const page = markup(<ReviewRunView />, { value: detail(value), runView: true });
    for (const html of [counts, row]) expect(html).toContain('Accepted: <strong>?</strong>');
    expect(row).toContain('Found: <strong>7</strong>');
    expect(row).toContain('Routed: <strong>?</strong>');
    expect(page).toContain('Accepted: ? · Routed: ?');
    expect(page).toContain('>7<small>found</small>');
    for (const html of [counts, row, page]) {
      expect(html).not.toContain('Counts not finalized');
      expect(html).not.toContain('4 accepted findings');
      expect(html).not.toContain('Major / Minor / Trivial');
      expect(html).not.toContain('severity unknown');
    }
    expect(page).not.toContain('class="notice"');
    expect(page).toContain('<h3>Findings</h3>');
    expect(page).not.toContain('recorded /');
    expect(JSON.stringify(value)).toBe(before);
    const finalized = { ...value, finalized: true };
    const finalRow = markup(<ReviewHistoryRow number={27} run={finalized} snapshot={snapshot} head="head" />);
    const finalPage = markup(<ReviewRunView />, { value: detail(finalized), runView: true });
    expect(finalRow).toContain('Accepted: <strong>1/1/0</strong>');
    expect(finalRow).toContain('Routed: <strong>3</strong>');
    expect(finalPage).toContain('Accepted: 4 · Routed: 3');
    for (const changes of [{ complete: false }, { attributable: false }]) {
      const qualified = markup(<ReviewRunView />, { value: detail({ ...value, ...changes }), runView: true });
      expect(qualified).toContain('This run has incomplete or unattributed source evidence.');
      expect(qualified).not.toContain('unfinalized source evidence');
    }
  });
  it('shows finalized accepted severities and keeps undecided partial totals unknown', () => {
    const value: ReviewRunSummary = {
      ...run('partial'),
      source: 'native-executor',
      outcome: 'failed',
      complete: false,
      attributable: false,
      finalized: false,
      found: 8,
      accepted: 5,
      routed: 0,
      retained_undecided: 1,
      accepted_severity: { critical: 1, major: 1, minor: 1, trivial: 1, unknown: 1, complete: true },
    };
    const render = (summary: ReviewRunSummary) =>
      markup(<ReviewHistoryRow number={27} run={summary} snapshot={snapshot} head="head" />);
    const pending = render(value);
    expect(pending).toContain('Accepted: <strong>?</strong>');
    expect(pending).toContain('Routed: <strong>?</strong>');
    expect(pending).toContain('Partial review · 1 undecided');
    const settled = { ...value, finalized: true, retained_undecided: 0 };
    const html = render(settled);
    expect(html).toContain('Accepted: <strong>1/1/1</strong>');
    expect(html).toContain('Critical');
    expect(html).toContain('severity unknown');
    expect(html).toContain('Partial review');
    expect(html).toContain('Routed: <strong>0</strong>');
    expect(render({ ...settled, accepted_severity: undefined })).toContain('Accepted: <strong>5</strong>');
  });
  it('shows review duration only when original timing is known and ordered', () => {
    expect(reviewDuration(run('timed'))).toBe('1m 0s');
    expect(reviewDuration({ ...run('unknown'), started_at: '' })).toBeUndefined();
    expect(reviewDuration({ ...run('reversed'), started_at: '2026-10-19T00:00:00Z' })).toBeUndefined();
  });
  it('keeps evidence qualification without treating later Git changes as lost progress', () => {
    const value = {
      ...run('pending'),
      outcome: 'failed' as const,
      complete: false,
      attributable: false,
      finalized: false,
      finished_at: '',
    };
    const html = markup(<ReviewHistoryRow number={27} run={value} snapshot={snapshot} head="other-head" />);
    for (const text of ['Incomplete record', 'Attribution unconfirmed', `dateTime="${value.started_at}"`])
      expect(html).toContain(text);
    expect(html).not.toContain('Different observed head');
    const missing = markup(
      <ReviewHistoryRow number={27} run={{ ...value, started_at: '', head_sha: '' }} snapshot={snapshot} head="head" />,
    );
    expect(missing).toContain('Start time unknown');
    expect(missing).toContain('Head association unknown');
  });
  it('keeps partial and failed histories distinct from confirmed empty history', () => {
    const props = {
      number: 27,
      runs: [],
      snapshot,
      head: 'head',
      loading: false,
      failed: false,
      channelTotals: { hosted: 0, cli: 0, manual: 0, subagent: 0 },
    };
    expect(
      markup(<ReviewHistoryGroups {...props} partial channelTotals={{ hosted: 27, cli: 1, manual: 8, subagent: 2 }} />),
    ).toContain('Round history could not be loaded.');
    expect(markup(<ReviewHistoryGroups {...props} partial={false} />)).not.toContain(
      'No rounds recorded. Coverage is unknown.',
    );
    expect(markup(<ReviewHistoryGroups {...props} partial failed />)).toContain('Round history could not be loaded.');
    expect(markup(<ReviewHistoryGroups {...props} partial loading />)).toContain('Loading retained rounds');
  });
  it('renders actual inline finding, decision and proof Markdown through the safe renderer', () => {
    const value = { ...run('expanded'), found: 1, accepted: 1, routed: 0 };
    const html = markup(<InlineReviewFindings number={27} run={value} snapshot={snapshot} />, { value: detail(value) });
    expect(html).not.toContain('recorded /');
    expect(html).not.toContain('reported findings');
    expect(html).toContain('**Literal title**');
    expect(html).toContain('<strong>finding</strong>');
    expect(html).toContain('<li>Useful step</li>');
    expect(html).toContain('<em>reason</em>');
    expect(html).toContain('<code>proof</code>');
    expect(html).not.toContain('<img');
    expect(html).not.toContain('href="javascript:');
  });
  it('distinguishes zero findings from an incomplete snapshot with missing finding text', () => {
    const zero = { ...run('zero'), found: 0, accepted: 0, routed: 0 };
    expect(
      markup(<InlineReviewFindings number={27} run={zero} snapshot={snapshot} />, {
        value: { ...detail(zero), findings: [] },
      }),
    ).toContain('No findings reported for this run.');
    const incomplete = { ...run('incomplete'), complete: false, finalized: false };
    const html = markup(<InlineReviewFindings number={27} run={incomplete} snapshot={snapshot} />, {
      value: { ...detail(incomplete), findings: [] },
    });
    expect(html).toContain('No findings recorded in this source snapshot. The source record is incomplete.');
  });
  it('suppresses retained private details on terminal errors and separates project and snapshot query scope', () => {
    const value = run('isolated');
    const node = <InlineReviewFindings number={27} run={value} snapshot={snapshot} />;
    const denied = markup(node, { value: detail(value), error: new ApiError('forbidden', 'Denied', 403) });
    expect(denied).toContain('Access ended.');
    expect(denied).not.toContain('Private');
    expect(denied).not.toContain('Retry findings');
    expect(
      markup(node, {
        value: detail(value),
        selectedKey: ['fc', 'other-connection', 'instance', 'other-project', 'actor'],
      }),
    ).not.toContain('Private');
    expect(
      markup(<InlineReviewFindings number={27} run={value} snapshot="another-snapshot" />, { value: detail(value) }),
    ).not.toContain('Private');
    const failed = markup(node, { value: detail(value), error: new ApiError('connection_failed', 'Offline') });
    expect(failed).toContain('Retry findings');
    expect(failed).not.toContain('Private');
  });
  it.each(['failed', 'cancelled', 'rate_limited'] as const)(
    'retains partial %s findings without inventing final coverage',
    (outcome) => {
      const value: ReviewRunSummary = {
        ...run('retained'),
        source: 'native-executor',
        outcome,
        complete: false,
        attributable: false,
        finalized: false,
        found: 3,
        accepted: 0,
        routed: 0,
        retained_undecided: 3,
      };
      const html = markup(<ReviewHistoryRow number={27} run={value} snapshot={snapshot} head="head" />);
      expect(html).toContain('Found: <strong>3</strong>');
      expect(html).toContain('Partial review · 3 undecided · Needs adjudication');
      const unknown = markup(
        <ReviewHistoryRow
          number={27}
          run={{ ...value, retained_undecided: undefined }}
          snapshot={snapshot}
          head="head"
        />,
      );
      expect(unknown).toContain('Adjudication status unknown');
    },
  );
});
