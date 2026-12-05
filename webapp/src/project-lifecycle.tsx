import { useQuery, useQueryClient } from '@tanstack/react-query';
import { useState } from 'react';
import type { ProjectCredential } from './api';
import { ActionNotice, useBrowserAction } from './browser-actions';
import { ReadState, signalFor, useWorkspace } from './workspace';

// Manager controls for the project itself, its workers and who can reach it.
// The owning contract is docs/project-lifecycle.md.

export function ProjectLifecyclePanels() {
  return (
    <>
      <WorkerCreatePanel />
      <CredentialsPanel />
      <ProjectLifecyclePanel />
    </>
  );
}

function WorkerCreatePanel() {
  const { session, key } = useWorkspace();
  const client = useQueryClient();
  const [name, setName] = useState('');
  const action = useBrowserAction<{ name: string; actor: string }, { id: string }>(
    JSON.stringify(['worker-create']),
    (input, actionKey, signal) => session.api.createWorker(input.name, input.actor, actionKey, signal),
    async () => {
      setName('');
      await client.invalidateQueries({ queryKey: [...key, 'workers'] });
    },
  );
  const trimmed = name.trim();
  return (
    <section className="panel" aria-label="Add a worker">
      <h3>Add a worker</h3>
      <p>A worker is an agent identity with its own inbox and jobs. Give its agent a credential separately.</p>
      <form
        onSubmit={(event) => {
          event.preventDefault();
          if (trimmed) void action.run({ name: trimmed, actor: session.worker?.id ?? '' });
        }}
      >
        <label>
          Name <input value={name} maxLength={200} onChange={(event) => setName(event.target.value)} />
        </label>
        <button type="submit" disabled={action.busy || !trimmed}>
          {action.busy ? 'Adding…' : 'Add worker'}
        </button>
      </form>
      <ActionNotice error={action.error} done={action.done}>
        Worker added.
      </ActionNotice>
    </section>
  );
}

function CredentialsPanel() {
  const { session, key } = useWorkspace();
  const query = useQuery({
    queryKey: [...key, 'project-credentials'],
    queryFn: ({ signal }) => session.api.projectCredentials(signalFor(session, signal)),
    staleTime: 0,
  });
  return (
    <section className="panel" aria-label="Access">
      <h3>Access</h3>
      <p>
        Logins and connectors that can reach this project. Revoking removes access here only; their other projects keep
        working.
      </p>
      <ReadState error={query.error} loading={query.isPending} empty={query.data?.length === 0}>
        <ul className="credential-list">
          {query.data?.map((item) => (
            <CredentialRow key={item.id} item={item} />
          ))}
        </ul>
      </ReadState>
      <AddCredentialForm />
    </section>
  );
}

function describe(item: ProjectCredential): string {
  const kind = item.oauth_client
    ? `${item.oauth_client} (OAuth app)`
    : item.kind === 'connector'
      ? 'Connector'
      : 'Login';
  const workers = item.worker_ids?.length ? ` · acts as ${item.worker_ids.join(', ')}` : '';
  const others = item.other_projects?.length ? ` · also in ${item.other_projects.join(', ')}` : '';
  return `${kind} · ${item.permissions.join('/')}${workers}${others}${item.yours ? ' · this is you' : ''}`;
}

function CredentialRow({ item }: { item: ProjectCredential }) {
  const { session, key } = useWorkspace();
  const client = useQueryClient();
  const [confirming, setConfirming] = useState(false);
  const action = useBrowserAction<{ actor: string }, unknown>(
    JSON.stringify(['credential-revoke', item.id]),
    (input, actionKey, signal) => session.api.revokeProjectCredential(item.id, input.actor, actionKey, signal),
    async () => {
      await client.invalidateQueries({ queryKey: [...key, 'project-credentials'] });
    },
  );
  return (
    <li>
      {item.label && <strong>{item.label}</strong>} <code>{item.id}</code> <span>{describe(item)}</span>{' '}
      <CredentialLabelEditor item={item} />{' '}
      {!item.yours &&
        (confirming ? (
          <>
            <button
              type="button"
              disabled={action.busy}
              onClick={() => void action.run({ actor: session.worker?.id ?? '' })}
            >
              {action.busy ? 'Revoking…' : 'Confirm revoke'}
            </button>
            <button type="button" onClick={() => setConfirming(false)}>
              Cancel
            </button>
          </>
        ) : (
          <button type="button" onClick={() => setConfirming(true)}>
            Revoke
          </button>
        ))}
      <ActionNotice error={action.error} done={action.done}>
        Access revoked.
      </ActionNotice>
    </li>
  );
}

function CredentialLabelEditor({ item }: { item: ProjectCredential }) {
  const { session, key } = useWorkspace();
  const client = useQueryClient();
  const [editing, setEditing] = useState(false);
  const [label, setLabel] = useState(item.label ?? '');
  const action = useBrowserAction<{ label: string; actor: string }, unknown>(
    JSON.stringify(['credential-label', item.id]),
    (input, actionKey, signal) =>
      session.api.labelProjectCredential(item.id, input.label, input.actor, actionKey, signal),
    async () => {
      setEditing(false);
      await client.invalidateQueries({ queryKey: [...key, 'project-credentials'] });
    },
  );
  if (!editing)
    return (
      <button type="button" onClick={() => setEditing(true)}>
        {item.label ? 'Rename' : 'Add label'}
      </button>
    );
  return (
    <form
      className="inline-form"
      onSubmit={(event) => {
        event.preventDefault();
        void action.run({ label: label.trim(), actor: session.worker?.id ?? '' });
      }}
    >
      <input aria-label="Label" maxLength={80} value={label} onChange={(event) => setLabel(event.target.value)} />
      <button type="submit" disabled={action.busy}>
        {action.busy ? 'Saving…' : 'Save'}
      </button>
      <button type="button" onClick={() => setEditing(false)}>
        Cancel
      </button>
      <ActionNotice error={action.error} done={action.done}>
        Label saved.
      </ActionNotice>
    </form>
  );
}

function AddCredentialForm() {
  const { session, key } = useWorkspace();
  const client = useQueryClient();
  const [credential, setCredential] = useState('');
  const [write, setWrite] = useState(true);
  const [workers, setWorkers] = useState('');
  const action = useBrowserAction<
    { credential: string; permissions: string[]; workers: string[]; actor: string },
    unknown
  >(
    JSON.stringify(['credential-add']),
    (input, actionKey, signal) =>
      session.api.addProjectCredential(
        input.credential,
        input.permissions,
        input.workers,
        input.actor,
        actionKey,
        signal,
      ),
    async () => {
      setCredential('');
      await client.invalidateQueries({ queryKey: [...key, 'project-credentials'] });
    },
  );
  const workerList = workers
    .split(/[\s,]+/)
    .map((value) => value.trim())
    .filter(Boolean);
  return (
    <form
      onSubmit={(event) => {
        event.preventDefault();
        void action.run({
          credential: credential.trim(),
          permissions: write ? ['read', 'write'] : ['read'],
          workers: workerList,
          actor: session.worker?.id ?? '',
        });
      }}
    >
      <h4>Add an existing login or connector</h4>
      <p>
        Use a credential ID from the Access list of another project you manage. A connector also needs the workers it
        may act as here (worker IDs, or * for all). Its token stays the same.
      </p>
      <label>
        Credential ID <input value={credential} onChange={(event) => setCredential(event.target.value)} />
      </label>
      <label>
        <input type="checkbox" checked={write} onChange={(event) => setWrite(event.target.checked)} /> Can write
      </label>
      <label>
        Connector workers <input value={workers} onChange={(event) => setWorkers(event.target.value)} />
      </label>
      <button type="submit" disabled={action.busy || !credential.trim()}>
        {action.busy ? 'Adding…' : 'Add access'}
      </button>
      <ActionNotice error={action.error} done={action.done}>
        Access added. A browser sign-in sees the project after signing in again.
      </ActionNotice>
    </form>
  );
}

function ProjectLifecyclePanel() {
  const { session, key } = useWorkspace();
  const client = useQueryClient();
  const [confirm, setConfirm] = useState('');
  const project = useQuery({
    queryKey: [...key, 'project-record'],
    queryFn: ({ signal }) => session.api.projectRecord(signalFor(session, signal)),
    staleTime: 0,
  });
  const archive = useBrowserAction<{ archive: boolean; actor: string }, unknown>(
    JSON.stringify(['project-archive']),
    (input, actionKey, signal) => session.api.setProjectArchived(input.archive, input.actor, actionKey, signal),
    async () => {
      await client.invalidateQueries({ queryKey: [...key, 'project-record'] });
    },
  );
  const remove = useBrowserAction<{ handle: string; actor: string }, { snapshot: string }>(
    JSON.stringify(['project-delete']),
    (input, actionKey, signal) => session.api.deleteProject(input.handle, input.actor, actionKey, signal),
    () => undefined,
  );
  const archived = Boolean(project.data?.archived_at);
  return (
    <section className="panel danger-zone" aria-label="Archive or delete this project">
      <h3>Archive or delete</h3>
      <ReadState error={project.error} loading={project.isPending} empty={false}>
        {project.data && !remove.done && (
          <>
            <p>
              {archived
                ? `Archived ${project.data.archived_at}. It is hidden from project lists and read-only until restored.`
                : 'Archiving hides the project and makes it read-only. Everything is kept, including its repository, and it can be restored.'}
            </p>
            <button
              type="button"
              disabled={archive.busy}
              onClick={() => void archive.run({ archive: !archived, actor: session.worker?.id ?? '' })}
            >
              {archive.busy ? 'Saving…' : archived ? 'Restore project' : 'Archive project'}
            </button>
            <ActionNotice error={archive.error} done={archive.done}>
              {archived ? 'Project archived.' : 'Project restored.'}
            </ActionNotice>
            <h4>Delete permanently</h4>
            <p>
              Deletion removes every job, message, note, review and worker in this project and frees its repository. The
              server saves a full database snapshot first. Type <code>{project.data.handle}</code> to confirm.
            </p>
            <input aria-label="Project handle" value={confirm} onChange={(event) => setConfirm(event.target.value)} />
            <button
              type="button"
              className="danger"
              disabled={remove.busy || confirm !== project.data.handle}
              onClick={() => void remove.run({ handle: confirm, actor: session.worker?.id ?? '' })}
            >
              {remove.busy ? 'Deleting…' : 'Delete project'}
            </button>
          </>
        )}
      </ReadState>
      <ActionNotice error={remove.error} done={remove.done}>
        Project deleted. Its snapshot is kept on the server under project-deletions.
      </ActionNotice>
    </section>
  );
}
