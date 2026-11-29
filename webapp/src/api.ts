import { validReviewSize } from './review-size';
import { conforms } from './shape';
import type { ReviewSourceReadiness } from './review-source-readiness';
import { githubRepositoryURL } from './github-links';
import type { AdoptionObligationPage, AdoptionObligationDetail } from './review-obligations';
import { presenceWorkers, validWorkerPresence, type WorkerPresence } from './worker-presence';
import type {
  WorkerOptions,
  WorkerRetirement,
  WorkerRetirementReceipt,
  WorkerPrimary,
  WorkerPrimaryHistoryEntry,
  WorkerPause,
  WorkerPauseHistoryEntry,
  NoteOptions,
  NoteSummary,
  Note,
  NoteHistorySummary,
  NoteRevision,
} from './types';
import type {
  Checkpoint,
  ConversationPage,
  DeliverySnapshot,
  DeliveryOptions,
  InboxItem,
  InboxOptions,
  InboxSnapshot,
  Job,
  JobOptions,
  LatestCheckpoint,
  JobSummary,
  JobPublicSummary,
  JobProgress,
  JobProgressEntry,
  JobUpdate,
  JobChecklist,
  ChecklistItem,
  ChecklistHistoryEntry,
  Message,
  MessageEvent,
  MessageEventPage,
  Page,
  PageOptions,
  Project,
  WatchCallbacks,
  Worker,
  ProjectMapEntry,
  ProjectMapSummary,
  ProjectMapOptions,
  ProjectMapHistorySummary,
  ProjectMapRevision,
  JobWorkstream,
  JobWorkstreamHistoryEntry,
  ReviewAttemptSummary,
  ReviewFinding,
  ReviewPull,
  ReviewPullSummary,
  ReviewQueue,
  ReviewRunDetail,
  ReviewSnapshot,
  ReviewRunOptions,
  ReviewRuns,
  ReviewRunSummary,
  ReviewPolicyAssessment,
  ReviewAttemptOptions,
  ReviewAttempts,
  ReviewAttemptItem,
} from './types';
import { runMessageWatch, runEventWatch, type MessageWatchSource, type EventWatchCallbacks } from './events';
import {
  validPresentationSnapshot,
  validPresentation,
  validMetadataPage,
  validPresentationConfig,
  type PresentationConfig,
} from './presentation';
import { progressPulls, validReviewProgress, type ReviewProgress } from './review-progress';
import type { ReviewFronts } from './review-fronts';
import type { PresentationSnapshot, PresentationRevision, ProjectMetadataPage } from './types';
import { newSessionID, sessionExpiry, sessionIdentity, sessionSelector } from './browser-session';
import { validBackupHealth, type BackupHealth } from './backup-health-model';
import type { ReviewScheduling, PullScheduling, SchedulingReceipt, ReviewQueuePrioritySettings } from './types';
import type {
  ReviewRoutedFindingsOptions,
  ReviewRoutedFindingsPage,
  ReviewRoutedFindingDetail,
} from './review-routed-findings';

// The service owns response sizes: list pages stop at their item and byte
// budgets and every JSON response is capped at 16 MiB (core.MaxResponseBytes).
// This single guard only stops a runaway body; views do not hard-code limits.
export const responseGuardBytes = 16 << 20;
const maxBytes = responseGuardBytes;
const maxItems = 100;
const idPattern = /^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$/;
const jobStatuses = new Set(['active', 'parked', 'blocked', 'completed']);
const serverErrorCodes = new Set([
  'bootstrap_failed',
  'configuration_invalid',
  'credential_already_configured',
  'empty_edit',
  'forbidden',
  'idempotency_conflict',
  'idempotency_key_required',
  'instance_mismatch',
  'internal_error',
  'invalid_brief',
  'invalid_cursor',
  'invalid_filter',
  'invalid_query',
  'invalid_revision',
  'invalid_status',
  'invalid_title',
  'method_not_allowed',
  'not_found',
  'note_not_found',
  'worker_not_found',
  'overloaded',
  'provider_unavailable',
  'response_too_large',
  'review_held',
  'review_capacity',
  'resync_required',
  'schema_invalid',
  'schema_unsupported',
  'storage_unavailable',
  'stream_failed',
  'stream_frame_too_large',
  'stream_unavailable',
  'unauthorized',
  'validation_failed',
  'worker_already_configured',
  'queue_sorting_upgrade_required',
  'reviews_readiness_unavailable',
  'project_presentation_revision_conflict',
  'worker_required',
  'worker_retirement_blocked',
  'worker_retired',
  'review_conflict',
  'pull_scheduling_paused',
]);

export class ApiError extends Error {
  readonly code: string;
  readonly status: number;
  readonly outcomeUnknown: boolean;

  constructor(code: string, message: string, status = 0, outcomeUnknown = false) {
    super(message);
    this.name = 'ApiError';
    this.code = code;
    this.status = status;
    this.outcomeUnknown = outcomeUnknown;
  }
}

export interface BrowserCapabilities {
  allow_writes: boolean;
  can_edit_presentation: boolean;
}
export interface BrowserProjectOption {
  id: string;
  handle: string;
  name: string;
}
export interface BrowserSessionView extends BrowserCapabilities {
  session_id: string;
  instance_id: string;
  project_id: string;
  expires_at: string;
  projects?: BrowserProjectOption[];
}
export type BrowserPresentationConfig = PresentationConfig;
export interface QueueSorting {
  project_id: string;
  revision: number;
  mode: 'auto' | 'manual';
  writable: boolean;
  reason?: 'compatible_backup_and_rollback_readers_required' | 'reviews_unconfigured';
}
export interface QueueSortingReceipt {
  id: string;
  state: 'configured';
  revision: number;
}
export interface BrowserMessageReceipt {
  id: string;
  conversation_id: string;
  outcome: 'sent' | 'seen' | 'acknowledged' | 'unchanged';
}
export interface BrowserPresentationReceipt {
  project_id: string;
  revision: number;
  outcome: 'updated' | 'unchanged';
}
function browserSessionView(
  value: unknown,
  selector: string,
  instance: string,
  project: string,
): value is BrowserSessionView {
  return (
    record(value) &&
    keys(
      value,
      ['session_id', 'instance_id', 'project_id', 'expires_at', 'allow_writes', 'can_edit_presentation'],
      ['projects'],
    ) &&
    value.session_id === selector &&
    value.instance_id === instance &&
    value.project_id === project &&
    sessionExpiry(value.expires_at) &&
    typeof value.allow_writes === 'boolean' &&
    typeof value.can_edit_presentation === 'boolean' &&
    (!value.can_edit_presentation || value.allow_writes) &&
    (!Object.hasOwn(value, 'projects') || validBrowserProjects(value.projects))
  );
}
function validBrowserProjects(value: unknown): value is BrowserProjectOption[] {
  return (
    Array.isArray(value) &&
    value.length <= 8 &&
    value.every(
      (option) =>
        record(option) &&
        keys(option, ['id', 'handle', 'name']) &&
        id(option.id) &&
        typeof option.handle === 'string' &&
        /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/u.test(option.handle) &&
        displayName(option.name),
    ) &&
    new Set(value.map((option) => option.id)).size === value.length &&
    new Set(value.map((option) => option.handle)).size === value.length
  );
}
function copyBrowserSession(value: BrowserSessionView): BrowserSessionView {
  return { ...value, ...(value.projects ? { projects: value.projects.map((option) => ({ ...option })) } : {}) };
}
function mutationKey(value: unknown): value is string {
  return (
    typeof value === 'string' &&
    value.length > 0 &&
    value.length <= 128 &&
    value.trim() === value &&
    !/[^\x20-\x7e]/u.test(value)
  );
}

type RequestBudget = { signal: AbortSignal; expired: () => boolean; close: () => void };
function requestBudget(parents: Array<AbortSignal | undefined>, milliseconds: number): RequestBudget {
  const controller = new AbortController();
  let expired = false;
  const links = parents
    .filter((parent): parent is AbortSignal => parent !== undefined)
    .map((parent) => {
      const abort = () => controller.abort();
      if (parent.aborted) controller.abort();
      else parent.addEventListener('abort', abort, { once: true });
      return { parent, abort };
    });
  const timer = setTimeout(() => {
    expired = true;
    controller.abort();
  }, milliseconds);
  return {
    signal: controller.signal,
    expired: () => expired,
    close: () => {
      clearTimeout(timer);
      for (const link of links) link.parent.removeEventListener('abort', link.abort);
    },
  };
}

function origin(): string {
  const value = globalThis.location?.origin;
  if (!value || !/^https?:\/\//i.test(value))
    throw new ApiError('browser_origin_unavailable', 'Open the browser from the service origin.');
  return value;
}
function urlFor(path: string): string {
  const base = origin();
  const url = new URL(path, base);
  if (url.origin !== base || url.username || url.password)
    throw new ApiError('invalid_request', 'The service request is invalid.');
  return url.toString();
}
function record(value: unknown): value is Record<string, unknown> {
  return (
    typeof value === 'object' &&
    value !== null &&
    !Array.isArray(value) &&
    Object.getPrototypeOf(value) === Object.prototype
  );
}
// Response validation checks the shape a view needs, not a copy of the
// service schema. conforms() (shape.ts) checks responses with a generated Go
// shape; keys() remains for responses without one. Required fields must be
// present; fields added by a newer service are accepted.
function keys(value: Record<string, unknown>, required: string[], _optional: string[] = []): boolean {
  return required.every((key) => Object.hasOwn(value, key));
}
// Response text helpers check type and character safety only. The service
// owns field size limits; copying them here made every service limit change
// break the browser. Request-side checks use the bounded variants below.
function text(value: unknown, _max: number, empty = false): value is string {
  return (
    typeof value === 'string' &&
    (empty || value.length > 0) &&
    !/[\u0000-\u0008\u000b\u000c\u000e-\u001f\u007f]/u.test(value)
  );
}
function contentText(value: unknown, _max: number, empty = false): value is string {
  return typeof value === 'string' && (empty || value.length > 0) && !/[\uD800-\uDFFF]/u.test(value);
}
function withinBytes(value: string, max: number): boolean {
  return new TextEncoder().encode(value).byteLength <= max;
}
function boundedText(value: unknown, max: number, empty = false): value is string {
  return text(value, max, empty) && withinBytes(value, max);
}
function boundedContentText(value: unknown, max: number, empty = false): value is string {
  return contentText(value, max, empty) && withinBytes(value, max);
}
function displayName(value: unknown): value is string {
  return contentText(value, 200) && !/^\p{White_Space}|\p{White_Space}$/u.test(value);
}
function id(value: unknown): value is string {
  return typeof value === 'string' && idPattern.test(value);
}
function cursor(value: unknown, optional = false): value is string | undefined {
  return (
    (optional && value === undefined) ||
    (typeof value === 'string' &&
      value.length > 0 &&
      value.length <= 4096 &&
      value.trim() === value &&
      !/[\u0000-\u001f\u007f]/u.test(value))
  );
}
function timestamp(value: unknown): value is string {
  return (
    typeof value === 'string' &&
    value.length <= 64 &&
    /^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?(?:Z|[+-]\d\d:\d\d)$/u.test(value) &&
    Number.isFinite(Date.parse(value))
  );
}
function pageOptions(options: PageOptions = {}): URLSearchParams {
  if (
    options.limit !== undefined &&
    (!Number.isInteger(options.limit) || options.limit < 1 || options.limit > maxItems)
  )
    throw new ApiError('invalid_request', 'Choose a page limit from 1 to 100.');
  if (options.cursor !== undefined && !cursor(options.cursor))
    throw new ApiError('invalid_request', 'The page cursor is invalid.');
  const query = new URLSearchParams();
  if (options.limit !== undefined) query.set('limit', String(options.limit));
  if (options.cursor !== undefined) query.set('cursor', options.cursor);
  return query;
}
function withQuery(path: string, query: URLSearchParams): string {
  const value = query.toString();
  return value ? `${path}?${value}` : path;
}
function validPage(
  value: unknown,
  limit: number,
): value is Record<string, unknown> & { items: unknown[]; has_more: boolean; cursor?: string } {
  if (
    !record(value) ||
    !keys(value, ['items', 'has_more'], ['cursor']) ||
    !Array.isArray(value.items) ||
    value.items.length > limit ||
    typeof value.has_more !== 'boolean'
  )
    return false;
  if (
    value.cursor !== undefined &&
    (typeof value.cursor !== 'string' ||
      value.cursor.length > 4096 ||
      value.cursor.trim() !== value.cursor ||
      /[\u0000-\u001f\u007f]/u.test(value.cursor))
  )
    return false;
  return !value.has_more || (!!value.cursor && value.items.length > 0);
}
function defaultLimit(options: PageOptions): number {
  return options.limit ?? 20;
}

async function readJson(
  response: Response,
  signal: AbortSignal,
  responseMaxBytes = maxBytes,
  decode: (text: string) => unknown = JSON.parse,
): Promise<unknown> {
  const declared = response.headers.get('content-length');
  if (declared && Number.isFinite(Number(declared)) && Number(declared) > responseMaxBytes) {
    void response.body?.cancel().catch(() => {});
    throw new ApiError('response_too_large', 'The service response exceeded the supported size.', response.status);
  }
  if (
    response.headers.get('content-type')?.split(';', 1)[0].trim().toLowerCase() !== 'application/json' ||
    !response.body
  )
    throw new ApiError('invalid_response', 'The service returned an invalid response.', response.status);
  const reader = response.body.getReader();
  const chunks: Uint8Array[] = [];
  let size = 0;
  try {
    while (true) {
      if (signal.aborted) throw new DOMException('Aborted', 'AbortError');
      const { done, value } = await reader.read();
      if (done) break;
      size += value.byteLength;
      if (size > responseMaxBytes)
        throw new ApiError('response_too_large', 'The service response exceeded the supported size.', response.status);
      chunks.push(value);
    }
  } catch (error) {
    try {
      await reader.cancel();
    } catch {
      /* the response may already be aborted */
    }
    throw error;
  } finally {
    reader.releaseLock();
  }
  const bytes = new Uint8Array(size);
  let offset = 0;
  for (const chunk of chunks) {
    bytes.set(chunk, offset);
    offset += chunk.byteLength;
  }
  try {
    return decode(new TextDecoder('utf-8', { fatal: true }).decode(bytes));
  } catch {
    throw new ApiError('invalid_response', 'The service returned invalid JSON.', response.status);
  }
}
function serverError(value: unknown, status: number): ApiError {
  if (record(value) && record(value.error)) {
    const code =
      text(value.error.code, 64) && serverErrorCodes.has(value.error.code) ? value.error.code : 'service_error';
    return new ApiError(code, `The service request failed (${code}).`, status);
  }
  return new ApiError('service_error', 'The service request failed.', status);
}
async function readFailure(response: Response, signal: AbortSignal): Promise<ApiError> {
  try {
    return serverError(await readJson(response, signal), response.status);
  } catch (error) {
    if (signal.aborted) throw error;
    return error instanceof ApiError
      ? error
      : new ApiError('service_error', 'The service request failed.', response.status);
  }
}

function validProject(value: unknown, expected: string): value is Project {
  const handle = (v: unknown): v is string =>
    typeof v === 'string' && /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/u.test(v);
  const publicationAlias = /^[a-z0-9](?:[a-z0-9-]{0,62}[a-z0-9])?$/u.test(expected);
  // An authenticated address lookup may use an enabled legacy publication
  // alias. The service resolves and authorizes it; only the initial address
  // lookup can adopt its canonical ID. Opaque selectors and resumed sessions
  // remain pinned to their existing identity.
  return (
    conforms(value, 'Project') &&
    id(value.id) &&
    (value.handle === undefined || handle(value.handle)) &&
    (value.id === expected || value.handle === expected || (publicationAlias && handle(value.handle))) &&
    contentText(value.name, 200) &&
    value.github_repository_id > 0 &&
    text(value.repository, 300)
  );
}
function validWorker(value: unknown, projectId: string): value is Worker {
  return (
    conforms(value, 'Worker') &&
    (value.retired === undefined || value.retired === true) &&
    id(value.id) &&
    value.project_id === projectId &&
    displayName(value.name)
  );
}
function validSummary(value: unknown): value is JobSummary {
  return (
    conforms(value, 'JobSummary') &&
    validProgressPreview(value) &&
    id(value.id) &&
    contentText(value.title, 240) &&
    text(value.worker_id, 128, true) &&
    jobStatuses.has(value.status) &&
    value.revision > 0
  );
}
function validDelivery(value: unknown, project: string, options: DeliveryOptions): value is DeliverySnapshot {
  if (
    !conforms(value, 'DeliverySnapshot') ||
    !coordinationPage(value.workers, options.worker_limit ?? 20) ||
    !coordinationPage(value.jobs, options.job_limit ?? 50)
  )
    return false;
  const skipped =
    options.collection === 'workers' ? value.jobs : options.collection === 'jobs' ? value.workers : undefined;
  if (skipped && (skipped.items.length || skipped.has_more || skipped.cursor !== undefined)) return false;
  const seenWorkers = new Set<string>();
  for (const worker of value.workers.items) {
    if (
      !id(worker.id) ||
      seenWorkers.has(worker.id) ||
      worker.project_id !== project ||
      !displayName(worker.name) ||
      (worker.primary_job_id !== '' && !id(worker.primary_job_id)) ||
      !coordinationText(worker.pause_reason, 240, false, true) ||
      (!worker.paused && (worker.pause_reason !== '' || worker.pause_reason_truncated))
    )
      return false;
    seenWorkers.add(worker.id);
  }
  const ranks: Record<string, number> = { active: 0, blocked: 1, parked: 2 };
  const cards = options.view === 'cards';
  let previousRank = -1,
    previousJob = '';
  for (const job of value.jobs.items) {
    if (
      !id(job.id) ||
      !contentText(job.title, 240) ||
      (job.worker_id !== '' && !id(job.worker_id)) ||
      !Object.hasOwn(ranks, job.status) ||
      !positive(job.revision) ||
      (job.worker_id === '' ? job.worker_name !== '' : !displayName(job.worker_name)) ||
      !assessmentTime(job.updated_at)
    )
      return false;
    if (
      job.summary !== undefined &&
      (!validJobPublicSummary(job.summary, job.id) || job.summary.job_revision > Number(job.revision))
    )
      return false;
    const rank = ranks[job.status];
    if (rank < previousRank || (rank === previousRank && job.id <= previousJob)) return false;
    previousRank = rank;
    previousJob = job.id;
    if (!cards) {
      if (
        !contentText(job.brief_preview, 240, true) ||
        typeof job.brief_preview_truncated !== 'boolean' ||
        (job.brief_preview_truncated && !job.brief_preview) ||
        job.checklist === undefined
      )
        return false;
      const checklist = job.checklist;
      if (
        checklist !== null &&
        (!positive(checklist.revision) ||
          !positive(checklist.job_revision) ||
          Number(checklist.job_revision) > Number(job.revision) ||
          !nonnegative(checklist.total) ||
          Number(checklist.total) > 100 ||
          !nonnegative(checklist.done) ||
          Number(checklist.done) > Number(checklist.total) ||
          !assessmentTime(checklist.created_at))
      )
        return false;
    }
    const progress = job.progress;
    for (const field of ['summary', 'next', 'blocker'] as const) {
      if (!checkpointText(progress[field], 240, false) || (progress[`${field}_truncated`] && progress[field] === ''))
        return false;
    }
  }
  return true;
}
function validJobPublicSummary(value: unknown, jobId: string): value is JobPublicSummary {
  return (
    conforms(value, 'JobPublicSummary') &&
    value.job_id === jobId &&
    positive(value.job_revision) &&
    nonnegative(value.revision) &&
    contentText(value.title, 240, true) &&
    contentText(value.body, 2000, true) &&
    (value.body === '' || checkpointText(value.body, 2000, true)) &&
    ((value.title === '' && value.body === '') ||
      (value.revision > 0 &&
        value.title.trim().length > 0 &&
        !/[\p{Cc}]/u.test(value.title) &&
        value.body.trim().length > 0))
  );
}
function validProgress(value: unknown): value is JobProgress {
  if (
    !conforms(value, 'JobProgress') ||
    !checkpointText(value.summary, 8 << 10, false) ||
    !checkpointText(value.next, 8 << 10, false) ||
    !checkpointText(value.blocker, 4 << 10, false) ||
    value.evidence.length > 10 ||
    !value.evidence.every((item) => checkpointText(item, 1024, true))
  )
    return false;
  return true;
}
function validProgressPreview(value: JobSummary): boolean {
  return (
    checkpointText(value.progress_summary, 240, false) &&
    checkpointText(value.blocker, 240, false) &&
    (!value.progress_truncated || value.progress_summary !== '') &&
    (!value.blocker_truncated || value.blocker !== '')
  );
}
function validJob(value: unknown, projectId: string): value is Job {
  if (
    !conforms(value, 'Job') ||
    value.project_id !== projectId ||
    !id(value.id) ||
    !contentText(value.title, 240) ||
    !contentText(value.brief, 32768, true) ||
    !text(value.worker_id, 128, true) ||
    !jobStatuses.has(value.status) ||
    !positive(value.revision) ||
    !timestamp(value.created_at) ||
    !timestamp(value.updated_at) ||
    !validProgress(value.progress)
  )
    return false;
  if (value.blocked_by !== undefined) {
    const blockers = value.blocked_by;
    if (
      blockers.length > 20 ||
      !blockers.every(
        (blocker, index) => id(blocker) && blocker !== value.id && (index === 0 || blockers[index - 1] < blocker),
      )
    )
      return false;
  }
  const checklist = value.checklist;
  if (
    !nonnegative(checklist.revision) ||
    !validChecklistItems(checklist.remaining) ||
    checklist.remaining.some((item) => item.done) ||
    !nonnegative(checklist.completed) ||
    !nonnegative(checklist.total) ||
    checklist.total > 100 ||
    checklist.remaining.length + checklist.completed !== checklist.total ||
    (checklist.revision === 0 && checklist.total !== 0)
  )
    return false;
  if (!coordinationPage(value.notes, 5)) return false;
  const seen = new Set<string>();
  let previous: NoteSummary | undefined;
  for (const note of value.notes.items) {
    if (
      !validNoteSummary(note, projectId) ||
      note.job_id !== value.id ||
      note.status !== 'pending' ||
      seen.has(note.id) ||
      (previous &&
        (coordinationTimeKey(note.created_at) > coordinationTimeKey(previous.created_at) ||
          (coordinationTimeKey(note.created_at) === coordinationTimeKey(previous.created_at) &&
            note.id >= previous.id)))
    )
      return false;
    seen.add(note.id);
    previous = note;
  }
  return true;
}
function validProgressEntry(value: unknown, project: string, job: string): value is JobProgressEntry {
  return (
    conforms(value, 'JobProgressEntry') &&
    id(value.id) &&
    value.project_id === project &&
    value.job_id === job &&
    positive(value.job_revision) &&
    positive(value.sequence) &&
    id(value.actor_id) &&
    (value.worker_id === '' || id(value.worker_id)) &&
    assessmentTime(value.created_at) &&
    validProgress(value.progress)
  );
}
function checkpointText(value: unknown, max: number, required: boolean): value is string {
  if (!text(value, max, !required) || (required && /^\p{White_Space}*$/u.test(value))) return false;
  // JSON.parse preserves unpaired escapes, while TextEncoder would repair
  // them. Reject those code units without rejecting literal replacement text.
  for (const character of value) {
    const point = character.codePointAt(0)!;
    if (point >= 0xd800 && point <= 0xdfff) return false;
  }
  return true;
}
function validCheckpoint(value: unknown, projectId: string, jobId: string): value is Checkpoint {
  if (
    !conforms(value, 'Checkpoint') ||
    !id(value.id) ||
    value.project_id !== projectId ||
    value.job_id !== jobId ||
    value.job_revision < 1 ||
    value.sequence < 1 ||
    !id(value.actor_id) ||
    (value.worker_id !== '' && !id(value.worker_id)) ||
    !timestamp(value.created_at)
  )
    return false;
  if (
    !checkpointText(value.done, 8 << 10, true) ||
    !checkpointText(value.next, 8 << 10, true) ||
    !checkpointText(value.blocker, 4 << 10, false) ||
    value.evidence.length > 10 ||
    !value.evidence.every((item) => checkpointText(item, 1024, true))
  )
    return false;
  return true;
}

// Notes and worker coordination are independent stored facts. Individual wall
// timestamps validate structurally; revisions order their mutation histories.
function coordinationText(value: unknown, max: number, required = false, multiline = false): value is string {
  return (
    contentText(value, max, !required) &&
    !(multiline ? /[\u0000-\u0008\u000b-\u001f\u007f-\u009f]/u : /\p{Cc}/u).test(value) &&
    (!required || !/^\p{White_Space}*$/u.test(value))
  );
}
function coordinationTime(value: unknown): value is string {
  return assessmentTime(value) && /^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d{1,9})?Z$/u.test(value);
}
function coordinationTimeKey(value: string): string {
  const [seconds, fraction = ''] = value.slice(0, -1).split('.');
  return `${seconds}.${fraction.padEnd(9, '0')}`;
}
function coordinationPage(
  value: unknown,
  limit: number,
): value is Record<string, unknown> & { items: unknown[]; has_more: boolean; cursor?: string } {
  return (
    validPage(value, limit) &&
    (!value.cursor || (cursor(value.cursor) && coordinationText(value.cursor, 4096) && !/\s/u.test(value.cursor))) &&
    (value.has_more || !value.cursor)
  );
}
function coordinationQuery(options: PageOptions): URLSearchParams {
  const query = pageOptions(options);
  if (
    options.cursor !== undefined &&
    (!coordinationText(options.cursor, 4096) || !withinBytes(options.cursor, 4096) || /\s/u.test(options.cursor))
  )
    throw new ApiError('invalid_request', 'The page cursor is invalid.');
  return query;
}
function validWorkerPrimary(value: unknown, worker: string): value is WorkerPrimary {
  return (
    conforms(value, 'WorkerPrimary') &&
    value.worker_id === worker &&
    nonnegative(value.revision) &&
    (value.job_id === '' || id(value.job_id)) &&
    (value.revision !== 0 || value.job_id === '')
  );
}
function validPauseFields(value: WorkerPause): boolean {
  return coordinationText(value.reason, 1024, false, true) && (value.paused || value.reason === '');
}
function validWorkerPause(value: unknown, worker: string): value is WorkerPause {
  return (
    conforms(value, 'WorkerPause') &&
    value.worker_id === worker &&
    nonnegative(value.revision) &&
    validPauseFields(value) &&
    (value.revision !== 0 || value.paused === false)
  );
}
function validQueuePriority(value: unknown, project: string): value is ReviewQueuePrioritySettings {
  return (
    conforms(value, 'ReviewQueuePrioritySettings') &&
    value.project_id === project &&
    nonnegative(value.revision) &&
    value.priority_pulls.every(pullNumber) &&
    new Set(value.priority_pulls).size === value.priority_pulls.length
  );
}
function validPullScheduling(value: unknown, project: string, number?: number): value is PullScheduling {
  if (
    !conforms(value, 'PullScheduling') ||
    value.project_id !== project ||
    !pullNumber(value.pull_number) ||
    (number !== undefined && value.pull_number !== number) ||
    !nonnegative(value.revision) ||
    !text(value.reason, 256, true) ||
    /[\u0000-\u001f\u007f]/u.test(value.reason) ||
    (!value.paused && value.reason !== '') ||
    (value.actor_id !== undefined && !id(value.actor_id)) ||
    (value.updated_at !== undefined && !assessmentTime(value.updated_at))
  )
    return false;
  return value.revision === 0
    ? !value.paused && value.reason === '' && value.actor_id === undefined && value.updated_at === undefined
    : id(value.actor_id) && assessmentTime(value.updated_at);
}
function validReviewScheduling(value: unknown, project: string): value is ReviewScheduling {
  if (
    !conforms(value, 'ReviewScheduling') ||
    value.project_id !== project ||
    !nonnegative(value.revision) ||
    value.paused_pulls.length > 100 ||
    !value.paused_pulls.every((item) => validPullScheduling(item, project) && item.paused) ||
    new Set(value.paused_pulls.map((item) => item.pull_number)).size !== value.paused_pulls.length ||
    (value.authorizing_worker_id !== undefined && !id(value.authorizing_worker_id)) ||
    (value.updated_at !== undefined && !assessmentTime(value.updated_at)) ||
    (value.reason !== undefined && !['authorizer_unavailable', 'provider_hold'].includes(String(value.reason)))
  )
    return false;
  return value.revision === 0
    ? !value.automatic_hosted &&
        !value.automatic_cli &&
        value.authorizing_worker_id === undefined &&
        value.updated_at === undefined &&
        value.reason === undefined
    : assessmentTime(value.updated_at) &&
        (!(value.automatic_hosted || value.automatic_cli) || id(value.authorizing_worker_id)) &&
        (value.automatic_hosted || value.automatic_cli || value.reason === undefined);
}
function validNoteFields(value: NoteSummary | Note, project: string): boolean {
  return (
    id(value.id) &&
    value.project_id === project &&
    positive(value.revision) &&
    (value.worker_id === '' || id(value.worker_id)) &&
    (value.job_id === '' || id(value.job_id)) &&
    coordinationText(value.phase, 200, value.phase !== '') &&
    (value.worker_id !== '' || value.job_id !== '' || value.phase !== '') &&
    (value.kind === 'reminder' || value.kind === 'source') &&
    ['pending', 'consumed', 'dismissed'].includes(value.status) &&
    (value.revision !== 1 || value.status === 'pending') &&
    coordinationTime(value.created_at) &&
    coordinationTime(value.updated_at)
  );
}
function validNoteActor(value: NoteHistorySummary | NoteRevision): boolean {
  return (
    id(value.actor_id) &&
    (value.actor_worker_id === '' || id(value.actor_worker_id)) &&
    coordinationTime(value.recorded_at) &&
    value.recorded_at === value.updated_at
  );
}
function validNoteSummary(value: unknown, project: string, history = false): value is NoteSummary | NoteHistorySummary {
  if (
    !conforms(value, 'NoteSummary') ||
    (history && !conforms(value, 'NoteHistorySummary')) ||
    !validNoteFields(value, project) ||
    !coordinationText(value.body_preview, 240, false, true) ||
    value.body_preview === '' ||
    (history && !validNoteActor(value as NoteHistorySummary))
  )
    return false;
  const bytes = new TextEncoder().encode(value.body_preview).length;
  return value.body_truncated ? bytes >= 237 : !/^\p{White_Space}*$/u.test(value.body_preview);
}
function validNote(value: unknown, project: string, expected: string, history = false): value is Note | NoteRevision {
  return (
    conforms(value, 'Note') &&
    (!history || conforms(value, 'NoteRevision')) &&
    value.id === expected &&
    validNoteFields(value, project) &&
    coordinationText(value.body, 16 << 10, true, true) &&
    coordinationText(value.status_reason, 1024, value.status === 'dismissed', true) &&
    (value.status === 'dismissed' || value.status_reason === '') &&
    (!history || validNoteActor(value as NoteRevision))
  );
}

function validJobUpdate(value: unknown, projectId: string, jobId: string): value is JobUpdate {
  if (
    !conforms(value, 'JobUpdate') ||
    !id(value.id) ||
    value.project_id !== projectId ||
    value.job_id !== jobId ||
    !positive(value.job_revision) ||
    !positive(value.sequence) ||
    !id(value.actor_id) ||
    (value.worker_id !== '' && !id(value.worker_id)) ||
    !assessmentTime(value.created_at)
  )
    return false;
  if (
    !checkpointText(value.body, 8 << 10, true) ||
    value.evidence.length > 10 ||
    !value.evidence.every((item) => checkpointText(item, 1024, true))
  )
    return false;
  return true;
}
function validChecklistItems(value: unknown): value is ChecklistItem[] {
  if (!Array.isArray(value) || value.length > 100) return false;
  const seen = new Set<string>();
  for (const item of value) {
    if (
      !conforms(item, 'ChecklistItem') ||
      !/^[A-Za-z0-9_-]{1,128}$/u.test(item.id) ||
      seen.has(item.id) ||
      !checkpointText(item.text, 1024, true)
    )
      return false;
    seen.add(item.id);
  }
  return true;
}
function validChecklistHistoryEntry(value: unknown): value is ChecklistHistoryEntry {
  return (
    conforms(value, 'ChecklistHistoryEntry') &&
    positive(value.revision) &&
    positive(value.job_revision) &&
    id(value.actor_id) &&
    (value.worker_id === '' || id(value.worker_id)) &&
    validChecklistItems(value.items) &&
    assessmentTime(value.created_at)
  );
}
function mapText(value: unknown, max: number, prose = false): value is string {
  return (
    contentText(value, max, true) && !(prose ? /[\u0000-\u0008\u000b-\u001f\u007f-\u009f]/u : /\p{Cc}/u).test(value)
  );
}
function mapName(value: unknown, max: number): value is string {
  return mapText(value, max) && value.length > 0 && !/^\p{White_Space}|\p{White_Space}$/u.test(value);
}
// Stored HTTP link text stays readable even when browser URL parsing differs
// from the service parser. Navigation applies the stricter browser check below.
function projectMapLinkText(value: unknown): value is string {
  if (!mapText(value, 2048) || !/^https?:\/\//iu.test(value) || /\p{White_Space}/u.test(value)) return false;
  const authority = value.split(/[/?#]/u)[2];
  return !!authority && !authority.includes('@');
}
export function projectMapURL(value: unknown): value is string {
  if (!projectMapLinkText(value)) return false;
  try {
    const url = new URL(value);
    return (url.protocol === 'https:' || url.protocol === 'http:') && !!url.hostname && !url.username && !url.password;
  } catch {
    return false;
  }
}
function validMapSummary(value: unknown): value is ProjectMapSummary {
  return (
    conforms(value, 'ProjectMapSummary') &&
    id(value.id) &&
    (value.kind === 'workstream' || value.kind === 'return_point' || value.kind === 'section') &&
    mapName(value.title, 240) &&
    mapText(value.state, 240) &&
    positive(value.revision)
  );
}
function validMapEntry(value: unknown, project: string, expected: string): value is ProjectMapEntry {
  if (
    !conforms(value, 'ProjectMapEntry') ||
    value.id !== expected ||
    !id(value.id) ||
    value.project_id !== project ||
    (value.kind !== 'workstream' && value.kind !== 'return_point' && value.kind !== 'section') ||
    !mapName(value.title, 240) ||
    !mapText(value.state, 240) ||
    !positive(value.revision) ||
    !assessmentTime(value.created_at) ||
    !assessmentTime(value.updated_at) ||
    !mapText(value.description, 8192, true) ||
    !mapText(value.where, 8192, true) ||
    !mapText(value.next, 8192, true) ||
    !mapText(value.trigger, 8192, true) ||
    value.phases.length > 64 ||
    value.links.length > 12
  )
    return false;
  if (value.position !== undefined && (!nonnegative(value.position) || Number(value.position) > 1000000)) return false;
  const seen = new Set<string>();
  for (const phase of value.phases) {
    if (
      !/^[a-z][a-z0-9_-]{0,63}$/u.test(phase.id) ||
      seen.has(phase.id) ||
      !mapName(phase.name, 160) ||
      !mapText(phase.state, 240)
    )
      return false;
    seen.add(phase.id);
  }
  if (!value.links.every((link) => mapName(link.label, 120) && projectMapLinkText(link.url))) return false;
  if (
    value.kind === 'workstream'
      ? value.trigger !== ''
      : value.where !== '' ||
        value.next !== '' ||
        value.phases.length !== 0 ||
        (value.kind === 'section' && value.trigger !== '')
  )
    return false;
  return true;
}
function mapPageQuery(options: PageOptions): URLSearchParams {
  return pageOptions({ ...options, limit: options.limit ?? 25 });
}
function validMapHistory(value: unknown): value is ProjectMapHistorySummary {
  return (
    conforms(value, 'ProjectMapHistorySummary') &&
    positive(value.revision) &&
    id(value.actor_id) &&
    assessmentTime(value.created_at)
  );
}
function validWorkstreamReference(value: { workstream_id: string; workstream_title: string }): boolean {
  return value.workstream_id === ''
    ? value.workstream_title === ''
    : id(value.workstream_id) && mapName(value.workstream_title, 240);
}
function reviewEvidenceID(value: unknown): value is string {
  return typeof value === 'string' && /^review_evidence_[a-f0-9]{32}$/u.test(value);
}
// JSON.parse alone loses duplicate keys. This bounded response additionally
// checks the original tokens, including escaped aliases, before accepting it.
function assessmentJSON(raw: string): unknown {
  const value: unknown = JSON.parse(raw);
  const tokens = raw.match(/"(?:\\.|[^"\\])*"|[{}\[\]:,]|true|false|null|-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?/gu) ?? [];
  let position = 0;
  function visit(depth: number): void {
    if (depth > 32) throw new Error('Invalid assessment JSON');
    const token = tokens[position++];
    if (token === '{') {
      const names = new Set<string>();
      if (tokens[position] === '}') {
        position++;
        return;
      }
      while (true) {
        const name = JSON.parse(tokens[position++]) as string;
        if (names.has(name) || tokens[position++] !== ':') throw new Error('Invalid assessment JSON');
        names.add(name);
        visit(depth + 1);
        const next = tokens[position++];
        if (next === '}') return;
        if (next !== ',') throw new Error('Invalid assessment JSON');
      }
    }
    if (token === '[') {
      if (tokens[position] === ']') {
        position++;
        return;
      }
      while (true) {
        visit(depth + 1);
        const next = tokens[position++];
        if (next === ']') return;
        if (next !== ',') throw new Error('Invalid assessment JSON');
      }
    }
    if (token === undefined || (/^-?\d/u.test(token) && /[.eE]/u.test(token)))
      throw new Error('Invalid assessment JSON');
  }
  visit(0);
  if (position !== tokens.length) throw new Error('Invalid assessment JSON');
  return value;
}
function reviewDisplayJSON(raw: string): unknown {
  const value = assessmentJSON(raw);
  const normalize = (pull: unknown) => {
    if (!record(pull) || typeof pull.merged_at !== 'string' || !pull.merged_at.includes(',')) return;
    const normalized = pull.merged_at.replace(',', '.');
    // Go accepts a fractional comma; display the same retained instant in the
    // spelling understood by Date without changing history or other fields.
    if (timestamp(normalized)) pull.merged_at = normalized;
  };
  if (record(value)) {
    if (Array.isArray(value.items)) value.items.forEach(normalize);
    normalize(value.pull);
  }
  return value;
}
function assessmentTime(value: unknown): value is string {
  if (!timestamp(value)) return false;
  const date = value.slice(0, 10).split('-').map(Number);
  const calendar = new Date(0);
  calendar.setUTCFullYear(date[0], date[1] - 1, date[2]);
  return (
    calendar.getUTCFullYear() === date[0] &&
    calendar.getUTCMonth() === date[1] - 1 &&
    calendar.getUTCDate() === date[2] &&
    Number(value.slice(11, 13)) <= 23 &&
    Number(value.slice(14, 16)) <= 59 &&
    Number(value.slice(17, 19)) <= 59 &&
    (Date.parse(value) !== -62135596800000 || /\.\d*[1-9]\d*(?:Z|[+-])/u.test(value))
  );
}
function validAssessmentAnchor(value: unknown): boolean {
  if (!conforms(value, 'ReviewAnchor')) return false;
  const repository = value.repository.split('/');
  return (
    positive(value.repository_id) &&
    repository.length === 2 &&
    repository.every((part) => /^[A-Za-z0-9._-]{1,100}$/u.test(part) && part !== '.' && part !== '..') &&
    pullNumber(value.pull_number) &&
    nonnegative(value.parent_pull_number) &&
    value.parent_pull_number <= 2147483647 &&
    [value.candidate_sha, value.base_sha, value.parent_sha, value.merge_base_sha].every((item) =>
      /^[a-f0-9]{40}$/u.test(item),
    ) &&
    /^[a-f0-9]{64}$/u.test(value.patch_sha256) &&
    checkpointText(value.base_ref, 256, true) &&
    !/[\u0080-\u009f]/u.test(value.base_ref) &&
    assessmentTime(value.observed_at)
  );
}
function validPolicyAssessment(value: unknown, project: string, evidence: string): value is ReviewPolicyAssessment {
  if (
    !conforms(value, 'ReviewPolicyAssessment') ||
    value.project_id !== project ||
    value.evidence_id !== evidence ||
    !validAssessmentAnchor(value.anchor) ||
    value.source !== 'captured_comparison' ||
    !nonnegative(value.policy_revision) ||
    !assessmentTime(value.evaluated_at) ||
    value.channels.length > 2
  )
    return false;
  const channels = value.channels;
  if (
    !channels.every(
      (item) =>
        (!item.rounds_complete || item.rounds_configured === true) &&
        (item.channel === 'cli' || item.channel === 'hosted'),
    ) ||
    new Set(channels.map((item) => item.channel)).size !== channels.length
  )
    return false;
  const sourcePending = value.source_obligations_pending ?? 0;
  if (!nonnegative(sourcePending)) return false;
  const incoming = value.incoming_routes_pending ?? 0;
  const capacity = value.incoming_routes_capacity ?? false;
  const reason = value.reason ?? '';
  if (
    !nonnegative(incoming) ||
    (capacity && incoming !== 0) ||
    (capacity
      ? reason !== 'routed_findings_capacity'
      : incoming > 0
        ? reason !== 'routed_findings_pending'
        : sourcePending > 0
          ? reason !== 'source_obligations_pending'
          : reason !== '')
  )
    return false;
  if (value.state === 'unconfigured')
    return value.policy_revision === 0 && channels.length === 0 && incoming === 0 && !capacity;
  return (
    value.policy_revision > 0 &&
    channels.length > 0 &&
    (value.state === 'sufficient' || value.state === 'held') &&
    (sourcePending === 0 &&
      incoming === 0 &&
      !capacity &&
      channels.every((item) => item.covered && !item.pending && (!item.rounds_configured || item.rounds_complete))) ===
      (value.state === 'sufficient')
  );
}
// Validate the exact retained source/thread projection we display. Other
// assessment fields are deliberately not interpreted as merge readiness.
function validSourceThreadReadiness(value: unknown, project: string, number: number): value is ReviewSourceReadiness {
  if (
    !record(value) ||
    value.project_id !== project ||
    value.source !== 'observed_comparison' ||
    !['ready_as_observed', 'held', 'unconfigured'].includes(value.state as string) ||
    typeof value.refresh_id !== 'string' ||
    !/^review_refresh_[a-f0-9]{32}$/u.test(value.refresh_id) ||
    !nonnegative(value.configuration_revision) ||
    !assessmentTime(value.source_observed_at) ||
    !Array.isArray(value.reasons) ||
    value.reasons.length > 16 ||
    !value.reasons.every((reason) => id(reason)) ||
    new Set(value.reasons).size !== value.reasons.length ||
    !record(value.target) ||
    !record(value.review_state)
  )
    return false;
  const unassigned = value.unassigned_routes_pending ?? 0;
  if (!nonnegative(unassigned) || value.unassigned_routes_pending === null) return false;
  const t = value.target,
    r = value.review_state;
  if (
    !keys(t, [
      'repository_id',
      'repository_name',
      'pull_number',
      'head_sha',
      'base_sha',
      'base_ref',
      'parent_pull_number',
      'parent_sha',
      'observed_at',
    ]) ||
    !positive(t.repository_id) ||
    typeof t.repository_name !== 'string' ||
    !githubRepositoryURL(t.repository_name) ||
    t.pull_number !== number ||
    ![t.head_sha, t.base_sha, t.parent_sha].every((item) => typeof item === 'string' && /^[a-f0-9]{40}$/u.test(item)) ||
    !checkpointText(t.base_ref, 256, true) ||
    !nonnegative(t.parent_pull_number) ||
    t.parent_pull_number > 2147483647 ||
    !assessmentTime(t.observed_at) ||
    t.observed_at !== value.source_observed_at
  )
    return false;
  if (
    !keys(r, [
      'state',
      'reason',
      'observed_at',
      'pull_state',
      'draft',
      'mergeable',
      'merge_state_status',
      'review_decision',
      'total_threads',
      'unresolved_current',
      'unresolved_outdated',
    ]) ||
    !assessmentTime(r.observed_at) ||
    !nonnegative(r.total_threads) ||
    r.total_threads > 10000 ||
    !nonnegative(r.unresolved_current) ||
    !nonnegative(r.unresolved_outdated) ||
    r.unresolved_current > r.total_threads - r.unresolved_outdated ||
    typeof r.draft !== 'boolean'
  )
    return false;
  if (r.state === 'unproven')
    return (
      id(r.reason) &&
      r.pull_state === '' &&
      !r.draft &&
      r.mergeable === '' &&
      r.merge_state_status === '' &&
      r.review_decision === null &&
      r.total_threads === 0 &&
      r.unresolved_current === 0 &&
      r.unresolved_outdated === 0
    );
  return (
    r.state === 'complete' &&
    r.reason === '' &&
    ['OPEN', 'CLOSED', 'MERGED'].includes(r.pull_state as string) &&
    ['MERGEABLE', 'CONFLICTING', 'UNKNOWN'].includes(r.mergeable as string) &&
    ['BEHIND', 'BLOCKED', 'CLEAN', 'DIRTY', 'DRAFT', 'HAS_HOOKS', 'UNKNOWN', 'UNSTABLE'].includes(
      r.merge_state_status as string,
    ) &&
    (r.review_decision === null ||
      ['APPROVED', 'CHANGES_REQUESTED', 'REVIEW_REQUIRED'].includes(r.review_decision as string))
  );
}
const reviewOutcomes = new Set([
  'completed',
  'active',
  'prepared',
  'posting',
  'failed',
  'cancelled',
  'rate_limited',
  'uncertain',
  'unknown',
]);
const reviewAttemptStates = new Set([...reviewOutcomes, 'preparing', 'held']);
function positive(value: unknown): value is number {
  return Number.isSafeInteger(value) && Number(value) > 0;
}
function nonnegative(value: unknown): value is number {
  return Number.isSafeInteger(value) && Number(value) >= 0;
}
function pullNumber(value: unknown): value is number {
  return positive(value) && value <= 2147483647;
}
function reviewSnapshotID(value: unknown): value is string {
  return typeof value === 'string' && /^review_snapshot_[a-f0-9]{32}$/u.test(value);
}
function reviewRunID(value: unknown): value is string {
  return typeof value === 'string' && /^review_run_[a-f0-9]{32}$/u.test(value);
}
function sha(value: unknown): value is string {
  return typeof value === 'string' && (value === '' || /^[a-f0-9]{40}$/u.test(value));
}
function maybeTimestamp(value: unknown): value is string {
  return value === '' || timestamp(value);
}
function orderedTimes(start: string, finish: string): boolean {
  return !start || !finish || Date.parse(start) <= Date.parse(finish);
}
function validReviewSnapshot(value: ReviewSnapshot, project: string, expected?: string): boolean {
  return (
    value.project_id === project &&
    positive(value.revision) &&
    reviewSnapshotID(value.snapshot_id) &&
    (expected === undefined || value.snapshot_id === expected) &&
    checkpointText(value.source, 128, true) &&
    timestamp(value.observed_at) &&
    timestamp(value.recorded_at)
  );
}
function validAcceptedSeverity(value: unknown, accepted: unknown): boolean {
  if (!conforms(value, 'ReviewAcceptedSeverity')) return false;
  const counts = [value.critical, value.major, value.minor, value.trivial, value.unknown];
  return (
    counts.every(nonnegative) &&
    (!value.complete || counts.reduce<number>((total, count) => total + Number(count), 0) === accepted)
  );
}
function validCurrentFindingStatus(value: ReviewRunSummary): boolean {
  if (value.current_accepted === undefined && value.current_pending_fixes === undefined) return true;
  return (
    nonnegative(value.current_accepted) &&
    nonnegative(value.current_pending_fixes) &&
    nonnegative(value.found) &&
    value.current_accepted <= value.found &&
    value.current_pending_fixes <= value.current_accepted
  );
}
function validReviewRun(value: unknown, number?: number): value is ReviewRunSummary {
  return (
    conforms(value, 'ReviewRunSummary') &&
    validCurrentFindingStatus(value) &&
    (value.retained_undecided === undefined ||
      (nonnegative(value.retained_undecided) && nonnegative(value.found) && value.retained_undecided <= value.found)) &&
    (value.accepted_severity === undefined || validAcceptedSeverity(value.accepted_severity, value.accepted)) &&
    checkpointText(value.source, 128, true) &&
    reviewRunID(value.id) &&
    pullNumber(value.pull_number) &&
    (number === undefined || value.pull_number === number) &&
    checkpointText(value.source_run_id, 256, true) &&
    ['cli', 'hosted', 'manual', 'subagent'].includes(value.channel) &&
    sha(value.head_sha) &&
    checkpointText(value.reviewer, 128, false) &&
    checkpointText(value.scope, 128, true) &&
    value.coverage_limits.length <= 16 &&
    value.coverage_limits.every((item) => checkpointText(item, 1024, true)) &&
    reviewOutcomes.has(value.outcome) &&
    maybeTimestamp(value.started_at) &&
    maybeTimestamp(value.finished_at) &&
    orderedTimes(value.started_at, value.finished_at) &&
    (value.display_start_at === undefined ||
      (value.source === 'native-executor' &&
        (value.channel === 'cli' || value.channel === 'hosted') &&
        timestamp(value.display_start_at) &&
        orderedTimes(value.started_at, value.display_start_at) &&
        orderedTimes(value.display_start_at, value.finished_at))) &&
    (value.display_request_at === undefined ||
      (value.source === 'github-hosted-observer' &&
        value.channel === 'hosted' &&
        timestamp(value.display_request_at) &&
        orderedTimes(value.display_request_at, value.finished_at))) &&
    ((value.outcome !== 'completed' && !value.complete) || (!!value.started_at && !!value.finished_at)) &&
    nonnegative(value.found) &&
    nonnegative(value.accepted) &&
    nonnegative(value.routed) &&
    value.accepted + value.routed <= value.found &&
    nonnegative(value.fixed) &&
    value.fixed <= value.found
  );
}
function validReviewAttempt(value: unknown): value is ReviewAttemptSummary {
  return (
    conforms(value, 'ReviewAttemptSummary') &&
    checkpointText(value.source_attempt_id, 256, true) &&
    ['cli', 'hosted', 'manual', 'subagent'].includes(value.channel) &&
    sha(value.head_sha) &&
    reviewAttemptStates.has(value.state) &&
    (value.reason === undefined ||
      (['held', 'uncertain', 'rate_limited', 'failed'].includes(value.state) &&
        /^[a-z][a-z0-9_]{0,127}$/u.test(value.reason))) &&
    maybeTimestamp(value.started_at) &&
    maybeTimestamp(value.finished_at) &&
    orderedTimes(value.started_at, value.finished_at) &&
    (value.state !== 'completed' || (!!value.started_at && !!value.finished_at)) &&
    (value.duration_seconds === null || nonnegative(value.duration_seconds)) &&
    checkpointText(value.source_run_id, 256, false) &&
    checkpointText(value.trigger_id, 128, false) &&
    checkpointText(value.provider_review_id, 128, false)
  );
}
function validReviewAttemptItem(value: unknown): value is ReviewAttemptItem {
  if (!conforms(value, 'ReviewAttemptItem') || !checkpointText(value.source, 128, true)) return false;
  const { source: _source, ...attempt } = value;
  return validReviewAttempt(attempt);
}
function validObservationHealth(value: unknown): boolean {
  if (
    !conforms(value, 'ReviewPullObservationHealth') ||
    !['not_enrolled', 'unavailable', 'waiting', 'current', 'comparison_changed', 'overdue', 'retrying'].includes(
      String(value.state),
    )
  )
    return false;
  if (
    Object.hasOwn(value, 'ci_gate_ref') !== Object.hasOwn(value, 'ci_gate_state') ||
    (Object.hasOwn(value, 'ci_gate_state') &&
      !['unknown', 'pending', 'success', 'failure', 'not_required'].includes(String(value.ci_gate_state)))
  )
    return false;
  if (value.ci_gate_ref !== undefined && (!value.ci_gate_ref.trim() || value.ci_gate_ref.length > 256)) return false;
  for (const field of ['checked_at', 'last_success_at', 'next_check_at', 'ci_checked_at', 'hosted_checked_at'] as const)
    if (Object.hasOwn(value, field) && !assessmentTime(value[field])) return false;
  for (const field of ['error', 'ci_error', 'hosted_error'] as const) {
    const code = value[field];
    if (code !== undefined && !/^[A-Za-z0-9_-]{1,128}$/u.test(code)) return false;
  }
  return (
    (!['current', 'comparison_changed'].includes(String(value.state)) || typeof value.last_success_at === 'string') &&
    (value.state !== 'retrying' || typeof value.error === 'string')
  );
}
function validObserver(value: unknown): boolean {
  return (
    conforms(value, 'ReviewObserverHealth') &&
    ['running', 'unavailable', 'unconfigured'].includes(String(value.state)) &&
    (value.state === 'running' ? assessmentTime(value.started_at) : !Object.hasOwn(value, 'started_at'))
  );
}
function validReviewPull(value: unknown): value is ReviewPullSummary {
  if (!conforms(value, 'ReviewPullSummary')) return false;
  if (value.priority !== undefined && value.priority !== true) return false;
  if (value.review_size !== undefined && !validReviewSize(value.review_size, value.number)) return false;
  if (
    !pullNumber(value.number) ||
    !checkpointText(value.title, 500, true) ||
    !['open', 'merged', 'closed', 'unknown'].includes(value.state) ||
    !sha(value.head_sha) ||
    !checkpointText(value.base_ref, 256, false) ||
    !sha(value.base_sha) ||
    !['unknown', 'pending', 'success', 'failure', 'not_required'].includes(value.ci_state) ||
    !['unknown', 'mergeable', 'conflicting'].includes(value.mergeability) ||
    !nonnegative(value.run_count) ||
    !nonnegative(value.attempt_count) ||
    value.recent_runs.length > Math.min(3, value.run_count) ||
    !value.recent_runs.every((item) => validReviewRun(item, Number(value.number))) ||
    (value.run_count > 0 && value.recent_runs.length === 0) ||
    value.latest_attempts.length > Math.min(4, value.attempt_count) ||
    !value.latest_attempts.every(validReviewAttempt) ||
    (value.attempt_count > 0 && value.latest_attempts.length === 0)
  )
    return false;
  if (value.observation !== undefined && !validObservationHealth(value.observation)) return false;
  if (
    !Object.values(value.run_counts).every(nonnegative) ||
    Object.values(value.run_counts).reduce<number>((sum, count) => sum + Number(count), 0) > Number(value.run_count)
  )
    return false;
  for (const channel of ['hosted', 'cli', 'subagent', 'manual'] as const)
    if (
      value.recent_runs.filter((item) => item.channel === channel && item.outcome === 'completed').length >
      Number(value.run_counts[channel])
    )
      return false;
  if (
    value.diff !== undefined &&
    ![value.diff.files, value.diff.additions, value.diff.deletions].every(
      (count) => nonnegative(count) && count <= 2147483647,
    )
  )
    return false;
  if (value.merge_status !== undefined) {
    const states: Record<string, string> = {
      pull_state_unknown: 'unknown',
      draft: 'blocked',
      github_clean: 'ready',
      github_blocked: 'blocked',
      github_behind: 'blocked',
      github_dirty: 'blocked',
      github_draft: 'blocked',
      github_unstable: 'pending',
      github_has_hooks: 'pending',
      merge_state_unknown: 'unknown',
    };
    if (
      !Object.hasOwn(states, value.merge_status.reason) ||
      states[value.merge_status.reason] !== value.merge_status.state ||
      ['merged', 'closed'].includes(String(value.state))
    )
      return false;
    if (value.merge_status.state === 'ready' && (value.state !== 'open' || value.is_draft === true)) return false;
  }
  if (value.merged_at !== undefined && (value.state !== 'merged' || !timestamp(value.merged_at))) return false;
  if (
    value.parent_pull_number !== undefined &&
    (!pullNumber(value.parent_pull_number) || value.parent_pull_number === value.number || value.state !== 'open')
  )
    return false;
  if (
    value.parent_base_moved !== undefined &&
    (value.parent_base_moved !== true ||
      !pullNumber(value.parent_pull_number) ||
      value.parent_pull_number === value.number ||
      value.state !== 'open' ||
      !/^[a-f0-9]{40}$/u.test(value.head_sha) ||
      !/^[a-f0-9]{40}$/u.test(value.base_sha) ||
      !checkpointText(value.base_ref, 256, true))
  )
    return false;
  if (
    value.queue_position !== undefined &&
    (!nonnegative(value.queue_position) || Number(value.queue_position) > 2147483647)
  )
    return false;
  return (
    new Set(value.recent_runs.map((item) => item.id)).size === value.recent_runs.length &&
    new Set(value.latest_attempts.map((item) => item.channel)).size === value.latest_attempts.length
  );
}
function validFindingRoute(value: unknown): boolean {
  if (
    !conforms(value, 'ReviewFindingRoute') ||
    !/^review_route_[a-f0-9]{32}$/u.test(value.id) ||
    !(value.target_pull_number === 0 || pullNumber(value.target_pull_number)) ||
    !positive(value.revision) ||
    !['active', 'superseded'].includes(value.state) ||
    !['unadjudicated', 'accepted', 'rejected'].includes(value.disposition) ||
    !checkpointText(value.reason, 2048, false) ||
    !checkpointText(value.actor, 128, false) ||
    !maybeTimestamp(value.decided_at) ||
    !sha(value.fix_sha) ||
    !checkpointText(value.proof_note, 2048, false) ||
    !maybeTimestamp(value.fixed_at)
  )
    return false;
  if (value.disposition === 'unadjudicated')
    return (
      value.reason === '' &&
      value.actor === '' &&
      value.decided_at === '' &&
      value.fix_sha === '' &&
      value.proof_note === '' &&
      value.fixed_at === ''
    );
  if (!checkpointText(value.reason, 2048, true) || !id(value.actor) || !timestamp(value.decided_at)) return false;
  if (value.fix_sha === '') return value.proof_note === '' && value.fixed_at === '';
  return value.disposition === 'accepted' && checkpointText(value.proof_note, 2048, true) && timestamp(value.fixed_at);
}
function validOperationalProof(value: unknown): boolean {
  return (
    conforms(value, 'ReviewOperationalProof') &&
    /^[a-f0-9]{64}$/u.test(value.digest) &&
    checkpointText(value.note, 2048, true) &&
    id(value.actor_id) &&
    assessmentTime(value.recorded_at)
  );
}
const maxCLIFindingTitleBytes = 4 << 10;

function validReviewFinding(value: unknown, channel: ReviewRunSummary['channel']): value is ReviewFinding {
  return (
    conforms(value, 'ReviewFinding') &&
    (value.operational_proof === undefined ||
      (value.disposition === 'accepted' &&
        value.fix_sha === '' &&
        value.proof_note === '' &&
        value.resolved_at === '' &&
        validOperationalProof(value.operational_proof))) &&
    (value.display_severity === undefined ||
      ['info', 'low', 'medium', 'high', 'critical', 'unknown'].includes(value.display_severity)) &&
    (value.route === undefined || (value.disposition === 'routed' && validFindingRoute(value.route))) &&
    checkpointText(value.source_finding_id, 256, true) &&
    checkpointText(value.title, channel === 'cli' ? maxCLIFindingTitleBytes : 500, true) &&
    checkpointText(value.detail, 16 << 10, false) &&
    ['info', 'low', 'medium', 'high', 'critical', 'unknown'].includes(value.severity) &&
    ['unadjudicated', 'accepted', 'routed', 'rejected'].includes(value.disposition) &&
    checkpointText(value.decision_reason, 2048, false) &&
    checkpointText(value.actor, 128, false) &&
    maybeTimestamp(value.decided_at) &&
    sha(value.fix_sha) &&
    checkpointText(value.proof_note, 2048, false) &&
    maybeTimestamp(value.resolved_at) &&
    (value.disposition === 'accepted' ||
      (value.fix_sha === '' && value.proof_note === '' && value.resolved_at === '')) &&
    (value.resolved_at === '' || value.fix_sha !== '')
  );
}
function reviewQuery(snapshot?: string): URLSearchParams {
  if (snapshot !== undefined && !reviewSnapshotID(snapshot))
    throw new ApiError('invalid_request', 'The review snapshot identifier is invalid.');
  return new URLSearchParams(snapshot === undefined ? {} : { snapshot });
}
function validReviewPage(
  value: unknown,
  options: PageOptions,
): value is Record<string, unknown> & { items: unknown[]; has_more: boolean; cursor?: string } {
  return validPage(value, defaultLimit(options)) && (value.has_more || !value.cursor);
}
function validMessageSender(value: { origin_kind?: string; sender_worker_id?: string }): boolean {
  return Object.hasOwn(value, 'origin_kind')
    ? value.origin_kind === 'controller' && value.sender_worker_id === ''
    : id(value.sender_worker_id);
}
// Opt in only to the current project's incoming-message read surfaces. Shared
// connection headers, writes, public reads and project metadata keep their wire.
export function inboxOriginReadPath(path: string, projectRoot: string): boolean {
  const pathname = path.split('?', 1)[0];
  if (!pathname.startsWith(`${projectRoot}/`)) return false;
  return /^\/(?:inbox\/[A-Za-z0-9_-]+(?:\/snapshot)?|messages\/[A-Za-z0-9_-]+(?:\/delivery)?|conversations\/[A-Za-z0-9_-]+|message-events(?:\/stream)?)$/u.test(
    pathname.slice(projectRoot.length),
  );
}
function validInboxItem(value: unknown, worker: string): value is InboxItem {
  return (
    conforms(value, 'InboxItem') &&
    id(value.id) &&
    id(value.conversation_id) &&
    validMessageSender(value) &&
    value.recipient_worker_id === worker &&
    contentText(value.preview, 1024, true) &&
    [...value.preview].length <= 160 &&
    (!value.acknowledged || value.seen) &&
    timestamp(value.created_at)
  );
}
function validMessage(value: unknown, conversation: string): value is Message {
  return (
    conforms(value, 'Message') &&
    id(value.id) &&
    value.conversation_id === conversation &&
    validMessageSender(value) &&
    id(value.recipient_worker_id) &&
    (value.origin_kind === 'controller'
      ? !Object.hasOwn(value, 'reply_to_message_id')
      : value.reply_to_message_id === undefined || id(value.reply_to_message_id)) &&
    contentText(value.body, 16384) &&
    timestamp(value.created_at)
  );
}
function validEvent(value: unknown, project: string, worker: string): value is MessageEvent {
  if (
    !conforms(value, 'MessageEvent') ||
    value.sequence < 1 ||
    value.project_id !== project ||
    !id(value.resource_id) ||
    value.revision < 1 ||
    !id(value.actor_id) ||
    !timestamp(value.created_at) ||
    !record(value.payload)
  )
    return false;
  if (value.type === 'message.sent')
    return (
      keys(value.payload, ['conversation_id', 'recipient_worker_id', 'sender_worker_id'], ['origin_kind']) &&
      id(value.payload.conversation_id) &&
      value.payload.recipient_worker_id === worker &&
      validMessageSender(value.payload)
    );
  if (value.type === 'message.seen' || value.type === 'message.acknowledged')
    return (
      keys(value.payload, ['conversation_id', 'recipient_worker_id'], ['origin_kind']) &&
      (!Object.hasOwn(value.payload, 'origin_kind') || value.payload.origin_kind === 'controller') &&
      id(value.payload.conversation_id) &&
      value.payload.recipient_worker_id === worker
    );
  return false;
}
export function validateMessageEventPage(
  value: unknown,
  project: string,
  worker: string,
  limit: number,
): value is MessageEventPage {
  if (
    !record(value) ||
    !keys(value, ['items', 'cursor', 'has_more', 'timed_out']) ||
    !Array.isArray(value.items) ||
    value.items.length > limit ||
    !cursor(value.cursor) ||
    typeof value.has_more !== 'boolean' ||
    typeof value.timed_out !== 'boolean' ||
    (value.has_more && value.items.length === 0) ||
    (value.timed_out && (value.items.length > 0 || value.has_more))
  )
    return false;
  let previous = 0;
  for (const event of value.items) {
    if (!validEvent(event, project, worker) || event.sequence <= previous) return false;
    previous = event.sequence;
  }
  return true;
}

export class Api {
  private boundProjectId: string;
  get projectId(): string {
    return this.boundProjectId;
  }
  private token: string;
  private readonly session = new AbortController();
  private closed = false;
  private verifiedInstanceId?: string;
  private activeWatch?: AbortController;
  private activeMetadataWatch?: AbortController;
  private browserSessionID?: string;
  private pendingBrowserSessionID?: string;
  private expectedInstanceID?: string;
  private capabilities: BrowserCapabilities = { allow_writes: false, can_edit_presentation: false };
  private renewal?: Promise<BrowserSessionView>;
  private switching = false;
  private currentSession?: BrowserSessionView;
  private readonly streamConnections = new Set<AbortController>();

  constructor(token: string, projectId: string) {
    if (!text(token, 4096) || !id(projectId))
      throw new ApiError('invalid_binding', 'Select a valid project and credential.');
    this.token = token;
    this.boundProjectId = projectId;
  }
  get instanceId(): string | undefined {
    return this.verifiedInstanceId;
  }
  get browserSession(): BrowserSessionView | undefined {
    return this.currentSession && copyBrowserSession(this.currentSession);
  }
  get browserCapabilities(): BrowserCapabilities {
    return { ...this.capabilities };
  }

  static resume(projectID: string, sessionID: string, expectedInstanceID: string): Api {
    if (!sessionIdentity(projectID) || !sessionSelector(sessionID) || !sessionIdentity(expectedInstanceID))
      throw new ApiError('invalid_binding', 'The saved project session is invalid.');
    // The public nonce satisfies constructor admission but is never sent as a
    // bearer credential: the factory switches mode synchronously before return.
    const api = new Api(sessionID, projectID);
    api.token = '';
    api.browserSessionID = sessionID;
    api.expectedInstanceID = expectedInstanceID;
    return api;
  }

  close(): void {
    if (this.closed) return;
    this.closed = true;
    this.verifiedInstanceId = undefined;
    this.capabilities = { allow_writes: false, can_edit_presentation: false };
    this.currentSession = undefined;
    this.token = '';
    this.session.abort();
    this.activeWatch?.abort();
    this.activeMetadataWatch?.abort();
  }

  async connect(signal?: AbortSignal): Promise<Project> {
    this.ensureOpen();
    const budget = requestBudget([signal, this.session.signal], 5000);
    this.verifiedInstanceId = undefined;
    this.capabilities = { allow_writes: false, can_edit_presentation: false };
    this.currentSession = undefined;
    try {
      const value = await this.getJson('/api/v1/instance', this.expectedInstanceID, budget.signal);
      if (!record(value) || !keys(value, ['instance_id']) || !id(value.instance_id))
        throw new ApiError('invalid_response', 'The service returned an invalid instance identity.');
      if (this.expectedInstanceID && value.instance_id !== this.expectedInstanceID)
        throw new ApiError('instance_mismatch', 'The service identity differs from this saved project session.', 409);
      const project = await this.getJson(this.projectRoute(''), value.instance_id, budget.signal);
      if (
        !validProject(project, this.projectId) ||
        (this.browserSessionID !== undefined && project.id !== this.projectId)
      )
        throw new ApiError('invalid_response', 'The service returned a project outside this binding.');
      this.boundProjectId = project.id;
      let capabilities: BrowserCapabilities = { allow_writes: false, can_edit_presentation: false };
      let session: BrowserSessionView | undefined;
      if (this.browserSessionID) {
        const current = await this.getJson(
          this.projectRoute('browser-session'),
          value.instance_id,
          budget.signal,
          undefined,
          16384,
          assessmentJSON,
        );
        if (!browserSessionView(current, this.browserSessionID, value.instance_id, this.projectId))
          throw new ApiError('invalid_response', 'The service returned an invalid browser session.');
        capabilities = { allow_writes: current.allow_writes, can_edit_presentation: current.can_edit_presentation };
        session = current;
      }
      if (budget.signal.aborted) throw new ApiError('cancelled', 'The browser connection was cancelled.');
      this.verifiedInstanceId = value.instance_id;
      this.capabilities = capabilities;
      this.currentSession = session;
      return project;
    } catch (error) {
      throw this.transportError(error, budget.expired(), budget.signal);
    } finally {
      budget.close();
    }
  }

  async startBrowserSession(signal?: AbortSignal, projectSwitching = false): Promise<BrowserSessionView> {
    this.ensureOpen();
    if (!this.verifiedInstanceId || !this.token || this.browserSessionID || this.pendingBrowserSessionID)
      throw new ApiError('not_connected', 'Verify the project credential before starting a browser session.');
    const selector = newSessionID();
    const instance = this.verifiedInstanceId;
    const budget = requestBudget([signal, this.session.signal], 5000);
    // Keep the selector for best-effort cleanup even if the POST response is lost.
    this.pendingBrowserSessionID = selector;
    this.expectedInstanceID = instance;
    try {
      const headers = new Headers({
        Authorization: `Bearer ${this.token}`,
        Accept: 'application/json',
        'Content-Type': 'application/json',
        'X-FC-Instance': instance,
      });
      const response = await fetch(urlFor(this.projectRoute('browser-session')), {
        method: 'POST',
        headers,
        body: JSON.stringify({ session_id: selector, ...(projectSwitching ? { project_switching: true } : {}) }),
        redirect: 'error',
        credentials: 'same-origin',
        cache: 'no-store',
        signal: budget.signal,
      });
      if (!response.ok) throw await readFailure(response, budget.signal);
      const value = await readJson(response, budget.signal, maxBytes, assessmentJSON);
      if (!browserSessionView(value, selector, instance, this.projectId))
        throw new ApiError('invalid_response', 'The service returned an invalid browser session.');
      if (budget.signal.aborted) throw new ApiError('cancelled', 'The browser connection was cancelled.');
      this.browserSessionID = selector;
      this.pendingBrowserSessionID = undefined;
      this.token = '';
      this.capabilities = { allow_writes: value.allow_writes, can_edit_presentation: value.can_edit_presentation };
      this.currentSession = copyBrowserSession(value);
      return copyBrowserSession(value);
    } catch (error) {
      throw this.transportError(error, budget.expired(), budget.signal);
    } finally {
      budget.close();
    }
  }

  // Issuing a target cookie never replaces this source binding. The caller
  // retains its fresh selector even after a lost response, then verifies the
  // cookie with Api.resume before handing off routes or removing the source.
  async switchBrowserSession(projectID: string, sessionID: string, signal?: AbortSignal): Promise<BrowserSessionView> {
    this.ensureOpen();
    if (!this.browserSessionID || !this.verifiedInstanceId)
      throw new ApiError('not_connected', 'Verify the browser session before switching projects.');
    if (
      !sessionSelector(sessionID) ||
      sessionID === this.browserSessionID ||
      projectID === this.projectId ||
      !this.currentSession?.projects?.some((option) => option.id === projectID)
    )
      throw new ApiError('invalid_request', 'Select a project from this connection.');
    if (this.switching) throw new ApiError('invalid_request', 'A project switch is already in progress.');
    this.switching = true;
    const instance = this.verifiedInstanceId;
    const budget = requestBudget([signal, this.session.signal], 5000);
    let dispatched = false,
      knownRefusal = false;
    try {
      const headers = this.headers(instance);
      headers.set('Content-Type', 'application/json');
      if (budget.signal.aborted) throw new DOMException('Aborted', 'AbortError');
      dispatched = true;
      const response = await fetch(urlFor(this.projectRoute('browser-session/switch')), {
        method: 'POST',
        headers,
        body: JSON.stringify({ project_id: projectID, session_id: sessionID }),
        redirect: 'error',
        credentials: 'same-origin',
        cache: 'no-store',
        signal: budget.signal,
      });
      knownRefusal = !response.ok && response.status < 500;
      if (!response.ok) throw await readFailure(response, budget.signal);
      const value = await readJson(response, budget.signal, maxBytes, assessmentJSON);
      if (!browserSessionView(value, sessionID, instance, projectID))
        throw new ApiError('invalid_response', 'The service returned an invalid browser session.');
      if (budget.signal.aborted || this.closed) throw new DOMException('Aborted', 'AbortError');
      return value;
    } catch (error) {
      const failure = this.transportError(error, budget.expired(), budget.signal);
      throw new ApiError(failure.code, failure.message, failure.status, dispatched && !knownRefusal);
    } finally {
      budget.close();
      this.switching = false;
    }
  }

  async endBrowserSession(signal?: AbortSignal): Promise<void> {
    const selector = this.browserSessionID ?? this.pendingBrowserSessionID;
    if (!selector) return;
    const budget = requestBudget([signal], 5000);
    try {
      const headers = new Headers({
        Accept: 'application/json',
        'Content-Type': 'application/json',
        'X-FC-Browser-Session': selector,
      });
      if (this.expectedInstanceID) headers.set('X-FC-Instance', this.expectedInstanceID);
      const response = await fetch(urlFor(this.projectRoute('browser-session')), {
        method: 'DELETE',
        headers,
        body: '{}',
        redirect: 'error',
        credentials: 'same-origin',
        cache: 'no-store',
        signal: budget.signal,
      });
      if (!response.ok) throw await readFailure(response, budget.signal);
      const value = await readJson(response, budget.signal, maxBytes);
      if (
        !record(value) ||
        !keys(value, ['session_id', 'logged_out']) ||
        value.session_id !== selector ||
        value.logged_out !== true
      )
        throw new ApiError('invalid_response', 'The service returned an invalid logout response.');
      this.capabilities = { allow_writes: false, can_edit_presentation: false };
      this.currentSession = undefined;
    } catch (error) {
      throw this.transportError(error, budget.expired(), budget.signal);
    } finally {
      budget.close();
    }
  }

  renewBrowserSession(signal?: AbortSignal): Promise<BrowserSessionView> {
    if (this.closed) return Promise.reject(new ApiError('cancelled', 'This service session is closed.'));
    if (!this.browserSessionID || !this.verifiedInstanceId)
      return Promise.reject(new ApiError('not_connected', 'Verify the browser session before renewing it.'));
    if (this.renewal) return this.renewal;
    const pending = this.renewSession(signal).finally(() => {
      if (this.renewal === pending) this.renewal = undefined;
    });
    this.renewal = pending;
    return pending;
  }

  private async renewSession(signal?: AbortSignal): Promise<BrowserSessionView> {
    const selector = this.browserSessionID!,
      instance = this.verifiedInstanceId!;
    const budget = requestBudget([signal, this.session.signal], 5000);
    let dispatched = false,
      knownRefusal = false;
    try {
      const headers = this.headers(instance);
      headers.set('Content-Type', 'application/json');
      if (budget.signal.aborted) throw new DOMException('Aborted', 'AbortError');
      dispatched = true;
      const response = await fetch(urlFor(this.projectRoute('browser-session/renew')), {
        method: 'POST',
        headers,
        body: '{}',
        redirect: 'error',
        credentials: 'same-origin',
        cache: 'no-store',
        signal: budget.signal,
      });
      knownRefusal = !response.ok && response.status < 500;
      if (!response.ok) throw await readFailure(response, budget.signal);
      const value = await readJson(response, budget.signal, maxBytes, assessmentJSON);
      if (!browserSessionView(value, selector, instance, this.projectId))
        throw new ApiError('invalid_response', 'The service returned an invalid browser session.');
      if (budget.signal.aborted || this.closed) throw new DOMException('Aborted', 'AbortError');
      this.capabilities = { allow_writes: value.allow_writes, can_edit_presentation: value.can_edit_presentation };
      this.currentSession = copyBrowserSession(value);
      // Replace transport connections, not watch lifetimes. Their processed
      // cursors survive, so renewal does not resnapshot or expand archives.
      this.retireStreamConnections();
      return copyBrowserSession(value);
    } catch (error) {
      // Set-Cookie can succeed before its response body is lost. Reopen using
      // the actual cookie instead of trusting an old connection's expiry.
      if (dispatched && !knownRefusal) this.retireStreamConnections();
      throw this.transportError(error, budget.expired(), budget.signal);
    } finally {
      budget.close();
    }
  }

  private retireStreamConnections(): void {
    const reason = new ApiError('stream_retired', 'The event connection was replaced.');
    for (const connection of this.streamConnections) connection.abort(reason);
  }

  async sendMessage(
    worker: string,
    recipient: string,
    body: string,
    replyTo: string,
    key: string,
    signal?: AbortSignal,
  ): Promise<BrowserMessageReceipt & { outcome: 'sent' }> {
    if (
      !id(worker) ||
      !id(recipient) ||
      !boundedContentText(body, 16 << 10) ||
      body.trim() === '' ||
      (replyTo !== '' && !id(replyTo)) ||
      !mutationKey(key)
    )
      throw new ApiError(
        'invalid_request',
        'Use a selected worker, recipient, bounded message and original action key.',
      );
    return this.browserMutation(
      this.projectRoute('messages'),
      'POST',
      worker,
      key,
      { recipient_worker_id: recipient, body, reply_to_message_id: replyTo },
      201,
      (value): value is BrowserMessageReceipt & { outcome: 'sent' } =>
        record(value) &&
        keys(value, ['id', 'conversation_id', 'outcome']) &&
        id(value.id) &&
        id(value.conversation_id) &&
        value.outcome === 'sent',
      signal,
    );
  }
  async markMessageSeen(
    worker: string,
    messageId: string,
    key: string,
    signal?: AbortSignal,
  ): Promise<BrowserMessageReceipt> {
    return this.messageTransition(worker, messageId, key, false, signal);
  }
  async acknowledgeMessage(
    worker: string,
    messageId: string,
    key: string,
    signal?: AbortSignal,
  ): Promise<BrowserMessageReceipt> {
    return this.messageTransition(worker, messageId, key, true, signal);
  }
  private async messageTransition(
    worker: string,
    messageId: string,
    key: string,
    acknowledge: boolean,
    signal?: AbortSignal,
  ): Promise<BrowserMessageReceipt> {
    if (!id(worker) || !id(messageId) || !mutationKey(key))
      throw new ApiError('invalid_request', 'Use the selected recipient, message and original action key.');
    return this.browserMutation(
      this.projectRoute(`messages/${encodeURIComponent(messageId)}/${acknowledge ? 'ack' : 'seen'}`),
      'POST',
      worker,
      key,
      {},
      200,
      (value): value is BrowserMessageReceipt =>
        record(value) &&
        keys(value, ['id', 'conversation_id', 'outcome']) &&
        value.id === messageId &&
        id(value.conversation_id) &&
        (value.outcome === 'unchanged' || value.outcome === (acknowledge ? 'acknowledged' : 'seen')),
      signal,
    );
  }
  async replacePresentation(
    worker: string,
    config: BrowserPresentationConfig,
    expectedRevision: number,
    key: string,
    signal?: AbortSignal,
  ): Promise<BrowserPresentationReceipt> {
    if (
      !id(worker) ||
      !validPresentationConfig(config) ||
      !Number.isSafeInteger(expectedRevision) ||
      expectedRevision < 0 ||
      expectedRevision >= Number.MAX_SAFE_INTEGER ||
      !mutationKey(key)
    )
      throw new ApiError(
        'invalid_request',
        'Use a validated presentation, observed revision, selected worker and original action key.',
      );
    return this.browserMutation(
      this.projectRoute('presentation'),
      'PUT',
      worker,
      key,
      { expected_revision: expectedRevision, presentation: config },
      200,
      (value): value is BrowserPresentationReceipt =>
        record(value) &&
        keys(value, ['project_id', 'revision', 'outcome']) &&
        value.project_id === this.projectId &&
        ((value.outcome === 'updated' && value.revision === expectedRevision + 1) ||
          (value.outcome === 'unchanged' && value.revision === expectedRevision)),
      signal,
      true,
    );
  }
  async queueSorting(signal?: AbortSignal): Promise<QueueSorting> {
    const value = await this.finiteGet(this.projectRoute('reviews/queue-sorting'), signal);
    if (
      !record(value) ||
      !keys(value, ['project_id', 'revision', 'mode', 'writable'], ['reason']) ||
      typeof value.writable !== 'boolean' ||
      value.project_id !== this.projectId ||
      !Number.isSafeInteger(value.revision) ||
      (value.mode !== 'auto' && value.mode !== 'manual')
    )
      throw new ApiError('invalid_response', 'Invalid queue sorting settings.');
    const unconfigured = value.reason === 'reviews_unconfigured';
    if (
      unconfigured
        ? value.revision !== 0 || value.writable || value.mode !== 'auto'
        : Number(value.revision) < 1 ||
          (value.writable
            ? value.reason !== undefined
            : value.reason !== 'compatible_backup_and_rollback_readers_required')
    )
      throw new ApiError('invalid_response', 'Invalid queue sorting settings.');
    return value as unknown as QueueSorting;
  }
  async setQueueSorting(
    worker: string,
    revision: number,
    mode: 'auto' | 'manual',
    key: string,
    signal?: AbortSignal,
  ): Promise<QueueSortingReceipt> {
    if (
      !id(worker) ||
      !Number.isSafeInteger(revision) ||
      revision < 1 ||
      revision >= Number.MAX_SAFE_INTEGER ||
      !['auto', 'manual'].includes(mode) ||
      !mutationKey(key)
    )
      throw new ApiError('invalid_request', 'Use the current queue sorting revision and selected worker.');
    return this.browserMutation(
      this.projectRoute('reviews/queue-sorting'),
      'POST',
      worker,
      key,
      { expected_revision: revision, mode },
      200,
      (value): value is QueueSortingReceipt =>
        record(value) &&
        keys(value, ['id', 'state', 'revision']) &&
        value.id === this.projectId &&
        value.state === 'configured' &&
        value.revision === revision + 1,
      signal,
    );
  }
  async reviewQueuePriority(signal?: AbortSignal): Promise<ReviewQueuePrioritySettings> {
    const value = await this.finiteGet(
      this.projectRoute('reviews/queue-priority'),
      signal,
      undefined,
      maxBytes,
      assessmentJSON,
    );
    if (!validQueuePriority(value, this.projectId))
      throw new ApiError('invalid_response', 'The service returned invalid queue priority settings.');
    return value;
  }
  async setReviewQueuePriority(
    revision: number,
    numbers: number[],
    priority: boolean,
    key: string,
    signal?: AbortSignal,
  ): Promise<ReviewQueuePrioritySettings> {
    if (
      !nonnegative(revision) ||
      revision >= Number.MAX_SAFE_INTEGER ||
      !Array.isArray(numbers) ||
      numbers.length === 0 ||
      numbers.length > 100 ||
      !numbers.every((number, index) => pullNumber(number) && (index === 0 || numbers[index - 1] < number)) ||
      typeof priority !== 'boolean' ||
      !mutationKey(key)
    )
      throw new ApiError('invalid_request', 'Use the current priority revision and sorted PR numbers.');
    return this.browserMutation(
      this.projectRoute('reviews/queue-priority'),
      'POST',
      '',
      key,
      { expected_revision: revision, pull_numbers: numbers, priority },
      200,
      (value): value is ReviewQueuePrioritySettings =>
        validQueuePriority(value, this.projectId) &&
        (value.revision === revision || value.revision === revision + 1) &&
        numbers.every((number) => value.priority_pulls.includes(number) === priority),
      signal,
    );
  }
  async reviewScheduling(signal?: AbortSignal): Promise<ReviewScheduling> {
    const value = await this.finiteGet(
      this.projectRoute('reviews/scheduling'),
      signal,
      undefined,
      64 << 10,
      assessmentJSON,
    );
    if (!validReviewScheduling(value, this.projectId))
      throw new ApiError('invalid_response', 'The service returned invalid review scheduling.');
    return value;
  }
  async pullScheduling(number: number, signal?: AbortSignal): Promise<PullScheduling> {
    if (!pullNumber(number)) throw new ApiError('invalid_request', 'Select a valid PR.');
    const value = await this.finiteGet(
      this.projectRoute(`reviews/pulls/${number}/scheduling`),
      signal,
      undefined,
      4096,
      assessmentJSON,
    );
    if (!validPullScheduling(value, this.projectId, number))
      throw new ApiError('invalid_response', 'The service returned invalid PR scheduling.');
    return value;
  }
  async configureReviewScheduling(
    worker: string,
    automatic: boolean,
    revision: number,
    key: string,
    signal?: AbortSignal,
  ): Promise<SchedulingReceipt> {
    if (
      typeof automatic !== 'boolean' ||
      (automatic && !id(worker)) ||
      (worker !== '' && !id(worker)) ||
      !nonnegative(revision) ||
      revision >= Number.MAX_SAFE_INTEGER ||
      !mutationKey(key)
    )
      throw new ApiError(
        'invalid_request',
        'Select an active authorizing worker and current settings before enabling automatic Hosted reviews.',
      );
    return this.browserMutation(
      this.projectRoute('reviews/scheduling'),
      'POST',
      worker,
      key,
      { expected_revision: revision, automatic_hosted: automatic },
      200,
      (v): v is SchedulingReceipt =>
        record(v) &&
        keys(v, ['id', 'state', 'revision']) &&
        v.id === this.projectId &&
        v.state === 'scheduling_configured' &&
        v.revision === revision + 1,
      signal,
    );
  }
  async configurePullScheduling(
    number: number,
    paused: boolean,
    reason: string,
    revision: number,
    key: string,
    signal?: AbortSignal,
  ): Promise<SchedulingReceipt> {
    if (
      !pullNumber(number) ||
      typeof paused !== 'boolean' ||
      !boundedText(reason, 256, true) ||
      /[\u0000-\u001f\u007f]/u.test(reason) ||
      !nonnegative(revision) ||
      revision >= Number.MAX_SAFE_INTEGER ||
      !mutationKey(key)
    )
      throw new ApiError('invalid_request', 'Use a current PR revision and a short pause reason.');
    return this.browserMutation(
      this.projectRoute(`reviews/pulls/${number}/scheduling`),
      'POST',
      '',
      key,
      { expected_revision: revision, paused, ...(paused && reason ? { reason } : {}) },
      200,
      (v): v is SchedulingReceipt =>
        record(v) &&
        keys(v, ['id', 'state', 'revision']) &&
        v.id === String(number) &&
        v.state === 'pull_scheduling_updated' &&
        v.revision === revision + 1,
      signal,
    );
  }

  private async browserMutation<T>(
    path: string,
    method: 'POST' | 'PUT',
    worker: string,
    key: string,
    body: unknown,
    expectedStatus: number,
    validate: (value: unknown) => value is T,
    signal?: AbortSignal,
    presentation = false,
  ): Promise<T> {
    this.ensureOpen();
    if (!this.browserSessionID || !this.verifiedInstanceId)
      throw new ApiError('not_connected', 'Verify the browser session before changing this project.');
    if (!this.capabilities.allow_writes || (presentation && !this.capabilities.can_edit_presentation))
      throw new ApiError('forbidden', 'This browser session does not permit this action.', 403);
    const budget = requestBudget([signal, this.session.signal], 5000);
    let dispatched = false,
      knownRefusal = false;
    try {
      const url = urlFor(path),
        headers = this.headers(this.verifiedInstanceId, worker);
      headers.set('Idempotency-Key', key);
      headers.set('Content-Type', 'application/json');
      const encoded = JSON.stringify(body);
      if (budget.signal.aborted) throw new DOMException('Aborted', 'AbortError');
      // Once Fetch is invoked, cancellation or transport failure cannot prove
      // that the transaction was unsent. Recovery keeps this exact body/key.
      dispatched = true;
      const response = await fetch(url, {
        method,
        headers,
        body: encoded,
        redirect: 'error',
        credentials: 'same-origin',
        cache: 'no-store',
        signal: budget.signal,
      });
      if (response.status !== expectedStatus) {
        if (response.status < 400 || response.status >= 600) {
          void response.body?.cancel().catch(() => {});
          throw new ApiError('invalid_response', 'The action returned an unexpected response.', response.status);
        }
        const value = await readJson(response, budget.signal, maxBytes, assessmentJSON);
        if (
          !record(value) ||
          !keys(value, ['error', 'request_id']) ||
          !id(value.request_id) ||
          !record(value.error) ||
          !keys(value.error, ['code', 'message'], ['details']) ||
          !text(value.error.code, 64) ||
          !text(value.error.message, 512)
        )
          throw new ApiError('invalid_response', 'The action returned an invalid refusal.', response.status);
        knownRefusal =
          response.status < 500 && !(record(value.error.details) && value.error.details.outcome_unknown === true);
        throw serverError(value, response.status);
      }
      const value = await readJson(response, budget.signal, maxBytes, assessmentJSON);
      if (budget.signal.aborted) throw new DOMException('Aborted', 'AbortError');
      if (!validate(value))
        throw new ApiError('invalid_response', 'The action result could not be verified.', response.status);
      return value;
    } catch (error) {
      const failure = this.transportError(error, budget.expired(), budget.signal);
      throw new ApiError(failure.code, failure.message, failure.status, dispatched && !knownRefusal);
    } finally {
      budget.close();
    }
  }

  async backupHealth(signal?: AbortSignal): Promise<BackupHealth> {
    const value = await this.finiteGet(this.projectRoute('backup-health'), signal, undefined, 16384, assessmentJSON);
    if (!validBackupHealth(value)) throw new ApiError('invalid_response', 'Backup status is unavailable.');
    return value;
  }

  async workers(options: WorkerOptions = {}, signal?: AbortSignal): Promise<Page<Worker>> {
    if (options.include_retired !== undefined && typeof options.include_retired !== 'boolean')
      throw new ApiError('invalid_request', 'The worker filter is invalid.');
    const query = pageOptions(options);
    if (options.include_retired) query.set('include_retired', 'true');
    const value = await this.finiteGet(withQuery(this.projectRoute('workers'), query), signal);
    if (
      !validPage(value, defaultLimit(options)) ||
      !value.items.every((item) => validWorker(item, this.projectId) && (options.include_retired || !item.retired))
    )
      throw new ApiError('invalid_response', 'The service returned an invalid worker page.');
    return value as Page<Worker>;
  }
  async worker(workerId: string, signal?: AbortSignal): Promise<Worker> {
    if (!id(workerId)) throw new ApiError('invalid_request', 'The worker identifier is invalid.');
    const value = await this.finiteGet(
      this.projectRoute(`workers/${encodeURIComponent(workerId)}`),
      signal,
      undefined,
      4096,
      assessmentJSON,
    );
    if (!validWorker(value, this.projectId) || value.id !== workerId)
      throw new ApiError('invalid_response', 'The service returned an invalid worker.');
    return value;
  }
  async renameWorker(
    workerId: string,
    actingWorker: string,
    expectedName: string,
    name: string,
    key: string,
    signal?: AbortSignal,
  ): Promise<Pick<Worker, 'id' | 'name'>> {
    if (
      !id(workerId) ||
      (actingWorker !== '' && !id(actingWorker)) ||
      !displayName(expectedName) ||
      !displayName(name) ||
      !mutationKey(key)
    )
      throw new ApiError('invalid_request', 'Enter a worker name of up to 200 UTF-8 bytes.');
    return this.browserMutation(
      this.projectRoute(`workers/${encodeURIComponent(workerId)}/rename`),
      'POST',
      actingWorker,
      key,
      { expected_name: expectedName, name },
      200,
      (value): value is Pick<Worker, 'id' | 'name'> =>
        record(value) && keys(value, ['id', 'name']) && value.id === workerId && value.name === name,
      signal,
      true,
    );
  }
  async workerRetirement(workerId: string, signal?: AbortSignal): Promise<WorkerRetirement> {
    if (!id(workerId)) throw new ApiError('invalid_request', 'The worker identifier is invalid.');
    const value = await this.finiteGet(
      this.projectRoute(`workers/${encodeURIComponent(workerId)}/retirement`),
      signal,
      undefined,
      16384,
      assessmentJSON,
    );
    if (!conforms(value, 'WorkerRetirement') || value.worker_id !== workerId)
      throw new ApiError('invalid_response', 'The service returned an invalid retirement preview.');
    for (const group of Object.values(value.blockers)) {
      if (
        group.count < 0 ||
        group.ids.length !== Math.min(group.count, 20) ||
        !group.ids.every(id) ||
        new Set(group.ids).size !== group.ids.length
      )
        throw new ApiError('invalid_response', 'The service returned invalid retirement blockers.');
    }
    const blockers = value.blockers;
    if (value.can_retire !== (!value.retired && Object.values(blockers).every((group) => group.count === 0)))
      throw new ApiError('invalid_response', 'The retirement preview is inconsistent.');
    return value;
  }
  async retireWorker(
    workerId: string,
    actingWorker: string,
    key: string,
    signal?: AbortSignal,
  ): Promise<WorkerRetirementReceipt> {
    if (!id(workerId) || (actingWorker !== '' && !id(actingWorker)) || !mutationKey(key))
      throw new ApiError('invalid_request', 'Use a worker and original retirement action key.');
    return this.browserMutation(
      this.projectRoute(`workers/${encodeURIComponent(workerId)}/retire`),
      'POST',
      actingWorker,
      key,
      {},
      200,
      (value): value is WorkerRetirementReceipt =>
        record(value) &&
        keys(value, ['id', 'revision', 'outcome']) &&
        value.id === workerId &&
        value.revision === 2 &&
        (value.outcome === 'retired' || value.outcome === 'unchanged'),
      signal,
    );
  }
  async acknowledgeWorkerMessage(
    actingWorker: string,
    recipient: string,
    messageId: string,
    key: string,
    signal?: AbortSignal,
  ): Promise<BrowserMessageReceipt> {
    if ((actingWorker !== '' && !id(actingWorker)) || !id(recipient) || !id(messageId) || !mutationKey(key))
      throw new ApiError('invalid_request', 'Use the recipient, message and original acknowledgement key.');
    return this.browserMutation(
      this.projectRoute(`messages/${encodeURIComponent(messageId)}/ack`),
      'POST',
      actingWorker,
      key,
      { worker_id: recipient },
      200,
      (value): value is BrowserMessageReceipt =>
        record(value) &&
        keys(value, ['id', 'conversation_id', 'outcome']) &&
        value.id === messageId &&
        id(value.conversation_id) &&
        (value.outcome === 'acknowledged' || value.outcome === 'unchanged'),
      signal,
    );
  }
  async workerPrimary(workerId: string, signal?: AbortSignal): Promise<WorkerPrimary> {
    if (!id(workerId)) throw new ApiError('invalid_request', 'The worker identifier is invalid.');
    const value = await this.finiteGet(
      this.projectRoute(`workers/${encodeURIComponent(workerId)}/primary-job`),
      signal,
      undefined,
      4096,
      assessmentJSON,
    );
    if (!validWorkerPrimary(value, workerId))
      throw new ApiError('invalid_response', 'The service returned invalid worker focus.');
    return value;
  }
  async workerPrimaryHistory(
    workerId: string,
    options: PageOptions = {},
    signal?: AbortSignal,
  ): Promise<Page<WorkerPrimaryHistoryEntry>> {
    if (!id(workerId)) throw new ApiError('invalid_request', 'The worker identifier is invalid.');
    const value = await this.finiteGet(
      withQuery(
        this.projectRoute(`workers/${encodeURIComponent(workerId)}/primary-job/history`),
        coordinationQuery(options),
      ),
      signal,
      undefined,
      maxBytes,
      assessmentJSON,
    );
    if (!coordinationPage(value, defaultLimit(options)))
      throw new ApiError('invalid_response', 'The service returned invalid focus history.');
    let previous = Infinity;
    for (const item of value.items) {
      if (
        !conforms(item, 'WorkerPrimaryHistoryEntry') ||
        item.worker_id !== workerId ||
        !positive(item.revision) ||
        item.revision >= previous ||
        !id(item.actor_id) ||
        (item.actor_worker_id !== '' && !id(item.actor_worker_id)) ||
        !coordinationTime(item.created_at) ||
        (item.reason === 'selected'
          ? !id(item.job_id)
          : !['cleared', 'job_reassigned'].includes(item.reason) || item.job_id !== '')
      )
        throw new ApiError('invalid_response', 'The service returned invalid focus history.');
      previous = item.revision;
    }
    return value as Page<WorkerPrimaryHistoryEntry>;
  }
  async workerPause(workerId: string, signal?: AbortSignal): Promise<WorkerPause> {
    if (!id(workerId)) throw new ApiError('invalid_request', 'The worker identifier is invalid.');
    const value = await this.finiteGet(
      this.projectRoute(`workers/${encodeURIComponent(workerId)}/pause`),
      signal,
      undefined,
      maxBytes,
      assessmentJSON,
    );
    if (!validWorkerPause(value, workerId))
      throw new ApiError('invalid_response', 'The service returned invalid worker pause state.');
    return value;
  }
  async workerPauseHistory(
    workerId: string,
    options: PageOptions = {},
    signal?: AbortSignal,
  ): Promise<Page<WorkerPauseHistoryEntry>> {
    if (!id(workerId)) throw new ApiError('invalid_request', 'The worker identifier is invalid.');
    const value = await this.finiteGet(
      withQuery(this.projectRoute(`workers/${encodeURIComponent(workerId)}/pause/history`), coordinationQuery(options)),
      signal,
      undefined,
      maxBytes,
      assessmentJSON,
    );
    if (!coordinationPage(value, defaultLimit(options)))
      throw new ApiError('invalid_response', 'The service returned invalid pause history.');
    let previous = Infinity;
    for (const item of value.items) {
      if (
        !conforms(item, 'WorkerPauseHistoryEntry') ||
        item.worker_id !== workerId ||
        !positive(item.revision) ||
        item.revision >= previous ||
        !validPauseFields(item) ||
        !id(item.actor_id) ||
        (item.actor_worker_id !== '' && !id(item.actor_worker_id)) ||
        !coordinationTime(item.created_at)
      )
        throw new ApiError('invalid_response', 'The service returned invalid pause history.');
      previous = item.revision;
    }
    return value as Page<WorkerPauseHistoryEntry>;
  }
  async notes(options: NoteOptions = {}, signal?: AbortSignal): Promise<Page<NoteSummary>> {
    const query = coordinationQuery(options);
    for (const field of ['worker_id', 'job_id'] as const)
      if (options[field] !== undefined) {
        if (!id(options[field])) throw new ApiError('invalid_request', 'The note scope filter is invalid.');
        query.set(field, options[field]);
      }
    if (options.phase !== undefined) {
      if (!coordinationText(options.phase, 200, true) || !withinBytes(options.phase, 200))
        throw new ApiError('invalid_request', 'The note phase filter is invalid.');
      query.set('phase', options.phase);
    }
    if (options.kind !== undefined) {
      if (options.kind !== 'reminder' && options.kind !== 'source')
        throw new ApiError('invalid_request', 'The note kind filter is invalid.');
      query.set('kind', options.kind);
    }
    if (options.status !== undefined) {
      if (!['pending', 'consumed', 'dismissed', 'all'].includes(options.status))
        throw new ApiError('invalid_request', 'The note status filter is invalid.');
      query.set('status', options.status);
    }
    if (options.include_assigned_jobs !== undefined) {
      if (
        typeof options.include_assigned_jobs !== 'boolean' ||
        (options.include_assigned_jobs && options.worker_id === undefined)
      )
        throw new ApiError('invalid_request', 'Assigned-job notes require a worker filter.');
      query.set('include_assigned_jobs', String(options.include_assigned_jobs));
    }
    const value = await this.finiteGet(
      withQuery(this.projectRoute('notes'), query),
      signal,
      undefined,
      maxBytes,
      assessmentJSON,
    );
    if (!coordinationPage(value, defaultLimit(options)))
      throw new ApiError('invalid_response', 'The service returned an invalid note page.');
    const seen = new Set<string>();
    let previous: NoteSummary | undefined;
    for (const item of value.items) {
      if (
        !validNoteSummary(item, this.projectId) ||
        seen.has(item.id) ||
        (options.job_id !== undefined && item.job_id !== options.job_id) ||
        (options.phase !== undefined && item.phase !== options.phase) ||
        (options.kind !== undefined && item.kind !== options.kind) ||
        (options.status !== 'all' && item.status !== (options.status ?? 'pending')) ||
        (options.job_id === undefined &&
          options.worker_id !== undefined &&
          !options.include_assigned_jobs &&
          item.worker_id !== options.worker_id)
      )
        throw new ApiError('invalid_response', 'The service returned an invalid note page.');
      if (
        previous &&
        (coordinationTimeKey(item.created_at) > coordinationTimeKey(previous.created_at) ||
          (coordinationTimeKey(item.created_at) === coordinationTimeKey(previous.created_at) && item.id >= previous.id))
      )
        throw new ApiError('invalid_response', 'The service returned an unordered note page.');
      seen.add(item.id);
      previous = item;
    }
    return value as Page<NoteSummary>;
  }
  async note(noteId: string, signal?: AbortSignal): Promise<Note> {
    if (!id(noteId)) throw new ApiError('invalid_request', 'The note identifier is invalid.');
    const value = await this.finiteGet(
      this.projectRoute(`notes/${encodeURIComponent(noteId)}`),
      signal,
      undefined,
      maxBytes,
      assessmentJSON,
    );
    if (!validNote(value, this.projectId, noteId))
      throw new ApiError('invalid_response', 'The service returned an invalid note.');
    return value;
  }
  async noteHistory(
    noteId: string,
    options: PageOptions = {},
    signal?: AbortSignal,
  ): Promise<Page<NoteHistorySummary>> {
    if (!id(noteId)) throw new ApiError('invalid_request', 'The note identifier is invalid.');
    const value = await this.finiteGet(
      withQuery(this.projectRoute(`notes/${encodeURIComponent(noteId)}/history`), coordinationQuery(options)),
      signal,
      undefined,
      maxBytes,
      assessmentJSON,
    );
    if (!coordinationPage(value, defaultLimit(options)))
      throw new ApiError('invalid_response', 'The service returned invalid note history.');
    let previous = Infinity;
    for (const item of value.items) {
      if (!validNoteSummary(item, this.projectId, true) || item.id !== noteId || item.revision >= previous)
        throw new ApiError('invalid_response', 'The service returned invalid note history.');
      previous = item.revision;
    }
    return value as Page<NoteHistorySummary>;
  }
  async noteRevision(noteId: string, revision: number, signal?: AbortSignal): Promise<NoteRevision> {
    if (!id(noteId) || !positive(revision))
      throw new ApiError('invalid_request', 'The selected note revision is invalid.');
    const value = await this.finiteGet(
      this.projectRoute(`notes/${encodeURIComponent(noteId)}/history/${revision}`),
      signal,
      undefined,
      maxBytes,
      assessmentJSON,
    );
    if (!validNote(value, this.projectId, noteId, true) || value.revision !== revision)
      throw new ApiError('invalid_response', 'The service returned an invalid note revision.');
    return value as NoteRevision;
  }
  async jobs(options: JobOptions = {}, signal?: AbortSignal): Promise<Page<JobSummary>> {
    const query = pageOptions(options);
    if (options.worker_id !== undefined) {
      if (!id(options.worker_id)) throw new ApiError('invalid_request', 'The worker filter is invalid.');
      query.set('worker_id', options.worker_id);
    }
    if (options.status !== undefined) {
      if (options.status !== 'open' && !jobStatuses.has(options.status))
        throw new ApiError('invalid_request', 'The job status filter is invalid.');
      query.set('status', options.status);
    }
    const value = await this.finiteGet(withQuery(this.projectRoute('jobs'), query), signal);
    if (
      !validPage(value, defaultLimit(options)) ||
      !value.items.every(
        (item) =>
          validSummary(item) &&
          (options.worker_id === undefined || item.worker_id === options.worker_id) &&
          (options.status === undefined ||
            (options.status === 'open' ? item.status !== 'completed' : item.status === options.status)),
      )
    )
      throw new ApiError('invalid_response', 'The service returned an invalid job page.');
    return value as Page<JobSummary>;
  }
  async delivery(options: DeliveryOptions = {}, signal?: AbortSignal): Promise<DeliverySnapshot> {
    const query = new URLSearchParams();
    if (options.view !== undefined) {
      if (options.view !== 'cards') throw new ApiError('invalid_request', 'The Delivery view is invalid.');
      query.set('view', options.view);
    }
    if (options.collection !== undefined) {
      const { collection, job_cursor, job_limit, worker_cursor, worker_limit } = options;
      if (
        (collection !== 'workers' && collection !== 'jobs') ||
        (collection === 'workers' && (job_cursor !== undefined || job_limit !== undefined)) ||
        (collection === 'jobs' && (worker_cursor !== undefined || worker_limit !== undefined))
      ) {
        throw new ApiError('invalid_request', 'Choose workers or jobs and supply only their Delivery page options.');
      }
      query.set('collection', collection);
    }
    for (const name of ['worker_limit', 'job_limit'] as const) {
      const value = options[name];
      if (value !== undefined) {
        if (!Number.isInteger(value) || value < 1 || value > 100)
          throw new ApiError('invalid_request', 'Choose a Delivery page limit from 1 to 100.');
        query.set(name, String(value));
      }
    }
    for (const name of ['worker_cursor', 'job_cursor'] as const) {
      const value = options[name];
      if (value !== undefined) {
        if (!cursor(value) || /\s/u.test(value))
          throw new ApiError('invalid_request', 'The Delivery cursor is invalid.');
        query.set(name, value);
      }
    }
    const value = await this.finiteGet(
      withQuery(this.projectRoute('delivery'), query),
      signal,
      undefined,
      maxBytes,
      assessmentJSON,
    );
    if (!validDelivery(value, this.projectId, options))
      throw new ApiError('invalid_response', 'The service returned an invalid Delivery overview.');
    return value;
  }
  async jobSummary(jobId: string, signal?: AbortSignal): Promise<JobPublicSummary> {
    if (!id(jobId)) throw new ApiError('invalid_request', 'Choose a valid job.');
    const value = await this.finiteGet(this.projectRoute(`jobs/${encodeURIComponent(jobId)}/summary`), signal);
    if (!validJobPublicSummary(value, jobId))
      throw new ApiError('invalid_response', 'The service returned an invalid job summary.');
    return value;
  }
  async job(jobId: string, signal?: AbortSignal): Promise<Job> {
    if (!id(jobId)) throw new ApiError('invalid_request', 'The job identifier is invalid.');
    const value = await this.finiteGet(
      this.projectRoute(`jobs/${encodeURIComponent(jobId)}`),
      signal,
      undefined,
      maxBytes,
      assessmentJSON,
    );
    if (!validJob(value, this.projectId) || value.id !== jobId)
      throw new ApiError('invalid_response', 'The service returned a job outside this binding.');
    return value;
  }
  async jobProgressHistory(
    jobId: string,
    options: PageOptions = {},
    signal?: AbortSignal,
  ): Promise<Page<JobProgressEntry>> {
    if (!id(jobId)) throw new ApiError('invalid_request', 'The job identifier is invalid.');
    const value = await this.finiteGet(
      withQuery(this.projectRoute(`jobs/${encodeURIComponent(jobId)}/progress/history`), pageOptions(options)),
      signal,
      undefined,
      maxBytes,
      assessmentJSON,
    );
    if (!validPage(value, defaultLimit(options)) || (!value.has_more && !!value.cursor))
      throw new ApiError('invalid_response', 'The service returned invalid progress history.');
    let previous = Infinity;
    const seen = new Set<string>();
    for (const item of value.items) {
      if (!validProgressEntry(item, this.projectId, jobId) || item.sequence >= previous || seen.has(item.id))
        throw new ApiError('invalid_response', 'The service returned invalid progress history.');
      previous = item.sequence;
      seen.add(item.id);
    }
    return value as Page<JobProgressEntry>;
  }
  async checkpointLatest(jobId: string, signal?: AbortSignal): Promise<LatestCheckpoint> {
    if (!id(jobId)) throw new ApiError('invalid_request', 'The job identifier is invalid.');
    const value = await this.finiteGet(
      this.projectRoute(`jobs/${encodeURIComponent(jobId)}/checkpoints/latest`),
      signal,
      undefined,
      maxBytes,
    );
    if (
      !conforms(value, 'LatestCheckpoint') ||
      value.job_id !== jobId ||
      value.job_revision < 1 ||
      (value.checkpoint !== null &&
        (!validCheckpoint(value.checkpoint, this.projectId, jobId) ||
          value.checkpoint.job_revision > value.job_revision))
    )
      throw new ApiError('invalid_response', 'The service returned an invalid latest checkpoint.');
    return value as unknown as LatestCheckpoint;
  }
  async checkpoints(jobId: string, options: PageOptions = {}, signal?: AbortSignal): Promise<Page<Checkpoint>> {
    if (!id(jobId)) throw new ApiError('invalid_request', 'The job identifier is invalid.');
    const value = await this.finiteGet(
      withQuery(this.projectRoute(`jobs/${encodeURIComponent(jobId)}/checkpoints`), pageOptions(options)),
      signal,
      undefined,
      maxBytes,
    );
    if (!validPage(value, defaultLimit(options)) || (!value.has_more && !!value.cursor))
      throw new ApiError('invalid_response', 'The service returned an invalid checkpoint page.');
    let previous = Infinity;
    for (const item of value.items) {
      if (!validCheckpoint(item, this.projectId, jobId) || item.sequence >= previous)
        throw new ApiError('invalid_response', 'The service returned an invalid checkpoint page.');
      previous = item.sequence;
    }
    return value as Page<Checkpoint>;
  }
  async jobUpdates(jobId: string, options: PageOptions = {}, signal?: AbortSignal): Promise<Page<JobUpdate>> {
    if (!id(jobId)) throw new ApiError('invalid_request', 'The job identifier is invalid.');
    const value = await this.finiteGet(
      withQuery(this.projectRoute(`jobs/${encodeURIComponent(jobId)}/updates`), pageOptions(options)),
      signal,
      undefined,
      maxBytes,
      assessmentJSON,
    );
    if (!validPage(value, defaultLimit(options)) || (!value.has_more && !!value.cursor))
      throw new ApiError('invalid_response', 'The service returned an invalid update page.');
    let previous = Infinity;
    const seen = new Set<string>();
    for (const item of value.items) {
      if (!validJobUpdate(item, this.projectId, jobId) || item.sequence >= previous || seen.has(item.id))
        throw new ApiError('invalid_response', 'The service returned an invalid update page.');
      previous = item.sequence;
      seen.add(item.id);
    }
    return value as Page<JobUpdate>;
  }
  async jobChecklist(jobId: string, signal?: AbortSignal): Promise<JobChecklist> {
    if (!id(jobId)) throw new ApiError('invalid_request', 'The job identifier is invalid.');
    const value = await this.finiteGet(
      this.projectRoute(`jobs/${encodeURIComponent(jobId)}/checklist`),
      signal,
      undefined,
      maxBytes,
      assessmentJSON,
    );
    if (
      !conforms(value, 'JobChecklist') ||
      value.job_id !== jobId ||
      !positive(value.job_revision) ||
      !nonnegative(value.revision) ||
      !validChecklistItems(value.items) ||
      (value.revision === 0 && value.items.length !== 0)
    )
      throw new ApiError('invalid_response', 'The service returned an invalid current checklist.');
    return value as unknown as JobChecklist;
  }
  async jobChecklistHistory(
    jobId: string,
    options: PageOptions = {},
    signal?: AbortSignal,
  ): Promise<Page<ChecklistHistoryEntry>> {
    if (!id(jobId)) throw new ApiError('invalid_request', 'The job identifier is invalid.');
    const value = await this.finiteGet(
      withQuery(this.projectRoute(`jobs/${encodeURIComponent(jobId)}/checklist/history`), pageOptions(options)),
      signal,
      undefined,
      maxBytes,
      assessmentJSON,
    );
    if (!validPage(value, defaultLimit(options)) || (!value.has_more && !!value.cursor))
      throw new ApiError('invalid_response', 'The service returned an invalid checklist history page.');
    let previous = Infinity;
    for (const entry of value.items) {
      if (!validChecklistHistoryEntry(entry) || entry.revision >= previous)
        throw new ApiError('invalid_response', 'The service returned an invalid checklist history page.');
      previous = entry.revision;
    }
    return value as Page<ChecklistHistoryEntry>;
  }
  async projectMapEntries(options: ProjectMapOptions = {}, signal?: AbortSignal): Promise<Page<ProjectMapSummary>> {
    const query = mapPageQuery(options);
    if (options.kind !== undefined) {
      if (options.kind !== 'workstream' && options.kind !== 'return_point' && options.kind !== 'section')
        throw new ApiError('invalid_request', 'The map kind filter is invalid.');
      query.set('kind', options.kind);
    }
    if (options.archived !== undefined && typeof options.archived !== 'boolean')
      throw new ApiError('invalid_request', 'The map archive filter is invalid.');
    query.set('archived', String(options.archived ?? false));
    const value = await this.finiteGet(
      withQuery(this.projectRoute('map/entries'), query),
      signal,
      undefined,
      maxBytes,
      assessmentJSON,
    );
    if (!validPage(value, options.limit ?? 25) || (!value.has_more && !!value.cursor))
      throw new ApiError('invalid_response', 'The service returned an invalid map page.');
    let previous = '';
    for (const row of value.items) {
      if (
        !validMapSummary(row) ||
        row.archived !== (options.archived ?? false) ||
        (options.kind !== undefined && row.kind !== options.kind) ||
        (previous !== '' && row.id <= previous)
      )
        throw new ApiError('invalid_response', 'The service returned an invalid map page.');
      previous = row.id;
    }
    return value as Page<ProjectMapSummary>;
  }
  async projectMapEditorial(options: PageOptions = {}, signal?: AbortSignal): Promise<Page<ProjectMapEntry>> {
    const limit = options.limit ?? 5;
    if (!Number.isInteger(limit) || limit < 1 || limit > 10)
      throw new ApiError('invalid_request', 'Choose an editorial page limit from 1 to 10.');
    const query = coordinationQuery({ ...options, limit });
    const value = await this.finiteGet(
      withQuery(this.projectRoute('map/editorial'), query),
      signal,
      undefined,
      maxBytes,
      assessmentJSON,
    );
    if (!coordinationPage(value, limit))
      throw new ApiError('invalid_response', 'The service returned an invalid Project page.');
    let previousPosition = -1,
      previousID = '';
    for (const item of value.items) {
      if (
        !record(item) ||
        typeof item.id !== 'string' ||
        !validMapEntry(item, this.projectId, item.id) ||
        item.archived
      )
        throw new ApiError('invalid_response', 'The service returned invalid Project content.');
      const position = item.position ?? 0;
      if (position < previousPosition || (position === previousPosition && item.id <= previousID))
        throw new ApiError('invalid_response', 'The service returned unordered Project content.');
      previousPosition = position;
      previousID = item.id;
    }
    return value as Page<ProjectMapEntry>;
  }
  async projectMapEntry(entryId: string, signal?: AbortSignal): Promise<ProjectMapEntry> {
    if (!id(entryId)) throw new ApiError('invalid_request', 'The map entry identifier is invalid.');
    const value = await this.finiteGet(
      this.projectRoute(`map/entries/${encodeURIComponent(entryId)}`),
      signal,
      undefined,
      maxBytes,
      assessmentJSON,
    );
    if (!validMapEntry(value, this.projectId, entryId))
      throw new ApiError('invalid_response', 'The service returned an invalid map entry.');
    return value;
  }
  async projectMapHistory(
    entryId: string,
    options: PageOptions = {},
    signal?: AbortSignal,
  ): Promise<Page<ProjectMapHistorySummary>> {
    if (!id(entryId)) throw new ApiError('invalid_request', 'The map entry identifier is invalid.');
    const value = await this.finiteGet(
      withQuery(this.projectRoute(`map/entries/${encodeURIComponent(entryId)}/history`), mapPageQuery(options)),
      signal,
      undefined,
      maxBytes,
      assessmentJSON,
    );
    if (!validPage(value, options.limit ?? 25) || (!value.has_more && !!value.cursor))
      throw new ApiError('invalid_response', 'The service returned invalid map history.');
    let previous = Infinity;
    for (const row of value.items) {
      if (!validMapHistory(row) || row.revision >= previous)
        throw new ApiError('invalid_response', 'The service returned invalid map history.');
      previous = row.revision;
    }
    return value as Page<ProjectMapHistorySummary>;
  }
  async projectMapRevision(entryId: string, revision: number, signal?: AbortSignal): Promise<ProjectMapRevision> {
    if (!id(entryId) || !positive(revision))
      throw new ApiError('invalid_request', 'The selected map revision is invalid.');
    const value = await this.finiteGet(
      this.projectRoute(`map/entries/${encodeURIComponent(entryId)}/history/${revision}`),
      signal,
      undefined,
      maxBytes,
      assessmentJSON,
    );
    if (
      !conforms(value, 'ProjectMapRevision') ||
      value.revision !== revision ||
      !id(value.actor_id) ||
      !assessmentTime(value.created_at) ||
      !validMapEntry(value.state, this.projectId, entryId) ||
      value.state.revision !== revision
    )
      throw new ApiError('invalid_response', 'The service returned an invalid captured map revision.');
    return value as unknown as ProjectMapRevision;
  }
  async jobWorkstream(jobId: string, signal?: AbortSignal): Promise<JobWorkstream> {
    if (!id(jobId)) throw new ApiError('invalid_request', 'The job identifier is invalid.');
    const value = await this.finiteGet(
      this.projectRoute(`jobs/${encodeURIComponent(jobId)}/workstream`),
      signal,
      undefined,
      maxBytes,
      assessmentJSON,
    );
    if (
      !conforms(value, 'JobWorkstream') ||
      value.job_id !== jobId ||
      !nonnegative(value.revision) ||
      !validWorkstreamReference(value) ||
      (value.revision === 0 && value.workstream_id !== '')
    )
      throw new ApiError('invalid_response', 'The service returned an invalid workstream reference.');
    return value as unknown as JobWorkstream;
  }
  async jobWorkstreamHistory(
    jobId: string,
    options: PageOptions = {},
    signal?: AbortSignal,
  ): Promise<Page<JobWorkstreamHistoryEntry>> {
    if (!id(jobId)) throw new ApiError('invalid_request', 'The job identifier is invalid.');
    const value = await this.finiteGet(
      withQuery(this.projectRoute(`jobs/${encodeURIComponent(jobId)}/workstream/history`), mapPageQuery(options)),
      signal,
      undefined,
      maxBytes,
      assessmentJSON,
    );
    if (!validPage(value, options.limit ?? 25) || (!value.has_more && !!value.cursor))
      throw new ApiError('invalid_response', 'The service returned invalid workstream reference history.');
    let previous = Infinity;
    for (const row of value.items) {
      if (
        !conforms(row, 'JobWorkstreamHistoryEntry') ||
        !positive(row.revision) ||
        row.revision >= previous ||
        !validWorkstreamReference(row) ||
        !positive(row.job_revision) ||
        !id(row.actor_id) ||
        !assessmentTime(row.created_at)
      )
        throw new ApiError('invalid_response', 'The service returned invalid workstream reference history.');
      previous = row.revision;
    }
    return value as Page<JobWorkstreamHistoryEntry>;
  }
  async workerPresence(workers: string[], signal?: AbortSignal): Promise<WorkerPresence> {
    if (!presenceWorkers(workers))
      throw new ApiError('invalid_request', 'Select between one and one hundred distinct worker IDs.');
    const selected = [...workers];
    const value = await this.finiteGet(
      withQuery(this.projectRoute('workers/presence'), new URLSearchParams({ worker_ids: selected.join(',') })),
      signal,
      undefined,
      64 * 1024,
      assessmentJSON,
    );
    if (!validWorkerPresence(value, this.projectId, selected))
      throw new ApiError('invalid_response', 'The service returned invalid worker contact.');
    return value;
  }
  async reviewProgress(pulls: number[], signal?: AbortSignal): Promise<ReviewProgress> {
    if (!progressPulls(pulls))
      throw new ApiError('invalid_request', 'Select between one and one hundred distinct pull request numbers.');
    const selected = [...pulls];
    const value = await this.finiteGet(
      withQuery(
        this.projectRoute('reviews/rounds/progress'),
        new URLSearchParams({
          pull_numbers: selected.join(','),
          view: 'stages',
          include_activity_evidence: 'true',
          include_source_retry: 'true',
        }),
      ),
      signal,
      undefined,
      128 * 1024,
      assessmentJSON,
      true,
    );
    if (!validReviewProgress(value, this.projectId, selected, validReviewAttempt))
      throw new ApiError('invalid_response', 'The service returned invalid current round limits.');
    return value;
  }
  async reviewFronts(signal?: AbortSignal): Promise<ReviewFronts> {
    const value = await this.finiteGet(
      this.projectRoute('reviews/fronts'),
      signal,
      undefined,
      64 * 1024,
      assessmentJSON,
    );
    const bad = () => new ApiError('invalid_response', 'The service returned invalid current review fronts.');
    if (
      !record(value) ||
      !keys(
        value,
        ['project_id', 'configured', 'repository_id', 'configuration_revision', 'policy_revision', 'queue', 'channels'],
        ['snapshot_id'],
      ) ||
      value.project_id !== this.projectId ||
      typeof value.configured !== 'boolean' ||
      !positive(value.repository_id) ||
      !nonnegative(value.configuration_revision) ||
      !nonnegative(value.policy_revision) ||
      (value.snapshot_id !== undefined &&
        (!id(value.snapshot_id) || !value.snapshot_id.startsWith('review_snapshot_'))) ||
      !Array.isArray(value.queue) ||
      value.queue.length > 100 ||
      !value.queue.every(pullNumber) ||
      new Set(value.queue).size !== value.queue.length ||
      !Array.isArray(value.channels) ||
      value.channels.length > 2
    )
      throw bad();
    const seen = new Set<string>();
    for (const channel of value.channels) {
      if (
        record(channel) &&
        channel.review_size !== undefined &&
        !validReviewSize(channel.review_size, Number(channel.pull_number))
      )
        throw bad();
      if (
        !record(channel) ||
        !keys(
          channel,
          ['channel', 'state'],
          [
            'reason',
            'pull_number',
            'head_sha',
            'base_sha',
            'base_ref',
            'source_observed_at',
            'checked_at',
            'review_size',
            'queued_priority',
            'source_progress',
          ],
        ) ||
        (channel.channel !== 'hosted' && channel.channel !== 'cli') ||
        seen.has(channel.channel) ||
        typeof channel.state !== 'string' ||
        !['ready', 'held', 'complete', 'unknown'].includes(channel.state) ||
        (channel.reason !== undefined &&
          (typeof channel.reason !== 'string' || !/^[a-z][a-z0-9_]{0,127}$/u.test(channel.reason))) ||
        (channel.source_observed_at !== undefined && !assessmentTime(channel.source_observed_at)) ||
        (channel.checked_at !== undefined && !assessmentTime(channel.checked_at))
      )
        throw bad();
      if (channel.queued_priority !== undefined) {
        const p = channel.queued_priority;
        if (
          !value.snapshot_id ||
          !record(p) ||
          !keys(p, ['pull_number', 'head_sha', 'base_sha', 'base_ref']) ||
          !pullNumber(p.pull_number) ||
          !value.queue.includes(p.pull_number) ||
          ![p.head_sha, p.base_sha].every((item) => typeof item === 'string' && /^[a-f0-9]{40}$/u.test(item)) ||
          !checkpointText(p.base_ref, 256, true)
        )
          throw bad();
      }
      if (channel.source_progress !== undefined) {
        const p = channel.source_progress;
        if (
          !record(p) ||
          !keys(p, ['verified_pull_count', 'queue_pull_count'], ['next_unverified_pull_number']) ||
          !nonnegative(p.verified_pull_count) ||
          p.queue_pull_count !== value.queue.length ||
          Number(p.verified_pull_count) > value.queue.length ||
          (Number(p.verified_pull_count) < value.queue.length
            ? p.next_unverified_pull_number !== value.queue[Number(p.verified_pull_count)]
            : p.next_unverified_pull_number !== undefined)
        )
          throw bad();
      }
      seen.add(channel.channel);
      if (channel.pull_number !== undefined) {
        if (
          !pullNumber(channel.pull_number) ||
          !value.queue.includes(channel.pull_number) ||
          (channel.state !== 'ready' && channel.state !== 'held') ||
          ![channel.head_sha, channel.base_sha].every(
            (item) => typeof item === 'string' && /^[a-f0-9]{40}$/u.test(item),
          ) ||
          !checkpointText(channel.base_ref, 256, true) ||
          (!(channel.state === 'held' && channel.reason === 'local_queue_position') &&
            !assessmentTime(channel.source_observed_at)) ||
          !assessmentTime(channel.checked_at)
        )
          throw bad();
      } else if (
        ['head_sha', 'base_sha', 'base_ref'].some((key) => Object.hasOwn(channel, key)) ||
        channel.state === 'ready'
      )
        throw bad();
    }
    if (
      value.configured
        ? !positive(value.configuration_revision) || value.queue.length === 0 || value.channels.length === 0
        : value.configuration_revision !== 0 ||
          value.policy_revision !== 0 ||
          value.queue.length !== 0 ||
          value.channels.length !== 0
    )
      throw bad();
    if (
      value.channels.some((channel) => record(channel) && channel.state === 'ready') &&
      (!value.snapshot_id || !positive(value.policy_revision))
    )
      throw bad();
    return value as unknown as ReviewFronts;
  }
  async reviewRoutedFindings(
    options: ReviewRoutedFindingsOptions = {},
    signal?: AbortSignal,
  ): Promise<ReviewRoutedFindingsPage> {
    if (options.pullNumber !== undefined && !pullNumber(options.pullNumber))
      throw new ApiError('invalid_request', 'Select a receiving or source PR.');
    const query = pageOptions(options);
    if (options.pullNumber === undefined) query.set('view', 'attention');
    else query.set('pull_number', String(options.pullNumber));
    const value = await this.finiteGet(withQuery(this.projectRoute('reviews/routed-findings'), query), signal);
    if (!validRoutedFindingsPage(value, this.projectId, options))
      throw new ApiError('invalid_response', 'The service returned invalid routed findings.');
    return value as ReviewRoutedFindingsPage;
  }
  async reviewRoute(selected: string, signal?: AbortSignal): Promise<ReviewRoutedFindingDetail> {
    if (!/^review_route_[a-f0-9]{32}$/u.test(selected))
      throw new ApiError('invalid_request', 'Select a routed finding.');
    const value = await this.finiteGet(this.projectRoute(`reviews/routes/${encodeURIComponent(selected)}`), signal);
    if (!validRoutedFindingDetail(value, this.projectId, selected))
      throw new ApiError('invalid_response', 'The service returned invalid routed finding details.');
    return value as ReviewRoutedFindingDetail;
  }
  async reviewObligations(
    number: number,
    options: { cursor?: string; limit?: number; status: 'open' },
    signal?: AbortSignal,
  ): Promise<AdoptionObligationPage> {
    if (!pullNumber(number) || options.status !== 'open')
      throw new ApiError('invalid_request', 'Select one PR and open carried obligations.');
    const query = pageOptions(options);
    query.set('pull_number', String(number));
    query.set('status', options.status);
    const value = await this.finiteGet(withQuery(this.projectRoute('reviews/adoption-obligations'), query), signal);
    if (
      !record(value) ||
      !keys(value, ['items'], ['next_cursor']) ||
      !Array.isArray(value.items) ||
      value.items.length > (options.limit ?? 20) ||
      (value.next_cursor !== undefined && !cursor(value.next_cursor)) ||
      !value.items.every((item) => validObligationItem(item, number)) ||
      new Set(value.items.map((item) => (item as { id: string }).id)).size !== value.items.length
    )
      throw new ApiError('invalid_response', 'The service returned invalid carried obligations.');
    return value as unknown as AdoptionObligationPage;
  }
  async reviewObligation(selected: string, signal?: AbortSignal): Promise<AdoptionObligationDetail> {
    if (!obligationID(selected)) throw new ApiError('invalid_request', 'Select a carried obligation.');
    const value = await this.finiteGet(
      this.projectRoute(`reviews/adoption-obligations/${encodeURIComponent(selected)}`),
      signal,
    );
    if (!validObligationDetail(value, this.projectId, selected))
      throw new ApiError('invalid_response', 'The service returned an invalid carried obligation.');
    return value as unknown as AdoptionObligationDetail;
  }
  async reviewQueue(
    options: PageOptions & { view?: 'recent' | 'merged' } = {},
    signal?: AbortSignal,
  ): Promise<ReviewQueue> {
    if (options.view !== undefined && options.view !== 'recent' && options.view !== 'merged')
      throw new ApiError('invalid_request', 'Choose a supported review queue view.');
    const query = pageOptions(options);
    if (options.view) query.set('view', options.view);
    query.set('include_observation', 'true');
    query.set('include_merge_status', 'true');
    const value = await this.finiteGet(
      withQuery(this.projectRoute('reviews/queue'), query),
      signal,
      undefined,
      maxBytes,
      reviewDisplayJSON,
    );
    if (
      !conforms(value, 'ReviewQueue') ||
      !validReviewPage(
        {
          items: value.items,
          has_more: value.has_more,
          ...(value.cursor === undefined ? {} : { cursor: value.cursor }),
        },
        options,
      )
    )
      throw new ApiError('invalid_response', 'The service returned an invalid review queue.');
    if (
      value.configured
        ? !validReviewSnapshot(value, this.projectId)
        : value.project_id !== this.projectId ||
          value.revision !== 0 ||
          value.snapshot_id !== '' ||
          value.source !== '' ||
          value.observed_at !== '' ||
          value.recorded_at !== '' ||
          value.items.length !== 0 ||
          value.has_more
    )
      throw new ApiError('invalid_response', 'The service returned an invalid review queue.');
    if (value.observer !== undefined && !validObserver(value.observer))
      throw new ApiError('invalid_response', 'The service returned invalid observation health.');
    if (
      !value.items.every(validReviewPull) ||
      new Set(value.items.map((item) => item.number)).size !== value.items.length
    )
      throw new ApiError('invalid_response', 'The service returned an invalid review queue.');
    if (
      Object.hasOwn(value, 'head_position') &&
      (!options.view ||
        !nonnegative(value.head_position) ||
        Number(value.head_position) > 2147483647 ||
        !value.configured)
    )
      throw new ApiError('invalid_response', 'The service returned an invalid review queue position.');
    const positions = value.items.map((item) => (item as ReviewPullSummary).queue_position);
    if (
      options.view
        ? positions.some((position) => position === undefined)
        : positions.some((position) => position !== undefined)
    )
      throw new ApiError('invalid_response', 'The service returned invalid review queue positions.');
    if (
      options.view &&
      (new Set(positions).size !== positions.length ||
        positions.some(
          (position, index) =>
            index > 0 &&
            (options.view === 'merged'
              ? Number(position) >= Number(positions[index - 1])
              : Number(position) <= Number(positions[index - 1])),
        ) ||
        (options.view === 'merged' && value.items.some((item) => (item as ReviewPullSummary).state !== 'merged')))
    )
      throw new ApiError('invalid_response', 'The service returned an invalid review queue order.');
    return value as unknown as ReviewQueue;
  }
  async reviewPull(number: number, snapshot?: string, signal?: AbortSignal): Promise<ReviewPull> {
    if (!pullNumber(number)) throw new ApiError('invalid_request', 'The pull request number is invalid.');
    const query = reviewQuery(snapshot);
    query.set('include_merge_status', 'true');
    const value = await this.finiteGet(
      withQuery(this.projectRoute(`reviews/pulls/${number}`), query),
      signal,
      undefined,
      maxBytes,
      reviewDisplayJSON,
    );
    if (
      !conforms(value, 'ReviewPull') ||
      !validReviewSnapshot(value, this.projectId, snapshot) ||
      !validReviewPull(value.pull) ||
      value.pull.number !== number
    )
      throw new ApiError('invalid_response', 'The service returned an invalid review pull request.');
    return value as unknown as ReviewPull;
  }
  async reviewRuns(number: number, options: ReviewRunOptions = {}, signal?: AbortSignal): Promise<ReviewRuns> {
    if (!pullNumber(number)) throw new ApiError('invalid_request', 'The pull request number is invalid.');
    if (options.channel !== undefined && !['hosted', 'cli', 'subagent', 'manual'].includes(options.channel))
      throw new ApiError('invalid_request', 'Choose a valid review channel.');
    if (options.view !== undefined && options.view !== 'timeline')
      throw new ApiError('invalid_request', 'Choose a valid review history view.');
    const query = pageOptions(options);
    if (options.view !== undefined) query.set('view', options.view);
    if (options.channel !== undefined) query.set('channel', options.channel);
    for (const [name, value] of reviewQuery(options.snapshot)) query.set(name, value);
    const value = await this.finiteGet(withQuery(this.projectRoute(`reviews/pulls/${number}/runs`), query), signal);
    if (
      !conforms(value, 'ReviewRuns') ||
      !validReviewSnapshot(value, this.projectId, options.snapshot) ||
      !validReviewPage(
        {
          items: value.items,
          has_more: value.has_more,
          ...(value.cursor === undefined ? {} : { cursor: value.cursor }),
        },
        options,
      ) ||
      !value.items.every(
        (item) => validReviewRun(item, number) && (options.channel === undefined || item.channel === options.channel),
      ) ||
      new Set(value.items.map((item) => item.id)).size !== value.items.length
    )
      throw new ApiError('invalid_response', 'The service returned an invalid review run page.');
    return value as unknown as ReviewRuns;
  }
  async reviewAttempts(
    number: number,
    options: ReviewAttemptOptions = {},
    signal?: AbortSignal,
  ): Promise<ReviewAttempts> {
    if (!pullNumber(number)) throw new ApiError('invalid_request', 'The pull request number is invalid.');
    const query = pageOptions(options);
    for (const [name, value] of reviewQuery(options.snapshot)) query.set(name, value);
    const value = await this.finiteGet(withQuery(this.projectRoute(`reviews/pulls/${number}/attempts`), query), signal);
    if (
      !conforms(value, 'ReviewAttempts') ||
      !validReviewSnapshot(value, this.projectId, options.snapshot) ||
      !validReviewPage(
        {
          items: value.items,
          has_more: value.has_more,
          ...(value.cursor === undefined ? {} : { cursor: value.cursor }),
        },
        options,
      ) ||
      !value.items.every(validReviewAttemptItem) ||
      new Set(value.items.map((item) => JSON.stringify([item.source, item.source_attempt_id]))).size !==
        value.items.length
    )
      throw new ApiError('invalid_response', 'The service returned an invalid review attempt page.');
    return value as unknown as ReviewAttempts;
  }
  async reviewRun(runId: string, snapshot?: string, signal?: AbortSignal): Promise<ReviewRunDetail> {
    if (!reviewRunID(runId)) throw new ApiError('invalid_request', 'The review run identifier is invalid.');
    const query = reviewQuery(snapshot);
    query.set('view', 'display');
    const value = await this.finiteGet(
      withQuery(this.projectRoute(`reviews/runs/${encodeURIComponent(runId)}`), query),
      signal,
      undefined,
      maxBytes,
    );
    if (
      !conforms(value, 'ReviewRunDetail') ||
      !validReviewSnapshot(value, this.projectId, snapshot) ||
      !pullNumber(value.pull_number) ||
      !validReviewRun(value.run, value.pull_number) ||
      value.run.id !== runId
    )
      throw new ApiError('invalid_response', 'The service returned an invalid review run detail.');
    const run = value.run;
    if (
      value.findings.length > 100 ||
      value.findings.length > run.found ||
      (run.complete && value.findings.length !== run.found) ||
      !value.findings.every(
        (item) =>
          validReviewFinding(item, run.channel) &&
          (item.route === undefined || item.route.target_pull_number !== value.pull_number) &&
          (run.source !== 'native-executor' || item.disposition !== 'routed' || item.route?.state === 'active'),
      ) ||
      new Set(value.findings.map((item) => item.source_finding_id)).size !== value.findings.length ||
      value.findings.filter((item) => item.fix_sha !== '' || item.operational_proof !== undefined).length !==
        value.run.fixed
    )
      throw new ApiError('invalid_response', 'The service returned an invalid review run detail.');
    if (
      run.current_accepted !== undefined &&
      (value.findings.filter((item) => item.disposition === 'accepted').length !== run.current_accepted ||
        value.findings.filter(
          (item) => item.disposition === 'accepted' && item.fix_sha === '' && item.operational_proof === undefined,
        ).length !== run.current_pending_fixes)
    )
      throw new ApiError('invalid_response', 'The service returned inconsistent current finding counts.');
    return value as unknown as ReviewRunDetail;
  }
  async reviewSourceReadiness(number: number, signal?: AbortSignal): Promise<ReviewSourceReadiness | null> {
    if (!pullNumber(number)) throw new ApiError('invalid_request', 'The pull request number is invalid.');
    let value: unknown;
    try {
      value = await this.finiteGet(
        this.projectRoute(`reviews/source/${number}/readiness`),
        signal,
        undefined,
        maxBytes,
        assessmentJSON,
      );
    } catch (error) {
      // Absent retained readiness is an optional empty view, including during
      // shared metadata invalidation. Preserve real access/storage/data errors.
      if (error instanceof ApiError && error.code === 'reviews_readiness_unavailable' && error.status === 409)
        return null;
      throw error;
    }
    if (!validSourceThreadReadiness(value, this.projectId, number))
      throw new ApiError('invalid_response', 'The service returned invalid retained GitHub thread facts.');
    return value;
  }
  async reviewPolicyAssessment(evidenceId: string, signal?: AbortSignal): Promise<ReviewPolicyAssessment> {
    if (!reviewEvidenceID(evidenceId))
      throw new ApiError('invalid_request', 'The native evidence identifier is invalid.');
    const value = await this.finiteGet(
      this.projectRoute(`reviews/evidence/${evidenceId}/policy`),
      signal,
      undefined,
      maxBytes,
      assessmentJSON,
    );
    if (!validPolicyAssessment(value, this.projectId, evidenceId))
      throw new ApiError('invalid_response', 'The service returned an invalid captured comparison assessment.');
    return value;
  }
  async inbox(worker: string, options: InboxOptions = {}, signal?: AbortSignal): Promise<Page<InboxItem>> {
    if (!id(worker)) throw new ApiError('invalid_request', 'The inbox worker is invalid.');
    const query = pageOptions(options);
    if (options.unread !== undefined) {
      if (typeof options.unread !== 'boolean') throw new ApiError('invalid_request', 'The inbox filter is invalid.');
      if (options.unread) query.set('unread', 'true');
    }
    if (options.unacknowledged !== undefined) {
      if (typeof options.unacknowledged !== 'boolean')
        throw new ApiError('invalid_request', 'The inbox filter is invalid.');
      if (options.unacknowledged) query.set('unacknowledged', 'true');
    }
    const value = await this.finiteGet(
      withQuery(this.projectRoute(`inbox/${encodeURIComponent(worker)}`), query),
      signal,
      worker,
    );
    if (!validPage(value, defaultLimit(options)) || !value.items.every((item) => validInboxItem(item, worker)))
      throw new ApiError('invalid_response', 'The service returned an invalid inbox page.');
    return value as Page<InboxItem>;
  }
  async thread(conversationId: string, options: PageOptions = {}, signal?: AbortSignal): Promise<ConversationPage> {
    if (!id(conversationId)) throw new ApiError('invalid_request', 'The conversation identifier is invalid.');
    const value = await this.finiteGet(
      withQuery(this.projectRoute(`conversations/${encodeURIComponent(conversationId)}`), pageOptions(options)),
      signal,
    );
    if (
      !conforms(value, 'ConversationPage') ||
      value.conversation_id !== conversationId ||
      !id(value.root_message_id) ||
      !validPage(
        {
          items: value.items,
          has_more: value.has_more,
          ...(value.cursor === undefined ? {} : { cursor: value.cursor }),
        },
        defaultLimit(options),
      ) ||
      !value.items.every((item) => validMessage(item, conversationId))
    )
      throw new ApiError('invalid_response', 'The service returned an invalid conversation page.');
    if (
      value.items.some((item) => item.origin_kind === 'controller') &&
      (value.items.length !== 1 ||
        value.items[0].id !== value.root_message_id ||
        value.has_more ||
        value.cursor !== undefined)
    )
      throw new ApiError('invalid_response', 'The service returned an invalid Controller conversation.');
    return value as unknown as ConversationPage;
  }
  async snapshot(worker: string, options: InboxOptions = {}, signal?: AbortSignal): Promise<InboxSnapshot> {
    if (!id(worker)) throw new ApiError('invalid_request', 'The inbox worker is invalid.');
    const query = pageOptions(options);
    if (options.unread !== undefined) {
      if (typeof options.unread !== 'boolean') throw new ApiError('invalid_request', 'The inbox filter is invalid.');
      if (options.unread) query.set('unread', 'true');
    }
    if (options.unacknowledged !== undefined) {
      if (typeof options.unacknowledged !== 'boolean')
        throw new ApiError('invalid_request', 'The inbox filter is invalid.');
      if (options.unacknowledged) query.set('unacknowledged', 'true');
    }
    const value = await this.finiteGet(
      withQuery(this.projectRoute(`inbox/${encodeURIComponent(worker)}/snapshot`), query),
      signal,
      worker,
    );
    if (
      !conforms(value, 'InboxSnapshot') ||
      !cursor(value.event_cursor) ||
      !validPage(value.inbox, defaultLimit(options)) ||
      !value.inbox.items.every((item) => validInboxItem(item, worker))
    )
      throw new ApiError('invalid_response', 'The service returned an invalid inbox snapshot.');
    return value as unknown as InboxSnapshot;
  }

  async presentation(signal?: AbortSignal): Promise<PresentationSnapshot> {
    const value = await this.finiteGet(this.projectRoute('presentation'), signal, undefined, maxBytes, assessmentJSON);
    if (!validPresentationSnapshot(value, this.projectId))
      throw new ApiError('invalid_response', 'The service returned an invalid presentation snapshot.');
    return value;
  }
  async presentationRevision(revision: number, signal?: AbortSignal): Promise<PresentationRevision> {
    if (!positive(revision)) throw new ApiError('invalid_request', 'Select a positive presentation revision.');
    const value = await this.finiteGet(
      this.projectRoute(`presentation/history/${revision}`),
      signal,
      undefined,
      maxBytes,
      assessmentJSON,
    );
    if (
      !conforms(value, 'PresentationRevision') ||
      value.revision !== revision ||
      !id(value.actor_id) ||
      !assessmentTime(value.created_at) ||
      !validPresentation(value.state, this.projectId) ||
      value.state.revision !== revision ||
      value.state.updated_at !== value.created_at
    )
      throw new ApiError('invalid_response', 'The service returned an invalid presentation revision.');
    return value as unknown as PresentationRevision;
  }
  async watchProjectMetadata(
    initial: PresentationSnapshot,
    callbacks: EventWatchCallbacks<PresentationSnapshot, ProjectMetadataPage>,
    signal: AbortSignal,
  ): Promise<void> {
    this.ensureOpen();
    if (!validPresentationSnapshot(initial, this.projectId))
      throw new ApiError('invalid_request', 'Use a verified presentation snapshot.');
    this.activeMetadataWatch?.abort();
    const controller = new AbortController();
    this.activeMetadataWatch = controller;
    const abort = () => controller.abort();
    if (signal.aborted || this.session.signal.aborted) controller.abort();
    else {
      signal.addEventListener('abort', abort, { once: true });
      this.session.signal.addEventListener('abort', abort, { once: true });
    }
    let first: PresentationSnapshot | undefined = initial;
    try {
      await runEventWatch<PresentationSnapshot, ProjectMetadataPage>(
        {
          event: 'project-events',
          snapshot: (selected) => {
            if (first) {
              const value = first;
              first = undefined;
              return Promise.resolve(value);
            }
            return this.presentation(selected);
          },
          snapshotCursor: (value) => value.event_cursor,
          openStream: (after, selected) => this.openEventStream('project-events', after, 25, selected),
          readFailure: async (response, selected) => {
            const request = requestBudget([selected], 5000);
            try {
              return await readFailure(response, request.signal);
            } finally {
              request.close();
            }
          },
          decodePage: (data) => {
            const value = assessmentJSON(data);
            if (!validMetadataPage(value, 25))
              throw new ApiError('invalid_response', 'The project event page is invalid.');
            return value;
          },
          pageCursor: (page) => page.event_cursor,
          substantive: (page) => page.items.length > 0,
          parseStreamError: (data) => {
            try {
              return serverError(assessmentJSON(data), 0);
            } catch {
              return new ApiError('invalid_response', 'The project stream error is invalid.');
            }
          },
        },
        callbacks,
        controller.signal,
      );
    } finally {
      signal.removeEventListener('abort', abort);
      this.session.signal.removeEventListener('abort', abort);
      if (this.activeMetadataWatch === controller) this.activeMetadataWatch = undefined;
    }
  }
  async watchMessages(
    worker: string,
    options: InboxOptions,
    callbacks: WatchCallbacks,
    signal: AbortSignal,
  ): Promise<void> {
    this.ensureOpen();
    if (!id(worker)) throw new ApiError('invalid_request', 'The inbox worker is invalid.');
    pageOptions(options);
    if (
      (options.unread !== undefined && typeof options.unread !== 'boolean') ||
      (options.unacknowledged !== undefined && typeof options.unacknowledged !== 'boolean')
    )
      throw new ApiError('invalid_request', 'The inbox filter is invalid.');
    if (signal.aborted || this.session.signal.aborted) return;
    this.activeWatch?.abort();
    const controller = new AbortController();
    this.activeWatch = controller;
    const abort = () => controller.abort();
    if (signal.aborted || this.session.signal.aborted) controller.abort();
    else {
      signal.addEventListener('abort', abort, { once: true });
      this.session.signal.addEventListener('abort', abort, { once: true });
    }
    const source: MessageWatchSource = {
      projectId: this.projectId,
      snapshot: (target, page, selectedSignal) => this.snapshot(target, page, selectedSignal),
      openStream: (target, after, limit, selectedSignal) =>
        this.openEventStream('message-events', after, limit, selectedSignal, target),
      readFailure: async (response, selectedSignal) => {
        const request = requestBudget([selectedSignal], 5000);
        try {
          return await readFailure(response, request.signal);
        } catch (error) {
          throw this.transportError(error, request.expired(), request.signal);
        } finally {
          request.close();
        }
      },
      validatePage: (value, target, limit) => validateMessageEventPage(value, this.projectId, target, limit),
      parseStreamError: (data) => {
        try {
          return serverError(JSON.parse(data) as unknown, 0);
        } catch {
          return new ApiError('invalid_response', 'The event stream returned an invalid error.');
        }
      },
    };
    try {
      if (!this.verifiedInstanceId) await this.connect(controller.signal);
      await runMessageWatch(source, worker, options, callbacks, controller.signal);
    } finally {
      signal.removeEventListener('abort', abort);
      this.session.signal.removeEventListener('abort', abort);
      if (this.activeWatch === controller) this.activeWatch = undefined;
    }
  }

  private projectRoute(suffix: string): string {
    return `/api/v1/projects/${encodeURIComponent(this.projectId)}${suffix ? `/${suffix}` : ''}`;
  }
  private async finiteGet(
    path: string,
    signal?: AbortSignal,
    worker?: string,
    responseMaxBytes = maxBytes,
    decode: (text: string) => unknown = JSON.parse,
    operationWait = false,
  ): Promise<unknown> {
    this.ensureOpen();
    const request = requestBudget([signal, this.session.signal], 5000);
    try {
      if (!this.verifiedInstanceId)
        throw new ApiError('not_connected', 'Connect to the selected project before reading data.');
      return await this.getJson(
        path,
        this.verifiedInstanceId,
        request.signal,
        worker,
        responseMaxBytes,
        decode,
        operationWait,
      );
    } catch (error) {
      throw this.transportError(error, request.expired(), request.signal);
    } finally {
      request.close();
    }
  }
  private async getJson(
    path: string,
    instanceId: string | undefined,
    signal: AbortSignal,
    worker?: string,
    responseMaxBytes = maxBytes,
    decode: (text: string) => unknown = JSON.parse,
    operationWait = false,
  ): Promise<unknown> {
    const headers = this.readHeaders(path, instanceId, worker);
    if (operationWait) {
      headers.set('X-FC-Operation-Wait', '5');
      headers.set('X-FC-Review-Queue-Details', 'v2');
    }
    const response = await fetch(urlFor(path), {
      method: 'GET',
      headers,
      redirect: 'error',
      credentials: this.browserSessionID ? 'same-origin' : 'omit',
      cache: 'no-store',
      signal,
    });
    if (!response.ok) throw await readFailure(response, signal);
    return readJson(response, signal, responseMaxBytes, decode);
  }
  private readHeaders(path: string, instanceId?: string, worker?: string): Headers {
    const headers = this.headers(instanceId, worker);
    if (inboxOriginReadPath(path, this.projectRoute(''))) headers.set('X-FC-Inbox-Origin', 'controller-v1');
    if (path.startsWith(this.projectRoute('reviews/'))) headers.set('X-FC-Review-Start', 'v2');
    if (path.startsWith(this.projectRoute('reviews/queue') + '?')) headers.set('X-FC-Queue-Topology', 'v1');
    if (path.startsWith(this.projectRoute('reviews/rounds/progress') + '?'))
      headers.set('X-FC-Review-Fix-Status', 'v2');
    return headers;
  }
  private headers(instanceId?: string, worker?: string): Headers {
    const value = new Headers({ Accept: 'application/json' });
    if (this.browserSessionID) value.set('X-FC-Browser-Session', this.browserSessionID);
    else value.set('Authorization', `Bearer ${this.token}`);
    if (instanceId) value.set('X-FC-Instance', instanceId);
    if (worker) value.set('X-FC-Worker', worker);
    return value;
  }
  private async openEventStream(
    feed: string,
    after: string,
    limit: number,
    signal: AbortSignal,
    worker?: string,
  ): Promise<{ response: Response; close: () => void; signal: AbortSignal }> {
    if (
      (worker !== undefined && !id(worker)) ||
      !cursor(after) ||
      !Number.isInteger(limit) ||
      limit < 1 ||
      limit > maxItems
    )
      throw new ApiError('invalid_request', 'The event stream request is invalid.');
    if (!this.verifiedInstanceId)
      throw new ApiError('not_connected', 'Connect to the selected project before watching messages.');
    const controller = new AbortController();
    this.streamConnections.add(controller);
    const abort = () => controller.abort();
    if (signal.aborted) controller.abort();
    else signal.addEventListener('abort', abort, { once: true });
    let expired = false;
    const timer = setTimeout(() => {
      expired = true;
      controller.abort();
    }, 5000);
    try {
      const query = new URLSearchParams({ cursor: after, limit: String(limit) });
      const path = `${this.projectRoute(`${feed}/stream`)}?${query}`;
      const response = await fetch(urlFor(path), {
        method: 'GET',
        headers: this.readHeaders(path, this.verifiedInstanceId, worker),
        redirect: 'error',
        credentials: this.browserSessionID ? 'same-origin' : 'omit',
        cache: 'no-store',
        signal: controller.signal,
      });
      clearTimeout(timer);
      return {
        response,
        signal: controller.signal,
        close: () => {
          signal.removeEventListener('abort', abort);
          this.streamConnections.delete(controller);
          controller.abort();
        },
      };
    } catch (error) {
      clearTimeout(timer);
      signal.removeEventListener('abort', abort);
      this.streamConnections.delete(controller);
      const reason = controller.signal.reason;
      if (controller.signal.aborted && reason instanceof ApiError && reason.code === 'stream_retired') throw reason;
      throw this.transportError(error, expired, controller.signal);
    }
  }
  private transportError(error: unknown, timedOut: boolean, signal: AbortSignal): ApiError {
    if (error instanceof ApiError) return error;
    if (timedOut) return new ApiError('deadline_exceeded', 'The service request exceeded its five-second deadline.');
    if (signal.aborted) return new ApiError('cancelled', 'The service request was cancelled.');
    return new ApiError('connection_failed', 'The service could not be reached.');
  }
  private ensureOpen(): void {
    if (this.closed) throw new ApiError('cancelled', 'This service session is closed.');
  }
}

function obligationID(value: unknown): value is string {
  return typeof value === 'string' && /^adoption_obligation_[a-f0-9]{32}$/u.test(value);
}
function obligationPulls(value: unknown, original = false): value is number[] {
  return (
    Array.isArray(value) &&
    (!original || value.length > 0) &&
    value.length <= (original ? 100 : 101) &&
    value.every(pullNumber) &&
    new Set(value).size === value.length
  );
}
function validRoutedFindingsPage(
  value: unknown,
  project: string,
  options: ReviewRoutedFindingsOptions,
): value is ReviewRoutedFindingsPage {
  if (
    !record(value) ||
    !keys(value, ['project_id', 'view', 'pull_number', 'counts', 'items', 'has_more'], ['cursor']) ||
    value.project_id !== project ||
    value.view !== (options.pullNumber === undefined ? 'attention' : 'pull') ||
    value.pull_number !== (options.pullNumber ?? 0) ||
    typeof value.has_more !== 'boolean' ||
    (value.cursor !== undefined && !cursor(value.cursor)) ||
    (value.has_more && !value.cursor)
  )
    return false;
  const counts = value.counts;
  if (
    !record(counts) ||
    !keys(counts, ['open', 'fixed', 'rejected', 'resolved']) ||
    !Object.values(counts).every(nonnegative) ||
    !Array.isArray(value.items) ||
    value.items.length > (options.limit ?? 20)
  )
    return false;
  const ids = new Set<string>();
  const shown = { open: 0, fixed: 0, rejected: 0, resolved: 0 };
  for (const item of value.items) {
    if (
      !record(item) ||
      !keys(
        item,
        ['id', 'kind', 'state', 'source_pull_numbers', 'target_state', 'title', 'revision', 'created_at'],
        ['target_pull_number', 'source_evidence_id'],
      ) ||
      !['native', 'carried'].includes(String(item.kind)) ||
      !['open', 'fixed', 'rejected', 'resolved'].includes(String(item.state)) ||
      !['open', 'closed', 'merged', 'unknown', 'unassigned'].includes(String(item.target_state)) ||
      !positive(item.revision) ||
      !assessmentTime(item.created_at) ||
      !checkpointText(item.title, 1024, true) ||
      !Array.isArray(item.source_pull_numbers) ||
      item.source_pull_numbers.length > 100 ||
      !item.source_pull_numbers.every(pullNumber) ||
      new Set(item.source_pull_numbers).size !== item.source_pull_numbers.length ||
      (item.target_pull_number !== undefined && !pullNumber(item.target_pull_number))
    )
      return false;
    if (
      item.kind === 'native'
        ? typeof item.id !== 'string' ||
          !/^review_route_[a-f0-9]{32}$/u.test(item.id) ||
          !reviewEvidenceID(item.source_evidence_id) ||
          item.source_pull_numbers.length !== 1 ||
          (item.target_pull_number === undefined && item.target_state !== 'unassigned') ||
          item.state === 'resolved'
        : !obligationID(item.id) ||
          item.source_evidence_id !== undefined ||
          !['open', 'resolved'].includes(String(item.state))
    )
      return false;
    if (
      (item.target_state === 'unassigned' && item.target_pull_number !== undefined) ||
      (['open', 'closed', 'merged'].includes(String(item.target_state)) && item.target_pull_number === undefined) ||
      ids.has(String(item.id))
    )
      return false;
    ids.add(String(item.id));
    shown[item.state as keyof typeof shown]++;
    if (
      options.pullNumber !== undefined &&
      item.kind === 'native' &&
      item.target_pull_number !== options.pullNumber &&
      !item.source_pull_numbers.includes(options.pullNumber)
    )
      return false;
    if (options.pullNumber === undefined && (item.state !== 'open' || item.target_state === 'open')) return false;
  }
  if (options.pullNumber === undefined && (counts.fixed !== 0 || counts.rejected !== 0 || counts.resolved !== 0))
    return false;
  return (Object.keys(shown) as Array<keyof typeof shown>).every((state) => Number(counts[state]) >= shown[state]);
}
function validRoutedFindingDetail(
  value: unknown,
  project: string,
  selected: string,
): value is ReviewRoutedFindingDetail {
  if (
    !record(value) ||
    !keys(value, ['route', 'source_anchor', 'source_finding']) ||
    !record(value.route) ||
    !record(value.source_anchor) ||
    !record(value.source_finding)
  )
    return false;
  const route = value.route,
    anchor = value.source_anchor,
    finding = value.source_finding;
  if (
    route.id !== selected ||
    route.project_id !== project ||
    !positive(route.repository_id) ||
    !reviewEvidenceID(route.source_evidence_id) ||
    !nonnegative(route.finding) ||
    !pullNumber(route.source_pull_number) ||
    !(route.target_pull_number === 0 || pullNumber(route.target_pull_number)) ||
    route.source_pull_number === route.target_pull_number ||
    !positive(route.revision) ||
    !['active', 'superseded'].includes(String(route.state)) ||
    !['unadjudicated', 'accepted', 'rejected'].includes(String(route.disposition))
  )
    return false;
  if (
    ![route.source_head_sha, anchor.candidate_sha, anchor.base_sha, anchor.merge_base_sha].every(
      (item) => typeof item === 'string' && /^[a-f0-9]{40}$/u.test(item),
    ) ||
    !sha(anchor.parent_sha) ||
    !nonnegative(anchor.parent_pull_number) ||
    anchor.repository_id !== route.repository_id ||
    anchor.pull_number !== route.source_pull_number ||
    anchor.candidate_sha !== route.source_head_sha ||
    !checkpointText(anchor.repository, 256, true) ||
    !checkpointText(anchor.base_ref, 256, true) ||
    typeof anchor.patch_sha256 !== 'string' ||
    !/^[a-f0-9]{64}$/u.test(anchor.patch_sha256) ||
    !assessmentTime(anchor.observed_at)
  )
    return false;
  if (
    !checkpointText(route.routing_reason, 2048, true) ||
    !id(route.routing_actor_id) ||
    !checkpointText(route.reason, 2048, false) ||
    !checkpointText(route.actor_id, 128, false) ||
    !maybeTimestamp(route.decided_at) ||
    !sha(route.fix_sha) ||
    !checkpointText(route.proof_note, 2048, false) ||
    !maybeTimestamp(route.fixed_at) ||
    !assessmentTime(route.created_at) ||
    !assessmentTime(route.updated_at)
  )
    return false;
  if (
    (route.fix_sha !== '' && (route.disposition !== 'accepted' || !route.proof_note || !route.fixed_at)) ||
    (route.fix_sha === '' && (route.proof_note !== '' || route.fixed_at !== ''))
  )
    return false;
  return (
    finding.finding === route.finding &&
    checkpointText(finding.title, maxCLIFindingTitleBytes, true) &&
    checkpointText(finding.detail, 16 << 10, false) &&
    ['info', 'low', 'medium', 'high', 'critical', 'unknown'].includes(String(finding.severity)) &&
    checkpointText(finding.path, 1024, false) &&
    nonnegative(finding.start_line) &&
    nonnegative(finding.end_line)
  );
}
function validObligationItem(value: unknown, number: number): boolean {
  return (
    record(value) &&
    keys(value, ['id', 'namespace', 'source_key', 'kind', 'status', 'revision', 'affected_pull_numbers']) &&
    obligationID(value.id) &&
    checkpointText(value.namespace, 200, true) &&
    checkpointText(value.source_key, 512, true) &&
    ['finding', 'route', 'result'].includes(String(value.kind)) &&
    value.status === 'open' &&
    positive(value.revision) &&
    obligationPulls(value.affected_pull_numbers) &&
    value.affected_pull_numbers.includes(number)
  );
}
function validObligationDetail(value: unknown, project: string, selected: string): boolean {
  if (
    !record(value) ||
    !keys(
      value,
      [
        'id',
        'project_id',
        'source',
        'source_revision',
        'original',
        'affected_pull_numbers',
        'status',
        'revision',
        'actor_id',
        'worker_id',
        'created_at',
        'resolution',
      ],
      ['retarget'],
    ) ||
    value.id !== selected ||
    value.project_id !== project ||
    !positive(value.source_revision) ||
    !positive(value.revision) ||
    !id(value.actor_id) ||
    !id(value.worker_id) ||
    !assessmentTime(value.created_at) ||
    !['open', 'resolved'].includes(String(value.status))
  )
    return false;
  const source = value.source,
    original = value.original;
  if (
    !record(source) ||
    !keys(source, ['namespace', 'repository_id', 'snapshot_sha256']) ||
    !checkpointText(source.namespace, 200, true) ||
    !positive(source.repository_id) ||
    typeof source.snapshot_sha256 !== 'string' ||
    !/^[a-f0-9]{64}$/u.test(source.snapshot_sha256) ||
    !record(original) ||
    !keys(original, ['source_key', 'kind', 'affected_pull_numbers', 'summary', 'evidence', 'original_status']) ||
    !checkpointText(original.source_key, 512, true) ||
    !['finding', 'route', 'result'].includes(String(original.kind)) ||
    !obligationPulls(original.affected_pull_numbers, true) ||
    !checkpointText(original.summary, 16 << 10, true) ||
    !Array.isArray(original.evidence) ||
    original.evidence.length > 100 ||
    !original.evidence.every((x) => checkpointText(x, 4096, true)) ||
    !['open', 'pending'].includes(String(original.original_status))
  )
    return false;
  if (!obligationPulls(value.affected_pull_numbers)) return false;
  const retarget = value.retarget;
  if (retarget !== undefined) {
    if (
      original.kind !== 'route' ||
      !record(retarget) ||
      !keys(retarget, ['revision', 'target_pull_number', 'reason', 'actor_id', 'worker_id', 'changed_at']) ||
      !positive(retarget.revision) ||
      retarget.revision < 2 ||
      !(retarget.target_pull_number === 0 || pullNumber(retarget.target_pull_number)) ||
      !checkpointText(retarget.reason, 4096, true) ||
      !id(retarget.actor_id) ||
      !id(retarget.worker_id) ||
      !assessmentTime(retarget.changed_at) ||
      (retarget.target_pull_number !== 0 &&
        !value.affected_pull_numbers.includes(Number(retarget.target_pull_number))) ||
      retarget.revision !== Number(value.revision) - (value.status === 'resolved' ? 1 : 0)
    )
      return false;
  } else if (
    value.revision !== (value.status === 'resolved' ? 2 : 1) ||
    JSON.stringify(value.affected_pull_numbers) !== JSON.stringify(original.affected_pull_numbers)
  )
    return false;
  const resolution = value.resolution;
  return value.status === 'open'
    ? resolution === null
    : record(resolution) &&
        keys(resolution, ['revision', 'reason', 'evidence', 'actor_id', 'worker_id', 'resolved_at']) &&
        resolution.revision === value.revision &&
        checkpointText(resolution.reason, 8192, true) &&
        Array.isArray(resolution.evidence) &&
        resolution.evidence.length <= 100 &&
        resolution.evidence.every((x) => checkpointText(x, 4096, true)) &&
        id(resolution.actor_id) &&
        id(resolution.worker_id) &&
        assessmentTime(resolution.resolved_at);
}
