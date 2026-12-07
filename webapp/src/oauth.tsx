import { useCallback, useEffect, useState } from 'react';
import type { FormEvent, ReactNode } from 'react';
import flameEmber from './flame-ember.svg?no-inline';
import './oauth.css';
import { RelativeTime } from './relative-time';

// These pages use only the browser-wide sign-in cookie: no tab selector, no
// credential and no project binding. The service rechecks management access.

type Worker = { id: string; name: string };
type ConsentProject = { id: string; handle: string; name: string; workers: Worker[] };
type ConsentView = {
  client_name: string;
  redirect_host: string;
  projects?: ConsentProject[];
  error_redirect?: string;
};
type ConnectedApp = {
  id: string;
  client_name: string;
  redirect_host: string;
  created_at: string;
  last_used_at: string;
  can_disconnect: boolean;
  projects: {
    project_id: string;
    handle: string;
    name: string;
    all_workers: boolean;
    worker_ids: string[];
    worker_names: string[];
    available_workers?: Worker[];
    access: 'read' | 'write';
  }[];
};
type Choice = { selected: boolean; all: boolean; workers: string[]; access: 'read' | 'write' };

class PageError extends Error {
  constructor(
    message: string,
    readonly status: number,
  ) {
    super(message);
  }
}

async function call<T>(path: string, init?: RequestInit): Promise<T> {
  let response: Response;
  try {
    response = await fetch(path, {
      ...init,
      headers: { Accept: 'application/json', ...(init?.body ? { 'Content-Type': 'application/json' } : {}) },
      credentials: 'same-origin',
      cache: 'no-store',
      redirect: 'error',
    });
  } catch {
    throw new PageError('FireController could not be reached. Check your connection and try again.', 0);
  }
  const text = await response.text();
  let body: unknown;
  try {
    body = text ? JSON.parse(text) : {};
  } catch {
    throw new PageError('FireController returned an unreadable response.', response.status);
  }
  if (!response.ok) {
    const message =
      typeof body === 'object' && body !== null && 'error' in body
        ? String((body as { error: { message?: unknown } }).error?.message ?? '')
        : '';
    throw new PageError(message || 'The request was refused.', response.status);
  }
  return body as T;
}

// Only follow a redirect the service built for this request: an absolute URL
// that is not this origin's API and not a script URL.
function follow(target: unknown) {
  if (typeof target !== 'string') throw new PageError('FireController returned no return address.', 500);
  const url = new URL(target);
  if (['javascript:', 'data:', 'vbscript:', 'blob:', 'file:'].includes(url.protocol))
    throw new PageError('FireController returned an unsafe return address.', 500);
  window.location.assign(url.toString());
}

function Shell({ children }: { children: ReactNode }) {
  return (
    <>
      <header className="mast">
        <div className="mast-inner">
          <a className="brand" href="/">
            <img className="flame" src={flameEmber} alt="" aria-hidden="true" />
            <span className="mast-name">FireController</span>
          </a>
        </div>
      </header>
      <main className="project-signin oauth-page">{children}</main>
    </>
  );
}

function SignInFirst({ retry }: { retry(): void }) {
  return (
    <section className="connect-card">
      <h2>Sign in first</h2>
      <p className="muted">
        Sign in to FireController in this browser, then come back to this tab and try again. Your sign-in is shared by
        every tab.
      </p>
      <p>
        <a className="oauth-button-link" href="/" target="_blank" rel="noopener">
          Open sign-in
        </a>{' '}
        <button type="button" className="primary" onClick={retry}>
          Try again
        </button>
      </p>
    </section>
  );
}

export function OAuthConsent() {
  const [view, setView] = useState<ConsentView>();
  const [failure, setFailure] = useState<PageError>();
  const [choices, setChoices] = useState<Record<string, Choice>>({});
  const [busy, setBusy] = useState(false);
  const [attempt, setAttempt] = useState(0);
  const query = window.location.search.replace(/^\?/u, '');

  useEffect(() => {
    let live = true;
    setFailure(undefined);
    call<ConsentView>(`/api/v1/oauth/authorization?${query}`)
      .then((value) => {
        if (!live) return;
        if (value.error_redirect) {
          follow(value.error_redirect);
          return;
        }
        setView(value);
        const initial: Record<string, Choice> = {};
        for (const project of value.projects ?? [])
          initial[project.id] = {
            selected: (value.projects ?? []).length === 1,
            all: false,
            workers: project.workers.length === 1 ? [project.workers[0].id] : [],
            access: 'write',
          };
        setChoices(initial);
      })
      .catch((error: PageError) => live && setFailure(error));
    return () => {
      live = false;
    };
  }, [query, attempt]);

  const update = (id: string, change: Partial<Choice>) =>
    setChoices((previous) => ({ ...previous, [id]: { ...previous[id], ...change } }));
  const selected = Object.entries(choices).filter(([, choice]) => choice.selected);
  const ready = selected.length > 0 && selected.every(([, choice]) => choice.all || choice.workers.length > 0);

  async function decide(decision: 'approve' | 'deny', event?: FormEvent) {
    event?.preventDefault();
    if (busy || (decision === 'approve' && !ready)) return;
    setBusy(true);
    setFailure(undefined);
    try {
      const result = await call<{ redirect_to: string }>('/api/v1/oauth/authorization', {
        method: 'POST',
        body: JSON.stringify({
          request: query,
          decision,
          projects:
            decision === 'approve'
              ? selected.map(([id, choice]) => ({
                  project_id: id,
                  // The service stores one worker per project plus the rest;
                  // which one comes first carries no meaning.
                  worker_id: choice.all ? '*' : choice.workers[0],
                  additional_worker_ids: choice.all ? [] : choice.workers.slice(1),
                  access: choice.access,
                }))
              : [],
        }),
      });
      follow(result.redirect_to);
    } catch (error) {
      setFailure(error as PageError);
      setBusy(false);
    }
  }

  if (failure?.status === 401) return <Shell>{<SignInFirst retry={() => setAttempt((n) => n + 1)} />}</Shell>;
  return (
    <Shell>
      <section className="connect-card" aria-busy={!view && !failure}>
        {!view ? (
          failure ? (
            <>
              <h2>This connection cannot continue</h2>
              <div className="notice" role="alert">
                {failure.message}
              </div>
            </>
          ) : (
            <p className="muted">Checking the request…</p>
          )
        ) : (
          <form onSubmit={(event) => void decide('approve', event)}>
            <p className="eyebrow">Connect an app</p>
            <h2>{view.client_name} wants to connect</h2>
            <p className="muted">
              After you decide, you return to <strong>{view.redirect_host}</strong>. Only approve apps you started
              connecting yourself.
            </p>
            {failure && (
              <div className="notice" role="alert">
                {failure.message}
              </div>
            )}
            {(view.projects ?? []).length === 0 ? (
              <div className="notice">
                Your sign-in does not manage any project, so it cannot approve a connection. Sign in with a credential
                that manages the project.
              </div>
            ) : (
              <fieldset className="oauth-projects" disabled={busy}>
                <legend>Projects this app may use</legend>
                {(view.projects ?? []).map((project) => {
                  const choice = choices[project.id];
                  if (!choice) return null;
                  return (
                    <div className="oauth-project" key={project.id}>
                      <label className="checkbox-label oauth-project-name">
                        <input
                          type="checkbox"
                          checked={choice.selected}
                          onChange={(event) => update(project.id, { selected: event.target.checked })}
                        />
                        <span>
                          <strong>{project.name}</strong> <small className="muted">{project.handle}</small>
                        </span>
                      </label>
                      <div className="oauth-project-options">
                        <WorkerPicker
                          workers={project.workers}
                          all={choice.all}
                          chosen={choice.workers}
                          disabled={!choice.selected}
                          onChange={(all, workers) => update(project.id, { all, workers })}
                        />
                        <label>
                          Access
                          <select
                            value={choice.access}
                            disabled={!choice.selected}
                            onChange={(event) => update(project.id, { access: event.target.value as Choice['access'] })}
                          >
                            <option value="write">Read and write</option>
                            <option value="read">Read only</option>
                          </select>
                        </label>
                      </div>
                    </div>
                  );
                })}
              </fieldset>
            )}
            <p className="oauth-actions">
              <button type="submit" className="primary" disabled={busy || !ready}>
                Approve
              </button>
              <button type="button" disabled={busy} onClick={() => void decide('deny')}>
                Deny
              </button>
            </p>
            <p className="field-note">
              You can disconnect this app later from <a href="/oauth/apps">Connected apps</a>.
            </p>
          </form>
        )}
      </section>
    </Shell>
  );
}

// One "Acts as" choice: every worker including later ones, or a tick list.
// With several, each chat names its worker on every call.
function WorkerPicker({
  workers,
  all,
  chosen,
  disabled,
  onChange,
}: {
  workers: Worker[];
  all: boolean;
  chosen: string[];
  disabled?: boolean;
  onChange: (all: boolean, workers: string[]) => void;
}) {
  return (
    <fieldset className="oauth-workers" disabled={disabled}>
      <legend>Acts as</legend>
      <label className="oauth-check oauth-all">
        <input type="checkbox" checked={all} onChange={(event) => onChange(event.target.checked, chosen)} />
        <span>All workers, including new ones</span>
      </label>
      <div className="oauth-worker-grid" aria-disabled={all}>
        {workers.map((worker) => (
          <label className="oauth-check" key={worker.id}>
            <input
              type="checkbox"
              disabled={all}
              checked={all || chosen.includes(worker.id)}
              onChange={(event) =>
                onChange(false, event.target.checked ? [...chosen, worker.id] : chosen.filter((id) => id !== worker.id))
              }
            />
            <span>{worker.name}</span>
          </label>
        ))}
      </div>
      {(all || chosen.length > 1) && (
        <small className="muted oauth-workers-note">
          Each chat then says which of these workers it is on every call.
        </small>
      )}
    </fieldset>
  );
}

function when(value: string): string {
  const time = Date.parse(value);
  return Number.isFinite(time)
    ? new Date(time).toLocaleString(undefined, { day: 'numeric', month: 'short', hour: 'numeric', minute: '2-digit' })
    : 'unknown';
}

type AppProject = ConnectedApp['projects'][number];

function AppProjectWorkers({
  app,
  project,
  onChanged,
  onFailure,
}: {
  app: ConnectedApp;
  project: AppProject;
  onChanged: () => void;
  onFailure: (error: PageError) => void;
}) {
  const [editing, setEditing] = useState(false);
  const [all, setAll] = useState(project.all_workers);
  const [chosen, setChosen] = useState(project.worker_ids);
  const [busy, setBusy] = useState(false);
  const names = project.all_workers ? 'All workers, including new ones' : [...project.worker_names].sort().join(', ');
  async function save() {
    setBusy(true);
    try {
      await call(
        `/api/v1/oauth/apps/${encodeURIComponent(app.id)}/projects/${encodeURIComponent(project.project_id)}/workers`,
        { method: 'PUT', body: JSON.stringify({ all, worker_ids: all ? [] : chosen }) },
      );
      setEditing(false);
      onChanged();
    } catch (error) {
      onFailure(error as PageError);
    } finally {
      setBusy(false);
    }
  }
  return (
    <>
      <tr>
        <th scope="row">{project.name}</th>
        <td data-label="Acts as">{names}</td>
        <td data-label="Access">{project.access === 'write' ? 'Read and write' : 'Read only'}</td>
        <td>
          {project.available_workers && !editing && (
            <button type="button" className="link-button" onClick={() => setEditing(true)}>
              Change workers
            </button>
          )}
        </td>
      </tr>
      {editing && project.available_workers && (
        <tr className="oauth-grant-edit">
          <td colSpan={4}>
            <div className="oauth-app-edit">
              <WorkerPicker
                workers={project.available_workers}
                all={all}
                chosen={chosen}
                disabled={busy}
                onChange={(nextAll, nextWorkers) => {
                  setAll(nextAll);
                  setChosen(nextWorkers);
                }}
              />
              <button type="button" disabled={busy || (!all && chosen.length === 0)} onClick={() => void save()}>
                {busy ? 'Saving…' : 'Save'}
              </button>{' '}
              <button
                type="button"
                disabled={busy}
                onClick={() => {
                  setEditing(false);
                  setAll(project.all_workers);
                  setChosen(project.worker_ids);
                }}
              >
                Cancel
              </button>
            </div>
          </td>
        </tr>
      )}
    </>
  );
}

export function ConnectedApps() {
  const [apps, setApps] = useState<ConnectedApp[]>();
  const [failure, setFailure] = useState<PageError>();
  const [busy, setBusy] = useState('');
  const load = useCallback(() => {
    setFailure(undefined);
    call<{ apps: ConnectedApp[] }>('/api/v1/oauth/apps')
      .then((value) => setApps(value.apps))
      .catch((error: PageError) => setFailure(error));
  }, []);
  useEffect(load, [load]);

  async function disconnect(app: ConnectedApp) {
    if (!window.confirm(`Disconnect ${app.client_name}? It loses access immediately.`)) return;
    setBusy(app.id);
    try {
      await call(`/api/v1/oauth/apps/${encodeURIComponent(app.id)}`, { method: 'DELETE' });
      setApps((previous) => previous?.filter((entry) => entry.id !== app.id));
    } catch (error) {
      setFailure(error as PageError);
    } finally {
      setBusy('');
    }
  }

  if (failure?.status === 401) return <Shell>{<SignInFirst retry={load} />}</Shell>;
  return (
    <Shell>
      <section className="connect-card oauth-apps">
        <p className="eyebrow">Your sign-in</p>
        <h2>Connected apps</h2>
        <p className="muted">
          Apps you approved through FireController sign-in, for the projects you manage. Tokens you set up by hand are
          not listed here.
        </p>
        {failure && (
          <div className="notice" role="alert">
            {failure.message}
          </div>
        )}
        {!apps ? (
          !failure && <p className="muted">Loading…</p>
        ) : apps.length === 0 ? (
          <p className="muted">No apps are connected.</p>
        ) : (
          <ul className="oauth-app-list">
            {apps.map((app) => (
              <li key={app.id}>
                <div className="oauth-app-head">
                  <span>
                    <strong>{app.client_name}</strong> <small className="muted">returns to {app.redirect_host}</small>
                  </span>
                  {app.can_disconnect ? (
                    <button type="button" disabled={busy !== ''} onClick={() => void disconnect(app)}>
                      {busy === app.id ? 'Disconnecting…' : 'Disconnect'}
                    </button>
                  ) : (
                    <small className="muted">Covers a project you do not manage</small>
                  )}
                </div>
                <table className="oauth-grant-table">
                  <thead>
                    <tr>
                      <th scope="col">Project</th>
                      <th scope="col">Acts as</th>
                      <th scope="col">Access</th>
                      <th scope="col">
                        <span className="visually-hidden">Actions</span>
                      </th>
                    </tr>
                  </thead>
                  <tbody>
                    {app.projects.map((project) => (
                      <AppProjectWorkers
                        key={project.project_id}
                        app={app}
                        project={project}
                        onChanged={load}
                        onFailure={setFailure}
                      />
                    ))}
                  </tbody>
                </table>
                <p className="oauth-app-times">
                  <small className="muted" title={when(app.created_at)}>
                    Approved <RelativeTime value={app.created_at} />
                  </small>
                  <small className="muted" title={when(app.last_used_at)}>
                    Last refreshed <RelativeTime value={app.last_used_at} />
                  </small>
                </p>
              </li>
            ))}
          </ul>
        )}
      </section>
    </Shell>
  );
}
