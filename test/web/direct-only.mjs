import { chromium } from 'playwright';
import fs from 'fs';

const BASE = process.env.ROOST_URL || 'http://hosted:8080';
const OUT = process.env.OUT_DIR || '/out';
const TOKENS = {
  direct: 'canary-direct-session-token-000000000',
  migration: 'canary-migration-session-token-0000000',
  pro: 'canary-pro-session-token-000000000000',
};
const results = { base: BASE, steps: [], consoleErrors: [], pageErrors: [], failedRequests: [] };

function record(name, ok, note = '') {
  results.steps.push({ name, ok, note });
  console.log(`[${ok ? 'PASS' : 'FAIL'}] ${name}${note ? ' — ' + note : ''}`);
}

async function contextFor(browser, token) {
  const context = await browser.newContext({ viewport: { width: 1280, height: 800 } });
  await context.addCookies([{ name: 'wt_session', value: token, url: BASE }]);
  return context;
}

const browser = await chromium.launch({ args: ['--disable-dev-shm-usage', '--no-sandbox'] });
fs.mkdirSync(OUT, { recursive: true });
try {
  const publicContext = await browser.newContext({
    viewport: { width: 390, height: 844 },
    deviceScaleFactor: 2,
  });
  const publicPage = await publicContext.newPage();
  await publicPage.goto(BASE + '/', { waitUntil: 'domcontentloaded' });
  const publicState = await publicPage.evaluate(() => {
    const text = (element) => element ? element.textContent.trim().replace(/\s+/g, ' ') : '';
    const isVisible = (element) => {
      if (!element) return false;
      const rect = element.getBoundingClientRect();
      const style = getComputedStyle(element);
      return rect.width > 0 && rect.height > 0 && style.display !== 'none' && style.visibility !== 'hidden';
    };
    const comesBefore = (first, second) => Boolean(first && second &&
      (first.compareDocumentPosition(second) & Node.DOCUMENT_POSITION_FOLLOWING));
    const nav = document.querySelector('nav.site-nav');
    const logo = nav.querySelector('.logo').getBoundingClientRect();
    const links = nav.querySelector('.nav-links');
    // On phones the install action stays beside the logo and the rest wrap below.
    const secondary = nav.querySelector('.nav-secondary');
    const linkElements = Array.from(links.querySelectorAll('a'));
    const linkRects = linkElements.map((link) => link.getBoundingClientRect());
    const hero = document.querySelector('.container > main > .hero');
    const heroLinks = hero ? Array.from(hero.querySelectorAll('a[href]')) : [];
    const heroVideo = hero ? hero.querySelector('video, iframe[title*="video" i], [data-hero-video]') : null;
    const installCTA = heroLinks.find((link) => /\binstall\b/i.test(text(link)));
    const patternsLink = Array.from(document.querySelectorAll('a[href]')).find((link) => {
      const url = new URL(link.getAttribute('href'), location.href);
      return url.origin === location.origin && url.pathname.replace(/\/$/, '') === '/patterns' &&
        text(link).toLowerCase() === 'patterns';
    });
    const introElements = hero ? Array.from(hero.children)
      .filter((element) => element.matches('h1, p.tagline')) : [];
    const introEnd = introElements[introElements.length - 1];
    const introText = introElements.map(text).join(' ');
    return {
      navLabels: linkElements.map((link) => link.textContent.trim()),
      ctaLabels: linkElements.filter((link) => link.classList.contains('nav-cta')).map((link) => link.textContent.trim()),
      flexWrap: getComputedStyle(secondary).flexWrap,
      linksBelowLogo: secondary.getBoundingClientRect().top >= logo.bottom,
      linksInsideViewport: linkRects.every((rect) => rect.width > 0 && rect.left >= 0 && rect.right <= innerWidth + 0.5),
      noHorizontalOverflow: document.documentElement.scrollWidth <= innerWidth,
      headingCount: introElements.filter((element) => element.matches('h1')).length,
      introText,
      routeMapCount: document.querySelectorAll('.route-map').length,
      dataRouteCount: document.querySelectorAll('[data-route]').length,
      patternsHref: patternsLink ? new URL(patternsLink.getAttribute('href'), location.href).pathname : '',
      patternsVisible: isVisible(patternsLink),
      heroConfigured: Boolean(heroVideo),
      heroVisible: isVisible(heroVideo),
      introBeforeHero: comesBefore(introEnd, heroVideo),
      heroBeforeInstall: comesBefore(heroVideo, installCTA),
      introBeforeInstall: comesBefore(introEnd, installCTA),
      installCTAText: text(installCTA),
      installCTAHref: installCTA ? installCTA.getAttribute('href') : '',
      installCTAVisible: isVisible(installCTA),
    };
  });
  record('public mobile: nav wraps below the logo without clipping and keeps neutral actions',
    JSON.stringify(publicState.navLabels) === JSON.stringify(['Patterns', 'Docs', 'GitLab source', 'GitHub mirror', 'Log in', 'Install wingthing']) &&
      JSON.stringify(publicState.ctaLabels) === JSON.stringify(['Install wingthing']) &&
      publicState.flexWrap === 'wrap' && publicState.linksBelowLogo &&
      publicState.linksInsideViewport && publicState.noHorizontalOverflow,
    JSON.stringify(publicState));
  record('public mobile: home keeps the concise local-agent hierarchy without the detailed route map',
    publicState.headingCount === 1 &&
      /\bown machines\b/i.test(publicState.introText) && /\bagents?\b/i.test(publicState.introText) &&
      publicState.routeMapCount === 0 && publicState.dataRouteCount === 0 &&
      publicState.patternsHref === '/patterns' && publicState.patternsVisible &&
      (!publicState.heroConfigured || (publicState.heroVisible && publicState.introBeforeHero && publicState.heroBeforeInstall)) &&
      publicState.introBeforeInstall && publicState.installCTAVisible &&
      /\binstall\b/i.test(publicState.installCTAText) && Boolean(publicState.installCTAHref),
    JSON.stringify(publicState));
  const patternsResponse = await publicContext.request.get(BASE + publicState.patternsHref);
  record('public mobile: patterns remains the reachable detailed-route destination',
    publicState.patternsHref === '/patterns' && patternsResponse.ok(),
    JSON.stringify({ href: publicState.patternsHref, status: patternsResponse.status() }));
  await publicPage.screenshot({ path: `${OUT}/public-mobile-nav.png`, fullPage: false });
  await publicContext.close();

  const direct = await contextFor(browser, TOKENS.direct);
  await direct.addInitScript(function() {
    // Context init scripts also run in the opaque-origin preview iframe. Seed
    // portal cache state only in the top-level app document; localStorage is
    // intentionally unavailable to the sandboxed preview.
    if (window.top !== window) return;
    localStorage.setItem('wt_wings', JSON.stringify([{
      wing_id: 'cached-direct-wing',
      public_key: 'cached-public-key',
      wing_label: 'cached direct wing',
      hostname: 'cached-host',
      agents: ['claude'],
    }]));
  });
  const page = await direct.newPage();
  const directFrames = [];
  page.on('websocket', (socket) => {
    socket.on('framesent', (event) => directFrames.push(String(event.payload)));
  });
  page.on('console', (msg) => { if (msg.type() === 'error') results.consoleErrors.push(msg.text()); });
  page.on('pageerror', (err) => results.pageErrors.push(String(err)));
  page.on('requestfailed', (req) => {
    const failure = req.failure();
    if (failure && failure.errorText !== 'net::ERR_ABORTED') {
      results.failedRequests.push({ url: req.url().slice(0, 200), error: failure.errorText });
    }
  });
  await page.goto(BASE + '/app/', { waitUntil: 'domcontentloaded' });
  const paper = page.locator('#paper');
  const readiness = paper.locator('.home-access');
  await readiness.waitFor({ timeout: 15000 });

  const meResp = await direct.request.get(BASE + '/api/app/me');
  const me = await meResp.json();
  record('direct free: API denies hosted relay with explicit reason',
    meResp.ok() && me.relay_allowed === false && me.relay_reason === 'direct-only-free' && me.default_transport === 'direct' && me.self_service_plans === false,
    JSON.stringify(me));
  const setupText = await readiness.innerText();
  record('direct free: readiness gives native connector commands and explains relay access',
    setupText.includes('wt mcp connect --client codex') && setupText.includes('wt mcp connect --client claude') &&
    setupText.includes('Browser control requires relay access') && !setupText.includes('relay fallback'));

  for (const [label, route] of [
    ['canvas', '#canvas'],
    ['cached machine', '#machine/cached-direct-wing'],
    ['cached session', '#session/cached-direct-wing/cached-session'],
    ['new session', '#new'],
  ]) {
    await page.goto(BASE + '/app/' + route, { waitUntil: 'domcontentloaded' });
    await paper.getByRole('heading', { name: /^(Home|Get started)$/ }).waitFor();
    record(`direct free: ${label} route cannot expose browser control`,
      !(await paper.locator('[data-engine="canvas"], [data-engine="machine"], [data-engine="terminal"], [data-choose-project]').count()));
  }
  await page.getByRole('link', { name: 'Get started', exact: true }).filter({ visible: true }).click();
  await readiness.waitFor();
  await page.keyboard.press('Control+K');
  record('direct free: keyboard launcher remains unavailable',
    !(await page.locator('#command-palette').isVisible()));
  await page.screenshot({ path: `${OUT}/direct-free-readiness.png`, fullPage: false });

  await page.goto(BASE + '/app/#account', { waitUntil: 'domcontentloaded' });
  await page.waitForSelector('#account-plan-note', { state: 'visible', timeout: 15000 });
  record('direct free: account explains provisioning without an upgrade control',
    (await page.locator('#account-plan-note').innerText()).includes('hosted relay is provisioned separately') &&
      (await page.locator('#account-upgrade').count()) === 0);

  const upgradeResp = await direct.request.post(BASE + '/api/app/upgrade');
  const upgradeBody = await upgradeResp.json();
  const afterUpgradeResp = await direct.request.get(BASE + '/api/app/me');
  const afterUpgrade = await afterUpgradeResp.json();
  record('direct free: plan mutation API cannot self-grant relay access',
    upgradeResp.status() === 403 &&
      typeof upgradeBody.error === 'string' &&
      afterUpgradeResp.ok() &&
      afterUpgrade.tier === 'free' &&
      afterUpgrade.relay_allowed === false,
    JSON.stringify({ upgrade: upgradeBody, after: afterUpgrade }));
  const forbiddenFrames = directFrames.filter((payload) => {
    try {
      const message = JSON.parse(payload);
      return message.purpose === 'wing-control' ||
        (typeof message.type === 'string' && message.type.startsWith('pty.'));
    } catch (_) {
      return false;
    }
  });
  record('direct free: browser sends no hosted terminal or general-control frames',
    forbiddenFrames.length === 0,
    forbiddenFrames.join('\n').slice(0, 500));
  await direct.close();

  for (const [name, expectedReason] of [['migration', 'temporary-migration'], ['pro', 'pro']]) {
    const context = await contextFor(browser, TOKENS[name]);
    const response = await context.request.get(BASE + '/api/app/me');
    const body = await response.json();
    record(`${name}: hosted relay entitlement remains available`,
      response.ok() && body.relay_allowed === true && body.relay_reason === expectedReason,
      JSON.stringify(body));
    await context.close();
  }
} catch (error) {
  record('direct-only journey completed', false, String(error));
} finally {
  fs.mkdirSync(OUT, { recursive: true });
  const failed = results.steps.filter((step) => !step.ok).length;
  results.summary = {
    total: results.steps.length,
    failed,
    consoleErrors: results.consoleErrors.length,
    pageErrors: results.pageErrors.length,
    failedRequests: results.failedRequests.length,
  };
  try {
    fs.writeFileSync(`${OUT}/direct-results.json`, JSON.stringify(results, null, 2));
  } catch (error) {
    // Results are already emitted step-by-step to stdout. A transient Docker
    // Desktop bind-mount teardown must not turn a completed policy canary into
    // a product failure solely because its optional artifact cannot be saved.
    console.warn(`[WARN] could not save direct-only results artifact: ${error}`);
  }
  await browser.close();
  if (failed || results.consoleErrors.length || results.pageErrors.length || results.failedRequests.length) process.exitCode = 1;
}
