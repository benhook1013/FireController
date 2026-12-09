import { chromium, expect } from '../../webapp/node_modules/@playwright/test/index.mjs';
import fs from 'node:fs/promises';
import assert from 'node:assert/strict';
import { createServer } from 'node:http';
import { classifyBrowserFailure } from './browser-diagnostics.mjs';

// All inputs are synthetic, private files produced by browser_test.go. Neither
// Playwright diagnostics nor request/credential bytes are printed on failure.
let server, browser;
let phase = 'configuration';
let checkpoint = 'none';
let diagnostics = () => ({});
const need = (value) => { if (!value) throw new Error('assertion'); };

// Two real documents in an isolated context use one localhost cookie jar.
// The ordinary delayed target read proves lock custody through UI handoff.
async function proveSharedCookieSwitch(browser, daemonOrigin) {
  const projects = ['project_one', 'project_two', 'project_three'].map((id, i) => ({
    id, handle: id, name: ['Shared project', 'Shared project', 'Project three'][i],
  }));
  const cssTypes = { css: 'text/css', js: 'application/javascript', svg: 'image/svg+xml' };
  const sessions = new Map();
  const expiry = new Date(Date.now() + 30 * 60000).toISOString();
  const requests = [];
  let releaseFirst;
  const held = new Promise(resolve => { releaseFirst = resolve; });
  let firstPresentation = false;
  let denyTarget = false;
  const originServer = createServer((req, res) => {
    handle(req, res).catch(() => {
      if (!res.headersSent) res.writeHead(500);
      res.end();
    });
  });
  function view(id, selector) {
    return { project_id: id, instance_id: 'instance_one', session_id: selector, expires_at: expiry, allow_writes: false, can_edit_presentation: false, projects };
  }
  async function bodyOf(req) {
    let body = '';
    for await (const part of req) {
      body += part;
      assert(body.length < 4096);
    }
    return JSON.parse(body);
  }
  async function handle(req, res) {
    const path = new URL(req.url, 'http://127.0.0.1').pathname;
    const json = (payload, status = 200) => { res.writeHead(status, { 'Content-Type': 'application/json' }); res.end(JSON.stringify(payload)); };
    if (path === '/api/v1/instance') return json({ instance_id: 'instance_one' });
    const match = path.match(/^\/api\/v1\/projects\/([^/]+)(?:\/(.*))?$/u);
    if (!match) {
      const file = path.startsWith('/assets/') && /^\/assets\/[a-z0-9_.-]+$/iu.test(path) ? path : '/';
      // Read the already qualified daemon's embedded assets, not local source
      // files or a network package. Never proxy an API or foreign path.
      const response = await fetch(daemonOrigin + file, { redirect: 'error', signal: AbortSignal.timeout(5000) });
      if (!response.ok) throw new Error('embedded switch fixture asset unavailable');
      const body = Buffer.from(await response.arrayBuffer());
      assert(body.length <= 1 << 20);
      res.writeHead(200, { 'Content-Type': cssTypes[file.split('.').at(-1)] ?? 'text/html' });
      return res.end(body);
    }
    const [, id, rest = ''] = match;
    const item = projects.find(project => project.id === id);
    assert(item);
    const selected = req.headers['x-fc-browser-session'];
    const valid = sessions.get(selected) === id && req.headers.cookie?.split('; ').includes('test_' + selected + '=marker');
    const cook = (selector, maxAge) => res.setHeader('Set-Cookie', 'test_' + selector + '=marker; Path=/; HttpOnly; SameSite=Strict; Max-Age=' + maxAge);
    if (!rest && req.method === 'GET') {
      if (!valid && req.headers.authorization !== 'Bearer synthetic-browser-credential') return json({ error: { code: 'unauthorized' } }, 401);
      return json({ id, name: item.name, github_repository_id: 123, repository: 'fixture/repository' });
    }
    if (rest === 'browser-session' && req.method === 'POST') {
      assert.equal(req.headers.authorization, 'Bearer synthetic-browser-credential');
      const body = await bodyOf(req);
      assert.equal(body.project_switching, true);
      sessions.set(body.session_id, id);
      cook(body.session_id, 1800);
      return json(view(id, body.session_id));
    }
    if (!valid) return json({ error: { code: 'unauthorized' } }, 401);
    if (rest === 'browser-session' && req.method === 'GET') return json(view(id, selected));
    if (rest === 'browser-session/switch' && req.method === 'POST') {
      assert.equal(req.headers.origin, 'http://127.0.0.1:' + originServer.address().port);
      const body = await bodyOf(req);
      assert(req.headers.cookie.includes('test_' + selected + '=marker'));
      requests.push(['switch', selected, body.project_id, body.session_id]);
      sessions.set(body.session_id, body.project_id);
      cook(body.session_id, 1800);
      return json(view(body.project_id, body.session_id));
    }
    if (rest === 'browser-session' && req.method === 'DELETE') {
      sessions.delete(selected);
      requests.push(['cleanup', selected]);
      cook(selected, 0);
      return json({ session_id: selected, logged_out: true });
    }
    if (rest === 'presentation') {
      if (id === 'project_three' && denyTarget) return json({error:{code:'forbidden'}}, 403);
      if (id === 'project_two') { firstPresentation = true; await held; }
      return json({ presentation: { project_id: id, revision: 0, name: item.name, brand_name: 'FireController', tagline: 'Project workspace', headings: {}, theme: {}, updated_at: '' }, event_cursor: 'event_cursor' });
    }
    if (rest === 'project-events/stream') return json({ error: { code: 'cancelled' } }, 503);
    return json({ items: [], has_more: false });
  }
  let context;
  try {
    await new Promise((resolve, reject) => {
      originServer.once('error', reject);
      originServer.listen(0, '127.0.0.1', resolve);
    });
    const origin = 'http://127.0.0.1:' + originServer.address().port;
    context = await browser.newContext();
    await context.route('**/*', route => route.request().url().startsWith(origin + '/') ? route.continue() : route.abort());
    const [first, second] = await Promise.all([context.newPage(), context.newPage()]);
    for (const tab of [first, second]) {
      tab.setDefaultTimeout(5000);
      tab.setDefaultNavigationTimeout(5000);
      await tab.bringToFront();
      await tab.goto(origin + '/projects/project_one');
      await tab.locator('input[type=password]').fill('synthetic-browser-credential');
      await tab.getByRole('checkbox', { name: 'Allow switching to my other authorized projects' }).check();
      await tab.getByRole('button', { name: 'Connect to project', exact: true }).click();
      await expect(tab.getByRole('combobox', { name: 'Switch project' })).toHaveValue('project_one');
    }
    const binding = page => page.evaluate(() => JSON.parse(sessionStorage.getItem('firecontroller.browser-session.v1')).sessionID);
    const a = await binding(first), b = await binding(second);
    assert.notEqual(a, b);
    assert.equal((await context.cookies()).filter(cookie => cookie.name.startsWith('test_')).length, 2);
    await first.bringToFront();
    await first.getByRole('combobox', { name: 'Switch project' }).selectOption('project_two');
    await expect.poll(() => firstPresentation).toBe(true);
    await second.bringToFront();
    await second.getByRole('combobox', { name: 'Switch project' }).selectOption('project_three');
    await expect.poll(() => second.evaluate(async () => (await navigator.locks.query()).pending?.length)).toBe(1);
    assert.deepEqual(requests.map(x => x.slice(0, 3)), [['switch', a, 'project_two']]);
    assert.deepEqual(await binding(first), a);
    assert((await context.cookies()).some(cookie => cookie.name === 'test_' + a));
    assert((await context.cookies()).some(cookie => cookie.name === 'test_' + b));
    releaseFirst();
    await expect(first).toHaveURL(origin + '/projects/project_two');
    await expect(second).toHaveURL(origin + '/projects/project_three');
    await expect.poll(() => requests.length).toBe(4);
    assert.deepEqual(requests.map(x => x.slice(0, 3)), [
      ['switch', a, 'project_two'], ['cleanup', a], ['switch', b, 'project_three'], ['cleanup', b],
    ]);
    const selectors = [await binding(first), await binding(second)].map(selector => 'test_' + selector).sort();
    await expect.poll(async () => (await context.cookies()).filter(cookie => cookie.name.startsWith('test_')).map(cookie => cookie.name).sort()).toEqual(selectors);

    await first.bringToFront();
    const chooser = first.getByRole('combobox', { name: 'Switch project' });
    await expect(chooser.locator('option[value=project_one]')).toHaveText('Shared project · project_one');
    await expect(chooser.locator('option[value=project_two]')).toHaveText('Shared project · project_two');
    denyTarget = true;
    const sourceSelector = await binding(first);
    await chooser.selectOption('project_three');
    await expect(first.getByText('The target project is unavailable. Your current project is still open.')).toBeVisible();
    await expect(first).toHaveURL(origin + '/projects/project_two');
    assert.equal(await binding(first), sourceSelector);
    await expect.poll(async () => (await context.cookies()).filter(cookie => cookie.name.startsWith('test_')).map(cookie => cookie.name).sort()).toEqual(selectors);
    denyTarget = false;

    // Force the lock's admission timeout without waiting in wall-clock time.
    // The tab must retain its selector and offer retry rather than claiming logout.
    await second.evaluate(() => {
      void navigator.locks.request('firecontroller:browser-session-cookie', () => new Promise(resolve => {
        globalThis.releaseTestLogoutLease = resolve;
      }));
    });
    await expect.poll(() => second.evaluate(() => typeof globalThis.releaseTestLogoutLease)).toBe('function');
    await first.clock.install();
    await first.getByRole('button', {name:'Disconnect',exact:true}).click();
    await expect.poll(() => first.evaluate(async () => (await navigator.locks.query()).pending?.length)).toBe(1);
    await first.clock.fastForward(11000);
    await expect(first.getByText('Sign-out could not be confirmed. Try Disconnect again.')).toBeVisible();
    await expect(first).toHaveURL(origin + '/projects/project_two');
    assert.equal(await binding(first), sourceSelector);
    assert((await context.cookies()).some(cookie => cookie.name === 'test_' + sourceSelector));
    await second.evaluate(() => globalThis.releaseTestLogoutLease());
    await first.getByRole('button', {name:'Disconnect',exact:true}).click();
    await expect(first).toHaveURL(origin + '/');
    await expect.poll(async () => (await context.cookies()).some(cookie => cookie.name === 'test_' + sourceSelector)).toBe(false);
  } finally {
    releaseFirst();
    try {
      await context?.close();
    } finally {
      originServer.closeAllConnections();
      if (originServer.listening) await new Promise(resolve => originServer.close(resolve));
    }
  }
}

try {
  const config = JSON.parse(await fs.readFile(process.argv[2], 'utf8'));
  const [admin, token] = await Promise.all([config.admin_file, config.credential_file].map(async path => (await fs.readFile(path, 'utf8')).trim()));
  phase = 'launch';
  server = await chromium.launchServer({ headless: true, ...(config.executable ? { executablePath: config.executable } : {}), timeout: 5000, proxy: { server: config.proxy, bypass: '127.0.0.1,localhost' }, args: ['--disable-background-networking', '--no-first-run'] });
  console.log(JSON.stringify({event: 'browser_started', pid: server.process().pid}));
  browser = await chromium.connect(server.wsEndpoint(), {timeout: 5000});
  const context = await browser.newContext({ viewport: { width: 390, height: 900 } });
  const page = await context.newPage();
  page.setDefaultTimeout(5000);
  page.setDefaultNavigationTimeout(5000);
  const prefix = '/api/v1/projects/' + config.project;
  const home = '/projects/' + config.project;
  let fixtureWrites = 0, lastFixtureStatus = 0;
  const write = async (method, path, body, status = 200, sender = config.worker) => {
    lastFixtureStatus = 0;
    const response = await fetch(config.origin + prefix + path, {
      method, headers: {'Authorization':'Bearer '+admin, 'X-FC-Instance':config.instance, 'X-FC-Worker':sender, 'Idempotency-Key':'packaged-browser-write-' + (fixtureWrites + 1), 'Content-Type':'application/json'},
      body:JSON.stringify(body), signal:AbortSignal.timeout(5000),
    });
    lastFixtureStatus = response.status;
    need(response.status === status);
    const receipt = await response.json();
    need(receipt.id || receipt.project_id);
    fixtureWrites++;
    return receipt;
  };
  let sessionPosts = 0, sessionDeletes = 0, forbiddenWrites = 0, actionWrites = 0, errors = 0, external = 0;
  let explicitActions = false, controlledMessageFailure = false;
  let presentationReads = 0, metadataStreams = 0, inboxStreams = 0, injectedResponses = 0, injectedConsoleErrors = 0;
  let injectedRequest;
  diagnostics = () => ({ last_fixture_status:lastFixtureStatus, presentation_reads:presentationReads, metadata_streams:metadataStreams, inbox_streams:inboxStreams, injected_metadata_failures:injectedResponses, injected_console_errors:injectedConsoleErrors, errors, external, session_posts:sessionPosts, session_deletes:sessionDeletes, action_writes:actionWrites });
  page.on('pageerror', () => errors++);
  page.on('console', value => {
    if (value.type() !== 'error') return;
    if (controlledMessageFailure && value.location().url === config.origin + prefix + '/messages') return;
    // Only this exact controlled 400 may produce Chromium's resource-error
    // console entry. Every other console error still fails the workload.
    if (injectedRequest && injectedConsoleErrors === 0 && value.location().url === injectedRequest.url()
      && /^Failed to load resource: the server responded with a status of 400 \(Bad Request\)$/u.test(value.text())) injectedConsoleErrors++;
    else errors++;
  });
  page.on('response', value => {
    if (value.status() < 400) return;
    if (value.request() === injectedRequest && value.status() === 400) injectedResponses++;
    else errors++;
  });
  page.on('request', request => {
    const url = new URL(request.url());
    if (url.origin !== config.origin) { external++; return; }
    if (request.method() === 'GET') {
      if (url.pathname === prefix + '/presentation') presentationReads++;
      if (url.pathname === prefix + '/project-events/stream') metadataStreams++;
      if (url.pathname === prefix + '/message-events/stream') inboxStreams++;
      return;
    }
    if (url.pathname === prefix + '/browser-session' && request.method() === 'POST') sessionPosts++;
    else if (url.pathname === prefix + '/browser-session' && request.method() === 'DELETE') sessionDeletes++;
    else if (explicitActions && ((request.method() === 'POST' && (url.pathname === prefix + '/messages' || /^messages\/[^/]+\/(?:seen|ack)$/.test(url.pathname.slice(prefix.length + 1)))) || (request.method() === 'PUT' && url.pathname === prefix + '/presentation'))) actionWrites++;
    else forbiddenWrites++;
  });
  await context.route('**/*', async route => {
    if (new URL(route.request().url()).origin !== config.origin) { await route.abort(); return; }
    if (!injectedRequest && route.request().method() === 'GET' && new URL(route.request().url()).pathname === prefix + '/project-events/stream') {
      injectedRequest = route.request();
      await route.fulfill({ status: 400, contentType: 'application/json', body: JSON.stringify({ error: { code: 'invalid_response' } }) });
      return;
    }
    await route.continue();
  });
  const appearance = () => page.evaluate(() => ({
    title: document.title, brand: document.querySelector('.brand')?.textContent.trim(),
    background: getComputedStyle(document.documentElement).backgroundColor,
    overrides: [...document.documentElement.style].filter(name => name.startsWith('--fc-')),
    accent: document.documentElement.style.getPropertyValue('--fc-accent_text'),
  }));
  const indicatorColors = () => page.evaluate(() => ({
    connection: getComputedStyle(document.querySelector('.connection-note'), '::before').backgroundColor,
    canvas: getComputedStyle(document.documentElement).backgroundColor,
    status: getComputedStyle(document.querySelector('.feed-card .status-dot')).backgroundColor,
    online: document.querySelector('.feed-card .status-dot').classList.contains('online'),
    surface: getComputedStyle(document.querySelector('.feed-card')).backgroundColor,
  }));
  const defaults = async () => {
    const value = await appearance();
    need(value.brand === 'FireController' && value.background === 'rgb(232, 231, 228)' && value.overrides.length === 0);
  };
  phase = 'connect';
  await page.goto(config.origin);
  await page.getByLabel('Project ID', {exact:true}).fill(config.project);
  await page.getByLabel('Project credential', {exact:true}).fill(token);
  await page.getByRole('button', {name:'Connect to project', exact:true}).click();
  await page.getByRole('heading', {name:'Packaged smoke', exact:true}).waitFor();
  await defaults();
  need((await appearance()).title === 'Packaged smoke · FireController');
  const defaultIndicators = await indicatorColors();
  need(defaultIndicators.connection === 'rgb(103, 118, 89)' && defaultIndicators.status === (defaultIndicators.online ? 'rgb(103, 128, 93)' : 'rgb(169, 164, 160)'));
  phase = 'metadata-failure';
  checkpoint = 'metadata-notice';
  const reconnect = page.getByRole('button', {name:'Reconnect project updates', exact:true});
  await reconnect.waitFor();
  checkpoint = 'metadata-initial-counts';
  need(metadataStreams === 1 && presentationReads === 1 && injectedResponses === 1);
  await page.getByRole('button', {name:'Open Builder inbox', exact:true}).click();
  checkpoint = 'metadata-inbox-ready';
  await page.getByText('Live inbox connected', {exact:true}).waitFor();
  need(metadataStreams === 1 && inboxStreams === 1);
  checkpoint = 'none';
  const bindingKey = 'firecontroller.browser-session.v1';
  const binding = await page.evaluate(key => sessionStorage.getItem(key), bindingKey);
  need(binding && !binding.includes(token) && JSON.parse(binding).selectedworkerID === config.worker);
  const sessionID = JSON.parse(binding).sessionID;
  const cookieName = 'fc-local-browser-' + sessionID;
  const cookie = (await context.cookies()).find(value => value.name === cookieName);
  need(cookie?.httpOnly && cookie.sameSite === 'Strict');

  phase = 'fixture-update';
  const title = 'UnbrokenProjectTitle'.repeat(8) + '<literal>';
  need(Buffer.byteLength(title) <= 200);
  // This writer is separate from page execution and uses the authenticated
  // public API, not SQL or browser mutation privileges.
  // A complete valid semantic theme covers the same-background indicator
  // regression; accent-only overrides leave the old fallback dots visible.
  const theme = {focus:'#767676', accent_background:'#000000', accent_text:'#fffffe', accent_soft_background:'#ffffff'};
  for (const family of ['canvas', 'surface', 'header', 'hero', 'active', 'blocked', 'parked', 'completed']) {
    theme[family + '_background'] = '#ffffff';
    theme[family + '_text'] = '#000000';
    if (['canvas', 'surface', 'header', 'hero'].includes(family)) theme[family + '_muted'] = '#000000';
  }
  const receipt = await write('PUT', '/presentation', {expected_revision:0, presentation:{name:title, brand_name:'Smoke <literal>', theme}});
  need(receipt.revision === 1 && receipt.outcome === 'updated');
  await page.getByRole('heading', {name:'Packaged smoke', exact:true}).waitFor();
  need(metadataStreams === 1 && presentationReads === 1);
  phase = 'metadata-reconnect';
  await reconnect.click();
  const heading = page.getByRole('heading', {name:title, exact:true});
  await heading.waitFor();
  await expect.poll(async () => (await appearance()).accent, {timeout:5000}).toBe('#fffffe');
  need((await appearance()).brand === 'Smoke <literal>' && (await appearance()).title === title + ' · FireController');
  const themedIndicators = await indicatorColors();
  need(themedIndicators.connection === 'rgb(0, 0, 0)' && themedIndicators.connection !== themedIndicators.canvas);
  need(themedIndicators.status === 'rgb(0, 0, 0)' && themedIndicators.status !== themedIndicators.surface);
  need(await page.locator('literal').count() === 0);
  const fits = await heading.evaluate(element => {
    const range = document.createRange(); range.selectNodeContents(element);
    const rectangles = [...range.getClientRects()];
    const parent = element.closest('.hero-project').getBoundingClientRect();
    if (rectangles.length === 0 || rectangles.some(rect => rect.left < parent.left - 1 || rect.right > parent.right + 1) || document.documentElement.scrollWidth > innerWidth) return false;
    // Glyphs can extend beyond an ordinary, visible-overflow line box. Check
    // vertical bounds against actual clipping ancestors instead of font metrics.
    const clips = value => ['hidden', 'clip', 'auto', 'scroll'].includes(value);
    for (let ancestor = element; ancestor; ancestor = ancestor.parentElement) {
      const style = getComputedStyle(ancestor);
      if (!clips(style.overflowX) && !clips(style.overflowY)) continue;
      const box = ancestor.getBoundingClientRect();
      const left = box.left + ancestor.clientLeft, top = box.top + ancestor.clientTop;
      const right = left + ancestor.clientWidth, bottom = top + ancestor.clientHeight;
      if (rectangles.some(rect => clips(style.overflowX) && (rect.left < left - 1 || rect.right > right + 1)
        || clips(style.overflowY) && (rect.top < top - 1 || rect.bottom > bottom + 1))) return false;
    }
    return true;
  });
  need(fits);

  await expect(reconnect).toHaveCount(0);
  await page.getByText('Live inbox connected', {exact:true}).waitFor();
  need(metadataStreams === 2 && presentationReads === 2 && inboxStreams === 1 && sessionPosts === 1);
  need(await page.evaluate(key => sessionStorage.getItem(key), bindingKey) === binding);
  await expect(page.getByRole('button', {name:'Open Builder inbox', exact:true})).toHaveAttribute('aria-pressed', 'true');
  phase = 'metadata-live-update';
  const extendedAppearance = {
    worker_order: [config.worker, config.other_worker],
    review_groups: [{title:'Foundation', pull_numbers:[42]}],
    suggested_max_pr_files: 83,
  };
  const liveReceipt = await write('PUT', '/presentation', {expected_revision:1, presentation:{name:title, brand_name:'Smoke live <literal>', theme, ...extendedAppearance}});
  need(liveReceipt.revision === 2 && liveReceipt.outcome === 'updated');
  await expect.poll(async () => (await appearance()).brand, {timeout:5000}).toBe('Smoke live <literal>');
  need(metadataStreams === 2 && presentationReads === 3 && inboxStreams === 1 && sessionPosts === 1);

  // Mutate through a separate fixture client only after the relevant browser
  // view has rendered its preceding state. No Refresh click or browser reload
  // may be used to observe these changes; the project stream owns delivery.
  phase = 'live-jobs';
  lastFixtureStatus = 0;
  checkpoint = 'job-selection';
  const selected = page.getByRole('button', {name:'Open Builder inbox', exact:true});
  const selectedBinding = await page.evaluate(key => sessionStorage.getItem(key), bindingKey);
  need(JSON.parse(selectedBinding).selectedworkerID === config.worker);
  checkpoint = 'job-nav';
  await page.getByRole('navigation', {name:'Project navigation'}).getByRole('link', {name:'Jobs', exact:true}).click();
  checkpoint = 'job-list-ready';
  await page.getByLabel('Job status', {exact:true}).waitFor();
  checkpoint = 'job-create-write';
  const job = await write('POST', '/jobs', {title:'Live job before', brief:'Live brief before', worker_id:config.worker}, 201);
  checkpoint = 'job-created-list';
  await page.getByRole('link', {name:'Live job before', exact:true}).waitFor();
  checkpoint = 'job-list-edit-write';
  await write('PATCH', '/jobs/' + job.id, {expected_revision:1, title:'Live job list updated'});
  checkpoint = 'job-list-rename';
  await page.getByRole('link', {name:'Live job list updated', exact:true}).click();
  checkpoint = 'job-detail-ready';
  await page.getByText('Live brief before', {exact:true}).waitFor();
  checkpoint = 'job-detail-edit-write';
  await write('PATCH', '/jobs/' + job.id, {expected_revision:2, title:'Live job detail updated', brief:'Live brief <literal> updated'});
  checkpoint = 'job-detail-title';
  await page.getByRole('heading', {name:'Live job detail updated', exact:true}).waitFor();
  checkpoint = 'job-detail-brief';
  await page.getByText('Live brief <literal> updated', {exact:true}).waitFor();
  checkpoint = 'none';

  phase = 'live-workers';
  need(await selected.getAttribute('aria-pressed') === 'true');
  await write('POST', '/workers', {name:'Live newcomer'});
  await page.getByRole('button', {name:'Open Live newcomer inbox', exact:true}).waitFor();
  need(await selected.getAttribute('aria-pressed') === 'true');
  await page.getByRole('link', {name:'Read Builder details', exact:true}).click();
  await page.getByText('No pause reason recorded.', {exact:true}).waitFor();
  await page.getByText('No primary job selected.', {exact:true}).waitFor();
  await write('PUT', '/workers/' + config.worker + '/pause', {expected_revision:0, paused:true, reason:'Live pause <literal>'});
  await page.getByText('Live pause <literal>', {exact:true}).waitFor();
  await write('PUT', '/workers/' + config.worker + '/primary-job', {expected_revision:0, job_id:job.id});
  await page.getByRole('link', {name:'Open primary job ' + job.id, exact:true}).waitFor();
  need(await selected.getAttribute('aria-pressed') === 'true');

  phase = 'live-notes';
  await page.getByRole('navigation', {name:'Project navigation'}).getByRole('link', {name:'Notes', exact:true}).click();
  await page.getByLabel('Phase', {exact:true}).fill('live-proof');
  const filtered = page.waitForResponse(value => value.request().method() === 'GET' && new URL(value.url()).pathname === prefix + '/notes' && new URL(value.url()).searchParams.get('phase') === 'live-proof');
  await page.getByRole('button', {name:'Apply note filters', exact:true}).click();
  need((await filtered).status() === 200);
  const noteBody = {worker_id:config.worker, job_id:'', phase:'live-proof', kind:'reminder', body:'Live note before'};
  const note = await write('POST', '/notes', noteBody, 201);
  await page.getByText('Live note before', {exact:true}).waitFor();
  await write('POST', '/notes', {...noteBody, phase:'other-proof', body:'Excluded note sentinel'}, 201);
  need(await page.getByText('Excluded note sentinel', {exact:true}).count() === 0);
  await write('PATCH', '/notes/' + note.id, {expected_revision:1, body:'Live note list updated'});
  await page.getByText('Live note list updated', {exact:true}).waitFor();
  need(await page.getByText('Excluded note sentinel', {exact:true}).count() === 0);
  await page.getByRole('link', {name:'Read note ' + note.id, exact:true}).click();
  await page.getByRole('heading', {name:'Full body', exact:true}).waitFor();
  await write('PATCH', '/notes/' + note.id, {expected_revision:2, body:'Live note detail <literal> updated'});
  await page.getByText('Live note detail <literal> updated', {exact:true}).waitFor();

  phase = 'live-reviews';
  checkpoint = 'reviews-navigation';
  await page.getByRole('navigation', {name:'Project navigation'}).getByRole('link', {name:'Review queue', exact:true}).and(page.locator('a[href$="/reviews"]')).click();
  checkpoint = 'reviews-unconfigured';
  await page.getByRole('heading', {name:'Review workspace unconfigured', exact:true}).waitFor();
  const pull = (number, state, title) => ({number, title, state, head_sha:'a'.repeat(40), base_ref:'main', base_sha:'b'.repeat(40), ci_state:'unknown', mergeability:'unknown', complete:true, runs:[], attempts:[]});
  const merged = pull(31, 'merged', 'Retained merged smoke PR');
  const open = pull(32, 'open', 'Live review before');
  const observation = (revision, queue) => ({expected_revision:revision, repository_id:991, source:'packaged-browser', observed_at:new Date().toISOString(), queue, retired:[]});
  checkpoint = 'reviews-initial-write';
  await write('POST', '/reviews/observations', observation(0, [merged, open]), 201);
  checkpoint = 'reviews-initial-open';
  await page.getByRole('link', {name:'Live review before', exact:true}).waitFor();
  checkpoint = 'reviews-initial-retained';
  await page.getByRole('link', {name:'Retained merged smoke PR', exact:true}).waitFor();
  const finished = new Date().toISOString();
  const run = {source_run_id:'live-hosted-round', channel:'hosted', head_sha:open.head_sha, reviewer:'Synthetic reviewer', scope:'Synthetic comparison', outcome:'completed', attributable:true, complete:true, started_at:finished, finished_at:finished, found:0, accepted:0, routed:0, finalized:true, coverage_limits:[], findings:[]};
  checkpoint = 'reviews-update-write';
  await write('POST', '/reviews/observations', observation(1, [merged, {...open, title:'Live review updated', runs:[run]}]), 201);
  checkpoint = 'reviews-updated-open';
  await page.getByRole('link', {name:'Live review updated', exact:true}).waitFor();
  checkpoint = 'reviews-updated-retained';
  await page.getByRole('link', {name:'Retained merged smoke PR', exact:true}).waitFor();
  checkpoint = 'reviews-hosted-pill';
  await page.getByRole('link', {name:/^Open hosted run live-hosted-round:/}).waitFor();
  checkpoint = 'reviews-retained-marker';
  need(await page.getByText('merged · retained history', {exact:true}).count() === 1);
  checkpoint = 'reviews-worker-selection';
  need(await selected.getAttribute('aria-pressed') === 'true');
  checkpoint = 'reviews-literal-markup';
  need(await page.locator('literal').count() === 0);
  checkpoint = 'reviews-path';
  need(new URL(page.url()).pathname === home + '/reviews');

  checkpoint = 'none';
  phase = 'reload';
  await page.reload();
  await page.getByRole('heading', {name:title, exact:true}).waitFor();
  need(await page.evaluate(key => sessionStorage.getItem(key), bindingKey) === selectedBinding);
  const resumed = (await context.cookies()).find(value => value.name === cookieName);
  need(resumed?.value === cookie.value && sessionPosts === 1);
  await expect.poll(async () => (await appearance()).accent, {timeout:5000}).toBe('#fffffe');
  await page.getByText('Live inbox connected', {exact:true}).waitFor();
  need((await appearance()).brand === 'Smoke live <literal>' && metadataStreams === 3 && presentationReads === 4 && inboxStreams === 2);

  phase = 'disconnect';
  await page.getByRole('button', {name:'Disconnect', exact:true}).click();
  await page.getByRole('button', {name:'Connect to project', exact:true}).waitFor();
  await expect.poll(async () => (await context.cookies()).some(value => value.name === cookieName), {timeout:5000}).toBe(false);
  await defaults();
  need((await appearance()).title === 'FireController');
  need(await page.evaluate(key => sessionStorage.getItem(key), bindingKey) === null);
  need(sessionPosts === 1 && sessionDeletes === 1 && forbiddenWrites === 0 && errors === 0 && external === 0);

  const metadataCounts = {presentation_reads:presentationReads, metadata_streams:metadataStreams, inbox_streams:inboxStreams};
  phase = 'explicit-actions-connect';
  checkpoint = 'connect-history';
  await page.waitForURL(config.origin + '/');
  await expect(page.getByLabel('Project ID', {exact:true})).toHaveValue('');
 const actionRootHistoryIndex=await page.evaluate(()=>history.state.idx);
  explicitActions = true;
  checkpoint = 'connect-project';
  await page.getByLabel('Project ID', {exact:true}).fill(config.project);
  checkpoint = 'connect-credential';
  await page.getByLabel('Project credential', {exact:true}).fill(admin);
  checkpoint = 'connect-consent';
  await page.getByLabel('Enable message and appearance changes', {exact:true}).check();
  checkpoint = 'connect-submit';
  await page.getByRole('button', {name:'Connect to project',exact:true}).click();
  checkpoint = 'connect-heading';
  await page.getByRole('heading', {name:title,exact:true}).waitFor();
  checkpoint = 'connect-worker';
  await page.getByRole('button', {name:'Open Builder inbox',exact:true}).click();
  checkpoint = 'connect-inbox';
  await page.getByRole('navigation', {name:'Project navigation'}).getByRole('link', {name:'Inbox',exact:true}).click();
  checkpoint = 'incoming-write';
  const incoming = await write('POST','/messages',{recipient_worker_id:config.worker,body:'Action incoming <literal>',reply_to_message_id:''},201,config.other_worker);
  const row = page.locator('.inbox-list > li').filter({hasText:'Action incoming <literal>'});
  checkpoint = 'incoming-row';
  await row.waitFor();
  checkpoint = 'incoming-unread';
  need(await row.getByText('Unread',{exact:true}).count() === 1);
  checkpoint = 'incoming-seen-submit';
  await row.getByRole('button',{name:'Mark seen',exact:true}).click();
  checkpoint = 'incoming-seen';
  await row.getByText('Seen',{exact:true}).waitFor();
  checkpoint = 'incoming-ack-submit';
  await row.getByRole('button',{name:'Acknowledge',exact:true}).click();
  checkpoint = 'incoming-ack';
  await row.getByText('Acknowledged',{exact:true}).waitFor();

  checkpoint = 'send-compose';
  phase = 'explicit-actions-send';
  await page.getByRole('button',{name:'New message',exact:true}).click();
  await page.getByLabel('Recipient worker ID',{exact:true}).fill(config.other_worker);
  await page.getByLabel('Message',{exact:true}).fill('Browser send <literal>');
  const sent = page.waitForResponse(r=>r.request().method()==='POST' && new URL(r.url()).pathname===prefix+'/messages');
  await page.getByRole('button',{name:'Send message',exact:true}).click();
  need((await sent).status()===201);
  checkpoint = 'reply-compose';
  await row.getByRole('link').click();
  await page.getByText('Action incoming <literal>',{exact:true}).waitFor();
  await page.getByRole('button',{name:'Reply',exact:true}).click();
  await page.getByLabel('Reply message',{exact:true}).fill('Browser reply <literal>');
  const replied = page.waitForResponse(r=>r.request().method()==='POST' && new URL(r.url()).pathname===prefix+'/messages');
  await page.getByRole('button',{name:'Send reply',exact:true}).click();
  const replyResponse = await replied;
  need(replyResponse.status()===201 && (await replyResponse.json()).conversation_id===incoming.conversation_id);
  await page.getByText('Browser reply <literal>',{exact:true}).waitFor();

  checkpoint = 'settings-save';
  phase = 'explicit-actions-settings';
  await page.getByRole('navigation',{name:'Project navigation'}).getByRole('link',{name:'Settings',exact:true}).click();
  await page.getByLabel('Project name',{exact:true}).fill('Browser configured project');
  await page.getByLabel('Brand name',{exact:true}).fill('Browser configured <brand>');
  const settingsSaved = page.waitForResponse(r=>r.request().method()==='PUT' && new URL(r.url()).pathname===prefix+'/presentation');
  await page.getByRole('button',{name:'Save appearance',exact:true}).click();
  need((await settingsSaved).status()===200);
  await page.getByRole('heading',{name:'Browser configured project',exact:true}).waitFor();
  await expect.poll(async () => (await appearance()).brand, {timeout:5000}).toBe('Browser configured <brand>');
  checkpoint = 'settings-extended-fields';
  const readSaved = await fetch(config.origin + prefix + '/presentation', {
    headers: {'Authorization':'Bearer '+admin, 'X-FC-Instance':config.instance},
    signal:AbortSignal.timeout(5000),
  });
  need(readSaved.status === 200);
  const {presentation:saved} = await readSaved.json();
  need(saved.name === 'Browser configured project' && saved.brand_name === 'Browser configured <brand>');
  const expectedTheme = Object.entries(theme);
  need(saved.theme && Object.keys(saved.theme).length === expectedTheme.length
    && expectedTheme.every(([key, value]) => Object.hasOwn(saved.theme, key) && saved.theme[key] === value));
  need(JSON.stringify(saved.worker_order) === JSON.stringify(extendedAppearance.worker_order));
  need(saved.review_groups?.length === 1 && saved.review_groups[0].title === extendedAppearance.review_groups[0].title
    && JSON.stringify(saved.review_groups[0].pull_numbers) === JSON.stringify(extendedAppearance.review_groups[0].pull_numbers));
  need(saved.suggested_max_pr_files === extendedAppearance.suggested_max_pr_files);
  checkpoint = 'settings-reload';
  await page.reload();
  await page.getByRole('heading',{name:'Browser configured project',exact:true}).waitFor();
  need(new URL(page.url()).pathname===home+'/settings');
  await page.getByLabel('Project name',{exact:true}).waitFor();
  need(await page.locator('literal').count()===0);
  need(!(await page.evaluate(()=>JSON.stringify(sessionStorage))).includes(admin));
  need(await page.evaluate(()=>document.documentElement.scrollWidth<=innerWidth));

  checkpoint = 'uncertain-compose';
  phase = 'explicit-actions-uncertain';
  await page.getByRole('navigation',{name:'Project navigation'}).getByRole('link',{name:'Inbox',exact:true}).click();
  await page.getByRole('button',{name:'New message',exact:true}).click();
  await page.getByLabel('Recipient worker ID',{exact:true}).fill(config.other_worker);
  await page.getByLabel('Message',{exact:true}).fill('Uncertain browser message');
  let committed, releaseSend;
  const committedSend = new Promise(resolve=>{committed=resolve;});
  const releaseResponse = new Promise(resolve=>{releaseSend=resolve;});
  let originalWire, retryWire, heldReceipt;
  await page.route(config.origin+prefix+'/messages',async route=>{
    if (route.request().method()!=='POST') {await route.continue();return;}
    const wire={key:route.request().headers()['idempotency-key'],body:route.request().postData(),worker:route.request().headers()['x-fc-worker']};
    if (originalWire) {retryWire=wire;await route.continue();return;}
    originalWire=wire;
    const response=await route.fetch();
    need(response.status()===201);
    heldReceipt=await response.json();committed();
    await releaseResponse;
    await route.abort('failed').catch(()=>{});
  });
  controlledMessageFailure=true;
  await page.getByRole('button',{name:'Send message',exact:true}).click();
  checkpoint = 'uncertain-commit';
  await committedSend;
  await page.getByRole('navigation',{name:'Project navigation'}).getByRole('link',{name:'Workers',exact:true}).click();
  await page.getByRole('navigation',{name:'Project navigation'}).getByRole('link',{name:'Inbox',exact:true}).click();
  releaseSend();
  checkpoint = 'uncertain-return';
  const retry = page.getByRole('button',{name:'Retry exact send',exact:true});
  if (!(await retry.count())) await page.getByRole('button',{name:'New message',exact:true}).click();
  await expect(retry).toBeEnabled();
  // Pop to the original root route: canceling the explicit discard prompt must
  // preserve this project and the original pending key/body, without a reload.
  checkpoint = 'uncertain-discard';
  const rootDelta=await page.evaluate(root=>history.state.idx-root,actionRootHistoryIndex);
  need(rootDelta>0);
  const exitDialog=page.waitForEvent('dialog');
  await page.evaluate(delta=>history.go(-delta),rootDelta);
  await (await exitDialog).dismiss();
  await expect(retry).toBeEnabled();
  need(new URL(page.url()).pathname===home+'/inbox');
  checkpoint = 'uncertain-retry';
  const retryResponse=page.waitForResponse(r=>r.request().method()==='POST' && new URL(r.url()).pathname===prefix+'/messages');
  await retry.click();
  const recovered=await retryResponse;
  need(recovered.status()===201 && (await recovered.json()).id===heldReceipt.id);
  need(JSON.stringify(originalWire)===JSON.stringify(retryWire));
  await page.getByRole('link',{name:'Open sent conversation',exact:true}).click();
  await page.getByText('Uncertain browser message',{exact:true}).waitFor();
  need(await page.getByText('Uncertain browser message',{exact:true}).count()===1);
  checkpoint = 'uncertain-disconnect';
  controlledMessageFailure=false;
  // Local teardown renders the connect button before the cross-tab cookie
  // lock admits the asynchronous logout. Prove the server's response before
  // counting the request or closing the browser context.
  const disconnectResponse = page.waitForResponse(response =>
    response.request().method() === 'DELETE' &&
    new URL(response.url()).origin === config.origin &&
    new URL(response.url()).pathname === prefix + '/browser-session',
  );
  await page.getByRole('button',{name:'Disconnect',exact:true}).click();
  const disconnected = await disconnectResponse;
  need(disconnected.status() === 200 && (await disconnected.json()).logged_out === true);
  await page.getByRole('button',{name:'Connect to project',exact:true}).waitFor();
  need(sessionPosts===2 && sessionDeletes===2 && actionWrites===7 && forbiddenWrites===0 && errors===0 && external===0);
  await context.close();
  phase = 'shared-cookie-switch'; checkpoint = 'two-tab-adoption-and-cleanup';
  await proveSharedCookieSwitch(browser, config.origin);
  await browser.close(); browser = undefined;
  await server.close(); server = undefined;
  console.log(JSON.stringify({state:'PASS', fixture_writes:fixtureWrites, session_posts:sessionPosts, session_deletes:sessionDeletes, action_writes:actionWrites, metadata_reconnect:true, injected_metadata_failures:injectedResponses, injected_console_errors:injectedConsoleErrors, ...metadataCounts}));
} catch (error) {
  // Only fixed categories leave this process; raw exception text may contain credentials.
  const failure_kind = classifyBrowserFailure(error);
  console.log(JSON.stringify({state:'FAIL', phase, checkpoint, failure_kind, ...diagnostics()}));
  process.exitCode = 1;
} finally {
  if (browser) await browser.close().catch(() => {});
  if (server) await server.close().catch(() => {});
}
