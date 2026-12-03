import { chromium, expect } from '../../webapp/node_modules/@playwright/test/index.mjs';
import fs from 'node:fs/promises';

let server;
let browser;
let phase = 'configuration';
let removeCalls = 0;
let lastStatus = 0;
let lastError = '';
const timeout = 6000;
const assert = (condition) => {
  if (!condition) throw new Error('assertion');
};
try {
  const config = JSON.parse(await fs.readFile(process.argv[2], 'utf8'));
  const credential = (await fs.readFile(config.credential_file, 'utf8')).trim();
  const projectPath = `/projects/${config.project}`;
  const prefix = `/api/v1/projects/${config.project}/reviews`;
  const reviewsPath = projectPath + '/reviews';
  const api = async (path, options = {}) => {
    const response = await fetch(config.origin + prefix + path, {
      signal: AbortSignal.timeout(timeout),
      ...options,
      headers: {
        Authorization: 'Bearer ' + credential,
        'X-FC-Instance': config.instance,
        'X-FC-Worker': config.worker,
        ...options.headers,
      },
    });
    lastStatus = response.status;
    const value = await response.json();
    if (lastStatus !== (options.method === 'POST' ? 201 : 200)) {
      const code = value?.error?.code;
      if (typeof code === 'string' && /^[a-z_]{1,64}$/u.test(code)) lastError = code;
      throw new Error('fixture API status');
    }
    return value;
  };
  phase = 'login';
  server = await chromium.launchServer({
    headless: true,
    ...(config.executable ? { executablePath: config.executable } : {}),
    timeout,
    proxy: { server: config.proxy, bypass: '127.0.0.1,localhost' },
    args: ['--disable-background-networking', '--no-first-run'],
  });
  console.log(JSON.stringify({ event: 'browser_started', pid: server.process().pid }));
  browser = await chromium.connect(server.wsEndpoint(), { timeout });
  const context = await browser.newContext({ viewport: { width: 1150, height: 850 } });
  let external = 0;
  let pageErrors = 0;
  await context.route('**/*', async (route) => {
    if (new URL(route.request().url()).origin !== config.origin) {
      external++;
      await route.abort();
      return;
    }
    await route.continue();
  });
  const page = await context.newPage();
  page.setDefaultTimeout(timeout);
  page.setDefaultNavigationTimeout(timeout);
  page.on('pageerror', () => pageErrors++);
  await page.goto(config.origin + reviewsPath);
  await page.getByLabel('Project credential', { exact: true }).fill(credential);
  await page.getByRole('button', { name: 'Connect to project', exact: true }).click();
  const list = page.locator('#review-queue-list');
  const row = (number) => list.locator('#review-pr-' + number);
  await expect(row(config.retired)).toBeVisible({ timeout });
  const currentPath = new URL(page.url()).pathname;
  assert(currentPath.endsWith('/reviews'));

  phase = 'tail-result';
  await expect(row(config.entries)).toContainText('Synthetic queue PR ' + config.entries);
  await expect(row(config.merged)).toHaveClass(/review-row-merged/u);
  const checkResult = async (number) => {
    const details = page.getByRole('region', { name: `PR #${number} review rounds`, exact: true });
    await expect(details.locator('.review-history-row')).toHaveCount(1, { timeout });
    await details.getByRole('button', { name: 'Show findings for CodeRabbit CLI #1', exact: true }).click();
    await expect(details.getByText('Retained result for PR ' + number, { exact: true })).toBeVisible({ timeout });
  };
  await row(config.entries).getByRole('link', { name: `Review history for PR #${config.entries}`, exact: true }).click();
  await checkResult(config.entries);
  await page.goto(config.origin + currentPath);
  await expect(row(config.retired)).toBeVisible();

  phase = 'queue-remove';
  removeCalls++;
  const receipt = await api('/execution/queue/remove', {
    method: 'POST',
    headers: { 'Idempotency-Key': 'large-browser-retire-one', 'Content-Type': 'application/json' },
    body: JSON.stringify({ expected_configuration_revision: 1, pull_number: config.retired, reason: 'superseded' }),
  });
  assert(receipt.revision === 2);
  phase = 'queue-refresh';
  await page.getByRole('button', { name: 'Refresh visible data', exact: true }).click();
  await expect(row(config.retired)).toHaveCount(0, { timeout });
  await expect(row(config.entries)).toBeVisible();
  await expect(row(config.merged)).toHaveClass(/review-row-merged/u);

  phase = 'retired-api';
  const detail = await api('/pulls/' + config.retired);
  assert(detail.pull.number === config.retired && detail.pull.state === 'open' && detail.pull.run_count === 1);
  phase = 'retired-detail';
  await page.goto(config.origin + currentPath + '/pulls/' + config.retired);
  await expect(page.getByRole('list', { name: `PR #${config.retired} overview`, exact: true })).toContainText('Synthetic queue PR ' + config.retired);
  await checkResult(config.retired);

  phase = 'merged-history';
  await page.goto(config.origin + currentPath + '/history');
  await expect(row(config.merged)).toBeVisible({ timeout });
  const next = list.getByRole('button', { name: 'Next queue history', exact: true });
  const rows = list.locator('.review-row-merged');
  const mergedNumbers = [];
  for (let index = 1, last = config.merged; last > 0; index++) {
    const expected = Math.min(20, last);
    await expect(rows).toHaveCount(expected, { timeout });
    await expect(rows.first()).toHaveAttribute('id', 'review-pr-' + last, { timeout });
    mergedNumbers.push(...(await rows.evaluateAll((elements) => elements.map((el) => Number(el.id.slice('review-pr-'.length))))));
    last -= expected;
    if (last > 0) {
      await expect(next).toBeEnabled();
      await next.click();
    } else {
      await expect(next).toBeDisabled();
    }
    assert(index <= 12);
  }
  assert(mergedNumbers.length === config.merged && mergedNumbers.every((number, index) => number === config.merged - index));
  assert(pageErrors === 0 && external === 0);
  await context.close();
  await browser.close();
  browser = undefined;
  await server.close();
  server = undefined;
  console.log(JSON.stringify({ state: 'PASS', history_size: mergedNumbers.length, remove_calls: removeCalls }));
} catch {
  console.log(JSON.stringify({ state: 'FAIL', phase, remove_calls: removeCalls, api_status: lastStatus, api_error: lastError }));
  process.exitCode = 1;
} finally {
  if (browser) await browser.close().catch(() => {});
  if (server) await server.close().catch(() => {});
}
