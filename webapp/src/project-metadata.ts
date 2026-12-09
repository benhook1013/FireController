import { isCancelledError } from '@tanstack/react-query';
import type { QueryClient, QueryKey } from '@tanstack/react-query';
import type { Page, Presentation, ProjectMetadataPage, Worker } from './types';
import { refreshEventQueries } from './queries';
import { ApiError, type Api } from './api';

export function isCurrentProjectView(project: string, pathname: string, lifetime: AbortController, current: AbortController | undefined): boolean {
  const path = `/projects/${encodeURIComponent(project)}`;
  return lifetime === current && !lifetime.signal.aborted && (pathname === path || pathname.startsWith(`${path}/`));
}

// Only affected stored-data views are invalidated. The shared helper cancels
// pre-event reads, refetches active queries and leaves unopened bodies alone.
export function workerOrderKey(presentation: Presentation | undefined): string {
  return JSON.stringify(presentation?.worker_order ?? []);
}

function isWorkerPresentationConflict(error: unknown): error is ApiError {
  return error instanceof ApiError && error.status === 409 && error.code === 'project_presentation_revision_conflict';
}

export async function verifiedWorkerFirstPage(api: Pick<Api, 'workers' | 'presentation'>, limit: number, presentation: Presentation, signal: AbortSignal): Promise<Page<Worker>> {
  try {
    return await api.workers({ limit, presentationRevision: presentation.revision }, signal);
  } catch (error) {
    if (!isWorkerPresentationConflict(error) || signal.aborted) throw error;
    const current = (await api.presentation(signal)).presentation;
    // One retry can recover unrelated appearance edits and an ABA restore,
    // but a different order must never be returned into this cache key.
    if (workerOrderKey(current) !== workerOrderKey(presentation)) throw error;
    return api.workers({ limit, presentationRevision: current.revision }, signal);
  }
}

type WorkerPageRefresh = { orderKey: string; firstPage(signal: AbortSignal): Promise<Page<Worker>> };

type MetadataView = { key: QueryKey; signal: AbortSignal; workers: WorkerPageRefresh };

// The server shares validation_failed across cursor and other input errors.
// Only the worker continuation path may suggest an order recovery; the
// metadata owner must still confirm that the order actually changed.
export class WorkerOrderRefreshMismatch extends Error {
  constructor(readonly failure: ApiError) {
    super('The active worker continuation may use an earlier order.', { cause: failure });
  }
}

function isWorkerContinuationError(error: unknown): error is ApiError {
  return error instanceof ApiError && error.status === 400 && error.code === 'validation_failed';
}


// An inbox selection can cancel the old query scope without cancelling project
// metadata. Require the same batch to reach the new scope before advancing.
export async function refreshMetadataView(client: QueryClient, current: () => MetadataView, page: ProjectMetadataPage | undefined, signal: AbortSignal): Promise<void> {
  while (!signal.aborted) {
    const view = current();
    try {
      await refreshProjectMetadata(client, view.key, page, signal, view.workers);
    } catch (error) {
      if (signal.aborted) return;
      if (!isCancelledError(error) || !view.signal.aborted || current().signal === view.signal) throw error;
    }
    if (!view.signal.aborted || current().signal === view.signal) return;
  }
}

export async function refreshProjectMetadata(client: QueryClient, key: QueryKey, page: ProjectMetadataPage | undefined, signal: AbortSignal, workers?: WorkerPageRefresh): Promise<void> {
  if (signal.aborted) return;
  const workerPrefix = [...key, 'workers'];
  const otherWorkerPages = workers && {
    queryKey: workerPrefix,
    predicate: (query: { queryKey: QueryKey }) => query.queryKey[workerPrefix.length] !== workers.orderKey,
  };
  const oldWorkerPages = otherWorkerPages && { ...otherWorkerPages, type: 'active' as const };
  const replaceWorkers = oldWorkerPages && client.getQueryCache().findAll(oldWorkerPages).length > 0;
  // Old-order cursors cannot be read with the new server order. Prepare the
  // first page for the keyed pager remount before consuming the watermark.
  if (replaceWorkers) await client.cancelQueries(oldWorkerPages);

  const all = page === undefined;
  const items = page?.items ?? [];
  if (otherWorkerPages && (all || items.some(({ event_type: type }) => type === 'workers.created' || type === 'workers.retired'))) {
    // An inactive order can become active again without a remount on Next.
    // Stale its cached pages, but never request superseded order cursors.
    await client.cancelQueries(otherWorkerPages);
    if (signal.aborted) return;
    await client.invalidateQueries({ ...otherWorkerPages, refetchType: 'none' });
  }
  const prefixes = new Map<string, QueryKey>();
  const add = (...parts: string[]) => {
    if (parts[0] === 'workers' && workers) parts = ['workers', workers.orderKey];
    const prefix = [...key, ...parts]; prefixes.set(JSON.stringify(prefix), prefix);
  };
  if (all) {
    for (const domain of ['map', 'map-entry', 'map-history', 'job-workstream', 'job-workstream-history', 'jobs', 'job', 'workers', 'worker', 'worker-pause', 'worker-pause-history', 'worker-primary', 'worker-primary-history', 'notes', 'note', 'note-history', 'checklist-current', 'checklist-history', 'checkpoint-latest', 'checkpoints', 'job-updates']) add(domain);
    add('reviews', 'current'); add('reviews', 'policy-assessment');
  }
  for (const { event_type: type, resource_id: id } of items) {
    if (type.startsWith('map.')) {
      add('map'); add('map-entry', id); add('map-history', id);
      // An entry rename/archive affects recorded references in current views.
      add('job-workstream');
    } else if (type === 'job.created' || type === 'job.updated') {
      add('jobs'); add('job', id);
      // Captured revision labels must be compared with the new job revision.
      add('checklist-current', id); add('checkpoint-latest', id);
      // Assigned-job note lists depend on the job's current worker.
      add('notes');
    } else if (type === 'job.workstream_changed') {
      add('job-workstream', id); add('job-workstream-history', id);
    } else if (type === 'job.checkpointed') {
      // Append events identify the new record, not its owning job. Refresh only
      // this domain's active views; do not expand every job's private context.
      add('checkpoint-latest'); add('checkpoints');
    } else if (type === 'job.update_appended') {
      add('job-updates');
    } else if (type === 'job.checklist_replaced') {
      add('checklist-current', id); add('checklist-history', id);
    } else if (type === 'workers.created' || type === 'workers.retired') {
      add('workers'); add('worker', id);
    } else if (type === 'worker.pause_changed') {
      add('worker-pause', id); add('worker-pause-history', id);
    } else if (type === 'worker.primary_job_changed') {
      add('worker-primary', id); add('worker-primary-history', id);
    } else if (type === 'note.created' || type === 'note.updated') {
      add('notes'); add('note', id); add('note-history', id);
    } else if (type.startsWith('review.') || type.startsWith('reviews.')) {
      add('reviews', 'current'); add('reviews', 'policy-assessment');
    }
  }
  // Prefixes within a page can overlap (for example a map rename and job
  // reference change); visit each active query only once for the batch.
  const selected = [...prefixes.values()].filter(prefix => ![...prefixes.values()].some(other => other.length < prefix.length && other.every((part, index) => part === prefix[index])));
  const firstWorkerKey = workers && [...workerPrefix, workers.orderKey, ''];
  let refreshFirstWorkerPage = false;
  for (const prefix of selected) {
    if (signal.aborted) return;
    try {
      const workerFirst = firstWorkerKey && prefix[key.length] === 'workers' ? firstWorkerKey : undefined;
      if (workerFirst) {
        // The mounted observer may still capture the visible old revision
        // until this refresh completes. Use the fetched snapshot instead.
        const exact = { queryKey: workerFirst, exact: true };
        refreshFirstWorkerPage = client.getQueryCache().findAll({ ...exact, type: 'active' }).length > 0;
        await client.cancelQueries(exact);
        if (signal.aborted) return;
        await client.invalidateQueries({ ...exact, refetchType: 'none' });
      }
      await refreshEventQueries(client, prefix, signal, workerFirst !== undefined);
    } catch (error) {
      if (!workers || prefix[key.length] !== 'workers' || !isWorkerContinuationError(error)) throw error;
      const failed = client.getQueryCache().findAll({ queryKey: prefix, type: 'active' })
        .filter(query => query.state.error !== null);
      const continuation = (query: (typeof failed)[number]) =>
        query.queryKey.length === prefix.length + 1 && typeof query.queryKey.at(-1) === 'string' && query.queryKey.at(-1) !== '';
      if (!failed.some(query => continuation(query) && query.state.error === error)) throw error;
      const unrelated = failed.find(query => {
        const failure = query.state.error;
        return !(continuation(query) && isWorkerContinuationError(failure))
          && !(failure instanceof ApiError && failure.status === 404 && failure.code === 'not_found');
      });
      if (unrelated) throw unrelated.state.error;
      throw new WorkerOrderRefreshMismatch(error);
    }
  }
  const retryFirst = firstWorkerKey && items.some(({ event_type }) => event_type === 'project.presentation_changed') &&
    isWorkerPresentationConflict(client.getQueryState(firstWorkerKey)?.error);
  if ((replaceWorkers || retryFirst || refreshFirstWorkerPage) && workers && firstWorkerKey && !signal.aborted) {
    await client.cancelQueries({ queryKey: firstWorkerKey, exact: true });
    if (signal.aborted) return;
    try {
      await client.fetchQuery({
        queryKey: firstWorkerKey,
        queryFn: ({ signal: querySignal }) => workers.firstPage(AbortSignal.any([signal, querySignal])),
        staleTime: 0,
        retry: false,
      });
    } catch (error) {
      if (isWorkerPresentationConflict(error)) throw new WorkerOrderRefreshMismatch(error);
      throw error;
    }
  }
}
