import { afterEach, expect, it, vi } from 'vitest';
import { Api } from './api';
import { validRoundProgress } from './review-progress';

const channel = {
  channel: 'hosted',
  configured: true,
  revision: 1,
  epoch: 1,
  closed: false,
  minimum: 0,
  maximum: 5,
  taper: 1,
  used: 0,
  dry: 0,
  tapered: false,
  pending: 3,
};
const absent = {
  ...channel,
  channel: 'cli',
  configured: false,
  revision: 0,
  epoch: 0,
  maximum: 0,
  taper: 0,
  pending: 0,
};
const json = (value: unknown) =>
  new Response(JSON.stringify(value), { headers: { 'content-type': 'application/json' } });
afterEach(() => vi.unstubAllGlobals());

it('accepts conserved execution and adjudication counts and unchanged legacy fields', () => {
  for (const value of [
    channel,
    { ...channel, pending_execution: 2, pending_adjudication: 1 },
    { ...channel, pending_execution: 0, pending_adjudication: 3 },
    { ...absent, pending_execution: 0, pending_adjudication: 0 },
  ])
    expect(validRoundProgress(value, value.channel)).toBe(true);
  for (const fields of [
    { pending_execution: 3 },
    { pending_adjudication: 3 },
    { pending_execution: 1, pending_adjudication: 1 },
    { pending_execution: 3, pending_adjudication: 1 },
    { pending_execution: -1, pending_adjudication: 4 },
    { pending_execution: 1.5, pending_adjudication: 1.5 },
    { pending_execution: null, pending_adjudication: 3 },
    { pending_execution: '0', pending_adjudication: 3 },
    { pending_execution: Number.MAX_SAFE_INTEGER + 1, pending_adjudication: 0 },
  ])
    expect(validRoundProgress({ ...channel, ...fields }, 'hosted')).toBe(false);
});

it('requests the staged view once and accepts mixed staged and legacy channel fixtures', async () => {
  vi.stubGlobal('location', { origin: 'https://service.example' });
  const api = new Api('private-test-token', 'project_one');
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL) =>
      String(input).endsWith('/instance')
        ? json({ instance_id: 'instance_one' })
        : json({ id: 'project_one', name: 'Project', github_repository_id: 1, repository: 'owner/repository' }),
    ),
  );
  await api.connect();
  const result = {
    project_id: 'project_one',
    evaluated_at: '2026-10-25T00:00:00Z',
    items: [{ pull_number: 31, channels: [{ ...channel, pending_execution: 2, pending_adjudication: 1 }, absent] }],
  };
  const fetch = vi.fn(async (_input: RequestInfo | URL) => json(result));
  vi.stubGlobal('fetch', fetch);
  try {
    expect(await api.reviewProgress([31])).toEqual(result);
    expect(fetch).toHaveBeenCalledTimes(1);
    expect(String(fetch.mock.calls[0][0])).toBe(
      'https://service.example/api/v1/projects/project_one/reviews/rounds/progress?pull_numbers=31&view=stages&include_activity_evidence=true&include_source_retry=true&include_reply_wait=true&include_queued_since=true&include_deployment_draining=true',
    );
  } finally {
    api.close();
  }
});

it('validates exact cancelled-wait identity only with explicit staged progress', () => {
  const cancelled_wait = {
    baseline_attempt_id: `review_attempt_${'a'.repeat(32)}`,
    head_sha: 'b'.repeat(40),
    cancelled_at: '2026-11-01T00:01:00Z',
  };
  const staged = { ...channel, pending_execution: 2, pending_adjudication: 1 };
  for (const channel of ['hosted', 'cli'])
    expect(validRoundProgress({ ...staged, channel, cancelled_wait }, channel)).toBe(true);
  expect(validRoundProgress({ ...channel, cancelled_wait }, 'hosted')).toBe(false);
  for (const value of [
    null,
    [],
    {},
    { ...cancelled_wait, baseline_attempt_id: 'attempt' },
    { ...cancelled_wait, baseline_attempt_id: `review_operation_${'a'.repeat(32)}` },
    { ...cancelled_wait, head_sha: '' },
    { ...cancelled_wait, head_sha: 'b'.repeat(41) },
    { ...cancelled_wait, cancelled_at: '' },
    { ...cancelled_wait, cancelled_at: 'invalid' },
    { ...cancelled_wait, cancelled_at: 42 },
  ]) {
    expect(validRoundProgress({ ...staged, cancelled_wait: value }, 'hosted')).toBe(false);
  }
});
