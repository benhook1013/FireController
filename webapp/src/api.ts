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
  WorkerRoleBrief,
  ProjectRole,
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
  JobProgressEntry,
  JobUpdate,
  JobChecklist,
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
import type { ReviewDeferredOptions, ReviewDeferredPage } from './review-deferred-findings';
import type { HostedUnreadComments } from './review-hosted-unread';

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

export type ProjectRecord = {
  id: string;
  handle: string;
  name: string;
  repository: string;
  github_repository_id: number;
  archived_at?: string;
};
export type ProjectCredential = {
  id: string;
  label?: string;
  kind: 'personal' | 'connector';
  permissions: string[];
  worker_ids?: string[];
  oauth_client?: string;
  yours?: boolean;
  other_projects?: string[];
};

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

// The named lock is scoped by the browser to this origin, across documents.
// An already-held lease is explicit: independent calls in the same tab must
// wait just like calls from another tab.
export interface BrowserCookieLease {
  readonly browserCookieLease: unique symbol;
}
const activeCookieLeases = new WeakSet<BrowserCookieLease>();
const cookieLockName = 'firecontroller:browser-session-cookie';

export function withBrowserCookieLock<T>(
  signal: AbortSignal | undefined,
  callback: (lease: BrowserCookieLease) => Promise<T>,
  lease?: BrowserCookieLease,
): Promise<T> {
  if (signal?.aborted) return Promise.reject(new ApiError('cancelled', 'The browser session operation was cancelled.'));
  if (lease && activeCookieLeases.has(lease)) return callback(lease);
  const operate = async () => {
    const acquired = {} as BrowserCookieLease;
    activeCookieLeases.add(acquired);
    try {
      return await callback(acquired);
    } finally {
      activeCookieLeases.delete(acquired);
    }
  };
  // Node unit clients have no browser cookie jar. Every actual browser must
  // coordinate through Web Locks; never substitute tab-local storage or a
  // lock which other documents cannot see.
  if (typeof window === 'undefined') return operate();
  if (!navigator.locks?.request)
    return Promise.reject(
      new ApiError(
        'browser_lock_unavailable',
        'Open the service in a secure browser that supports Web Locks to change browser sign-in.',
      ),
    );
  // Queue admission has its own bounded wait. It must not cancel a lease
  // already held or truncate the running operation's own transport budget.
  const queued = requestBudget([signal], 10000);
  return navigator.locks
    .request(cookieLockName, { mode: 'exclusive', signal: queued.signal }, () => {
      queued.close();
      return operate();
    })
    .catch((error: unknown) => {
      if (signal?.aborted && !(error instanceof ApiError))
        throw new ApiError('cancelled', 'The browser session operation was cancelled.');
      if (queued.expired() && !(error instanceof ApiError))
        throw new ApiError('timeout', 'Another tab is still changing browser sign-in.');
      throw error;
    })
    .finally(queued.close);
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
// A page that says it has more must carry the cursor to fetch it.
function validPage(
  value: unknown,
): value is Record<string, unknown> & { items: unknown[]; has_more: boolean; cursor?: string } {
  return (
    record(value) &&
    Array.isArray(value.items) &&
    typeof value.has_more === 'boolean' &&
    (value.cursor === undefined || typeof value.cursor === 'string') &&
    (!value.has_more || !!value.cursor)
  );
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

// Response validators check what the browser needs, not the server's rules.
// The service is authoritative for its data: counts, revisions, text format,
// timestamps, size limits and cross-field consistency are not re-checked here.
// A response must match its generated Go shape (conforms), carry the closed
// value sets the TypeScript types narrow to, and belong to the project, worker,
// job or snapshot that was requested. Page continuity and event-stream order
// are kept because pagination and cursor handling depend on them.
const reviewChannels = ['cli', 'hosted', 'manual', 'subagent'];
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
const severities = ['info', 'low', 'medium', 'high', 'critical', 'unknown'];
const findingDispositions = ['unadjudicated', 'accepted', 'routed', 'rejected', 'deferred'];
const routeDispositions = ['unadjudicated', 'accepted', 'rejected', 'deferred'];
const noteKinds = ['reminder', 'source'];
const noteStatuses = ['pending', 'consumed', 'dismissed'];
const mapKinds = ['workstream', 'return_point', 'section'];

function validProject(value: unknown, expected: string): value is Project {
  // An authenticated address lookup may use an enabled legacy publication
  // alias. The service resolves and authorizes it; only the initial address
  // lookup can adopt its canonical ID. Opaque selectors and resumed sessions
  // remain pinned to their existing identity.
  const publicationAlias = /^[a-z0-9](?:[a-z0-9-]{0,62}[a-z0-9])?$/u.test(expected);
  return (
    conforms(value, 'Project') &&
    (value.id === expected || value.handle === expected || (publicationAlias && value.handle !== undefined))
  );
}
function validWorker(value: unknown, projectId: string): value is Worker {
  return conforms(value, 'Worker') && value.project_id === projectId;
}
function validSummary(value: unknown): value is JobSummary {
  return conforms(value, 'JobSummary') && jobStatuses.has(value.status);
}
// The full board renders brief previews and checklists; the cards view omits them.
function validDelivery(value: unknown, project: string, cards: boolean): value is DeliverySnapshot {
  return (
    conforms(value, 'DeliverySnapshot') &&
    validPage(value.workers) &&
    validPage(value.jobs) &&
    value.workers.items.every((worker) => worker.project_id === project) &&
    value.jobs.items.every(
      (job) =>
        jobStatuses.has(job.status) &&
        (job.summary === undefined || job.summary.job_id === job.id) &&
        (cards ||
          (job.brief_preview !== undefined &&
            job.brief_preview_truncated !== undefined &&
            job.checklist !== undefined)),
    )
  );
}
function validJob(value: unknown, projectId: string): value is Job {
  return (
    conforms(value, 'Job') &&
    value.project_id === projectId &&
    jobStatuses.has(value.status) &&
    validNotePage(value.notes, 5, projectId, { job_id: value.id })
  );
}
function validProgressEntry(value: unknown, project: string, job: string): value is JobProgressEntry {
  return conforms(value, 'JobProgressEntry') && value.project_id === project && value.job_id === job;
}
function validCheckpoint(value: unknown, projectId: string, jobId: string): value is Checkpoint {
  return conforms(value, 'Checkpoint') && value.project_id === projectId && value.job_id === jobId;
}
function validJobUpdate(value: unknown, projectId: string, jobId: string): value is JobUpdate {
  return conforms(value, 'JobUpdate') && value.project_id === projectId && value.job_id === jobId;
}
function validChecklistHistoryEntry(value: unknown): value is ChecklistHistoryEntry {
  return conforms(value, 'ChecklistHistoryEntry');
}

// Request-side cursor check; the service issues cursors without whitespace.
function coordinationQuery(options: PageOptions): URLSearchParams {
  const query = pageOptions(options);
  if (
    options.cursor !== undefined &&
    (!contentText(options.cursor, 4096) || !withinBytes(options.cursor, 4096) || /\s/u.test(options.cursor))
  )
    throw new ApiError('invalid_request', 'The page cursor is invalid.');
  return query;
}
function validWorkerPrimary(value: unknown, worker: string): value is WorkerPrimary {
  return conforms(value, 'WorkerPrimary') && value.worker_id === worker;
}
function validWorkerPause(value: unknown, worker: string): value is WorkerPause {
  return conforms(value, 'WorkerPause') && value.worker_id === worker;
}
function validQueuePriority(value: unknown, project: string): value is ReviewQueuePrioritySettings {
  return conforms(value, 'ReviewQueuePrioritySettings') && value.project_id === project;
}
function validPullScheduling(value: unknown, project: string, number?: number): value is PullScheduling {
  return (
    conforms(value, 'PullScheduling') &&
    value.project_id === project &&
    (number === undefined || value.pull_number === number)
  );
}
function validReviewScheduling(value: unknown, project: string): value is ReviewScheduling {
  return (
    conforms(value, 'ReviewScheduling') &&
    value.project_id === project &&
    value.paused_pulls.every((item) => item.project_id === project) &&
    (value.reason === undefined || ['authorizer_unavailable', 'provider_hold'].includes(value.reason))
  );
}
function validNoteSummary(value: unknown, project: string, history = false): value is NoteSummary | NoteHistorySummary {
  return (
    conforms(value, history ? 'NoteHistorySummary' : 'NoteSummary') &&
    (value as NoteSummary).project_id === project &&
    noteKinds.includes((value as NoteSummary).kind) &&
    noteStatuses.includes((value as NoteSummary).status)
  );
}
function noteTimeKey(value: string): string | undefined {
  if (!timestamp(value) || !/^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d{1,9})?Z$/u.test(value)) return undefined;
  const [seconds, fraction = ''] = value.slice(0, -1).split('.');
  return `${seconds}.${fraction.padEnd(9, '0')}`;
}
function validNotePage(
  value: unknown,
  limit: number,
  project: string,
  options: NoteOptions,
): value is Page<NoteSummary> {
  if (
    !validPage(value) ||
    value.items.length > limit ||
    (value.cursor !== undefined &&
      (!cursor(value.cursor) || !withinBytes(value.cursor, 4096) || /\s/u.test(value.cursor))) ||
    (value.has_more ? value.items.length === 0 : value.cursor !== undefined)
  )
    return false;
  const seen = new Set<string>();
  let previous: { time: string; id: string } | undefined;
  for (const item of value.items) {
    if (
      !validNoteSummary(item, project) ||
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
      return false;
    const at = noteTimeKey(item.created_at);
    if (!at || (previous && (at > previous.time || (at === previous.time && item.id >= previous.id)))) return false;
    seen.add(item.id);
    previous = { time: at, id: item.id };
  }
  return true;
}
function validNote(value: unknown, project: string, expected: string, history = false): value is Note | NoteRevision {
  return (
    conforms(value, history ? 'NoteRevision' : 'Note') &&
    (value as Note).id === expected &&
    (value as Note).project_id === project &&
    noteKinds.includes((value as Note).kind) &&
    noteStatuses.includes((value as Note).status)
  );
}

// Stored HTTP link text stays readable even when browser URL parsing differs
// from the service parser. Navigation applies the stricter check in projectMapURL.
export function projectMapURL(value: unknown): value is string {
  if (typeof value !== 'string' || !/^https?:\/\//iu.test(value) || /\p{White_Space}/u.test(value)) return false;
  try {
    const url = new URL(value);
    return (url.protocol === 'https:' || url.protocol === 'http:') && !!url.hostname && !url.username && !url.password;
  } catch {
    return false;
  }
}
function validMapSummary(value: unknown): value is ProjectMapSummary {
  return conforms(value, 'ProjectMapSummary') && mapKinds.includes(value.kind);
}
function validMapEntry(value: unknown, project: string, expected: string): value is ProjectMapEntry {
  return (
    conforms(value, 'ProjectMapEntry') &&
    value.id === expected &&
    value.project_id === project &&
    mapKinds.includes(value.kind)
  );
}
function mapPageQuery(options: PageOptions): URLSearchParams {
  return pageOptions({ ...options, limit: options.limit ?? 25 });
}
function validMapHistory(value: unknown): value is ProjectMapHistorySummary {
  return conforms(value, 'ProjectMapHistorySummary');
}
function reviewEvidenceID(value: unknown): value is string {
  return typeof value === 'string' && /^review_evidence_[a-f0-9]{32}$/u.test(value);
}
// JSON.parse alone loses duplicate keys. This bounded response additionally
// checks the original tokens, including escaped aliases, before accepting it.
export interface HealthIssue {
  id: string;
  kind: string;
  subject?: string;
  severity: 'warning' | 'critical';
  state: 'open' | 'resolved';
  first_seen_at: string;
  last_seen_at: string;
  detail: string;
}
export interface HealthTriage {
  reference?: string;
  pull_number?: number;
  channel?: string;
  fault_class?: string;
  likely_cause: string;
  github_answers: string[];
  review_answers: string[];
  deploys: string[];
  earlier_this_week: string[];
  log_lines: string[];
}
export interface HealthIssueDetail extends HealthIssue {
  triage?: HealthTriage;
}
export interface HealthIssueList {
  visible: boolean;
  operations_home_project_id?: string;
  operators_configured: boolean;
  issues: HealthIssue[];
  // Agent work waits blocking the front of a queue, past several owner
  // reminders. Not health issues; never critical.
  stuck_work?: StuckWork[];
}
export interface StuckWork {
  project_id: string;
  project_name: string;
  pull_number: number;
  detail: string;
  since: string;
  reminders: number;
  // No review owner: nobody is reminded, so it is listed at once.
  unowned?: boolean;
}
function validHealthIssueList(value: unknown): value is HealthIssueList {
  if (!value || typeof value !== 'object') return false;
  const list = value as Record<string, unknown>;
  return (
    typeof list.visible === 'boolean' &&
    typeof list.operators_configured === 'boolean' &&
    (list.operations_home_project_id === undefined || typeof list.operations_home_project_id === 'string') &&
    (list.stuck_work === undefined ||
      (Array.isArray(list.stuck_work) &&
        list.stuck_work.every((item) => {
          const work = item as Record<string, unknown>;
          return (
            Boolean(item) &&
            typeof work.project_id === 'string' &&
            typeof work.project_name === 'string' &&
            typeof work.pull_number === 'number' &&
            typeof work.detail === 'string' &&
            typeof work.since === 'string' &&
            typeof work.reminders === 'number' &&
            (work.unowned === undefined || typeof work.unowned === 'boolean')
          );
        }))) &&
    Array.isArray(list.issues) &&
    list.issues.every((item) => {
      const issue = item as Record<string, unknown>;
      return (
        Boolean(item) &&
        typeof issue.id === 'string' &&
        typeof issue.kind === 'string' &&
        (issue.subject === undefined || typeof issue.subject === 'string') &&
        (issue.severity === 'warning' || issue.severity === 'critical') &&
        (issue.state === 'open' || issue.state === 'resolved') &&
        typeof issue.first_seen_at === 'string' &&
        typeof issue.detail === 'string'
      );
    })
  );
}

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
    if (!record(pull)) return;
    for (const key of ['merged_at', 'closed_at']) {
      const value = pull[key];
      if (typeof value !== 'string' || !value.includes(',')) continue;
      const normalized = value.replace(',', '.');
      // Go accepts a fractional comma; display the same retained instant in the
      // spelling understood by Date without changing history or other fields.
      if (timestamp(normalized)) pull[key] = normalized;
    }
  };
  if (record(value)) {
    if (Array.isArray(value.items)) value.items.forEach(normalize);
    normalize(value.pull);
  }
  return value;
}

function validPolicyAssessment(value: unknown, project: string, evidence: string): value is ReviewPolicyAssessment {
  return (
    conforms(value, 'ReviewPolicyAssessment') &&
    value.project_id === project &&
    value.evidence_id === evidence &&
    value.source === 'captured_comparison' &&
    ['sufficient', 'held', 'unconfigured'].includes(value.state) &&
    value.channels.every((item) => item.channel === 'cli' || item.channel === 'hosted')
  );
}
function validSourceThreadReadiness(value: unknown, project: string, number: number): value is ReviewSourceReadiness {
  return (
    conforms(value, 'ReviewSourceReadiness') &&
    value.project_id === project &&
    value.target.pull_number === number &&
    githubRepositoryURL(value.target.repository_name) !== undefined
  );
}
function pullNumber(value: unknown): value is number {
  return Number.isSafeInteger(value) && Number(value) > 0 && Number(value) <= 2147483647;
}
function nonnegative(value: unknown): value is number {
  return Number.isSafeInteger(value) && Number(value) >= 0;
}
function reviewSnapshotID(value: unknown): value is string {
  return typeof value === 'string' && /^review_snapshot_[a-f0-9]{32}$/u.test(value);
}
function validReviewSnapshot(value: ReviewSnapshot, project: string, expected?: string): boolean {
  return value.project_id === project && (expected === undefined || value.snapshot_id === expected);
}
function validReviewRun(value: unknown, number?: number): value is ReviewRunSummary {
  return (
    conforms(value, 'ReviewRunSummary') &&
    (number === undefined || value.pull_number === number) &&
    reviewChannels.includes(value.channel) &&
    reviewOutcomes.has(value.outcome)
  );
}
function validReviewAttempt(value: unknown): value is ReviewAttemptSummary {
  return (
    conforms(value, 'ReviewAttemptSummary') &&
    reviewChannels.includes(value.channel) &&
    reviewAttemptStates.has(value.state)
  );
}
function validReviewAttemptItem(value: unknown): value is ReviewAttemptItem {
  return conforms(value, 'ReviewAttemptItem') && validReviewAttempt(value);
}
function validObservationHealth(value: unknown): boolean {
  return (
    conforms(value, 'ReviewPullObservationHealth') &&
    ['not_enrolled', 'unavailable', 'waiting', 'current', 'comparison_changed', 'overdue', 'retrying'].includes(
      value.state,
    ) &&
    (value.ci_gate_state === undefined ||
      ['unknown', 'pending', 'success', 'failure', 'not_required'].includes(value.ci_gate_state)) &&
    (value.ci_failed_checks === undefined ||
      (value.ci_required_checks !== undefined && value.ci_failed_checks <= value.ci_required_checks))
  );
}
function validObserver(value: unknown): boolean {
  return conforms(value, 'ReviewObserverHealth') && ['running', 'unavailable', 'unconfigured'].includes(value.state);
}
function validReviewPull(value: unknown): value is ReviewPullSummary {
  return (
    conforms(value, 'ReviewPullSummary') &&
    ['open', 'merged', 'closed', 'unknown'].includes(value.state) &&
    ['unknown', 'pending', 'success', 'failure', 'not_required'].includes(value.ci_state) &&
    ['unknown', 'mergeable', 'conflicting'].includes(value.mergeability) &&
    (value.priority === undefined || value.priority === true) &&
    (value.parent_base_moved === undefined || value.parent_base_moved === true) &&
    (value.review_size === undefined || validReviewSize(value.review_size, value.number)) &&
    (value.observation === undefined || validObservationHealth(value.observation)) &&
    (value.merge_status === undefined ||
      (['ready', 'blocked', 'pending', 'unknown'].includes(value.merge_status.state) &&
        (value.merge_status.auto_merge === undefined ||
          (value.state === 'open' && ['merge', 'squash', 'rebase'].includes(value.merge_status.auto_merge.method))))) &&
    value.recent_runs.every((item) => validReviewRun(item, value.number)) &&
    value.latest_attempts.every(validReviewAttempt)
  );
}
function validReviewFinding(value: unknown): value is ReviewFinding {
  return (
    conforms(value, 'ReviewFinding') &&
    severities.includes(value.severity) &&
    (value.display_severity === undefined || severities.includes(value.display_severity)) &&
    findingDispositions.includes(value.disposition) &&
    (value.route === undefined ||
      (['active', 'superseded'].includes(value.route.state) && routeDispositions.includes(value.route.disposition)))
  );
}
function reviewQuery(snapshot?: string): URLSearchParams {
  if (snapshot !== undefined && !reviewSnapshotID(snapshot))
    throw new ApiError('invalid_request', 'The review snapshot identifier is invalid.');
  return new URLSearchParams(snapshot === undefined ? {} : { snapshot });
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
  return conforms(value, 'InboxItem') && value.recipient_worker_id === worker;
}
function validMessage(value: unknown, conversation: string): value is Message {
  return conforms(value, 'Message') && value.conversation_id === conversation;
}
function validEvent(value: unknown, project: string, worker: string): value is MessageEvent {
  return (
    conforms(value, 'MessageEvent') &&
    value.project_id === project &&
    ['message.sent', 'message.seen', 'message.acknowledged'].includes(value.type) &&
    record(value.payload) &&
    typeof value.payload.conversation_id === 'string' &&
    (value.payload.origin_kind === undefined || typeof value.payload.origin_kind === 'string') &&
    value.payload.recipient_worker_id === worker
  );
}
// The stream advances its cursor past the last event, so events must arrive in
// sequence order and a timed-out page carries none.
export function validateMessageEventPage(
  value: unknown,
  project: string,
  worker: string,
  limit: number,
): value is MessageEventPage {
  if (
    !conforms(value, 'MessageEventPage') ||
    value.items.length > limit ||
    !cursor(value.cursor) ||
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

  // Sign-in needs only the credential: it opens the credential's first
  // readable project by name, and the project switcher reaches the rest.
  static async firstProject(token: string, signal?: AbortSignal): Promise<string> {
    if (!text(token, 4096)) throw new ApiError('invalid_binding', 'Enter a valid credential.');
    const budget = requestBudget([signal], 5000);
    try {
      const response = await fetch(urlFor('/api/v1/projects?limit=100'), {
        method: 'GET',
        headers: { Accept: 'application/json', Authorization: `Bearer ${token}` },
        redirect: 'error',
        credentials: 'omit',
        cache: 'no-store',
        signal: budget.signal,
      });
      if (!response.ok) throw await readFailure(response, budget.signal);
      const value = await readJson(response, budget.signal);
      if (!record(value) || !Array.isArray(value.items))
        throw new ApiError('invalid_response', 'The service returned an invalid project list.');
      const projects = value.items.filter(
        (item): item is { id: string; name: string } => record(item) && id(item.id) && typeof item.name === 'string',
      );
      if (!projects.length) throw new ApiError('forbidden', 'This credential cannot open any project.', 403);
      projects.sort(
        (a, b) => a.name.localeCompare(b.name, undefined, { sensitivity: 'base' }) || a.id.localeCompare(b.id),
      );
      return projects[0].id;
    } finally {
      budget.close();
    }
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
    return (await this.connectReads(signal, false)).project;
  }

  // Connect and read the presentation snapshot. A resumed or switched browser
  // session already knows its instance, so the four reads go out together and
  // are then checked in the same order as the sequential path: instance,
  // project, session, presentation. The first failure in that order wins, and
  // nothing is trusted until every earlier check has passed.
  async connectWithPresentation(
    signal?: AbortSignal,
  ): Promise<{ project: Project; presentationSnapshot: PresentationSnapshot }> {
    if (!this.browserSessionID || !this.expectedInstanceID) {
      const project = await this.connect(signal);
      return { project, presentationSnapshot: await this.presentation(signal) };
    }
    const { project, presentation } = await this.connectReads(signal, true);
    if (!validPresentationSnapshot(presentation, this.projectId))
      throw new ApiError('invalid_response', 'The service returned an invalid presentation snapshot.');
    return { project, presentationSnapshot: presentation };
  }

  private async connectReads(
    signal: AbortSignal | undefined,
    withPresentation: boolean,
  ): Promise<{ project: Project; presentation?: unknown }> {
    this.ensureOpen();
    const budget = requestBudget([signal, this.session.signal], 5000);
    this.verifiedInstanceId = undefined;
    this.capabilities = { allow_writes: false, can_edit_presentation: false };
    this.currentSession = undefined;
    const sessionRead = (instanceId: string) =>
      this.getJson(this.projectRoute('browser-session'), instanceId, budget.signal, undefined, 16384, assessmentJSON);
    try {
      let reads: Promise<unknown>[] | undefined;
      if (withPresentation && this.browserSessionID && this.expectedInstanceID) {
        const expected = this.expectedInstanceID;
        reads = [
          this.getJson('/api/v1/instance', expected, budget.signal),
          this.getJson(this.projectRoute(''), expected, budget.signal),
          sessionRead(expected),
          this.getJson(this.projectRoute('presentation'), expected, budget.signal, undefined, maxBytes, assessmentJSON),
        ];
        // Each read is awaited below in check order; a failure that an earlier
        // check already reported must not surface as an unhandled rejection.
        for (const read of reads) read.catch(() => {});
      }
      const value = await (reads ? reads[0] : this.getJson('/api/v1/instance', this.expectedInstanceID, budget.signal));
      if (!record(value) || !keys(value, ['instance_id']) || !id(value.instance_id))
        throw new ApiError('invalid_response', 'The service returned an invalid instance identity.');
      if (this.expectedInstanceID && value.instance_id !== this.expectedInstanceID)
        throw new ApiError('instance_mismatch', 'The service identity differs from this saved project session.', 409);
      const project = await (reads ? reads[1] : this.getJson(this.projectRoute(''), value.instance_id, budget.signal));
      if (
        !validProject(project, this.projectId) ||
        (this.browserSessionID !== undefined && project.id !== this.projectId)
      )
        throw new ApiError('invalid_response', 'The service returned a project outside this binding.');
      this.boundProjectId = project.id;
      let capabilities: BrowserCapabilities = { allow_writes: false, can_edit_presentation: false };
      let session: BrowserSessionView | undefined;
      if (this.browserSessionID) {
        const current = await (reads ? reads[2] : sessionRead(value.instance_id));
        if (!browserSessionView(current, this.browserSessionID, value.instance_id, this.projectId))
          throw new ApiError('invalid_response', 'The service returned an invalid browser session.');
        capabilities = { allow_writes: current.allow_writes, can_edit_presentation: current.can_edit_presentation };
        session = current;
      }
      const presentation = reads ? await reads[3] : undefined;
      if (budget.signal.aborted) throw new ApiError('cancelled', 'The browser connection was cancelled.');
      this.verifiedInstanceId = value.instance_id;
      this.capabilities = capabilities;
      this.currentSession = session;
      return { project, presentation };
    } catch (error) {
      throw this.transportError(error, budget.expired(), budget.signal);
    } finally {
      budget.close();
    }
  }

  startBrowserSession(
    signal?: AbortSignal,
    projectSwitching = false,
    lease?: BrowserCookieLease,
  ): Promise<BrowserSessionView> {
    const lifetime = signal ? AbortSignal.any([signal, this.session.signal]) : this.session.signal;
    return withBrowserCookieLock(lifetime, () => this.startBrowserSessionLocked(signal, projectSwitching), lease);
  }

  private async startBrowserSessionLocked(signal?: AbortSignal, projectSwitching = false): Promise<BrowserSessionView> {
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
  async switchBrowserSession(
    projectID: string,
    sessionID: string,
    signal?: AbortSignal,
    lease?: BrowserCookieLease,
  ): Promise<BrowserSessionView> {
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
    try {
      const lifetime = signal ? AbortSignal.any([signal, this.session.signal]) : this.session.signal;
      return await withBrowserCookieLock(
        lifetime,
        () => this.switchBrowserSessionLocked(projectID, sessionID, signal),
        lease,
      );
    } finally {
      this.switching = false;
    }
  }

  private async switchBrowserSessionLocked(
    projectID: string,
    sessionID: string,
    signal?: AbortSignal,
  ): Promise<BrowserSessionView> {
    const instance = this.verifiedInstanceId!;
    /* keep request and decode inside the same cookie lease */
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
    }
  }

  // Opens this tab from the browser-wide sign-in carried by existing session
  // cookies. The returned selector is new; expiry and access are copied.
  static adoptBrowserSession(
    project: string | undefined,
    signal?: AbortSignal,
    lease?: BrowserCookieLease,
  ): Promise<BrowserSessionView> {
    return withBrowserCookieLock(signal, () => this.adoptBrowserSessionLocked(project, signal), lease);
  }

  private static async adoptBrowserSessionLocked(
    project: string | undefined,
    signal?: AbortSignal,
  ): Promise<BrowserSessionView> {
    if (project !== undefined && !sessionIdentity(project))
      throw new ApiError('invalid_request', 'Select a valid project.');
    const selector = newSessionID();
    const budget = requestBudget([signal], 5000);
    try {
      const path = project
        ? `/api/v1/projects/${encodeURIComponent(project)}/browser-session/adopt`
        : '/api/v1/browser-session/adopt';
      const response = await fetch(urlFor(path), {
        method: 'POST',
        headers: { Accept: 'application/json', 'Content-Type': 'application/json' },
        body: JSON.stringify({ session_id: selector }),
        redirect: 'error',
        credentials: 'same-origin',
        cache: 'no-store',
        signal: budget.signal,
      });
      if (!response.ok) throw await readFailure(response, budget.signal);
      const value = await readJson(response, budget.signal, maxBytes, assessmentJSON);
      if (
        !record(value) ||
        !sessionIdentity(value.instance_id) ||
        !sessionIdentity(value.project_id) ||
        !browserSessionView(value, selector, value.instance_id, value.project_id)
      )
        throw new ApiError('invalid_response', 'The service returned an invalid browser session.');
      return copyBrowserSession(value);
    } catch (error) {
      if (error instanceof ApiError) throw error;
      if (budget.expired()) throw new ApiError('timeout', 'The browser sign-in check timed out.');
      throw new ApiError('unavailable', 'The browser sign-in could not be checked.');
    } finally {
      budget.close();
    }
  }

  endBrowserSession(signal?: AbortSignal, everywhere = false, lease?: BrowserCookieLease): Promise<void> {
    return withBrowserCookieLock(signal, () => this.endBrowserSessionLocked(signal, everywhere), lease);
  }

  private async endBrowserSessionLocked(signal?: AbortSignal, everywhere = false): Promise<void> {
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
        body: everywhere ? '{"all_sessions":true}' : '{}',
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
    const lifetime = signal ? AbortSignal.any([signal, this.session.signal]) : this.session.signal;
    const pending = withBrowserCookieLock(lifetime, () => this.renewSession(signal)).finally(() => {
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
  /** One guarded per-PR Hosted/CLI round change: set the remaining rounds (raise or lower), close the lane or set the clean-streak target. */
  async configureReviewRounds(
    number: number,
    channel: 'hosted' | 'cli',
    revision: number,
    change: ReviewRoundChange,
    key: string,
    signal?: AbortSignal,
  ): Promise<ReviewRoundReceipt> {
    const valid =
      pullNumber(number) &&
      (channel === 'hosted' || channel === 'cli') &&
      nonnegative(revision) &&
      revision < Number.MAX_SAFE_INTEGER &&
      mutationKey(key) &&
      (change.action === 'close' ||
        (change.action === 'taper' &&
          Number.isSafeInteger(change.taper) &&
          change.taper >= 1 &&
          change.taper <= 1000) ||
        (change.action === 'grant' &&
          Number.isSafeInteger(change.maximum) &&
          Number.isSafeInteger(change.minimum) &&
          change.maximum >= 1 &&
          change.maximum <= 1000 &&
          change.minimum >= 0 &&
          change.minimum <= change.maximum));
    if (!valid) throw new ApiError('invalid_request', 'Use the current round revision and valid round values.');
    return this.browserMutation(
      this.projectRoute(`reviews/rounds/${number}/${channel}`),
      'POST',
      '',
      key,
      { expected_revision: revision, ...change },
      200,
      (value): value is ReviewRoundReceipt =>
        typeof value === 'object' &&
        value !== null &&
        (value as ReviewRoundReceipt).pull_number === number &&
        (value as ReviewRoundReceipt).channel === channel &&
        Number.isSafeInteger((value as ReviewRoundReceipt).revision) &&
        (value as ReviewRoundReceipt).revision >= revision &&
        ['granted', 'closed', 'taper_updated'].includes((value as ReviewRoundReceipt).outcome),
      signal,
    );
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
    method: 'POST' | 'PUT' | 'DELETE',
    worker: string,
    key: string,
    body: unknown,
    expectedStatus: number,
    validate: (value: unknown) => value is T,
    signal?: AbortSignal,
    presentation = false,
    budgetMs = 5000,
  ): Promise<T> {
    this.ensureOpen();
    if (!this.browserSessionID || !this.verifiedInstanceId)
      throw new ApiError('not_connected', 'Verify the browser session before changing this project.');
    if (!this.capabilities.allow_writes || (presentation && !this.capabilities.can_edit_presentation))
      throw new ApiError('forbidden', 'This browser session does not permit this action.', 403);
    const budget = requestBudget([signal, this.session.signal], budgetMs);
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

  async healthIssues(signal?: AbortSignal): Promise<HealthIssueList> {
    const value = await this.finiteGet(
      this.projectRoute('health/issues') + '?stuck_work=true',
      signal,
      undefined,
      262144,
    );
    if (!validHealthIssueList(value)) throw new ApiError('invalid_response', 'Instance health is unavailable.');
    return value;
  }

  async healthIssue(id: string, signal?: AbortSignal): Promise<HealthIssueDetail> {
    if (!/^health_issue_[a-f0-9]{32}$/u.test(id)) throw new ApiError('invalid_request', 'Select a health issue.');
    const value = await this.finiteGet(
      this.projectRoute(`health/issues/${encodeURIComponent(id)}`) + '?triage=true',
      signal,
      undefined,
      262144,
    );
    const strings = (items: unknown) => Array.isArray(items) && items.every((item) => typeof item === 'string');
    const issue = value as Record<string, unknown> | null;
    const triage = issue?.triage as Record<string, unknown> | undefined;
    if (
      !issue ||
      issue.id !== id ||
      typeof issue.detail !== 'string' ||
      (triage !== undefined &&
        (typeof triage.likely_cause !== 'string' ||
          !strings(triage.github_answers) ||
          !strings(triage.review_answers) ||
          !strings(triage.deploys) ||
          !strings(triage.earlier_this_week) ||
          !strings(triage.log_lines)))
    )
      throw new ApiError('invalid_response', 'The health issue is unavailable.');
    return value as HealthIssueDetail;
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
    if (!validPage(value) || !value.items.every((item) => validWorker(item, this.projectId)))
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
      (value): value is Pick<Worker, 'id' | 'name'> => record(value) && value.id === workerId && value.name === name,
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
        record(value) && value.id === workerId && (value.outcome === 'retired' || value.outcome === 'unchanged'),
      signal,
    );
  }
  // A refusal from a manager panel means this action is not permitted here,
  // never that the browser session ended; keep the connection.
  private async panel<T>(work: Promise<T>): Promise<T> {
    try {
      return await work;
    } catch (error) {
      if (error instanceof ApiError && (error.status === 403 || error.code === 'forbidden'))
        throw new ApiError('not_permitted', 'This connection cannot manage this project.', 400, error.outcomeUnknown);
      throw error;
    }
  }
  projectRecord(signal?: AbortSignal) {
    return this.panel(this.projectRecordUnchecked(signal));
  }
  setProjectArchived(archive: boolean, actingWorker: string, key: string, signal?: AbortSignal) {
    return this.panel(this.setProjectArchivedUnchecked(archive, actingWorker, key, signal));
  }
  deleteProject(confirmHandle: string, actingWorker: string, key: string, signal?: AbortSignal) {
    return this.panel(this.deleteProjectUnchecked(confirmHandle, actingWorker, key, signal));
  }
  projectCredentials(signal?: AbortSignal) {
    return this.panel(this.projectCredentialsUnchecked(signal));
  }
  revokeProjectCredential(credentialId: string, actingWorker: string, key: string, signal?: AbortSignal) {
    return this.panel(this.revokeProjectCredentialUnchecked(credentialId, actingWorker, key, signal));
  }
  addProjectCredential(
    credentialId: string,
    permissions: string[],
    workerIds: string[],
    actingWorker: string,
    key: string,
    signal?: AbortSignal,
  ) {
    return this.panel(
      this.addProjectCredentialUnchecked(credentialId, permissions, workerIds, actingWorker, key, signal),
    );
  }
  labelProjectCredential(credentialId: string, label: string, actingWorker: string, key: string, signal?: AbortSignal) {
    if (
      !id(credentialId) ||
      label.length > 80 ||
      label.trim() !== label ||
      (actingWorker !== '' && !id(actingWorker)) ||
      !mutationKey(key)
    )
      throw new ApiError('invalid_request', 'Use a label of up to 80 characters without surrounding spaces.');
    return this.panel(
      this.browserMutation(
        this.projectRoute(`credentials/${encodeURIComponent(credentialId)}/label`),
        'PUT',
        actingWorker,
        key,
        { label },
        200,
        (value): value is { id: string; outcome: string } => record(value) && value.id === credentialId,
        signal,
        true,
      ),
    );
  }
  createWorker(name: string, actingWorker: string, key: string, signal?: AbortSignal) {
    return this.panel(this.createWorkerUnchecked(name, actingWorker, key, signal));
  }
  restoreWorker(workerId: string, actingWorker: string, key: string, signal?: AbortSignal) {
    return this.panel(this.restoreWorkerUnchecked(workerId, actingWorker, key, signal));
  }
  // Project lifecycle and access for managers (docs/project-lifecycle.md).
  private async projectRecordUnchecked(signal?: AbortSignal): Promise<ProjectRecord> {
    const value = await this.finiteGet(this.projectRoute(''), signal, undefined, 4096, assessmentJSON);
    if (
      !record(value) ||
      value.id !== this.projectId ||
      !text(value.handle, 63) ||
      !text(value.name, 200) ||
      !text(value.repository, 200) ||
      (value.archived_at !== undefined && !text(value.archived_at, 40))
    )
      throw new ApiError('invalid_response', 'The service returned an invalid project.');
    return value as ProjectRecord;
  }
  private async setProjectArchivedUnchecked(archive: boolean, actingWorker: string, key: string, signal?: AbortSignal) {
    if ((actingWorker !== '' && !id(actingWorker)) || !mutationKey(key))
      throw new ApiError('invalid_request', 'Use the original archive action key.');
    return this.browserMutation(
      this.projectRoute(archive ? 'archive' : 'restore'),
      'POST',
      actingWorker,
      key,
      {},
      200,
      (value): value is { id: string; archived: boolean; outcome: string } =>
        record(value) && value.id === this.projectId && value.archived === archive,
      signal,
    );
  }
  private async deleteProjectUnchecked(confirmHandle: string, actingWorker: string, key: string, signal?: AbortSignal) {
    if (!text(confirmHandle, 63) || (actingWorker !== '' && !id(actingWorker)) || !mutationKey(key))
      throw new ApiError('invalid_request', 'Type the project handle to confirm deletion.');
    return this.browserMutation(
      this.projectRoute(''),
      'DELETE',
      actingWorker,
      key,
      { confirm_handle: confirmHandle },
      200,
      (value): value is { id: string; outcome: 'deleted'; snapshot: string } =>
        record(value) &&
        value.id === this.projectId &&
        value.outcome === 'deleted' &&
        typeof value.snapshot === 'string',
      signal,
      false,
      // Deletion snapshots the whole database first.
      600000,
    );
  }
  private async projectCredentialsUnchecked(signal?: AbortSignal): Promise<ProjectCredential[]> {
    const value = await this.finiteGet(this.projectRoute('credentials'), signal, undefined, 262144, assessmentJSON);
    if (
      !record(value) ||
      !Array.isArray(value.items) ||
      !value.items.every(
        (item) =>
          record(item) &&
          id(item.id) &&
          (item.kind === 'personal' || item.kind === 'connector') &&
          Array.isArray(item.permissions),
      )
    )
      throw new ApiError('invalid_response', 'The service returned an invalid credential list.');
    return value.items as ProjectCredential[];
  }
  private async revokeProjectCredentialUnchecked(
    credentialId: string,
    actingWorker: string,
    key: string,
    signal?: AbortSignal,
  ) {
    if (!id(credentialId) || (actingWorker !== '' && !id(actingWorker)) || !mutationKey(key))
      throw new ApiError('invalid_request', 'Use a credential and the original revoke key.');
    return this.browserMutation(
      this.projectRoute(`credentials/${encodeURIComponent(credentialId)}`),
      'DELETE',
      actingWorker,
      key,
      {},
      200,
      (value): value is { id: string; outcome: 'revoked' } =>
        record(value) && value.id === credentialId && value.outcome === 'revoked',
      signal,
    );
  }
  private async addProjectCredentialUnchecked(
    credentialId: string,
    permissions: string[],
    workerIds: string[],
    actingWorker: string,
    key: string,
    signal?: AbortSignal,
  ) {
    if (!id(credentialId) || (actingWorker !== '' && !id(actingWorker)) || !mutationKey(key))
      throw new ApiError('invalid_request', 'Use a credential ID and the original key.');
    return this.browserMutation(
      this.projectRoute(`credentials/${encodeURIComponent(credentialId)}`),
      'POST',
      actingWorker,
      key,
      workerIds.length ? { permissions, worker_ids: workerIds } : { permissions },
      200,
      (value): value is { id: string; outcome: 'added' } =>
        record(value) && value.id === credentialId && value.outcome === 'added',
      signal,
    );
  }
  private async createWorkerUnchecked(name: string, actingWorker: string, key: string, signal?: AbortSignal) {
    if (!text(name, 200) || name.trim() !== name || (actingWorker !== '' && !id(actingWorker)) || !mutationKey(key))
      throw new ApiError('invalid_request', 'Use a worker name without surrounding spaces.');
    return this.browserMutation(
      this.projectRoute('workers'),
      'POST',
      actingWorker,
      key,
      { name },
      200,
      (value): value is { id: string; outcome: 'created' } =>
        record(value) && id(value.id) && value.outcome === 'created',
      signal,
    );
  }
  private async restoreWorkerUnchecked(workerId: string, actingWorker: string, key: string, signal?: AbortSignal) {
    if (!id(workerId) || (actingWorker !== '' && !id(actingWorker)) || !mutationKey(key))
      throw new ApiError('invalid_request', 'Use a worker and the original restore key.');
    return this.browserMutation(
      this.projectRoute(`workers/${encodeURIComponent(workerId)}/restore`),
      'POST',
      actingWorker,
      key,
      {},
      200,
      (value): value is { id: string; outcome: 'restored' | 'unchanged' } =>
        record(value) && value.id === workerId && (value.outcome === 'restored' || value.outcome === 'unchanged'),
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
        value.id === messageId &&
        typeof value.conversation_id === 'string' &&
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
    if (!validPage(value)) throw new ApiError('invalid_response', 'The service returned invalid focus history.');
    if (
      !value.items.every(
        (item) =>
          conforms(item, 'WorkerPrimaryHistoryEntry') &&
          item.worker_id === workerId &&
          ['selected', 'cleared', 'job_reassigned'].includes(item.reason),
      )
    )
      throw new ApiError('invalid_response', 'The service returned invalid focus history.');
    return value as Page<WorkerPrimaryHistoryEntry>;
  }
  async workerRoleBrief(workerId: string, signal?: AbortSignal): Promise<WorkerRoleBrief> {
    if (!id(workerId)) throw new ApiError('invalid_request', 'The worker identifier is invalid.');
    const value = await this.finiteGet(
      this.projectRoute(`workers/${encodeURIComponent(workerId)}/role-brief`),
      signal,
      undefined,
      maxBytes,
      assessmentJSON,
    );
    if (
      !record(value) ||
      value.worker_id !== workerId ||
      typeof value.revision !== 'number' ||
      value.revision < 0 ||
      typeof value.body !== 'string'
    )
      throw new ApiError('invalid_response', 'The service returned an invalid role brief.');
    return value as unknown as WorkerRoleBrief;
  }
  async replaceWorkerRoleBrief(
    workerId: string,
    actingWorker: string,
    expectedRevision: number,
    body: string,
    key: string,
    signal?: AbortSignal,
  ): Promise<{ id: string; revision: number; outcome: string }> {
    if (
      !id(workerId) ||
      (actingWorker !== '' && !id(actingWorker)) ||
      !Number.isSafeInteger(expectedRevision) ||
      expectedRevision < 0 ||
      new TextEncoder().encode(body).length > 8192 ||
      !mutationKey(key)
    )
      throw new ApiError('invalid_request', 'Keep the role brief to 8 KiB of text.');
    return this.browserMutation(
      this.projectRoute(`workers/${encodeURIComponent(workerId)}/role-brief`),
      'PUT',
      actingWorker,
      key,
      { expected_revision: expectedRevision, body },
      200,
      (value): value is { id: string; revision: number; outcome: string } =>
        record(value) && value.id === workerId && typeof value.revision === 'number',
      signal,
      true,
    );
  }
  async projectRoles(signal?: AbortSignal): Promise<ProjectRole[]> {
    const value = await this.finiteGet(this.projectRoute('roles'), signal);
    if (
      !record(value) ||
      !Array.isArray(value.items) ||
      value.items.length > 64 ||
      !value.items.every(
        (item) =>
          record(item) &&
          typeof item.role === 'string' &&
          typeof item.worker_id === 'string' &&
          ['held', 'vacant', 'vacant_holder_retired'].includes(item.state as string) &&
          typeof item.revision === 'number',
      )
    )
      throw new ApiError('invalid_response', 'The service returned invalid project roles.');
    return value.items as unknown as ProjectRole[];
  }
  async setProjectRole(
    role: string,
    actingWorker: string,
    expectedRevision: number,
    workerId: string,
    key: string,
    signal?: AbortSignal,
  ): Promise<ProjectRole> {
    if (
      !/^[a-z][a-z0-9-]{0,62}$/.test(role) ||
      (actingWorker !== '' && !id(actingWorker)) ||
      (workerId !== '' && !id(workerId)) ||
      !Number.isSafeInteger(expectedRevision) ||
      expectedRevision < 0 ||
      !mutationKey(key)
    )
      throw new ApiError(
        'invalid_request',
        'Role names are lowercase letters, digits and hyphens, starting with a letter.',
      );
    return this.browserMutation(
      this.projectRoute(`roles/${encodeURIComponent(role)}`),
      'PUT',
      actingWorker,
      key,
      { expected_revision: expectedRevision, worker_id: workerId },
      200,
      (value): value is ProjectRole => record(value) && value.role === role && typeof value.revision === 'number',
      signal,
      true,
    );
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
    if (!validPage(value)) throw new ApiError('invalid_response', 'The service returned invalid pause history.');
    if (!value.items.every((item) => conforms(item, 'WorkerPauseHistoryEntry') && item.worker_id === workerId))
      throw new ApiError('invalid_response', 'The service returned invalid pause history.');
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
      if (!boundedContentText(options.phase, 200) || /\p{Cc}/u.test(options.phase))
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
    if (!validNotePage(value, options.limit ?? 20, this.projectId, options))
      throw new ApiError('invalid_response', 'The service returned an invalid note page.');
    return value;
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
    if (!validPage(value)) throw new ApiError('invalid_response', 'The service returned invalid note history.');
    if (!value.items.every((item) => validNoteSummary(item, this.projectId, true) && item.id === noteId))
      throw new ApiError('invalid_response', 'The service returned invalid note history.');
    return value as Page<NoteHistorySummary>;
  }
  async noteRevision(noteId: string, revision: number, signal?: AbortSignal): Promise<NoteRevision> {
    if (!id(noteId) || !Number.isSafeInteger(revision) || revision < 1)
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
    if (!validPage(value) || !value.items.every(validSummary))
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
    if (!validDelivery(value, this.projectId, options.view === 'cards'))
      throw new ApiError('invalid_response', 'The service returned an invalid Delivery overview.');
    return value;
  }
  async jobSummary(jobId: string, signal?: AbortSignal): Promise<JobPublicSummary> {
    if (!id(jobId)) throw new ApiError('invalid_request', 'Choose a valid job.');
    const value = await this.finiteGet(this.projectRoute(`jobs/${encodeURIComponent(jobId)}/summary`), signal);
    if (!conforms(value, 'JobPublicSummary') || value.job_id !== jobId)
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
    if (!validPage(value)) throw new ApiError('invalid_response', 'The service returned invalid progress history.');
    if (!value.items.every((item) => validProgressEntry(item, this.projectId, jobId)))
      throw new ApiError('invalid_response', 'The service returned invalid progress history.');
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
      (value.checkpoint !== null && !validCheckpoint(value.checkpoint, this.projectId, jobId))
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
    if (!validPage(value)) throw new ApiError('invalid_response', 'The service returned an invalid checkpoint page.');
    if (!value.items.every((item) => validCheckpoint(item, this.projectId, jobId)))
      throw new ApiError('invalid_response', 'The service returned an invalid checkpoint page.');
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
    if (!validPage(value)) throw new ApiError('invalid_response', 'The service returned an invalid update page.');
    if (!value.items.every((item) => validJobUpdate(item, this.projectId, jobId)))
      throw new ApiError('invalid_response', 'The service returned an invalid update page.');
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
    if (!conforms(value, 'JobChecklist') || value.job_id !== jobId)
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
    if (!validPage(value))
      throw new ApiError('invalid_response', 'The service returned an invalid checklist history page.');
    if (!value.items.every(validChecklistHistoryEntry))
      throw new ApiError('invalid_response', 'The service returned an invalid checklist history page.');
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
    if (!validPage(value)) throw new ApiError('invalid_response', 'The service returned an invalid map page.');
    if (!value.items.every(validMapSummary))
      throw new ApiError('invalid_response', 'The service returned an invalid map page.');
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
    if (!validPage(value)) throw new ApiError('invalid_response', 'The service returned an invalid Project page.');
    if (!value.items.every((item) => record(item) && validMapEntry(item, this.projectId, String(item.id))))
      throw new ApiError('invalid_response', 'The service returned invalid Project content.');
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
    if (!validPage(value)) throw new ApiError('invalid_response', 'The service returned invalid map history.');
    if (!value.items.every(validMapHistory))
      throw new ApiError('invalid_response', 'The service returned invalid map history.');
    return value as Page<ProjectMapHistorySummary>;
  }
  async projectMapRevision(entryId: string, revision: number, signal?: AbortSignal): Promise<ProjectMapRevision> {
    if (!id(entryId) || !Number.isSafeInteger(revision) || revision < 1)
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
      !validMapEntry(value.state, this.projectId, entryId)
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
    if (!conforms(value, 'JobWorkstream') || value.job_id !== jobId)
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
    if (!validPage(value))
      throw new ApiError('invalid_response', 'The service returned invalid workstream reference history.');
    if (!value.items.every((row) => conforms(row, 'JobWorkstreamHistoryEntry')))
      throw new ApiError('invalid_response', 'The service returned invalid workstream reference history.');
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
          include_reply_wait: 'true',
          include_queued_since: 'true',
          include_deployment_draining: 'true',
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
      maxBytes,
      assessmentJSON,
    );
    if (
      !conforms(value, 'ReviewFronts') ||
      value.project_id !== this.projectId ||
      !value.channels.every(
        (channel) =>
          (channel.channel === 'hosted' || channel.channel === 'cli') &&
          ['ready', 'held', 'complete', 'unknown'].includes(channel.state) &&
          (channel.selection === undefined ||
            (channel.state === 'ready' && ['automatic', 'retained', 'manual'].includes(channel.selection))) &&
          (channel.review_size === undefined || validReviewSize(channel.review_size, Number(channel.pull_number))),
      )
    )
      throw new ApiError('invalid_response', 'The service returned invalid current review fronts.');
    return value as ReviewFronts;
  }
  async reviewDeferredFindings(options: ReviewDeferredOptions = {}, signal?: AbortSignal): Promise<ReviewDeferredPage> {
    if (options.pullNumber !== undefined && !pullNumber(options.pullNumber))
      throw new ApiError('invalid_request', 'Select a PR.');
    const query = pageOptions(options);
    if (options.pullNumber !== undefined) query.set('pull_number', String(options.pullNumber));
    const value = await this.finiteGet(withQuery(this.projectRoute('reviews/deferred'), query), signal);
    if (
      !validPage(value) ||
      value.project_id !== this.projectId ||
      typeof value.total !== 'number' ||
      !value.items.every(
        (item) =>
          record(item) &&
          typeof item.title === 'string' &&
          typeof item.reason === 'string' &&
          typeof item.run_id === 'string' &&
          pullNumber(Number(item.pull_number)),
      )
    )
      throw new ApiError('invalid_response', 'The service returned invalid deferred findings.');
    return value as unknown as ReviewDeferredPage;
  }
  async hostedUnreadComments(attemptID: string, signal?: AbortSignal): Promise<HostedUnreadComments> {
    if (!/^review_attempt_[A-Za-z0-9_-]{1,113}$/u.test(attemptID))
      throw new ApiError('invalid_request', 'Select a Hosted attempt.');
    const value = await this.finiteGet(
      this.projectRoute(`reviews/attempts/${encodeURIComponent(attemptID)}/unread-comments`),
      signal,
    );
    if (
      !record(value) ||
      value.status !== 'couldnt_read' ||
      value.attempt_id !== attemptID ||
      !pullNumber(Number(value.pull_number)) ||
      !Array.isArray(value.comments) ||
      !value.comments.every((item) => record(item) && typeof item.body === 'string' && typeof item.kind === 'string')
    )
      throw new ApiError('invalid_response', 'The service returned invalid unread review comments.');
    return value as unknown as HostedUnreadComments;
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
      !Array.isArray(value.items) ||
      (value.next_cursor !== undefined && typeof value.next_cursor !== 'string') ||
      !value.items.every((item) => validObligationItem(item, number))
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
    query.set('include_ci_counts', 'true');
    const value = await this.finiteGet(
      withQuery(this.projectRoute('reviews/queue'), query),
      signal,
      undefined,
      maxBytes,
      reviewDisplayJSON,
    );
    if (
      !conforms(value, 'ReviewQueue') ||
      !validPage(value) ||
      value.project_id !== this.projectId ||
      (value.observer !== undefined && !validObserver(value.observer)) ||
      !value.items.every(validReviewPull)
    )
      throw new ApiError('invalid_response', 'The service returned an invalid review queue.');
    return value as ReviewQueue;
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
      !validPage(value) ||
      !value.items.every((item) => validReviewRun(item, number))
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
      !validPage(value) ||
      !value.items.every(validReviewAttemptItem)
    )
      throw new ApiError('invalid_response', 'The service returned an invalid review attempt page.');
    return value as unknown as ReviewAttempts;
  }
  async reviewRun(runId: string, snapshot?: string, signal?: AbortSignal): Promise<ReviewRunDetail> {
    if (!/^review_run_[a-f0-9]{32}$/u.test(runId))
      throw new ApiError('invalid_request', 'The review run identifier is invalid.');
    const query = reviewQuery(snapshot);
    query.set('view', 'display');
    query.set('page', 'true');
    const path = this.projectRoute(`reviews/runs/${encodeURIComponent(runId)}`);
    const invalid = () => new ApiError('invalid_response', 'The service returned an invalid review run detail.');
    const findings: ReviewFinding[] = [];
    const seen = new Set<string>();
    const cursors = new Set<string>();
    let first: ReviewRunDetail | undefined;
    for (;;) {
      const value = await this.finiteGet(withQuery(path, query), signal);
      if (
        !conforms(value, 'ReviewRunDetail') ||
        !validReviewSnapshot(value, this.projectId, first?.snapshot_id ?? snapshot) ||
        !validReviewRun(value.run, value.pull_number) ||
        value.run.id !== runId ||
        !cursor(value.cursor, true) ||
        findings.length + value.findings.length > maxItems ||
        findings.length + value.findings.length > value.run.found ||
        (first &&
          (value.revision !== first.revision ||
            value.source !== first.source ||
            value.observed_at !== first.observed_at ||
            value.recorded_at !== first.recorded_at ||
            value.pull_number !== first.pull_number ||
            value.run.found !== first.run.found ||
            value.run.complete !== first.run.complete ||
            value.findings.length === 0))
      )
        throw invalid();
      first ??= value;
      for (const finding of value.findings) {
        if (!validReviewFinding(finding) || seen.has(finding.source_finding_id)) throw invalid();
        seen.add(finding.source_finding_id);
        findings.push(finding);
      }
      if (!value.cursor) break;
      if (
        cursors.has(value.cursor) ||
        value.findings.length === 0 ||
        findings.length === maxItems ||
        findings.length === first.run.found
      )
        throw invalid();
      cursors.add(value.cursor);
      query.set('snapshot', first.snapshot_id);
      query.set('cursor', value.cursor);
    }
    if (first.run.complete && findings.length !== first.run.found) throw invalid();
    const { cursor: _, ...detail } = first;
    return { ...detail, findings };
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
    if (!validPage(value) || !value.items.every((item) => validInboxItem(item, worker)))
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
      !validPage(value) ||
      !value.items.every((item) => validMessage(item, conversationId))
    )
      throw new ApiError('invalid_response', 'The service returned an invalid conversation page.');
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
      !validPage(value.inbox) ||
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
    if (!Number.isSafeInteger(revision) || revision < 1)
      throw new ApiError('invalid_request', 'Select a positive presentation revision.');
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
      !validPresentation(value.state, this.projectId)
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
      headers.set('X-FC-Review-Queue-Details', 'v3');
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
function numbers(value: unknown): value is number[] {
  return Array.isArray(value) && value.every((item) => typeof item === 'number');
}
// These views have no generated shape yet: check the fields they render and
// their binding to the selected project, PR, route or obligation.
function validRoutedFindingsPage(
  value: unknown,
  project: string,
  options: ReviewRoutedFindingsOptions,
): value is ReviewRoutedFindingsPage {
  return (
    record(value) &&
    validPage(value) &&
    keys(value, ['project_id', 'view', 'pull_number', 'counts']) &&
    value.project_id === project &&
    value.pull_number === (options.pullNumber ?? 0) &&
    record(value.counts) &&
    value.items.every(
      (item) =>
        record(item) &&
        keys(item, ['id', 'kind', 'state', 'source_pull_numbers', 'target_state', 'title', 'revision', 'created_at']) &&
        typeof item.id === 'string' &&
        typeof item.title === 'string' &&
        ['native', 'carried'].includes(String(item.kind)) &&
        ['open', 'fixed', 'rejected', 'deferred', 'resolved'].includes(String(item.state)) &&
        ['open', 'closed', 'merged', 'unknown', 'unassigned'].includes(String(item.target_state)) &&
        numbers(item.source_pull_numbers),
    )
  );
}
function validRoutedFindingDetail(
  value: unknown,
  project: string,
  selected: string,
): value is ReviewRoutedFindingDetail {
  return (
    record(value) &&
    record(value.route) &&
    record(value.source_anchor) &&
    record(value.source_finding) &&
    value.route.id === selected &&
    value.route.project_id === project &&
    ['active', 'superseded'].includes(String(value.route.state)) &&
    routeDispositions.includes(String(value.route.disposition)) &&
    ['info', 'low', 'medium', 'high', 'critical', 'unknown'].includes(String(value.source_finding.severity)) &&
    typeof value.source_finding.title === 'string'
  );
}
function validObligationItem(value: unknown, number: number): boolean {
  return (
    record(value) &&
    keys(value, ['id', 'namespace', 'source_key', 'kind', 'status', 'revision', 'affected_pull_numbers']) &&
    typeof value.id === 'string' &&
    ['finding', 'route', 'result'].includes(String(value.kind)) &&
    numbers(value.affected_pull_numbers) &&
    value.affected_pull_numbers.includes(number)
  );
}
function validObligationDetail(value: unknown, project: string, selected: string): boolean {
  return (
    record(value) &&
    keys(value, ['id', 'project_id', 'source', 'original', 'affected_pull_numbers', 'status', 'resolution']) &&
    value.id === selected &&
    value.project_id === project &&
    ['open', 'resolved'].includes(String(value.status)) &&
    record(value.original) &&
    ['finding', 'route', 'result'].includes(String(value.original.kind)) &&
    numbers(value.affected_pull_numbers) &&
    (value.resolution === null || record(value.resolution))
  );
}

export type ReviewRoundChange =
  { action: 'grant'; minimum: number; maximum: number } | { action: 'close' } | { action: 'taper'; taper: number };
export interface ReviewRoundReceipt {
  pull_number: number;
  channel: 'hosted' | 'cli';
  revision: number;
  epoch: number;
  outcome: 'granted' | 'closed' | 'taper_updated';
}
