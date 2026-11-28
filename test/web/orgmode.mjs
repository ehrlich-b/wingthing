// Browser-to-roost canary for the Paper shell over an insecure HTTP origin.
import assert from 'node:assert/strict';
import crypto from 'node:crypto';
import fs from 'node:fs/promises';
import { chromium } from 'playwright';

const BASE = process.env.ROOST_URL || 'http://roost:8080';
const OUT = process.env.OUT_DIR || '/out';
const ROOT = '/opt/wingthing';
const ENG = ROOT + '/eng';
const SUPPORT = ROOT + '/support';
const TOKENS = {
  alice: 'canary-alice-session-token-0000000001',
  bob: 'canary-bob-session-token-000000000002',
  carol: 'canary-carol-session-token-0000000003',
  dave: 'canary-dave-session-token-00000000004',
};

const results = { base: BASE, steps: [], consoleErrors: [], pageErrors: [], failedRequests: [] };

function record(name, ok, note = '') {
  results.steps.push({ name, ok, note });
  console.log(`[${ok ? 'PASS' : 'FAIL'}] ${name}${note ? ' — ' + note : ''}`);
}

async function signedIn(browser, who, width = 1440) {
  const ctx = await browser.newContext({ viewport: { width, height: width === 390 ? 844 : 900 } });
  await ctx.addCookies([{ name: 'wt_session', value: TOKENS[who], url: BASE }]);
  const page = await ctx.newPage();
  page.setDefaultTimeout(15000);
  page.on('console', message => {
    if (message.type() !== 'error') return;
    const text = message.text();
    const expected = who === 'dave' && text.includes('401 (Unauthorized)');
    results.consoleErrors.push({ who, text, expected });
  });
  page.on('pageerror', error => results.pageErrors.push({ who, text: String(error) }));
  page.on('requestfailed', request => {
    const error = request.failure()?.errorText;
    const callback = request.url().startsWith('http://127.0.0.1:65534/callback?');
    if (error && error !== 'net::ERR_ABORTED' && !callback) {
      results.failedRequests.push({ who, url: request.url(), error });
    }
  });
  return { ctx, page };
}

const app = (page, hash = '') => page.goto(BASE + '/app/' + hash, { waitUntil: 'domcontentloaded' });
const paper = page => page.locator('#paper');
const nav = (page, hash) => paper(page).locator(`nav a[href="${hash}"]:visible`);
const row = (page, route) => paper(page).locator(`.pp-srow[href="${route}"]`);
const project = (page, path) => page.locator(`#palette-results .palette-item[data-path="${path}"]`);
const shot = (page, name) => page.screenshot({ path: `${OUT}/${name}.png` });

async function chooseProject(page, allowed, forbidden) {
  await paper(page).locator('.pp-new').click();
  await paper(page).getByRole('button', { name: 'Choose project' }).click();
  const search = page.locator('#palette-search');
  await search.fill(ROOT + '/');
  await project(page, allowed).waitFor();
  if (forbidden) {
    assert.equal(await project(page, forbidden).count(), 0, `forbidden project listed: ${forbidden}`);
    await search.fill(forbidden);
    await page.locator('#palette-results .palette-item.selected').waitFor({ state: 'detached' });
    await search.press('Enter');
    assert.ok(await search.isVisible(), 'a forbidden exact path must not launch');
    await search.fill(allowed);
    await project(page, allowed).waitFor();
    record(`project picker offers ${allowed} and refuses ${forbidden}`, true);
  }
}

const engine = page => paper(page).locator('[data-engine="terminal"] #terminal-section');

async function waitForOutput(page, text, engineName = 'terminal') {
  // The terminal can wrap a marker across rows after a resize.
  try {
    await page.waitForFunction(({ text, engineName }) =>
      document.querySelector(`#paper [data-engine="${engineName}"] .xterm-rows`)?.textContent.includes(text), { text, engineName });
  } catch (error) {
    throw new Error(`terminal output did not contain ${JSON.stringify(text)}`, { cause: error });
  }
}

async function waitForControl(page) {
  const terminal = engine(page);
  // Paper only shows this state once E2E key derivation and control are ready.
  await paper(page).locator('[data-terminal-kicker]').filter({ hasText: "You're typing" }).waitFor();
  await terminal.locator('.xterm-helper-textarea').waitFor({ state: 'attached' });
  return terminal;
}

async function launch(page, path, forbidden) {
  await chooseProject(page, path, forbidden);
  await project(page, path).click();
  await page.waitForURL(url => /^#session\/[^/]+\/[^/]+$/.test(url.hash));
  const route = new URL(page.url()).hash;
  await waitForOutput(page, 'cwd=' + path, 'session-screen');
  const terminal = await takeOver(page);
  await waitForOutput(page, 'cwd=' + path);
  record(`launch and encrypted terminal in ${path}`, true, route);
  return { route, terminal };
}

async function command(terminal, input, expected = 'ECHO:' + input) {
  const textarea = terminal.locator('.xterm-helper-textarea');
  await textarea.pressSequentially(input);
  await textarea.press('Enter');
  await waitForOutput(terminal.page(), expected);
}

async function takeOver(page) {
  await paper(page).getByRole('button', { name: 'Take over', exact: true }).click();
  return waitForControl(page);
}

async function openSessions(page) {
  await nav(page, '#sessions').click();
  await paper(page).getByRole('heading', { name: 'Sessions', exact: true }).waitFor();
}

async function checkAccount(page, email) {
  await nav(page, '#account').click();
  const account = paper(page).locator('[data-engine="account"]');
  await account.getByText(email, { exact: true }).waitFor();
  assert.equal(await account.locator('#ac-org-list').count(), 0);
}

async function testMCPBrowserConsent(principal) {
  const callback = 'http://127.0.0.1:65534/callback';
  const verifier = 'wingthing-org-mode-browser-canary-verifier-000000000000000001';
  const challenge = crypto.createHash('sha256').update(verifier).digest('base64url');
  const registration = await principal.ctx.request.post(BASE + '/oauth/register', {
    data: {
      redirect_uris: [callback],
      client_name: 'Wingthing org-mode browser canary',
      token_endpoint_auth_method: 'none',
    },
  });
  const registered = await registration.json().catch(() => ({}));
  if (registration.status() !== 201 || !registered.client_id) {
    record('alice: MCP browser consent client registers', false,
      `status=${registration.status()} body=${JSON.stringify(registered).slice(0, 160)}`);
    throw new Error('MCP consent prerequisite failed');
  }

  const authorize = new URL(BASE + '/oauth/authorize');
  authorize.search = new URLSearchParams({
    response_type: 'code',
    client_id: registered.client_id,
    redirect_uri: callback,
    code_challenge: challenge,
    code_challenge_method: 'S256',
    state: 'org-mode-canary',
    resource: BASE + '/mcp',
  }).toString();
  const response = await principal.page.goto(authorize.toString(), { waitUntil: 'domcontentloaded' });
  if (!response?.ok() || await principal.page.locator('button.approve').count() !== 1) {
    record('alice: MCP browser consent page renders in org mode', false,
      `status=${response?.status() || 0}`);
    throw new Error('MCP consent prerequisite failed');
  }

  const consentResponse = principal.page.waitForResponse((candidate) =>
    candidate.request().method() === 'POST' && candidate.url() === BASE + '/oauth/authorize');
  await principal.page.locator('button.approve').click();
  const approved = await consentResponse;
  const origin = (await approved.request().allHeaders()).origin || '';
  record('alice: MCP browser consent POST succeeds in org mode', approved.status() === 303,
    `status=${approved.status()} origin=${JSON.stringify(origin)}`);

  const redirect = approved.headers().location || '';
  const code = redirect ? new URL(redirect).searchParams.get('code') : '';
  const tokenResponse = await principal.ctx.request.post(BASE + '/oauth/token', {
    form: {
      grant_type: 'authorization_code',
      client_id: registered.client_id,
      redirect_uri: callback,
      code,
      code_verifier: verifier,
      resource: BASE + '/mcp',
    },
  });
  const tokens = await tokenResponse.json().catch(() => ({}));
  record('alice: MCP browser authorization exchanges its PKCE code',
    tokenResponse.status() === 200 && !!tokens.access_token,
    `status=${tokenResponse.status()} token_type=${JSON.stringify(tokens.token_type || '')}`);

  const mcpHeaders = {
    Authorization: `Bearer ${tokens.access_token || ''}`,
    'Content-Type': 'application/json',
    'MCP-Protocol-Version': '2025-11-25',
  };
  const initializeResponse = await principal.ctx.request.post(BASE + '/mcp', {
    headers: mcpHeaders,
    data: {
      jsonrpc: '2.0',
      id: 1,
      method: 'initialize',
      params: {
        protocolVersion: '2025-11-25',
        capabilities: {},
        clientInfo: { name: 'wingthing-org-canary', version: '1' },
      },
    },
  });
  const initialized = await initializeResponse.json().catch(() => ({}));
  const listResponse = await principal.ctx.request.post(BASE + '/mcp', {
    headers: mcpHeaders,
    data: { jsonrpc: '2.0', id: 2, method: 'tools/list', params: {} },
  });
  const listed = await listResponse.json().catch(() => ({}));
  const toolNames = Array.isArray(listed?.result?.tools)
    ? listed.result.tools.map((tool) => tool.name)
    : [];
  record('alice: authenticated org-mode MCP initializes and lists tools',
    initializeResponse.status() === 200 && initialized?.result?.serverInfo?.name === 'wingthing' &&
      listResponse.status() === 200 && toolNames.includes('wing_list'),
    `initialize=${initializeResponse.status()} list=${listResponse.status()} tools=${JSON.stringify(toolNames)}`);

  const callResponse = await principal.ctx.request.post(BASE + '/mcp', {
    headers: mcpHeaders,
    data: {
      jsonrpc: '2.0',
      id: 3,
      method: 'tools/call',
      params: { name: 'wing_list', arguments: {} },
    },
  });
  const called = await callResponse.json().catch(() => ({}));
  record('alice: authenticated org-mode MCP executes a read-only tool',
    callResponse.status() === 200 && !called.error && called?.result?.isError !== true,
    `status=${callResponse.status()} error=${JSON.stringify(called.error || null)}`);

  const blocked = await principal.ctx.request.post(BASE + '/oauth/authorize', {
    headers: {
      Origin: 'https://attacker.example',
      'Sec-Fetch-Site': 'cross-site',
      'Content-Type': 'application/x-www-form-urlencoded',
    },
    data: 'rid=attacker-controlled&action=approve',
  });
  record('alice: MCP consent still rejects cross-site browser submissions', blocked.status() === 403,
    `status=${blocked.status()}`);
}

await fs.mkdir(OUT, { recursive: true });
const browser = await chromium.launch({ headless: true, args: ['--disable-dev-shm-usage'] });
let page;
let stage = 'shared machine and first-run Home';
try {
  const alice = await signedIn(browser, 'alice');
  page = alice.page;
  await app(page);
  await paper(page).getByRole('list', { name: 'Get started' }).getByRole('link', { name: 'Start a session' }).waitFor();
  await nav(page, '#machines').click();
  const shared = paper(page).locator('.pp-machine:has(.pp-sq-connected)');
  await shared.waitFor();
  const wingID = await shared.getAttribute('data-machine');
  assert.ok(wingID);
  await shot(page, 'machines-1440');
  record(stage, true, wingID);

  stage = 'administrator filesystem and personal provider policy';
  await chooseProject(page, ENG);
  await project(page, SUPPORT).waitFor();
  await page.keyboard.press('Escape');
  const aliceRun = await launch(page, ENG);
  await waitForOutput(page, 'marker=alice-persisted');
  await waitForOutput(page, 'onboarding=true');
  await waitForOutput(page, 'CANARY_MODEL_POLICY ok=true saved_model=opus theme=alice-theme');
  await waitForOutput(page, 'repos_visible=true repos_read_only=true config_read_only=true other_role_denied=true');
  await command(aliceRun.terminal, 'CANARY_SET_THEME', 'CANARY_SETTINGS_SAVED ok=true');
  await waitForOutput(page, 'theme=alice-edited');
  record(stage, true);

  stage = 'Paper hand back, read-only replay, and takeover';
  const marker = 'paper-' + crypto.randomBytes(6).toString('hex');
  await command(aliceRun.terminal, marker);
  await paper(page).getByRole('button', { name: 'Hand back', exact: true }).click();
  const messages = paper(page).getByRole('region', { name: 'Messages' });
  await messages.waitFor();
  await paper(page).locator('[data-terminal-kicker]').filter({ hasText: /^Read-only/ }).waitFor();
  await waitForOutput(page, 'ECHO:' + marker, 'session-screen');
  await openSessions(page);
  await row(page, aliceRun.route).click();
  const reattached = await takeOver(page);
  await waitForOutput(page, 'ECHO:' + marker);
  await command(reattached, 'paper-reattached');
  await shot(page, 'takeover-1440');
  record(stage, true);

  await page.setViewportSize({ width: 1100, height: 760 });
  await command(reattached, 'paper-resized');
  await page.setViewportSize({ width: 1440, height: 900 });

  stage = 'membership and forbidden project paths';
  const bob = await signedIn(browser, 'bob');
  page = bob.page;
  await app(page);
  const bobRun = await launch(page, ENG, SUPPORT);
  await waitForOutput(page, 'CANARY_PROFILE_EMPTY dir_ok=true');
  await waitForOutput(page, 'CANARY_MODEL_POLICY ok=true');
  await command(bobRun.terminal, 'engineering');
  const carol = await signedIn(browser, 'carol', 390);
  page = carol.page;
  await app(page);
  await nav(page, '#machines').click();
  await paper(page).locator(`.pp-machine[data-machine="${wingID}"] .pp-sq-connected`).waitFor();
  await shot(page, 'machines-390');
  await page.setViewportSize({ width: 1440, height: 900 });
  const carolRun = await launch(page, SUPPORT, ENG);
  await command(carolRun.terminal, 'support');
  await openSessions(bob.page);
  await row(bob.page, bobRun.route).waitFor();
  assert.equal(await row(bob.page, carolRun.route).count(), 0);
  await app(bob.page, carolRun.route);
  await paper(bob.page).getByRole('heading', { name: 'This session is not listed' }).waitFor();
  assert.equal(await paper(bob.page).getByRole('button', { name: 'Take over', exact: true }).count(), 0);
  record(stage, true);

  stage = 'explicit stop and fresh inventory';
  page = alice.page;
  const survivor = await launch(page, ENG);
  assert.notEqual(survivor.route, aliceRun.route);
  await paper(page).locator(`.pp-side-squares a[href="#machine/${wingID}"]`).click();
  const sessionID = decodeURIComponent(aliceRun.route.split('/').at(-1));
  const target = paper(page).locator(`[data-engine="machine"] .wd-session-row[data-sid="${sessionID}"]`);
  const stop = target.getByRole('button', { name: /^Stop / });
  await stop.click();
  await stop.filter({ hasText: 'Confirm stop' }).click();
  await target.waitFor({ state: 'detached' });
  await openSessions(page);
  await row(page, survivor.route).waitFor();
  await row(page, aliceRun.route).waitFor({ state: 'detached' });

  // Wait for another live session in a new context before asserting absence.
  // This proves the post-stop inventory has arrived without using a local cache.
  const reopened = await signedIn(browser, 'alice');
  page = reopened.page;
  await app(page, '#sessions');
  await row(page, survivor.route).waitFor();
  assert.equal(await row(page, aliceRun.route).count(), 0);
  await app(page, aliceRun.route);
  await paper(page).getByRole('heading', { name: 'This session is not listed' }).waitFor();
  await shot(page, 'stopped-1440');
  const replacement = await launch(page, ENG);
  assert.notEqual(replacement.route, aliceRun.route);
  await waitForOutput(page, 'marker=alice-persisted');
  await waitForOutput(page, 'CANARY_MODEL_POLICY ok=true saved_model=opus theme=alice-edited');
  record(stage, true, aliceRun.route);

  stage = 'account, enrolled organization, and MCP consent';
  page = alice.page;
  await checkAccount(page, 'alice@example.com');
  await carol.page.setViewportSize({ width: 390, height: 844 });
  await checkAccount(carol.page, 'carol@example.com');
  const orgs = await alice.ctx.request.get(BASE + '/api/orgs');
  assert.ok(orgs.ok());
  assert.ok((await orgs.json()).some(org => org.slug === 'example'));
  await testMCPBrowserConsent(alice);
  record(stage, true);

  stage = 'enrollment rejects a previously authenticated outsider';
  const dave = await signedIn(browser, 'dave');
  page = dave.page;
  for (const path of ['/api/app/me', '/api/app/wings']) {
    const response = await dave.ctx.request.get(BASE + path);
    assert.equal(response.status(), 401, path);
  }
  const rejected = page.waitForResponse(response =>
    new URL(response.url()).pathname === '/api/app/me' && response.status() === 401);
  await app(page, '#machines');
  await rejected;
  assert.equal(await paper(page).locator('.pp-machine').count(), 0);
  record(stage, true);
} catch (error) {
  record(stage, false, error.stack || String(error));
  if (page && !page.isClosed()) await shot(page, 'failure').catch(() => {});
} finally {
  await browser.close();
  results.summary = {
    total: results.steps.length,
    failed: results.steps.filter(step => !step.ok).length,
    unexpectedConsoleErrors: results.consoleErrors.filter(error => !error.expected).length,
    pageErrors: results.pageErrors.length,
    failedRequests: results.failedRequests.length,
  };
  await fs.writeFile(`${OUT}/results.json`, JSON.stringify(results, null, 2) + '\n');
  console.log(JSON.stringify(results.summary));
  if (Object.entries(results.summary).some(([key, count]) => key !== 'total' && count)) process.exitCode = 1;
}
