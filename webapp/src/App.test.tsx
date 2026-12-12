import { describe, expect, it, vi } from 'vitest';
import { ApiError } from './api';
import { renderToStaticMarkup } from 'react-dom/server';
import { MemoryRouter } from 'react-router';
import { CapturedComparisonRefusal, CapturedComparisonResult, JobOwnerAttribution, projectOptionLabels, restoredWorker } from './App';

describe('captured comparison refusal presentation', () => {
  it('explains the repository binding refusal without suggesting a refresh', () => {
    const html = renderToStaticMarkup(<CapturedComparisonRefusal code="review_held" />);
    expect(html).toContain('role="alert"');
    expect(html).toContain('project repository no longer matches this captured comparison');
    expect(html).toContain('administrator to verify the repository binding');
    expect(html).not.toMatch(/refresh|sufficient|merge.ready|PRIVATE_|<script>/iu);
  });
  it('explains a retained-history capacity refusal without suggesting a refresh', () => {
    const html = renderToStaticMarkup(<CapturedComparisonRefusal code="review_capacity" />);
    expect(html).toContain('role="alert"');
    expect(html).toContain('supported review-history capacity');
    expect(html).toContain('operator to address the retained history limit');
    expect(html).not.toMatch(/refresh|sufficient|merge.ready|PRIVATE_|<script>/iu);
  });
});


const assessmentContext = vi.hoisted(() => ({ data: {} as Record<string, unknown> }));
vi.mock('@tanstack/react-query', async importOriginal => ({ ...await importOriginal<object>(), useQuery: () => ({ data: assessmentContext.data, isPending: false }) }));
vi.mock('./workspace', async importOriginal => ({ ...await importOriginal<object>(), useWorkspace: () => ({ session: {}, key: ['test'] }), ReadState: ({ children }: { children: React.ReactNode }) => <>{children}</> }));
describe('carried captured assessment presentation', () => {
  it.each([false, true])('shows carried holds and configured round completion %s', complete => {
    assessmentContext.data = { state: 'held', source_obligations_pending: 2, incoming_routes_pending: 1, policy_revision: 1, anchor: { pull_number: 7 }, channels: [{ channel: 'hosted', covered: true, pending: false, rounds_configured: true, rounds_complete: complete }] };
    const html = renderToStaticMarkup(<CapturedComparisonResult evidenceId="test" />);
    expect(html).toContain('2 carried source obligation(s) remain pending.');
    expect(html).toContain('1 incoming routed finding obligation(s) remain pending.');
    expect(html).toContain(`<dt>Required rounds complete</dt><dd>${complete ? 'Yes' : 'No'}</dd>`);
  });
  it('preserves unconfigured status alongside carried obligations', () => {
    assessmentContext.data = { state: 'unconfigured', source_obligations_pending: 1, policy_revision: 0, anchor: { pull_number: 7 }, channels: [] };
    const html = renderToStaticMarkup(<CapturedComparisonResult evidenceId="test" />);
    expect(html).toContain('Project review requirements are unconfigured.');
    expect(html).toContain('1 carried source obligation(s) remain pending.');
    expect(html).not.toContain('Required rounds complete');
  });
});

describe('saved inbox worker restoration', () => {
  it('uses the exact worker detail and preserves a retired historical selection', async () => {
    const retired = { id: 'worker_one', project_id: 'project_one', name: 'Archive', retired: true };
    const worker = vi.fn().mockResolvedValue(retired);
    const signal = new AbortController().signal;
    await expect(restoredWorker({ worker }, retired.id, signal)).resolves.toEqual(retired);
    expect(worker).toHaveBeenCalledExactlyOnceWith(retired.id, signal);
  });

  it('clears only a missing worker and preserves other failures', async () => {
    const worker = vi.fn().mockRejectedValueOnce(new ApiError('not_found', 'Missing', 404))
      .mockRejectedValueOnce(new ApiError('forbidden', 'Forbidden', 403))
      .mockRejectedValueOnce(new ApiError('invalid_response', 'Invalid'));
    const signal = new AbortController().signal;
    await expect(restoredWorker({ worker }, 'worker_one', signal)).resolves.toBeNull();
    await expect(restoredWorker({ worker }, 'worker_one', signal)).rejects.toMatchObject({ code: 'forbidden' });
    await expect(restoredWorker({ worker }, 'worker_one', signal)).rejects.toMatchObject({ code: 'invalid_response' });
  });
});

describe('job owner attribution', () => {
  it('keeps stored non-selectable owners readable without a broken worker link', () => {
    const opaque = 'retained-worker-'.padEnd(3400, 'x');
    expect(renderToStaticMarkup(<JobOwnerAttribution home="/projects/project_one" workerId={opaque} />)).toBe(opaque);
    expect(renderToStaticMarkup(<JobOwnerAttribution home="/projects/project_one" workerId="" />)).toBe('Unassigned');

    const linked = renderToStaticMarkup(<MemoryRouter><JobOwnerAttribution home="/projects/project_one" workerId="worker_one" /></MemoryRouter>);
    expect(linked).toContain('href="/projects/project_one/workers/worker_one"');
  });
});

describe('project choice labels', () => {
  const projects = [
    { id: 'project_one', handle: 'one', name: 'Shared project' },
    { id: 'project_two', handle: 'two', name: 'Shared project' },
    { id: 'project_three', handle: 'three', name: 'Other project' },
  ];
  it('uses familiar names and adds a handle only for shared names', () => {
    expect(projectOptionLabels(projects)).toEqual(['Shared project (one)', 'Shared project (two)', 'Other project']);
  });
  it('keeps every rendered choice distinct if a name looks like a generated label', () => {
    expect(projectOptionLabels([...projects.slice(0, 2), { ...projects[2]!, name: 'Shared project (one)' }])).toEqual([
      'project_one: Shared project', 'project_two: Shared project', 'project_three: Shared project (one)',
    ]);
  });
});
