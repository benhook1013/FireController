import { sessionExpiry } from './browser-session';
import { validOperationWait, type ReviewOperationWait, type ReviewQueueDetails } from './review-operation-wait';
import type { ReviewAttemptSummary } from './types';

interface ReviewActivityIdentity {
  attempt_id: string;
  head_sha: string;
  observed_at: string;
}
export interface ReviewCancelledWait {
  baseline_attempt_id: string;
  head_sha: string;
  cancelled_at: string;
}
export interface ReviewSourceRetry {
  attempt_id: string;
  observed_at: string;
  retry_not_before: string;
  sequence: number;
}
// A bounded recheck of a CodeRabbit allowance query that got no reply in time.
export interface ReviewReplyWait {
  operation_id: string;
  attempt_id: string;
  state: 'waiting' | 'replied' | 'expired' | 'abandoned' | 'superseded';
  checks: number;
  next_check_at?: string;
  deadline_at: string;
  replacement_operation_id?: string;
  outcome?: string;
}
export type ReviewActivityEvidence = ReviewActivityIdentity &
  (
    | { kind: 'cli_process_spawned'; process_started_at: string }
    | {
        kind: 'hosted_processing_observed';
        comment_updated_at: string;
        source_comment_id: number;
        provider_run_id: string;
        trigger_id: string;
      }
    | { kind: 'hosted_check_observed'; trigger_id: string; check_run_id: number; check_started_at: string }
  );

export interface ReviewSubmissionEvidence {
  attempt_id: string;
  head_sha: string;
  trigger_id: string;
  submitted_at: string;
}
export interface ReviewRoundProgress {
  channel: 'hosted' | 'cli';
  configured: boolean;
  revision: number;
  epoch: number;
  closed: boolean;
  minimum: number;
  maximum: number;
  maximum_unbounded?: boolean;
  taper: number;
  used: number;
  dry: number;
  tapered: boolean;
  pending: number;
  pending_execution?: number;
  pending_adjudication?: number;
  fixes_pending?: boolean;
  retained_adjudication_pending?: boolean;
  unread_reviews?: boolean;
  wait?: ReviewOperationWait;
  queue?: ReviewQueueDetails;
  cancelled_wait?: ReviewCancelledWait;
  activity_evidence?: ReviewActivityEvidence;
  submission_evidence?: ReviewSubmissionEvidence;
  source_retry?: ReviewSourceRetry;
  reply_wait?: ReviewReplyWait;
  queued_since?: string;
  /** The queued request waits only because the controller is draining dispatch for a deploy. */
  deployment_draining?: boolean;
}
export interface HostedLaneHold {
  pull_number: number;
  attempt: ReviewAttemptSummary;
}
export interface ReviewProgressItem {
  pull_number: number;
  channels: ReviewRoundProgress[];
  incoming_routes_pending?: number;
  hostedLaneHold?: HostedLaneHold;
}
export interface ReviewProgress {
  project_id: string;
  evaluated_at: string;
  items: ReviewProgressItem[];
  hosted_lane_hold?: HostedLaneHold;
}

export function progressPulls(value: unknown): value is number[] {
  return (
    Array.isArray(value) &&
    value.length > 0 &&
    value.length <= 100 &&
    value.every((number) => Number.isSafeInteger(number) && number > 0 && number <= 2147483647) &&
    new Set(value).size === value.length
  );
}
function object(value: unknown): value is Record<string, unknown> {
  return !!value && typeof value === 'object' && !Array.isArray(value);
}
// Required fields only; fields added by a newer service are accepted.
function fields(value: Record<string, unknown>, keys: string[]) {
  return keys.every((key) => Object.hasOwn(value, key));
}
function natural(value: unknown): value is number {
  return Number.isSafeInteger(value) && (value as number) >= 0;
}
function validQueueDetails(value: unknown): value is ReviewQueueDetails {
  if (!object(value) || Object.keys(value).some((key) => !['ahead', 'holding', 'more', 'ahead_count'].includes(key)))
    return false;
  if (
    value.ahead_count !== undefined &&
    (!natural(value.ahead_count) ||
      value.ahead_count > 100 ||
      value.ahead_count < ((value.ahead as unknown[] | undefined)?.length ?? 0))
  )
    return false;
  const ahead = value.ahead,
    holding = value.holding;
  if (ahead !== undefined && (!progressPulls(ahead) || ahead.length > 5)) return false;
  if (holding !== undefined && (!progressPulls(holding) || holding.length > 16)) return false;
  if (value.more !== undefined && (value.more !== true || ahead?.length !== 5)) return false;
  return !!(ahead || holding) && !(ahead && holding && ahead.some((pull) => holding.includes(pull)));
}
function validSourceRetry(value: unknown): value is ReviewSourceRetry {
  return (
    object(value) &&
    fields(value, ['attempt_id', 'observed_at', 'retry_not_before', 'sequence']) &&
    typeof value.attempt_id === 'string' &&
    /^review_attempt_[a-f0-9]{32}$/u.test(value.attempt_id) &&
    !!sessionExpiry(value.observed_at) &&
    !!sessionExpiry(value.retry_not_before) &&
    Date.parse(String(value.retry_not_before)) >= Date.parse(String(value.observed_at)) &&
    natural(value.sequence) &&
    value.sequence >= 1 &&
    value.sequence <= 3
  );
}
function validReplyWait(value: unknown): value is ReviewReplyWait {
  return (
    object(value) &&
    fields(value, ['operation_id', 'attempt_id', 'state', 'checks', 'deadline_at']) &&
    typeof value.operation_id === 'string' &&
    /^review_operation_[a-f0-9]{32}$/u.test(value.operation_id) &&
    typeof value.attempt_id === 'string' &&
    /^review_attempt_[a-f0-9]{32}$/u.test(value.attempt_id) &&
    ['waiting', 'replied', 'expired', 'abandoned', 'superseded'].includes(String(value.state)) &&
    natural(value.checks) &&
    !!sessionExpiry(value.deadline_at) &&
    (value.state === 'waiting' ? !!sessionExpiry(value.next_check_at) : value.next_check_at === undefined) &&
    (value.replacement_operation_id === undefined ||
      (typeof value.replacement_operation_id === 'string' &&
        /^review_operation_[a-f0-9]{32}$/u.test(value.replacement_operation_id))) &&
    (value.outcome === undefined || (typeof value.outcome === 'string' && /^[a-z0-9_]{1,64}$/u.test(value.outcome)))
  );
}
export function validCancelledWait(value: unknown): value is ReviewCancelledWait {
  return (
    object(value) &&
    fields(value, ['baseline_attempt_id', 'head_sha', 'cancelled_at']) &&
    typeof value.baseline_attempt_id === 'string' &&
    /^review_attempt_[a-f0-9]{32}$/u.test(value.baseline_attempt_id) &&
    typeof value.head_sha === 'string' &&
    /^[a-f0-9]{40}$/u.test(value.head_sha) &&
    !!sessionExpiry(value.cancelled_at)
  );
}
export function validSubmissionEvidence(value: unknown): value is ReviewSubmissionEvidence {
  return (
    object(value) &&
    fields(value, ['attempt_id', 'head_sha', 'trigger_id', 'submitted_at']) &&
    typeof value.attempt_id === 'string' &&
    /^review_attempt_[a-f0-9]{32}$/u.test(value.attempt_id) &&
    typeof value.head_sha === 'string' &&
    /^[a-f0-9]{40}$/u.test(value.head_sha) &&
    typeof value.trigger_id === 'string' &&
    /^[1-9][0-9]{0,18}$/u.test(value.trigger_id) &&
    !!sessionExpiry(value.submitted_at)
  );
}
export function validActivityEvidence(value: unknown, channel: string): value is ReviewActivityEvidence {
  if (
    !object(value) ||
    typeof value.attempt_id !== 'string' ||
    !/^review_attempt_[a-f0-9]{32}$/u.test(value.attempt_id) ||
    typeof value.head_sha !== 'string' ||
    !/^[a-f0-9]{40}$/u.test(value.head_sha) ||
    !sessionExpiry(value.observed_at)
  )
    return false;
  const identity = ['attempt_id', 'head_sha', 'kind', 'observed_at'];
  if (channel === 'cli')
    return (
      fields(value, [...identity, 'process_started_at']) &&
      value.kind === 'cli_process_spawned' &&
      !!sessionExpiry(value.process_started_at) &&
      Date.parse(String(value.process_started_at)) <= Date.parse(String(value.observed_at))
    );
  if (channel === 'hosted' && value.kind === 'hosted_check_observed')
    return (
      fields(value, [...identity, 'trigger_id', 'check_run_id', 'check_started_at']) &&
      !!sessionExpiry(value.check_started_at) &&
      Date.parse(String(value.check_started_at)) <= Date.parse(String(value.observed_at)) &&
      Number.isSafeInteger(value.check_run_id) &&
      Number(value.check_run_id) > 0 &&
      typeof value.trigger_id === 'string' &&
      /^[1-9][0-9]{0,18}$/u.test(value.trigger_id)
    );
  return (
    channel === 'hosted' &&
    fields(value, [...identity, 'comment_updated_at', 'source_comment_id', 'provider_run_id', 'trigger_id']) &&
    value.kind === 'hosted_processing_observed' &&
    !!sessionExpiry(value.comment_updated_at) &&
    Date.parse(String(value.comment_updated_at)) <= Date.parse(String(value.observed_at)) &&
    Number.isSafeInteger(value.source_comment_id) &&
    Number(value.source_comment_id) > 0 &&
    typeof value.provider_run_id === 'string' &&
    /^[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$/u.test(value.provider_run_id) &&
    typeof value.trigger_id === 'string' &&
    /^[1-9][0-9]{0,18}$/u.test(value.trigger_id)
  );
}
export function validRoundProgress(value: unknown, channel: string): value is ReviewRoundProgress {
  if (
    !object(value) ||
    !fields(value, [
      'channel',
      'configured',
      'revision',
      'epoch',
      'closed',
      'minimum',
      'maximum',
      'taper',
      'used',
      'dry',
      'tapered',
      'pending',
      ...(Object.hasOwn(value, 'maximum_unbounded') ? ['maximum_unbounded'] : []),
      ...(Object.hasOwn(value, 'pending_execution') || Object.hasOwn(value, 'pending_adjudication')
        ? ['pending_execution', 'pending_adjudication']
        : []),
      ...(Object.hasOwn(value, 'fixes_pending') ? ['fixes_pending'] : []),
      ...(Object.hasOwn(value, 'retained_adjudication_pending') ? ['retained_adjudication_pending'] : []),
      ...(Object.hasOwn(value, 'wait') ? ['wait'] : []),
      ...(Object.hasOwn(value, 'queue') ? ['queue'] : []),
      ...(Object.hasOwn(value, 'cancelled_wait') ? ['cancelled_wait'] : []),
      ...(Object.hasOwn(value, 'activity_evidence') ? ['activity_evidence'] : []),
      ...(Object.hasOwn(value, 'submission_evidence') ? ['submission_evidence'] : []),
      ...(Object.hasOwn(value, 'source_retry') ? ['source_retry'] : []),
      ...(Object.hasOwn(value, 'reply_wait') ? ['reply_wait'] : []),
    ]) ||
    (Object.hasOwn(value, 'maximum_unbounded') && typeof value.maximum_unbounded !== 'boolean') ||
    value.channel !== channel ||
    typeof value.configured !== 'boolean' ||
    typeof value.closed !== 'boolean' ||
    typeof value.tapered !== 'boolean'
  )
    return false;
  if (Object.hasOwn(value, 'unread_reviews') && (typeof value.unread_reviews !== 'boolean' || channel !== 'hosted'))
    return false;
  if (
    Object.hasOwn(value, 'retained_adjudication_pending') &&
    (typeof value.retained_adjudication_pending !== 'boolean' ||
      channel !== 'cli' ||
      !Object.hasOwn(value, 'pending_execution'))
  )
    return false;
  if (
    Object.hasOwn(value, 'fixes_pending') &&
    (typeof value.fixes_pending !== 'boolean' || !Object.hasOwn(value, 'pending_execution'))
  )
    return false;
  if (Object.hasOwn(value, 'wait') && !validOperationWait(value.wait, channel)) return false;
  if (
    Object.hasOwn(value, 'queue') &&
    (!validQueueDetails(value.queue) || !natural(value.pending_execution) || value.pending_execution < 1)
  )
    return false;
  if (
    Object.hasOwn(value, 'cancelled_wait') &&
    (!Object.hasOwn(value, 'pending_execution') || !validCancelledWait(value.cancelled_wait))
  )
    return false;
  if (
    Object.hasOwn(value, 'submission_evidence') &&
    (channel !== 'hosted' || !validSubmissionEvidence(value.submission_evidence))
  )
    return false;
  if (Object.hasOwn(value, 'activity_evidence') && !validActivityEvidence(value.activity_evidence, channel))
    return false;
  if (Object.hasOwn(value, 'source_retry') && !validSourceRetry(value.source_retry)) return false;
  if (Object.hasOwn(value, 'reply_wait') && (channel !== 'hosted' || !validReplyWait(value.reply_wait))) return false;
  if (
    Object.hasOwn(value, 'queued_since') &&
    (typeof value.queued_since !== 'string' ||
      !Number.isFinite(Date.parse(value.queued_since)) ||
      !natural(value.pending_execution) ||
      value.pending_execution < 1)
  )
    return false;
  if (
    Object.hasOwn(value, 'deployment_draining') &&
    (value.deployment_draining !== true || !Object.hasOwn(value, 'queued_since'))
  )
    return false;
  const numbers = ['revision', 'epoch', 'minimum', 'maximum', 'taper', 'used', 'dry', 'pending'] as const;
  if (!numbers.every((key) => natural(value[key]))) return false;
  if (
    Object.hasOwn(value, 'pending_execution') &&
    (!natural(value.pending_execution) ||
      !natural(value.pending_adjudication) ||
      value.pending_execution > Number(value.pending) ||
      value.pending_adjudication > Number(value.pending) ||
      value.pending_execution + value.pending_adjudication !== value.pending)
  )
    return false;
  const c = value as unknown as ReviewRoundProgress;
  if (!c.configured) return !c.maximum_unbounded && !c.closed && !c.tapered && numbers.every((key) => c[key] === 0);
  // Adopted grants may start with no allowance or with a prior dry streak.
  return (
    c.revision > 0 &&
    c.epoch > 0 &&
    c.epoch <= c.revision &&
    (c.maximum_unbounded ? c.maximum === 0 : c.minimum <= c.maximum && c.used <= c.maximum) &&
    c.taper >= 1 &&
    c.taper <= 1000 &&
    c.dry - c.used <= 1000 &&
    c.pending <= 32 &&
    (!c.tapered || c.used >= c.minimum)
  );
}
export function validReviewProgress(
  value: unknown,
  project: string,
  pulls: number[],
  validAttempt: (attempt: unknown) => attempt is ReviewAttemptSummary,
): value is ReviewProgress {
  if (
    !object(value) ||
    !fields(value, [
      'project_id',
      'evaluated_at',
      'items',
      ...(Object.hasOwn(value, 'hosted_lane_hold') ? ['hosted_lane_hold'] : []),
    ]) ||
    value.project_id !== project ||
    !sessionExpiry(value.evaluated_at) ||
    !Array.isArray(value.items) ||
    value.items.length !== pulls.length
  )
    return false;
  if (Object.hasOwn(value, 'hosted_lane_hold')) {
    const hold = value.hosted_lane_hold;
    if (
      !object(hold) ||
      !fields(hold, ['pull_number', 'attempt']) ||
      !natural(hold.pull_number) ||
      hold.pull_number < 1 ||
      hold.pull_number > 2_147_483_647 ||
      !validAttempt(hold.attempt) ||
      hold.attempt.channel !== 'hosted' ||
      !['active', 'uncertain'].includes(hold.attempt.state) ||
      !/^review_attempt_[a-f0-9]{32}$/u.test(hold.attempt.source_attempt_id)
    )
      return false;
  }
  return value.items.every(
    (item, index) =>
      object(item) &&
      fields(item, [
        'pull_number',
        'channels',
        ...(Object.hasOwn(item, 'incoming_routes_pending') ? ['incoming_routes_pending'] : []),
      ]) &&
      (!Object.hasOwn(item, 'incoming_routes_pending') || natural(item.incoming_routes_pending)) &&
      item.pull_number === pulls[index] &&
      Array.isArray(item.channels) &&
      item.channels.length === 2 &&
      validRoundProgress(item.channels[0], 'hosted') &&
      validRoundProgress(item.channels[1], 'cli'),
  );
}
export function roundProgressState(c: ReviewRoundProgress): string {
  return roundProgressStop(c) ? 'No reviews remaining' : 'More rounds allowed';
}

// One stop reason per lane. Used-up rounds and a met clean streak are never
// reported as a manual close, even when a close is also recorded.
export function roundProgressStop(c?: ReviewRoundProgress): 'tapered' | 'exhausted' | 'closed' | undefined {
  if (!c?.configured) return undefined;
  if (c.tapered) return 'tapered';
  if (!c.maximum_unbounded && c.used >= c.maximum) return 'exhausted';
  if (c.closed) return 'closed';
}

// Whether the lane can still take a review beyond those already pending.
export function roundProgressHasMore(c?: ReviewRoundProgress): boolean {
  if (!c?.configured) return true;
  if (roundProgressStop(c)) return false;
  return c.maximum_unbounded || c.maximum - c.used - c.pending > 0;
}

export function roundProgressStopReason(c: ReviewRoundProgress): string | undefined {
  switch (roundProgressStop(c)) {
    case 'tapered':
      return 'Clean streak met';
    case 'exhausted':
      return 'Rounds used up';
    case 'closed':
      return 'Closed manually';
  }
}

// Tap/hover detail for the short stop label.
export function roundProgressStopDetail(c: ReviewRoundProgress): string | undefined {
  switch (roundProgressStop(c)) {
    case 'tapered':
      return `${c.dry} reviews in a row had no accepted findings, meeting your clean-streak target of ${c.taper}. Set more rounds or raise the target to continue.`;
    case 'exhausted':
      return c.maximum > 0
        ? `Rounds used up (your limit): ${c.used} of ${c.maximum} used. Set more rounds to continue.`
        : 'Rounds used up (your limit). Set more rounds to continue.';
    case 'closed':
      return 'Closed manually. Set rounds to reopen this lane.';
  }
}

const reviewsNoun = (n: number) => (n === 1 ? 'review' : 'reviews');

// Only outcomes the rules can reach: an open channel ends early only after a
// completed review leaves the minimum met and the clean streak at the taper
// target, so the earliest stop is whichever of those comes later. "More"
// ("further" while work is pending) counts beyond rounds still pending
// (queued, running or awaiting adjudication), whose own completions can
// already end the lane.
export function roundProgressAllowance(c: ReviewRoundProgress): string {
  if (roundProgressStop(c)) return 'No reviews remaining';
  const held = c.pending;
  // While a review is pending the count is "further": it excludes that one.
  const word = held > 0 ? 'further' : 'more';
  const earliest = Math.max(c.minimum - c.used - held, c.taper - c.dry - held, held > 0 ? 0 : 1);
  if (c.maximum_unbounded) {
    if (earliest === 0) return held > 0 ? 'Further reviews allowed' : 'More reviews allowed';
    return `At least ${earliest} ${word} ${reviewsNoun(earliest)}`;
  }
  const most = c.maximum - c.used - held;
  if (most <= 0) return `No ${word} reviews`;
  if (earliest >= most) return `${most} ${word} ${reviewsNoun(most)}`;
  if (earliest === 0) return `Up to ${most} ${word} ${reviewsNoun(most)}`;
  return `${earliest} to ${most} ${word} reviews`;
}
