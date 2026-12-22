import assert from 'node:assert/strict';
import { readFileSync, mkdirSync } from 'node:fs';
import { chromium } from 'playwright';
async function run() {
const browser = await chromium.launch({headless:true});
try {
    const page = await browser.newPage({viewport:{width:375,height:430}});
    const css = ['tokens.css','paper.css','shell/frame.css','session.css'].map(f => readFileSync(new URL('../src/'+f,import.meta.url),'utf8')).join('\n');
    await page.setContent(`<style>${css}</style><div id="paper"><main class="pp-main" data-view="session"><header class="pp-hdr">Session</header><div class="pp-session" data-panel="messages"><section class="pp-session-messages"><div class="pp-conversation"></div><form class="pp-composer"><div class="pp-compose-entry"><textarea></textarea><button>Send</button></div><div class="pp-delivery" role="status">Permission refused: this account cannot answer until the machine owner grants access. Your original answer was not sent and remains available to review.</div><div class="pp-queue-note"></div><div class="pp-check-delivery"><button>Check delivery</button></div></form></section></div></main></div>`);
    const status = page.locator('.pp-delivery');
    const box = await status.boundingBox();
    const metrics = await status.evaluate(e => ({scroll:e.scrollHeight, client:e.clientHeight, white:getComputedStyle(e).whiteSpace}));
    assert.ok(box.y >= 0 && box.y + box.height <= 430, 'status stays above keyboard');
    assert.equal(metrics.scroll, metrics.client, 'long permission refusal is not clipped');
    assert.equal(metrics.white, 'normal');
    if (process.env.WT_LAYOUT_EVIDENCE) { mkdirSync(process.env.WT_LAYOUT_EVIDENCE,{recursive:true}); await page.screenshot({path:process.env.WT_LAYOUT_EVIDENCE+'/keyboard-375.png'}); }
} finally { await browser.close(); }
}

if (!process.env.NODE_TEST_CONTEXT) await run();
