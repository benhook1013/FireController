import { useState } from 'react';
import type { FormEvent } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { ApiError } from './api';
import { ActionNotice, useBrowserAction } from './browser-actions';
import { ReadState, signalFor, useWorkspace } from './workspace';

type EditInput = { actor: string; expectedRevision: number; body: string };

// One free-text "who I am and how I work" per worker; see docs/worker-role.md.
export function WorkerRoleBriefPanel({ workerId, editable }: { workerId: string; editable: boolean }) {
  const { session, key } = useWorkspace();
  const client = useQueryClient();
  const queryKey = [...key, 'worker-role-brief', workerId];
  const brief = useQuery({
    queryKey,
    queryFn: ({ signal }) => session.api.workerRoleBrief(workerId, signalFor(session, signal)),
    staleTime: Infinity,
  });
  const [draft, setDraft] = useState<{ expectedRevision: number; body: string }>();
  const action = useBrowserAction<EditInput, { id: string; revision: number; outcome: string }>(
    JSON.stringify(['worker-role-brief', workerId]),
    (input, actionKey, signal) =>
      session.api.replaceWorkerRoleBrief(workerId, input.actor, input.expectedRevision, input.body, actionKey, signal),
    async () => {
      setDraft(undefined);
      await client.invalidateQueries({ queryKey });
    },
  );
  const input = action.retained?.input ?? draft;
  const conflict = action.error instanceof ApiError && action.error.code === 'role_brief_revision_conflict';
  function submit(event: FormEvent) {
    event.preventDefault();
    if (!input) return;
    void action.run({ ...input, actor: session.worker?.id ?? '' });
  }
  return (
    <section className="panel worker-role-brief">
      <p className="eyebrow">Role brief</p>
      <ReadState error={brief.error} loading={brief.isPending} empty={false}>
        {brief.data &&
          !input &&
          (brief.data.body ? (
            <p className="worker-role-brief-body">{brief.data.body}</p>
          ) : (
            <p className="muted">
              No role brief yet. It holds who this worker is and how it works, and the worker loads it at chat start.
            </p>
          ))}
        {brief.data && editable && !input && (
          <button
            type="button"
            onClick={() => {
              action.clearNotice();
              setDraft({ expectedRevision: brief.data.revision, body: brief.data.body });
            }}
          >
            {brief.data.body ? 'Edit role brief' : 'Write role brief'}
          </button>
        )}
      </ReadState>
      {input && (
        <form
          className="browser-action-form"
          data-browser-draft
          data-browser-dirty={input.body !== brief.data?.body}
          data-browser-busy={action.busy}
          onSubmit={submit}
        >
          <label>
            Who this worker is and how it works
            <textarea
              autoFocus
              rows={10}
              value={input.body}
              disabled={action.locked}
              onChange={(event) => {
                action.clearNotice();
                setDraft({ expectedRevision: input.expectedRevision, body: event.target.value });
              }}
            />
          </label>
          {conflict && (
            <p className="notice" role="alert">
              The role brief changed since you opened it. Cancel and edit the current text.
            </p>
          )}
          <div className="action-buttons">
            <button
              className="primary"
              type="submit"
              disabled={action.busy || (!action.locked && input.body === brief.data?.body)}
            >
              {action.busy ? 'Saving…' : action.locked ? 'Retry save' : 'Save role brief'}
            </button>
            {!action.locked && (
              <button
                type="button"
                onClick={() => {
                  setDraft(undefined);
                  action.clearNotice();
                }}
              >
                Cancel
              </button>
            )}
          </div>
        </form>
      )}
      <ActionNotice error={conflict ? undefined : action.error} done={action.done}>
        Role brief saved.
      </ActionNotice>
    </section>
  );
}
