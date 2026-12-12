import { finishedAt, recentMergedDisplayOrder, recentMergedDisplayDistances } from './review-merged-order';
import { validSubmissionEvidence } from './review-progress';
import { hostedImportIncomplete, reviewAttemptCause, reviewAttemptStatus } from './review-attempt-status';
import { HostedUnreadReview } from './review-hosted-unread';
import { ReviewAttemptBadge, ReviewLaneDetailsBadge } from './review-attempt-badge';
import { useReviewPillCapacity } from './review-pill-capacity';
import { useReloadWindow, validQueueWindow, type QueueWindow } from './reload-window';
import {
  ReviewSchedulingBar,
  ReviewPullScheduleBlock,
  useInCardSchedule,
  useReviewScheduling,
  useReviewPullPause,
} from './review-scheduling';
import { reviewQueueDescription, ReviewOperationWaitBadge, type ReviewQueueDetails } from './review-operation-wait';
import { CompactReviewFinding } from './review-finding-display';
import { ReviewObligations } from './review-obligations';
import { ReviewRoutedFindings } from './review-routed-findings';
import { ReviewDeferredFindings } from './review-deferred-findings';
import {
  useCallback,
  useContext,
  useEffect,
  useId,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  useSyncExternalStore,
  type ReactNode,
  type RefObject,
} from 'react';
import { Link, useLocation, useNavigationType, useParams, useSearchParams } from 'react-router';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { ApiError } from './api';
import { terminalBrowserSession } from './browser-session';
import { Pager, ReadState, signalFor, usePaging, useWorkspace, type Session } from './workspace';
import { usePresentation, useProjectHeading } from './presentation-context';
import { ReviewArchive, type ReviewArchivePage } from './review-archive';
import { PageSkeleton, ReviewRoundPlaceholders, ReviewRoundsSkeleton } from './loading';
import { useRetainedRead } from './retained-read';
import { RestoringReadingPosition } from './reading-position';
import {
  reviewQueueHeadHash,
  reviewQueueHeadCursor,
  reviewQueueHeadTarget,
  useReviewQueueJump,
  useReviewQueuePaginationScroll,
} from './review-queue-navigation';
export { reviewQueueHashTarget } from './review-queue-navigation';
import { RelativeTime, relativeAge, useMinuteRefresh } from './relative-time';
import { ReviewLaneDisplay, ReviewRoundPillDisplay, ReviewRowDisplay, reviewRoundCountText } from './review-display';
import { EditorialMarkdown } from './editorial-markdown';
import { githubRepositoryURL } from './github-links';
import { githubThreadContext } from './review-source-readiness';
import { DetailGap, DetailParts } from './detail-separator';
import './review-queue.css';
import './review-history.css';
import { useReviewProgress, ReviewProgressView, type ReviewLaneTone } from './review-progress-view';
import {
  roundProgressStop,
  roundProgressHasMore,
  type HostedLaneHold,
  type ReviewActivityEvidence,
  type ReviewProgressItem,
  type ReviewRoundProgress,
  type ReviewSourceRetry,
} from './review-progress';
import {
  currentReviewFronts,
  formatReviewReason,
  parentBaseMovedDescription,
  stackWaitDescription,
  reviewQueueBadges,
  reviewChannelPosition,
  type ReviewChannelPosition,
  type ReviewFronts,
  type ReviewQueueBadge,
} from './review-fronts';
import { useReviewFronts } from './review-fronts-view';
import { useReviewQueueFrame } from './review-frame-view';
import type {
  Project,
  ReviewGroup,
  ReviewChannel,
  ReviewRunCounts,
  ReviewAttemptSummary,
  ReviewAttemptItem,
  ReviewFinding,
  ReviewPullSummary,
  ReviewPullStackWait,
  ReviewAcceptedSeverity,
  ReviewRunSummary,
  ReviewSnapshot,
  ReviewAutoMerge,
} from './types';

const pageSize = 20;
// GUI times stay relative to now, never a clock time.
function time(value: string): string {
  return relativeAge(value);
}
function terminal(error: unknown): boolean {
  return error instanceof ApiError && terminalBrowserSession(error);
}
function useReviewSnapshot(): string | undefined {
  const [params] = useSearchParams();
  const values = params.getAll('snapshot');
  return values.length === 0 ? undefined : values.length === 1 ? values[0] : '';
}
function reviewLink(home: string, kind: 'pulls' | 'runs', id: string | number, snapshot: string): string {
  return `${home}/reviews/${kind}/${encodeURIComponent(String(id))}?${new URLSearchParams({ snapshot })}`;
}
function githubLink(project: Project, path: string): string | undefined {
  const repository = githubRepositoryURL(project.repository);
  return repository ? `${repository}/${path}` : undefined;
}
export function reviewLabel(value: string): string {
  const words = value.replaceAll('_', ' ');
  return (words.charAt(0).toUpperCase() + words.slice(1)).replace(/\bci\b/giu, 'CI');
}
function reviewAttemptReason(attempt: ReviewAttemptSummary): string | undefined {
  if (!attempt.reason || !['held', 'uncertain', 'rate_limited', 'failed'].includes(attempt.state)) return undefined;
  const labels: Record<string, string> = {
    hosted_allowance_cooldown: 'Waiting for hosted allowance',
    allowance_exhausted: 'CLI allowance exhausted',
  };
  return Object.hasOwn(labels, attempt.reason) ? labels[attempt.reason] : reviewAttemptCause(attempt);
}
function ReviewNotice({ history = false }: { history?: boolean }) {
  const { home } = useWorkspace();
  return (
    <aside className="review-guide" aria-label="Reading the review queue">
      <h3>Review states</h3>
      <dl>
        <div>
          <dt>Checking limits</dt>
          <dd>Checking the provider limit before requesting a review. No review has started yet.</dd>
        </div>
        <div>
          <dt>Sending / Requested / Reviewing</dt>
          <dd>A review is being requested or is running. Hover, focus or tap the pill for timing and details.</dd>
        </div>
        <div>
          <dt>Rate limit retry in / Quota wait</dt>
          <dd>The provider limit is used up. FireController checks again at the time shown.</dd>
        </div>
        <div>
          <dt>Up next</dt>
          <dd>Checked and ready; this channel starts its review the next time it plans.</dd>
        </div>
        <div>
          <dt>1st in CLI queue / 1st in Hosted queue</dt>
          <dd>Position of a queued request. A provider retry may delay it without changing that position.</dd>
        </div>
        <div>
          <dt>Waiting for #N</dt>
          <dd>The next review waits for that PR. If the current review still needs decisions, those come first.</dd>
        </div>
        <div>
          <dt>Last stop</dt>
          <dd>
            The last attempt’s stop reason is in the lane detail; the label shows the current state. See Attempts in
            Review history.
          </dd>
          <dt>Check attempt</dt>
          <dd>FireController could not confirm the outcome or has no recorded reason.</dd>
        </div>
        <div>
          <dt>Past attempt</dt>
          <dd>Diagnostics retained in review details.</dd>
        </div>
      </dl>
      <p className="review-count-key">
        <strong>Reading rounds:</strong> found / accepted / routed. Highlighted zero-accepted rounds have no accepted
        findings.{' '}
        {history ? (
          'Merged and closed PRs are shown newest first.'
        ) : (
          <>
            Merged and closed PRs from the last 48 hours and the latest two stay here. Full retained history is in{' '}
            <Link to={`${home}/reviews/history`}>Queue history</Link>.
          </>
        )}
      </p>
    </aside>
  );
}
function ReviewProvenance({ value }: { value: ReviewSnapshot }) {
  return (
    <div className="review-freshness">
      <details>
        <summary>Source details</summary>
        <dl>
          <div>
            <dt>Source</dt>
            <dd>{value.source}</dd>
          </div>
          <div>
            <dt>Snapshot origin timestamp</dt>
            <dd>{time(value.observed_at)}</dd>
          </div>
          <div>
            <dt>Recorded</dt>
            <dd>{time(value.recorded_at)}</dd>
          </div>
          <div>
            <dt>Snapshot</dt>
            <dd>
              <code>{value.snapshot_id}</code> · revision {value.revision}
            </dd>
          </div>
        </dl>
      </details>
    </div>
  );
}
function ReviewQueueTechnicalDetails({ value }: { value: ReviewSnapshot }) {
  const details = useRef<HTMLDetailsElement>(null);
  useEffect(() => {
    const outside = (event: PointerEvent) => {
      if (details.current?.open && event.target instanceof Node && !details.current.contains(event.target))
        details.current.open = false;
    };
    const escape = (event: KeyboardEvent) => {
      if (event.key !== 'Escape' || !details.current?.open) return;
      details.current.open = false;
      details.current.querySelector('summary')?.focus();
      event.preventDefault();
    };
    document.addEventListener('pointerdown', outside);
    document.addEventListener('keydown', escape);
    return () => {
      document.removeEventListener('pointerdown', outside);
      document.removeEventListener('keydown', escape);
    };
  }, []);
  return (
    <details ref={details} className="review-technical-details">
      <summary aria-label="Technical details" title="Technical details">
        <svg
          aria-hidden="true"
          width="18"
          height="18"
          viewBox="0 0 24 24"
          fill="none"
          stroke="currentColor"
          strokeWidth="1.8"
          strokeLinecap="round"
        >
          <circle cx="12" cy="12" r="9" />
          <path d="M12 11v6" />
          <circle cx="12" cy="7.5" r=".9" fill="currentColor" stroke="none" />
        </svg>
      </summary>
      <dl className="review-technical-popover">
        <div>
          <dt>Source</dt>
          <dd>{value.source}</dd>
        </div>
        <div>
          <dt title="Timestamp reported by this stored source; individual PR facts can have different ages.">
            Snapshot origin timestamp
          </dt>
          <dd>
            <code>{value.observed_at}</code>
          </dd>
        </div>
        <div>
          <dt title="When this source observation was retained by FireController.">Saved locally</dt>
          <dd>
            <code>{value.recorded_at}</code>
          </dd>
        </div>
        <div>
          <dt>Snapshot</dt>
          <dd>
            <code>{value.snapshot_id}</code> · revision {value.revision}
          </dd>
        </div>
      </dl>
    </details>
  );
}
type HighlightState = { fingerprint: string; version: number };
export function nextSemanticHighlight(previous: HighlightState | undefined, fingerprint: string): HighlightState {
  if (!previous) return { fingerprint, version: 0 };
  return previous.fingerprint === fingerprint ? previous : { fingerprint, version: previous.version + 1 };
}
function useSemanticHighlight(fingerprint: string, history?: Map<string, string>, identity = ''): string {
  const [state, setState] = useState<HighlightState>(() => ({
    fingerprint: history?.get(identity) ?? fingerprint,
    version: 0,
  }));
  if (state.fingerprint !== fingerprint) setState(nextSemanticHighlight(state, fingerprint));
  useLayoutEffect(() => {
    if (!history) return;
    history.set(identity, fingerprint);
    if (history.size > 512) history.delete(history.keys().next().value!);
  }, [history, identity, fingerprint]);
  return state.version ? `semantic-change semantic-change-${state.version % 2}` : '';
}
// The review time a lane orders rounds by: finish, else start. This matches
// the server's timeline view.
export function reviewRunTime(run: ReviewRunSummary): number {
  return Date.parse(run.finished_at || run.started_at) || 0;
}
export function runDisplayFingerprint(run: ReviewRunSummary, head: string): string {
  // A known older head has the same pill presentation as a known current head.
  return JSON.stringify([
    run.channel,
    run.outcome,
    run.found,
    run.accepted,
    run.routed,
    run.fixed,
    run.complete,
    run.finalized,
    run.attributable,
    run.retained_undecided,
    run.current_accepted,
    run.current_pending_fixes,
    run.current_routed,
    run.current_accepted_severity,
    run.finished_at,
    reviewStart(run),
    Boolean(head && run.head_sha),
  ]);
}
export function pullDisplayFingerprint(pull: ReviewPullSummary): string {
  return JSON.stringify([
    pull.number,
    pull.title,
    pull.state,
    pull.ci_state,
    pull.mergeability,
    pull.merge_status,
    ...(pull.priority ? ['priority'] : []),
    ...(pull.parent_base_moved ? ['parent_base_moved'] : []),
    ...(pull.stack_waits?.length ? [pull.stack_waits.map((w) => [w.channel, w.pull_number, w.reason])] : []),
    pull.diff,
    pull.parent_pull_number,
    pull.is_draft,
    pull.merged_at,
    pull.closed_at,
    pull.complete,
    pull.head_sha,
    pull.run_count,
    [pull.run_counts.hosted, pull.run_counts.cli, pull.run_counts.subagent, pull.run_counts.manual],
    pull.attempt_count,
    pull.latest_attempts.map((attempt) => [
      attempt.channel,
      attempt.state,
      attempt.reason,
      attempt.finished_at || attempt.started_at,
    ]),
    pull.recent_runs.map((run) => runDisplayFingerprint(run, pull.head_sha)),
  ]);
}
export function findingDisplayFingerprint(finding: ReviewFinding): string {
  const route = finding.route;
  return JSON.stringify([
    finding.title,
    finding.detail,
    finding.severity,
    finding.disposition,
    finding.decision_reason,
    finding.actor,
    finding.decided_at,
    route
      ? [route.target_pull_number, route.disposition, route.state, route.reason, route.actor, route.decided_at]
      : null,
    route?.fix_sha ?? finding.fix_sha,
    route?.proof_note ?? finding.proof_note,
    route?.fixed_at ?? finding.resolved_at,
    finding.operational_proof,
  ]);
}
function partialCLIResult(run: ReviewRunSummary): boolean {
  return (
    run.source === 'native-executor' &&
    run.channel === 'cli' &&
    ['failed', 'cancelled', 'rate_limited'].includes(run.outcome) &&
    !run.complete &&
    (run.found > 0 || run.finalized)
  );
}
function visibleReviewCounts(run: ReviewRunSummary) {
  const settled = run.finalized || (partialCLIResult(run) && run.retained_undecided === 0);
  // Show the current accepted count: a finding accepted at capture and later
  // rejected no longer counts. The capture-time count stays in the details.
  return {
    accepted: settled ? (run.current_accepted ?? run.accepted) : ('?' as const),
    routed: settled ? (run.current_routed ?? run.routed) : ('?' as const),
  };
}
function acceptedChangedText(run: ReviewRunSummary): string | undefined {
  if (run.current_accepted === undefined || run.current_accepted === run.accepted) return undefined;
  return `${run.accepted} accepted when this run was captured; ${run.current_accepted} still accepted after later decisions`;
}
function partialPendingText(count?: number): string {
  return count === undefined
    ? ' · Adjudication status unknown'
    : count > 0
      ? ' · ' + count + ' undecided · Needs adjudication'
      : '';
}
function RunPill({ run, snapshot, head }: { run: ReviewRunSummary; snapshot: string; head: string }) {
  const { home } = useWorkspace();
  const highlight = useSemanticHighlight(runDisplayFingerprint(run, head));
  const partial = partialCLIResult(run);
  const { accepted, routed } = visibleReviewCounts(run);
  return (
    <Link
      className={`review-round review-outcome-${run.outcome} ${highlight}`}
      to={reviewLink(home, 'runs', run.id, snapshot)}
      aria-label={`Open ${run.channel} run ${run.source_run_id}`}
    >
      <span className="review-channel">{run.channel}</span>
      <strong>
        {run.found}
        <small>found</small>
      </strong>
      <span>{partial ? 'Partial review' : reviewLabel(run.outcome)}</span>
      <span
        className="review-pill-status"
        title={
          run.current_pending_fixes === undefined
            ? 'Current fix inventory unavailable'
            : `${run.current_accepted} currently accepted; ${run.current_pending_fixes} fixes pending`
        }
      >
        {reviewRunPillStatus(run)}
      </span>
      <small title={acceptedChangedText(run)}>
        Accepted: {accepted}
        {acceptedChangedText(run) && ` (was ${run.accepted})`} · Routed: {routed} · {run.fixed} fixed
        {partial && partialPendingText(run.retained_undecided)}
      </small>
      {!run.complete && !partial && <span className="review-warning">Incomplete record</span>}
      {!run.attributable && <span className="review-warning">Attribution unconfirmed</span>}
    </Link>
  );
}
export function missingPullFacts(pull: ReviewPullSummary): string[] {
  const missing: string[] = [];
  if (!pull.head_sha) missing.push('Head commit was not captured.');
  if (!pull.base_ref) missing.push('Base branch was not captured.');
  if (!pull.base_sha) missing.push('Base commit was not captured.');
  if (pull.state === 'unknown') missing.push('Open or closed state is unknown.');
  return missing;
}
function ReviewObservationBadge({ value }: { value: ReviewPullSummary['observation'] }) {
  if (!value || ['current', 'not_enrolled', 'waiting'].includes(value.state)) return null;
  // Incomplete Hosted history alone is not shown: it blocks nothing, and as a
  // strip item it broke the row's alignment.
  if (
    value.state === 'retrying' &&
    value.error === 'external_hosted_identity_unproven' &&
    value.hosted_error === value.error
  )
    return null;
  const localChecks: Record<string, [string, string]> = {
    controller_timeout: ['Controller: Timed out', 'FireController reached its check deadline for this PR.'],
    controller_canceled: ['Controller: Check canceled', 'FireController canceled this PR’s check.'],
    controller_overloaded: ['Controller: Busy', 'FireController could not complete the local check for this PR.'],
    controller_unavailable: ['Controller: Check unavailable', 'FireController could not read local state for this PR.'],
  };
  const local = localChecks[value.error ?? ''];
  const checked = value.last_success_at ? `Last successful PR check: ${time(value.last_success_at)}.` : '';
  const reasons: Record<string, string> = {
    provider_unavailable: 'Couldn’t read GitHub.',
    provider_rate_limited: 'GitHub’s request limit was reached.',
    ci_refresh_unavailable: 'Couldn’t refresh CI.',
  };
  const reason = local?.[1] ?? reasons[value.error ?? ''];
  const text = local?.[0] ?? `GitHub: ${reviewLabel(value.state)}`;
  const title = [text, reason, checked].filter(Boolean).join(' ');
  return (
    <span className="badge neutral review-observation-badge" title={title}>
      {text}
    </span>
  );
}
const movingCIReasons: Record<string, string> = {
  ci_merge_base_mismatch: 'GitHub is still testing an older base.',
  ci_merge_pending: 'Waiting for GitHub to prepare the test merge.',
  ci_merge_identity_unproven: 'Couldn’t match GitHub’s test merge to this PR.',
  ci_candidate_changed: 'The PR or its test merge changed while CI was being checked.',
  ci_target_changed: 'The PR changed during the CI check.',
};
const ciChecksHelp = 'Open the PR’s Checks tab on GitHub for workflow progress.';
const pendingCIReasons: Record<string, string> = {
  ci_required_checks_pending: ciChecksHelp,
  ci_required_check_awaiting_workflow: `A workflow is still running and hasn’t reported the required check yet. ${ciChecksHelp}`,
};
function reviewCIVerdict(state: string | undefined) {
  if (state === 'success' || state === 'failure' || state === 'not_required') {
    return {
      state,
      label: `Required CI: ${state === 'not_required' ? 'None' : reviewLabel(state)}`,
      detail: state === 'not_required' ? 'Optional checks are separate.' : '',
    };
  }
  return undefined;
}

export type ReviewCITone = 'ok' | 'working' | 'bad' | 'waiting' | 'none';
// One colour per real state: a verdict keeps its colour (even when stale),
// running or first checks are working, blocked/unverified reads wait.
export function reviewCITone(display: { state: string; label: string }): ReviewCITone {
  if (display.state === 'success') return 'ok';
  if (display.state === 'failure') return 'bad';
  if (display.state === 'not_required') return 'none';
  if (display.label === 'Checking CI' || display.label === 'CI pending') return 'working';
  return 'waiting';
}
export function reviewCIDisplay(pull: ReviewPullSummary) {
  const observation = pull.observation;
  if (pull.parent_base_moved) {
    const previous = reviewCIVerdict(observation?.ci_gate_state) ?? reviewCIVerdict(pull.ci_state);
    if (previous) return previous;
  }
  const reason = observation?.ci_error ?? '';
  if (pull.state === 'open' && !pull.parent_base_moved && reason === 'ci_merge_base_mismatch') {
    return {
      state: 'unknown',
      label: 'CI for previous base',
      detail: 'The visible run does not cover this PR on its current base. Fresh CI needs the updated comparison.',
    };
  }
  if (pull.state === 'open' && reason === 'ci_later_rerun_unproven') {
    return {
      state: 'unknown',
      label: 'CI rerun not verified',
      detail:
        'GitHub reported a newer attempt for this comparison. The previous pass does not prove that attempt passed.',
    };
  }
  if (pull.state === 'open' && Object.hasOwn(movingCIReasons, reason)) {
    return { state: 'unknown', label: 'Checking CI', detail: movingCIReasons[reason] };
  }
  const attempted = Boolean(observation?.ci_error || observation?.ci_checked_at);
  // Stored ci_state is reset whenever the stored head/base moves, so it always
  // belongs to this card's comparison. comparison_changed only means another
  // writer published newer facts than the observer's last poll. A failed
  // periodic read keeps that stored verdict and reports only ci_error, so a
  // verdict without a gate state but with a CI error is the last known result.
  const stale = attempted && !observation?.ci_gate_state && Boolean(reason) && Boolean(reviewCIVerdict(pull.ci_state));
  const retained = attempted && !stale ? 'unknown' : pull.ci_state;
  const state = observation?.ci_gate_state ?? retained;
  const verdict = reviewCIVerdict(state);
  if (verdict && stale) {
    return {
      ...verdict,
      stale: true,
      detail: [verdict.detail, 'The latest CI check didn’t finish; showing the last result for this revision.']
        .filter(Boolean)
        .join(' '),
    };
  }
  if (verdict) return verdict;
  // The observer binds these fields to the current head, base SHA and base ref.
  if (observation?.ci_gate_state === 'pending' && Object.hasOwn(pendingCIReasons, reason)) {
    return { state: 'pending', label: 'CI pending', detail: pendingCIReasons[reason] };
  }
  if (attempted || observation?.ci_gate_state === 'unknown' || pull.state !== 'open') {
    const state = 'unknown';
    if (reason === 'ci_required_check_missing' && pull.state === 'open' && pull.mergeability === 'conflicting') {
      return {
        state: 'pending',
        label: 'CI blocked by conflicts',
        detail: 'GitHub doesn’t run PR checks while the PR has merge conflicts. Resolve them to run CI.',
      };
    }
    if (reason === 'ci_required_check_missing') {
      return {
        state,
        label: 'Checks not reported',
        detail: `A workflow can be running before its required check appears. ${ciChecksHelp}`,
      };
    }
    if (/^ci_(provider_timeout|collection_deadline)(_|$)/u.test(reason)) {
      return { state, label: 'CI check timed out', detail: ciChecksHelp };
    }
    if (/^ci_provider_rate_limited(_|$)/u.test(reason)) {
      return { state, label: 'CI unverified', detail: 'GitHub’s request limit was reached.' };
    }
    if (/^ci_provider_(unavailable|server_error)(_|$)/u.test(reason)) {
      return { state, label: 'CI unverified', detail: 'Couldn’t get the check results from GitHub.' };
    }
    return { state, label: 'CI unverified', detail: ciChecksHelp };
  }
  return { state: 'unknown', label: 'Checking CI', detail: 'Waiting for the first check of this PR revision.' };
}
const autoMergeMethods = { merge: 'merge commit', squash: 'squash', rebase: 'rebase' };
export function autoMergeSummary(autoMerge: ReviewAutoMerge, now = Date.now()): string {
  const when = autoMerge.enabled_at ? ` ${relativeAge(autoMerge.enabled_at, now)}` : '';
  return `Auto-merge on: ${autoMergeMethods[autoMerge.method]}, enabled by ${autoMerge.enabled_by}${when}`;
}
export function ReviewMergeStatus({ pull }: { pull: ReviewPullSummary }) {
  if (pull.state === 'merged' || pull.state === 'closed') return null;
  const status = pull.merge_status ?? { state: 'unknown' as const, reason: 'merge_state_unknown' };
  if (pull.parent_base_moved && status.state === 'ready')
    return (
      <span
        title="Merge: Waiting. Waiting for verified checks on the updated comparison."
        data-tone="waiting"
        className="badge review-fact-pill review-mergeability review-fact-pending"
      >
        Merge: Waiting
      </span>
    );
  const labels: Record<string, string> = {
    github_behind: 'Behind',
    github_dirty: 'Conflicts',
    github_draft: 'Draft',
    draft: 'Draft',
    github_unstable: 'Optional checks',
    github_has_hooks: 'Hooks',
  };
  const states = { ready: 'Ready', blocked: 'Blocked', pending: 'Waiting', unknown: 'Unknown' };
  const colours = { ready: 'mergeable', blocked: 'conflicting', pending: 'pending', unknown: 'unknown' };
  const tones = { ready: 'ok', blocked: 'bad', pending: 'waiting', unknown: 'none' };
  // Auto-merge renames the pill only; its width share stays the same.
  const autoMerge = status.auto_merge;
  const text = `${autoMerge ? 'Auto-merge' : 'Merge'}: ${labels[status.reason] ?? states[status.state]}`;
  const reasons: Record<string, string> = {
    github_blocked: 'Open the PR on GitHub to see what’s blocking the merge.',
    github_behind: 'This PR needs changes from its base branch.',
    github_unstable: 'GitHub allows the merge. A check that isn’t required is pending or failing.',
    github_has_hooks: 'Waiting for GitHub’s merge hooks.',
  };
  return (
    <span
      title={[
        text,
        reasons[status.reason],
        autoMerge && `${autoMergeSummary(autoMerge)}. GitHub merges this PR when its requirements pass`,
      ]
        .filter(Boolean)
        .join('. ')}
      data-tone={tones[status.state]}
      className={`badge review-fact-pill review-mergeability review-fact-${colours[status.state]}`}
    >
      {text}
    </span>
  );
}
function reviewSizeTooltip(pull: ReviewPullSummary): string | undefined {
  const size = pull.review_size;
  if (!size) return undefined;
  if (size.unavailable) return 'PR size settings are unavailable.';
  const parts: string[] = [];
  if (size.suggested_max_pr_files)
    parts.push(
      `Suggested maximum PR size: ${size.suggested_max_pr_files} ${size.suggested_max_pr_files === 1 ? 'file' : 'files'}.`,
    );
  if (size.max_review_files)
    parts.push(`Maximum review size: ${size.max_review_files} ${size.max_review_files === 1 ? 'file' : 'files'}.`);
  if (size.remaining_files !== undefined)
    parts.push(`${size.remaining_files} ${size.remaining_files === 1 ? 'file' : 'files'} remaining.`);
  if (size.excess_files !== undefined)
    parts.push(`Maximum exceeded by ${size.excess_files} ${size.excess_files === 1 ? 'file' : 'files'}.`);
  return parts.join(' ') || undefined;
}

function reviewCITooltip(pull: ReviewPullSummary, display: ReturnType<typeof reviewCIDisplay>): string | undefined {
  const gate = pull.observation?.ci_gate_ref;
  const scope =
    gate && pull.base_ref && gate !== pull.base_ref ? `Checks for ${gate} on the PR against ${pull.base_ref}.` : '';
  const checked = pull.observation?.ci_checked_at ? `Last checked ${time(pull.observation.ci_checked_at)}.` : '';
  const previousBase = pull.parent_base_moved ? 'Checks for the base this PR still targets.' : '';
  return [previousBase, display.detail, scope, checked].filter(Boolean).join(' ') || undefined;
}

function ReviewBaseTarget({ pull }: { pull: ReviewPullSummary }) {
  const { session } = useWorkspace();
  const branch = pull.base_ref.trim();
  const parent = pull.parent_pull_number;
  const label = parent ? `Based on PR #${parent}` : branch ? `Based on ${branch}` : 'Base unknown';
  if (!label) return null;
  const href =
    parent || branch
      ? githubLink(session.project, parent ? `pull/${parent}` : `tree/${encodeURIComponent(branch)}`)
      : undefined;
  return href ? (
    <a className="review-base-target" href={href} target="_blank" rel="noopener noreferrer">
      {label}
    </a>
  ) : (
    <span className="review-base-target">{label}</span>
  );
}

export function ReviewPullFacts({ pull, status }: { pull: ReviewPullSummary; status?: ReviewQueueBadge }) {
  const missing = missingPullFacts(pull);
  const ci = reviewCIDisplay(pull);
  const ciScope = pull.parent_base_moved ? 'previous base' : pull.observation?.ci_gate_ref;
  // Counts come from the same CI read as the failure verdict; a running count would go stale between reads.
  const failedChecks =
    ci.state === 'failure' && pull.observation?.ci_gate_state === 'failure'
      ? pull.observation.ci_failed_checks
      : undefined;
  const requiredChecks = pull.observation?.ci_required_checks;
  const ciTitle = [
    [ci.label, ciScope].filter(Boolean).join(', '),
    failedChecks && requiredChecks ? `${failedChecks} of ${requiredChecks} required checks failed` : '',
    reviewCITooltip(pull, ci),
  ]
    .filter(Boolean)
    .join('. ');
  const base = pull.parent_pull_number
    ? `Based on PR #${pull.parent_pull_number}`
    : pull.base_ref.trim()
      ? `Based on ${pull.base_ref.trim()}`
      : 'Base unknown';
  const diffTitle = pull.diff
    ? `${base} · ${pull.diff.files.toLocaleString('en-US')} files · +${pull.diff.additions.toLocaleString('en-US')} / −${pull.diff.deletions.toLocaleString('en-US')} lines`
    : base;
  const primaryStatus = (
    <>
      {pull.state === 'merged' || pull.state === 'closed' ? (
        <span className={`badge review-state-${pull.state}`} title={reviewLabel(pull.state)}>
          {reviewLabel(pull.state)}
        </span>
      ) : pull.state === 'open' && pull.is_draft ? (
        <span className="badge review-state-draft" title="Draft">
          Draft
        </span>
      ) : pull.state === 'open' && status ? (
        <span className={`badge review-position-${status.kind}`} title={`${status.text}. ${status.description}`}>
          {status.text}
        </span>
      ) : null}
    </>
  );
  return (
    <div className="review-pull-facts">
      {primaryStatus}
      {(pull.state === 'merged' || pull.state === 'closed') && finishedAt(pull) && (
        <strong className="review-merged-age">
          <RelativeTime value={finishedAt(pull)!} />
        </strong>
      )}
      <span className="badge review-fact-pill review-diff" title={diffTitle}>
        <ReviewBaseTarget pull={pull} />
        {pull.diff && (
          <>
            <DetailGap />
            {pull.review_size ? (
              <span
                className={`review-file-count${pull.review_size.above_suggested || pull.review_size.excess_files ? ' review-size-exceeded' : ''}`}
                title={reviewSizeTooltip(pull)}
              >
                {pull.diff.files.toLocaleString('en-US')}
              </span>
            ) : (
              pull.diff.files.toLocaleString('en-US')
            )}{' '}
            files
            <DetailGap />
            <span className="review-detail-soft">
              <strong className="review-additions">+{pull.diff.additions.toLocaleString('en-US')}</strong> /{' '}
              <strong className="review-deletions">−{pull.diff.deletions.toLocaleString('en-US')}</strong> lines
            </span>
          </>
        )}
      </span>
      {pull.state !== 'merged' && pull.state !== 'closed' && (
        <span
          title={ciTitle}
          data-tone={reviewCITone(ci)}
          className={`badge review-fact-pill review-ci review-fact-${ci.state}`}
        >
          {ci.label}
          {failedChecks ? (
            <>
              <DetailGap />
              {failedChecks} failed
            </>
          ) : null}
          {ciScope ? (
            <>
              <DetailGap />
              <span className="review-detail-soft">{ciScope}</span>
            </>
          ) : null}
          {'stale' in ci && ci.stale && (
            <span className="review-ci-stale" role="img" aria-label="Latest check didn’t finish" />
          )}
        </span>
      )}
      <ReviewMergeStatus pull={pull} />
      <ReviewObservationBadge value={pull.observation} />
      {missing.length > 0 && (
        <details className="review-missing-facts">
          <summary>Missing PR details</summary>
          <ul>
            {missing.map((detail) => (
              <li key={detail}>{detail}</li>
            ))}
          </ul>
        </details>
      )}
    </div>
  );
}
// Global stored positions preserve gaps in filtered pages; legacy pages require known predecessors.
export function reviewQueueDistances(
  items: ReviewPullSummary[],
  firstPage: boolean,
  headPosition?: number,
): (number | undefined)[] {
  if (headPosition !== undefined || items.some((item) => item.queue_position !== undefined)) {
    return items.map((item) =>
      headPosition === undefined || item.queue_position === undefined
        ? undefined
        : item.queue_position < headPosition
          ? item.queue_position - headPosition
          : item.queue_position - headPosition + 1,
    );
  }
  let head: number | undefined;
  if (firstPage)
    for (let index = 0; index < items.length; index++) {
      if (items[index].state === 'open') {
        head = index;
        break;
      }
      if (items[index].state !== 'merged' && items[index].state !== 'closed') break;
    }
  return items.map((_, index) => (head === undefined ? undefined : index < head ? index - head : index - head + 1));
}
export function formatQueueDistance(value: number): string {
  return `${value < 0 ? '−' : '+'}${String(Math.abs(value)).padStart(2, '0')}`;
}
export function groupReviewQueue(items: ReviewPullSummary[], groups: ReviewGroup[]) {
  const titles = new Map<number, string>();
  for (const group of groups)
    for (const number of group.pull_numbers) if (!titles.has(number)) titles.set(number, group.title);
  const sections: { title?: string; rows: { pull: ReviewPullSummary; index: number }[] }[] = [];
  items.forEach((pull, index) => {
    const title = titles.get(pull.number),
      previous = sections.at(-1);
    if (previous && previous.title === title) previous.rows.push({ pull, index });
    else sections.push({ title, rows: [{ pull, index }] });
  });
  const occurrences = new Map<string | undefined, number>();
  return sections.map((section) => {
    const occurrence = occurrences.get(section.title) ?? 0;
    occurrences.set(section.title, occurrence + 1);
    return { ...section, key: JSON.stringify([section.title ?? null, occurrence]) };
  });
}
export function ReviewHistoryLink({ number, snapshot }: { number: number; snapshot: string }) {
  const { home } = useWorkspace();
  return (
    <Link
      className="review-details-link"
      to={reviewLink(home, 'pulls', number, snapshot)}
      aria-label={`Review history for PR #${number}`}
    >
      Review history ↗
    </Link>
  );
}
export function ReviewQueueRow({
  pull,
  snapshot,
  order,
  progress,
  fronts,
  channels,
  footer,
  anchor = true,
  rail,
  deferPreview = false,
  groupTitle,
  scheduling = true,
  awaitProgress = false,
}: {
  pull: ReviewPullSummary;
  snapshot: string;
  order?: { distance?: number; index: number };
  progress?: ReviewProgressItem;
  fronts?: ReviewFronts;
  channels?: ('hosted' | 'cli')[];
  footer?: ReactNode;
  anchor?: boolean;
  rail?: boolean;
  deferPreview?: boolean;
  groupTitle?: string;
  scheduling?: boolean;
  /** Live views: the status badge waits for this PR's round progress, so a
   * closed PR never shows an order-only "Review queue" while closure loads. */
  awaitProgress?: boolean;
}) {
  const { session, home } = useWorkspace();
  const highlight = useSemanticHighlight(pullDisplayFingerprint(pull));
  const external = githubLink(session.project, `pull/${pull.number}`);
  const position =
    order &&
    (order.distance === undefined ? String(order.index + 1).padStart(2, '0') : formatQueueDistance(order.distance));
  const front = order?.distance === 1;
  const [badge] = awaitProgress && !progress ? [] : reviewQueueBadges(pull, snapshot, fronts, progress, channels);
  const channelPosition = (channel: 'hosted' | 'cli') => {
    const position = reviewChannelPosition(pull, snapshot, channel, fronts, progress);
    // A recorded request can still say Queued through the lane's own progress.
    // Suppress only the redundant position inferred from the overall order;
    // naming the PR this lane waits on is not redundant.
    return badge?.kind === 'queued' && !pull.is_draft && position?.text === 'Queued' && !position.waitingOn
      ? undefined
      : position;
  };
  const pauseReason = useReviewPullPause(pull.number);
  const incoming =
    anchor && pull.state === 'open' && progress?.pull_number === pull.number
      ? progress.incoming_routes_pending
      : undefined;
  const scheduleChannels = (['hosted', 'cli'] as const).filter((channel) => !channels || channels.includes(channel));
  const roundsProgress = progress?.pull_number === pull.number ? progress.channels : undefined;
  // Above 900px the Scheduling block sits in a column left of the card. At
  // 900px or less the same grouped controls move inside the card.
  const inCard = useInCardSchedule();
  const schedule = scheduling && pull.state === 'open' && (
    <ReviewPullScheduleBlock
      number={pull.number}
      channels={scheduleChannels}
      progress={roundsProgress}
      runCounts={pull.run_counts}
    />
  );
  // A lane the project's review setup leaves out, with nothing recorded, is not shown.
  const hiddenChannels = (['hosted', 'cli'] as const).filter(
    (channel) =>
      channels &&
      !channels.includes(channel) &&
      !pull.run_counts?.[channel] &&
      !pull.latest_attempts.some((attempt) => attempt.channel === channel),
  );
  return (
    <>
      {!inCard && (scheduling || groupTitle) && (
        <li className="review-queue-schedule" aria-hidden={schedule || groupTitle ? undefined : true}>
          {groupTitle && (
            <p className="review-queue-group-title review-schedule-group-title" aria-hidden="true">
              {groupTitle}
            </p>
          )}
          {schedule}
        </li>
      )}
      <ReviewRowDisplay
        id={anchor ? `review-pr-${pull.number}` : undefined}
        lifecycle={pull.state}
        rail={rail ?? !!order}
        position={position}
        positionLabel={
          order &&
          (order.distance === undefined
            ? `Stored order ${position} on this page`
            : `Queue distance ${position}${front ? ': first open PR' : ''}`)
        }
        number={pull.number}
        title={pull.title}
        url={external}
        className={`${pull.state === 'open' && pull.is_draft ? 'review-row-draft ' : ''}${front ? 'review-row-front ' : ''}${badge ? `review-status-${badge.kind} ` : ''}${highlight}`}
        priority={pull.priority === true}
        facts={<ReviewPullFacts pull={pull} status={badge} />}
        footer={
          <div className="review-row-footer-controls">
            {incoming !== undefined && incoming > 0 && (
              <Link className="review-details-link" to={reviewLink(home, 'pulls', pull.number, snapshot)}>
                {incoming} incoming routed {incoming === 1 ? 'finding' : 'findings'}
              </Link>
            )}
            {footer === undefined ? <ReviewHistoryLink number={pull.number} snapshot={snapshot} /> : footer}
          </div>
        }
      >
        {inCard && schedule}
        <ReviewRunsView
          summaryPreview={deferPreview ? 'nearby' : 'eager'}
          readingPrefix={anchor ? `review-pr-${pull.number}` : undefined}
          number={pull.number}
          snapshot={snapshot}
          head={pull.head_sha}
          parentBaseMoved={pull.parent_base_moved === true}
          parentPullNumber={pull.parent_pull_number}
          stackWaits={pull.stack_waits}
          historical={pull.state === 'merged' || pull.state === 'closed'}
          pauseReason={pauseReason}
          attempts={pull.latest_attempts}
          recentRuns={pull.recent_runs}
          expected={pull.run_count}
          channelTotals={pull.run_counts}
          progress={progress}
          positions={{ hosted: channelPosition('hosted'), cli: channelPosition('cli') }}
          hiddenChannels={hiddenChannels}
        />
      </ReviewRowDisplay>
    </>
  );
}
export function reviewQueueQuery(
  session: Session,
  key: readonly string[],
  view: 'recent' | 'merged',
  cursor = '',
  snapshot = 'current',
  fresh = false,
) {
  return {
    queryKey: [...key, 'reviews', snapshot, 'queue', view, cursor],
    queryFn: ({ signal }: { signal: AbortSignal }) =>
      session.api.reviewQueue({ limit: pageSize, view, ...(cursor ? { cursor } : {}) }, signalFor(session, signal)),
    staleTime: Infinity,
    // Live events refresh the queue and restart this timer, and it pauses in
    // background tabs. It only keeps time-based observation health current.
    refetchInterval: 300_000,
    ...(fresh ? { refetchOnMount: 'always' as const } : {}),
  };
}
export function ReviewQueueView({ embedded = false, history = false }: { embedded?: boolean; history?: boolean }) {
  // Each view has its own opaque cursor/snapshot lifetime, including navigation
  // between routes that reuse this component type.
  const location = useLocation();
  const jumpToHead = !history && location.hash === reviewQueueHeadHash;
  // A head jump starts at the current first page, including repeated clicks
  // and reloads after a reader paginated to retained historical observations.
  return (
    <ReviewQueueWindow
      key={`${history ? 'merged' : 'recent'}:${jumpToHead ? location.key : ''}`}
      embedded={embedded}
      history={history}
      jumpToHead={jumpToHead}
    />
  );
}
function ReviewQueueWindow({
  embedded,
  history,
  jumpToHead,
}: {
  embedded: boolean;
  history: boolean;
  jumpToHead: boolean;
}) {
  const label = useProjectHeading('reviews');
  const location = useLocation();
  const restoringPosition = useContext(RestoringReadingPosition);
  const groups = usePresentation()?.review_groups ?? [];
  const { session, key, home } = useWorkspace();
  const scope = JSON.stringify([
    session.instanceId,
    session.project.id,
    session.binding?.sessionID ?? session.nonce,
    session.worker?.id ?? '',
    history ? 'merged' : 'recent',
  ]);
  const [window, setWindow, windowSaved] = useReloadWindow<QueueWindow>(
    scope,
    { trail: [''], index: 0, snapshot: 'current' },
    validQueueWindow,
    location.key,
    useNavigationType() === 'POP',
    !jumpToHead,
  );
  const paging = {
    cursor: window.trail[window.index],
    number: window.index + 1,
    previous: () => setWindow((value) => ({ ...value, index: Math.max(0, value.index - 1) })),
    next: (cursor: string) =>
      setWindow((value) => ({
        trail: [...value.trail.slice(0, value.index + 1), cursor],
        index: value.index + 1,
        snapshot: page?.snapshot_id ?? value.snapshot,
      })),
  };
  const continuationSnapshot = window.snapshot;
  const [windowNotice, setWindowNotice] = useState('');
  const query = useQuery(
    reviewQueueQuery(
      session,
      key,
      history ? 'merged' : 'recent',
      paging.cursor,
      paging.number === 1 ? 'current' : continuationSnapshot,
      jumpToHead && paging.number === 1,
    ),
  );
  const fronts = useReviewFronts(!history && !!query.data?.configured);
  // A pinned cursor cannot converge to current fronts. Render its latest health
  // overlays without retaining a coherent frame or scheduling futile repairs.
  const frame = useReviewQueueFrame(
    JSON.stringify([...key, 'review-queue', paging.cursor]),
    query,
    fronts,
    !history && !paging.cursor,
  );
  const page = history ? query.data : frame?.queue;
  const progress = useReviewProgress(history ? [] : (page?.items ?? []));
  const currentFronts = !history && page ? currentReviewFronts(page.snapshot_id, page.items, frame?.fronts) : undefined;
  const channels =
    !history && frame?.fronts?.configured ? frame.fronts.channels.map((channel) => channel.channel) : undefined;
  const displayItems = page ? (history ? page.items : recentMergedDisplayOrder(page.items)) : [];
  const storedDistances = page ? reviewQueueDistances(displayItems, paging.number === 1, page.head_position) : [];
  const distances = history ? storedDistances : recentMergedDisplayDistances(displayItems, storedDistances);
  const sections = page ? groupReviewQueue(displayItems, groups) : [];
  // A cached or retained frame can still name yesterday's head. Explicit
  // head navigation waits for its fresh read and matching displayed frame.
  const jumpPage =
    jumpToHead && (query.isFetching || query.error || page?.snapshot_id !== query.data?.snapshot_id) ? undefined : page;
  const jumpUnavailable =
    !query.isFetching &&
    Boolean(query.error || (!fronts.isFetching && fronts.error && page?.snapshot_id !== query.data?.snapshot_id));
  useReviewQueueJump(jumpPage, location.hash, location.key, restoringPosition, !history, jumpUnavailable);
  // A head jump follows continuations until the page holding the head loads.
  // Any manual page change ends the search, so Previous never bounces back.
  const seekingHead = useRef(jumpToHead && !history);
  const followedCursor = useRef('');
  const headCursor =
    seekingHead.current && !restoringPosition && jumpPage?.cursor !== followedCursor.current
      ? reviewQueueHeadCursor(jumpPage)
      : undefined;
  useEffect(() => {
    if (!jumpPage || restoringPosition || jumpPage.cursor === followedCursor.current) return;
    if (!headCursor) {
      seekingHead.current = false;
      return;
    }
    followedCursor.current = headCursor;
    paging.next(headCursor);
    // paging.next is recreated each render; the cursor identifies the step.
  }, [headCursor, jumpPage, restoringPosition]);
  useEffect(() => {
    if (
      paging.number > 1 &&
      query.error instanceof ApiError &&
      (query.error.code === 'invalid_cursor' || query.error.status === 404)
    ) {
      setWindow({ trail: [''], index: 0, snapshot: 'current' });
      setWindowNotice('The saved queue page is unavailable. Showing the first page.');
    }
  }, [query.error, paging.number]);
  const paginationHead = !history && paging.number === 1 ? reviewQueueHeadTarget(page) : undefined;
  const requestPageScroll = useReviewQueuePaginationScroll(
    paging.cursor,
    !query.isFetching && !!page && page.snapshot_id === query.data?.snapshot_id,
    !!query.error,
    paginationHead,
  );
  const navigation = {
    ...paging,
    reloadRetained: windowSaved && validQueueWindow(window),
    previous: () => {
      seekingHead.current = false;
      requestPageScroll();
      paging.previous();
    },
    next: (cursor: string) => {
      seekingHead.current = false;
      requestPageScroll();
      paging.next(cursor);
    },
  };
  return (
    <section
      id="review-queue"
      data-reading-region="reviews"
      data-reading-ready={!query.isPending}
      className={embedded ? 'delivery-reviews' : ''}
      aria-labelledby="review-queue-title"
    >
      <div className="delivery-section-heading tab-heading">
        <h2 id="review-queue-title">{history ? 'Queue history' : label}</h2>
        <div className="review-queue-tools">
          {!history && <ReviewSchedulingBar />}
          {history ? (
            <Link className="review-details-link review-queue-history-link" to={`${home}/reviews`}>
              Back to review queue ↗
            </Link>
          ) : (
            <Link className="review-details-link review-queue-history-link" to={`${home}/reviews/history`}>
              Queue history ↗
            </Link>
          )}
          {page?.configured && <ReviewQueueTechnicalDetails value={page} />}
        </div>
      </div>
      <div className={embedded ? undefined : 'panel review-page-body'}>
        <>
          {windowNotice && (
            <p className="notice" role="status">
              {windowNotice}
            </p>
          )}
          <ReadState error={query.error} loading={query.isPending} empty={false} retained={!!page}>
            {page &&
              (page.configured ? (
                <>
                  {!history && <ReviewRoutedFindings />}
                  {!history && <ReviewDeferredFindings />}
                  <ReviewNotice history={history} />
                  {!history && fronts.error && <p className="notice">Review position could not be loaded.</p>}
                  {!history && progress.error && (
                    <p className="notice">
                      Current round limits could not be loaded. Retained review history remains available.
                    </p>
                  )}
                  <section
                    id="review-queue-list"
                    data-reading-anchor="review-queue-list"
                    className={embedded ? 'panel review-queue-panel' : 'review-queue-panel'}
                  >
                    {sections.map((section, sectionIndex) => (
                      <section
                        key={section.key}
                        className={`review-queue-group${section.title ? '' : ' review-queue-ungrouped'}`}
                        {...(section.title ? { 'aria-labelledby': `review-group-${sectionIndex}` } : {})}
                      >
                        {section.title && (
                          <h3 id={`review-group-${sectionIndex}`} className="review-queue-group-title">
                            {section.title}
                          </h3>
                        )}
                        <ul className="review-queue">
                          {section.rows.map(({ pull, index }, rowIndex) => (
                            <ReviewQueueRow
                              key={pull.number}
                              groupTitle={rowIndex === 0 ? section.title : undefined}
                              deferPreview
                              pull={pull}
                              snapshot={page.snapshot_id}
                              order={{ distance: distances[index], index }}
                              progress={
                                history
                                  ? undefined
                                  : progress.data?.items.find((item) => item.pull_number === pull.number)
                              }
                              fronts={currentFronts}
                              channels={channels}
                              awaitProgress={!history}
                            />
                          ))}
                        </ul>
                      </section>
                    ))}
                    {page.items.length === 0 && (
                      <p className="empty">
                        {history
                          ? 'No merged pull requests in queue history.'
                          : 'No pull requests in the review queue.'}
                      </p>
                    )}
                    {(page.has_more || paging.number > 1) && (
                      <Pager
                        paging={navigation}
                        page={page}
                        label={history ? 'queue history' : 'review queue'}
                        busy={query.isFetching}
                      />
                    )}
                  </section>
                </>
              ) : (
                <section className="panel empty">
                  <h3>No review queue yet</h3>
                </section>
              ))}
          </ReadState>
        </>
      </div>
    </section>
  );
}
// Read a width-sized preview with bounded refill pages. Failed starts stay
// in full history and cannot consume completed-round preview slots.
type CompletedPreviewPage = ReviewArchivePage<ReviewRunSummary> & { previewLimited?: boolean };
export async function readCompletedRunPreview(
  read: (cursor: string | undefined, signal: AbortSignal) => Promise<ReviewArchivePage<ReviewRunSummary>>,
  signal: AbortSignal,
  capacity = 6,
): Promise<CompletedPreviewPage> {
  let first: ReviewArchivePage<ReviewRunSummary> | undefined;
  let cursor: string | undefined;
  const cursors = new Set<string>(),
    ids = new Set<string>(),
    completed: ReviewRunSummary[] = [];
  for (let pages = 0; pages < Math.ceil(capacity / 100) * 3; pages++) {
    signal.throwIfAborted();
    const page = await read(cursor, signal);
    signal.throwIfAborted();
    if (
      (first &&
        (['project_id', 'revision', 'snapshot_id', 'source', 'observed_at', 'recorded_at'] as const).some(
          (field) => page[field] !== first![field],
        )) ||
      page.items.some((run) => ids.has(run.id)) ||
      (page.has_more && (!page.cursor || cursors.has(page.cursor)))
    )
      throw new ApiError('invalid_response', 'The retained round preview returned an inconsistent continuation.');
    first ??= page;
    for (const run of page.items) {
      ids.add(run.id);
      if (run.outcome === 'completed') completed.push(run);
    }
    if (page.cursor) cursors.add(page.cursor);
    if (completed.length >= capacity || !page.has_more || pages === Math.ceil(capacity / 100) * 3 - 1)
      return {
        ...page,
        items: completed.slice(0, capacity),
        ...(completed.length < capacity && page.has_more ? { previewLimited: true } : {}),
      };
    cursor = page.cursor;
  }
  throw new ApiError('invalid_response', 'The retained round preview is unavailable.');
}
function useReviewArchive<T extends ReviewRunSummary | ReviewAttemptItem>(
  feed: 'runs' | 'attempts',
  number: number,
  snapshot: string,
  expected: number,
  channel?: ReviewChannel,
  limit = pageSize,
  view?: 'timeline',
  completedPreview: number | false = false,
  enabled = true,
  retainPreviousSnapshot = true,
  // Queue lanes pass the pull's run-display fingerprint. Their cache then
  // follows the PR's own runs instead of the project-wide snapshot, so a
  // review change on another PR neither refetches nor redraws this lane.
  contentKey?: string,
) {
  const { session, key } = useWorkspace();
  const read = useCallback(
    (cursor: string | undefined, signal: AbortSignal) => {
      const options = {
        snapshot,
        limit,
        ...(view ? { view } : {}),
        ...(channel ? { channel } : {}),
        ...(cursor ? { cursor } : {}),
      };
      return (
        completedPreview
          ? readCompletedRunPreview(
              (next, selectedSignal) =>
                session.api.reviewRuns(number, { ...options, ...(next ? { cursor: next } : {}) }, selectedSignal),
              signalFor(session, signal),
              completedPreview,
            )
          : feed === 'runs'
            ? session.api.reviewRuns(number, options, signalFor(session, signal))
            : session.api.reviewAttempts(number, options, signalFor(session, signal))
      ) as Promise<ReviewArchivePage<T> & { previewLimited?: boolean }>;
    },
    [session.api, session.controller, feed, number, snapshot, channel, limit, view, completedPreview],
  );
  const scope = JSON.stringify([
    key,
    number,
    feed,
    channel,
    limit,
    view,
    completedPreview,
    // A queue lane's own content key, not the project snapshot, decides when
    // its retained pages are stale. Another PR's change keeps them; a change to
    // this PR's runs drops them so old pills never stand in for new runs.
    contentKey ?? (retainPreviousSnapshot ? undefined : snapshot),
  ]);
  const readCurrent = useRef(read);
  useLayoutEffect(() => {
    readCurrent.current = read;
  }, [read]);
  const archive = useMemo(
    () =>
      new ReviewArchive<T>(
        (cursor, signal) => readCurrent.current(cursor, signal),
        (item) => ('id' in item ? item.id : JSON.stringify([item.source, item.source_attempt_id])),
      ),
    [scope],
  );
  const query = useQuery({
    queryKey: [
      ...key,
      ...(contentKey === undefined ? ['reviews', snapshot] : [reviewLaneRunsDomain]),
      'pull',
      number,
      feed,
      ...(channel ? [channel] : []),
      ...(view ? [view] : []),
      'archive-first',
      limit,
      ...(completedPreview && completedPreview !== limit ? [completedPreview] : []),
      ...(contentKey === undefined ? [] : [contentKey]),
    ],
    queryFn: ({ signal }) => read(undefined, signal),
    enabled: enabled && expected > 0,
    staleTime: Infinity,
  });
  const first = useRetainedRead(scope, query.data, expected > 0);
  const missing = useMemo(
    () =>
      expected > 0 && first?.items.length === 0 && !first.previewLimited
        ? new ApiError('invalid_response', 'The retained review history is missing its expected rounds.')
        : undefined,
    [expected, first],
  );
  const error = query.error ?? missing;
  const state = useSyncExternalStore(archive.subscribe, archive.snapshot, archive.snapshot);
  const loadingFirst = expected > 0 && !first && query.isPending;
  useLayoutEffect(() => {
    archive.reset(first, loadingFirst);
  }, [archive, first, loadingFirst]);
  useLayoutEffect(() => {
    const cancel = () => archive.cancel();
    session.controller.signal.addEventListener('abort', cancel, { once: true });
    return () => {
      session.controller.signal.removeEventListener('abort', cancel);
      cancel();
    };
  }, [archive, session.controller]);
  const current = !first || contentKey !== undefined || first.snapshot_id === snapshot;
  const displayedExpected = useRetainedRead(`${scope}:count`, current ? expected : undefined, expected > 0) ?? expected;
  return {
    ...state,
    previewLimited: first?.previewLimited ?? false,
    expected: displayedExpected,
    snapshot: state.snapshot ?? first?.snapshot_id ?? snapshot,
    busy: state.busy || query.isFetching || !current,
    error: error ?? state.error,
    loading: expected > 0 && !first && query.isPending && state.items.length === 0,
    more: () => {
      if (!query.isFetching && current) void archive.more();
    },
  };
}
function ArchiveProgress({
  shown,
  expected,
  snapshot,
  label,
  hasMore,
  busy,
  more,
}: {
  shown: number;
  expected: number;
  snapshot: string;
  label: string;
  hasMore: boolean;
  busy: boolean;
  more(): void;
}) {
  if (!hasMore && shown === expected) return null;
  return (
    <div className="pager">
      <span>
        {shown} of {expected} {label}
        {!hasMore && <small>History count changed; refresh to reload.</small>}
      </span>
      {hasMore && (
        <button type="button" onClick={more} disabled={busy}>
          Load more {label}
        </button>
      )}
    </div>
  );
}
export function ReviewAttempts({
  number,
  snapshot,
  expected: latestExpected,
  sourceRetries = [],
}: {
  number: number;
  snapshot: string;
  expected: number;
  sourceRetries?: ReviewSourceRetry[];
}) {
  const archive = useReviewArchive<ReviewAttemptItem>('attempts', number, snapshot, latestExpected);
  const expected = archive.expected;
  return (
    <section className="panel review-attempts" aria-label={`PR #${number} attempts`}>
      <details>
        <summary>Attempts ({expected})</summary>
        {!!archive.error && (
          <ReadState error={archive.error} loading={false} empty={false}>
            {null}
          </ReadState>
        )}
        {archive.loading ? (
          <PageSkeleton rows={2} label="Loading retained attempts" />
        ) : archive.items.length === 0 ? (
          <p className="review-empty">{expected === 0 ? 'No attempts recorded.' : 'No attempts loaded.'}</p>
        ) : (
          <ul>
            {archive.items.map((attempt) => {
              const reason = reviewAttemptReason(attempt);
              const retry =
                attempt.source === 'native-executor' &&
                attempt.state === 'held' &&
                attempt.reason === 'source_rate_limit_wait'
                  ? sourceRetries.find((candidate) => candidate.attempt_id === attempt.source_attempt_id)
                  : undefined;
              return (
                <li key={JSON.stringify([attempt.source, attempt.source_attempt_id])}>
                  <div>
                    <span className="review-channel">{attempt.channel}</span>
                    <strong>{reviewLabel(attempt.state)}</strong>
                    {reason && (
                      <>
                        <small>Reason</small>
                        <span title={attempt.reason}>{reason}</span>
                      </>
                    )}
                    {retry && (
                      <>
                        <small>Retry at or after</small>
                        <time dateTime={retry.retry_not_before}>{time(retry.retry_not_before)}</time>
                      </>
                    )}
                  </div>
                  <div>
                    <small>Original source</small>
                    <span>{attempt.source}</span>
                  </div>
                  <div>
                    <small>Started</small>
                    {attempt.started_at ? <RelativeTime value={attempt.started_at} /> : 'Unknown'}
                  </div>
                  <div>
                    <small>Duration</small>
                    {attempt.duration_seconds === null ? 'Unknown' : `${attempt.duration_seconds}s`}
                  </div>
                  <div>
                    <small>Head</small>
                    <code>{attempt.head_sha || 'Unknown'}</code>
                  </div>
                  <div>
                    <small>Source attempt / run</small>
                    <span>{attempt.source_attempt_id}</span>
                    <span>{attempt.source_run_id || 'No run attached'}</span>
                  </div>
                  {attempt.state === 'failed' && hostedImportIncomplete(attempt) && (
                    <HostedUnreadReview attemptID={attempt.source_attempt_id} />
                  )}
                </li>
              );
            })}
          </ul>
        )}
        <ArchiveProgress
          shown={archive.items.length}
          expected={expected}
          snapshot={snapshot}
          label="attempts"
          hasMore={archive.hasMore}
          busy={archive.busy}
          more={archive.more}
        />
      </details>
    </section>
  );
}
export function ReviewPullView() {
  const { number: rawNumber = '' } = useParams();
  const number = /^[1-9][0-9]*$/u.test(rawNumber) ? Number(rawNumber) : NaN;
  const snapshot = useReviewSnapshot();
  const { session, key, home } = useWorkspace();
  const query = useQuery({
    queryKey: [...key, 'reviews', snapshot ?? 'current', 'pull', number],
    queryFn: ({ signal }) => session.api.reviewPull(number, snapshot, signalFor(session, signal)),
    staleTime: Infinity,
  });
  const value = query.data;
  useReviewScheduling(value?.pull.state === 'open');
  const fronts = useReviewFronts(!!value);
  const progress = useReviewProgress(value ? [value.pull] : []);
  const currentProgress = progress.data?.items.find((item) => item.pull_number === number);
  const sourceRetries = currentProgress?.channels.flatMap((channel) =>
    channel.source_retry && !channel.wait?.paused ? [channel.source_retry] : [],
  );
  const currentFronts = value ? currentReviewFronts(value.snapshot_id, [value.pull], fronts.data) : undefined;
  const channels = fronts.data?.configured ? fronts.data.channels.map((channel) => channel.channel) : undefined;
  const queueLink = (
    <Link className="review-details-link" to={`${home}${reviewQueueHeadHash}`}>
      Review queue ↗
    </Link>
  );
  return (
    <article className="review-detail-page">
      <ReadState error={query.error} loading={query.isPending} empty={false}>
        {value && (
          <>
            <ul className="review-queue review-detail-overview" aria-label={`PR #${value.pull.number} overview`}>
              <ReviewQueueRow
                pull={value.pull}
                snapshot={value.snapshot_id}
                progress={currentProgress}
                fronts={currentFronts}
                channels={channels}
                awaitProgress
                footer={queueLink}
                anchor={false}
                rail
              />
            </ul>
            <ReviewRoutedFindings number={number} />
            <ReviewDeferredFindings number={number} />
            <ReviewObligations number={number} excludeRoutes />
            <ReviewRoundHistory
              key={number}
              number={number}
              snapshot={value.snapshot_id}
              head={value.pull.head_sha}
              expected={value.pull.run_count}
              channelTotals={value.pull.run_counts}
              context={<ReviewGitHubThreads pull={value.pull} snapshot={value.snapshot_id} fronts={fronts.data} />}
            />
            <footer className="review-detail-technical">
              <details className="review-comparison-details">
                <summary>Comparison and source details</summary>
                <dl className="review-ref-grid">
                  <div>
                    <dt>Observed head</dt>
                    <dd>
                      <code>{value.pull.head_sha || 'Unknown'}</code>
                    </dd>
                  </div>
                  <div>
                    <dt>Base</dt>
                    <dd>
                      {value.pull.base_ref || 'Unknown'}
                      <code>{value.pull.base_sha}</code>
                    </dd>
                  </div>
                  {value.pull.state === 'open' && value.pull.merge_status?.auto_merge && (
                    <div>
                      <dt>Auto-merge</dt>
                      <dd>
                        <ReviewAutoMergeDetail value={value.pull.merge_status.auto_merge} />
                      </dd>
                    </div>
                  )}
                  <div>
                    <dt>Source</dt>
                    <dd>{value.source}</dd>
                  </div>
                  <div>
                    <dt>Snapshot origin timestamp</dt>
                    <dd>{time(value.observed_at)}</dd>
                  </div>
                  <div>
                    <dt>Recorded</dt>
                    <dd>{time(value.recorded_at)}</dd>
                  </div>
                  <div>
                    <dt>Snapshot</dt>
                    <dd>
                      <code>{value.snapshot_id}</code> · revision {value.revision}
                    </dd>
                  </div>
                </dl>
              </details>
              <ReviewAttempts
                key={`attempts:${number}`}
                number={number}
                snapshot={value.snapshot_id}
                expected={value.pull.attempt_count}
                sourceRetries={sourceRetries}
              />
            </footer>
          </>
        )}
      </ReadState>
    </article>
  );
}
function ReviewAutoMergeDetail({ value }: { value: ReviewAutoMerge }) {
  const method = autoMergeMethods[value.method];
  return (
    <>
      {method[0].toUpperCase() + method.slice(1)}, enabled by {value.enabled_by}
      {value.enabled_at && (
        <>
          {' '}
          <RelativeTime value={value.enabled_at} label="Enabled" />
        </>
      )}
    </>
  );
}
function reviewStart(run: ReviewRunSummary): { value: string; label: string } | undefined {
  if (run.display_start_at)
    return {
      value: run.display_start_at,
      label: run.channel === 'hosted' ? 'Assumed start (CodeRabbit activity seen)' : 'Started',
    };
  if (run.source === 'github-hosted-observer')
    return run.display_request_at
      ? { value: run.display_request_at, label: 'Assumed start (review requested)' }
      : undefined;
  if (!run.started_at) return undefined;
  return {
    value: run.started_at,
    label:
      run.source === 'native-executor' && run.channel === 'hosted' ? 'Assumed start (review requested)' : 'Started',
  };
}
function reviewEndLabel(run: ReviewRunSummary): string {
  return run.source === 'github-hosted-observer' ? 'Published' : 'Finished';
}
function reviewAge(run: ReviewRunSummary, start = reviewStart(run)): { value: string; label: string } | undefined {
  return (
    start ?? (run.finished_at ? { value: run.finished_at, label: `${reviewEndLabel(run)} (start unknown)` } : undefined)
  );
}
// A merged or closed PR needs no more adjudication; its findings stay on record.
export function reviewRunPillStatus(run: ReviewRunSummary, closedPull = false): string {
  const adjudicate = closedPull ? 'Closed with PR' : 'Needs adjudication';
  if (partialCLIResult(run)) {
    if ((run.retained_undecided ?? 0) > 0) return adjudicate;
    if (!run.finalized && run.retained_undecided === undefined && (run.current_pending_fixes ?? 0) === 0)
      return 'Status unknown';
  } else {
    if (!run.complete || !run.attributable) return 'Incomplete';
    if (!run.finalized) return adjudicate;
  }
  return run.current_pending_fixes === undefined
    ? 'Reviewed'
    : run.current_pending_fixes > 0
      ? 'Fixes pending'
      : 'Finished';
}
function CompactRunPill({
  run,
  snapshot,
  head,
  highlights,
  closedPull,
}: {
  run: ReviewRunSummary;
  snapshot: string;
  head: string;
  highlights: Map<string, string>;
  closedPull: boolean;
}) {
  const { home } = useWorkspace();
  const start = reviewStart(run);
  const endLabel = reviewEndLabel(run);
  const age = reviewAge(run, start);
  const partial = partialCLIResult(run);
  const { accepted, routed } = visibleReviewCounts(run);
  const highlight = useSemanticHighlight(
    runDisplayFingerprint(run, head),
    highlights,
    JSON.stringify([run.source, run.source_run_id]),
  );
  const warnings = [
    partial
      ? run.finalized
        ? 'Finalized counts from the paths reviewed'
        : 'Counts from retained findings. No completed round'
      : !run.complete && 'Incomplete record',
    !partial && !run.attributable && 'Attribution unconfirmed',
    (!head || !run.head_sha) && 'Head association unknown',
  ]
    .filter(Boolean)
    .join('. ');
  const description = `${reviewRoundCountText(run.found, accepted, routed)} (found / accepted / routed). ${partial ? 'Partial review' : reviewLabel(run.outcome)}. ${start ? `${start.label} ${time(start.value)}` : 'Start time unknown'}.${run.finished_at ? ` ${endLabel} ${time(run.finished_at)}.` : ''}${warnings ? ` ${warnings}.` : ''} ${run.current_pending_fixes === undefined ? 'Current fix inventory unavailable.' : `${run.current_accepted} currently accepted; ${run.current_pending_fixes} fixes pending.`}`;
  const status = reviewRunPillStatus(run, closedPull);
  return (
    <ReviewRoundPillDisplay
      found={run.found}
      accepted={accepted}
      routed={routed}
      className={`review-pill-${partial ? 'partial' : run.outcome} ${status === 'Finished' ? 'review-pill-finished' : 'review-pill-waiting'} ${highlight}`}
      status={
        status === 'Needs adjudication' ? (
          'Adjudicating'
        ) : status === 'Fixes pending' && run.current_pending_fixes !== undefined ? (
          <DetailParts text={`Fixes due · ${run.current_pending_fixes}`} />
        ) : status === 'Fixes pending' ? (
          'Fixes due'
        ) : (
          status
        )
      }
      zeroAccepted={
        run.outcome === 'completed' &&
        run.complete &&
        run.attributable &&
        run.finalized &&
        run.current_accepted === 0 &&
        run.current_pending_fixes === 0
      }
      title={description}
      label={`Open ${run.channel} run ${run.source_run_id}: ${description}`}
      wrap={(content) => <Link {...content} to={reviewLink(home, 'runs', run.id, snapshot)} />}
    >
      {age ? (
        <RelativeTime value={age.value} label={age.label} />
      ) : (
        <span className="review-pill-age" aria-hidden="true">
          —
        </span>
      )}
    </ReviewRoundPillDisplay>
  );
}
function RunningReviewPill({
  evidence,
  attemptID,
  channel,
  attention,
  submittedAt,
  awaitingStart,
  importIncomplete,
  stage,
  explanation,
}: {
  stage?: string;
  explanation?: string;
  evidence?: ReviewActivityEvidence;
  attemptID: string;
  channel: ReviewChannel;
  attention?: string;
  submittedAt?: string;
  awaitingStart?: boolean;
  importIncomplete?: boolean;
}) {
  const cli = evidence?.kind === 'cli_process_spawned';
  const date = evidence
    ? evidence.kind === 'cli_process_spawned'
      ? evidence.process_started_at
      : evidence.kind === 'hosted_check_observed'
        ? evidence.check_started_at
        : evidence.observed_at
    : submittedAt;
  const estimated = !evidence && !!submittedAt;
  const timeLabel = evidence
    ? cli
      ? 'CLI started'
      : evidence.kind === 'hosted_check_observed'
        ? 'CodeRabbit check started'
        : 'Assumed start (CodeRabbit activity seen)'
    : awaitingStart
      ? 'Requested'
      : 'Estimated start (request submission acknowledged)';
  const timing = date ? `${timeLabel} ${time(date)}` : 'Start time unknown';
  const description = importIncomplete
    ? `${attention} Finding count unverified. ${timing}.`
    : `${channel === 'cli' ? 'CLI' : 'Hosted'} ${
        attention
          ? 'review needs attention. ' + attention
          : awaitingStart
            ? explanation
              ? `review ${stage?.toLowerCase()}. ${explanation}`
              : 'review requested. Waiting for a start signal.'
            : 'review running.'
      } Counts pending. ${timing}.`;
  const instanceID = useId();
  const detailID = `review-attention-${attemptID}-${instanceID}`;
  return (
    <>
      <ReviewRoundPillDisplay
        found="?"
        accepted="?"
        routed="?"
        className={attention ? 'review-pill-partial' : awaitingStart ? undefined : 'review-pill-running'}
        status={
          importIncomplete
            ? 'Import failed'
            : attention
              ? 'Needs attention'
              : (stage ?? (awaitingStart ? 'Requested' : 'Running'))
        }
        title={description}
        label={description}
        wrap={(content) =>
          attention ? <button {...content} type="button" popoverTarget={detailID} /> : <span {...content} role="img" />
        }
      >
        {date ? (
          estimated && !awaitingStart ? (
            <span className="review-pill-age">
              ~ <RelativeTime value={date} label={timeLabel} />
            </span>
          ) : (
            <RelativeTime value={date} label={timeLabel} />
          )
        ) : (
          <span className="review-pill-age" title="Start time unknown">
            —
          </span>
        )}
      </ReviewRoundPillDisplay>
      {attention && (
        <div id={detailID} popover="auto" className="review-attention-detail">
          <p>{description}</p>
          <button type="button" popoverTarget={detailID} popoverTargetAction="hide">
            Close
          </button>
        </div>
      )}
    </>
  );
}
const laneAttemptLabels: Partial<Record<string, { tone?: 'active' | 'alert' }>> = {
  'Up next': { tone: 'active' },
  'Not scheduled': { tone: 'alert' },
  'Source unverified': { tone: 'alert' },
  'Checking rate limit': { tone: 'active' },
  'Checking quota': { tone: 'active' },
  Reviewing: { tone: 'active' },
  'Waiting for parent': { tone: 'alert' },
  'Dependency hold': { tone: 'alert' },
  Held: { tone: 'alert' },
  'Needs agent attention': { tone: 'alert' },
  'Allowance unverified': { tone: 'alert' },
  'Allowance reply missing': { tone: 'alert' },
  'Import incomplete': { tone: 'alert' },
  'Carried work': { tone: 'alert' },
  'Findings pending': { tone: 'alert' },
  'Manual results pending': { tone: 'alert' },
  'Results pending': { tone: 'alert' },
  'Status unknown': { tone: 'alert' },
};

// Ben's lane wording (Dec 2026). Internal status names stay for logic and
// history; only the displayed label changes. The detail keeps the full text.
const laneWording: Record<string, string> = {
  'Checking rate limit': 'Checking limits',
  'Checking quota': 'Checking limits',
  Starting: 'Sending',
  Confirming: 'Reviewing',
  'Queue position': 'Queued · 1st',
  'Waiting for parent': 'Parent changed',
  'Dependency hold': 'Waiting',
  'Last stop · Dependency hold': 'Waiting',
  'Last stop · GitHub rate limit': 'GitHub limit',
  'Fixes pending': 'Fixes due',
  'Findings pending': 'Routed findings',
  'Manual results pending': 'Routed findings',
  'Results pending': 'Routed findings',
  'Import incomplete': 'Import failed',
  'CodeRabbit didn’t reply': 'No reply from CodeRabbit',
  'CodeRabbit replied · request refused': 'Check attempt',
  'CLI quota check failed': 'Quota check failed',
  'Allowance unverified': 'Quota check failed',
  'Allowance reply missing': 'Quota check failed',
  'Needs agent attention': 'Check attempt',
  'Status unknown': 'Check attempt',
  Held: 'Check attempt',
  'Source unverified': 'Checking PR',
  'Status unavailable': 'Status unknown',
  Pending: 'Status unknown',
  'Attempt cancelled': 'Cancelled',
};
const ordinal = (n: number) =>
  `${n}${n % 100 >= 11 && n % 100 <= 13 ? 'th' : (['th', 'st', 'nd', 'rd'][n % 10] ?? 'th')}`;
/**
 * The displayed lane label for an internal status. A second part (a place,
 * count or time) is added only when the server provides it; " · " renders as
 * a spaced gap.
 */
export function laneLabelText(
  text: string,
  facts: {
    waitingOn?: number;
    queue?: ReviewQueueDetails;
    parent?: number;
    githubRetryAt?: string;
    routed?: number;
    now?: number;
  } = {},
): string {
  if (facts.waitingOn) return `Waiting · #${facts.waitingOn}`;
  if (text === 'Queued' && facts.githubRetryAt) {
    // A GitHub request limit is delaying source preparation; say when it lifts.
    const minutes = Math.ceil((Date.parse(facts.githubRetryAt) - (facts.now ?? Date.now())) / 60000);
    if (minutes > 0)
      return `GitHub limit · in ${minutes >= 60 ? `${Math.floor(minutes / 60)}h ${minutes % 60}m` : `${minutes}m`}`;
  }
  if (text === 'Findings pending' && facts.routed) return `Routed findings · ${facts.routed}`;
  if (text.startsWith('Waiting for CodeRabbit · '))
    return text.replace('Waiting for CodeRabbit', 'Awaiting CodeRabbit');
  if (text === 'Queued') {
    const queue = facts.queue;
    // A full count gives the place; otherwise only an untruncated ahead list.
    const ahead = queue?.ahead_count ?? (queue && !queue.more ? (queue.ahead?.length ?? 0) : undefined);
    return queue && ahead !== undefined ? `Queued · ${ordinal(ahead + 1)}` : 'Queued';
  }
  if ((text === 'Dependency hold' || text === 'Last stop · Dependency hold') && facts.parent)
    return `Waiting · #${facts.parent}`;
  return laneWording[text] ?? text;
}

// "Not scheduled" never explains itself: name the real reason instead.
export function notScheduledReason(
  channel: ReviewChannel,
  attempt: ReviewAttemptSummary | undefined,
  runs: ReviewRunSummary[],
  head: string,
): { text: string; description: string } {
  const name = channel === 'cli' ? 'CLI' : 'Hosted';
  if (
    attempt &&
    attempt.head_sha === head &&
    ['held', 'rate_limited'].includes(attempt.state) &&
    ['allowance_exhausted', 'hosted_allowance_cooldown'].includes(attempt.reason ?? '')
  )
    return channel === 'cli'
      ? {
          text: 'Quota wait',
          description:
            'The last automatic attempt on this commit stopped because the CLI quota was used up. Automatic CLI tries again when the commit or review state changes, or request a review.',
        }
      : {
          text: 'Rate limit',
          description:
            'The last automatic attempt on this commit stopped on CodeRabbit’s rate limit. Automatic Hosted tries again when the commit or review state changes, or request a review.',
        };
  if (runs.some((run) => run.channel === channel && run.head_sha === head && run.outcome === 'completed'))
    return {
      text: 'Reviewed this commit',
      description: `Automatic ${name} already reviewed this commit. It runs again after a new push or a review state change, or request a review.`,
    };
  const stop = attempt && attempt.head_sha === head && attempt.state === 'held' ? attempt.reason : undefined;
  if (stop === 'project_file_limit')
    return {
      text: 'Too many files',
      description: `This PR changes more files than the Maximum review size, so automatic ${name} stopped before a review started. Automatic reviews never go over that limit. Split the PR, raise the limit, or request a review with the file-limit override.`,
    };
  if (channel === 'cli' && (stop === 'allowance_timeout' || stop === 'allowance_provider_lookup_failed'))
    return {
      text: 'Quota check failed',
      description:
        'CodeRabbit’s quota check timed out or failed, so no review started. This is not a limit: FireController retries the check automatically after 1, 2, 5, 10, 20 and 30 minutes. After that, request a review.',
    };
  return {
    text: 'Tried this commit',
    description: `Automatic ${name} already tried this commit and the attempt stopped${stop ? ` (${formatReviewReason(stop)})` : ''} before a review started. It runs again after a new push or a review state change, or request a review.`,
  };
}

function ReviewLane({
  number,
  channel,
  title,
  runs,
  attempts,
  snapshot,
  head,
  loading,
  failed,
  highlights,
  historical = false,
  progress,
  hostedLaneHold,
  total,
  positionHint,
  parentBaseMoved,
  parentPullNumber,
  stackWait,
  pauseReason,
  readingAnchor,
  updateFailed,
  notice,
  capacity = 6,
  laneRef,
  recentRuns,
  recentSnapshot,
  currentTotal,
  previewPending,
  announcePreviewLoading,
  sixSlots = false,
  incomingRoutes,
  controls,
}: {
  controls?: ReactNode;
  sixSlots?: boolean;
  incomingRoutes?: number;
  number: number;
  channel: ReviewChannel;
  title: string;
  runs: ReviewRunSummary[];
  attempts: ReviewAttemptSummary[];
  snapshot: string;
  head: string;
  loading: boolean;
  failed: boolean;
  highlights: Map<string, string>;
  historical?: boolean;
  compact?: boolean;
  progress?: ReviewRoundProgress;
  total: number;
  positionHint?: ReviewChannelPosition;
  parentBaseMoved?: boolean;
  parentPullNumber?: number;
  /** This lane is held behind an earlier PR in the stack (scheduler fact). */
  stackWait?: ReviewPullStackWait;
  hostedLaneHold?: HostedLaneHold;
  pauseReason?: string;
  readingAnchor?: string;
  updateFailed?: boolean;
  notice?: ReactNode;
  capacity?: number;
  laneRef?: RefObject<HTMLElement | null>;
  recentRuns: ReviewRunSummary[];
  recentSnapshot: string;
  currentTotal: number;
  previewPending?: boolean;
  announcePreviewLoading?: boolean;
}) {
  // A queued lane shows how long it has waited; a started one shows elapsed on its pill instead.
  const queuedSince = !historical && progress?.queued_since ? progress.queued_since : undefined;
  useMinuteRefresh(!!queuedSince);
  const hostedHold = channel === 'hosted' && !historical ? hostedLaneHold : undefined;
  const holder = hostedHold?.pull_number === number ? hostedHold.attempt : undefined;
  const attempt = holder ?? [...attempts].reverse().find((item) => item.channel === channel);
  const activeAttempt =
    attempt && !attempt.finished_at && ['preparing', 'prepared', 'posting', 'active'].includes(attempt.state);
  const returned =
    !activeAttempt && attempt?.source_run_id
      ? recentRuns.find(
          (run) =>
            run.source === 'native-executor' &&
            run.source_run_id === attempt.source_run_id &&
            run.channel === channel &&
            run.head_sha === attempt.head_sha &&
            (run.outcome === 'completed' || partialCLIResult(run)),
        )
      : undefined;
  const statusAttempt =
    returned &&
    partialCLIResult(returned) &&
    (attempt?.reason === 'coverage_partial' ||
      (returned.retained_undecided === 0 &&
        returned.current_pending_fixes === 0 &&
        ['coverage_incomplete', 'capture_retained'].includes(attempt?.reason ?? ''))) &&
    attempt?.state === 'failed'
      ? { ...attempt, reason: 'cli_partial_settled' }
      : attempt;
  const status = reviewAttemptStatus(statusAttempt, progress, positionHint, historical, head);
  const running = returned ? undefined : status?.activity?.evidence;
  // This capture-stage reason proves a finished Hosted response was observed.
  // A posted trigger alone does not prove a review ran. Never substitute the
  // attempt journal/preparation time when no provider-start signal survives.
  const finishedUncaptured =
    !historical &&
    !returned &&
    attempt?.channel === 'hosted' &&
    attempt.state === 'uncertain' &&
    attempt.reason === 'hosted_finished_inventory_unproven' &&
    /^[1-9]\d*$/.test(attempt.trigger_id);
  const submission = progress?.submission_evidence;
  const submittedAt =
    !historical &&
    ((holder && status?.kind !== 'attention') || status?.text === 'Import incomplete') &&
    submission &&
    validSubmissionEvidence(submission) &&
    submission.attempt_id === attempt?.source_attempt_id &&
    submission.head_sha === attempt.head_sha &&
    submission.trigger_id === attempt.trigger_id
      ? submission.submitted_at
      : undefined;
  // Any started attempt keeps a pill, whatever the round allowance says: a
  // requested review stays visible until it returns or fails. Preparation
  // (source and limit checks) has requested nothing and often ends in a limit
  // wait, so it stays a lane badge rather than a pill that appears and vanishes.
  const checking = !!activeAttempt && attempt?.state === 'preparing';
  const liveAttempt =
    !historical && !returned && !!attempt && ((!!activeAttempt && !checking) || attempt.state === 'uncertain');
  const providerPill = !!holder || !!running || finishedUncaptured;
  const attemptPill = providerPill || liveAttempt;
  const attention =
    status?.kind === 'attention'
      ? [
          status.cause,
          holder ? 'This attempt still holds the Hosted lane.' : status.description,
          holder && holder.head_sha !== head
            ? `Review head ${holder.head_sha.slice(0, 8)} is older than the displayed head.`
            : undefined,
        ]
          .filter(Boolean)
          .join(' ')
      : undefined;
  // Terminal round controls already appear in the lane progress summary.
  // Keep actionable waits and unfinished work, not a duplicate unknown-count pill.
  const terminalStatus = ['Closed', 'Cap reached', 'Clean streak met'].includes(status?.text ?? '');
  // A stale "Last stop" is history: the lane shows its current state and the
  // old stop moves into the tap/hover detail. Without a current state to show
  // (no round progress or queue position), the stop stays the label.
  const lastStop =
    status?.kind === 'history' && !historical && (positionHint || progress?.configured) ? status : undefined;
  const candidateBadge =
    (returned && (status?.activity || status?.text === 'Import incomplete')) ||
    providerPill ||
    terminalStatus ||
    // The attempt pill's middle row carries a live attempt's moving stage.
    (liveAttempt && status?.activity)
      ? undefined
      : lastStop
        ? positionHint
        : status;
  const paused = !historical && pauseReason !== undefined;
  const pauseOnly = paused && !activeAttempt && attempt?.state !== 'uncertain';
  const roundStop = roundProgressStop(progress);
  const waiting =
    paused || historical || roundStop || (progress?.source_retry && !progress.wait?.paused)
      ? undefined
      : progress?.wait;
  const laneIdle = (gate: boolean | undefined) =>
    gate &&
    !historical &&
    !activeAttempt &&
    !waiting &&
    !roundStop &&
    !terminalStatus &&
    (!candidateBadge ||
      ('kind' in candidateBadge && candidateBadge.kind === 'history') ||
      ['Queued', 'Up next', 'Not scheduled', 'Ready to request', 'Queue position', 'Source unverified'].includes(
        candidateBadge.text,
      ));
  // The scheduler holds this lane behind an earlier PR in the stack. Its own
  // stale base wins (Parent changed); otherwise name the PR it waits on.
  const stackBadge =
    !parentBaseMoved && stackWait && laneIdle(true)
      ? { text: 'Dependency hold', waitingOn: stackWait.pull_number, description: stackWaitDescription(stackWait) }
      : undefined;
  const waitingForParent = laneIdle(parentBaseMoved);
  const partials = channel === 'cli' ? recentRuns.filter(partialCLIResult).reverse() : [];
  const completed = runs.filter((run) => run.channel === channel && run.outcome === 'completed');
  const pills = [
    ...completed.map((run) =>
      returned?.id === run.id ? { run: returned, snapshot: recentSnapshot } : { run, snapshot },
    ),
    ...partials.map((run) => ({ run, snapshot: recentSnapshot })),
    ...(returned?.outcome === 'completed' && !completed.some((run) => run.id === returned.id)
      ? [{ run: returned, snapshot: recentSnapshot }]
      : []),
  ];
  // Archive pages arrive in review-time order; merged partial CLI results
  // need the same order.
  if (partials.length) pills.sort((a, b) => reviewRunTime(a.run) - reviewRunTime(b.run));
  // Only the latest result on the displayed head can supply the lane title.
  // Older obligations remain on their own review pills.
  const currentResult = recentRuns.reduce<ReviewRunSummary | undefined>(
    (latest, run) => {
      if (run.channel !== channel || run.head_sha !== head || run.source !== 'native-executor') return latest;
      return !latest || reviewRunTime(run) > reviewRunTime(latest) ? run : latest;
    },
    returned?.head_sha === head ? returned : undefined,
  );
  const fixesDue =
    !historical &&
    !paused &&
    !attemptPill &&
    currentResult &&
    reviewRunPillStatus(currentResult) === 'Fixes pending' &&
    (currentResult.retained_undecided ?? 0) === 0
      ? currentResult.current_pending_fixes
      : undefined;
  const resultStatus = candidateBadge?.text === 'Needs adjudication' || candidateBadge?.text === 'Fixes pending';
  const badge = pauseOnly
    ? undefined
    : stackBadge
      ? stackBadge
      : waitingForParent
        ? { text: 'Waiting for parent', description: parentBaseMovedDescription(parentPullNumber) }
        : resultStatus
          ? // Result statuses stay on their cards, but a lane still owing
            // reviews behind a ready earlier PR names it.
            historical || !positionHint?.waitingOn
            ? undefined
            : positionHint
          : candidateBadge;
  const waitingOnHosted =
    !paused &&
    hostedHold &&
    !holder &&
    !liveAttempt &&
    !waiting &&
    !resultStatus &&
    progress?.configured &&
    !roundStop &&
    (!badge ||
      ['Queued', 'Up next', 'Not scheduled', 'Ready to request', 'Queue position', 'Source unverified'].includes(
        badge.text,
      ));
  const label = badge && laneAttemptLabels[badge.text];
  const notScheduled = badge?.text === 'Not scheduled' ? notScheduledReason(channel, attempt, runs, head) : undefined;
  const waitingOn = badge === candidateBadge || badge === positionHint ? badge?.waitingOn : undefined;
  const stackWaitOn = stackBadge && badge === stackBadge ? stackBadge.waitingOn : undefined;
  // Ben (12 Dec 2026): a parent with a stale base reads "Stale parent · #N" in
  // the alert colour, apart from amber queue waits; other stack holds keep
  // "Waiting · #N".
  const staleParent = !!stackWaitOn && stackWait?.reason === 'parent_moved';
  const queueDetails = !historical && badge?.text === 'Queued' ? reviewQueueDescription(progress?.queue) : undefined;
  // "Waiting #N" is one state with one colour (parked amber, build spec
  // section 2), whichever path names the PR it waits on: a Hosted hold, a
  // queue position or a dependency hold.
  const waitingOnPull =
    !!waitingOnHosted ||
    (!!stackWaitOn && !staleParent) ||
    (!!badge &&
      !notScheduled &&
      laneLabelText(badge.text, { waitingOn, parent: parentPullNumber }).startsWith('Waiting · #'));
  const laneTone: ReviewLaneTone = paused
    ? 'muted'
    : waitingOnPull
      ? 'waiting'
      : notScheduled
        ? ['Quota wait', 'Rate limit'].includes(notScheduled.text)
          ? 'waiting'
          : notScheduled.text === 'Too many files'
            ? 'blocked'
            : 'muted'
        : waiting
          ? waiting.paused
            ? 'muted'
            : waiting.retry_not_before
              ? 'waiting'
              : 'muted'
          : (badge && 'kind' in badge && badge.kind === 'attention') || label?.tone === 'alert'
            ? 'blocked'
            : label?.tone === 'active' || checking
              ? 'working'
              : resultStatus ||
                  ['Needs adjudication', 'Fixes pending', 'Pending', 'Quota wait', 'Waiting'].includes(
                    badge?.text.split(' · ')[0] ?? '',
                  )
                ? 'waiting'
                : badge || waitingOnHosted
                  ? 'muted'
                  : roundStop
                    ? 'ok'
                    : liveAttempt || providerPill
                      ? 'working'
                      : 'muted';
  const sentence = (text?: string) => (text && !/[.!?]$/u.test(text) ? `${text}.` : text);
  const lastStopDetail = lastStop
    ? [`Last stop: ${lastStop.text.replace(/^Last stop · /u, '')}.`, sentence(lastStop.cause), lastStop.description]
        .filter(Boolean)
        .join(' ')
    : undefined;
  const channelName = channel === 'cli' ? 'CLI' : channel === 'hosted' ? 'Hosted' : undefined;
  const waitIsProviderRetry =
    channel === 'hosted' &&
    !!waiting?.retry_not_before &&
    !waiting.paused &&
    waiting.queue_ahead_pull_number === undefined;
  // Queue position and a provider's retry clock are independent facts.
  const queued = (badge?.text === 'Queued' && !progress?.source_retry) || waitIsProviderRetry;
  const waitingLabel = (pull: number) => `Waiting for #${pull}${channelName ? ` ${channelName}` : ''}`;
  const queueLabel = (queue: ReviewQueueDetails | undefined, age = true) => {
    const ahead = queue?.ahead_count ?? (queue && !queue.more ? (queue.ahead?.length ?? 0) : undefined);
    const label = ahead !== undefined && channelName ? `${ordinal(ahead + 1)} in ${channelName} queue` : 'Queued';
    return age && queuedSince ? `${label} · ${relativeAge(queuedSince).replace(/ ago$/u, '')}` : label;
  };
  const blockedBy = waitingOnHosted
    ? hostedHold.pull_number
    : waitingForParent
      ? parentPullNumber
      : (stackWaitOn ?? waiting?.queue_ahead_pull_number ?? waitingOn ?? positionHint?.waitingOn);
  const undecided =
    currentResult && reviewRunPillStatus(currentResult) === 'Needs adjudication'
      ? currentResult.retained_undecided
      : undefined;
  const adjudicationCount = progress?.pending_adjudication ?? 0;
  const ownAdjudication =
    !!progress &&
    !historical &&
    !paused &&
    !activeAttempt &&
    !attemptPill &&
    ((undecided ?? 0) > 0 || adjudicationCount > 0 || progress?.retained_adjudication_pending)
      ? (undecided ?? 0) > 0 && adjudicationCount <= 1
        ? `${undecided} ${undecided === 1 ? 'finding' : 'findings'} to adjudicate`
        : adjudicationCount > 0
          ? `${adjudicationCount} ${adjudicationCount === 1 ? 'review' : 'reviews'} to adjudicate`
          : 'Needs adjudication'
      : undefined;
  const currentObligation = !!ownAdjudication || (fixesDue ?? 0) > 0;
  const nextStatus =
    // No "next review" when the pending ones already use the last rounds.
    blockedBy && ownAdjudication && roundProgressHasMore(progress)
      ? `Next review waits for #${blockedBy}${channelName && !waitingForParent && !stackWaitOn ? ` ${channelName}` : ''}`
      : undefined;
  const providerRetry =
    waitIsProviderRetry && waiting ? (
      <ReviewOperationWaitBadge wait={waiting} channel={channel} queue={progress?.queue} />
    ) : undefined;
  const currentStatus = (paused || (!providerPill && (waiting || badge || waitingOnHosted))) && (
    <span className="review-lane-current-state" aria-label={`${channel} current review state`}>
      {paused && (
        <ReviewLaneDetailsBadge channel={channel} text="Paused">
          <span>{pauseReason || 'New reviews are paused for this PR.'} Issued reviews keep collecting.</span>
        </ReviewLaneDetailsBadge>
      )}
      {waitIsProviderRetry && !badge && <span>{queueLabel(progress?.queue, false)}</span>}
      {waiting && !waitIsProviderRetry && (
        <ReviewOperationWaitBadge wait={waiting} channel={channel} queue={progress?.queue} />
      )}
      {waitingOnHosted ? (
        <ReviewLaneDetailsBadge channel={channel} text={waitingLabel(hostedHold.pull_number)}>
          <span>
            {hostedHold.attempt.reason === 'hosted_finished_inventory_unproven'
              ? `CodeRabbit finished #${hostedHold.pull_number}, but its results could not be verified. That attempt still holds the Hosted lane.`
              : `The Hosted attempt on #${hostedHold.pull_number} still holds the lane.`}
          </span>
        </ReviewLaneDetailsBadge>
      ) : (
        badge && (
          <span data-lane-label-tone={label?.tone}>
            {queueDetails ? (
              <ReviewLaneDetailsBadge channel={channel} text={queueLabel(progress?.queue)}>
                <span>{queueDetails}</span>
              </ReviewLaneDetailsBadge>
            ) : (
              <ReviewAttemptBadge
                channel={channel}
                status={{
                  ...badge,
                  ...notScheduled,
                  text:
                    notScheduled?.text ??
                    (stackWaitOn
                      ? staleParent
                        ? `Stale parent · #${stackWaitOn}`
                        : laneLabelText(badge.text, { waitingOn: stackWaitOn })
                      : waitingOn
                        ? waitingLabel(waitingOn)
                        : queued && badge.text === 'Queued'
                          ? queueLabel(progress?.queue)
                          : laneLabelText(badge.text, {
                              waitingOn,
                              queue: progress?.queue,
                              parent: parentPullNumber,
                              githubRetryAt: progress?.source_retry?.retry_not_before,
                              routed: incomingRoutes,
                            })),
                }}
                submittedAt={badge.text === 'Import incomplete' ? submittedAt : undefined}
              />
            )}
          </span>
        )
      )}
    </span>
  );
  const slots = capacity - Number(attemptPill);
  const visiblePills = slots > 0 ? pills.slice(-slots) : [];
  const placeholders = previewPending ? Math.max(0, Math.min(currentTotal, slots) - visiblePills.length) : 0;
  const completedTotal = returned?.outcome === 'completed' ? currentTotal : total;
  return (
    <ReviewLaneDisplay
      laneRef={laneRef}
      readingAnchor={readingAnchor}
      title={title}
      status={
        updateFailed && (
          <span className="badge review-lane-update-failed" title="Refresh to retry loading review history.">
            Update failed
          </span>
        )
      }
      metadata={`${completedTotal} ${completedTotal === 1 ? 'run' : 'runs'}`}
      metadataTitle="Past reviews stay in history when the PR changes."
    >
      <ReviewProgressView
        value={progress}
        queued={queued || checking}
        status={currentStatus || undefined}
        tone={currentObligation ? 'waiting' : laneTone}
        history={lastStopDetail}
        fixesDue={fixesDue}
        adjudication={ownAdjudication}
        nextStatus={
          nextStatus || providerRetry || (ownAdjudication && queued && !roundStop) ? (
            <span className="review-lane-current-state">
              {nextStatus ? (
                <span>{nextStatus}</span>
              ) : (
                ownAdjudication &&
                queued &&
                !roundStop && (
                  <span>
                    <DetailParts text={queueLabel(progress?.queue)} />
                  </span>
                )
              )}
              {providerRetry}
            </span>
          ) : undefined
        }
      />
      {/* One body row, so the tiles of lanes side by side start on the same line. */}
      <div className="review-lane-body">
        {placeholders > 0 && announcePreviewLoading && (
          <span className="visually-hidden" role="status">
            Loading retained rounds
          </span>
        )}
        {visiblePills.length > 0 || attemptPill || placeholders > 0 ? (
          <div className={`review-round-pills review-recent-rounds${sixSlots ? ' review-round-slots' : ''}`}>
            <ReviewRoundPlaceholders count={placeholders} />
            {visiblePills.map(({ run, snapshot }) => (
              <CompactRunPill
                key={run.id}
                run={run}
                snapshot={snapshot}
                head={head}
                highlights={highlights}
                closedPull={historical}
              />
            ))}
            {attemptPill && attempt && (
              <RunningReviewPill
                key={attempt.source_attempt_id}
                attemptID={attempt.source_attempt_id}
                evidence={running}
                submittedAt={submittedAt}
                channel={channel}
                attention={attention}
                importIncomplete={status?.text === 'Import incomplete'}
                awaitingStart={(!!holder || liveAttempt) && !running && !attention}
                stage={running || holder ? undefined : status?.activity?.stage}
                explanation={running || holder ? undefined : status?.activity?.explanation}
              />
            )}
          </div>
        ) : loading ? (
          <ReviewRoundsSkeleton count={total} />
        ) : null}
        {(failed || (!loading && !completed.length && returned?.outcome !== 'completed' && total > 0 && !notice)) && (
          <p className="review-lane-empty">Round history could not be loaded.</p>
        )}
        {notice}
        {controls}
      </div>
    </ReviewLaneDisplay>
  );
}
// Run display fields change only through a new or updated recent run (count,
// head or recent fingerprints) or a finding decision, fix or route on an older
// run. Those events refresh this domain explicitly (project-metadata.ts).
export const reviewLaneRunsDomain = 'review-lane-runs';
function laneContentKey(
  recentRuns: ReviewRunSummary[],
  number: number,
  channel: ReviewChannel,
  total: number,
  head: string,
): string {
  return JSON.stringify([
    total,
    head,
    recentRuns
      .filter((run) => run.pull_number === number && run.channel === channel)
      .map((run) => [run.id, runDisplayFingerprint(run, head)]),
  ]);
}
function ChannelReviewLane({
  number,
  summaryPreview = false,
  inRange = true,
  ...props
}: Omit<
  Parameters<typeof ReviewLane>[0],
  | 'runs'
  | 'loading'
  | 'failed'
  | 'highlights'
  | 'recentSnapshot'
  | 'currentTotal'
  | 'previewPending'
  | 'announcePreviewLoading'
> & { number: number; summaryPreview?: boolean; inRange?: boolean }) {
  // Hosted and CLI lanes always show the six most recent rounds in six equal
  // slots; older rounds stay in Review history. Other lanes keep measuring.
  // Narrow lanes (the delivery hero) keep measuring so tiles stay readable.
  const pillCapacity = useReviewPillCapacity();
  const { ref, measured } = pillCapacity;
  const sixSlots = (props.channel === 'hosted' || props.channel === 'cli') && (!measured || pillCapacity.capacity >= 5);
  const capacity = sixSlots ? 6 : pillCapacity.capacity;
  // The retained mixed preview is a newest-first prefix of this same snapshot.
  // A short prefix can render immediately even when the lane needs more.
  const wanted = Math.min(capacity, props.total);
  const seed = summaryPreview
    ? props.recentRuns
        .filter((run) => run.pull_number === number && run.channel === props.channel && run.outcome === 'completed')
        .sort((a, b) => reviewRunTime(b) - reviewRunTime(a))
        .slice(0, wanted)
    : [];
  const needsArchive = seed.length < wanted;
  const archive = useReviewArchive<ReviewRunSummary>(
    'runs',
    number,
    props.snapshot,
    props.total,
    props.channel,
    Math.min(100, capacity),
    // Lanes show the newest rounds by review time. Recording order differs
    // when an older external Hosted review is captured late.
    'timeline',
    capacity,
    measured && inRange && needsArchive,
    !summaryPreview,
    summaryPreview ? laneContentKey(props.recentRuns, number, props.channel, props.total, props.head) : undefined,
  );
  const highlights = useRef(new Map<string, string>()).current;
  const runs = [...(archive.items.length > 0 ? archive.items : seed)].reverse();
  if (terminal(archive.error))
    return (
      <ReadState error={archive.error} loading={false} empty={false}>
        {null}
      </ReadState>
    );
  const notice = archive.previewLimited ? (
    <p className="notice">
      Recent-round preview is limited. <ReviewHistoryLink number={number} snapshot={archive.snapshot} />
    </p>
  ) : undefined;
  return (
    <ReviewLane
      {...props}
      number={number}
      laneRef={ref}
      capacity={capacity}
      sixSlots={sixSlots}
      total={archive.expected}
      snapshot={summaryPreview ? props.snapshot : archive.snapshot}
      runs={runs}
      loading={needsArchive && archive.loading}
      failed={!!archive.error && runs.length === 0}
      updateFailed={!!archive.error && runs.length > 0}
      notice={notice}
      highlights={highlights}
      recentSnapshot={props.snapshot}
      currentTotal={props.total}
      previewPending={summaryPreview && needsArchive && archive.loading}
      announcePreviewLoading={inRange}
    />
  );
}

function useReviewPreviewInRange(deferred: boolean) {
  const ref = useRef<HTMLElement>(null);
  const [near, setNear] = useState(false);
  useEffect(() => {
    const row = ref.current?.closest('li') ?? ref.current;
    if (!deferred || !row) return;
    if (typeof IntersectionObserver === 'undefined') {
      setNear(true);
      return;
    }
    const observer = new IntersectionObserver((entries) => setNear(entries.at(-1)?.isIntersecting ?? false), {
      rootMargin: '300px 0px',
    });
    observer.observe(row);
    return () => observer.disconnect();
  }, [deferred]);
  return { ref, inRange: !deferred || near };
}

export function ReviewRunsView({
  number,
  snapshot,
  head,
  parentBaseMoved,
  parentPullNumber,
  stackWaits,
  attempts,
  recentRuns = [],
  detail = false,
  compact = false,
  historical = false,
  progress,
  channelTotals,
  positions = {},
  readingPrefix,
  summaryPreview,
  pauseReason,
  laneControls,
  hiddenChannels = [],
}: {
  laneControls?: Partial<Record<ReviewChannel, ReactNode>>;
  /** Lanes the project's review setup leaves out and that have nothing recorded. */
  hiddenChannels?: readonly ReviewChannel[];
  pauseReason?: string;
  summaryPreview?: 'eager' | 'nearby';
  historical?: boolean;
  readingPrefix?: string;
  number: number;
  snapshot: string;
  head: string;
  parentBaseMoved?: boolean;
  parentPullNumber?: number;
  stackWaits?: ReviewPullStackWait[];
  attempts: ReviewAttemptSummary[];
  recentRuns?: ReviewRunSummary[];
  expected: number;
  detail?: boolean;
  compact?: boolean;
  progress?: ReviewProgressItem;
  channelTotals: ReviewRunCounts;
  positions?: Partial<Record<ReviewChannel, ReviewChannelPosition>>;
}) {
  const { ref, inRange } = useReviewPreviewInRange(summaryPreview === 'nearby');
  const lane = (channel: ReviewChannel, title: string) => (
    <ChannelReviewLane
      key={channel}
      summaryPreview={!!summaryPreview}
      inRange={inRange}
      readingAnchor={readingPrefix ? `${readingPrefix}-${channel}` : undefined}
      number={number}
      channel={channel}
      title={title}
      attempts={attempts}
      recentRuns={recentRuns}
      snapshot={snapshot}
      head={head}
      compact={compact}
      historical={historical}
      pauseReason={pauseReason}
      parentBaseMoved={parentBaseMoved}
      parentPullNumber={parentPullNumber}
      stackWait={stackWaits?.find((wait) => wait.channel === channel)}
      total={channelTotals[channel]}
      progress={progress?.channels.find((item) => item.channel === channel)}
      incomingRoutes={progress?.incoming_routes_pending}
      hostedLaneHold={progress?.hostedLaneHold}
      positionHint={positions[channel]}
      controls={laneControls?.[channel]}
    />
  );
  const otherChannels = (
    [
      ['manual', 'Manual reviews'],
      ['subagent', 'Subagent Reviews'],
    ] as const
  ).filter(([channel]) => channelTotals[channel] > 0 || attempts.some((attempt) => attempt.channel === channel));
  return (
    <section
      ref={ref}
      className={compact ? 'review-history delivery-head-history' : detail ? 'panel review-history' : 'review-history'}
      aria-label={`PR #${number} recent review rounds`}
    >
      {detail && (
        <div className="section-heading">
          <h3>Review rounds</h3>
          <span className="small-label">Shown rounds · oldest to newest per channel</span>
        </div>
      )}
      <div className="review-lanes">
        {!hiddenChannels.includes('hosted') && lane('hosted', 'Hosted CodeRabbit')}
        {!hiddenChannels.includes('cli') && lane('cli', 'CLI CodeRabbit')}
        {!compact && otherChannels.map(([channel, title]) => lane(channel, title))}
      </div>
    </section>
  );
}

export function InlineReviewFindings({
  number,
  run,
  snapshot,
}: {
  number: number;
  run: ReviewRunSummary;
  snapshot: string;
}) {
  const { session, key } = useWorkspace();
  const query = useQuery({
    queryKey: [...key, 'reviews', snapshot, 'inline-run', run.id],
    queryFn: async ({ signal }) => {
      const value = await session.api.reviewRun(run.id, snapshot, signalFor(session, signal));
      if (value.pull_number !== number)
        throw new ApiError('invalid_response', 'The retained review run belongs to another pull request.');
      return value;
    },
    staleTime: Infinity,
    gcTime: 5 * 60_000,
    retry: false,
  });
  const value = query.data;
  return (
    <div className="review-history-findings">
      <ReadState error={query.error} loading={query.isPending} empty={false}>
        {value && (
          <>
            <ReviewCoverageLimits limits={value.run.coverage_limits} />
            {value.findings.length ? (
              <ul>
                {value.findings.map((finding) => (
                  <ReviewFindingView key={finding.source_finding_id} finding={finding} />
                ))}
              </ul>
            ) : (
              <p className="review-empty">
                {value.run.found === 0
                  ? 'No findings reported for this run.'
                  : 'No findings recorded in this source snapshot.'}
                {!value.run.complete && ' The source record is incomplete.'}
              </p>
            )}
          </>
        )}
      </ReadState>
      {!!query.error && !terminal(query.error) && (
        <button
          type="button"
          onClick={() => {
            void query.refetch();
          }}
          disabled={query.isFetching}
        >
          Retry findings
        </button>
      )}
    </div>
  );
}
export function reviewDuration(run: ReviewRunSummary): string | undefined {
  if (run.source === 'github-hosted-observer' || !run.started_at || !run.finished_at) return undefined;
  const seconds = Math.floor((Date.parse(run.finished_at) - Date.parse(run.started_at)) / 1000);
  if (!Number.isFinite(seconds) || seconds < 0) return undefined;
  if (seconds < 60) return `${seconds}s`;
  if (seconds < 3600) return `${Math.floor(seconds / 60)}m ${seconds % 60}s`;
  return `${Math.floor(seconds / 3600)}h ${Math.floor((seconds % 3600) / 60)}m`;
}
export function ReviewAcceptedCounts({ run }: { run: ReviewRunSummary }) {
  if (visibleReviewCounts(run).accepted === '?')
    return (
      <span className="review-count review-count-accepted">
        Accepted: <strong>?</strong>
      </span>
    );
  const changed = acceptedChangedText(run);
  if (changed) {
    // Later decisions changed the accepted set: show the current split.
    const current = run.current_accepted_severity;
    const was = <small className="review-count-was"> (was {run.accepted})</small>;
    if (!current?.complete)
      return (
        <span className="review-count review-count-accepted" title={changed}>
          Accepted: <strong>{run.current_accepted}</strong>
          {was}
        </span>
      );
    return (
      <span className="review-count review-count-accepted" title={`${changed} · Major / Minor / Trivial`}>
        Accepted: <AcceptedSplit counts={current} />
        {was}
      </span>
    );
  }
  const counts = run.accepted_severity;
  if (!counts?.complete)
    return (
      <span
        className="review-count review-count-accepted"
        title="Accepted severity breakdown unavailable for this retained record"
      >
        Accepted: <strong>{run.accepted}</strong>
      </span>
    );
  return (
    <span className="review-count review-count-accepted" title={`${run.accepted} accepted · Major / Minor / Trivial`}>
      Accepted: <AcceptedSplit counts={counts} />
    </span>
  );
}
function AcceptedSplit({ counts }: { counts: ReviewAcceptedSeverity }) {
  return (
    <>
      <strong>
        {counts.major}/{counts.minor}/{counts.trivial}
      </strong>
      {counts.critical > 0 && <> · {counts.critical} Critical</>}
      {counts.unknown > 0 && <> · {counts.unknown} severity unknown</>}
    </>
  );
}
export function ReviewHistoryRow({
  number,
  run,
  snapshot,
  head,
  ordinal,
}: {
  number: number;
  run: ReviewRunSummary;
  snapshot: string;
  head: string;
  ordinal?: number;
}) {
  const { home } = useWorkspace();
  const [open, setOpen] = useState(false);
  const title =
    run.channel === 'hosted'
      ? 'CodeRabbit Hosted'
      : run.channel === 'cli'
        ? 'CodeRabbit CLI'
        : run.channel === 'subagent'
          ? 'Subagent'
          : 'Manual';
  const round = `${title}${ordinal ? ` #${ordinal}` : ''}`;
  const duration = reviewDuration(run);
  const age = reviewAge(run);
  const partial = partialCLIResult(run);
  const findingsID = `review-history-findings-${run.id}`;
  return (
    <li className={`review-history-row review-history-row-${run.channel}`} data-run-id={run.id}>
      <div className="review-history-row-heading">
        <button
          className="review-history-toggle"
          type="button"
          aria-expanded={open}
          aria-controls={findingsID}
          aria-describedby={`${findingsID}-summary`}
          aria-label={`${open ? 'Hide' : 'Show'} findings for ${round}`}
          onClick={() => setOpen((value) => !value)}
        >
          <span className="review-history-disclosure" aria-hidden="true">
            {open ? '▾' : '▸'}
          </span>
          <span className={`review-history-kind review-history-kind-${run.channel}`}>{round}</span>
          <span className="review-history-age" id={`${findingsID}-summary`}>
            <span
              title={
                run.current_pending_fixes === undefined
                  ? 'Current fix inventory unavailable'
                  : `${run.current_accepted} currently accepted; ${run.current_pending_fixes} fixes pending`
              }
            >
              {reviewRunPillStatus(run)}
            </span>{' '}
            · {age ? <RelativeTime value={age.value} label={age.label} /> : <span title="Start time unknown">—</span>}
            {duration && (
              <>
                {' '}
                <span className="review-history-duration">· {duration}</span>
              </>
            )}
            {run.files !== undefined && (
              <>
                {' '}
                <span className="review-history-files" title="Files in this round, as its PR comment states">
                  · {run.files} {run.files === 1 ? 'file' : 'files'}
                </span>
              </>
            )}
          </span>
          <span className="review-history-counts">
            <span className="review-count review-count-found">
              Found: <strong>{run.found}</strong>
            </span>
            <ReviewAcceptedCounts run={run} />
            <span className="review-count review-count-routed">
              Routed: <strong>{visibleReviewCounts(run).routed}</strong>
            </span>
          </span>
        </button>
        <Link
          className="review-history-details-link"
          to={reviewLink(home, 'runs', run.id, snapshot)}
          aria-label={`Open ${round} run details`}
        >
          Run details ↗
        </Link>
      </div>
      <div className="review-history-flags">
        {partial ? (
          <span className="review-warning">Partial review{partialPendingText(run.retained_undecided)}</span>
        ) : (
          <>
            {run.outcome !== 'completed' && <span>{reviewLabel(run.outcome)}</span>}
            {!run.complete && <span className="review-warning">Incomplete record</span>}
            {!run.attributable && <span className="review-warning">Attribution unconfirmed</span>}
          </>
        )}
        {!head || !run.head_sha ? <span className="review-warning">Head association unknown</span> : null}
      </div>
      {open && (
        <div id={findingsID}>
          <InlineReviewFindings number={number} run={run} snapshot={snapshot} />
        </div>
      )}
    </li>
  );
}
// The archive supplies newest-first, snapshot-bound chronological pages. Reversing
// the loaded prefix displays oldest-to-newest without re-sorting partial pages.
export function ReviewHistoryGroups({
  number,
  runs,
  snapshot,
  head,
  loading,
  failed,
  channelTotals,
}: {
  number: number;
  runs: ReviewRunSummary[];
  snapshot: string;
  head: string;
  partial: boolean;
  loading: boolean;
  failed: boolean;
  channelTotals: ReviewRunCounts;
}) {
  const remaining = { ...channelTotals };
  const rows = runs
    .map((run) => ({ run, ordinal: run.outcome === 'completed' ? remaining[run.channel]-- : undefined }))
    .reverse();
  const total = Object.values(channelTotals).reduce((a, b) => a + b, 0);
  return (
    <div className="review-timeline">
      {loading ? (
        <PageSkeleton rows={3} label="Loading retained rounds" />
      ) : rows.length ? (
        <ul className="review-history-run-list">
          {rows.map(({ run, ordinal }) => (
            <ReviewHistoryRow
              key={run.id}
              number={number}
              run={run}
              snapshot={snapshot}
              head={head}
              ordinal={ordinal !== undefined && ordinal > 0 ? ordinal : undefined}
            />
          ))}
        </ul>
      ) : failed || total > 0 ? (
        <p className="review-empty">Round history could not be loaded.</p>
      ) : null}
    </div>
  );
}
// This optional detail-page context reads retained facts once; it never starts
// a provider refresh and stays absent when readiness or applicability is unknown.
export function ReviewGitHubThreads({
  pull,
  snapshot,
  fronts,
}: {
  pull: ReviewPullSummary;
  snapshot: string;
  fronts?: ReviewFronts;
}) {
  const { session, key, fail } = useWorkspace();
  const enabled =
    !!fronts?.configured &&
    fronts.project_id === session.project.id &&
    fronts.snapshot_id === snapshot &&
    fronts.queue.includes(pull.number) &&
    fronts.repository_id === session.project.github_repository_id;
  const query = useQuery({
    queryKey: [
      ...key,
      'reviews',
      'current',
      'source-readiness',
      pull.number,
      snapshot,
      pull.head_sha,
      pull.base_sha,
      pull.base_ref,
      fronts?.configuration_revision,
    ],
    queryFn: ({ signal }) => session.api.reviewSourceReadiness(pull.number, signalFor(session, signal)),
    enabled,
    staleTime: Infinity,
    retry: false,
    refetchOnWindowFocus: false,
  });
  useEffect(() => {
    if (terminal(query.error)) fail(query.error);
  }, [query.error, fail]);
  const context = query.error ? undefined : githubThreadContext(query.data, session.project, pull, snapshot, fronts);
  return context ? (
    <>
      {' '}
      ·{' '}
      <a href={context.url} target="_blank" rel="noreferrer noopener" title={context.title}>
        {context.count} unresolved GitHub {context.count === 1 ? 'thread' : 'threads'} ↗
      </a>
    </>
  ) : null;
}
export function ReviewRoundHistory({
  number,
  snapshot,
  head,
  channelTotals: latestTotals,
  expected: latestExpected,
  context,
}: {
  number: number;
  snapshot: string;
  head: string;
  expected: number;
  channelTotals: ReviewRunCounts;
  context?: ReactNode;
}) {
  const { key } = useWorkspace();
  const archive = useReviewArchive<ReviewRunSummary>(
    'runs',
    number,
    snapshot,
    latestExpected,
    undefined,
    25,
    'timeline',
  );
  const channelTotals =
    useRetainedRead(
      JSON.stringify([key, number, 'timeline-counts']),
      archive.snapshot === snapshot ? latestTotals : undefined,
    ) ?? latestTotals;
  const expected = archive.expected;
  if (terminal(archive.error))
    return (
      <ReadState error={archive.error} loading={false} empty={false}>
        {null}
      </ReadState>
    );
  return (
    <section className="panel review-history review-round-history" aria-label={`PR #${number} review rounds`}>
      <div className="section-heading">
        <h3>Review rounds</h3>
        <span className="small-label">
          {expected} {expected === 1 ? 'run' : 'runs'}
          {archive.snapshot === snapshot && context}
        </span>
      </div>
      {!!archive.error && (
        <ReadState error={archive.error} loading={false} empty={false}>
          {null}
        </ReadState>
      )}
      {(archive.hasMore || (archive.items.length > 0 && archive.items.length !== expected)) && (
        <div className="review-timeline-continuation">
          <span>
            {archive.items.length} of {expected} rounds
            {!archive.hasMore && ' · History count changed; refresh to reload.'}
          </span>
          {archive.hasMore && (
            <button type="button" disabled={archive.busy} onClick={archive.more}>
              Load earlier rounds
            </button>
          )}
        </div>
      )}
      <ReviewHistoryGroups
        number={number}
        runs={archive.items}
        snapshot={archive.snapshot}
        head={head}
        partial={archive.hasMore}
        loading={archive.loading}
        failed={!!archive.error}
        channelTotals={channelTotals}
      />
    </section>
  );
}

export function ReviewFindingView({ finding }: { finding: ReviewFinding }) {
  return <CompactReviewFinding finding={finding} />;
}

function ReviewCoverageLimits({ limits }: { limits: string[] }) {
  return limits.length ? (
    <section className="panel review-coverage">
      <h3>Source coverage limitations</h3>
      <ul>
        {limits.map((limit, index) => (
          <li key={index}>{limit}</li>
        ))}
      </ul>
    </section>
  ) : null;
}
function CapturedComparisonAssessment({ evidenceId }: { evidenceId: string }) {
  const [open, setOpen] = useState(false);
  const { key } = useWorkspace();
  const queryClient = useQueryClient();
  const assessmentKey = [...key, 'reviews', 'policy-assessment', evidenceId];
  function close() {
    void queryClient.cancelQueries({ queryKey: assessmentKey, exact: true });
    setOpen(false);
  }
  return (
    <section className="panel review-assessment" aria-label="PR review policy assessment">
      <div className="section-heading">
        <div>
          <h3>PR review policy</h3>
          <p>Current project requirements and completed PR review progress.</p>
        </div>
        <button type="button" aria-expanded={open} onClick={() => (open ? close() : setOpen(true))}>
          {open ? 'Close assessment' : 'Assess review policy'}
        </button>
      </div>
      {open && <CapturedComparisonResult evidenceId={evidenceId} />}
    </section>
  );
}
export function CapturedComparisonRefusal({ code }: { code: 'review_held' | 'review_capacity' }) {
  return (
    <div className="notice" role="alert">
      {code === 'review_held'
        ? 'The project repository no longer matches this captured comparison. Ask an administrator to verify the repository binding.'
        : 'This assessment exceeds the supported review-history capacity. Ask an operator to address the retained history limit.'}
    </div>
  );
}
export function CapturedComparisonResult({ evidenceId }: { evidenceId: string }) {
  const { session, key } = useWorkspace();
  // Unmounting consumes the request signal and removes this query immediately.
  // Every explicit reopen reads current policy, rather than showing cached proof.
  const query = useQuery({
    queryKey: [...key, 'reviews', 'policy-assessment', evidenceId],
    queryFn: ({ signal }) => session.api.reviewPolicyAssessment(evidenceId, signalFor(session, signal)),
    staleTime: Infinity,
    gcTime: 0,
    refetchOnMount: 'always',
  });
  // Durable refusals need operator action. Authorization and cancellation keep
  // their existing ReadState/session handling, independent of the refusal code.
  if (
    query.error instanceof ApiError &&
    !terminal(query.error) &&
    (query.error.code === 'review_held' || query.error.code === 'review_capacity')
  )
    return <CapturedComparisonRefusal code={query.error.code} />;
  const value = query.data;
  return (
    <ReadState error={query.error} loading={query.isPending} empty={false}>
      {value && (
        <div className="review-assessment-result">
          {query.isFetching && <p role="status">Refreshing assessment…</p>}
          <dl className="review-ref-grid">
            <div>
              <dt>Assessment state</dt>
              <dd>
                <span className="badge neutral">{reviewLabel(value.state)}</span>
              </dd>
            </div>
            <div>
              <dt>Policy revision</dt>
              <dd>{value.policy_revision}</dd>
            </div>
            <div>
              <dt>Captured target</dt>
              <dd>
                PR #{value.anchor.pull_number}
                <code>{value.anchor.candidate_sha}</code>
              </dd>
            </div>
            <div>
              <dt>Captured source observed</dt>
              <dd>{time(value.anchor.observed_at)}</dd>
            </div>
            <div>
              <dt>Captured comparison base</dt>
              <dd>
                <code>{value.anchor.base_sha}</code>
              </dd>
            </div>
            <div>
              <dt>Policy evaluated</dt>
              <dd>{time(value.evaluated_at)}</dd>
            </div>
          </dl>
          {value.incoming_routes_capacity && (
            <p className="notice">Incoming route inspection reached its supported capacity; policy remains held.</p>
          )}
          {(value.incoming_routes_pending ?? 0) > 0 && (
            <p className="notice">
              {value.incoming_routes_pending} incoming routed finding obligation(s) remain pending.
            </p>
          )}
          {(value.source_obligations_pending ?? 0) > 0 && (
            <p className="notice">{value.source_obligations_pending} carried source obligation(s) remain pending.</p>
          )}
          {value.state === 'unconfigured' ? (
            <p className="notice">Project review requirements are unconfigured.</p>
          ) : (
            <div className="review-assessment-channels">
              {value.channels.map((channel) => (
                <section
                  key={channel.channel}
                  aria-label={`${channel.channel === 'hosted' ? 'Hosted' : 'CLI'} assessment`}
                >
                  <h4>{channel.channel === 'hosted' ? 'Hosted' : 'CLI'}</h4>
                  <dl>
                    <div>
                      <dt>Review credit earned</dt>
                      <dd>{channel.covered ? 'Yes' : 'No'}</dd>
                    </div>
                    <div>
                      <dt>Pending</dt>
                      <dd>{channel.pending ? 'Yes' : 'No'}</dd>
                    </div>
                    {channel.rounds_configured && (
                      <div>
                        <dt>Review rounds</dt>
                        <dd>{channel.rounds_complete ? 'Finished' : 'More required'}</dd>
                      </div>
                    )}
                  </dl>
                </section>
              ))}
            </div>
          )}
          <p className="item-meta">
            Completed review progress survives later Git changes. This does not refresh GitHub, assess CI or declare
            merge readiness.
          </p>
        </div>
      )}
    </ReadState>
  );
}
export function ReviewRunView() {
  const { runId = '' } = useParams();
  const snapshot = useReviewSnapshot();
  const { session, key, home } = useWorkspace();
  const query = useQuery({
    queryKey: [...key, 'reviews', snapshot ?? 'current', 'run', runId],
    queryFn: ({ signal }) => session.api.reviewRun(runId, snapshot, signalFor(session, signal)),
    staleTime: Infinity,
  });
  const value = query.data;
  const start = value && reviewStart(value.run);
  const pull = useQuery({
    queryKey: [...key, 'reviews', value?.snapshot_id ?? snapshot ?? 'current', 'pull', value?.pull_number ?? 'unknown'],
    queryFn: ({ signal }) => session.api.reviewPull(value!.pull_number, value!.snapshot_id, signalFor(session, signal)),
    enabled: !!value,
    staleTime: Infinity,
  });
  return (
    <>
      <Link
        className="back-link"
        to={value ? reviewLink(home, 'pulls', value.pull_number, value.snapshot_id) : `${home}/reviews`}
      >
        ← {value ? `PR #${value.pull_number} history` : 'Review queue'}
      </Link>
      <ReviewNotice />
      <ReadState error={query.error} loading={query.isPending} empty={false}>
        {value && (
          <>
            <div className="page-heading">
              <p className="eyebrow">
                PR #{value.pull_number} · {value.run.channel} run
              </p>
              <h2>Review findings</h2>
              <p>
                {value.run.reviewer || 'Reviewer unknown'} · {value.run.scope}
              </p>
            </div>
            <ReviewProvenance value={value} />
            <section className="panel review-run-summary">
              <RunPill
                run={
                  partialCLIResult(value.run)
                    ? {
                        ...value.run,
                        retained_undecided: value.findings.filter((finding) => finding.disposition === 'unadjudicated')
                          .length,
                      }
                    : value.run
                }
                snapshot={value.snapshot_id}
                head={pull.data?.pull.head_sha ?? ''}
              />
              <dl className="review-ref-grid">
                <div>
                  <dt>Original run source</dt>
                  <dd>{value.run.source}</dd>
                </div>
                <div>
                  <dt>Run head</dt>
                  <dd>
                    <code>{value.run.head_sha || 'Unknown'}</code>
                  </dd>
                </div>
                <div>
                  <dt>Observed PR head</dt>
                  <dd>
                    <code>{pull.data?.pull.head_sha || 'Unknown'}</code>
                  </dd>
                </div>
                <div>
                  <dt>
                    {start?.label ?? 'Started'} / {reviewEndLabel(value.run).toLowerCase()}
                  </dt>
                  <dd>
                    {start ? <RelativeTime value={start.value} label={start.label} /> : 'Unknown'}
                    <br />
                    {value.run.finished_at ? (
                      <RelativeTime value={value.run.finished_at} label={reviewEndLabel(value.run)} />
                    ) : (
                      'Unknown'
                    )}
                  </dd>
                </div>
              </dl>
              {(!value.run.complete || !value.run.attributable) && (
                <p className="notice">
                  This run has incomplete or unattributed source evidence. Counts are historical observations.
                </p>
              )}
              <ReadState error={pull.error} loading={pull.isPending} empty={false}>
                {!value.run.head_sha || !pull.data?.pull.head_sha ? (
                  <p className="review-warning">Head association is unknown.</p>
                ) : null}
              </ReadState>
            </section>
            {value.run.source === 'native-executor' &&
              /^review_evidence_[a-f0-9]{32}$/u.test(value.run.source_run_id) && (
                <CapturedComparisonAssessment key={value.run.source_run_id} evidenceId={value.run.source_run_id} />
              )}
            <ReviewCoverageLimits limits={value.run.coverage_limits} />
            <section className="panel review-findings">
              <div className="section-heading">
                <h3>Findings</h3>
              </div>
              {value.findings.length ? (
                <ul>
                  {value.findings.map((finding) => (
                    <ReviewFindingView key={finding.source_finding_id} finding={finding} />
                  ))}
                </ul>
              ) : (
                <p className="empty">
                  No findings recorded for this run.{!value.run.complete ? ' The source record is incomplete.' : ''}
                </p>
              )}
            </section>
          </>
        )}
      </ReadState>
    </>
  );
}
