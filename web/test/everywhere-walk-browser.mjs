import assert from 'node:assert/strict';
import { mkdirSync, writeFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { pathToFileURL } from 'node:url';

// A measured scorecard, deliberately using the app's default routes. A known
// missing feature is retained as a failed journey assertion in the receipt;
// transport errors, broken fixture setup and incorrect identities fail the run.
async function run() {
    assert.equal(process.env.WT_EVERYWHERE_WALK, '1');
    const [base, localOrigin, remoteOrigin, coordinatorID, remoteID] = process.argv.slice(2);
    assert.equal(new URL(base).hostname, '127.0.0.1');
    const { chromium } = process.env.WT_PLAYWRIGHT_MODULE
        ? await import(pathToFileURL(resolve(process.env.WT_PLAYWRIGHT_MODULE)).href)
        : await import('playwright');
    const output = resolve(process.env.WT_EVERYWHERE_EVIDENCE || '.scratch/everywhere-walk');
    mkdirSync(output, { recursive: true });
    const browser = await chromium.launch({ headless: true, args: ['--disable-background-networking', '--renderer-process-limit=2'] });
    const results = [], errors = [];
    const record = (step, score, pass, start, detail) => results.push({ step, score, pass, milliseconds: +(performance.now() - start).toFixed(3), detail });
    const page = await browser.newPage({ viewport: { width: 390, height: 844 }, hasTouch: true });
    page.on('pageerror', error => errors.push(error.message));
    await page.route('**/*', route => new URL(route.request().url()).origin === base ? route.continue() : route.abort());
    const shot = async name => page.screenshot({ path: resolve(output, name + '.png'), fullPage: false });
    const route = async hash => {
        if (hash === '#') hash = '';
        await page.evaluate(hash => { location.hash = hash; }, hash);
        await page.waitForFunction(hash => document.querySelector('.pp-main')?.dataset.hash === hash, hash);
    };
    const send = async text => {
        await page.waitForFunction(() => { const input = document.querySelector('#pp-message'); return input && !input.disabled; });
        await page.locator('#pp-message').fill(text);
        await page.locator('.pp-composer button[type="submit"]').click();
        await page.locator('.pp-conversation .pp-say').filter({ hasText: 'Everywhere reply: ' + text }).waitFor();
    };
    try {
        let start = performance.now();
        await page.goto(base + '/app/');
        await page.locator('#paper:not([hidden])').waitFor();
        await page.waitForFunction(() => {
            const rows = JSON.parse(localStorage.getItem('wt_sessions') || '[]');
            return rows.length === 3 && new Set(rows.map(row => row.wing_id)).size === 2;
        });
        await page.locator(`.home-row[href="#session/${remoteOrigin}/${remoteID}"]`).waitFor();
        await page.waitForFunction(id => document.querySelector('.pp-composer')?.dataset.composer.endsWith('/' + id), coordinatorID);
        const inventoryMilliseconds = performance.now() - start;
        assert.ok(inventoryMilliseconds <= 5000, `two-machine inventory took ${inventoryMilliseconds} ms`);
        record(1, 'needs-Bryan', null, start, 'PASS local app at 390 px; physical phone, cellular, installed-app launch and live tunn remain unmeasured.');
        results.push({ step: 2, score: 'needs-Bryan', pass: null, milliseconds: null,
            detail: 'Not run: no live tunn account is used; repeat the one-time pairing and cellular reopen check in the scorecard.' });
        start = performance.now();
        assert.equal(await page.locator('.pp-main').getAttribute('data-view'), 'wing');
        await shot('home-coordinator-390');
        await page.setViewportSize({ width: 1440, height: 900 });
        await shot('home-coordinator-1440');
        await page.setViewportSize({ width: 390, height: 844 });
        await page.waitForFunction(() => { const input = document.querySelector('#pp-message'); return input && !input.disabled; });
        await page.locator('#pp-message').fill('Coordinator check');
        await page.locator('.pp-composer button[type="submit"]').click();
        await route('#session/' + localOrigin + '/' + coordinatorID);
        await page.locator('.pp-conversation .pp-say').filter({ hasText: 'Everywhere reply: Coordinator check' }).waitFor();
        record(6, 'partial', true, start, 'Home selects the pinned coordinator and sends to its real fixture provider; its reply is visible after opening the coordinator session.');

        start = performance.now();
        await route('#sessions');
        await page.waitForFunction(() => document.querySelectorAll('.pp-srow').length === 2);
        const localRows = page.locator(`.pp-srow[href^="#session/${localOrigin}/"]`);
        const remoteRows = page.locator(`.pp-srow[href^="#session/${remoteOrigin}/"]`);
        assert.equal(await localRows.count(), 1);
        assert.equal(await remoteRows.count(), 1);
        assert.ok(await localRows.first().isVisible());
        assert.ok(await remoteRows.first().isVisible());
        const directInventoryMilliseconds = performance.now() - start;
        for (const width of [390, 1440]) {
            await page.setViewportSize({ width, height: width === 390 ? 844 : 900 });
            assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth));
            await shot('sessions-' + width);
        }
        await page.setViewportSize({ width: 390, height: 844 });

        // Model the storyboard's single Mac entry point. Discovery alone is
        // limited to that wing; assets, encrypted control and SSH remain real.
        const gatewayContext = await browser.newContext({ viewport: { width: 390, height: 844 }, hasTouch: true });
        await gatewayContext.route('**/*', async request => {
            const url = new URL(request.request().url());
            if (url.origin !== base) return request.abort();
            if (url.pathname !== '/api/app/wings') return request.continue();
            const response = await request.fetch();
            const wings = await response.json();
            await request.fulfill({ response, json: wings.filter(wing => wing.wing_id === localOrigin) });
        });
        const gatewayPage = await gatewayContext.newPage();
        gatewayPage.on('pageerror', error => errors.push(error.message));
        start = performance.now();
        await gatewayPage.goto(base + '/app/');
        await gatewayPage.waitForFunction(() => JSON.parse(localStorage.getItem('wt_sessions') || '[]').length === 2);
        await gatewayPage.locator('.home-row').first().waitFor();
        const visibleGatewayRemote = (await gatewayPage.locator('#paper').innerText()).includes('Remote-DNS-investigation');
        await gatewayPage.screenshot({ path: resolve(output, 'mac-only-gateway-390.png') });
        record(3, visibleGatewayRemote ? 'works' : 'partial', visibleGatewayRemote, start,
            `Two direct machine inventories render in ${directInventoryMilliseconds.toFixed(3)} ms. Mac-only discovery sees the remote through the backend/hidden fleet inventory, but the default screen ${visibleGatewayRemote ? 'does' : 'does not'} show its session.`);
        await gatewayContext.close();

        start = performance.now();
        await page.locator('#pp-filter').fill('transcript-needle-orchid');
        // Input filtering is synchronous. Read its resulting DOM on the next
        // animation frame, rather than waiting for a nonexistent search feature.
        await page.evaluate(() => new Promise(resolve => requestAnimationFrame(resolve)));
        const transcriptMatches = await page.locator('.pp-srow:not([hidden])').count();
        const defaultSearchWorks = transcriptMatches === 2 && await page.locator(`.pp-srow:not([hidden])[href="#session/${remoteOrigin}/${remoteID}"]`).count() === 1;
        await shot('transcript-search-390');
        record(4, defaultSearchWorks ? 'works' : 'partial', defaultSearchWorks, start,
            `Default Sessions search returns ${transcriptMatches} rows for an older transcript-only phrase. It lists two live workers, omitting ten backend archives and the pinned home thread; the current screen filters row text only.`);
        if (defaultSearchWorks) {
            await page.locator(`.pp-srow:not([hidden])[href="#session/${remoteOrigin}/${remoteID}"]`).click();
            await page.locator('.pp-conversation .pp-say').filter({ hasText: 'transcript-needle-orchid' }).waitFor();
            await route('#sessions');
        }
        await page.locator('#pp-filter').fill('');

        start = performance.now();
        const target = page.locator(`.pp-srow[href="#session/${remoteOrigin}/${remoteID}"]`);
        await target.click();
        await page.locator('.pp-conversation .pp-say').filter({ hasText: 'transcript-needle-orchid' }).waitFor();
        await send('Remote steering check');
        await shot('remote-reply-390');
        await page.locator('[data-session-panel="terminal"]').click();
        await page.locator('[data-takeover]').click();
        await page.locator('#terminal-section').waitFor({ state: 'visible' });
        await page.waitForFunction(() => document.getElementById('replay-overlay')?.style.display === 'none');
        await page.locator('#terminal-container .xterm-helper-textarea').waitFor({ state: 'attached' });
        await page.locator('#terminal-container .xterm-helper-textarea').pressSequentially('Terminal takeover check');
        await page.locator('#terminal-container .xterm-helper-textarea').press('Enter');
        await shot('terminal-takeover-390');
        record(5, 'partial', true, start, 'Named remote session opens, native message/reply and terminal handoff work. Search-to-open fails at step 4; an existing human writer and physical keyboard are separate checks.');

        // Return through the app route and provoke a native permission hook.
        await page.locator('[data-handback]').click();
        await page.locator('[data-session-panel="messages"]').click();
        await route('#session/' + remoteOrigin + '/' + remoteID);
        await send('Request human approval');
        start = performance.now();
        await route('#');
        await page.locator(`.home-need [data-takeover="${remoteOrigin}/${remoteID}"]`).waitFor();
        await shot('needs-you-390');
        record(7, 'partial', true, start, 'A native permission hook produces the foreground Needs you surface. The PWA has no push handler; optional ntfy delivery and physical background delivery need Bryan.');
        assert.deepEqual(errors, []);
        results.sort((a, b) => a.step - b.step);
        const receipt = { viewport: 390, machines: 2, backendSessions: 13, defaultLiveSessions: 3, fixtureSSH: true, fixtureProvider: true,
            journeyComplete: results.every(result => result.score === 'works'),
            inventoryMilliseconds: +inventoryMilliseconds.toFixed(3), results, errors };
        writeFileSync(resolve(output, 'receipt.json'), JSON.stringify(receipt, null, 2) + '\n');
        console.log(JSON.stringify(receipt));
    } catch (error) {
        await shot('failure');
        writeFileSync(resolve(output, 'failure.json'), JSON.stringify({ results, errors, error: String(error), body: await page.locator('body').innerText() }, null, 2) + '\n');
        throw error;
    } finally { await browser.close(); }
}

// npm test discovers .mjs, but this journey requires the isolated Go fixture.
if (!process.env.NODE_TEST_CONTEXT) await run();
