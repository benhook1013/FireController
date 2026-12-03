import { useEffect, useMemo } from 'react';
import { useQuery } from '@tanstack/react-query';
import { signalFor, useWorkspace, type Session } from './workspace';
import { roundProgressAllowance, roundProgressStopReason, type ReviewRoundProgress } from './review-progress';
import { useRetainedRead } from './retained-read';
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

export function useReviewProgress(pulls: readonly ReviewProgressPull[]) {
  const { session, key, fail } = useWorkspace();
  const options = reviewProgressQuery(session, key, pulls);
  const query = useQuery(options);
  useEffect(() => {
    if (query.error) fail(query.error);
  }, [query.error, fail]);
  const retained = useRetainedRead(JSON.stringify(options.queryKey), query.data, options.enabled);
  const data = useMemo(() => {
    if (!retained?.hosted_lane_hold) return retained;
    const hold = retained.hosted_lane_hold;
    return { ...retained, items: retained.items.map((item) => ({ ...item, hostedLaneHold: hold })) };
  }, [retained]);
  return { ...query, data };
}
export function ReviewProgressView({ value, queued = false }: { value?: ReviewRoundProgress; queued?: boolean }) {
  if (!value?.configured) return null;
  const stopReason = roundProgressStopReason(value);
  const finished = !!stopReason;
  const remaining = value.maximum_unbounded || value.used < value.maximum;
  return (
    <div className="review-current-progress" aria-label={`Current ${value.channel} round limits`}>
      {finished ? (
        <span className="review-progress-state">{stopReason}</span>
      ) : (
        <span className="review-progress-state">{roundProgressAllowance(value)}</span>
      )}
      {!finished && remaining && (
        <span
          title={`${value.dry} reviews in a row with no accepted findings. This can end reviews once the minimum is met.`}
        >
          {value.dry >= value.taper ? 'Clean streak target met' : `Clean streak ${value.dry}/${value.taper}`}
        </span>
      )}
      {value.pending_execution !== undefined && value.pending_adjudication !== undefined ? (
        <>
          {!value.wait && value.pending_execution > 0 && (
            <span>
              {value.pending_execution}{' '}
              {queued ? `review request${value.pending_execution === 1 ? '' : 's'} pending` : 'awaiting review result'}
            </span>
          )}
          {value.pending_adjudication > 0 && <span>{value.pending_adjudication} awaiting adjudication</span>}
        </>
      ) : (
        !value.wait && value.pending > 0 && <span>{value.pending} review pending</span>
      )}
    </div>
  );
}
