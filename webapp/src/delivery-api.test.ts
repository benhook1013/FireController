import { afterEach, describe, expect, it, vi } from 'vitest';
import { Api } from './api';
import type { DeliverySnapshot } from './types';

const project = {
  id: 'project_one',
  name: 'Delivery project',
  github_repository_id: 42,
  repository: 'synthetic/delivery',
};
const progress = {
  summary: 'API proof passed',
  next: 'Read the latest brief',
  blocker: '',
  summary_truncated: false,
  next_truncated: false,
  blocker_truncated: false,
};
function snapshot(): DeliverySnapshot {
  return {
    workers: {
      items: [
        {
          id: 'worker_one',
          project_id: project.id,
          name: 'Builder',
          primary_job_id: 'job_one',
          paused: false,
          pause_reason: '',
          pause_reason_truncated: false,
        },
      ],
      has_more: false,
    },
    jobs: {
      items: [
        {
          id: 'job_one',
          title: 'Delivery board',
          worker_id: 'worker_one',
          worker_name: 'Builder',
          status: 'active',
          revision: 2,
          brief_preview: 'Current brief',
          brief_preview_truncated: false,
          updated_at: '2026-10-19T09:00:00Z',
          progress,
          checklist: null,
        },
      ],
      has_more: false,
    },
  };
}
function json(value: unknown) {
  return new Response(JSON.stringify(value), { headers: { 'content-type': 'application/json' } });
}
async function client() {
  vi.stubGlobal('location', { origin: 'https://service.example' });
  const api = new Api('private-synthetic-test-token', project.id);
  vi.stubGlobal(
    'fetch',
    vi
      .fn()
      .mockResolvedValueOnce(json({ instance_id: 'instance_one' }))
      .mockResolvedValueOnce(json(project)),
  );
  await api.connect();
  return api;
}
afterEach(() => vi.unstubAllGlobals());

describe('bounded stored Delivery API', () => {
  it('keeps the default request and full response shape while cards explicitly omits unused context', async () => {
    const api = await client(),
      full = snapshot();
    full.jobs.items[0].summary = {
      job_id: 'job_one',
      job_revision: 2,
      revision: 1,
      title: 'Audience title',
      body: 'Audience body',
    };
    const {
      summary: _summary,
      brief_preview: _brief,
      brief_preview_truncated: _flag,
      checklist: _checklist,
      ...card
    } = full.jobs.items[0];
    const cards = { ...full, jobs: { ...full.jobs, items: [card] } };
    const fetch = vi
      .fn()
      .mockResolvedValueOnce(json(full))
      .mockResolvedValueOnce(json(cards))
      .mockResolvedValueOnce(json(cards))
      .mockResolvedValueOnce(json(full));
    vi.stubGlobal('fetch', fetch);
    await expect(api.delivery()).resolves.toEqual(full);
    expect(String(fetch.mock.calls[0][0])).toBe('https://service.example/api/v1/projects/project_one/delivery');
    await expect(api.delivery({ view: 'cards' })).resolves.toEqual(cards);
    expect(String(fetch.mock.calls[1][0])).toBe(
      'https://service.example/api/v1/projects/project_one/delivery?view=cards',
    );
    // A lean default response lacks required fields; extra context on cards is ignored.
    await expect(api.delivery()).rejects.toMatchObject({ code: 'invalid_response' });
    await expect(api.delivery({ view: 'cards' })).resolves.toMatchObject({ jobs: { items: [{ id: card.id }] } });
    expect(fetch).toHaveBeenCalledTimes(4);
    api.close();
  });

  it('validates every cards field and refuses foreign workers and inconsistent skipped pages', async () => {
    const api = await client(),
      full = snapshot();
    const {
      brief_preview: _brief,
      brief_preview_truncated: _flag,
      checklist: _checklist,
      ...card
    } = full.jobs.items[0];
    const cards = { ...full, jobs: { items: [card], has_more: false } };
    const variants = [
      ...Object.keys(card).map((field) => {
        const copy: Record<string, unknown> = { ...card };
        delete copy[field];
        return { ...cards, jobs: { items: [copy], has_more: false } };
      }),
      ...[{ summary: null }, { progress: { ...progress, next_truncated: null } }].map((change) => ({
        ...cards,
        jobs: { items: [{ ...card, ...change }], has_more: false },
      })),
      { ...cards, workers: { items: [{ ...full.workers.items[0], project_id: 'foreign_project' }], has_more: false } },
      { ...cards, jobs: { items: [card], has_more: true } },
    ];
    const fetch = vi.fn();
    vi.stubGlobal('fetch', fetch);
    for (const value of variants) {
      fetch.mockResolvedValueOnce(json(value));
      await expect(api.delivery({ view: 'cards' })).rejects.toMatchObject({ code: 'invalid_response' });
    }
    fetch.mockResolvedValueOnce(json({ ...cards, workers: { items: [], has_more: false } }));
    await expect(
      api.delivery({ view: 'cards', collection: 'jobs', job_limit: 1, job_cursor: 'jobs_next' }),
    ).resolves.toEqual({ ...cards, workers: { items: [], has_more: false } });
    expect(new URL(String(fetch.mock.calls.at(-1)![0])).search).toBe(
      '?view=cards&collection=jobs&job_limit=1&job_cursor=jobs_next',
    );
    const workers = { ...cards, jobs: { items: [], has_more: false } };
    fetch.mockResolvedValueOnce(json(workers));
    await expect(
      api.delivery({ view: 'cards', collection: 'workers', worker_cursor: 'workers_next' }),
    ).resolves.toEqual(workers);
    const calls = fetch.mock.calls.length;
    for (const view of ['', 'full', 'Cards', null, ['cards']])
      await expect(api.delivery({ view } as never)).rejects.toMatchObject({ code: 'invalid_request' });
    expect(fetch).toHaveBeenCalledTimes(calls);
    api.close();
  });

  it('accepts configured worker display order independently of opaque ID order', async () => {
    const api = await client(),
      value = snapshot();
    value.workers.items = [{ ...value.workers.items[0], id: 'worker_z', name: 'Pinned' }, value.workers.items[0]];
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(json(value)));
    await expect(api.delivery()).resolves.toEqual(value);
    api.close();
  });

  it('accepts nonempty whitespace-only truncated progress previews', async () => {
    const api = await client();
    for (const prefix of [' '.repeat(240), '\t'.repeat(240), '\u2003'.repeat(80)]) {
      const value = snapshot();
      value.jobs.items = [
        {
          ...value.jobs.items[0],
          progress: { ...progress, summary: prefix, next: prefix, summary_truncated: true, next_truncated: true },
        },
      ];
      const fetch = vi.fn().mockResolvedValue(json(value));
      vi.stubGlobal('fetch', fetch);
      await expect(api.delivery()).resolves.toEqual(value);
      expect(fetch).toHaveBeenCalledTimes(1);
    }
    api.close();
  });
  it('keeps preview text and flags typed', async () => {
    const api = await client();
    for (const field of ['summary', 'next', 'blocker'] as const) {
      const cases: Array<[unknown, unknown]> = [
        ['valid', null],
        ['valid', 'true'],
        ['valid', 1],
        ['valid', undefined],
        [1, true],
      ];
      for (const [text, truncated] of cases) {
        const value = snapshot();
        value.jobs.items = [
          {
            ...value.jobs.items[0],
            progress: { ...progress, [field]: text, [`${field}_truncated`]: truncated } as typeof progress,
          },
        ];
        vi.stubGlobal('fetch', vi.fn().mockResolvedValue(json(value)));
        await expect(api.delivery()).rejects.toMatchObject({ code: 'invalid_response' });
      }
    }
    // A blocker remains optional, including when its supplied preview is blank.
    for (const blocker of ['', ' '.repeat(240)]) {
      const value = snapshot();
      value.jobs.items = [
        { ...value.jobs.items[0], progress: { ...progress, blocker, blocker_truncated: blocker !== '' } },
      ];
      vi.stubGlobal('fetch', vi.fn().mockResolvedValue(json(value)));
      await expect(api.delivery()).resolves.toEqual(value);
    }
    api.close();
  });
  it('uses one scoped read with explicit independent continuation and no worker binding', async () => {
    const api = await client();
    const fetch = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      expect(String(input)).toBe(
        'https://service.example/api/v1/projects/project_one/delivery?worker_limit=1&job_limit=1&worker_cursor=worker_page&job_cursor=job_page',
      );
      expect(init?.method).toBe('GET');
      expect(new Headers(init?.headers).get('x-fc-instance')).toBe('instance_one');
      expect(new Headers(init?.headers).has('x-fc-worker')).toBe(false);
      return json(snapshot());
    });
    vi.stubGlobal('fetch', fetch);
    const result = await api.delivery({
      worker_limit: 1,
      job_limit: 1,
      worker_cursor: 'worker_page',
      job_cursor: 'job_page',
    });
    expect(result.jobs.items[0].progress).toEqual(progress);
    expect(fetch).toHaveBeenCalledTimes(1);
    api.close();
  });
  it('selects a single collection and refuses options for the skipped one', async () => {
    const api = await client(),
      full = snapshot();
    const workers = { ...full, jobs: { items: [], has_more: false } };
    const fetch = vi.fn().mockResolvedValueOnce(json(workers)).mockResolvedValueOnce(json(full));
    vi.stubGlobal('fetch', fetch);
    const options = { collection: 'workers' as const, worker_limit: 20, worker_cursor: 'worker_page' };
    await expect(api.delivery(options)).resolves.toEqual(workers);
    expect(new URL(String(fetch.mock.calls[0][0])).search).toBe(
      '?collection=workers&worker_limit=20&worker_cursor=worker_page',
    );
    await expect(api.delivery({ ...options, job_limit: 1 })).rejects.toMatchObject({ code: 'invalid_request' });
    expect(fetch).toHaveBeenCalledTimes(1);
    api.close();
  });
  it('rejects foreign or discontinuous summaries', async () => {
    const api = await client();
    const original = snapshot();
    const worker = original.workers.items[0],
      job = original.jobs.items[0];
    for (const value of [
      { ...original, workers: { items: [{ ...worker, project_id: 'project_foreign' }], has_more: false } },
      { ...original, jobs: { items: [job], has_more: true } },
    ]) {
      vi.stubGlobal('fetch', vi.fn().mockResolvedValue(json(value)));
      await expect(api.delivery()).rejects.toMatchObject({ code: 'invalid_response' });
    }
    api.close();
  });
  it('accepts compact progress, known-zero checklists and independent recorded times in one read', async () => {
    const api = await client(),
      value = snapshot();
    value.jobs.items[0] = {
      ...value.jobs.items[0],
      brief_preview: 'b'.repeat(239),
      brief_preview_truncated: true,
      updated_at: '2024-02-03T04:05:06+13:00',
      progress: { ...progress, summary: ' '.repeat(240), summary_truncated: true },
      checklist: { revision: 2, job_revision: 1, total: 0, done: 0, created_at: '2099-01-01T00:00:00Z' },
    };
    const fetch = vi.fn().mockResolvedValue(json(value));
    vi.stubGlobal('fetch', fetch);
    expect(await api.delivery()).toEqual(value);
    expect(fetch).toHaveBeenCalledTimes(1);
    api.close();
  });
  it('rejects mistyped preview and checklist facts without fetching details', async () => {
    const api = await client(),
      original = snapshot(),
      job = original.jobs.items[0];
    const checklist = { revision: 2, job_revision: 1, total: 2, done: 1, created_at: '2021-01-01T00:00:00Z' };
    const variants = [
      { brief_preview: null },
      { brief_preview_truncated: null },
      { progress: undefined },
      ...[{ summary_truncated: null }].map((change) => ({
        progress: { ...progress, ...change },
      })),
      { checklist: undefined },
      ...[{ done: 0.5 }, { total: null }].map((change) => ({ checklist: { ...checklist, ...change } })),
      { progress: null },
    ];
    for (const change of variants) {
      const fetch = vi
        .fn()
        .mockResolvedValue(json({ ...original, jobs: { items: [{ ...job, ...change }], has_more: false } }));
      vi.stubGlobal('fetch', fetch);
      await expect(api.delivery()).rejects.toMatchObject({ code: 'invalid_response' });
      expect(fetch).toHaveBeenCalledTimes(1);
    }
    api.close();
  });
  it('rejects invalid selectors before network and accepts unassigned progress-empty jobs', async () => {
    const api = await client();
    const fetch = vi.fn();
    vi.stubGlobal('fetch', fetch);
    for (const options of [
      { job_limit: 0 },
      { worker_limit: 101 },
      { job_limit: 1.5 },
      { worker_cursor: '' },
      { job_cursor: 'two words' },
    ])
      await expect(api.delivery(options)).rejects.toMatchObject({ code: 'invalid_request' });
    expect(fetch).not.toHaveBeenCalled();
    const value = snapshot();
    value.jobs.items = [
      {
        ...value.jobs.items[0],
        worker_id: '',
        worker_name: '',
        progress: {
          summary: '',
          next: '',
          blocker: '',
          summary_truncated: false,
          next_truncated: false,
          blocker_truncated: false,
        },
      },
    ];
    fetch.mockResolvedValue(json(value));
    expect(await api.delivery()).toEqual(value);
    api.close();
  });
});
