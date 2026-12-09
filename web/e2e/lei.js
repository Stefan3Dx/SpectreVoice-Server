// The owner's Lei grants in the web client, in headless Chromium through a real server; driven by
// TestWebLeiGrantE2E (lei_test.go):
//
//	node web/e2e/lei.js <server url> [screenshot dir]
//
// Bob and Ana come in; Ana prints "UID <her uid>" and waits for "GO" on stdin (the test makes her the server's
// owner meanwhile), then comes in again. From the Members tab: Bob's card has the grant form; 0 Lei is refused in
// the card's red line; 250 Lei with a reason → the toast "Bob: +250 Lei (now …)" at Ana's, "💰 Ana: +250 Lei · …"
// at Bob's. Ana's own row opens her card with the form: 1000 Lei → "You: +1000 Lei". Bob (a member) sees no form
// on Ana's card and his own row opens nothing. "OK" at the end; anything else: a message on stderr, exit 1.

const { chromium } = require('playwright');
const path = require('path');
const readline = require('readline');

const [base, shots] = process.argv.slice(2);
if (!base) {
  console.error('usage: lei.js <url> [dir]');
  process.exit(2);
}
const stdin = readline.createInterface({ input: process.stdin });
const lines = [];
let waiter = null;
stdin.on('line', (l) => { lines.push(l); if (waiter) waiter(); });
const waitStdin = (want) => new Promise((ok) => {
  const check = () => { const i = lines.indexOf(want); if (i >= 0) { lines.splice(i, 1); waiter = null; ok(); } };
  waiter = check;
  check();
});

async function enter(page, name) {
  await page.goto(base + '/app/', { waitUntil: 'load' });
  await page.waitForSelector('#uidNote:not(:empty)', { timeout: 15000 });
  await page.fill('#name', name);
  await page.click('#go');
  await page.waitForSelector('#app:not(.hidden) .tree .ch', { timeout: 15000 });
}

async function join(ctx, name) {
  const page = await ctx.newPage();
  page.on('pageerror', (e) => console.error(name + ' page error:', e.message));
  page.on('console', (m) => { if (m.type() === 'error') console.error(name + ' console:', m.text()); });
  await enter(page, name);
  return page;
}

const toastHas = (page, s) => page.waitForFunction((x) => {
  const t = document.querySelector('#toast');
  return t && !t.classList.contains('hidden') && t.textContent.includes(x);
}, s, { timeout: 15000 });

(async () => {
  const browser = await chromium.launch({ headless: true, args: ['--use-fake-ui-for-media-stream', '--use-fake-device-for-media-stream'] });
  const ctx = () => browser.newContext({ locale: 'en-US', viewport: { width: 1360, height: 820 } });
  try {
    const bob = await join(await ctx(), 'Bob');
    const ana = await join(await ctx(), 'Ana');
    const uid = (await ana.textContent('#uidNote')).replace(/^ID:\s*/, '').trim();
    console.log('UID ' + uid);
    await waitStdin('GO');
    await enter(ana, 'Ana'); // the same identity: now the owner, with give_lei

    // Bob's card: the form; a bad amount stays in the card; 250 with a reason
    await ana.click('#rpMembers');
    await ana.waitForSelector('#memList .drow:has(.mname:text-is("Bob"))', { timeout: 15000 });
    await ana.click('#memList .drow:has(.mname:text-is("Bob"))');
    await ana.waitForSelector('#volPop:not(.hidden) #leiAmount', { timeout: 5000 });
    await ana.fill('#leiAmount', '0');
    await ana.click('#leiGive');
    await ana.waitForFunction(() => {
      const e = document.querySelector('#leiErr');
      return e && !e.classList.contains('hidden') && e.textContent.includes('whole number');
    }, null, { timeout: 5000 });
    await ana.fill('#leiAmount', '250');
    await ana.fill('#leiReason', 'won the quiz');
    if (shots) await ana.screenshot({ path: path.join(shots, 'lei-web-card.png') });
    await ana.click('#leiGive');
    await toastHas(ana, 'Bob: +250 Lei (now ');
    await toastHas(bob, '💰 Ana: +250 Lei · won the quiz');
    await ana.waitForSelector('#volPop.hidden', { state: 'attached', timeout: 5000 });

    // Her own row: her own purse
    await ana.click('#memList .drow:has(.mname:text-is("Ana (you)")), #memList .drow:has(.mname:text-matches("^Ana"))');
    await ana.waitForSelector('#volPop:not(.hidden) #leiAmount', { timeout: 5000 });
    if (shots) await ana.screenshot({ path: path.join(shots, 'lei-web-self.png') });
    await ana.fill('#leiAmount', '1000');
    await ana.click('#leiGive');
    await toastHas(ana, 'You: +1000 Lei (now ');

    // Bob, a member: no form on Ana's card, nothing on his own row
    await bob.click('#rpMembers');
    await bob.waitForSelector('#memList .drow:has(.mname:text-is("Ana"))', { timeout: 15000 });
    await bob.click('#memList .drow:has(.mname:text-is("Ana"))');
    await bob.waitForSelector('#volPop:not(.hidden) #memMessage', { timeout: 5000 });
    if (await bob.$('#volPop #leiAmount')) throw new Error('a member sees the grant form');
    await bob.keyboard.press('Escape');
    await bob.evaluate(() => document.querySelector('#volPop').classList.add('hidden'));
    await bob.click('#memList .drow:has(.mname:text-matches("^Bob"))');
    await bob.waitForTimeout(300);
    if (await bob.$('#volPop:not(.hidden)')) throw new Error("a member's own row opened a card");
    console.log('OK');
  } catch (e) {
    console.error('lei e2e failed:', e.message);
    process.exitCode = 1;
  } finally {
    await browser.close();
    stdin.close();
  }
})();
