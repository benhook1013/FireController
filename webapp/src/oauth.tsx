import { useCallback, useEffect, useState } from 'react';
import type { FormEvent, ReactNode } from 'react';
import flameEmber from './flame-ember.svg?no-inline';
import './oauth.css';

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
    worker_name: string;
    additional_worker_names?: string[];
    access: 'read' | 'write';
  }[];
};
type Choice = { selected: boolean; worker: string; also: string[]; access: 'read' | 'write' };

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
            worker: project.workers.length === 1 ? project.workers[0].id : '',
            also: [],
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
  const ready = selected.length > 0 && selected.every(([, choice]) => choice.worker !== '');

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
                  worker_id: choice.worker,
                  additional_worker_ids: choice.also.filter((worker) => worker !== choice.worker),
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
                        <label>
                          Acts as
                          <select
                            value={choice.worker}
                            disabled={!choice.selected}
                            onChange={(event) => update(project.id, { worker: event.target.value })}
                          >
                            <option value="">Choose a worker</option>
                            {project.workers.map((worker) => (
                              <option key={worker.id} value={worker.id}>
                                {worker.name}
                              </option>
                            ))}
                          </select>
                        </label>
                        {project.workers.length > 1 && choice.worker !== '' && (
                          <fieldset className="oauth-also" disabled={!choice.selected}>
                            <legend>Can also act as</legend>
                            {project.workers
                              .filter((worker) => worker.id !== choice.worker)
                              .map((worker) => (
                                <label className="checkbox-label" key={worker.id}>
                                  <input
                                    type="checkbox"
                                    checked={choice.also.includes(worker.id)}
                                    onChange={(event) =>
                                      update(project.id, {
                                        also: event.target.checked
                                          ? [...choice.also, worker.id]
                                          : choice.also.filter((id) => id !== worker.id),
                                      })
                                    }
                                  />
                                  <span>{worker.name}</span>
                                </label>
                              ))}
                            <small className="muted">
                              Each chat then says which of these workers it is on every call.
                            </small>
                          </fieldset>
                        )}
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

function when(value: string): string {
  const time = Date.parse(value);
  return Number.isFinite(time)
    ? new Date(time).toLocaleString(undefined, { day: 'numeric', month: 'short', hour: 'numeric', minute: '2-digit' })
    : 'unknown';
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
                <div>
                  <strong>{app.client_name}</strong> <small className="muted">returns to {app.redirect_host}</small>
                  <ul>
                    {app.projects.map((project) => (
                      <li key={project.project_id}>
                        {project.name} as {project.worker_name}
                        {(project.additional_worker_names ?? []).length > 0 &&
                          ` (also ${(project.additional_worker_names ?? []).join(', ')})`}{' '}
                        · {project.access === 'write' ? 'read and write' : 'read only'}
                      </li>
                    ))}
                  </ul>
                  <small className="muted">
                    Approved {when(app.created_at)} · last refreshed {when(app.last_used_at)}
                  </small>
                </div>
                {app.can_disconnect ? (
                  <button type="button" disabled={busy !== ''} onClick={() => void disconnect(app)}>
                    {busy === app.id ? 'Disconnecting…' : 'Disconnect'}
                  </button>
                ) : (
                  <small className="muted">Covers a project you do not manage</small>
                )}
              </li>
            ))}
          </ul>
        )}
      </section>
    </Shell>
  );
}
