import { afterEach, describe, expect, it, vi } from 'vitest';
import { renderToStaticMarkup } from 'react-dom/server';
import { QueryClient, QueryObserver } from '@tanstack/react-query';
import { Api } from './api';
import { decodePresentationDraft, presentationDraft } from './project-settings';
import { validPresentation, applyPresentationRoot, heading, presentationDefaults, validMetadataPage, validPresentationSnapshot, validPresentationConfig } from './presentation';
import { PresentationContext, useProjectHeading } from './presentation-context';
import { isCurrentProjectView, refreshProjectMetadata } from './project-metadata';
import type { Presentation, PresentationSnapshot, ProjectMetadataPage } from './types';

const project = { id: 'project_one', name: 'Project one', github_repository_id: 1, repository: 'owner/repo' };
const presentation: Presentation = { project_id: project.id, revision: 0, name: project.name, brand_name: 'FireController', tagline: 'Project workspace', headings: {}, theme: {}, updated_at: '' };
const snapshot: PresentationSnapshot = { presentation, event_cursor: 'snapshot_cursor' };
const json = (value: unknown, status = 200) => new Response(JSON.stringify(value), { status, headers: { 'content-type': 'application/json' } });
const flush = async () => { for (let i = 0; i < 60; i++) await Promise.resolve(); };
afterEach(() => { vi.unstubAllGlobals(); vi.restoreAllMocks(); vi.useRealTimers(); });

describe('project appearance and metadata boundary', () => {
  it('accepts explicit merged defaults without changing real focus or text requirements', () => {
    const config = {
      name: 'Project',
      brand_name: 'FireController',
      tagline: 'Project workspace',
      headings: {},
    };
    const palette = presentationDefaults.theme;
    for (const [background, text] of [
      ['merged_background', 'merged_text'],
      ['merged_rail', 'merged_rail_text'],
    ] as const) {
      expect(validPresentationConfig({ ...config, theme: { [background]: palette[background] } })).toBe(true);
      expect(
        validPresentationConfig({ ...config, theme: { [background]: palette[background], [text]: palette[text] } }),
      ).toBe(true);
      expect(validPresentationConfig({ ...config, theme: { [background]: palette.focus, [text]: '#000000' } })).toBe(
        true,
      );
      expect(
        validPresentationConfig({
          ...config,
          theme: { [background]: palette[background], [text]: palette[background] },
        }),
      ).toBe(false);
    }
    expect(validPresentationConfig({ ...config, theme: { canvas_background: palette.canvas_background } })).toBe(
      false,
    );
  });

  it('validates editable configuration without fabricated state identity or timestamps', () => {
    const config = { name: 'Project title', brand_name: 'Project brand', tagline: 'Project tagline', headings: { jobs: 'Current work' }, theme: { accent_text: '#fffffe' } };
    expect(validPresentationConfig(config)).toBe(true);
    expect(validPresentationConfig({ ...config, project_id: project.id })).toBe(false);
    expect(validPresentationConfig({ ...config, revision: 1, updated_at: '2026-10-17T12:00:00Z' })).toBe(false);
    expect(validPresentationConfig({ ...config, theme: { surface_text: '#f7f6f3' } })).toBe(false);
    expect(validPresentationConfig({ ...config, headings: { jobs: 'Untrusted\nheading' } })).toBe(false);
  });
  it('reads optional presentation fields in current and historical responses', async () => {
    vi.stubGlobal('location', { origin: 'https://service.example' });
    const updated = { ...presentation, revision: 1, updated_at: '2026-10-16T01:00:00Z', review_groups: [{ title: 'Checkpoint', pull_numbers: [135] }], worker_order: ['worker_one'], suggested_max_pr_files: 75 };
    const revision = { revision: 1, actor_id: 'principal_one', created_at: updated.updated_at, state: updated };
    vi.stubGlobal('fetch', vi.fn()
      .mockResolvedValueOnce(json({ instance_id: 'instance_one' }))
      .mockResolvedValueOnce(json(project))
      .mockResolvedValueOnce(json({ presentation: updated, event_cursor: 'current_cursor' }))
      .mockResolvedValueOnce(json(revision)));
    const api = new Api('private-test-token', project.id);
    try {
      await api.connect();
      expect((await api.presentation()).presentation).toEqual(updated);
      expect(await api.presentationRevision(1)).toEqual(revision);
    } finally { api.close(); }
  });

  it('keeps non-appearance settings in a full replacement and its exact retry', () => {
    const retained = { review_groups: [{ title: 'Checkpoint', pull_numbers: [135] }], worker_order: ['worker_one'], suggested_max_pr_files: 75 };
    const initial = { ...presentation, ...retained };
    const drafted = presentationDraft(initial);
    initial.worker_order.push('worker_two');
    initial.review_groups[0].pull_numbers.push(999);
    const updated = decodePresentationDraft({ ...drafted, tagline: 'New appearance' });
    expect(updated).toMatchObject({ review_groups: [{ title: 'Checkpoint', pull_numbers: [135] }], worker_order: ['worker_one'], suggested_max_pr_files: 75, tagline: 'New appearance' });
    expect(decodePresentationDraft(presentationDraft(updated))).toEqual(updated);
    expect(decodePresentationDraft(presentationDraft(presentation))).not.toHaveProperty('worker_order');
  });

  it('counts optional zero values as omitted in the canonical Go config budget', () => {
    const config = {
      name: 'Project title', brand_name: 'Project brand', tagline: 'Project tagline',
      headings: { jobs: '&'.repeat(240), workers: '<'.repeat(240), notes: '>'.repeat(240) },
      theme: {}, worker_order: Array.from({length: 100}, (_, i) => `worker_${i}_`),
    };
    const canonicalSize = () => JSON.stringify(config).replace(/[<>&]/gu, '123456').length;
    for (let i = 0; i < config.worker_order.length; i++) {
      const id = config.worker_order[i];
      config.worker_order[i] += 'a'.repeat(Math.min(128 - id.length, (16 << 10) - canonicalSize()));
    }
    expect(canonicalSize()).toBe(16 << 10);
    expect(validPresentationConfig(config)).toBe(true);
    expect(validPresentationConfig({ ...config, review_groups: [], suggested_max_pr_files: 0 })).toBe(true);
    const last = config.worker_order.length - 1;
    expect(config.worker_order[last].length).toBeLessThan(128);
    config.worker_order[last] += 'a';
    expect(canonicalSize()).toBe((16 << 10) + 1);
    expect(validPresentationConfig(config)).toBe(false);
  });
  it('keeps every original fallback color/layout byte and covers the shared token vocabulary', async () => {
    const fs = await vi.importActual<{ readFileSync(path: URL, encoding: 'utf8'): string }>('node:fs');
    const styles = fs.readFileSync(new URL('./styles.css', import.meta.url), 'utf8');
    const base = styles.split('\n/* Bounded presentation text. */')[0];
    const original = base.replace(/var\(--fc-[a-z_]+,([^()]+)\)/gu, '$1');
    const hash = await crypto.subtle.digest('SHA-256', new TextEncoder().encode(original));
    expect(Array.from(new Uint8Array(hash), byte => byte.toString(16).padStart(2, '0')).join('')).toBe('723a8ad8312d157a0b357cde763b1d16e9b59f477b4ea51c97a3327700e4f54f');
    const tokens = new Set(Array.from(styles.matchAll(/--fc-([a-z_]+)/gu), match => match[1]));
    expect([...tokens].sort()).toEqual(Object.keys(presentationDefaults.theme).sort());
    // Decorative shadows may stay literal. All informative declarations use
    // bounded roles, including colors added by stored-review views.
    for (const declaration of base.matchAll(/([a-z-]+):([^;{}]+)/gu)) {
      if (declaration[1] === 'box-shadow' && !declaration[2].includes('inset')) continue;
      const unbound = declaration[2].replace(/var\(--fc-[a-z_]+,[^()]+\)/gu, '');
      expect(unbound, declaration[0]).not.toMatch(/#[0-9a-f]{3,8}\b|\bwhite\b/iu);
    }
  });

  it('validates implicit defaults and rejects malformed configuration and metadata shapes', () => {
    expect(validPresentationSnapshot(snapshot, project.id)).toBe(true);
    const implicit = { ...presentation, worker_order: [], review_groups: [], suggested_max_pr_files: 0 };
    expect(validPresentationSnapshot({ ...snapshot, presentation: implicit }, project.id)).toBe(true);
    for (const override of [
      { worker_order: ['worker_one'] },
      { review_groups: [{ title: 'Open work', pull_numbers: [42] }] },
      { suggested_max_pr_files: 80 },
    ]) {
      expect(validPresentationSnapshot({ ...snapshot, presentation: { ...implicit, ...override } }, project.id)).toBe(false);
    }
    const changed = { ...presentation, revision: 1, updated_at: '2026-10-16T01:00:00.000000000Z', theme: { surface_text: '#000000' }, headings: { jobs: '<literal>' } };
    expect(validPresentationSnapshot({ presentation: changed, event_cursor: 'new_cursor' }, project.id)).toBe(true);
    for (const value of [
      { ...presentation, revision: null }, { ...presentation, revision: 1.1 }, { ...presentation, revision: 1, updated_at: '' },
      { ...changed, updated_at: '2026-02-30T01:00:00Z' }, { ...changed, updated_at: '0001-01-01T00:00:00Z' },
      { ...presentation, project_id: 'foreign' }, { ...presentation, theme: null }, { ...changed, theme: { extra: '#ffffff' } },
      { ...changed, theme: { surface_text: 'red' } }, { ...changed, theme: { surface_text: '#FFFFFF' } }, { ...changed, theme: { surface_text: '#f7f6f3' } },
      { ...changed, theme: { surface_text: 'url(https://example.test)' } }, { ...changed, headings: { jobs: null } },
      { ...changed, theme: { accent_soft_background: '#000000' } },
      { ...changed, headings: { jobs: 'x\n' } }, { ...changed, headings: { unowned: 'title' } }, { ...changed, brand_name: '' },
      { ...presentation, updated_at: changed.updated_at }, { ...presentation, headings: { jobs: 'override at zero' } },
    ]) expect(validPresentationSnapshot({ presentation: value, event_cursor: 'cursor' }, project.id), JSON.stringify(value)).toBe(false);
    const page: ProjectMetadataPage = { items: [{ event_type: 'map.entry_updated', resource_id: 'entry_one', revision: 2, event_cursor: 'event_cursor' }], event_cursor: 'event_cursor', has_more: true };
    expect(validMetadataPage(page, 25, project.id)).toBe(true);
    for (const value of [{ ...page, cursor: 'message_cursor' }, { ...page, event_cursor: null }, { ...page, items: null }, { ...page, has_more: true, items: [] }, { ...page, event_cursor: 'wrong_last' }, { ...page, items: [...page.items, ...page.items] }, { ...page, items: [{ ...page.items[0], event_type: 'message.sent' }] }, { ...page, items: [{ ...page.items[0], revision: Number.MAX_SAFE_INTEGER + 1 }] }, { ...page, items: [{ ...page.items[0], body: 'not metadata' }] }]) expect(validMetadataPage(value, 25, project.id)).toBe(false);
  });

  it('preserves bounded well-formed retained names only at implicit revision zero', () => {
    const retainedNames = ['  Retained\tname\n\u0000\u0085  ', ' \t\n ', ' \t' + '🔥'.repeat(49) + '\n '];
    expect(new TextEncoder().encode(retainedNames[2]).length).toBe(200);
    for (const name of retainedNames) {
      expect(validPresentationSnapshot({ presentation: { ...presentation, name }, event_cursor: 'retained_cursor' }, project.id)).toBe(true);
      expect(validPresentationSnapshot({ presentation: { ...presentation, name, revision: 1, updated_at: '2026-10-16T01:00:00Z' }, event_cursor: 'configured_cursor' }, project.id)).toBe(false);
    }
    // A canonical astral name is valid at both revisions; the limit is UTF-8
    // bytes, and valid pairs must not be mistaken for lone surrogates.
    for (const revision of [0, 1]) {
      const state = { ...presentation, revision, updated_at: revision ? '2026-10-16T01:00:00Z' : '' };
      expect(validPresentationSnapshot({ presentation: { ...state, name: '🔥'.repeat(50) }, event_cursor: 'cursor' }, project.id)).toBe(true);
      for (const name of ['', null, '🔥'.repeat(50) + 'a', '\ud800', '\udfff', 'retained\ud800name']) {
        expect(validPresentationSnapshot({ presentation: { ...state, name }, event_cursor: 'cursor' }, project.id)).toBe(false);
      }
    }
    for (const change of [
      { project_id: 'foreign' }, { brand_name: 'Different' }, { tagline: 'Different' }, { headings: null }, { theme: null },
      { headings: { jobs: 'Different' } }, { theme: { surface_text: '#000000' } }, { updated_at: '2026-10-16T01:00:00Z' },
    ]) expect(validPresentationSnapshot({ presentation: { ...presentation, name: retainedNames[0], ...change }, event_cursor: 'cursor' }, project.id)).toBe(false);
  });

  it('reads an exact retained snapshot through Api.presentation without rewriting text or issuing mutations', async () => {
    vi.stubGlobal('location', { origin: 'https://service.example' });
    const name = ' \tRetained\n<img src=x>\u0000 ';
    const retained = { presentation: { ...presentation, name }, event_cursor: 'retained_cursor' };
    const requests: { method: string; url: string }[] = [];
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input); requests.push({ method: init?.method ?? 'GET', url });
      if (url.endsWith('/instance')) return json({ instance_id: 'instance_one' });
      if (url.endsWith('/project_one')) return json(project);
      return json(retained);
    }));
    const api = new Api('private-test-token', project.id);
    try {
      await api.connect();
      const result = await api.presentation();
      expect(result).toEqual(retained); expect(result.presentation.name).toBe(name);
      expect(requests).toEqual([
        { method: 'GET', url: 'https://service.example/api/v1/instance' },
        { method: 'GET', url: 'https://service.example/api/v1/projects/project_one' },
        { method: 'GET', url: 'https://service.example/api/v1/projects/project_one/presentation' },
      ]);
      const doc = { title: '' };
      applyPresentationRoot({ style: { removeProperty: () => '', setProperty: () => {} } } as unknown as HTMLElement, doc, result.presentation);
      expect(doc.title).toBe(name + ' · FireController');
      const html = renderToStaticMarkup(<h1>{result.presentation.name}</h1>);
      expect(html).toContain('&lt;img src=x&gt;'); expect(html).not.toContain('<img');
    } finally { api.close(); }
  });

  it('reads and watches appearance for the exact retained project identity', async () => {
    vi.stubGlobal('location', { origin: 'https://service.example' });
    const projectId = 'release.β';
    const projectPath = `/api/v1/projects/${encodeURIComponent(projectId)}`;
    const retained = { ...snapshot, presentation: { ...presentation, project_id: projectId } };
    const createdAt = '2026-10-16T01:00:00Z';
    const revision = { revision: 1, actor_id: 'writer_one', created_at: createdAt,
      state: { ...retained.presentation, revision: 1, updated_at: createdAt } };
    const event: ProjectMetadataPage = { items: [{ event_type: 'project.presentation_changed', resource_id: projectId, revision: 1, event_cursor: 'new_cursor' }], event_cursor: 'new_cursor', has_more: false };
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
      const url = new URL(String(input));
      if (url.pathname === '/api/v1/instance') return json({ instance_id: 'instance_one' });
      if (url.pathname === projectPath) return json({ ...project, id: projectId });
      if (url.pathname === `${projectPath}/presentation`) return json(retained);
      if (url.pathname === `${projectPath}/presentation/history/1`) return json(revision);
      expect(url.pathname).toBe(`${projectPath}/project-events/stream`);
      expect(url.searchParams.get('cursor')).toBe(retained.event_cursor);
      return new Response(`event: project-events\nid: ${event.event_cursor}\ndata: ${JSON.stringify(event)}\n\n`, { headers: { 'content-type': 'text/event-stream' } });
    }));
    const api = new Api('synthetic-token', projectId);
    const stop = new AbortController();
    const received: ProjectMetadataPage[] = [];
    try {
      await api.connect();
      const current = await api.presentation();
      expect(current).toEqual(retained);
      await expect(api.presentationRevision(1)).resolves.toEqual(revision);
      const watching = api.watchProjectMetadata(current, {
        snapshot() {}, events: value => { received.push(value); }, status() {},
      }, stop.signal);
      await flush();
      stop.abort();
      await watching;
      expect(received).toEqual([event]);
    } finally { api.close(); }
  });

  it('pairs every review-card label and count with its status background while preserving default colors', async () => {
    const fs = await vi.importActual<{ readFileSync(path: URL, encoding: 'utf8'): string }>('node:fs');
    const styles = fs.readFileSync(new URL('./styles.css', import.meta.url), 'utf8');
    const theme: Record<string, string> = { focus: '#808080', accent_background: '#ffffff', accent_text: '#000000', accent_soft_background: '#000000' };
    for (const family of ['canvas', 'surface', 'header', 'hero', 'active', 'blocked', 'parked', 'completed']) {
      theme[`${family}_background`] = '#000000'; theme[`${family}_text`] = '#ffffff';
      if (['canvas', 'surface', 'header', 'hero'].includes(family)) theme[`${family}_muted`] = '#ffffff';
    }
    // Both status surfaces may legally differ from the surrounding dark panel.
    theme.blocked_background = theme.parked_background = '#ffffff';
    theme.blocked_text = theme.parked_text = '#000000';
    expect(validPresentationSnapshot({ presentation: { ...presentation, revision: 1, updated_at: '2026-10-16T01:00:00Z', theme }, event_cursor: 'cursor' }, project.id)).toBe(true);
    const property = (selector: string, name: string) => {
      const rules = [...styles.replace(/\/\*[\s\S]*?\*\//gu, '').matchAll(/([^{}]+)\{([^{}]+)\}/gu)].filter(rule => rule[1].split(',').map(value => value.trim()).includes(selector));
      return rules.flatMap(rule => rule[2].split(';')).filter(value => value.startsWith(`${name}:`)).at(-1)?.slice(name.length + 1);
    };
    const labels = [['', '#5f4f57'], ['>strong', '#a52a2c'], ['>strong small', '#9b7771'], [' .review-channel', '#a25a4b'], [' .review-warning', '#9d592d']];
    for (const outcome of ['failed', 'uncertain', 'active', 'posting', 'prepared']) {
      const role = ['failed', 'uncertain'].includes(outcome) ? 'blocked' : 'parked';
      const card = `.review-round.review-outcome-${outcome}`;
      for (const [descendant, fallback] of labels) {
        const value = property(card + descendant, 'color');
        expect(value, card + descendant).toBe(`var(--fc-${role}_text,${fallback})`);
        const token = value?.match(/^var\(--fc-([a-z_]+),/u)?.[1];
        expect(theme[token ?? ''], card + descendant).toBe('#000000');
      }
      // Hover must keep the corresponding status pair, with the original
      // override-free hover color retained as its selector-specific fallback.
      expect(property(`${card}:hover`, 'background')).toBe(`var(--fc-${role}_background,#f4dfd5)`);
    }
  });

  it('resets root overrides/title without changing fallback CSS or retaining another project', () => {
    const properties = new Map<string, string>();
    const root = { style: { setProperty: (key: string, value: string) => properties.set(key, value), removeProperty: (key: string) => { properties.delete(key); return ''; } } };
    const doc = { title: 'FireController' };
    applyPresentationRoot(root as unknown as HTMLElement, doc, { ...presentation, name: 'One', theme: { surface_text: '#000000' } });
    expect(properties.get('--fc-surface_text')).toBe('#000000'); expect(doc.title).toBe('One · FireController');
    const partial = { ...presentation, name: 'Two', revision: 1, updated_at: '2026-10-16T01:00:00Z', theme: { header_background: '#000000' } };
    expect(validPresentationSnapshot({ presentation: partial, event_cursor: 'cursor' }, project.id)).toBe(true);
    applyPresentationRoot(root as unknown as HTMLElement, doc, partial);
    expect(properties.size).toBe(Object.keys(presentationDefaults.theme).length);
    expect(properties.get('--fc-surface_text')).toBe(presentationDefaults.theme.surface_text);
    expect(properties.get('--fc-header_background')).toBe('#000000');
    expect(properties.get('--fc-header_muted')).toBe(presentationDefaults.theme.header_muted);
    // An explicitly empty theme also clears every variable, without waiting
    // for a disconnect or retaining the previous project's resolved colors.
    applyPresentationRoot(root as unknown as HTMLElement, doc, { ...presentation, name: 'Three' });
    expect(properties.size).toBe(0); expect(doc.title).toBe('Three · FireController');
    applyPresentationRoot(root as unknown as HTMLElement, doc);
    expect(properties.size).toBe(0); expect(doc.title).toBe('FireController');
    const one = new AbortController(), two = new AbortController();
    expect(isCurrentProjectView(project.id, '/projects/project_one/map', one, one)).toBe(true);
    expect(isCurrentProjectView(project.id, '/projects/project_one_extra', one, one)).toBe(false);
    expect(isCurrentProjectView(project.id, '/projects/foreign', one, one)).toBe(false);
    expect(isCurrentProjectView(project.id, '/projects/project_one', one, two)).toBe(false);
    one.abort(); expect(isCurrentProjectView(project.id, '/projects/project_one', one, one)).toBe(false);
  });

  it('renders configured headings literally with exact shared defaults', () => {
    function Headings() { return <><h2>{useProjectHeading('jobs')}</h2><h3>{useProjectHeading('hero_title')}</h3></>; }
    const html = renderToStaticMarkup(<PresentationContext.Provider value={{ ...presentation, headings: { jobs: '<img src=x>', hero_title: '<script>Literal</script>' } }}><Headings /></PresentationContext.Provider>);
    expect(html).toContain('&lt;img src=x&gt;'); expect(html).toContain('&lt;script&gt;Literal&lt;/script&gt;'); expect(html).not.toContain('<img');
    expect(heading(undefined, 'hero_title')).toBe(presentationDefaults.headings.hero_title);
  });

  it('uses scoped strict GET snapshots and rejects unknown/duplicate/private response fields', async () => {
    vi.stubGlobal('location', { origin: 'https://service.example' });
    let body = JSON.stringify(snapshot);
    const requests: { url: string; headers: Headers }[] = [];
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input); requests.push({ url, headers: new Headers(init?.headers) });
      if (url.endsWith('/instance')) return json({ instance_id: 'instance_one' });
      if (url.endsWith('/project_one')) return json(project);
      return new Response(body, { headers: { 'content-type': 'application/json' } });
    }));
    const api = new Api('private-test-token', project.id); await api.connect();
    await expect(api.presentation()).resolves.toEqual(snapshot);
    expect(requests.at(-1)?.url).toBe('https://service.example/api/v1/projects/project_one/presentation');
    expect(requests.at(-1)?.headers.get('x-fc-instance')).toBe('instance_one');
    expect(requests.at(-1)?.headers.get('x-fc-worker')).toBeNull();
    for (const invalid of [JSON.stringify({ ...snapshot, private: 'body' }), JSON.stringify({ ...snapshot, presentation: { ...presentation, theme: null } }), JSON.stringify(snapshot).replace('"revision":0', '"revision":0,"revision":0'), JSON.stringify(snapshot).replace('Project one', '\\ud800')]) {
      body = invalid; await expect(api.presentation()).rejects.toMatchObject({ code: 'invalid_response' });
    }
    api.close();
  });

  it('refreshes warmed worker pages after presentation changes without fetching unrelated views', async () => {
    const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity, gcTime: Infinity } } });
    const key = ['fc', 'session', 'instance', project.id, 'worker'];
    const workers = [...key, 'workers', ''];
    const continuation = [...key, 'workers', 'later'];
    const notes = [...key, 'notes'];
    const cached = ['worker_alpha', 'worker_zulu'];
    const reordered = ['worker_zulu', 'worker_alpha'];
    client.setQueryData(workers, cached);
    client.setQueryData(continuation, ['worker_beta']);
    client.setQueryData(notes, 'untouched');
    const read = vi.fn(async () => reordered);
    const observer = new QueryObserver(client, { queryKey: workers, queryFn: read });
    const unsubscribe = observer.subscribe(() => {});
    try {
      expect(client.getQueryData(workers)).toEqual(cached);
      expect(read).not.toHaveBeenCalled();
      await refreshProjectMetadata(client, key, {
        items: [{ event_type: 'project.presentation_changed', resource_id: project.id, revision: 2, event_cursor: 'cursor' }],
        event_cursor: 'cursor', has_more: false,
      }, new AbortController().signal);
      expect(read).toHaveBeenCalledTimes(1);
      expect(client.getQueryData(workers)).toEqual(reordered);
      expect(client.getQueryState(continuation)?.isInvalidated).toBe(true);
      expect(client.getQueryState(notes)?.isInvalidated).toBe(false);
    } finally { unsubscribe(); client.clear(); }
  });

  it('cancels pre-event map reads, marks inactive pages stale and never fetches unrelated bodies', async () => {
    const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity, gcTime: Infinity } } });
    const key = ['fc', 'session', 'instance', project.id, 'worker'];
    let late!: (value: string) => void; let calls = 0; let oldSignal: AbortSignal | undefined;
    const old = new Promise<string>(resolve => { late = resolve; });
    const observer = new QueryObserver(client, { queryKey: [...key, 'map-entry', 'entry_one'], queryFn: ({ signal }) => { if (++calls === 1) { oldSignal = signal; return old; } return Promise.resolve('new'); } });
    const unsubscribe = observer.subscribe(() => {});
    client.setQueryData([...key, 'map', 'inactive'], 'older page'); client.setQueryData([...key, 'reviews'], 'untouched');
    try {
      await refreshProjectMetadata(client, key, { items: [{ event_type: 'map.entry_updated', resource_id: 'entry_one', revision: 2, event_cursor: 'cursor' }], event_cursor: 'cursor', has_more: false }, new AbortController().signal);
      expect(oldSignal?.aborted).toBe(true); expect(calls).toBe(2); expect(client.getQueryData([...key, 'map-entry', 'entry_one'])).toBe('new');
      expect(client.getQueryState([...key, 'map', 'inactive'])?.isInvalidated).toBe(true);
      expect(client.getQueryState([...key, 'reviews'])?.isInvalidated).toBe(false);
      late('old'); await flush(); expect(client.getQueryData([...key, 'map-entry', 'entry_one'])).toBe('new');
    } finally { unsubscribe(); client.clear(); }
  });
});

it('accepts and preserves server-owned presentation fields and merged text contrast', () => {
  const setting = { name: 'Project', brand_name: 'Brand', tagline: 'Workspace', headings: {}, theme: { merged_background: '#e68151', merged_text: '#000000' } };
  const base = { project_id: 'project_one', revision: 1, updated_at: '2026-10-17T12:00:00Z' };
  const extended = { ...setting, review_groups: [{ title: 'Queue', pull_numbers: [1, 2] }], worker_order: ['_legacy_worker'], suggested_max_pr_files: 50 };
  expect(validPresentation({ ...base, ...setting }, base.project_id)).toBe(true);
  expect(validPresentation({ ...base, ...extended }, base.project_id)).toBe(true);
  expect(decodePresentationDraft({ ...presentationDraft(extended), name: 'Renamed' })).toEqual({ ...extended, name: 'Renamed' });
  expect(validPresentationConfig({ ...extended, review_groups: [{ title: 'Duplicate', pull_numbers: [1, 1] }] })).toBe(false);
  expect(validPresentationConfig({ ...extended, worker_order: ['worker', 'worker'] })).toBe(false);
  expect(validPresentationConfig({ ...extended, suggested_max_pr_files: -1 })).toBe(false);
  expect(validPresentationConfig({ ...setting, theme: { merged_background: '#e68151', merged_text: '#e68151' } })).toBe(false);
  expect(validPresentationConfig({ ...setting, theme: { merged_rail: '#000000', merged_rail_text: '#000000' } })).toBe(false);
});
