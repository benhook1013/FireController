import {
  chromium,
  expect,
} from "../../webapp/node_modules/@playwright/test/index.mjs";
import fs from "node:fs/promises";

let server;
let browser;
let phase = "configuration";
const timeout = 6000;
const report = {};
try {
  const config = JSON.parse(await fs.readFile(process.argv[2], "utf8"));
  const credential = (await fs.readFile(config.credential_file, "utf8")).trim();
  const reviewsPath = `/projects/${config.project}/reviews`;
  phase = "login";
  server = await chromium.launchServer({
    headless: true,
    ...(config.executable ? { executablePath: config.executable } : {}),
    timeout,
    proxy: { server: config.proxy, bypass: "127.0.0.1,localhost" },
    args: ["--disable-background-networking", "--no-first-run"],
  });
  console.log(
    JSON.stringify({ event: "browser_started", pid: server.process().pid }),
  );
  browser = await chromium.connect(server.wsEndpoint(), { timeout });
  const context = await browser.newContext({
    viewport: { width: 1440, height: 900 },
  });
  await context.route("**/*", (route) =>
    new URL(route.request().url()).origin === config.origin
      ? route.continue()
      : route.abort(),
  );
  const page = await context.newPage();
  page.setDefaultTimeout(timeout);
  await page.goto(config.origin + reviewsPath);
  await page.getByLabel("Project credential", { exact: true }).fill(credential);
  await page
    .getByRole("button", { name: "Connect to project", exact: true })
    .click();
  const list = page.locator("#review-queue-list");
  await expect(list.locator(".review-queue-row").first()).toBeVisible({
    timeout,
  });

  phase = "first-page";
  report.first_page_rows = await list.locator(".review-queue-row").count();
  report.first_page_merged = await list.locator(".review-row-merged").count();

  phase = "head-jump";
  await page.goto(config.origin + reviewsPath + "#review-queue-head");
  await page.waitForTimeout(1500);
  const head = page.locator("#review-pr-" + config.head);
  report.head_rendered = (await head.count()) === 1;
  report.scroll_y = await page.evaluate(() => scrollY);
  if (report.head_rendered) {
    const box = await head.boundingBox();
    report.head_top = box?.y;
    report.head_in_view = !!box && box.y >= 0 && box.y < 900;
  }
  report.top_row = await page.evaluate(() => {
    const rows = [...document.querySelectorAll(".review-queue-row")];
    return (
      rows.find((row) => row.getBoundingClientRect().bottom > 120)?.id ?? null
    );
  });
  report.pager = (
    await page.locator(".pager > span").first().textContent()
  )?.trim();

  phase = "previous-page";
  // Manual paging ends the head search: Previous stays on page 1.
  await page
    .getByRole("button", { name: "Previous review queue", exact: true })
    .click();
  await expect(page.locator(".pager > span").first()).toContainText("Page 1", {
    timeout,
  });
  await page.waitForTimeout(1000);
  report.after_previous = (
    await page.locator(".pager > span").first().textContent()
  )?.trim();
  await context.close();
  const pass =
    report.first_page_merged === 20 &&
    report.head_rendered &&
    report.head_in_view &&
    report.pager?.startsWith("Page 2") &&
    report.after_previous?.startsWith("Page 1");
  console.log(JSON.stringify({ ...report, state: pass ? "PASS" : "FAIL" }));
} catch (error) {
  console.log(
    JSON.stringify({
      ...report,
      state: "FAIL",
      phase,
      error: String(error).slice(0, 300),
    }),
  );
  process.exitCode = 1;
} finally {
  await browser?.close();
  await server?.close();
}
