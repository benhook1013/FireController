import { useState } from 'react';
import type { FormEvent } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { ApiError } from './api';
import { ActionNotice, useBrowserAction } from './browser-actions';
import type { ProjectRole } from './types';
import { ReadState, signalFor, useWorkspace } from './workspace';

type MoveInput = { actor: string; role: string; expectedRevision: number; workerId: string };

const stateLabel: Record<ProjectRole['state'], string> = {
  held: 'held',
  vacant: 'vacant',
  vacant_holder_retired: 'vacant (holder retired)',
};

// Project roles: named responsibilities that each point at one worker; see
// docs/project-roles.md. Shown on a worker's details with a move control.
export function ProjectRolesPanel({ workerId, editable }: { workerId: string; editable: boolean }) {
  const { session, key } = useWorkspace();
  const client = useQueryClient();
  const queryKey = [...key, 'project-roles'];
  const roles = useQuery({
    queryKey,
    queryFn: ({ signal }) => session.api.projectRoles(signalFor(session, signal)),
    staleTime: Infinity,
  });
  const [name, setName] = useState('');
  const action = useBrowserAction<MoveInput, ProjectRole>(
    JSON.stringify(['project-roles', workerId]),
    (input, actionKey, signal) =>
      session.api.setProjectRole(input.role, input.actor, input.expectedRevision, input.workerId, actionKey, signal),
    async () => {
      setName('');
      await client.invalidateQueries({ queryKey });
    },
  );
  const conflict = action.error instanceof ApiError && action.error.code === 'role_revision_conflict';
  const actor = session.worker?.id ?? '';
  const move = (role: ProjectRole | undefined, roleName: string, target: string) => {
    action.clearNotice();
    void action.run({ actor, role: roleName, expectedRevision: role?.revision ?? 0, workerId: target });
  };
  function submit(event: FormEvent) {
    event.preventDefault();
    const roleName = name.trim();
    if (!roleName) return;
    move(
      roles.data?.find((role) => role.role === roleName),
      roleName,
      workerId,
    );
  }
  const held = roles.data?.filter((role) => role.worker_id === workerId) ?? [];
  return (
    <section className="panel project-roles">
      <p className="eyebrow">Roles</p>
      <ReadState error={roles.error} loading={roles.isPending} empty={false}>
        {roles.data && (
          <>
            {held.length === 0 && <p className="muted">This worker holds no project role.</p>}
            <ul className="project-role-list">
              {roles.data.map((role) => (
                <li key={role.role}>
                  <strong>{role.role}</strong>{' '}
                  <span className={role.state === 'held' ? 'item-meta' : 'badge'}>
                    {role.worker_id ? `${role.worker_id} · ` : ''}
                    {stateLabel[role.state]}
                  </span>
                  {editable && role.worker_id !== workerId && (
                    <button type="button" disabled={action.busy} onClick={() => move(role, role.role, workerId)}>
                      Move to this worker
                    </button>
                  )}
                  {editable && role.worker_id === workerId && (
                    <button type="button" disabled={action.busy} onClick={() => move(role, role.role, '')}>
                      Vacate
                    </button>
                  )}
                </li>
              ))}
            </ul>
            {editable && (
              <form className="browser-action-form" data-browser-busy={action.busy} onSubmit={submit}>
                <label>
                  Give this worker a role
                  <input
                    value={name}
                    placeholder="contact, review-queue-owner…"
                    pattern="[a-z][a-z0-9\\-]{0,62}"
                    disabled={action.busy}
                    onChange={(event) => {
                      action.clearNotice();
                      setName(event.target.value);
                    }}
                  />
                </label>
                <button className="primary" type="submit" disabled={action.busy || !name.trim()}>
                  {action.busy ? 'Saving…' : 'Assign role'}
                </button>
              </form>
            )}
          </>
        )}
      </ReadState>
      {conflict && (
        <p className="notice" role="alert">
          That role changed since this page loaded. Refresh and try again.
        </p>
      )}
      <ActionNotice error={conflict ? undefined : action.error} done={action.done}>
        Role updated.
      </ActionNotice>
    </section>
  );
}
