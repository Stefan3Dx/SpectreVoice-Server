// End-to-end check of the web client's answer to the server's chat budget ("slow", limits.go), in headless
// Chromium, driven by TestWebSlowE2E (webapp_chat_test.go) with chatBurst 1 and a refill of one line a minute:
//
//	node web/e2e/slow.js <server url>
//
// Ana connects and says "one" (kept). With a half-written "draft" in the box she says "two" (refused "slow"): the
// line comes off and its words come back in the box after the draft ("draft two"), the toast is the translated
// "Slow down a little.", and "one" stays. Prints "OK" at the end; anything else: a message on stderr, exit 1.

const { chromium } = require('playwright');

const [base] = process.argv.slice(2);
if (!base) {
  console.error('usage: slow.js <url>');
  process.exit(2);
}

(async () => {
  const browser = await chromium.launch({ headless: true });
  try {
    const ctx = await browser.newContext({ locale: 'en-US', viewport: { width: 1280, height: 800 } });
    const page = await ctx.newPage();
    page.on('pageerror', (e) => console.error('page error:', e.message));
    await page.goto(base + '/app/', { waitUntil: 'load' });
    await page.waitForSelector('#uidNote:not(:empty)', { timeout: 15000 });
    await page.fill('#name', 'Ana');
    await page.click('#go');
    await page.waitForSelector('#app:not(.hidden) .tree .ch', { timeout: 15000 });

    await page.fill('#say', 'one');
    await page.press('#say', 'Enter');
    await page.waitForSelector('#msgList .msg:not(.pending):has(.text:text-is("one"))', { timeout: 10000 });

    // a draft in the box, then a line the server refuses
    await page.fill('#say', 'draft');
    await page.evaluate(() => import('./chat.js').then((m) => m.say('two')));
    await page.waitForFunction(() => document.querySelector('#say').value === 'draft two', null, { timeout: 10000 })
      .catch(async () => { throw new Error('box ' + JSON.stringify(await page.inputValue('#say')) + ', lines ' + JSON.stringify(await page.locator('#msgList').innerText())); });
    await page.waitForSelector('text=Slow down a little.', { timeout: 5000 });
    const pending = await page.locator('#msgList .msg.pending').count();
    if (pending !== 0) throw new Error(pending + ' pending lines left');
    if (await page.locator('#msgList .msg:has(.text:text-is("one"))').count() !== 1) throw new Error('"one" is gone');
    console.log('OK');
  } catch (e) {
    console.error(e.message || String(e));
    process.exitCode = 1;
  } finally {
    await browser.close();
  }
})();
