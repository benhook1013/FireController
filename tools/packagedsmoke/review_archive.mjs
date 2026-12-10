import { chromium, expect } from '../../webapp/node_modules/@playwright/test/index.mjs';
import fs from 'node:fs/promises';

// Only disposable synthetic fixture inputs enter this driver. Never print
// request headers, credentials, captured response bodies or raw diagnostics.
let server, browser, releaseRefresh;
let phase = 'configuration';
let selectedProjectStatus = 0;
const need = value => { if (!value) { const error = new Error('assertion'); Error.captureStackTrace(error,need); throw error; } };
try {
  const config = JSON.parse(await fs.readFile(process.argv[2], 'utf8'));
  const [admin, token] = await Promise.all([config.admin_file, config.credential_file].map(async file => (await fs.readFile(file, 'utf8')).trim()));
  const number = Number(config.pull_number), count = Number(config.count);
  need(Number.isSafeInteger(number) && number > 0 && count === 123);
  const prefix = `/api/v1/projects/${config.project}`;
  const path = `/projects/${config.project}/reviews/pulls/${number}`;
  const archives = [], details = [], queueReads = [], controlReads = [], previewDemandChecks = [];
  let errors = 0, external = 0, forbiddenWrites = 0, sessionPosts = 0;
  phase = 'launch';
  server = await chromium.launchServer({ headless:true, ...(config.executable ? {executablePath:config.executable} : {}), timeout:5000, proxy:{server:config.proxy,bypass:'127.0.0.1,localhost'}, args:['--disable-background-networking','--no-first-run'] });
  console.log(JSON.stringify({event:'browser_started',pid:server.process().pid}));
  browser = await chromium.connect(server.wsEndpoint(),{timeout:5000});
  const contexts = [];
  const connect = async (name,snapshot) => {
    // Independent cookie/storage jars keep both explicit fixture logins and
    // prevent intentional same-context recovery from bypassing the second.
    const context = await browser.newContext({viewport:{width:390,height:900}});
    contexts.push(context);
    await context.route('**/*',async route => { if (new URL(route.request().url()).origin !== config.origin) { await route.abort(); return; } await route.continue(); });
    const page = await context.newPage(); page.setDefaultTimeout(5000); page.setDefaultNavigationTimeout(5000);
    const projectAdoption = /^\/api\/v1\/projects\/[^/]+\/browser-session\/adopt$/u;
    let connected = false;
    page.on('pageerror',() => errors++);
    page.on('console', message => {
      if (message.type() === 'error' && (connected || !message.text().includes('status of 401'))) errors++;
    });
    page.on('response', response => {
      // A fresh private browser context has no shared sign-in to adopt.
      if (!connected && response.status() === 401 && projectAdoption.test(new URL(response.url()).pathname)) return;
      if (response.status() >= 400) errors++;
    });
    page.on('request',request => {
      const url = new URL(request.url());
      if (url.origin !== config.origin) { external++; return; }
      if (url.pathname === prefix+'/reviews/queue') queueReads.push({view:url.searchParams.get('view'),limit:Number(url.searchParams.get('limit')),cursor:url.searchParams.get('cursor')});
      if (url.pathname === prefix+'/reviews/fronts' || url.pathname === prefix+'/reviews/rounds/progress') controlReads.push(url.pathname);
      if (request.method() !== 'GET') {
        if (url.pathname === prefix+'/browser-session' && request.method() === 'POST') sessionPosts++;
        else if (!(url.pathname === prefix+'/browser-session' && request.method() === 'DELETE') &&
                 !(url.pathname === prefix+'/browser-session/renew' && request.method() === 'POST') &&
                 !(request.method() === 'POST' && projectAdoption.test(url.pathname))) forbiddenWrites++;
      }
      const detail = url.pathname.match(/\/reviews\/runs\/(review_run_[a-f0-9]{32})$/u);
      if (detail) {
        details.push({name,id:detail[1],snapshot:url.searchParams.get('snapshot')});
        if (url.searchParams.get('view') !== 'display') errors++;
        if (!/^review_snapshot_[a-f0-9]{32}$/u.test(url.searchParams.get('snapshot') ?? '')) errors++;
      }
      const match = url.pathname.match(/\/reviews\/pulls\/[1-9][0-9]*\/(runs|attempts)$/u);
      if (match) {
        const limit = Number(url.searchParams.get('limit'));
        const view = url.searchParams.get('view'), channel = url.searchParams.get('channel');
        // Lane previews read one channel's timeline; the history section reads every channel's.
        archives.push({name,pull:Number(url.pathname.split('/').at(-2)),feed:match[1],snapshot:url.searchParams.get('snapshot'),cursor:url.searchParams.get('cursor'),limit,view,channel});
        const bounded = match[1] === 'attempts' ? limit === 20 && view === null && channel === null : channel === null ? view === 'timeline' && limit === 25 : view === 'timeline' && Number.isInteger(limit) && limit >= 1 && limit <= 100 && ['cli','hosted','manual','subagent'].includes(channel);
        if (!bounded || !/^review_snapshot_[a-f0-9]{32}$/u.test(url.searchParams.get('snapshot') ?? '')) errors++;
        // Six is the pre-measurement/mobile demand. Every other preview limit
        // must match an actual lane, not an arbitrary larger archive page.
        if (match[1] === 'runs' && channel !== null && limit !== 6) previewDemandChecks.push(page.locator('.review-lane').evaluateAll((lanes,requested) => lanes.some(lane => { const style=getComputedStyle(lane), width=lane.clientWidth-parseFloat(style.paddingLeft)-parseFloat(style.paddingRight); return Math.min(100,innerWidth<=650?6:Math.max(1,Math.floor((width+5)/81))) === requested; }),limit).catch(()=>false));
      }
    });
    await page.goto(config.origin+path+(snapshot ? `?snapshot=${snapshot}` : ''));
    // The project-scoped sign-in form already binds this deep link's project.
    await page.getByLabel('Project credential',{exact:true}).fill(token);
    // Buffer this same project response before delivering it to the browser.
    // Chromium may retire a response's inspector body during canonical navigation;
    // that must not turn a successful login into an observer-only smoke failure.
    let identity, identityStatus;
    await page.route(config.origin+prefix, async route => {
      const response = await route.fetch({timeout:5000,maxRedirects:0,maxRetries:0});
      identityStatus = response.status(); identity = await response.json();
      await route.fulfill({response});
    }, {times:1});
    await page.getByRole('button',{name:'Connect to project',exact:true}).click();
    await expect.poll(() => identityStatus).toBe(200);
    connected = true;
    selectedProjectStatus=identityStatus;
    need(identity.id === config.project && typeof identity.handle === 'string' && identity.handle.length > 0);
    const home = `/projects/${encodeURIComponent(identity.handle)}`, canonicalPath = `${home}/reviews/pulls/${number}`;
    await expect(page).toHaveURL(config.origin+canonicalPath+(snapshot ? `?snapshot=${snapshot}` : ''));
    const rounds = page.locator('.main-content').getByRole('region',{name:`PR #${number} review rounds`,exact:true});
    const attempts = page.getByRole('region',{name:`PR #${number} attempts`,exact:true});
    await rounds.waitFor(); await attempts.waitFor();
    await expect(page.locator('.review-detail-overview .review-diff')).toHaveText('Based on main, 0 files, +0 / −0 lines');
    await expect(page.locator('.review-detail-overview .review-state-draft')).toHaveText('Draft');
    await attempts.locator('summary').click();
    await expect.poll(() => rounds.locator('.review-history-row').count()).toBe(25);
    await expect.poll(() => attempts.locator('li').count()).toBe(20);
    await expect(rounds.locator('.review-timeline')).toHaveCount(1);
    need(await rounds.locator('.review-lanes').count() === 0);
    await expect(rounds.locator('.review-history-kind')).toHaveText(Array.from({length:25},(_,i)=>`CodeRabbit CLI #${count-24+i}`));
    await expect(rounds.locator('.section-heading')).toContainText(`${count} runs`);
    const continuation = rounds.locator('.review-timeline-continuation');
    await expect(continuation).toContainText(`25 of ${count} rounds`);
    need(await rounds.evaluate(section => section.querySelector('.review-timeline-continuation').compareDocumentPosition(section.querySelector('.review-timeline')) & Node.DOCUMENT_POSITION_FOLLOWING));
    need(await page.locator('.review-detail-overview').getByText(`${count} runs · ${count} attempts`,{exact:true}).count() === 0);
    const stored = await page.evaluate(() => JSON.stringify({session:{...sessionStorage},local:{...localStorage}}));
    need(!stored.includes(token) && !stored.includes(admin));
    return {page,rounds,attempts,name,snapshot,home,path:canonicalPath};
  };
  const requests = (view,feed) => archives.filter(item => item.name === view.name && item.feed === feed && (feed !== 'runs' || (item.view === 'timeline' && item.channel === null)) && (!view.snapshot || item.snapshot === view.snapshot));
  const more = async (view,feed,shown) => {
    const section = feed === 'runs' ? view.rounds : view.attempts;
    const before = requests(view,feed).length;
    await section.getByRole('button',{name:feed === 'runs' ? 'Load earlier rounds' : 'Load more attempts',exact:true}).click();
    await expect.poll(() => section.locator(feed === 'runs' ? '.review-history-row' : 'li').count()).toBe(shown);
    need(requests(view,feed).length === before+1);
    if (feed === 'runs') {
      await expect(section.locator('.section-heading')).toContainText(`${count} runs`);
      await expect(section.locator('.review-history-kind')).toHaveText(Array.from({length:shown},(_,i)=>`CodeRabbit CLI #${count-shown+1+i}`));
      if(shown<count) await expect(section.locator('.review-timeline-continuation')).toContainText(`${shown} of ${count} rounds`);
    }
  };
  // The real head summary shares the archive fixture. Check rendered geometry,
  // not CSS declarations: a no-overflow page can still crush one round into
  // a character-wide column through inherited mobile grid styles.
  const readableMergeHead = async page => {
    const original = page.viewportSize();
    try {
      const head = page.getByRole('region',{name:'Review queue head',exact:true});
      await head.waitFor();
      const pills = head.locator('a.review-round-pill');
      await expect(pills).toHaveCount(6); // Initial mobile view retains its six-pill grid.
      await expect(head.getByRole('region',{name:'CLI CodeRabbit',exact:true}).locator('.review-lane-heading')).toContainText(`${Number(config.count)} runs`);
      for (const width of [1440,390,320]) {
        await page.setViewportSize({width,height:900});
        const lane = head.getByRole('region',{name:'CLI CodeRabbit',exact:true});
        const capacity = await lane.evaluate(element => { const style=getComputedStyle(element), width=element.clientWidth-parseFloat(style.paddingLeft)-parseFloat(style.paddingRight); return innerWidth<=650?6:Math.max(1,Math.floor((width+5)/81)); });
        await expect(pills).toHaveCount(Math.min(count,capacity));
        need(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth));
        const geometry = await head.evaluate(element => {
          const rect = node => { const box=node.getBoundingClientRect();return {left:box.left,right:box.right,top:box.top,bottom:box.bottom,width:box.width}; };
          const lineCount = node => { const range=document.createRange();range.selectNodeContents(node);return new Set([...range.getClientRects()].filter(box=>box.width>0&&box.height>0).map(box=>Math.round(box.top))).size; };
          const identity=document.querySelector('.project-identity');
          const project=identity.querySelector('.hero-project');
          const container=element.closest('.delivery-hero');
          const link=element.querySelector('[aria-label="Jump to review queue"]');
          const linkStyle=getComputedStyle(link);
          return {head:rect(element),row:rect(element.querySelector('.review-queue-row')),identity:rect(identity),project:rect(project),container:rect(container),square:getComputedStyle(container).borderTopLeftRadius === '0px' && getComputedStyle(element).borderTopLeftRadius === '0px',roundedPills:[...element.querySelectorAll('.review-round-pill')].every(pill=>parseFloat(getComputedStyle(pill).borderTopLeftRadius)>0),link:rect(link),linkText:link.textContent,linkChildren:link.childElementCount,linkWeight:linkStyle.fontWeight,linkFamily:linkStyle.fontFamily,linkDecoration:linkStyle.textDecorationLine,joined:getComputedStyle(container).gap === 'normal' || getComputedStyle(container).gap === '0px',twoTone:getComputedStyle(element).backgroundColor !== getComputedStyle(container).backgroundColor || getComputedStyle(element).backgroundImage !== 'none',groups:[...element.querySelectorAll('.review-lane')].map(rect),pills:[...element.querySelectorAll('a.review-round-pill')].filter(pill=>pill.getClientRects().length>0).map(pill=>({pill:rect(pill),stats:rect(pill.querySelector('strong')),date:rect(pill.querySelector('time')),statsLines:lineCount(pill.querySelector('strong')),dateLines:lineCount(pill.querySelector('time')),text:pill.querySelector('strong').textContent,dateText:pill.querySelector('time').textContent}))};
        });
        if(config.proof_directory){await fs.mkdir(config.proof_directory,{recursive:true,mode:0o700});await fs.writeFile(config.proof_directory+'/merge-head-geometry.json',JSON.stringify({width,head:geometry.head,row:geometry.row,link:geometry.link,weight:geometry.linkWeight,family:geometry.linkFamily,pills:geometry.pills.map(item=>({pill:item.pill,stats:item.stats,date:item.date,statsLines:item.statsLines,dateLines:item.dateLines}))}),{mode:0o600});}
        need(geometry.groups.length === 2 && geometry.pills.length === Math.min(count,capacity));
        need(geometry.joined && geometry.twoTone && geometry.square && geometry.roundedPills);
        need(Math.abs((geometry.project.top+geometry.project.bottom)-(geometry.identity.top+geometry.identity.bottom)) <= 2);
        need(geometry.linkText === 'Review queue ↗' && geometry.linkChildren === 0 && geometry.linkWeight === '700' && geometry.linkFamily === 'ui-sans-serif, system-ui, sans-serif' && geometry.linkDecoration.includes('underline'));
        need(geometry.row.left >= geometry.head.left && geometry.row.right <= geometry.head.right && geometry.row.top >= geometry.head.top && geometry.row.bottom <= geometry.head.bottom);
        need(geometry.link.right <= geometry.row.right && geometry.row.right-geometry.link.right <= 32 && geometry.link.bottom <= geometry.row.bottom && geometry.row.bottom-geometry.link.bottom <= 32);
        if (width === 1440) { need(new Set(geometry.pills.map(item=>Math.round(item.pill.top))).size === 1); need(Math.abs(geometry.head.top-geometry.identity.top) <= 1 && Math.abs(geometry.head.left-geometry.identity.right) <= 1); }
        else {
          // A phone must not retain the desktop panel's empty vertical space.
          // Allow taller actual content without fixing one exact CSS height.
          need(geometry.identity.bottom-geometry.identity.top <= Math.max(200,geometry.project.bottom-geometry.project.top+4));
          need(Math.abs(geometry.head.left-geometry.identity.left) <= 1 && Math.abs(geometry.head.right-geometry.identity.right) <= 1 && geometry.head.top >= geometry.identity.bottom);
          need(geometry.groups[1].top >= geometry.groups[0].bottom && Math.abs(geometry.groups[0].left-geometry.groups[1].left) <= 1 && Math.abs(geometry.groups[0].right-geometry.groups[1].right) <= 1);
        }
        for (const item of geometry.pills) {
          need(item.text === '0/0/0' && /^(?:Just now|Future date|\d+m ago|\d+h \d+m ago|\d+d \d+h ago)$/u.test(item.dateText));
          need(item.pill.width >= Math.max(item.stats.width,item.date.width)+16 && item.statsLines === 1 && item.dateLines === 1);
          need(item.stats.left >= item.pill.left && item.stats.right <= item.pill.right && item.date.left >= item.pill.left && item.date.right <= item.pill.right);
        }
      }
    } finally { await page.setViewportSize(original); }
  };
  phase = 'current-first-pages';
  const current = await connect('current');
  await readableMergeHead(current.page);
  need(requests(current,'runs').length === 1 && requests(current,'attempts').length === 1);
  need(details.length === 0); // Summary rendering does not collect every finding body.
  await more(current,'runs',50); await more(current,'attempts',40);
  phase = 'pinned-first-pages';
  const pinned = await connect('pinned',config.snapshot);
  need(requests(pinned,'runs').length === 1 && requests(pinned,'attempts').length === 1);
  await new Promise(resolve => setTimeout(resolve,100));
  need(requests(pinned,'runs').length === 1 && requests(pinned,'attempts').length === 1);
  need(details.length === 0);
  phase = 'inline-empty-findings';
  const pinnedRow = pinned.rounds.locator(`[data-run-id="${config.first_run_id}"]`);
  await pinnedRow.getByRole('button', {name:'Show findings for CodeRabbit CLI #123',exact:true}).click();
  await pinnedRow.getByText('No findings reported for this run.', {exact:true}).waitFor();
  need(details.length === 1 && details[0].name === 'pinned' && details[0].id === config.first_run_id && details[0].snapshot === config.snapshot);
  need(new URL(pinned.page.url()).pathname === pinned.path);
  await pinnedRow.getByRole('button', {name:'Hide findings for CodeRabbit CLI #123',exact:true}).click();
  need(await pinnedRow.locator('.review-history-findings').count() === 0 && details.length === 1);

  phase = 'metadata-refresh';
  // Hold the replacement summaries after the new queue metadata arrives.
  // Detailed history keeps its original links while the current hero can
  // render the new, complete queue preview immediately.
  const refreshGate = new Promise(resolve => { releaseRefresh = resolve; });
  let heldRefreshReads = 0;
  const refreshPattern = config.origin+prefix+`/reviews/pulls/${number}/*`;
  await current.page.route(refreshPattern, async route => {
    const url = new URL(route.request().url());
    if (!/\/(runs|attempts)$/u.test(url.pathname) || url.searchParams.get('snapshot') === config.snapshot) return route.fallback();
    const response = await route.fetch();
    heldRefreshReads++;
    await refreshGate;
    await route.fulfill({response});
  });
  const raw = await fs.readFile(config.new_observation_file,'utf8'); need(Buffer.byteLength(raw) <= 256<<10);
  const response = await fetch(config.origin+prefix+'/reviews/observations',{method:'POST',headers:{Authorization:'Bearer '+admin,'X-FC-Instance':config.instance,'X-FC-Worker':config.worker,'Idempotency-Key':'packaged-archive-new-observation','Content-Type':'application/json'},body:raw,signal:AbortSignal.timeout(5000)});
  need(response.status === 201); await response.arrayBuffer();
  await current.page.locator('.review-detail-overview').getByRole('heading',{name:`#${number} Current archive metadata`,exact:true}).waitFor();
  await expect.poll(() => heldRefreshReads).toBeGreaterThanOrEqual(2);
  await expect(current.rounds.locator('.review-history-row')).toHaveCount(50);
  await expect(current.attempts.locator('li')).toHaveCount(40);
  const currentHero = current.page.locator('.delivery-merge-head');
  await expect(currentHero.locator('a.review-round-pill')).toHaveCount(1);
  await expect(currentHero.getByRole('link',{name:/^Open cli run current-only-run:/u})).toHaveCount(1);
  await expect(current.page.locator('.delivery-merge-head .review-round-placeholder')).toHaveCount(0);
  need(await current.rounds.locator('.review-history-details-link').evaluateAll((links,snapshot)=>links.every(link=>new URL(link.href).searchParams.get('snapshot')===snapshot),config.snapshot));
  releaseRefresh(); releaseRefresh=undefined;
  await current.page.unrouteAll({behavior:'wait'});
  await expect.poll(() => current.rounds.locator('.review-history-row').count()).toBe(1);
  await expect.poll(() => current.attempts.locator('li').count()).toBe(1);
  await current.page.locator('.review-detail-overview').getByRole('heading',{name:`#${number} Current archive metadata`,exact:true}).waitFor();
  await expect(current.rounds.locator('.review-history-kind')).toHaveText('CodeRabbit CLI #1');
  await expect(current.rounds.getByRole('link',{name:'Open CodeRabbit CLI #1 run details',exact:true})).toHaveCount(1);
  need(await current.attempts.getByText('current-only-attempt',{exact:true}).count() === 1);
  need(await current.rounds.getByRole('button',{name:'Load earlier rounds',exact:true}).count() === 0);
  need(await current.attempts.getByRole('button',{name:'Load more attempts',exact:true}).count() === 0);
  need(requests(current,'runs').filter(item => item.snapshot !== config.snapshot).length === 1);
  need(requests(current,'attempts').filter(item => item.snapshot !== config.snapshot).length === 1);
  phase = 'inline-current-findings';
  const routed = current.page.getByRole('region', {name:`PR #${number} routed findings`,exact:true});
  await expect(routed.getByRole('heading', {name:'Routed Findings',exact:true})).toBeVisible();
  await expect(routed).toContainText('Synthetic routed follow-up');
  await expect(routed.locator('.review-routed-count-open')).toHaveText('Open: 1');
  const routedToggle = routed.getByRole('button', {name:'Synthetic routed follow-up',exact:true});
  const routedEvidence = routed.getByRole('heading', {name:'Original evidence',exact:true});
  await expect(routedToggle).toHaveAttribute('aria-expanded','false');
  await expect(routedEvidence).toBeHidden();
  await routedToggle.click();
  await expect(routedToggle).toHaveAttribute('aria-expanded','true');
  await expect(routedEvidence).toBeVisible();
  await routedToggle.click();
  await expect(routedToggle).toHaveAttribute('aria-expanded','false');
  await expect(routedEvidence).toBeHidden();
  const currentRow = current.rounds.locator('.review-history-row');
  need(details.length === 1);
  await expect(currentRow.locator('.review-history-counts > span').first()).toHaveText('Found: 1');
  await expect(currentRow.locator('.review-count-accepted')).toHaveText('Accepted: 0/0/0');
  await expect(currentRow.locator('.review-history-counts > span').last()).toHaveText('Routed: 0');
  await currentRow.getByRole('button', {name:'Show findings for CodeRabbit CLI #1', exact:true}).click();
  await currentRow.getByRole('heading', {name:'Inline retained finding', exact:true}).waitFor();
  const finding = currentRow.locator('.review-finding-compact');
  await expect(finding.locator('.review-severity-low')).toHaveText('Minor');
  await expect(finding.locator('.review-finding-compact-rationale strong')).toHaveText('inline detail');
  await expect(finding.locator('.review-finding-compact-rationale li')).toHaveText('Kept in this PR');
  await expect(finding.locator('.review-finding-compact-decision')).toContainText('Reviewed source proof.');
  const disclosures = finding.locator(':scope > details');
  await expect(disclosures).toHaveCount(3);
  need(await disclosures.evaluateAll(items=>items.every(item=>!item.open)));
  const full = finding.locator('.review-finding-disclosure:not(.review-finding-technical):not(.review-finding-raw)');
  await full.locator('summary').click();
  await expect(full.locator('strong')).toHaveText('inline detail');
  await expect(full.locator('li')).toHaveText('Kept in this PR');
  const technical = finding.locator('.review-finding-technical');
  need(await technical.locator('dl').isVisible() === false);
  await technical.locator('summary').click();
  await expect(technical.getByText('Fixture reviewer',{exact:true})).toBeVisible();
  const originalFields = finding.locator('.review-finding-raw');
  need(await originalFields.locator('pre').isVisible() === false);
  await originalFields.locator('summary').click();
  await expect(originalFields.locator('pre')).toContainText('"severity": "low"');
  await expect(originalFields.locator('pre')).toContainText('Useful **inline detail**');
  need(await currentRow.locator('.review-history-findings img').count() === 0 && await currentRow.locator('.review-history-findings a[href^="javascript:"]').count() === 0);
  need(details.length === 2 && details[1].name === 'current' && details[1].snapshot !== config.snapshot && new URL(current.page.url()).pathname === current.path);
  await expect(current.page.locator('.review-detail-overview .review-diff')).toHaveText('Based on main, 73 files, +6,160 / −136 lines');
  need(await current.page.locator('.review-detail-overview .review-state-draft').count() === 0);
  await expect(pinned.page.locator('.review-detail-overview .review-diff')).toHaveText('Based on main, 0 files, +0 / −0 lines');
  await expect(pinned.page.locator('.review-detail-overview .review-state-draft')).toHaveText('Draft');
  if (config.proof_directory) {
    await fs.mkdir(config.proof_directory, {recursive:true});
    for (const width of [1440,390,320]) {
      await current.page.setViewportSize({width,height:900});
      need(await current.page.evaluate(() => document.documentElement.scrollWidth <= innerWidth));
      await current.page.screenshot({path:`${config.proof_directory}/expanded-history-${width}.png`,fullPage:true});
    }
    await current.page.setViewportSize({width:390,height:900});
  }

  await currentRow.getByRole('button', {name:'Hide findings for CodeRabbit CLI #1', exact:true}).click();
  need(await currentRow.locator('.review-history-findings').count() === 0 && details.length === 2);
  await currentRow.getByRole('button', {name:'Show findings for CodeRabbit CLI #1', exact:true}).click();
  await expect(currentRow.getByRole('heading', {name:'Inline retained finding', exact:true})).toBeVisible();
  need(details.length === 2 && await currentRow.locator('[aria-busy="true"]').count() === 0);
  await currentRow.getByRole('button', {name:'Hide findings for CodeRabbit CLI #1', exact:true}).click();

  phase = 'recent-queue';
  const reviewPath = `${current.home}/reviews`;
  await current.page.getByRole('navigation', {name:'Project navigation'}).getByRole('link', {name:'Review queue', exact:true}).click();
  await expect.poll(() => {
    const url = new URL(current.page.url());
    return url.pathname + url.hash;
  }).toBe(`${current.home}#review-queue`);
  const queue = current.page.locator('#review-queue');
  await expect(queue.locator('.review-queue-row')).toHaveCount(5);
  need(JSON.stringify(await queue.locator('.review-queue-row').evaluateAll(rows=>rows.map(row=>row.id))) === JSON.stringify(['review-pr-204','review-pr-203','review-pr-206','review-pr-123','review-pr-205']));
  await expect(queue.locator('.review-count-key')).toContainText('last 48 hours and the latest two known merges');
  const provenance = queue.locator('.review-technical-details');
  need(await provenance.getAttribute('open') === null);
  need(await provenance.locator('dl').isVisible() === false && !(await provenance.innerText()).includes('As of'));
  const technicalReads=queueReads.length;
  await provenance.getByLabel('Technical details',{exact:true}).click();
  await expect(provenance.getByText('Snapshot origin timestamp',{exact:true})).toBeVisible();
  await expect(provenance.getByText('Saved locally',{exact:true})).toBeVisible();
  await current.page.keyboard.press('Escape');
  need(await provenance.getAttribute('open') === null && queueReads.length===technicalReads);
  need(await queue.locator('.review-pull-heading .badge').count() === 0);
  need(await queue.locator('.review-pull-facts').getByText('Open',{exact:true}).count() === 0);
  for (const merged of [203,204,206]) {
    const facts = queue.locator(`#review-pr-${merged} .review-pull-facts`);
    await expect(facts.locator(':scope > .review-state-merged')).toHaveCount(1);
    await expect(facts.locator(':scope > .review-state-merged')).toHaveText('Merged');
    await expect(facts.locator('.review-ci')).toHaveCount(0);
    need(await facts.locator('.review-mergeability').count()===0);
  }
  need(await queue.locator('#review-pr-205 .review-pull-facts > .badge:not(.review-fact-pill)').count() === 0);
  await expect(queue.locator('#review-pr-205 .review-ci')).toHaveText('Required CI: Success');
  const successColor = await queue.locator('#review-pr-205 .review-ci').evaluate(element => getComputedStyle(element).backgroundColor);
  await expect(queue.locator('#review-pr-205 .review-mergeability')).toHaveText('Merge: Unknown');
  need(await queue.locator('.review-queue-panel').evaluate(panel=>getComputedStyle(panel).borderTopLeftRadius === '0px'));
  const attention = current.page.getByRole('region', {name:'Routed findings requiring attention',exact:true});
  await expect(attention).toContainText('Synthetic routed follow-up');
  const attentionToggle = attention.getByRole('button',{name:'Synthetic routed follow-up',exact:true});
  await expect(attentionToggle).toHaveAttribute('aria-expanded','false');
  await expect(attention.getByText('Unassigned work remains unresolved and trackable. It does not block source reviews; merging still requires manual approval.',{exact:true})).toBeHidden();
  await attentionToggle.click();
  await expect(attentionToggle).toHaveAttribute('aria-expanded','true');
  await expect(attention.getByText('Unassigned work remains unresolved and trackable. It does not block source reviews; merging still requires manual approval.',{exact:true})).toBeVisible();
  await attentionToggle.click();
  await expect(attentionToggle).toHaveAttribute('aria-expanded','false');
  await expect(attention.locator('.review-routed-attention-reason')).toBeHidden();
  await current.page.setViewportSize({width:1440,height:900});
  const workerHeads = await current.page.locator('.delivery-lane-heading').evaluateAll(heads=>heads.slice(0,3).map(head=>({height:head.getBoundingClientRect().height,nameTop:head.querySelector('h3').getBoundingClientRect().top-head.getBoundingClientRect().top,paused:!!head.querySelector('.worker-presence-paused > summary')})));
  need(workerHeads.length===3 && workerHeads[0].paused);
  need(workerHeads.every(head=>Math.abs(head.height-workerHeads[0].height)<1 && Math.abs(head.nameTop-workerHeads[0].nameTop)<1));
  if (config.proof_directory) for (const width of [1440,390]) {
    await current.page.setViewportSize({width,height:900});
    need(await current.page.evaluate(()=>document.documentElement.scrollWidth <= innerWidth));
    await current.page.screenshot({path:`${config.proof_directory}/recent-queue-${width}.png`,fullPage:true});
  }
  phase = 'merged-history';
  const controlsBefore = controlReads.length;
  await queue.locator('.delivery-section-heading').getByRole('link',{name:'Queue history ↗',exact:true}).click();
  await expect(queue.getByRole('heading',{name:'Queue history',exact:true})).toBeVisible();
  await expect(queue.locator('.review-queue-row')).toHaveCount(5);
  need(JSON.stringify(await queue.locator('.review-queue-row').evaluateAll(rows=>rows.map(row=>row.id))) === JSON.stringify(['review-pr-206','review-pr-203','review-pr-202','review-pr-201','review-pr-204']));
  await expect(queue.locator('#review-pr-201 .review-round-pill')).toHaveCount(1);
  need(controlReads.length === controlsBefore);
  need(queueReads.every(read=>read.limit === 20 && read.cursor === null && (read.view === 'recent' || read.view === 'merged')));
  need(queueReads.filter(read=>read.view === 'merged').length === 1);
  await expect(queue.getByRole('link',{name:'Back to review queue ↗',exact:true})).toHaveAttribute('href',reviewPath);
  // The server must serve this route on a direct reload, before the SPA runs.
  const reloaded = await current.page.reload();
  need(reloaded.status() === 200 && reloaded.headers()['content-type'].startsWith('text/html'));
  await expect(queue.locator('.review-queue-row')).toHaveCount(5);
  need(JSON.stringify(await queue.locator('.review-queue-row').evaluateAll(rows=>rows.map(row=>row.id))) === JSON.stringify(['review-pr-206','review-pr-203','review-pr-202','review-pr-201','review-pr-204']));
  // A fresh application also re-reads the current hero's two shared controls.
  await expect.poll(() => controlReads.length).toBe(controlsBefore + 2);
  need(queueReads.filter(read=>read.view === 'merged').length === 2);
  if (config.proof_directory) for (const width of [1440,390]) {
    await current.page.setViewportSize({width,height:900});
    need(await current.page.evaluate(()=>document.documentElement.scrollWidth <= innerWidth));
    await current.page.screenshot({path:`${config.proof_directory}/merged-queue-${width}.png`,fullPage:true});
  }
  await queue.locator('#review-pr-201').getByRole('link',{name:'Review history for PR #201',exact:true}).click();
  const original = current.page.locator('.main-content').getByRole('region',{name:'PR #201 review rounds',exact:true});
  await original.getByRole('button',{name:'Show findings for CodeRabbit CLI #1',exact:true}).click();
  await expect(original.getByRole('heading',{name:'Original merged finding',exact:true})).toBeVisible();
  await expect(original.locator('.review-finding-compact-rationale strong')).toHaveText('retained evidence');
  await original.locator('.review-finding-technical > summary').click();
  await expect(original.locator('.review-finding-technical')).toContainText('Original retained reviewer');
  need(details.length === 3 && details[2].snapshot !== config.snapshot);

  need(await pinned.rounds.locator('.review-history-row').count() === 25 && await pinned.attempts.locator('li').count() === 20);

  phase = 'pinned-continuation';
  for (const shown of [50,75,100,123]) await more(pinned,'runs',shown);
  for (const shown of [40,60,80,100,120,123]) await more(pinned,'attempts',shown);
  need(requests(pinned,'runs').every(item => item.snapshot === config.snapshot));
  need(requests(pinned,'attempts').every(item => item.snapshot === config.snapshot));
  const links = await pinned.rounds.locator('.review-history-details-link').evaluateAll(elements => elements.map(element => element.getAttribute('href')));
  need(new Set(links).size === count && links.at(-1).includes(config.first_run_id) && links[0].includes(config.tail_run_id));
  need(await pinned.attempts.getByText(config.first_attempt_id,{exact:true}).count() === 1);
  const shared = pinned.attempts.locator('li').filter({hasText:config.tail_attempt_id});
  need(await shared.count() === 2 && await shared.getByText(config.source_a,{exact:true}).count() === 1 && await shared.getByText(config.source_b,{exact:true}).count() === 1);
  need(await pinned.rounds.getByRole('button',{name:'Load earlier rounds',exact:true}).count() === 0);
  need(await pinned.attempts.getByRole('button',{name:'Load more attempts',exact:true}).count() === 0);
  for (const view of [current,pinned]) need(await view.page.evaluate(() => document.documentElement.scrollWidth <= innerWidth));
  // The pinned detail keeps its original snapshot. The current hero has
  // the one completed round in the queue response and needs no archive read.
  const pinnedCurrentHero = archives.filter(item => item.name === pinned.name && item.feed === 'runs' && item.channel === 'cli' && item.snapshot !== config.snapshot);
  need(pinnedCurrentHero.length === 0);
  await expect(pinned.page.locator('.delivery-merge-head').getByRole('link',{name:/^Open cli run current-only-run:/u})).toHaveCount(1);
  // Reload restores the current hero and may invalidate its first page once
  // when the live workspace snapshot arrives. Neither read follows a cursor.
  const previews = archives.filter(item=>item.feed === 'runs' && item.channel !== null);
  need((await Promise.all(previewDemandChecks)).every(Boolean));
  // All fixture rounds completed: each width-sized preview is one first page.
  // At most one reload/current-snapshot invalidation may repeat a cached key.
  need(previews.every(item=>item.cursor === null));
  const previewKeys = new Map();
  for (const item of previews) { const key=JSON.stringify([item.name,item.pull,item.snapshot,item.channel,item.limit]); previewKeys.set(key,(previewKeys.get(key) ?? 0)+1); }
  need([...previewKeys.values()].every(reads=>reads<=2));
  const explicit = archives.filter(item=>item.feed === 'attempts' || item.channel === null);
  const explicitKey = item=>JSON.stringify([item.name,item.pull,item.feed,item.snapshot === config.snapshot ? 'original' : 'current',item.cursor !== null]);
  const explicitPages = new Map();
  for (const item of explicit) { const key=explicitKey(item); explicitPages.set(key,(explicitPages.get(key) ?? 0)+1); }
  // Pin each resource, snapshot and first/continuation page count. PR201 has
  // one retained run and no attempts, so its explicit detail adds one read.
  const expectedPages = [
    ['current',number,'runs','original',false,1], ['current',number,'runs','original',true,1],
    ['current',number,'attempts','original',false,1], ['current',number,'attempts','original',true,1],
    ['current',number,'runs','current',false,1], ['current',number,'attempts','current',false,1],
    ['pinned',number,'runs','original',false,1], ['pinned',number,'runs','original',true,4],
    ['pinned',number,'attempts','original',false,1], ['pinned',number,'attempts','original',true,6],
    ['current',201,'runs','current',false,1],
  ];
  need(explicitPages.size === expectedPages.length && expectedPages.every(row=>explicitPages.get(JSON.stringify(row.slice(0,5))) === row[5]));
  need(explicit.length === 19 && archives.length === explicit.length+previews.length);
  need(errors === 0 && external === 0 && forbiddenWrites === 0 && sessionPosts === 2 && details.length === 3);
  const verifiedArchiveRequests = archives.length;
  phase = 'queue-pagination';
  const queueRoute = '**/reviews/queue?*';
  const progressRoute = '**/reviews/rounds/progress?*';
  const frontsRoute = config.origin+prefix+'/reviews/fronts';
  let resolvePaginationSource;
  const paginationSource = new Promise(resolve => { resolvePaginationSource = resolve; });
  let updateQueueHead = false, updateQueueFinding = false;
  const paginateQueue = async route => {
    const url = new URL(route.request().url());
    if (url.searchParams.get('view') !== 'recent') { await route.continue(); return; }
    const second = url.searchParams.get('cursor') === 'mobile-page-two';
    url.searchParams.delete('cursor');
    const response = await route.fetch({url:url.toString()});
    const data = await response.json();
    const priority = data.items.find(item => item.number === number);
    need(data.snapshot_id !== config.snapshot && priority);
    // Include a queue head after two merged cards on page one. The checked
    // stale-comparison PR remains on page two to exercise retained overlays.
    const head = data.items[2];
    need(head?.state === 'merged' && head.number !== number);
    head.state = 'open';
    delete head.merged_at;
    data.head_position = head.queue_position;
    resolvePaginationSource({snapshot:data.snapshot_id, queue:data.items.map(item=>item.number),
      priority:{pull_number:number, head_sha:priority.head_sha, base_sha:priority.base_sha, base_ref:priority.base_ref}});
    // Cursor reads keep an older source identity and refresh their live
    // observation and size overlays.
    if (second) Object.assign(data, {snapshot_id:config.snapshot, revision:1});
    data.items = second ? data.items.slice(3) : data.items.slice(0,3);
    const moved = data.items.find(item => item.number === number);
    if (moved) Object.assign(moved, {
      parent_pull_number: 301, parent_base_moved: true, ci_state: 'success',
      merge_status: {state:'ready', reason:'github_clean'},
    });
    if (moved && updateQueueHead) moved.head_sha = 'f'.repeat(40);
    if (moved && updateQueueFinding) {
      const retained = moved.recent_runs.find(run => run.source_run_id === 'current-only-run');
      Object.assign(retained, {current_accepted: 1, current_pending_fixes: 1});
    }
    data.has_more = !second;
    if (second) delete data.cursor; else data.cursor = 'mobile-page-two';
    await route.fulfill({response,json:data});
  };
  const showFronts = async route => {
    const source = await paginationSource;
    await route.fulfill({json:{project_id:config.project, configured:true, repository_id:991,
      configuration_revision:1, policy_revision:1, snapshot_id:source.snapshot, queue:source.queue,
      channels:['hosted','cli'].map(channel=>({channel, state:'unknown', reason:'source_frame_unavailable', queued_priority:source.priority})),
    }});
  };
  const showProgress = async route => {
    const pulls = new URL(route.request().url()).searchParams.get('pull_numbers').split(',').map(Number);
    if (!pulls.includes(number)) { await route.continue(); return; }
    const empty = channel => ({channel, configured:false, revision:0, epoch:0, closed:false, minimum:0, maximum:0, used:0, dry:0, taper:0, tapered:false, pending:0});
    const hosted = {...empty('hosted'), configured:true, revision:1, epoch:1, maximum:3, used:1, dry:1, taper:2, pending:1, pending_execution:0, pending_adjudication:1};
    await route.fulfill({json:{project_id:config.project, evaluated_at:new Date().toISOString(),
      items:pulls.map(pull_number => ({pull_number, channels:[pull_number === number ? hosted : empty('hosted'), empty('cli')]})),
    }});
  };
  await current.page.clock.install({time:new Date()});
  await current.page.route(queueRoute, paginateQueue);
  await current.page.route(progressRoute, showProgress);
  await current.page.route(frontsRoute, showFronts);
  for (const [width, hash] of [[1440,'#review-queue-head'],[390,'#review-queue'],[320,'#review-queue']]) {
    await current.page.setViewportSize({width,height:900});
    await current.page.goto(`${config.origin}${current.home}${hash}`);
    await expect(queue.locator('.review-queue-row')).toHaveCount(3);
    await expect(queue.getByRole('heading', {name:'Routed Findings',exact:true})).toBeVisible();
    let movedChecked = false;
    for (const [direction, count] of [['Next',2],['Previous',3]]) {
      const cursorReadsBefore = queueReads.filter(read=>read.cursor === 'mobile-page-two').length;
      await queue.getByRole('button',{name:`${direction} review queue`,exact:true}).click();
      await expect(queue.locator('.review-queue-row')).toHaveCount(count);
      await expect.poll(() => current.page.evaluate(returning => {
        const list = document.getElementById('review-queue-list');
        const headerEdge = Math.max(0, document.querySelector('.mast')?.getBoundingClientRect().bottom ?? 0) + 12;
        let target = list, edge = headerEdge;
        if (returning) {
          const rows = [...list.querySelectorAll('.review-queue-row')];
          const headIndex = rows.findIndex(row => row.classList.contains('review-row-front'));
          if (headIndex < 0) return Infinity;
          const preceding = rows[headIndex - 1];
          if (innerWidth >= 651 && preceding?.classList.contains('review-row-merged')) {
            target = preceding;
          } else {
            target = rows[headIndex];
            edge = parseFloat(getComputedStyle(target).scrollMarginTop) || 0;
          }
        }
        // A short last page cannot scroll past the document bottom.
        const delta = target.getBoundingClientRect().top - edge;
        return Math.abs(Math.min(delta, document.documentElement.scrollHeight - innerHeight - scrollY));
      }, direction === 'Previous')).toBeLessThan(3);
      need(await current.page.evaluate(()=>window.scrollY>0));
      need(new URL(current.page.url()).hash===hash);
      const moved = queue.locator(`#review-pr-${number}`);
      if (await moved.count()) {
        await expect(moved.locator('.review-ci')).toHaveText('Required CI: Success, previous base');
        await expect(moved.locator('.review-ci')).toHaveCSS('background-color', successColor);
        await expect(moved.locator('.review-mergeability')).toHaveText('Merge: Waiting');
        // Adjudication is the lane's current obligation, not a duplicate summary count.
        const hostedLane = moved.getByRole('region', {name:'Hosted CodeRabbit',exact:true});
        await expect(hostedLane.locator('.review-lane-state-label')).toHaveText('1 review to adjudicate');
        const summary = hostedLane.locator('.review-lane-state-summary [role="button"]').filter({hasText:'Clean streak 1/2'});
        await expect(summary).toBeVisible();
        await expect(summary).not.toContainText(/awaiting adjudication|to adjudicate/u);
        await expect(summary.locator('.review-detail-soft')).toHaveText('Clean streak 1/2');
        expect(await summary.evaluate(element => getComputedStyle(element).fontVariantNumeric)).toBe('tabular-nums');
        movedChecked = true;
      }
      if (width === 1440 && direction === 'Next') {
        // Advance beyond the 100ms reconciliation interval, not the ordinary
        // 60s poll. Count only this cursor, independently of hero/control reads.
        await current.page.clock.runFor(500);
        need(queueReads.filter(read=>read.cursor === 'mobile-page-two').length === cursorReadsBefore+1);
        await expect(queue.locator('.review-queue-row')).toHaveCount(2);
        expect(await queue.locator('.review-queue-row').evaluateAll(rows=>rows.map(row=>row.id))).toEqual([`review-pr-${number}`,'review-pr-205']);
        await expect(queue.locator('.review-position-front, .review-position-queued')).toHaveCount(0);
        await expect(moved.getByRole('region', {name:'Hosted CodeRabbit',exact:true}).getByText('1 review to adjudicate', {exact:true})).toBeVisible();
      }
    }
    need(movedChecked);
  }
  phase = 'retained-pill-highlights';
  const changedRow = queue.locator(`#review-pr-${number}`);
  if (!await changedRow.count()) await queue.getByRole('button', {name:'Next review queue',exact:true}).click();
  await changedRow.scrollIntoViewIfNeeded();
  const retainedPill = changedRow.getByRole('link', {name:/^Open cli run current-only-run:/u});
  await expect(retainedPill).toBeVisible();
  await expect(retainedPill).not.toHaveClass(/semantic-change/u);
  const retainedNode = await retainedPill.elementHandle();
  const refresh = current.page.getByRole('button', {name:'Refresh visible data',exact:true});
  updateQueueHead = true;
  await refresh.click();
  await expect(changedRow).toHaveClass(/semantic-change/u);
  await expect(retainedPill).not.toHaveClass(/semantic-change/u);
  need(await retainedPill.evaluate((node, old) => node === old, retainedNode));
  updateQueueFinding = true;
  await refresh.click();
  await expect(retainedPill).toContainText('Fixes due');
  await expect(retainedPill).toHaveClass(/semantic-change/u);
  need(await retainedPill.evaluate((node, old) => node === old, retainedNode));
  await retainedNode.dispose();
  await current.page.unroute(queueRoute,paginateQueue);
  await current.page.unroute(progressRoute,showProgress);
  await current.page.unroute(frontsRoute,showFronts);
  need(errors === 0 && external === 0 && forbiddenWrites === 0 && sessionPosts === 2);
  // A full queue page with mixed channel coverage, short prefixes and a
  // channel whose recent summaries are all failed starts.
  phase = 'queue-preview-visibility';
  const page = current.page;
  const initialSnapshot = 'review_snapshot_' + '1'.repeat(32);
  const nextSnapshot = 'review_snapshot_' + '2'.repeat(32);
  let previewSnapshot = initialSnapshot;
  const starts = [];
  const reviewsPath = new RegExp('/reviews/pulls/(30[1-9]|31[0-9]|320)/runs(?:\\?|$)', 'u');
  const stamp = '2026-01-01T00:00:00Z';
  const metadata = snapshot => ({ project_id: config.project, revision: snapshot === initialSnapshot ? 1 : 2, snapshot_id: snapshot, source: 'fixture', observed_at: stamp, recorded_at: stamp });
  const run = (pull, channel, ordinal, snapshot, outcome = 'completed') => ({
    id: 'review_run_' + (pull * 1000 + ordinal + (channel === 'cli' ? 100 : 0) + (snapshot === nextSnapshot ? 1000000 : 0)).toString(16).padStart(32, '0'),
    source: 'fixture', source_run_id: `${channel}-${ordinal}-${snapshot === initialSnapshot ? 'initial' : 'updated'}`, pull_number: pull, channel,
    head_sha: 'a'.repeat(40), reviewer: 'Fixture reviewer', scope: 'full', coverage_limits: [], outcome,
    attributable: true, complete: outcome === 'completed', started_at: stamp, finished_at: stamp,
    found: 0, accepted: 0, routed: 0, finalized: outcome === 'completed', fixed: 0,
  });
  const fixture = Array.from({length: 20}, (_, index) => {
    const pull = index + 301;
    const covered = index % 4 === 0;
    return {pull, covered, cli: pull === 320 ? 0 : covered ? 2 : 4, hosted: pull === 302 ? 0 : covered ? 1 : 4};
  });
  const serveQueue = async route => {
    if (new URL(route.request().url()).searchParams.get('view') !== 'merged') { await route.continue(); return; }
    const snapshot = previewSnapshot;
    const items = fixture.map(({pull, covered, cli, hosted}, index) => {
      const failed = ordinal => run(pull, 'hosted', ordinal, snapshot, 'failed');
      const recent = covered ? [run(pull, 'cli', 2, snapshot), run(pull, 'hosted', 1, snapshot), run(pull, 'cli', 1, snapshot)]
        : pull === 320 ? [failed(9), failed(8), failed(7)]
        : pull === 302 ? [run(pull, 'cli', 4, snapshot), failed(9), failed(8)]
        : [run(pull, 'cli', 4, snapshot), run(pull, 'hosted', 4, snapshot), failed(9)];
      return {number: pull, title: `Preview fixture ${pull}`, state: 'merged', head_sha: 'a'.repeat(40), base_sha: 'b'.repeat(40), base_ref: 'main',
        ci_state: 'success', mergeability: 'unknown', complete: true, run_count: cli + hosted + recent.filter(item => item.outcome === 'failed').length,
        run_counts: {hosted, cli, manual: 0, subagent: 0}, attempt_count: 0, recent_runs: recent, latest_attempts: [], queue_position: 19 - index};
    });
    await route.fulfill({json: {...metadata(snapshot), configured: true, items, has_more: false}});
  };
  let releaseFirstPreview;
  const heldPreview = new Promise(resolve => { releaseFirstPreview = resolve; });
  const serveRuns = async route => {
    const url = new URL(route.request().url());
    const pull = Number(url.pathname.split('/').at(-2));
    const channel = url.searchParams.get('channel'), snapshot = url.searchParams.get('snapshot');
    const total = fixture.find(item => item.pull === pull)[channel];
    need(['cli', 'hosted'].includes(channel) && total > 0 && [initialSnapshot, nextSnapshot].includes(snapshot));
    starts.push({pull, channel, snapshot});
    if (pull === 302 && snapshot === initialSnapshot) await heldPreview;
    const items = Array.from({length: total}, (_, index) => run(pull, channel, total - index, snapshot));
    await route.fulfill({json: {...metadata(snapshot), items, has_more: false}});
  };
  await page.route(queueRoute, serveQueue);
  await page.route(reviewsPath, serveRuns);
  const row = pull => queue.locator(`#review-pr-${pull}`);
  const previewLinks = (pull, channel) => row(pull).getByRole('link', {name: new RegExp(`^Open ${channel} run `, 'u')});
  let initialPreviewReads, totalPreviewReads;
  try {
    await page.setViewportSize({width:390,height:700});
    await page.goto(`${config.origin}${current.home}/reviews/history`);
    await expect(queue.locator('.review-queue-row')).toHaveCount(20);
    await row(302).scrollIntoViewIfNeeded();
    await expect(previewLinks(301, 'cli')).toHaveCount(2);
    await expect(previewLinks(301, 'cli').first()).toHaveAttribute('aria-label', /^Open cli run cli-1-initial:/u);
    await expect(previewLinks(302, 'cli')).toHaveCount(1);
    await expect(row(302).locator('.review-round-placeholder')).toHaveCount(3);
    await expect(row(320).locator('.review-round-placeholder')).toHaveCount(4);
    await expect(row(320).getByRole('status')).toHaveCount(0);
    await expect.poll(() => starts.some(item => item.pull === 302)).toBe(true);
    initialPreviewReads = starts.length;
    need(!starts.some(item => item.pull === 301 || item.pull === 320));
    releaseFirstPreview();
    await expect(previewLinks(302, 'cli')).toHaveCount(4);
    await expect(previewLinks(302, 'cli').first()).toHaveAttribute('aria-label', /^Open cli run cli-1-initial:/u);
    for (const {pull, hosted, cli} of fixture) {
      await row(pull).scrollIntoViewIfNeeded();
      await expect(previewLinks(pull, 'hosted')).toHaveCount(hosted);
      await expect(previewLinks(pull, 'cli')).toHaveCount(cli);
    }
    const fetched = new Set(starts.map(({pull, channel}) => `${pull}/${channel}`));
    const expected = fixture.flatMap(({pull, covered, hosted, cli}) => covered ? [] : [...(hosted ? [`${pull}/hosted`] : []), ...(cli ? [`${pull}/cli`] : [])]);
    totalPreviewReads = starts.length;
    need(initialPreviewReads < expected.length && totalPreviewReads === fetched.size && fetched.size === expected.length && expected.every(key => fetched.has(key)));
    previewSnapshot = nextSnapshot;
    await page.getByRole('button', {name: 'Refresh visible data'}).evaluate(button => button.click());
    await expect(previewLinks(302, 'cli')).toHaveCount(1);
    await expect(previewLinks(302, 'cli').first()).toHaveAttribute('aria-label', /^Open cli run cli-4-updated:/u);
    await expect(previewLinks(302, 'cli').first()).toHaveAttribute('href', new RegExp(`snapshot=${nextSnapshot}$`, 'u'));
    need(!starts.some(item => item.pull === 302 && item.snapshot === nextSnapshot));
    await row(302).scrollIntoViewIfNeeded();
    await expect(previewLinks(302, 'cli')).toHaveCount(4);
    await expect(previewLinks(302, 'cli').first()).toHaveAttribute('aria-label', /^Open cli run cli-1-updated:/u);
    need(starts.filter(item => item.pull === 302 && item.snapshot === nextSnapshot).length === 1);
    need(errors === 0 && external === 0 && forbiddenWrites === 0 && sessionPosts === 2);
  } finally {
    releaseFirstPreview();
    await page.unroute(reviewsPath, serveRuns);
    await page.unroute(queueRoute, serveQueue);
  }
  await Promise.all(contexts.map(context=>context.close())); await browser.close(); browser=undefined; await server.close(); server=undefined;
  console.log(JSON.stringify({state:'PASS',initial_preview_reads:initialPreviewReads,total_preview_reads:totalPreviewReads,mobile_pagination:true,archive_requests:verifiedArchiveRequests,explicit_archive_requests:explicit.length,preview_requests:previews.length,explicit_pages_verified:true,max_limit:Math.max(...archives.map(item=>item.limit)),source_collisions:true,pinned_tail:true,current_reset:true,inline_findings:true,queue_window:true,merged_history:true,detail_requests:details.length,fixture_writes:1}));
} catch (error) {
  // Retain only the fixed phase and bounded source line, never error text.
  const line = /review_archive\.mjs:(\d+):\d+/u.exec(error?.stack ?? '');
  const driverLine = line ? Number(line[1]) : 0;
  console.log(JSON.stringify({state:'FAIL',phase,project_status:selectedProjectStatus,failure_kind:error?.name === 'SyntaxError' ? 'invalid_json' : error?.name === 'TimeoutError' ? 'timeout' : 'assertion',driver_line:Number.isInteger(driverLine) && driverLine > 0 && driverLine <= 10000 ? driverLine : 0})); process.exitCode=1;
} finally {
  releaseRefresh?.();
  if(browser) await browser.close().catch(() => {});
  if(server) await server.close().catch(() => {});
}
