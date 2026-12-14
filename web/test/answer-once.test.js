import test from 'node:test';
import assert from 'node:assert/strict';
import { createRequire } from 'node:module';
import { fileURLToPath } from 'node:url';
import { chromium } from 'playwright';
import { x25519 } from '@noble/curves/ed25519.js';
import { createServer } from 'vite';

const root = fileURLToPath(new URL('..', import.meta.url));
const require = createRequire(import.meta.url);

test('answer from home stays in reader and checks the original dropped response without losing a typed draft', { timeout: 60000 }, async () => {
    const bundle = await require('esbuild').build({ entryPoints: [root + '/test/support/send-fixture.js'], bundle: true, write: false, format: 'iife', platform: 'browser' });
    const server = await createServer({ root, server: { host: '127.0.0.1', port: 0 }, logLevel: 'silent' });
    await server.listen();
    const origin = server.resolvedUrls.local[0].replace(/\/$/, '');
    const browser = await chromium.launch({ headless: true });
    const context = await browser.newContext({ viewport: { width: 375, height: 812 } });
    const calls = [], frames = [], sockets = [], errors = [];
    let allowReceipt = false;
    const life = { session_id: 'same', agent: 'claude', provider_session_id: 'provider', state: 'needs_input', state_source: 'claude_hook', ready: true, process_alive: true, cursor: 5, head_cursor: 5, state_cursor: 5, events: [] };
    const wings = ['first', 'second'].map(wing_id => ({ wing_id, name: wing_id, hostname: wing_id, user_id: 'owner', online: true }));
    const sessions = wings.map(w => ({ wing_id: w.wing_id, session_id: 'same', name: 'Waiting question ' + w.wing_id, agent: 'claude', user_id: 'owner', needs_attention: true, lifecycle: { ...life, reason: 'Choose an answer' } }));
    try {
        await context.exposeBinding('fixtureFrameSent', (_, frame) => frames.push(frame));
        await context.exposeBinding('fixtureSocketOpened', (_, url) => sockets.push(url));
        await context.exposeBinding('sendFixtureRequest', (_, call) => {
            calls.push(call);
            if (call.type === 'wing.info') return { hostname: call.wingId, agents: ['claude'], platform: 'linux' };
            if (call.type === 'sessions.list') return { sessions: sessions.filter(s => s.wing_id === call.wingId) };
            if (call.type === 'sessions.inventory') return { version: 'wingthing.session-inventory.v1', wing_id: call.wingId, sessions: [], complete: true };
            if (call.type === 'pty.attention_ack') return {};
            if (call.operation === 'session_action' && call.arguments.operation === 'terminal_read') return { ansi: 'Waiting' };
            if (call.operation === 'terminal_read') return { ansi: 'Waiting' };
            if (call.operation === 'session_prompt') return { fixtureDropResponse: true };
            if (call.operation === 'session_read') return { lifecycle: life, ...(call.arguments.original_request && allowReceipt ? { receipt: { ...call.arguments.original_request, session_id: 'same', status: 'waiting_answer_delivered', transport_enqueued: true } } : {}) };
            throw Error('Unexpected frame: ' + JSON.stringify(call));
        });
        await context.addInitScript({ content: bundle.outputFiles[0].text });
        await context.addInitScript(({ wings, sessions }) => {
            if (window.top !== window) return;
            localStorage.setItem('wt_cache_owner_v1', 'owner');
            localStorage.setItem('wt_wings', JSON.stringify(wings));
            localStorage.setItem('wt_sessions', JSON.stringify(sessions.map(s => ({ ...s, id: s.session_id }))));
        }, { wings, sessions });
        const page = await context.newPage();
        page.on('pageerror', error => errors.push(error.message));
        await page.route('**/api/app/**', async route => {
            const path = new URL(route.request().url()).pathname;
            const body = path.endsWith('/me') ? { id: 'owner', email: 'owner@example.test', relay_allowed: true, has_passkeys: true } : path.endsWith('/wings') ? wings.map(w => ({ ...w, public_key: null })) : [];
            if (path.endsWith('/wings')) for (const wing of body) wing.public_key = Buffer.from(x25519.getPublicKey(new Uint8Array(32).fill(43))).toString('base64');
            await route.fulfill({ json: body });
        });
        await page.goto(origin + '/');
        await page.locator('.home-need').filter({ hasText: 'first' }).getByRole('link', { name: 'Answer' }).click();
        await page.locator('#pp-message:not([disabled])').waitFor();
        assert.equal(await page.locator('[data-takeover]:visible').count(), 1);
        // Model iOS: the layout viewport stays 812px while only visualViewport shrinks.
        const bounds = await page.evaluate(() => {
            Object.defineProperty(window.visualViewport, 'height', { configurable: true, value: 430 });
            window.visualViewport.dispatchEvent(new Event('resize'));
            const status = document.querySelector('#paper .pp-delivery');
            status.textContent = 'Permission refused: this account cannot answer until the machine owner grants access. Your original answer was not sent and remains available to review.';
            const rect = status.getBoundingClientRect();
            return { top: rect.top, bottom: rect.bottom, scroll: status.scrollHeight, client: status.clientHeight, shell: document.querySelector('#paper').getBoundingClientRect().height, layout: innerHeight };
        });
        assert.equal(bounds.layout, 812);
        assert.equal(bounds.shell, 430);
        assert.ok(bounds.top >= 0 && bounds.bottom <= 430, JSON.stringify(bounds));
        assert.equal(bounds.scroll, bounds.client);
        await page.evaluate(() => { delete window.visualViewport.height; window.visualViewport.dispatchEvent(new Event('resize')); });

        await page.locator('#pp-message').fill('Yes');
        await page.locator('#paper [data-composer] [type=submit]').click();
        await page.locator('#paper [data-check-receipt]:not([disabled])').waitFor();
        for (let i = 0; i < 100 && !calls.some(c => c.operation === 'session_prompt'); i++) await new Promise(resolve => setTimeout(resolve, 50));
        const prompt = calls.find(c => c.operation === 'session_prompt');
        assert.ok(prompt);
        await page.reload();
        await page.locator('#pp-message:not([disabled])').waitFor();
        await page.evaluate(() => { location.hash = '#session/second/same'; });
        await page.waitForFunction(() => document.querySelector('#paper [data-composer]')?.dataset.composer === 'second/same');
        assert.equal(await page.locator('#paper [data-check-receipt]:not([disabled])').count(), 0);
        await page.evaluate(() => { location.hash = '#session/first/same'; });
        await page.waitForFunction(() => document.querySelector('#paper [data-composer]')?.dataset.composer === 'first/same');
        await page.locator('#pp-message:not([disabled])').waitFor();
        await page.locator('#pp-message').fill('A newer draft');
        allowReceipt = true;
        await page.locator('#paper [data-check-receipt]:not([disabled])').click();
        await page.waitForFunction(() => document.querySelector('#paper [data-check-receipt]')?.disabled);
        const read = calls.filter(c => c.arguments?.original_request).at(-1);
        assert.equal(read.wingId, 'first');
        assert.deepEqual(read.arguments.original_request, { request_id: prompt.arguments.request_id, provider_session_id: 'provider', answer_to_state_cursor: 5 });
        assert.equal(calls.filter(c => c.operation === 'session_prompt').length, 1);
        assert.equal(await page.locator('#pp-message').inputValue(), 'A newer draft');
        assert.equal(calls.filter(c => /takeover/i.test(c.type + ' ' + (c.operation || ''))).length, 0);
        assert.ok(frames.length > 0);
        assert.equal(frames.filter(frame => frame.type !== 'tunnel.req').length, 0);
        assert.equal(sockets.filter(url => /pty|terminal/i.test(url)).length, 0);
        assert.deepEqual(errors, []);
    } finally { await context.close(); await browser.close(); await server.close(); }
});
