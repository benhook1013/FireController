import { isCancelledError } from '@tanstack/react-query';
import type { QueryClient, QueryKey } from '@tanstack/react-query';
import type { Page, Presentation, ProjectMetadataPage, Worker } from './types';
import { refreshEventQueries, type EventQueryFailure } from './queries';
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

function isViewCancellation(error: unknown): boolean {
  return isCancelledError(error) || (error instanceof ApiError && error.code === 'cancelled');
}

// An inbox selection can cancel the old query scope without cancelling project
// metadata. Require the same batch to reach the new scope before advancing.
export async function refreshMetadataView(client: QueryClient, current: () => MetadataView, page: ProjectMetadataPage | undefined, signal: AbortSignal): Promise<void> {
  while (!signal.aborted) {
    const view = current();
    try {
      await refreshProjectMetadata(client, view.key, page, signal, view.workers, view.signal);
    } catch (error) {
      if (signal.aborted) return;
      if (!view.signal.aborted || current().signal === view.signal
        || !(isViewCancellation(error) || error instanceof WorkerOrderRefreshMismatch)) throw error;
    }
    if (!view.signal.aborted || current().signal === view.signal) return;
  }
}

export async function refreshProjectMetadata(client: QueryClient, key: QueryKey, page: ProjectMetadataPage | undefined, signal: AbortSignal, workers?: WorkerPageRefresh, viewSignal?: AbortSignal): Promise<void> {
  const viewLifetime = viewSignal ? AbortSignal.any([signal, viewSignal]) : signal;
  const interrupted = () => viewLifetime.aborted;
  if (interrupted()) return;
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
    if (interrupted()) return;
    await client.invalidateQueries({ ...otherWorkerPages, refetchType: 'none' });
  }
  const prefixes = new Map<string, QueryKey>();
  const add = (...parts: string[]) => {
    if (parts[0] === 'workers' && workers) parts = ['workers', workers.orderKey];
    const prefix = [...key, ...parts]; prefixes.set(JSON.stringify(prefix), prefix);
  };
  if (all) {
    for (const domain of ['map', 'map-entry', 'map-history', 'job-workstream', 'job-workstream-history', 'jobs', 'job', 'workers', 'worker', 'worker-pause', 'worker-pause-history', 'worker-primary', 'worker-primary-history', 'notes', 'note', 'note-history', 'checklist-current', 'checklist-history', 'checkpoint-latest', 'checkpoints', 'job-updates']) add(domain);
    add('thread');
    add('reviews', 'current'); add('reviews', 'policy-assessment');
  }
  for (const { event_type: type, resource_id: id } of items) {
    if (type === 'project.presentation_changed') {
      add('workers');
    } else if (type === 'coordination.imported') {
      // Import emits a single project notification, not one event per retained record.
      for (const domain of ['jobs', 'job', 'checklist-current', 'checklist-history', 'checkpoint-latest', 'checkpoints', 'job-updates', 'thread']) add(domain);
    } else if (type.startsWith('map.')) {
      add('map'); add('map-entry', id); add('map-history', id);
      // An entry rename/archive affects recorded references in current views.
      add('job-workstream');
    } else if (type === 'job.created' || type === 'job.updated' || type === 'job.summary_replaced') {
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
    } else if (type === 'workers.created' || type === 'workers.retired' || type === 'workers.renamed') {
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
  const refreshWorkerContinuations = all || items.some(({ event_type }) =>
    event_type === 'workers.created' || event_type === 'workers.retired' || event_type === 'workers.renamed');
  let refreshFirstWorkerPage = false;
  for (const prefix of selected) {
    if (interrupted()) return;
    let failures: EventQueryFailure[] = [];
    try {
      const workerFirst = firstWorkerKey && prefix[key.length] === 'workers' ? firstWorkerKey : undefined;
      if (workerFirst) {
        // The mounted observer may still capture the visible old revision
        // until this refresh completes. Use the fetched snapshot instead.
        const exact = { queryKey: workerFirst, exact: true };
        refreshFirstWorkerPage = client.getQueryCache().findAll({ ...exact, type: 'active' }).length > 0;
        await client.cancelQueries(exact);
        if (interrupted()) return;
        await client.invalidateQueries({ ...exact, refetchType: 'none' });
      }
      // A presentation-only refresh replaces the revision-fenced first page.
      // Its same-order continuation cursors remain pinned and valid.
      if (!workerFirst || refreshWorkerContinuations) {
        await refreshEventQueries(client, prefix, viewLifetime, workerFirst !== undefined, found => { failures = found; });
      }
    } catch (error) {
      // Cache entries can disappear when the selected worker changes; only
      // classify reads that actually failed in this batch, not cached errors.
      const workerContinuation = (queryKey: QueryKey) =>
        !!workers && prefix[key.length] === 'workers' && queryKey.length === prefix.length + 1
        && typeof queryKey.at(-1) === 'string' && queryKey.at(-1) !== '';
      // Leaving the Workers route can abandon only its continuation while
      // the sidebar and project watch stay active. An inactive cancellation
      // does not owe a read; still verify any sidebar page before advancing.
      const remaining = failures.filter(({ queryKey, error }) =>
        !(workerContinuation(queryKey) && isViewCancellation(error)
          && !client.getQueryCache().find({ queryKey, exact: true })?.isActive()));
      if (failures.length > 0 && remaining.length === 0) continue;
      const continuation = ({ queryKey, error }: EventQueryFailure) =>
        workerContinuation(queryKey) && isWorkerContinuationError(error);
      const stale = remaining.find(continuation);
      const unrelated = remaining.find(failure => !continuation(failure) && !(viewSignal?.aborted && isViewCancellation(failure.error)));
      if (unrelated) {
        const selectedFailure = failures.find(failure => failure.error === error);
        if (selectedFailure && (!remaining.includes(selectedFailure) || continuation(selectedFailure) || (viewSignal?.aborted && isViewCancellation(error)))) throw unrelated.error;
        throw error;
      }
      if (stale && isWorkerContinuationError(stale.error)) throw new WorkerOrderRefreshMismatch(stale.error);
      throw error;
    }
  }
  const firstState = firstWorkerKey && client.getQueryState(firstWorkerKey);
  const presentationFrame = items.some(({ event_type }) => event_type === 'project.presentation_changed');
  const retryFirst = firstWorkerKey && presentationFrame &&
    (isWorkerPresentationConflict(firstState?.error) || firstState?.isInvalidated || firstState?.fetchStatus === 'fetching');
  if ((replaceWorkers || retryFirst || refreshFirstWorkerPage) && workers && firstWorkerKey && !interrupted()) {
    const exact = { queryKey: firstWorkerKey, exact: true };
    const needed = () => !!client.getQueryCache().find(exact)?.isActive() ||
      !!(replaceWorkers && oldWorkerPages && client.getQueryCache().findAll(oldWorkerPages).length);
    for (let attempt = 0; attempt < 2; attempt++) {
      await client.cancelQueries(exact);
      if (interrupted()) return;
      if (!needed()) {
        await client.invalidateQueries({ ...exact, refetchType: 'none' });
        return;
      }
      const verified: { signal?: AbortSignal } = {};
      try {
        await client.fetchQuery({
          queryKey: firstWorkerKey,
          queryFn: async ({ signal: querySignal }) => {
            const firstPageSignal = AbortSignal.any([viewLifetime, querySignal]);
            const result = await workers.firstPage(firstPageSignal);
            verified.signal = firstPageSignal;
            return result;
          },
          // Start the bounded read even if the browser reports offline.
          networkMode: 'always',
          staleTime: 0,
          retry: false,
        });
        // A cancelled query can resolve with reverted cached data.
        if (verified.signal && !verified.signal.aborted) return;
      } catch (error) {
        if (isWorkerPresentationConflict(error)) throw new WorkerOrderRefreshMismatch(error);
        if (!isCancelledError(error) || interrupted()) throw error;
      }
    }
    await client.invalidateQueries({ ...exact, refetchType: 'none' });
    if (interrupted() || !needed()) return;
    if (page !== undefined) throw new ApiError('stream_disconnected', 'The worker page refresh was interrupted.');
    throw new ApiError('cancelled', 'The worker page refresh was interrupted.');
  } else if (firstWorkerKey && presentationFrame && !interrupted()) {
    // An order without a prefetched first page must not reuse an old cache entry.
    await client.invalidateQueries({ queryKey: firstWorkerKey, exact: true, refetchType: 'none' });
  }
}
