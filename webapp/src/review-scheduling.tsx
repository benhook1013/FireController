import {
  useEffect,
  useRef,
  useState,
  useSyncExternalStore,
  type FormEvent,
  type MouseEvent,
  type ReactNode,
} from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { ActionNotice, useBrowserAction } from './browser-actions';
import { signalFor, useWorkspace } from './workspace';
import type { PullScheduling, ReviewScheduling, SchedulingReceipt, ReviewQueuePrioritySettings, Worker } from './types';
import type { ReviewRoundChange, ReviewRoundReceipt } from './api';
import { roundProgressStop, roundProgressStopReason, type ReviewRoundProgress } from './review-progress';
import './review-scheduling.css';

export const reviewSchedulingKey = (key: readonly string[]) => [...key, 'review-scheduling'];
export const reviewQueuePriorityKey = (key: readonly string[]) => [...key, 'review-queue-priority'];

// Invalidate the existing review family: both queue pages and current fronts
// must converge to the server's new order, without sorting rows locally.
export async function refreshReviewQueuePriority(client: ReturnType<typeof useQueryClient>, key: readonly string[]) {
  await Promise.all([
    client.invalidateQueries({ queryKey: reviewQueuePriorityKey(key) }),
    client.invalidateQueries({ queryKey: [...key, 'reviews'] }),
  ]);
}

export function ReviewPullPriorityControl({ number }: { number: number }) {
  const { session } = useWorkspace();
  return session.api.browserCapabilities?.allow_writes ? <ReviewPullPriorityEditor number={number} /> : null;
}

function ReviewPullPriorityEditor({ number }: { number: number }) {
  const { session, key } = useWorkspace();
  const client = useQueryClient();
  // Only ReviewSchedulingBar fetches this project inventory. Row observers
  // share its revision and never fetch or poll independently.
  const project = useQuery<ReviewQueuePrioritySettings>({
    queryKey: reviewQueuePriorityKey(key),
    enabled: false,
    staleTime: Infinity,
  });
  const action = useBrowserAction<{ revision: number; priority: boolean }, ReviewQueuePrioritySettings>(
    `queue-priority-${number}`,
    (input, actionKey, signal) =>
      session.api.setReviewQueuePriority(input.revision, [number], input.priority, actionKey, signal),
    async () => {
      await refreshReviewQueuePriority(client, key);
    },
  );
  const priority = project.data?.priority_pulls.includes(number) ?? false;
  const unavailable = !project.data || Boolean(project.error) || project.isFetching;
  return (
    <div className="review-pull-priority">
      <button
        type="button"
        className="review-priority-toggle"
        aria-label={`Priority for PR #${number}`}
        aria-pressed={priority}
        disabled={action.busy || (!action.locked && unavailable)}
        title="Promote this PR’s stack in Auto order."
        onClick={() => {
          if (action.retained) void action.run(action.retained.input);
          else if (project.data) void action.run({ revision: project.data.revision, priority: !priority });
        }}
      >
        {action.busy ? 'Saving priority…' : action.locked ? 'Retry exact priority change' : 'Priority'}
      </button>
      {(Boolean(project.error) || (Boolean(action.error) && !action.locked)) && (
        <button
          type="button"
          disabled={project.isFetching}
          onClick={() => {
            action.clearNotice();
            void client.invalidateQueries({ queryKey: reviewQueuePriorityKey(key) });
          }}
        >
          Reload priority settings
        </button>
      )}
      {/* The card shows lasting state only: the pressed button is the confirmation. */}
      <ActionNotice error={action.error} />
    </div>
  );
}

function SchedulingDetails({
  label,
  accessibleLabel,
  children,
  onOpen,
  viewport = false,
}: {
  label: string;
  accessibleLabel?: string;
  children: ReactNode;
  onOpen?(): void;
  viewport?: boolean;
}) {
  const ref = useRef<HTMLDetailsElement>(null);
  const editorRef = useRef<HTMLDivElement>(null);
  const place = useRef<() => void>(() => {});
  useEffect(() => {
    const details = ref.current;
    if (!details) return;
    const outside = (event: Event) => {
      if (event.target instanceof Node && !details.contains(event.target)) details.open = false;
    };
    const escape = (event: KeyboardEvent) => {
      if (event.key === 'Escape' && details.open) {
        details.open = false;
        details.querySelector('summary')?.focus();
      }
    };
    const editor = editorRef.current;
    const summary = details.querySelector('summary');
    const position = () => {
      if (!viewport || !editor || !summary || !details.open || !editor.matches(':popover-open')) return;
      const anchor = summary.getBoundingClientRect();
      const width = document.documentElement.clientWidth;
      const height = document.documentElement.clientHeight;
      const gap = 6,
        margin = 8;
      const below = Math.max(0, height - Math.max(margin, anchor.bottom + gap) - margin);
      const above = Math.max(0, Math.min(height - margin, anchor.top - gap) - margin);
      const naturalHeight = editor.scrollHeight + editor.offsetHeight - editor.clientHeight;
      const flip = naturalHeight > below && above > below;
      editor.style.maxHeight = `${flip ? above : below}px`;
      const rect = editor.getBoundingClientRect();
      editor.style.top = `${flip ? Math.min(height - margin, anchor.top - gap) - rect.height : Math.max(margin, anchor.bottom + gap)}px`;
      editor.style.left = `${Math.max(margin, Math.min(anchor.left, width - margin - rect.width))}px`;
    };
    place.current = position;
    if (viewport) {
      window.addEventListener('resize', position);
      document.addEventListener('scroll', position, true);
    }
    document.addEventListener('pointerdown', outside, true);
    document.addEventListener('keydown', escape);
    return () => {
      document.removeEventListener('pointerdown', outside, true);
      document.removeEventListener('keydown', escape);
      if (viewport) {
        window.removeEventListener('resize', position);
        document.removeEventListener('scroll', position, true);
      }
      place.current = () => {};
    };
  }, [viewport]);
  return (
    <details
      className="review-scheduling-menu"
      ref={ref}
      onToggle={(event) => {
        const editor = editorRef.current;
        if (event.currentTarget.open) {
          if (viewport && editor?.showPopover) {
            editor.showPopover();
            place.current();
          } else if (editor) {
            editor.style.transform = '';
            const bounds = editor.getBoundingClientRect();
            const offset =
              bounds.left < 8
                ? 8 - bounds.left
                : bounds.right > window.innerWidth - 8
                  ? window.innerWidth - 8 - bounds.right
                  : 0;
            editor.style.transform = `translateX(${offset}px)`;
          }
          onOpen?.();
        } else if (viewport && editor?.hidePopover) {
          editor.hidePopover();
        }
      }}
    >
      <summary aria-label={accessibleLabel}>{label}</summary>
      <div className="review-scheduling-editor" ref={editorRef} popover={viewport ? 'manual' : undefined}>
        {children}
      </div>
    </details>
  );
}

export function useReviewScheduling(enabled: boolean) {
  const { session, key } = useWorkspace();
  // Scheduling is project-scoped. An authenticated reader may have no inbox.
  return useQuery({
    queryKey: reviewSchedulingKey(key),
    queryFn: ({ signal }) => session.api.reviewScheduling(signalFor(session, signal)),
    enabled,
    staleTime: 30_000,
    refetchInterval: 60_000,
    retry: false,
  });
}

export function ReviewSchedulingBar() {
  const { session, key } = useWorkspace();
  const query = useReviewScheduling(true);
  const priority = useQuery({
    queryKey: reviewQueuePriorityKey(key),
    queryFn: ({ signal }) => session.api.reviewQueuePriority(signalFor(session, signal)),
    enabled: session.api.browserCapabilities?.allow_writes === true,
    staleTime: 30_000,
    refetchInterval: 60_000,
    retry: false,
  });
  const priorityNotice = priority.error ? (
    <span className="review-scheduling-status" role="status">
      Priority unavailable
    </span>
  ) : null;
  const value = query.data;
  if (!value)
    return (
      <>
        {priorityNotice}
        {query.error ? (
          <span className="review-scheduling-status" title="Refresh to retry loading scheduling settings.">
            Scheduling unavailable
          </span>
        ) : null}
      </>
    );
  const blocked =
    value.reason === 'provider_hold'
      ? 'Provider hold'
      : value.reason === 'authorizer_unavailable'
        ? 'Authorizer unavailable'
        : undefined;
  return (
    <div className="review-scheduling-bar">
      <span className="review-scheduling-status" title="These settings control new automatic requests.">
        Automatic Hosted: {value.automatic_hosted ? 'On' : 'Off'} · Automatic CLI: {value.automatic_cli ? 'On' : 'Off'}
      </span>
      {!value.automatic_hosted && (
        <span className="review-scheduling-warning">No automatic Hosted reviews will start</span>
      )}
      {blocked && <span className="review-scheduling-warning">{blocked}</span>}
      {priorityNotice}
      {session.api.browserCapabilities?.allow_writes && (
        <ProjectSchedulingEditor
          value={value}
          reload={async () => {
            const result = await query.refetch();
            return result.data;
          }}
        />
      )}
    </div>
  );
}
function ProjectSchedulingEditor({
  value,
  reload,
}: {
  value: ReviewScheduling;
  reload(): Promise<ReviewScheduling | undefined>;
}) {
  const { session, key } = useWorkspace();
  const queryClient = useQueryClient();
  const form = useRef<HTMLFormElement>(null);
  const [choose, setChoose] = useState(false);
  const [worker, setWorker] = useState('');
  const [desired, setDesired] = useState(value.automatic_hosted);
  const [observedRevision, setObservedRevision] = useState(value.revision);
  const [savedDraft, setSavedDraft] = useState({ automatic: value.automatic_hosted, worker: '' });
  const [cursor, setCursor] = useState('');
  const [loaded, setLoaded] = useState<Worker[]>([]);
  const selected = session.worker && !session.worker.retired ? session.worker.id : '';
  const workers = useQuery({
    queryKey: [...key, 'scheduling-workers', cursor],
    queryFn: ({ signal }) =>
      session.api.workers({ limit: 100, ...(cursor ? { cursor } : {}) }, signalFor(session, signal)),
    enabled: choose && !selected,
    staleTime: 30_000,
    retry: false,
  });
  const choices = [...loaded, ...(workers.data?.items ?? [])].filter(
    (item, index, items) => !item.retired && items.findIndex((other) => other.id === item.id) === index,
  );
  const action = useBrowserAction<{ worker: string; automatic: boolean; revision: number }, SchedulingReceipt>(
    'review-scheduling',
    (input, actionKey, signal) =>
      session.api.configureReviewScheduling(input.worker, input.automatic, input.revision, actionKey, signal),
    async () => {
      setSavedDraft({ automatic: desired, worker });
      await queryClient.invalidateQueries({ queryKey: reviewSchedulingKey(key) });
    },
  );
  useEffect(() => {
    if (action.done) {
      const details = form.current?.closest('details');
      if (details) details.open = false;
    }
  }, [action.done]);
  const automatic = action.retained?.input.automatic ?? desired;
  const needsAuthorizer = automatic || Boolean(value.automatic_cli);
  const authorizer = action.retained?.input.worker ?? (selected || worker);
  const submit = (event: FormEvent) => {
    event.preventDefault();
    void action.run({ worker: needsAuthorizer ? authorizer : '', automatic, revision: observedRevision });
  };
  const current = () => {
    setDesired(value.automatic_hosted);
    setObservedRevision(value.revision);
    setSavedDraft({ automatic: value.automatic_hosted, worker });
  };
  return (
    <SchedulingDetails
      label="Scheduling"
      onOpen={() => {
        setChoose(true);
        if (!action.locked) {
          current();
          action.clearNotice();
        }
      }}
    >
      <form
        ref={form}
        data-browser-draft
        data-browser-dirty={desired !== savedDraft.automatic || worker !== savedDraft.worker}
        onSubmit={submit}
      >
        <strong>Review scheduling</strong>
        <label className="review-scheduling-checkbox">
          <input
            type="checkbox"
            checked={automatic}
            disabled={action.locked}
            onChange={(event) => setDesired(event.target.checked)}
          />
          Automatic Hosted reviews
        </label>
        <p>
          This control changes Hosted scheduling only. CLI scheduling is preserved; use CLI or MCP to change it.
          Existing grants and review limits still apply.
        </p>
        {needsAuthorizer && !selected && (
          <label>
            Authorizing worker
            <select
              aria-label="Authorizing worker"
              value={action.retained?.input.worker ?? worker}
              disabled={action.locked}
              required
              onChange={(event) => setWorker(event.target.value)}
            >
              <option value="">Choose an active worker</option>
              {choices.map((item) => (
                <option key={item.id} value={item.id}>
                  {item.name}
                </option>
              ))}
            </select>
          </label>
        )}
        {needsAuthorizer && selected && <p>Authorizing worker: {session.worker?.name}</p>}
        {needsAuthorizer && !selected && workers.isFetching && <small>Loading workers…</small>}
        {needsAuthorizer && !selected && workers.error && (
          <p role="alert">
            Active workers could not be loaded.{' '}
            <button type="button" onClick={() => void workers.refetch()}>
              Retry workers
            </button>
          </p>
        )}
        {needsAuthorizer && !selected && workers.data?.has_more && (
          <button
            type="button"
            disabled={workers.isFetching}
            onClick={() => {
              setLoaded(choices);
              setCursor(workers.data?.cursor ?? '');
            }}
          >
            Load more workers
          </button>
        )}
        <button
          type="submit"
          disabled={
            action.busy || (needsAuthorizer && !authorizer) || (!action.locked && !automatic && !value.automatic_hosted)
          }
        >
          {action.busy
            ? 'Saving…'
            : action.locked
              ? 'Retry exact scheduling change'
              : automatic === value.automatic_hosted
                ? automatic
                  ? 'Save authorization'
                  : 'Save scheduling'
                : `${automatic ? 'Enable' : 'Disable'} automatic Hosted`}
        </button>
        {Boolean(action.error) && !action.locked && (
          <button
            type="button"
            onClick={() =>
              void reload().then((updated) => {
                if (updated) {
                  setObservedRevision(updated.revision);
                  setDesired(updated.automatic_hosted);
                  setSavedDraft({ automatic: updated.automatic_hosted, worker });
                }
              })
            }
          >
            Reload current settings
          </button>
        )}
        <ActionNotice error={action.error} done={action.done} />
      </form>
    </SchedulingDetails>
  );
}

function useReviewPullScheduling(number: number) {
  const { session, key } = useWorkspace();
  // Rows share the page's project read. The exact query only runs when a
  // scheduling editor requests it.
  const project = useQuery<ReviewScheduling>({
    queryKey: reviewSchedulingKey(key),
    enabled: false,
    staleTime: Infinity,
  });
  const exact = useQuery({
    queryKey: [...key, 'pull-scheduling', number],
    queryFn: ({ signal }) => session.api.pullScheduling(number, signalFor(session, signal)),
    enabled: false,
    staleTime: Infinity,
  });
  const paused = project.data?.paused_pulls.find((item) => item.pull_number === number);
  const freshExact = exact.dataUpdatedAt >= project.dataUpdatedAt ? exact.data : undefined;
  const value = paused && (!freshExact || paused.revision >= freshExact.revision) ? paused : freshExact;
  return { value, exact, projectLoaded: Boolean(project.data), hostedOff: project.data?.automatic_hosted === false };
}

export function useReviewPullPause(number: number) {
  const { value } = useReviewPullScheduling(number);
  return value?.paused ? value.reason : undefined;
}

export function ReviewPullSchedulingControl({ number }: { number: number }) {
  const { session, key } = useWorkspace();
  const queryClient = useQueryClient();
  const { value, exact, projectLoaded, hostedOff } = useReviewPullScheduling(number);
  const writer = session.api.browserCapabilities?.allow_writes === true;
  const [editEpoch, setEditEpoch] = useState(0);
  if (!projectLoaded && !value) return null;
  return (
    <div className="review-pull-scheduling">
      {value?.paused && (
        <span
          className="review-scheduling-warning"
          title={value.reason || 'New Hosted and CLI reviews are paused; issued reviews keep collecting.'}
        >
          Reviews paused{value.reason && <span className="review-pause-reason">: {value.reason}</span>}
        </span>
      )}
      {!value?.paused && hostedOff && (
        <span
          className="review-scheduling-warning"
          title="Set for the whole project: new automatic Hosted reviews are paused."
        >
          Hosted paused<span className="review-pause-reason">: project setting</span>
        </span>
      )}
      {writer && (
        <SchedulingDetails
          label={value?.paused ? 'Resume reviews' : 'Pause reviews'}
          onOpen={() => {
            setEditEpoch((epoch) => epoch + 1);
            if (!value) void exact.refetch();
          }}
        >
          <PullSchedulingEditor
            key={editEpoch}
            number={number}
            value={value}
            loading={exact.isFetching}
            error={exact.error}
            reload={async () => {
              const result = await exact.refetch();
              return result.data;
            }}
            changed={async () => {
              await queryClient.invalidateQueries({ queryKey: reviewSchedulingKey(key) });
              await exact.refetch();
            }}
          />
        </SchedulingDetails>
      )}
    </div>
  );
}
function PullSchedulingEditor({
  number,
  value,
  loading,
  error,
  reload,
  changed,
}: {
  number: number;
  value?: PullScheduling;
  loading: boolean;
  error: unknown;
  reload(): Promise<PullScheduling | undefined>;
  changed(): Promise<void>;
}) {
  const { session } = useWorkspace();
  const [reason, setReason] = useState('');
  const form = useRef<HTMLFormElement>(null);
  const [observed, setObserved] = useState(value);
  useEffect(() => {
    if (!observed && value) setObserved(value);
  }, [observed, value]);
  const action = useBrowserAction<{ paused: boolean; reason: string; revision: number }, SchedulingReceipt>(
    `pull-scheduling-${number}`,
    (input, actionKey, signal) =>
      session.api.configurePullScheduling(number, input.paused, input.reason, input.revision, actionKey, signal),
    async () => {
      setReason('');
      await changed();
    },
  );
  useEffect(() => {
    if (action.done) {
      const details = form.current?.closest('details');
      if (details) details.open = false;
    }
  }, [action.done]);
  const input = action.retained?.input;
  const paused = input?.paused ?? !observed?.paused;
  const submit = (event: FormEvent) => {
    event.preventDefault();
    if (observed) void action.run({ paused, reason: paused ? reason : '', revision: observed.revision });
  };
  return (
    <form ref={form} data-browser-draft data-browser-dirty={Boolean(reason)} onSubmit={submit}>
      <strong>{paused ? 'Pause new reviews' : 'Resume reviews'}</strong>
      <p>Applies to Hosted and CLI. Issued reviews keep collecting.</p>
      {loading && !value && <small>Loading current settings…</small>}
      {Boolean(error) && <p role="alert">PR scheduling could not be loaded.</p>}
      {paused && (
        <label>
          Reason (optional)
          <input
            value={input?.reason ?? reason}
            disabled={action.locked}
            maxLength={256}
            onChange={(event) => setReason(event.target.value)}
          />
        </label>
      )}
      <button
        type="submit"
        disabled={action.busy || !observed || new TextEncoder().encode(input?.reason ?? reason).byteLength > 256}
      >
        {action.busy
          ? 'Saving…'
          : action.locked
            ? 'Retry exact pause change'
            : paused
              ? 'Pause reviews'
              : 'Resume reviews'}
      </button>
      {(Boolean(error) || (Boolean(action.error) && !action.locked)) && (
        <button
          type="button"
          onClick={() =>
            void reload().then((updated) => {
              if (updated) setObserved(updated);
            })
          }
        >
          Reload current settings
        </button>
      )}
      <ActionNotice error={action.error} done={action.done} />
    </form>
  );
}

type RoundChannel = 'hosted' | 'cli';
type RoundInput = { revision: number; change: ReviewRoundChange };

/**
 * Rounds taken, as the scheduler counts them: decided rounds plus review work
 * still holding a slot (running, or complete and awaiting adjudication).
 */
function roundsTakenText(progress: ReviewRoundProgress, stop: unknown) {
  // Execution counts every request holding a round, including one still
  // queued behind a retry or rate-limit wait, so it is not always running.
  const requested = progress.pending_execution ?? 0;
  const awaiting = progress.pending_adjudication ?? progress.pending - requested;
  const taken = progress.used + requested + awaiting;
  const limit = progress.maximum_unbounded ? '' : ` of ${progress.maximum}`;
  const parts = [`${progress.used} decided`, `${awaiting} awaiting adjudication`];
  if (requested > 0) parts.push(`${requested} ${progress.wait ? 'queued' : 'queued or running'}`);
  return `${taken}${limit} rounds taken: ${parts.join(', ')}${stop ? ` · ${roundProgressStopReason(progress)}` : ''}. Clean-streak target ${progress.taper}.`;
}

/** The resulting limit, in the same terms as "rounds taken". */
// "More" counts beyond every round already taken, done or pending, so spell
// out the lifetime totals before saving:
// "13 more beyond 19 done and 1 pending: cap 33 total, minimum 19 total (unchanged)".
// A zero minimum requires nothing beyond the rounds done.
export function grantPreviewText(used: number, held: number, max: number, min: number, previousMinimum: number) {
  const minimum = min > 0 ? used + held + min : used;
  const change = minimum === previousMinimum ? 'unchanged' : `was ${previousMinimum}`;
  return `${max} more beyond ${takenText(used, held)}: cap ${used + held + max} total, minimum ${minimum} total (${change}).`;
}

function takenText(used: number, held: number) {
  return held > 0 ? `${used} done and ${held} pending` : `${used} done`;
}

function newLimitText(limit: number, open: number, held: number) {
  if (held === 0) {
    const start = open === 0 ? 'no new review' : open === 1 ? '1 new review' : `${open} new reviews`;
    return `New limit: ${limit} total, so ${start} can start.`;
  }
  // Queued or unadjudicated reviews already hold rounds inside the limit.
  const holding =
    held === 1
      ? 'the 1 review already holding a round keeps it'
      : `the ${held} reviews already holding a round keep them`;
  const more = open === 1 ? '1 more review' : `${open} more reviews`;
  return `New limit: ${limit} total: ${holding}, and ${more} can start after ${held === 1 ? 'it' : 'them'}.`;
}

/** Double-click selects the whole number, wherever in the box it lands. */
const selectNumber = (event: MouseEvent<HTMLInputElement>) => event.currentTarget.select();

/** Lane runs that hold no round, such as reviews from before the limit was set. */
function uncountedRunsText(progress: ReviewRoundProgress, runs?: number) {
  if (runs === undefined) return undefined;
  const awaiting = progress.pending_adjudication ?? progress.pending - (progress.pending_execution ?? 0);
  const uncounted = runs - progress.used - awaiting;
  return uncounted > 0 ? `${uncounted} ${uncounted === 1 ? 'run' : 'runs'} not counted` : undefined;
}

/** Hosted or CLI round controls for one PR: set the remaining rounds, close the lane or change the clean-streak target. */
export function ReviewRoundsControl({
  number,
  channel,
  progress,
  runs,
}: {
  number: number;
  channel: RoundChannel;
  progress?: ReviewRoundProgress;
  /** Review runs shown as pills for this lane, when known. */
  runs?: number;
}) {
  const { session, key } = useWorkspace();
  const client = useQueryClient();
  const name = channel === 'cli' ? 'CLI' : 'Hosted';
  const [maximum, setMaximum] = useState('1');
  const [minimum, setMinimum] = useState('0');
  const [taper, setTaper] = useState('');
  const [editEpoch, setEditEpoch] = useState(0);
  const action = useBrowserAction<RoundInput, ReviewRoundReceipt>(
    `review-rounds-${number}-${channel}`,
    (input, actionKey, signal) =>
      session.api.configureReviewRounds(number, channel, input.revision, input.change, actionKey, signal),
    async () => {
      await client.invalidateQueries({ queryKey: [...key, 'reviews'] });
    },
  );
  const retained = action.retained?.input;
  const revision = progress?.revision;
  const stop = progress ? roundProgressStop(progress) : undefined;
  const run = (change: ReviewRoundChange) => {
    if (retained) void action.run(retained);
    else if (revision !== undefined) void action.run({ revision, change });
  };
  const max = Number(maximum),
    min = Number(minimum),
    streak = Number(taper || progress?.taper || 2);
  // Work queued, running or awaiting adjudication keeps its round, and the
  // service counts a grant beyond it.
  const held = progress?.pending ?? 0;
  const grantValid =
    Number.isSafeInteger(max) && max >= 1 && max <= 1000 && Number.isSafeInteger(min) && min >= 0 && min <= max;
  const taperValid = Number.isSafeInteger(streak) && streak >= 1 && streak <= 1000;
  const blocked = action.busy || revision === undefined;
  return (
    <SchedulingDetails
      label={name}
      accessibleLabel={`${name} rounds`}
      viewport
      onOpen={() => {
        setEditEpoch((epoch) => epoch + 1);
        action.clearNotice();
      }}
    >
      <div className="review-rounds-editor" key={editEpoch}>
        <strong>
          {name} rounds for PR #{number}
        </strong>
        <p>{progress?.configured ? roundsTakenText(progress, stop) : 'No round limit is set for this lane yet.'}</p>
        {progress?.configured && uncountedRunsText(progress, runs) && <p>{uncountedRunsText(progress, runs)}</p>}
        <p>
          Setting rounds replaces the current limit, counted beyond reviews already done or pending, so it can raise or
          lower it.
        </p>
        {revision === undefined && <p role="alert">Current round limits are still loading.</p>}
        {retained ? (
          <button type="button" disabled={action.busy} onClick={() => void action.run(retained)}>
            {action.busy ? 'Saving…' : 'Retry exact round change'}
          </button>
        ) : (
          <>
            <form
              className="review-rounds-form"
              onSubmit={(event) => {
                event.preventDefault();
                if (grantValid) run({ action: 'grant', minimum: min, maximum: max });
              }}
            >
              <span className="review-rounds-form-title">Set remaining rounds</span>
              <label>
                {`More rounds beyond the ${takenText(progress?.used ?? 0, held)}, up to`}
                <input
                  type="number"
                  inputMode="numeric"
                  onDoubleClick={selectNumber}
                  min={1}
                  max={1000}
                  value={maximum}
                  onChange={(event) => setMaximum(event.target.value)}
                />
              </label>
              <label>
                At least this many more
                <input
                  type="number"
                  inputMode="numeric"
                  onDoubleClick={selectNumber}
                  min={0}
                  max={1000}
                  value={minimum}
                  onChange={(event) => setMinimum(event.target.value)}
                />
              </label>
              <button type="submit" disabled={blocked || !grantValid}>
                Set rounds
              </button>
            </form>
            {grantValid && progress && (
              <p>
                {grantPreviewText(progress.used, held, max, min, progress.minimum)}{' '}
                {newLimitText(progress.used + held + max, max, held)}
              </p>
            )}
            <form
              className="review-rounds-form"
              onSubmit={(event) => {
                event.preventDefault();
                if (taperValid) run({ action: 'taper', taper: streak });
              }}
            >
              <span className="review-rounds-form-title">Clean-streak target</span>
              <label>
                Clean reviews in a row
                <input
                  type="number"
                  inputMode="numeric"
                  onDoubleClick={selectNumber}
                  min={1}
                  max={1000}
                  value={taper || String(progress?.taper ?? '')}
                  onChange={(event) => setTaper(event.target.value)}
                />
              </label>
              <button type="submit" disabled={blocked || !taperValid || !progress?.configured}>
                Set target
              </button>
            </form>
            <button
              type="button"
              className="review-rounds-close"
              disabled={blocked || progress?.closed === true}
              onClick={() => run({ action: 'close' })}
            >
              {progress?.closed ? 'Lane closed' : `Close ${name} lane`}
            </button>
          </>
        )}
        <ActionNotice error={action.error} done={action.done}>
          Round change saved.
        </ActionNotice>
      </div>
    </SchedulingDetails>
  );
}

/** Use the existing revision-checked close path with an independent retry receipt for each lane. */
function CloseReviewRounds({ number, progress }: { number: number; progress?: ReviewRoundProgress[] }) {
  const { session, key } = useWorkspace();
  const client = useQueryClient();
  const refresh = () => client.invalidateQueries({ queryKey: [...key, 'reviews'] });
  const close = (channel: RoundChannel) => (revision: number, actionKey: string, signal: AbortSignal) =>
    session.api.configureReviewRounds(number, channel, revision, { action: 'close' }, actionKey, signal);
  const hosted = useBrowserAction<number, ReviewRoundReceipt>(
    `review-close-both-${number}-hosted`,
    close('hosted'),
    refresh,
  );
  const cli = useBrowserAction<number, ReviewRoundReceipt>(`review-close-both-${number}-cli`, close('cli'), refresh);
  const states = [
    progress?.find((item) => item.channel === 'hosted'),
    progress?.find((item) => item.channel === 'cli'),
  ];
  const actions = [hosted, cli];
  const retries = actions.some((action) => action.locked);
  const busy = actions.some((action) => action.busy);
  const closed = states.every((state, i) => state?.closed || actions[i].done);
  const unavailable = states.some((state) => state?.revision === undefined);
  return (
    <SchedulingDetails
      label="Close"
      accessibleLabel="Close reviews"
      viewport
      onOpen={() => actions.forEach((action) => action.clearNotice())}
    >
      <form
        onSubmit={(event) => {
          event.preventDefault();
          if (busy || (!retries && (closed || unavailable))) return;
          actions.forEach((action, i) => {
            const state = states[i];
            if (action.retained) void action.run(action.retained.input);
            else if (!retries && !action.done && !state?.closed && state?.revision !== undefined)
              void action.run(state.revision);
          });
        }}
      >
        <strong>Close reviews for PR #{number}?</strong>
        <p>No new Hosted or CLI reviews will start. Reviews already running can finish.</p>
        <button type="submit" disabled={busy || (!retries && (closed || unavailable))}>
          {busy ? 'Closing…' : retries ? 'Retry exact close' : closed ? 'Reviews closed' : 'Close both lanes'}
        </button>
      </form>
      {Boolean(hosted.error) && <strong>Hosted</strong>}
      <ActionNotice error={hosted.error} />
      {Boolean(cli.error) && <strong>CLI</strong>}
      <ActionNotice error={cli.error} />
    </SchedulingDetails>
  );
}

/**
 * The per-card Scheduling block: Priority and Pause reviews under "Queue",
 * Close, Hosted and CLI under "Review rounds". Read-only viewers see the
 * pause state only.
 */
export function ReviewPullScheduleBlock({
  number,
  channels,
  progress,
  runCounts,
}: {
  number: number;
  channels: RoundChannel[];
  progress?: ReviewRoundProgress[];
  /** Completed review runs per lane, as shown in its pills. */
  runCounts?: Partial<Record<RoundChannel, number>>;
}) {
  const { session } = useWorkspace();
  const writer = session.api.browserCapabilities?.allow_writes === true;
  // Read-only viewers have no controls; the pause state still shows.
  if (!writer)
    return (
      <section
        className="review-pull-schedule review-pull-schedule-readonly"
        aria-label={`Scheduling for PR #${number}`}
      >
        <ReviewPullSchedulingControl number={number} />
      </section>
    );
  return (
    <section className="review-pull-schedule" aria-label={`Scheduling for PR #${number}`}>
      <h4 className="review-pull-schedule-title">Scheduling</h4>
      <div className="review-pull-schedule-box">
        {/* Subheadings keep each pair together now that the buttons stand apart; a lone pair needs none. */}
        {channels.length > 0 && <p className="review-pull-schedule-group">Queue</p>}
        <div className="review-split">
          <ReviewPullPriorityControl number={number} />
          <ReviewPullSchedulingControl number={number} />
        </div>
        {channels.length > 0 && <p className="review-pull-schedule-group">Review rounds</p>}
        {channels.length > 0 && (
          <div className={channels.length === 2 ? 'review-split review-rounds-split' : 'review-split'}>
            {channels.length === 2 && <CloseReviewRounds number={number} progress={progress} />}
            {channels.map((channel) => (
              <ReviewRoundsControl
                key={channel}
                number={number}
                channel={channel}
                progress={progress?.find((item) => item.channel === channel)}
                runs={runCounts?.[channel]}
              />
            ))}
          </div>
        )}
      </div>
    </section>
  );
}

// Same breakpoint as the queue-card CSS that stacks the Scheduling column.
const inCardScheduleQuery = '(max-width: 900px)';
function subscribeInCardSchedule(change: () => void) {
  if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') return () => {};
  const media = window.matchMedia(inCardScheduleQuery);
  media.addEventListener('change', change);
  return () => media.removeEventListener('change', change);
}
/** True at 900px or less, where queue cards hold their own Scheduling controls. */
export function useInCardSchedule() {
  return useSyncExternalStore(
    subscribeInCardSchedule,
    () =>
      typeof window !== 'undefined' &&
      typeof window.matchMedia === 'function' &&
      window.matchMedia(inCardScheduleQuery).matches,
    () => false,
  );
}
