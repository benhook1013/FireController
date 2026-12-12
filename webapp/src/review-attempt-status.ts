import type { ReviewAttemptSummary } from './types';
import {
  roundProgressStop,
  validActivityEvidence,
  validCancelledWait,
  type ReviewActivityEvidence,
  type ReviewRoundProgress,
} from './review-progress';
import { formatReviewReason, reviewFixesPending, type ReviewChannelPosition } from './review-fronts';

export interface ReviewAttemptStatus {
  text: string;
  description?: string;
  cause?: string;
  kind?: 'attention' | 'history';
  waitingOn?: number;
  activity?: { startedAt: string; explanation: string; stage?: string; evidence?: ReviewActivityEvidence };
}

// The browser attempt timestamp is the first journal transition (preparation),
// not provider execution. In particular, CLI admission precedes process launch
// and Hosted activity follows trigger delivery, not a provider start receipt.
function activeAttemptStatus(attempt: ReviewAttemptSummary, progress?: ReviewRoundProgress): ReviewAttemptStatus {
  // Preparation checks the source and the provider limit before anything is
  // requested; it often ends in a limit wait. It is a lane state, not a run:
  // no activity, so no pill appears and then vanishes.
  if (attempt.state === 'preparing')
    return attempt.channel === 'hosted'
      ? {
          text: 'Checking rate limit',
          description: 'Checking CodeRabbit’s rate limit before requesting a review. No review has started.',
        }
      : {
          text: 'Checking quota',
          description: 'Checking CLI quota before starting a review. No review has started.',
        };
  const startedAt = attempt.started_at && Number.isFinite(Date.parse(attempt.started_at)) ? attempt.started_at : '';
  const candidate = progress?.activity_evidence;
  const evidence =
    ['active', 'uncertain'].includes(attempt.state) &&
    progress?.channel === attempt.channel &&
    validActivityEvidence(candidate, attempt.channel) &&
    candidate.attempt_id === attempt.source_attempt_id &&
    candidate.head_sha === attempt.head_sha &&
    (!startedAt || Date.parse(candidate.observed_at) >= Date.parse(startedAt)) &&
    (candidate.kind === 'cli_process_spawned' || candidate.trigger_id === attempt.trigger_id)
      ? candidate
      : undefined;
  const explanation =
    evidence?.kind === 'cli_process_spawned'
      ? 'Waiting for the CLI result.'
      : evidence?.kind === 'hosted_processing_observed' || evidence?.kind === 'hosted_check_observed'
        ? 'Waiting for the Hosted result.'
        : attempt.state === 'active'
          ? attempt.channel === 'hosted' && attempt.trigger_id
            ? 'Review requested. Waiting for CodeRabbit to report progress.'
            : 'Waiting for confirmation that the review started.'
          : attempt.state === 'posting'
            ? 'Sending the review request to CodeRabbit.'
            : 'Limit confirmed. Sending the review request.';
  // One short line that moves with the attempt; the explanation stays in the title.
  const stage = evidence
    ? 'Running'
    : attempt.state === 'active'
      ? attempt.channel === 'hosted' && attempt.trigger_id
        ? 'Requested'
        : 'Confirming'
      : 'Sending';
  return {
    text: attempt.state === 'active' ? 'Reviewing' : 'Starting',
    activity: { startedAt, explanation, stage, ...(evidence ? { evidence } : {}) },
  };
}

// The reply wait belongs to this lane's latest Hosted request only.
function replyWaitStatus(
  attempt: ReviewAttemptSummary,
  progress?: ReviewRoundProgress,
  now = Date.now(),
): ReviewAttemptStatus | undefined {
  const wait = progress?.reply_wait;
  if (!wait || wait.attempt_id !== attempt.source_attempt_id) return undefined;
  if (wait.state === 'waiting') {
    const minutes = Math.ceil((Date.parse(wait.next_check_at ?? '') - now) / 60000);
    const when = !(minutes > 0)
      ? 'recheck due'
      : minutes >= 60
        ? `recheck in ${Math.floor(minutes / 60)}h ${minutes % 60}m`
        : `recheck in ${minutes}m`;
    return {
      text: `Waiting for CodeRabbit · ${when}`,
      description:
        'CodeRabbit has not answered the rate-limit check yet. FireController rechecks the same comment without posting again and requests the review when CodeRabbit answers. No review has started.',
    };
  }
  if (wait.state === 'expired' && wait.outcome === 'generation_limit')
    return {
      text: 'Allowance retry limit reached',
      kind: 'attention',
      description:
        'FireController reached its follow-up limit and stopped checking this query. The review did not start.',
    };
  if (wait.state === 'expired')
    return {
      text: 'CodeRabbit didn’t reply',
      kind: 'attention',
      description:
        'FireController stopped waiting without seeing a reply. The review did not start. Check CodeRabbit before requesting again.',
    };
  if (wait.state === 'replied' && !wait.replacement_operation_id)
    return {
      text: 'CodeRabbit replied · request refused',
      kind: 'attention',
      description: `CodeRabbit answered, but the follow-up review request was refused${wait.outcome ? ` (${wait.outcome})` : ''}. The review did not start.`,
    };
  return undefined;
}

function stoppedAllowanceStatus(attempt: ReviewAttemptSummary): ReviewAttemptStatus | undefined {
  if (attempt.channel === 'cli' && attempt.reason === 'allowance_provider_lookup_failed')
    return {
      text: 'CLI quota check failed',
      kind: 'attention',
      description: 'CodeRabbit’s quota lookup failed. The review did not start.',
    };
  if (attempt.channel === 'hosted' && attempt.reason === 'hosted_allowance_reply_pending')
    return {
      text: 'Allowance reply missing',
      kind: 'attention',
      description: 'The allowance check ended without a confirmed reply. The review did not start.',
    };
  if (attempt.channel === 'hosted' && attempt.reason === 'hosted_allowance_unproven')
    return {
      text: 'Allowance unverified',
      kind: 'attention',
      description: 'FireController could not verify CodeRabbit’s allowance reply. The review did not start.',
    };
  return undefined;
}

const githubRateLimit = 'GitHub rate limit. The review did not start.';
const sourceRateLimitWait = 'source_rate_limit_wait';
function isGitHubPreparationHold(reason?: string): boolean {
  return (
    reason === 'preparation_source_resolution_provider_rate_limited' ||
    reason === 'preparation_source_refresh_provider_rate_limited'
  );
}

// Use human-readable reasons in tooltips and Attempts.
export function reviewAttemptCause(attempt: ReviewAttemptSummary): string {
  const causes: Record<string, string> = {
    predecessor_unfinished: 'Waiting for earlier PR work',
    predecessor_parent_moved: 'A PR earlier in the stack had a stale base',
    admission_changed: 'Review eligibility changed before start',
    source_admission_changed: 'Source eligibility changed before start',
    source_changed: 'The review comparison changed',
    workspace_changed: 'The prepared workspace changed before start',
    execution_binding_changed: 'The execution binding changed before start',
    preparation_missing: 'The prepared review is no longer available',
    hosted_finished_inventory_unproven: 'CodeRabbit finished. FireController could not verify all findings.',
    hosted_finished_incomplete:
      'CodeRabbit finished but FireController couldn’t read the review. The review agent records it by hand.',
    hosted_allowance_cooldown: 'Hosted allowance stopped this attempt',
    allowance_exhausted: 'Included CLI quota was exhausted',
    allowance_unavailable: 'CLI quota could not be checked',
    process_not_started: 'The review process could not start',
    execution_interrupted: 'The review process was interrupted',
    cli_partial_settled: 'The CLI review ended without full coverage',
    source_rate_limit_wait: 'GitHub rate limit delayed preparation',
    cli_partial_comparison_already_reviewed: 'Automatic CLI is waiting for the comparison to change',
    hosted_capture_needs_attention: 'Hosted is waiting: a finished review of this PR couldn’t be read yet',
    capture_retained: 'Review output is available in history',
    capture_retention_failed: 'The review result could not be retained',
    capture_disk_full: 'The Controller ran out of disk space while saving the review result',
    capture_disk_quota: 'The Controller reached a disk quota while saving the review result',
    source_obligations_pending: 'Carried review work is still pending',
    routed_findings_pending: 'Incoming findings still need handling',
    review_evidence_pending: 'Earlier review results still need handling',
  };
  if (isGitHubPreparationHold(attempt.reason)) return githubRateLimit;
  if (attempt.reason && Object.hasOwn(causes, attempt.reason)) return causes[attempt.reason];
  if (attempt.reason) return formatReviewReason(attempt.reason);
  return attempt.state === 'uncertain' ? 'The provider outcome is unconfirmed' : 'No reason was recorded';
}

export function hostedImportIncomplete(attempt?: ReviewAttemptSummary): boolean {
  return (
    attempt?.channel === 'hosted' &&
    ((attempt.state === 'uncertain' && attempt.reason === 'hosted_finished_inventory_unproven') ||
      (attempt.state === 'failed' && attempt.reason === 'hosted_finished_incomplete'))
  );
}

// An attempt is an execution record, not a verdict on the PR. Only retained
// pending work establishes recovery; queue eligibility alone never does.
export function reviewAttemptStatus(
  attempt?: ReviewAttemptSummary,
  progress?: ReviewRoundProgress,
  position?: ReviewChannelPosition,
  historical = false,
  currentHead?: string,
): ReviewAttemptStatus | undefined {
  const diagnostic = attempt
    ? `Retained attempt: ${attempt.state}${attempt.reason ? ` (${attempt.reason})` : ''}. See Attempts in review details.`
    : '';
  const stopped = attempt && ['failed', 'held', 'rate_limited'].includes(attempt.state);
  const settled = attempt?.state === 'failed' && attempt.reason === 'cli_partial_settled';
  if (historical) {
    if (!attempt || attempt.state === 'completed' || settled) return undefined;
    return {
      text: 'Past attempt',
      kind: 'history',
      cause: stopped || ['uncertain', 'unknown'].includes(attempt.state) ? reviewAttemptCause(attempt) : undefined,
      description: `${diagnostic} ${attempt.state === 'uncertain' ? 'The provider outcome remains unconfirmed; PR closure does not reconcile it. ' : ''}Historical record, not current activity.`,
    };
  }
  if (attempt?.state === 'uncertain') {
    const activity = activeAttemptStatus(attempt, progress).activity;
    // A verified Hosted trigger can wait for the scheduled observer before
    // CodeRabbit reports activity. That handoff requires no operator action.
    if (
      attempt.channel === 'hosted' &&
      attempt.reason === 'hosted_observation_pending' &&
      !attempt.finished_at &&
      /^review_attempt_[a-f0-9]{32}$/u.test(attempt.source_attempt_id) &&
      /^[1-9][0-9]{0,18}$/u.test(attempt.trigger_id) &&
      activity
    ) {
      return activity.evidence
        ? { text: 'Reviewing', activity }
        : {
            text: 'Requested',
            activity: {
              ...activity,
              stage: 'Requested',
              explanation: 'Review requested. Waiting for CodeRabbit to report progress.',
            },
          };
    }
    // Other uncertain outcomes require reconciliation even after closure.
    return {
      ...(activity?.evidence ? { activity } : {}),
      text: hostedImportIncomplete(attempt) ? 'Import incomplete' : 'Needs agent attention',
      kind: 'attention',
      cause: reviewAttemptCause(attempt),
      description: `${hostedImportIncomplete(attempt) ? 'Reconcile the attempt before retrying.' : 'The provider outcome is unconfirmed. Reconcile it before retrying.'} ${diagnostic}`,
    };
  }
  if (
    progress?.retained_adjudication_pending &&
    !(attempt && !attempt.finished_at && ['preparing', 'prepared', 'posting', 'active'].includes(attempt.state))
  )
    return {
      text: 'Needs adjudication',
      description: 'Retained partial findings need decisions. No completed review round is claimed.',
    };
  const roundStop = roundProgressStop(progress);
  if (progress?.wait && !roundStop && (!progress.source_retry || progress.wait.paused)) return undefined; // Render the actual retained wait badge.
  if (attempt && !attempt.finished_at && ['preparing', 'prepared', 'posting', 'active'].includes(attempt.state)) {
    return activeAttemptStatus(attempt, progress);
  }
  if (progress?.configured && progress.closed) {
    if ((progress.pending_adjudication ?? 0) > 0) return { text: 'Needs adjudication' };
    if (progress.fixes_pending) return reviewFixesPending;
    if (roundStop === 'exhausted') return exhaustedRounds;
    if (roundStop === 'tapered') return cleanStreakMet;
    return { text: 'Closed' };
  }
  if (!roundStop && progress?.source_retry && !progress.wait?.paused) return { text: 'Queued' };
  const githubHold = stopped && isGitHubPreparationHold(attempt.reason);
  const priorSourceWait = stopped && attempt.reason === sourceRateLimitWait;
  if ((githubHold || priorSourceWait) && (progress?.pending_execution ?? 0) > 0) return { text: 'Queued' };
  if ((progress?.pending_execution ?? 0) > 0 && progress?.deployment_draining)
    return {
      text: 'Waiting for FireController update',
      description: 'FireController is updating to a new version. This review starts when the update finishes.',
    };
  if ((progress?.pending_execution ?? 0) > 0)
    return {
      text: 'Queued',
      cause: undefined,
      description:
        stopped && !settled
          ? `A review request is pending after the stopped attempt. This does not establish that a provider review has started. ${diagnostic}`
          : undefined,
    };
  if ((progress?.pending_adjudication ?? 0) > 0) return { text: 'Needs adjudication' };
  if (progress?.fixes_pending) return reviewFixesPending;
  // Older servers expose only a combined pending count. It cannot prove a
  // retry, a running provider, or that the previous failure was resolved.
  if ((progress?.pending ?? 0) > 0)
    return {
      text: 'Pending',
      description: `Pending work is recorded, but its stage is unavailable.${settled ? '' : ` ${diagnostic}`}`,
    };
  const cancelled = progress?.cancelled_wait;
  if (
    attempt?.state === 'held' &&
    progress?.channel === attempt.channel &&
    progress.pending_execution === 0 &&
    progress.pending_adjudication === 0 &&
    validCancelledWait(cancelled) &&
    cancelled.baseline_attempt_id === attempt.source_attempt_id &&
    cancelled.head_sha === attempt.head_sha &&
    attempt.reason === (attempt.channel === 'hosted' ? 'hosted_allowance_cooldown' : 'allowance_exhausted') &&
    !attempt.source_run_id &&
    !attempt.trigger_id &&
    !attempt.provider_review_id &&
    attempt.finished_at &&
    Number.isFinite(Date.parse(attempt.finished_at)) &&
    Date.parse(attempt.finished_at) <= Date.parse(cancelled.cancelled_at)
  ) {
    return undefined; // The request is gone; its unused baseline stays in history.
  }
  if (
    !progress &&
    attempt?.state === 'held' &&
    attempt.finished_at &&
    !attempt.source_run_id &&
    !attempt.trigger_id &&
    !attempt.provider_review_id &&
    attempt.reason === (attempt.channel === 'hosted' ? 'hosted_allowance_cooldown' : 'allowance_exhausted')
  ) {
    return {
      text: 'Status unavailable',
      description:
        attempt.channel === 'hosted'
          ? 'Last check found a Hosted cooldown. Current status could not be loaded.'
          : 'Last check found the CLI quota exhausted. Current status could not be loaded.',
    };
  }
  if (stopped && !settled && !priorSourceWait) {
    const noProviderResult = !attempt.source_run_id && !attempt.trigger_id && !attempt.provider_review_id;
    const currentPreflight =
      attempt.state === 'held' && noProviderResult && (currentHead === undefined || attempt.head_sha === currentHead);
    const allowance = currentPreflight ? stoppedAllowanceStatus(attempt) : undefined;
    const replyWait =
      currentPreflight && attempt.channel === 'hosted' && attempt.reason === 'hosted_allowance_reply_pending'
        ? replyWaitStatus(attempt, progress)
        : undefined;
    // An exact allowance hold or timed recheck explains a consumed selection
    // more accurately than a newer source check of the same comparison.
    if (!roundStop && replyWait) return replyWait;
    if (!roundStop && allowance && position?.text === 'Not scheduled') return allowance;
    // Only a newer check of this exact current comparison can explain what
    // happens next. A saved queue position can't resolve an old stop.
    if (
      !roundStop &&
      attempt.state === 'held' &&
      noProviderResult &&
      position?.checkedAt &&
      Date.parse(position.checkedAt) > Date.parse(attempt.finished_at)
    ) {
      return {
        ...position,
        description: [position.description, `Last attempt stopped. ${reviewAttemptCause(attempt)}.`]
          .filter(Boolean)
          .join(' '),
      };
    }
    if (githubHold)
      return {
        text: 'Last stop · GitHub rate limit',
        kind: 'history',
        cause: githubRateLimit,
        description: 'See Attempts in review history.',
      };
    // A known admission hold is more useful than a generic process alert.
    if (attempt.state === 'held' && attempt.reason === 'predecessor_unfinished')
      return {
        text: 'Last stop · Dependency hold',
        kind: 'history',
        cause: reviewAttemptCause(attempt),
        description: `Predecessor work held this attempt. No retry is confirmed. ${diagnostic}`,
      };
    if (hostedImportIncomplete(attempt))
      return {
        text: 'Import incomplete',
        kind: 'attention',
        cause: reviewAttemptCause(attempt),
        description: diagnostic,
      };
    if (!roundStop && allowance) return allowance;
    const label =
      attempt.reason === 'predecessor_parent_moved'
        ? 'Stale ancestor base'
        : attempt.reason === 'routed_findings_pending'
          ? 'Incoming findings pending'
          : attempt.reason
            ? formatReviewReason(attempt.reason)
            : '';
    return {
      text: label ? `Last stop · ${label}` : 'Needs agent attention',
      kind: label ? 'history' : 'attention',
      cause: reviewAttemptCause(attempt),
      description: `The review attempt stopped. ${progress ? 'No pending recovery is recorded.' : 'Current recovery status is unavailable.'} ${diagnostic}`,
    };
  }
  if (attempt?.state === 'unknown')
    return { text: 'Status unknown', kind: 'attention', cause: reviewAttemptCause(attempt), description: diagnostic };
  if (roundStop === 'exhausted') return exhaustedRounds;
  if (roundStop === 'tapered') return cleanStreakMet;
  if (position) return position;
  if (attempt?.state === 'cancelled') return { text: 'Attempt cancelled', kind: 'history', description: diagnostic };
  return undefined;
}

const cleanStreakMet: ReviewAttemptStatus = {
  text: 'Clean streak met',
  description: 'The configured dry-round taper is satisfied; no further review is selected under this grant.',
};
const exhaustedRounds: ReviewAttemptStatus = {
  text: 'Cap reached',
  description: 'Rounds used up (your limit). Set more rounds to continue.',
};
