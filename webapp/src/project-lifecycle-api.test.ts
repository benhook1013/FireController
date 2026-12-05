import { afterEach, describe, expect, it, vi } from 'vitest';
import { Api, ApiError } from './api';
import { terminalBrowserSession } from './browser-session';

const project = { id: 'project_one', name: 'One', github_repository_id: 1, repository: 'owner/repo' };
const clients: Api[] = [];
const json = (value: unknown, status = 200) =>
  new Response(JSON.stringify(value), { status, headers: { 'content-type': 'application/json' } });
async function connected() {
  vi.stubGlobal('location', { origin: 'https://service.example' });
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) =>
      String(input).endsWith('/instance')
        ? json({ instance_id: 'instance_one' })
        : String(input).endsWith('/browser-session')
          ? json({
              session_id: JSON.parse(String(init?.body)).session_id,
              instance_id: 'instance_one',
              project_id: project.id,
              expires_at: '2099-01-01T00:00:00Z',
              allow_writes: true,
              can_edit_presentation: true,
            })
          : json(project),
    ),
  );
  const api = new Api('PRIVATE_CREDENTIAL', project.id);
  clients.push(api);
  await api.connect();
  await api.startBrowserSession();
  return api;
}
afterEach(() => {
  clients.splice(0).forEach((api) => api.close());
  vi.unstubAllGlobals();
});

describe('project lifecycle panels', () => {
  it('never turns a refused panel read or action into a lost session', async () => {
    const api = await connected();
    const refusal = json({ error: { code: 'forbidden', message: 'No.' }, request_id: 'request_one' }, 403);
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => refusal.clone()),
    );
    for (const call of [
      () => api.projectCredentials(),
      () => api.setProjectArchived(true, '', 'archive-key'),
      () => api.createWorker('Helper', '', 'create-key'),
    ]) {
      const error = await call().then(
        () => undefined,
        (failure: unknown) => failure,
      );
      expect(error).toBeInstanceOf(ApiError);
      expect((error as ApiError).code).toBe('not_permitted');
      expect(terminalBrowserSession(error as ApiError)).toBe(false);
    }
  });
});
