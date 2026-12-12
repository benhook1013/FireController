import { useEffect, useLayoutEffect, useMemo, useRef, type ReactNode } from 'react';
import { useQuery } from '@tanstack/react-query';
import { signalFor, useWorkspace, type Session } from './workspace';
import {
  roundProgressAllowance,
  roundProgressStop,
  roundProgressStopDetail,
  roundProgressStopReason,
  type ReviewProgress,
  type ReviewProgressItem,
  type ReviewRoundProgress,
} from './review-progress';
import { ReviewLaneDetailsBadge } from './review-attempt-badge';
import { DetailParts } from './detail-separator';
import type { ReviewPullSummary } from './types';

type ReviewProgressPull = Pick<ReviewPullSummary, 'number' | 'head_sha' | 'base_sha' | 'base_ref'>;

export function reviewProgressQuery(session: Session, key: readonly string[], pulls: readonly ReviewProgressPull[]) {
  // Share the hero and queue read for the same comparisons. A new source
  // comparison must not show cached closure or wait details while it loads.
  const comparisons = pulls
    .map(({ number, head_sha, base_sha, base_ref }) => [number, head_sha, base_sha, base_ref] as const)
    .sort((left, right) => left[0] - right[0]);
  const selected = comparisons.map(([number]) => number);
  return {
    queryKey: [...key, 'reviews', 'current', 'round-progress', comparisons],
    queryFn: ({ signal }: { signal: AbortSignal }) => session.api.reviewProgress(selected, signalFor(session, signal)),
    enabled: selected.length > 0,
    staleTime: Infinity,
  };
}

type RetainedProgress = {
  scope: string;
  project_id: string;
  evaluated_at: string;
  items: Map<number, { comparison: string; item: ReviewProgressItem }>;
};

const comparisonOf = ({ head_sha, base_sha, base_ref }: ReviewProgressPull) =>
  JSON.stringify([head_sha, base_sha, base_ref]);

// While a changed page or one changed head loads, keep each PR's last progress
// whose own source comparison is unchanged. A PR whose comparison changed shows
// nothing until its fresh read lands; it never shows another head's closure.
export function retainedReviewProgress(
  scope: string,
  pulls: readonly ReviewProgressPull[],
  current: ReviewProgress | undefined,
  previous: RetainedProgress | undefined,
): ReviewProgress | undefined {
  const hold = (value: ReviewProgress) =>
    value.hosted_lane_hold
      ? { ...value, items: value.items.map((item) => ({ ...item, hostedLaneHold: value.hosted_lane_hold })) }
      : value;
  if (current) return hold(current);
  if (previous?.scope !== scope) return undefined;
  const items = pulls.flatMap((pull) => {
    const kept = previous.items.get(pull.number);
    return kept && kept.comparison === comparisonOf(pull) ? [kept.item] : [];
  });
  return items.length ? { project_id: previous.project_id, evaluated_at: previous.evaluated_at, items } : undefined;
}

export function useReviewProgress(pulls: readonly ReviewProgressPull[]) {
  const { session, key, fail } = useWorkspace();
  const options = reviewProgressQuery(session, key, pulls);
  const query = useQuery(options);
  useEffect(() => {
    if (query.error) fail(query.error);
  }, [query.error, fail]);
  const scope = JSON.stringify(key);
  const retained = useRef<RetainedProgress | undefined>(undefined);
  const data = useMemo(
    () => (options.enabled ? retainedReviewProgress(scope, pulls, query.data, retained.current) : undefined),
    // pulls is read through the query key, which lists every comparison.
    [scope, JSON.stringify(options.queryKey), query.data, options.enabled],
  );
  useLayoutEffect(() => {
    if (!query.data || !data) return;
    const comparisons = new Map(pulls.map((pull) => [pull.number, comparisonOf(pull)]));
    const items = retained.current?.scope === scope ? new Map(retained.current.items) : new Map();
    for (const item of data.items) {
      const comparison = comparisons.get(item.pull_number);
      if (comparison) items.set(item.pull_number, { comparison, item });
    }
    retained.current = { scope, project_id: data.project_id, evaluated_at: data.evaluated_at, items };
  }, [scope, query.data, data]);
  return { ...query, data };
}
export type ReviewLaneTone = 'ok' | 'working' | 'waiting' | 'blocked' | 'muted';

function laneSummary(value: ReviewRoundProgress, queued: boolean, showingFixes: boolean, showingAdjudication: boolean) {
  const stopReason = roundProgressStopReason(value);
  const allowance = roundProgressAllowance(value);
  const lead = showingFixes
    ? stopReason || allowance === 'No reviews remaining' || /^No (more|further) reviews$/u.test(allowance)
      ? value.pending > 0
        ? 'No further runs'
        : 'No more runs'
      : allowance.replace(/reviews?$/u, (noun) => (noun === 'review' ? 'run' : 'runs'))
    : (stopReason ?? allowance);
  const held = value.pending > 0 ? ` and ${value.pending} pending` : '';
  const beyond = value.pending > 0 ? ' "Further" counts beyond the rounds pending.' : '';
  const leadDetail = stopReason
    ? roundProgressStopDetail(value)
    : value.maximum_unbounded
      ? `${value.used} rounds used${held}; no maximum is set.${beyond}`
      : `${value.used} of ${value.maximum} rounds used${held}${value.minimum ? `, at least ${value.minimum} required` : ''}.${beyond}`;
  const rest: { text: string; detail?: string }[] = [];
  // Like the allowance, the streak shows only when it can still complete:
  // the rounds left, pending ones included, cover the clean results it needs.
  const streakReachable =
    value.maximum_unbounded || value.dry >= value.taper || value.maximum - value.used >= value.taper - value.dry;
  if (!stopReason && streakReachable)
    rest.push({
      text: value.dry >= value.taper ? 'Clean streak target met' : `Clean streak ${value.dry}/${value.taper}`,
      detail: `${value.dry} reviews in a row with no accepted findings. This can end reviews once the minimum is met.`,
    });
  if (value.pending_execution !== undefined && value.pending_adjudication !== undefined) {
    if (!queued && !value.wait && value.pending_execution > 0)
      rest.push({
        text: `${value.pending_execution} awaiting review result`,
      });
    if (!showingAdjudication && value.pending_adjudication > 0)
      rest.push({ text: `${value.pending_adjudication} awaiting adjudication` });
  } else if (!queued && !value.wait && value.pending > 0) rest.push({ text: `${value.pending} review pending` });
  // A met limit reads as done; a manual close is idle.
  return { stopped: !!stopReason && roundProgressStop(value) !== 'closed', lead, leadDetail, rest };
}

/**
 * One lane state box: line 1 is the lane status, line 2 the round summary.
 * Both come from the same retained progress, so a stopped lane can never say
 * it has reviews left. Every line opens its detail on hover, focus or tap.
 */
export function ReviewProgressView({
  value,
  queued = false,
  status,
  tone,
  history,
  fixesDue,
  adjudication,
  nextStatus,
  nextAfter,
}: {
  value?: ReviewRoundProgress;
  queued?: boolean;
  status?: ReactNode;
  tone?: ReviewLaneTone;
  history?: string;
  fixesDue?: number;
  adjudication?: string;
  nextStatus?: ReactNode;
  /** The PR the next review waits for, folded onto the round summary line. */
  nextAfter?: { text: string; detail: string };
}) {
  const showingFixes = fixesDue !== undefined && fixesDue > 0;
  const currentStatus = adjudication ? (
    <span>{adjudication}</span>
  ) : showingFixes ? (
    <span>
      {fixesDue} {fixesDue === 1 ? 'fix' : 'fixes'} due
    </span>
  ) : (
    status
  );
  const summary = value?.configured ? laneSummary(value, queued, showingFixes, !!adjudication) : undefined;
  if (!summary && !currentStatus) return null;
  const channel = value?.channel ?? 'lane';
  // The queue wait rides on the round summary line, after the allowance it
  // spends (Ben, 12 Dec 2026: two lines, not three).
  const after = nextAfter ? [nextAfter] : [];
  const line2 = summary
    ? currentStatus
      ? [{ text: summary.lead, detail: summary.leadDetail }, ...after, ...summary.rest]
      : [...after, ...summary.rest]
    : after;
  // The old stop detail sits with line 1 when line 1 is the round summary.
  const details = [...line2.map((part) => part.detail), currentStatus ? history : undefined].filter(Boolean);
  const resolvedTone = tone ?? (summary?.stopped ? 'ok' : 'muted');
  return (
    <div
      className={`review-current-progress review-lane-state review-lane-state-${resolvedTone}`}
      aria-label={value?.configured ? `Current ${value.channel} round limits` : undefined}
    >
      <span className="review-lane-state-label review-progress-state">
        {currentStatus ??
          (summary && (
            <ReviewLaneDetailsBadge channel={channel} text={summary.lead}>
              <span>{[summary.leadDetail, history].filter(Boolean).join(' ')}</span>
            </ReviewLaneDetailsBadge>
          ))}
      </span>
      {nextStatus && <span className="review-lane-state-summary review-lane-next-status">{nextStatus}</span>}
      {line2.length > 0 &&
        (details.length > 0 ? (
          <span className="review-lane-state-summary">
            <ReviewLaneDetailsBadge channel={channel} text={line2.map((part) => part.text).join(' · ')}>
              {details.map((detail) => (
                <span key={detail}>{detail}</span>
              ))}
            </ReviewLaneDetailsBadge>
          </span>
        ) : (
          <span className="review-lane-state-summary">
            <DetailParts text={line2.map((part) => part.text).join(' · ')} />
          </span>
        ))}
    </div>
  );
}
