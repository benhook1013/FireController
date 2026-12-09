import { QueryClient, QueryObserver } from '@tanstack/react-query';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { Api, ApiError } from './api';
import { canRecoverWorkerOrder, refreshVisibleProjectData } from './App';
import { startMetadataAttempt } from './metadata-recovery';
import { refreshMetadataView, refreshProjectMetadata, verifiedWorkerFirstPage, WorkerOrderRefreshMismatch, workerOrderKey } from './project-metadata';
import type { EventWatchCallbacks } from './events';
import type { LiveStatus, Page, PresentationSnapshot, ProjectMetadataPage, Worker } from './types';

const project = { id: 'project_one', name: 'One', github_repository_id: 1, repository: 'owner/repo' };
const initial: PresentationSnapshot = { presentation: { project_id: project.id, revision: 0, name: project.name, brand_name: 'FireController', tagline: 'Project workspace', headings: {}, theme: {}, updated_at: '' }, event_cursor: 'initial_cursor' };
const fresh: PresentationSnapshot = { presentation: { ...initial.presentation, revision: 1, brand_name: 'Fresh brand', updated_at: '2026-10-18T00:00:00Z' }, event_cursor: 'fresh_cursor' };
const json = (value: unknown, status = 200) => new Response(JSON.stringify(value), { status, headers: { 'content-type': 'application/json' } });
async function flush() { for (let i = 0; i < 100; i++) await Promise.resolve(); }
afterEach(() => { vi.unstubAllGlobals(); vi.restoreAllMocks(); });

describe('project metadata recovery owner', () => {
  it('retries a cursorless page only against a freshly verified matching order', async () => {
    const captured = { ...initial.presentation, worker_order: ['worker_one', 'worker_two'] };
    const replacement = { ...fresh, presentation: { ...fresh.presentation, worker_order: captured.worker_order } };
    const result: Page<Worker> = { items: [], has_more: false };
    const conflict = new ApiError('project_presentation_revision_conflict', 'Order moved', 409);
    const signal = new AbortController().signal;
    const workers = vi.fn<Api['workers']>().mockRejectedValueOnce(conflict).mockResolvedValueOnce(result);
    const presentation = vi.fn<Api['presentation']>().mockResolvedValue(replacement);
    await expect(verifiedWorkerFirstPage({ workers, presentation }, 1, captured, signal)).resolves.toBe(result);
    expect(workers.mock.calls).toEqual([
      [{ limit: 1, presentationRevision: 0 }, signal],
      [{ limit: 1, presentationRevision: 1 }, signal],
    ]);
    workers.mockReset().mockRejectedValueOnce(conflict);
    presentation.mockResolvedValue({ ...replacement, presentation: { ...replacement.presentation, worker_order: ['worker_two', 'worker_one'] } });
    await expect(verifiedWorkerFirstPage({ workers, presentation }, 1, captured, signal)).rejects.toBe(conflict);
    expect(workers).toHaveBeenCalledTimes(1);
  });


  it('recovers a reordered visible worker page after a manual refresh while keeping healthy reads', async () => {
    const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
    const key = ['fc', 'worker_scope', 'instance_one', project.id, ''];
    const old = { ...initial, presentation: { ...initial.presentation, worker_order: ['worker_one', 'worker_two'] } };
    const next = { ...fresh, presentation: { ...fresh.presentation, worker_order: ['worker_two', 'worker_one'] } };
    const oldKey = [...key, 'workers', workerOrderKey(old.presentation), ''];
    const nextKey = [...key, 'workers', workerOrderKey(next.presentation), ''];
    const oldPage: Page<Worker> = { items: [{ id: 'worker_one', project_id: project.id, name: 'One' }], has_more: false };
    const nextPage: Page<Worker> = { items: [{ id: 'worker_two', project_id: project.id, name: 'Two' }], has_more: false };
    const conflict = new ApiError('project_presentation_revision_conflict', 'Worker order changed', 409);
    const controller = new AbortController();
    const appearance = vi.fn(), status = vi.fn(), failure = vi.fn();
    const source = {
      presentation: vi.fn<Api['presentation']>().mockResolvedValue(next),
      workers: vi.fn<Api['workers']>().mockImplementation(async options => {
        if (options?.presentationRevision === old.presentation.revision) throw conflict;
        expect(options?.presentationRevision).toBe(next.presentation.revision);
        return nextPage;
      }),
      watchProjectMetadata: async (snapshot: PresentationSnapshot, callbacks: EventWatchCallbacks<PresentationSnapshot, ProjectMetadataPage>) => {
        expect(snapshot.event_cursor).toBe(next.event_cursor);
        await callbacks.snapshot(snapshot);
        callbacks.status('live');
      },
    };
    client.setQueryData(oldKey, oldPage);
    client.setQueryData([...key, 'jobs', ''], 'old jobs');
    const unsubscribeWorkers = new QueryObserver(client, {
      queryKey: oldKey,
      queryFn: ({ signal }) => verifiedWorkerFirstPage(source, 1, old.presentation, signal),
    }).subscribe(() => {});
    const unsubscribeJobs = new QueryObserver(client, {
      queryKey: [...key, 'jobs', ''], queryFn: async () => 'fresh jobs',
    }).subscribe(() => {});
    let retry: ReturnType<typeof startMetadataAttempt> | undefined;
    const reconnect = vi.fn(() => {
      expect(client.getQueryData([...key, 'jobs', ''])).toBe('fresh jobs');
      retry = startMetadataAttempt(source, old, {
        lifetime: controller.signal, current: () => true, retry: true, appearance, status, failure,
        refresh: (events, signal, current) => refreshProjectMetadata(client, key, events, signal, {
          orderKey: workerOrderKey(current),
          firstPage: querySignal => verifiedWorkerFirstPage(source, 1, current, querySignal),
        }),
      });
    });
    try {
      await expect(refreshVisibleProjectData(client, key, workerOrderKey(old.presentation), controller.signal, reconnect)).rejects.toBe(conflict);
      expect(reconnect).toHaveBeenCalledTimes(1);
      await retry!.done;
      expect(failure).not.toHaveBeenCalled();
      expect(appearance).toHaveBeenCalledWith(next.presentation);
      expect(status).toHaveBeenLastCalledWith('live');
      expect(client.getQueryData(oldKey)).toEqual(oldPage);
      expect(client.getQueryData(nextKey)).toEqual(nextPage);
    } finally {
      controller.abort(); retry?.cancel(); unsubscribeWorkers(); unsubscribeJobs(); client.clear();
    }
  });

  it.each(['closed after refresh', 'reconnecting after refresh', 'same order while reconnecting', 'still live', 'session expired'] as const)(
    'handles a stale continuation using the current project status: %s', async outcome => {
      const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
      const key = ['fc', 'worker_scope', 'instance_one', project.id, ''];
      const orderKey = workerOrderKey(initial.presentation);
      const page = [...key, 'workers', orderKey, 'next'];
      const stale = new ApiError('validation_failed', 'Worker order changed', 400);
      const expired = new ApiError('unauthorized', 'Session expired', 401);
      const present = vi.fn(async () => {
        if (outcome === 'session expired') throw expired;
        if (outcome === 'same order while reconnecting') return orderKey;
        return workerOrderKey({ ...initial.presentation, worker_order: ['worker_one'] });
      });
      const reconnect = vi.fn();
      let live: LiveStatus = 'live';
      client.setQueryData(page, { items: [], has_more: false });
      const unsubscribe = new QueryObserver(client, {
        queryKey: page,
        queryFn: async () => {
          if (outcome === 'reconnecting after refresh' || outcome === 'same order while reconnecting') live = 'reconnecting';
          else if (outcome !== 'still live') live = 'closed';
          throw stale;
        },
      }).subscribe(() => {});
      try {
        const refresh = refreshVisibleProjectData(client, key, orderKey, new AbortController().signal,
          reconnect, async () => canRecoverWorkerOrder(live) ? present() : undefined);
        await expect(refresh).rejects.toBe(outcome === 'session expired' ? expired : stale);
        expect(present).toHaveBeenCalledTimes(outcome === 'still live' ? 0 : 1);
        expect(reconnect).toHaveBeenCalledTimes(
          outcome === 'closed after refresh' || outcome === 'reconnecting after refresh' ? 1 : 0,
        );
      } finally {
        unsubscribe(); client.clear();
      }
    },
  );

  it('recovers a closed transport only on explicit retry, from a fresh snapshot after refreshing stored queries', async () => {
    vi.stubGlobal('location', { origin: 'https://service.example' });
    const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity, gcTime: Infinity } } });
    const key = ['fc', 'worker_scope', 'instance_one', project.id, 'worker_one'];
    let mapReads = 0, presentationReads = 0, opens = 0;
    const timeline: string[] = [];
    let streamSignal: AbortSignal | undefined, output: ReadableStreamDefaultController<Uint8Array> | undefined;
    let snapshot = fresh;
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input));
      if (url.pathname.endsWith('/instance')) return json({ instance_id: 'instance_one' });
      if (url.pathname.endsWith('/project_one')) return json(project);
      if (url.pathname.endsWith('/presentation')) { presentationReads++; timeline.push('snapshot'); return json(snapshot); }
      expect(url.pathname).toMatch(/\/project-events\/stream$/u);
      expect(new Headers(init?.headers).get('x-fc-worker')).toBeNull();
      opens++; timeline.push(`stream:${url.searchParams.get('cursor')}`);
      if (opens === 1) return json({ error: { code: 'invalid_response' } }, 400);
      streamSignal = init!.signal as AbortSignal;
      return new Response(new ReadableStream<Uint8Array>({ start(controller) {
        output = controller;
        streamSignal!.addEventListener('abort', () => { try { controller.close(); } catch { /* closed */ } }, { once: true });
      } }), { headers: { 'content-type': 'text/event-stream' } });
    }));
    client.setQueryData([...key, 'map'], 'old map');
    client.setQueryData([...key, 'map-history', 'inactive'], 'old history');
    client.setQueryData([...key, 'reviews', 'current'], 'old current summary');
    client.setQueryData([...key, 'reviews', 'snapshot', 'private-history'], 'untouched private history');
    const observer = new QueryObserver(client, { queryKey: [...key, 'map'], queryFn: async () => { timeline.push('query'); return `map ${++mapReads}`; } });
    const unsubscribe = observer.subscribe(() => {});
    const api = new Api('synthetic-token', project.id); await api.connect();
    const lifetime = new AbortController();
    const states: LiveStatus[] = [], failures: unknown[] = [], appearances: string[] = [];
    const owner = { lifetime: lifetime.signal, current: () => true, refresh: (page: ProjectMetadataPage | undefined, signal: AbortSignal) => refreshProjectMetadata(client, key, page, signal), status: (value: LiveStatus) => states.push(value), appearance: (value: typeof fresh.presentation) => appearances.push(value.brand_name), failure: (error: unknown) => failures.push(error) };
    const first = startMetadataAttempt(api, initial, { ...owner, retry: false });
    let retry: ReturnType<typeof startMetadataAttempt> | undefined;
    try {
      await first.done;
      expect(states.at(-1)).toBe('closed'); expect(failures).toHaveLength(1);
      expect(presentationReads).toBe(0); expect(mapReads).toBe(0); expect(opens).toBe(1);
      await flush(); expect(opens).toBe(1); // No owner-level automatic retry.
      first.cancel(); timeline.length = 0;
      retry = startMetadataAttempt(api, initial, { ...owner, retry: true });
      await vi.waitFor(() => expect(states.at(-1)).toBe('live'));
      expect(timeline).toEqual(['snapshot', 'query', 'stream:fresh_cursor']);
      expect(states.at(-1)).toBe('live'); expect(appearances.at(-1)).toBe('Fresh brand');
      expect(client.getQueryData([...key, 'map'])).toBe('map 1');
      expect(client.getQueryState([...key, 'map-history', 'inactive'])?.isInvalidated).toBe(true);
      expect(client.getQueryState([...key, 'reviews', 'current'])?.isInvalidated).toBe(true);
      expect(client.getQueryState([...key, 'reviews', 'snapshot', 'private-history'])?.isInvalidated).toBe(false);
      expect(opens).toBe(2); expect(streamSignal?.aborted).toBe(false);
      snapshot = { presentation: { ...fresh.presentation, revision: 2, brand_name: 'Live brand' }, event_cursor: 'live_cursor' };
      output!.enqueue(new TextEncoder().encode(`event: project-events\nid: live_cursor\ndata: ${JSON.stringify({ items: [{ event_type: 'project.presentation_changed', resource_id: project.id, revision: 2, event_cursor: 'brand_cursor' }, { event_type: 'map.entry_updated', resource_id: 'entry_one', revision: 2, event_cursor: 'live_cursor' }], event_cursor: 'live_cursor', has_more: false })}\n\n`));
      await vi.waitFor(() => expect(appearances.at(-1)).toBe('Live brand'));
      expect(presentationReads).toBe(2); expect(appearances.at(-1)).toBe('Live brand'); expect(mapReads).toBe(2);
    } finally { first.cancel(); retry?.cancel(); lifetime.abort(); await Promise.all([first.done, retry?.done]); unsubscribe(); client.clear(); api.close(); }
    expect(streamSignal?.aborted).toBe(true);
  });

  it('refreshes the active worker first page at the fresh revision on same-order reconnect', async () => {
    const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
    const key = ['fc', 'worker_scope', 'instance_one', project.id, 'worker_one'];
    const order = ['worker_one', 'worker_two'];
    const old = { ...initial, presentation: { ...initial.presentation, worker_order: order } };
    const next = { ...fresh, presentation: { ...fresh.presentation, worker_order: order } };
    const pageKey = [...key, 'workers', workerOrderKey(old.presentation), ''];
    const oldPage: Page<Worker> = { items: [{ id: 'worker_one', project_id: project.id, name: 'Old name' }], has_more: false };
    const newPage: Page<Worker> = { items: [{ id: 'worker_one', project_id: project.id, name: 'New name' }], has_more: false };
    const presentation = vi.fn<Api['presentation']>().mockResolvedValue(next);
    const workers = vi.fn<Api['workers']>().mockResolvedValue(newPage);
    const api = { presentation, workers };
    const oldRead = vi.fn(({ signal }: { signal: AbortSignal }) => verifiedWorkerFirstPage(api, 1, old.presentation, signal));
    client.setQueryData(pageKey, oldPage);
    const unsubscribe = new QueryObserver(client, { queryKey: pageKey, queryFn: oldRead }).subscribe(() => {});
    const appearance = vi.fn(), status = vi.fn(), failure = vi.fn();
    const source = {
      ...api,
      watchProjectMetadata: async (snapshot: PresentationSnapshot, callbacks: EventWatchCallbacks<PresentationSnapshot, ProjectMetadataPage>) => {
        expect(snapshot.event_cursor).toBe(next.event_cursor);
        await callbacks.snapshot(snapshot);
        expect(client.getQueryData(pageKey)).toEqual(newPage);
        callbacks.status('live');
      },
    };
    const attempt = startMetadataAttempt(source, old, {
      lifetime: new AbortController().signal, current: () => true, retry: true, appearance, status, failure,
      refresh: (events, signal, current) => refreshProjectMetadata(client, key, events, signal, {
        orderKey: workerOrderKey(current),
        firstPage: querySignal => verifiedWorkerFirstPage(api, 1, current, querySignal),
      }),
    });
    try {
      await attempt.done;
      expect(oldRead).not.toHaveBeenCalled();
      expect(presentation).toHaveBeenCalledOnce();
      expect(workers.mock.calls.map(([options]) => options)).toEqual([{ limit: 1, presentationRevision: next.presentation.revision }]);
      expect(client.getQueryData(pageKey)).toEqual(newPage);
      expect(appearance).toHaveBeenCalledWith(next.presentation);
      expect(status).toHaveBeenLastCalledWith('live');
      expect(failure).not.toHaveBeenCalled();
    } finally { attempt.cancel(); unsubscribe(); client.clear(); }
  });

  it('recovers a reordered worker list without reading its old continuation', async () => {
    const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
    const key = ['fc', 'worker_scope', 'instance_one', project.id, 'worker_one'];
    const old = { ...initial, presentation: { ...initial.presentation, worker_order: ['worker_one', 'worker_two'] } };
    const next = { ...fresh, presentation: { ...fresh.presentation, worker_order: ['worker_two', 'worker_one'] } };
    const oldPage = [...key, 'workers', workerOrderKey(old.presentation), 'page_two'];
    const currentPage = [...key, 'workers', workerOrderKey(next.presentation), ''];
    const page: Page<Worker> = { items: [{ id: 'worker_two', project_id: project.id, name: 'Worker Two' }], has_more: false };
    client.setQueryData(oldPage, { items: [{ id: 'worker_one', project_id: project.id, name: 'Worker One' }], has_more: false });
    const obsoleteRead = vi.fn(async () => page);
    const unsubscribe = new QueryObserver(client, { queryKey: oldPage, queryFn: obsoleteRead }).subscribe(() => {});
    let finishPage!: (value: Page<Worker>) => void;
    const firstPage = vi.fn(() => new Promise<Page<Worker>>(resolve => { finishPage = resolve; }));
    const appearance = vi.fn(), status = vi.fn(), failure = vi.fn();
    const completedSnapshot = vi.fn();
    const source = {
      presentation: async () => next,
      watchProjectMetadata: async (snapshot: PresentationSnapshot, callbacks: EventWatchCallbacks<PresentationSnapshot, ProjectMetadataPage>) => {
        await callbacks.snapshot(snapshot);
        completedSnapshot(snapshot.event_cursor);
        callbacks.status('live');
      },
    };
    const attempt = startMetadataAttempt(source, old, {
      lifetime: new AbortController().signal, current: () => true, retry: true, appearance, status, failure,
      refresh: (events, signal, presentation) => refreshProjectMetadata(client, key, events, signal, { orderKey: workerOrderKey(presentation), firstPage }),
    });
    try {
      await vi.waitFor(() => expect(firstPage).toHaveBeenCalledOnce());
      expect(obsoleteRead).not.toHaveBeenCalled();
      expect(appearance).not.toHaveBeenCalled();
      expect(completedSnapshot).not.toHaveBeenCalled();
      finishPage(page);
      await attempt.done;
      expect(client.getQueryData(currentPage)).toEqual(page);
      expect(appearance).toHaveBeenCalledWith(next.presentation);
      expect(completedSnapshot).toHaveBeenCalledWith(next.event_cursor);
      expect(status).toHaveBeenLastCalledWith('live');
      expect(failure).not.toHaveBeenCalled();
    } finally { attempt.cancel(); unsubscribe(); client.clear(); }
  });

  it.each(['unchanged', 'reordered', 'reordered-with-first-conflict', 'restored'] as const)('keeps a worker metadata frame live: %s', async change => {
    const reordered = change.startsWith('reordered');
    const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
    const key = ['fc', 'worker_scope', 'instance_one', project.id, 'worker_one'];
    const old = { ...initial, presentation: { ...initial.presentation, worker_order: ['worker_one', 'worker_two'] } };
    const next = { ...fresh, presentation: { ...fresh.presentation, worker_order: reordered ? ['worker_two', 'worker_one'] : old.presentation.worker_order } };
    const originalFirst: Page<Worker> = { items: [], has_more: true, cursor: 'next_worker_page' };
    const oldPage = [...key, 'workers', workerOrderKey(old.presentation), originalFirst.cursor];
    const nextPage = [...key, 'workers', workerOrderKey(next.presentation), ''];
    const replacement: Page<Worker> = { items: [{ id: 'worker_two', project_id: project.id, name: 'Worker Two' }], has_more: false };
    const timeline: string[] = [];
    client.setQueryData(oldPage, { items: [], has_more: false });
    let continuationReads = 0;
    const unsubscribe = new QueryObserver(client, {
      queryKey: oldPage,
      queryFn: async () => {
        timeline.push('old continuation');
        continuationReads++;
        if (reordered || change === 'restored' && continuationReads === 1) throw new ApiError('validation_failed', 'The service request failed (validation_failed).', 400);
        return replacement;
      },
    }).subscribe(() => {});
    let unsubscribeFirst = () => {};
    if (change === 'reordered-with-first-conflict') {
      const oldFirst = [...key, 'workers', workerOrderKey(old.presentation), ''];
      const read = async () => { throw new ApiError('project_presentation_revision_conflict', 'Order changed', 409); };
      client.setQueryData(oldFirst, originalFirst);
      await expect(client.fetchQuery({ queryKey: oldFirst, queryFn: read, staleTime: 0 })).rejects.toMatchObject({ status: 409 });
      unsubscribeFirst = new QueryObserver(client, { queryKey: oldFirst, queryFn: read, refetchOnMount: false }).subscribe(() => {});
    }
    const presentation = vi.fn(async () => { timeline.push('current presentation'); return next; });
    const firstPage = vi.fn(async () => { timeline.push('new first page'); return replacement; });
    const failure = vi.fn(), status = vi.fn(), watermark = vi.fn();
    const source = {
      presentation,
      watchProjectMetadata: async (snapshot: PresentationSnapshot, callbacks: EventWatchCallbacks<PresentationSnapshot, ProjectMetadataPage>) => {
        await callbacks.snapshot(snapshot);
        callbacks.status('live');
        await callbacks.events({
          items: [{ event_type: 'workers.created', resource_id: 'worker_three', revision: 1, event_cursor: 'worker_frame' }],
          event_cursor: 'worker_frame', has_more: false,
        });
        timeline.push('worker frame advanced');
        watermark('worker_frame');
      },
    };
    const attempt = startMetadataAttempt(source, old, {
      lifetime: new AbortController().signal, current: () => true, retry: false, status, failure,
      appearance: value => timeline.push(value === old.presentation ? 'old appearance' : 'new appearance'),
      refresh: (events, signal, appearance) =>
        refreshProjectMetadata(client, key, events, signal, { orderKey: workerOrderKey(appearance), firstPage }),
    });
    try {
      await attempt.done;
      expect(client.getQueryData(reordered ? nextPage : oldPage)).toEqual(replacement);
      expect(timeline).toEqual(reordered
        ? ['old appearance', 'old continuation', 'current presentation', 'new first page', 'new appearance', 'worker frame advanced']
        : change === 'restored'
          ? ['old appearance', 'old continuation', 'current presentation', 'old continuation', 'new appearance', 'worker frame advanced']
          : ['old appearance', 'old continuation', 'worker frame advanced']);
      expect(watermark).toHaveBeenCalledWith('worker_frame');
      expect(status).toHaveBeenLastCalledWith('live');
      expect(failure).not.toHaveBeenCalled();
    } finally { attempt.cancel(); unsubscribe(); unsubscribeFirst(); client.clear(); }
  });

  it('applies the same frame after two ordinary worker-order revisions change during refresh', async () => {
    const revisions = [0, 1, 2].map(revision => ({
      ...initial, presentation: { ...initial.presentation, revision, worker_order: [`worker_${revision}`] },
    }));
    const frame: ProjectMetadataPage = {
      items: [{ event_type: 'workers.created', resource_id: 'worker_new', revision: 1, event_cursor: 'worker_frame' }],
      event_cursor: 'worker_frame', has_more: false,
    };
    const conflict = new WorkerOrderRefreshMismatch(new ApiError('project_presentation_revision_conflict', 'Order moved', 409));
    const read = vi.fn<Api['presentation']>().mockResolvedValueOnce(revisions[1]).mockResolvedValueOnce(revisions[2]);
    const timeline: string[] = [];
    const failure = vi.fn();
    const attempt = startMetadataAttempt({
      presentation: read,
      watchProjectMetadata: async (snapshot, callbacks) => {
        await callbacks.snapshot(snapshot);
        await callbacks.events(frame);
        timeline.push('acknowledged');
      },
    }, revisions[0], {
      lifetime: new AbortController().signal, current: () => true, retry: false,
      appearance: value => timeline.push(`appearance:${value.revision}`),
      refresh: async (page, signal, candidate) => {
        expect(page).toBe(frame);
        expect(signal.aborted).toBe(false);
        timeline.push(`refresh:${candidate.revision}`);
        if (candidate.revision < 2) throw conflict;
      },
      status: vi.fn(), failure,
    });
    try {
      await attempt.done;
      expect(timeline).toEqual(['appearance:0', 'refresh:0', 'refresh:1', 'refresh:2', 'appearance:2', 'acknowledged']);
      expect(read).toHaveBeenCalledTimes(2);
      expect(failure).not.toHaveBeenCalled();
    } finally { attempt.cancel(); }
  });

  it('replaces a pending first-page read on a same-order presentation frame', async () => {
    const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
    const key = ['fc', 'scope', 'instance_one', project.id, ''];
    const orderKey = workerOrderKey(initial.presentation);
    const firstKey = [...key, 'workers', orderKey, ''];
    const nextKey = [...key, 'workers', orderKey, 'next'];
    const result: Page<Worker> = { items: [], has_more: false };
    const oldRead = vi.fn(({ signal }: { signal: AbortSignal }) => new Promise<Page<Worker>>((_, reject) => {
      signal.addEventListener('abort', () => reject(new ApiError('cancelled', 'Replaced first page')), { once: true });
    }));
    const replacement = vi.fn(async () => result);
    const continuation = vi.fn(async () => result);
    client.setQueryData(nextKey, result);
    const first = new QueryObserver(client, { queryKey: firstKey, queryFn: oldRead }).subscribe(() => {});
    const next = new QueryObserver(client, { queryKey: nextKey, queryFn: continuation }).subscribe(() => {});
    try {
      expect(oldRead).toHaveBeenCalledOnce();
      await refreshProjectMetadata(client, key, {
        items: [{ event_type: 'project.presentation_changed', resource_id: project.id, revision: 1, event_cursor: 'next' }],
        event_cursor: 'next', has_more: false,
      }, new AbortController().signal, { orderKey, firstPage: replacement });
      expect(client.getQueryData(firstKey)).toEqual(result);
      expect(replacement).toHaveBeenCalledOnce();
      expect(continuation).not.toHaveBeenCalled();
    } finally { first(); next(); client.clear(); }
  });

  it('refreshes an inactive order only when its worker page is visited again', async () => {
    const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
    const key = ['fc', 'worker_scope', 'instance_one', project.id, 'worker_one'];
    const orderA = '["worker_one","worker_two"]', orderB = '["worker_two","worker_one"]';
    const pageA = [...key, 'workers', orderA, 'page_two'];
    const oldPage: Page<Worker> = { items: [{ id: 'worker_one', project_id: project.id, name: 'Worker One' }], has_more: false };
    const freshPage: Page<Worker> = { items: [], has_more: false };
    const readA = vi.fn(async () => freshPage);
    client.setQueryData(pageA, oldPage);
    const unsubscribe = new QueryObserver(client, { queryKey: pageA, queryFn: readA }).subscribe(() => {});
    unsubscribe();
    await refreshProjectMetadata(client, key, {
      items: [{ event_type: 'workers.retired', resource_id: 'worker_one', revision: 2, event_cursor: 'next' }],
      event_cursor: 'next', has_more: false,
    }, new AbortController().signal, { orderKey: orderB, firstPage: vi.fn() });
    expect(client.getQueryState(pageA)?.isInvalidated).toBe(true);
    expect(readA).not.toHaveBeenCalled();
    expect(await client.fetchQuery({ queryKey: pageA, queryFn: readA, staleTime: Infinity })).toEqual(freshPage);
    expect(readA).toHaveBeenCalledOnce();
    client.clear();
  });

  it.each([false, true])('preserves batch failure authority across worker-scope replacement (access failure: %s)', async accessFailure => {
    const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
    const key = ['fc', 'scope', 'instance_one', project.id, 'worker_one'];
    const nextKey = ['fc', 'next_scope', 'instance_one', project.id, 'worker_two'];
    const orderKey = workerOrderKey(initial.presentation);
    const first = [...key, 'workers', orderKey, 'earlier'];
    const second = [...key, 'workers', orderKey, 'later'];
    const next = [...nextKey, 'workers', orderKey, 'next'];
    const page: Page<Worker> = { items: [], has_more: false };
    let scope = new AbortController();
    let viewKey = key;
    const firstPage = vi.fn(async () => page);
    const access = new ApiError('forbidden', 'Read unavailable', 403);
    const oldFailure = accessFailure ? access : new ApiError('validation_failed', 'Order changed', 400);
    const pending = vi.fn(({ signal }: { signal: AbortSignal }) => new Promise<Page<Worker>>((_, reject) => {
      signal.addEventListener('abort', () => reject(new ApiError('cancelled', 'Selection changed')), { once: true });
    }));
    const nextRead = vi.fn(async () => page);
    for (const k of [first, second, next]) client.setQueryData(k, page);
    const observers = [
      new QueryObserver(client, { queryKey: first, queryFn: async () => { throw oldFailure; } }).subscribe(() => {}),
      new QueryObserver(client, { queryKey: second, queryFn: pending }).subscribe(() => {}),
      new QueryObserver(client, { queryKey: next, queryFn: nextRead }).subscribe(() => {}),
    ];
    const result = refreshMetadataView(client, () => ({ key: viewKey, signal: scope.signal, workers: { orderKey, firstPage } }), {
      items: [{ event_type: 'workers.created', resource_id: 'worker_three', revision: 1, event_cursor: 'next' }],
      event_cursor: 'next', has_more: false,
    }, new AbortController().signal);
    const completion = accessFailure ? expect(result).rejects.toBe(access) : expect(result).resolves.toBeUndefined();
    try {
      await vi.waitFor(() => {
        expect(client.getQueryState(first)?.error).toBe(oldFailure);
        expect(pending).toHaveBeenCalledOnce();
      });
      scope.abort();
      void client.cancelQueries({ queryKey: key });
      client.removeQueries({ queryKey: key });
      scope = new AbortController();
      viewKey = nextKey;
      await completion;
      expect(nextRead).toHaveBeenCalledTimes(accessFailure ? 0 : 1);
    } finally { observers.forEach(unsubscribe => unsubscribe()); client.clear(); }
  });

  it.each([false, true])('keeps metadata live when selection supersedes order replacement (before read: %s)', async beforeRead => {
    const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
    const key = ['fc', 'worker_scope', 'instance_one', project.id, 'worker_one'];
    const nextKey = ['fc', 'next_worker_scope', 'instance_one', project.id, 'worker_two'];
    const old = { ...initial, presentation: { ...initial.presentation, worker_order: ['worker_one', 'worker_two'] } };
    const next = { ...fresh, presentation: { ...fresh.presentation, worker_order: ['worker_two', 'worker_one'] } };
    const oldOrder = workerOrderKey(old.presentation), newOrder = workerOrderKey(next.presentation);
    const oldPage = [...key, 'workers', oldOrder, ''];
    const newScopeOldPage = [...nextKey, 'workers', oldOrder, ''];
    const page: Page<Worker> = { items: [{ id: 'worker_two', project_id: project.id, name: 'Worker Two' }], has_more: false };
    const oldRead = vi.fn(() => new Promise<Page<Worker>>(() => {}));
    const newRead = vi.fn(async () => page);
    const scope = new AbortController();
    let view = { key, signal: scope.signal, workers: { orderKey: newOrder, firstPage: oldRead } };
    client.setQueryData(oldPage, page);
    const unsubscribe = new QueryObserver(client, { queryKey: oldPage, queryFn: newRead }).subscribe(() => {});
    const appearance = vi.fn(), status = vi.fn(), failure = vi.fn(), watermark = vi.fn();
    const source = {
      presentation: async () => next,
      watchProjectMetadata: async (snapshot: PresentationSnapshot, callbacks: EventWatchCallbacks<PresentationSnapshot, ProjectMetadataPage>) => {
        await callbacks.snapshot(snapshot);
        watermark(snapshot.event_cursor);
        callbacks.status('live');
      },
    };
    let allowCancellation!: () => void;
    const initialCancellation = new Promise<void>(resolve => { allowCancellation = resolve; });
    const cancel = client.cancelQueries.bind(client);
    const cancellation = beforeRead && vi.spyOn(client, 'cancelQueries').mockImplementationOnce(async (...args) => {
      await cancel(...args);
      await initialCancellation;
    });
    const attempt = startMetadataAttempt(source, old, {
      lifetime: new AbortController().signal, current: () => true, retry: true, appearance, status, failure,
      refresh: (events, signal) => refreshMetadataView(client, () => view, events, signal),
    });
    let unsubscribeNew = () => {};
    try {
      if (cancellation) await vi.waitFor(() => expect(cancellation).toHaveBeenCalled());
      else await vi.waitFor(() => expect(oldRead).toHaveBeenCalledOnce());
      expect(watermark).not.toHaveBeenCalled();
      scope.abort();
      void client.cancelQueries({ queryKey: key });
      client.removeQueries({ queryKey: key });
      client.setQueryData(newScopeOldPage, page);
      unsubscribeNew = new QueryObserver(client, { queryKey: newScopeOldPage, queryFn: newRead }).subscribe(() => {});
      view = { key: nextKey, signal: new AbortController().signal, workers: { orderKey: newOrder, firstPage: newRead } };
      allowCancellation();
      await attempt.done;
      expect(oldRead).toHaveBeenCalledTimes(beforeRead ? 0 : 1);
      expect(newRead).toHaveBeenCalledOnce();
      expect(client.getQueryData([...nextKey, 'workers', newOrder, ''])).toEqual(page);
      expect(appearance).toHaveBeenCalledWith(next.presentation);
      expect(watermark).toHaveBeenCalledWith(next.event_cursor);
      expect(status).toHaveBeenLastCalledWith('live');
      expect(failure).not.toHaveBeenCalled();
    } finally { allowCancellation(); attempt.cancel(); unsubscribe(); unsubscribeNew(); client.clear(); }
  });

  it('keeps a failed fresh read closed and retryable without opening a stale watermark', async () => {
    vi.stubGlobal('location', { origin: 'https://service.example' });
    let reads = 0, opens = 0;
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
      const path = String(input);
      if (path.endsWith('/instance')) return json({ instance_id: 'instance_one' });
      if (path.endsWith('/project_one')) return json(project);
      if (path.endsWith('/presentation')) { reads++; return json({ error: { code: 'storage_unavailable' } }, 503); }
      opens++; return json({}, 400);
    }));
    const api = new Api('synthetic-token', project.id); await api.connect();
    const lifetime = new AbortController(), status: LiveStatus[] = [], failures: unknown[] = [];
    try {
      for (let i = 0; i < 2; i++) {
        const attempt = startMetadataAttempt(api, initial, { retry: true, lifetime: lifetime.signal, current: () => true, refresh: vi.fn(), appearance: vi.fn(), status: value => status.push(value), failure: value => failures.push(value) });
        await attempt.done; attempt.cancel();
        expect(status.at(-1)).toBe('closed'); expect(reads).toBe(i + 1); expect(opens).toBe(0);
      }
      expect(failures).toHaveLength(2); await flush(); expect(reads).toBe(2);
    } finally { lifetime.abort(); api.close(); }
  });

  it('aborts owned finite reads and ignores an old retry snapshot after a project changes', async () => {
    let release!: (value: PresentationSnapshot) => void;
    let oldSignal: AbortSignal | undefined;
    let currentProject = project.id;
    const oldRefresh = vi.fn(), oldAppearance = vi.fn(), oldStatus = vi.fn(), oldFailure = vi.fn(), oldWatch = vi.fn();
    const source = { presentation: (signal?: AbortSignal) => { oldSignal = signal; return new Promise<PresentationSnapshot>(resolve => { release = resolve; }); }, watchProjectMetadata: oldWatch };
    const lifetime = new AbortController();
    const old = startMetadataAttempt(source, initial, { retry: true, lifetime: lifetime.signal, current: () => currentProject === project.id, refresh: oldRefresh, appearance: oldAppearance, status: oldStatus, failure: oldFailure });
    await flush(); expect(oldSignal?.aborted).toBe(false);
    old.cancel(); currentProject = 'project_two';
    const newAppearance = vi.fn(), newStatus = vi.fn();
    const next = { ...fresh, presentation: { ...fresh.presentation, project_id: currentProject, brand_name: 'Other project' } };
    const sourceTwo = { presentation: vi.fn(), watchProjectMetadata: async (value: PresentationSnapshot, callbacks: EventWatchCallbacks<PresentationSnapshot, ProjectMetadataPage>, signal: AbortSignal) => {
      await callbacks.snapshot(value); callbacks.status('live');
      await new Promise<void>(resolve => signal.addEventListener('abort', () => resolve(), { once: true }));
    } };
    const latest = startMetadataAttempt(sourceTwo, next, { retry: false, lifetime: new AbortController().signal, current: () => currentProject === 'project_two', refresh: vi.fn(), appearance: newAppearance, status: newStatus, failure: vi.fn() });
    await flush(); release(fresh); await old.done;
    expect(oldSignal?.aborted).toBe(true); expect(oldWatch).not.toHaveBeenCalled(); expect(oldRefresh).not.toHaveBeenCalled(); expect(oldAppearance).not.toHaveBeenCalled(); expect(oldFailure).not.toHaveBeenCalled(); expect(oldStatus.mock.calls).toEqual([['connecting']]);
    expect(newAppearance).toHaveBeenCalledWith(next.presentation); expect(newStatus).toHaveBeenLastCalledWith('live');
    latest.cancel(); await latest.done;
  });

  it('cancels a pending event presentation read and suppresses late callbacks from a superseded attempt', async () => {
    let callbacks!: EventWatchCallbacks<PresentationSnapshot, ProjectMetadataPage>;
    let release!: (value: PresentationSnapshot) => void;
    let finiteSignal: AbortSignal | undefined, watchSignal: AbortSignal | undefined;
    const source = { presentation: (signal?: AbortSignal) => { finiteSignal = signal; return new Promise<PresentationSnapshot>(resolve => { release = resolve; }); }, watchProjectMetadata: async (_initial: PresentationSnapshot, selected: EventWatchCallbacks<PresentationSnapshot, ProjectMetadataPage>, signal: AbortSignal) => {
      callbacks = selected; watchSignal = signal; await selected.snapshot(initial); selected.status('live');
      await new Promise<void>(resolve => signal.addEventListener('abort', () => resolve(), { once: true }));
    } };
    const refresh = vi.fn(), appearance = vi.fn(), status = vi.fn(), failure = vi.fn();
    const lifetime = new AbortController();
    const attempt = startMetadataAttempt(source, initial, { retry: false, lifetime: lifetime.signal, current: () => true, refresh, appearance, status, failure });
    await flush();
    const event = callbacks.events({ items: [{ event_type: 'project.presentation_changed', resource_id: project.id, revision: 1, event_cursor: 'late_cursor' }], event_cursor: 'late_cursor', has_more: false });
    await flush(); lifetime.abort();
    expect(finiteSignal?.aborted).toBe(true); expect(watchSignal?.aborted).toBe(true);
    release(fresh); await event; await attempt.done;
    await callbacks.snapshot(fresh); callbacks.status('closed');
    expect(refresh).not.toHaveBeenCalled(); expect(appearance.mock.calls).toEqual([[initial.presentation]]); expect(status).toHaveBeenLastCalledWith('live'); expect(failure).not.toHaveBeenCalled();
  });
});
