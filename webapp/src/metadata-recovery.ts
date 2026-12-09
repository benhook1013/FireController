import { ApiError, type Api } from './api';
import { WorkerOrderRefreshMismatch } from './project-metadata';
import type { Presentation, PresentationSnapshot, ProjectMetadataPage, LiveStatus } from './types';

type MetadataSource = Pick<Api, 'presentation' | 'watchProjectMetadata'>;
type MetadataOwner = {
  lifetime: AbortSignal;
  current(): boolean;
  retry: boolean;
  appearance(value: Presentation): void;
  refresh(page: ProjectMetadataPage | undefined, signal: AbortSignal, presentation: Presentation): Promise<void>;
  status(value: LiveStatus): void;
  failure(error: unknown): void;
};

// One project-bound effect attempt owns both its finite presentation reads and
// its watch. A manual retry starts from a new atomic snapshot, not the original
// session watermark. Worker/inbox changes do not create metadata attempts.
export function startMetadataAttempt(source: MetadataSource, initial: PresentationSnapshot, owner: MetadataOwner): { cancel(): void; done: Promise<void> } {
  const controller = new AbortController();
  const signal = AbortSignal.any([owner.lifetime, controller.signal]);
  const current = () => !signal.aborted && owner.current();
  const done = (async () => {
    if (!current()) return;
    owner.status('connecting');
    const snapshot = owner.retry ? await source.presentation(signal) : initial;
    if (!current()) return;
    let firstSnapshot = true;
    let presentation = snapshot.presentation;
    const refresh = async (page: ProjectMetadataPage | undefined, visible: Presentation): Promise<Presentation> => {
      let candidate = visible;
      for (let retries = 0; current(); retries++) {
        try {
          await owner.refresh(page, signal, candidate);
          return candidate;
        } catch (error) {
          if (!(error instanceof WorkerOrderRefreshMismatch) || !current()) throw error;
          if (retries >= 2) {
            // The stream can reconnect from its last acknowledged cursor. A
            // snapshot cannot acknowledge a page it has not delivered.
            if (page) throw new ApiError('stream_disconnected', 'Worker order kept changing while applying the event page.');
            throw error.failure;
          }
          const { presentation: replacement } = await source.presentation(signal);
          if (!current()) return candidate;
          if (replacement.revision <= candidate.revision) throw error.failure;
          // Refresh the original page under the new revision, not the cursor
          // of the recovery snapshot, even if the old order is current again.
          candidate = replacement;
        }
      }
      return candidate;
    };

    await source.watchProjectMetadata(snapshot, {
      snapshot: async value => {
        if (!current()) return;
        // The connect snapshot preceded content reads. A retry or retention
        // resnapshot must refresh those reads before its watermark is consumed.
        const visible = owner.retry || !firstSnapshot ? await refresh(undefined, value.presentation) : value.presentation;
        firstSnapshot = false;
        if (current()) { presentation = visible; owner.appearance(presentation); }
      },
      events: async page => {
        if (!current() || page.items.length === 0) return;
        const updated = page.items.some(item => item.event_type === 'project.presentation_changed') ? await source.presentation(signal) : undefined;
        if (!current()) return;
        const visible = await refresh(page, updated?.presentation ?? presentation);
        if (current() && visible !== presentation) { presentation = visible; owner.appearance(presentation); }
      },
      status: value => { if (current()) owner.status(value); },
    }, signal);
  })().catch(error => {
    if (!current()) return;
    owner.status('closed');
    owner.failure(error);
  });
  return { cancel: () => controller.abort(), done };
}
