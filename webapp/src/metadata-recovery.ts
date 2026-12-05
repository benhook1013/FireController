import type { Api } from './api';
import type {
  Presentation,
  PresentationSnapshot,
  ProjectMetadataEvent,
  ProjectMetadataPage,
  LiveStatus,
} from './types';
import { CoalescedRefresh } from './live-refresh';

type MetadataSource = Pick<Api, 'presentation' | 'watchProjectMetadata'>;
type MetadataOwner = {
  lifetime: AbortSignal;
  current(): boolean;
  retry: boolean;
  appearance(value: Presentation): void;
  refresh(page: ProjectMetadataPage | undefined, signal: AbortSignal): Promise<void>;
  status(value: LiveStatus): void;
  failure(error: unknown): void;
};

// One project-bound effect attempt owns both its finite presentation reads and
// its watch. A manual retry starts from a new atomic snapshot, not the original
// session watermark. Worker/inbox changes do not create metadata attempts.
type PendingRefresh = { all: boolean; items: Map<string, ProjectMetadataEvent> };
// A very large merged backlog is cheaper as one broad refresh of active views.
const maximumMergedItems = 500;
const metadataRefreshDelay = 300;
function mergeRefresh(pending: PendingRefresh | undefined, next: PendingRefresh): PendingRefresh {
  if (!pending) return next;
  if (pending.all || next.all) return { all: true, items: new Map() };
  for (const [key, item] of next.items) pending.items.set(key, item);
  return pending.items.size > maximumMergedItems ? { all: true, items: new Map() } : pending;
}
function pendingFor(page: ProjectMetadataPage | undefined): PendingRefresh {
  const items = new Map<string, ProjectMetadataEvent>();
  for (const item of page?.items ?? []) items.set(JSON.stringify([item.event_type, item.resource_id]), item);
  return { all: page === undefined, items };
}

// One project-bound effect attempt owns both its finite presentation reads and
// its watch. A manual retry starts from a new atomic snapshot, not the original
// session watermark. Worker/inbox changes do not create metadata attempts.
// Stored-view refreshes and presentation rereads run beside the stream: their
// failures belong to the affected view and never close or replay the feed.
export function startMetadataAttempt(
  source: MetadataSource,
  initial: PresentationSnapshot,
  owner: MetadataOwner,
): { cancel(): void; done: Promise<void>; idle(): Promise<void> } {
  const controller = new AbortController();
  const signal = AbortSignal.any([owner.lifetime, controller.signal]);
  const current = () => !signal.aborted && owner.current();
  const report = (error: unknown) => {
    if (current()) owner.failure(error);
  };
  const refreshes = new CoalescedRefresh<PendingRefresh>(
    mergeRefresh,
    async (value, selected) => {
      if (!current()) return;
      await owner.refresh(
        value.all ? undefined : { items: [...value.items.values()], event_cursor: '', has_more: false },
        selected,
      );
    },
    report,
    signal,
    // Review writes often land as two or three event pages within a few
    // hundred milliseconds; wait long enough to refresh them as one.
    metadataRefreshDelay,
  );
  // Presentation rereads may overlap; only the newest started read is applied.
  let presentationRead = 0;
  const rereadPresentation = () => {
    const sequence = ++presentationRead;
    source.presentation(signal).then((value) => {
      if (current() && sequence === presentationRead) owner.appearance(value.presentation);
    }, report);
  };
  const done = (async () => {
    if (!current()) return;
    owner.status('connecting');
    const snapshot = owner.retry ? await source.presentation(signal) : initial;
    if (!current()) return;
    let firstSnapshot = true;
    await source.watchProjectMetadata(
      snapshot,
      {
        snapshot: (value) => {
          if (!current()) return;
          // The connect snapshot preceded content reads. A retry or retention
          // resnapshot must refresh those reads after its watermark.
          if (owner.retry || !firstSnapshot) refreshes.request(pendingFor(undefined));
          firstSnapshot = false;
          presentationRead++;
          owner.appearance(value.presentation);
        },
        events: (page) => {
          if (!current() || page.items.length === 0) return;
          if (page.items.some((item) => item.event_type === 'project.presentation_changed')) rereadPresentation();
          refreshes.request(pendingFor(page));
        },
        status: (value) => {
          if (current()) owner.status(value);
        },
      },
      signal,
    );
  })().catch((error) => {
    if (!current()) return;
    owner.status('closed');
    owner.failure(error);
  });
  return { cancel: () => controller.abort(), done, idle: () => refreshes.idle() };
}
