import { useEffect, useMemo } from 'react';
import { useQuery } from '@tanstack/react-query';
import { signalFor, useWorkspace } from './workspace';
import {
  roundProgressState,
  roundProgressAllowance,
  roundProgressStopReason,
  type ReviewRoundProgress,
} from './review-progress';
import { useRetainedRead } from './retained-read';

export function useReviewProgress(pulls: number[]) {
  const { session, key, fail } = useWorkspace();
  // Stable membership shares one read between the hero and queue.
  const selected = [...pulls].sort((left, right) => left - right);
  const query = useQuery({
    queryKey: [...key, 'reviews', 'current', 'round-progress', selected],
    queryFn: ({ signal }) => session.api.reviewProgress(selected, signalFor(session, signal)),
    enabled: selected.length > 0,
    staleTime: Infinity,
  });
  useEffect(() => {
    if (query.error) fail(query.error);
  }, [query.error, fail]);
  const retained = useRetainedRead(JSON.stringify(key), query.data, selected.length > 0);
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
        <details>
          <summary className="review-progress-state">{roundProgressState(value)}</summary>
          <span>{stopReason}</span>
        </details>
      ) : (
        <span className="review-progress-state">{roundProgressAllowance(value)}</span>
      )}
      {!finished && remaining && value.minimum > value.used && <span>At least {value.minimum - value.used} more</span>}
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
