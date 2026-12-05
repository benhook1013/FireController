import { useEffect, useId, useLayoutEffect, useRef, useState } from 'react';
import { sessionExpiry } from './browser-session';
import { relativeAge } from './relative-time';
import { ReviewLaneDetailsBadge } from './review-attempt-badge';
import { DetailParts } from './detail-separator';

export interface CLIAllowance {
  kind: 'cli_exhausted';
  observed_at: string;
  remaining: number;
  limit: number;
  full_capacity_in_ms: number;
  rolling_window_ms: number;
}

export interface ReviewOperationWait {
  queue_ahead_pull_number?: number;
  baseline_attempt_id?: string;
  retry_not_before?: string;
  paused: boolean;
  cli_allowance?: CLIAllowance;
}

export interface ReviewQueueDetails {
  ahead?: number[];
  holding?: number[];
  more?: true;
  /** Full count of earlier queued intents, when the server could count them all. */
  ahead_count?: number;
}

export function reviewQueueDescription(details?: ReviewQueueDetails): string | undefined {
  if (!details) return undefined;
  const list = (pulls: number[]) => pulls.map((pull) => `#${pull}`).join(', ');
  const holding = details.holding?.length ? `Holding a slot: ${list(details.holding)}.` : '';
  const ahead = details.ahead?.length
    ? `Ahead in queue: ${list(details.ahead)}${details.more ? ', and more' : ''}.`
    : '';
  return [holding, ahead].filter(Boolean).join(' ') || undefined;
}

export function validOperationWait(value: unknown, channel: string): value is ReviewOperationWait {
  if (!value || typeof value !== 'object' || Array.isArray(value)) return false;
  const v = value as Record<string, unknown>;
  if (
    Object.keys(v).some(
      (key) =>
        !['queue_ahead_pull_number', 'baseline_attempt_id', 'retry_not_before', 'paused', 'cli_allowance'].includes(
          key,
        ),
    ) ||
    typeof v.paused !== 'boolean'
  )
    return false;
  if (
    v.queue_ahead_pull_number !== undefined &&
    (channel !== 'hosted' ||
      v.paused ||
      !Number.isSafeInteger(v.queue_ahead_pull_number) ||
      Number(v.queue_ahead_pull_number) < 1 ||
      Number(v.queue_ahead_pull_number) > 2147483647)
  )
    return false;
  if (
    v.cli_allowance !== undefined &&
    (channel !== 'cli' || v.baseline_attempt_id === undefined || !validCLIAllowance(v.cli_allowance))
  )
    return false;
  if (v.baseline_attempt_id === undefined) return v.retry_not_before === undefined;
  if (
    !['cli', 'hosted'].includes(channel) ||
    typeof v.baseline_attempt_id !== 'string' ||
    !/^review_attempt_[a-f0-9]{32}$/u.test(v.baseline_attempt_id) ||
    typeof v.retry_not_before !== 'string'
  )
    return false;
  return (
    /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{1,9})?Z$/u.test(v.retry_not_before) &&
    Number.isFinite(Date.parse(v.retry_not_before))
  );
}

function validCLIAllowance(value: unknown): value is CLIAllowance {
  if (!value || typeof value !== 'object' || Array.isArray(value)) return false;
  const v = value as Record<string, unknown>;
  const fields = ['kind', 'observed_at', 'remaining', 'limit', 'full_capacity_in_ms', 'rolling_window_ms'];
  return (
    Object.keys(v).length === fields.length &&
    fields.every((key) => Object.hasOwn(v, key)) &&
    v.kind === 'cli_exhausted' &&
    sessionExpiry(v.observed_at) &&
    typeof v.observed_at === 'string' &&
    v.observed_at.endsWith('Z') &&
    v.remaining === 0 &&
    ['limit', 'full_capacity_in_ms', 'rolling_window_ms'].every((key) => Number.isSafeInteger(v[key])) &&
    Number(v.limit) >= 1 &&
    Number(v.limit) <= 10000 &&
    Number(v.full_capacity_in_ms) >= 0 &&
    Number(v.full_capacity_in_ms) <= 86400000 &&
    Number(v.rolling_window_ms) >= 1 &&
    Number(v.rolling_window_ms) <= 86400000
  );
}

export function operationWaitLabel(wait: ReviewOperationWait, now = Date.now(), channel = 'hosted'): string {
  if (wait.paused) return 'Paused';
  if (channel === 'hosted' && wait.queue_ahead_pull_number !== undefined)
    return `Behind #${wait.queue_ahead_pull_number}`;
  if (!wait.retry_not_before) return 'Waiting';
  if (channel === 'cli') {
    // Best guess at resuming: CodeRabbit's full-capacity estimate when it is
    // still ahead, otherwise the next quota recheck. Both stay in the detail.
    const allowance = wait.cli_allowance;
    const estimate = allowance ? Date.parse(allowance.observed_at) + allowance.full_capacity_in_ms : NaN;
    const resume = estimate > now ? estimate : Date.parse(wait.retry_not_before);
    const minutes = Math.ceil((resume - now) / 60000);
    if (!(minutes > 0)) return 'Quota wait';
    return `Quota wait · in ${minutes >= 60 ? `${Math.floor(minutes / 60)}h ${minutes % 60}m` : `${minutes}m`}`;
  }
  const minutes = Math.ceil((Date.parse(wait.retry_not_before) - now) / 60000);
  if (minutes <= 0) return 'Rate limit · retry due';
  const remaining = minutes >= 60 ? `${Math.floor(minutes / 60)}h ${minutes % 60}m` : `${minutes}m`;
  return `Rate limit · retry in ${remaining}`;
}

// Times stay relative to now in the GUI, never a clock time.
export function relativeWhen(value: string, now = Date.now()): string {
  const minutes = Math.ceil((Date.parse(value) - now) / 60000);
  if (!Number.isFinite(minutes)) return 'at an unknown time';
  if (minutes <= 0) return 'now';
  return `in ${minutes >= 60 ? `${Math.floor(minutes / 60)}h ${minutes % 60}m` : `${minutes}m`}`;
}

export function reviewWaitExpandedForKey(key: string, expanded: boolean): boolean | undefined {
  if (key === 'Escape') return false;
  if (key === 'Enter' || key === ' ') return !expanded;
  return undefined;
}

export function ReviewOperationWaitBadge({
  wait,
  channel = 'hosted',
  queue,
}: {
  wait: ReviewOperationWait;
  channel?: string;
  queue?: ReviewQueueDetails;
}) {
  const behind = channel === 'hosted' && wait.queue_ahead_pull_number !== undefined && !wait.paused;
  const [now, setNow] = useState(Date.now);
  const [expanded, setExpanded] = useState(false);
  const detailsID = useId();
  const trigger = useRef<HTMLSpanElement>(null);
  const panel = useRef<HTMLSpanElement>(null);
  const [placement, setPlacement] = useState({ left: 8, top: 8, maxHeight: 440 });
  useLayoutEffect(() => {
    if (!expanded) return;
    const place = () => {
      const rect = trigger.current?.getBoundingClientRect();
      const content = panel.current;
      if (!rect || !content) return;
      const width = Math.min(360, window.innerWidth - 16);
      const below = Math.max(0, window.innerHeight - rect.bottom - 8);
      const above = Math.max(0, rect.top - 8);
      const preferred = Math.min(440, window.innerHeight * 0.7, content.scrollHeight + 2);
      const openAbove = below < preferred + 8 && above > below;
      const maxHeight = Math.max(0, Math.min(preferred, (openAbove ? above : below) - 8));
      setPlacement({
        left: Math.max(8, Math.min(rect.left, window.innerWidth - width - 8)),
        top: openAbove ? rect.top - maxHeight - 8 : rect.bottom,
        maxHeight,
      });
    };
    place();
    window.addEventListener('resize', place);
    window.addEventListener('scroll', place, true);
    return () => {
      window.removeEventListener('resize', place);
      window.removeEventListener('scroll', place, true);
    };
  }, [expanded]);
  useEffect(() => {
    if (behind || !wait.retry_not_before) return;
    const timer = setInterval(() => setNow(Date.now()), 10000);
    return () => clearInterval(timer);
  }, [behind, wait.retry_not_before]);
  if (behind) {
    const recheck = wait.retry_not_before ? ` Earliest recheck: ${relativeWhen(wait.retry_not_before, now)}.` : '';
    return (
      <ReviewLaneDetailsBadge channel={channel} text={operationWaitLabel(wait, now, channel)}>
        <span>Waiting for that PR’s Hosted review request.{recheck}</span>
      </ReviewLaneDetailsBadge>
    );
  }
  const description = wait.paused
    ? 'Resume this request to let it run.'
    : channel === 'cli' && wait.retry_not_before
      ? 'The review is queued while CLI quota is exhausted.'
      : wait.retry_not_before
        ? `CodeRabbit’s rate limit is used up, so no review has started. FireController checks again ${relativeWhen(wait.retry_not_before, now)}.`
        : undefined;
  const allowance = channel === 'cli' ? wait.cli_allowance : undefined;
  const estimate = allowance ? Date.parse(allowance.observed_at) + allowance.full_capacity_in_ms : undefined;
  const tone = !wait.paused && wait.retry_not_before ? 'timed' : undefined;
  const position = reviewQueueDescription(queue);
  const explanation = [description, position].filter(Boolean).join(' ') || undefined;
  if (channel !== 'cli' || !wait.retry_not_before) {
    if (explanation)
      return (
        <span data-lane-label-tone={tone}>
          <ReviewLaneDetailsBadge channel={channel} text={operationWaitLabel(wait, now, channel)}>
            <span>{explanation}</span>
          </ReviewLaneDetailsBadge>
        </span>
      );
    return (
      <span className="badge review-channel-position" data-lane-label-tone={tone}>
        <DetailParts text={operationWaitLabel(wait, now, channel)} />
      </span>
    );
  }
  const retry = Date.parse(wait.retry_not_before);
  const relative = (stamp: number) => {
    if (stamp <= now) return relativeAge(new Date(stamp).toISOString(), now);
    const minutes = Math.ceil((stamp - now) / 60000);
    return `in ${minutes >= 60 ? `${Math.floor(minutes / 60)}h ${minutes % 60}m` : `${minutes}m`}`;
  };
  return (
    <span
      className="review-quota-wait"
      onPointerEnter={(event) => {
        if (event.pointerType === 'mouse') setExpanded(true);
      }}
      onPointerLeave={(event) => {
        if (event.pointerType === 'mouse' && !event.currentTarget.contains(document.activeElement)) setExpanded(false);
      }}
      onBlur={(event) => {
        if (!event.currentTarget.contains(event.relatedTarget)) setExpanded(false);
      }}
      onKeyDown={(event) => {
        if (event.key === 'Escape') {
          // Return focus to the trigger so closing never strands keyboard focus.
          trigger.current?.focus();
          setExpanded(false);
        }
      }}
    >
      <span
        ref={trigger}
        role="button"
        aria-expanded={expanded}
        aria-controls={detailsID}
        tabIndex={0}
        className="badge review-channel-position review-quota-label"
        data-lane-label-tone={tone}
        aria-describedby={detailsID}
        onFocus={(event) => {
          if (event.currentTarget.matches(':focus-visible')) setExpanded(true);
        }}
        onPointerUp={(event) => {
          if (event.pointerType !== 'mouse') {
            event.stopPropagation();
            setExpanded((value) => !value);
          }
        }}
        onClick={(event) => event.stopPropagation()}
        onKeyDown={(event) => {
          const next = reviewWaitExpandedForKey(event.key, expanded);
          if (next !== undefined) {
            event.preventDefault();
            event.stopPropagation();
            setExpanded(next);
          }
        }}
      >
        <DetailParts text={operationWaitLabel(wait, now, channel)} />
      </span>
      <span
        id={detailsID}
        className="review-quota-panel"
        style={{ left: placement.left, top: placement.top }}
        hidden={!expanded}
        role="tooltip"
      >
        <span ref={panel} className="review-quota-details" style={{ maxHeight: placement.maxHeight }}>
          <span>{description}</span>
          {position && <span>{position}</span>}
          {estimate !== undefined && (
            <span>
              Provider full-capacity estimate:{' '}
              <time dateTime={new Date(estimate).toISOString()}>{relative(estimate)}</time>
              {estimate <= now ? ' (past estimate)' : ''}.
            </span>
          )}
          <span>
            {wait.paused ? 'Retained recheck' : 'Next quota recheck'}:{' '}
            <time dateTime={wait.retry_not_before}>{relative(retry)}</time>
            {retry <= now ? ' (awaiting recheck)' : ''}.
          </span>
          <span>Review starts depend on quota at the recheck.</span>
        </span>
      </span>
    </span>
  );
}
