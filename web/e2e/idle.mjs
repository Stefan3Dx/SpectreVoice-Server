// First load and idle cost of the web client, in headless Chrome driven over the DevTools protocol (no playwright):
//
//	node web/e2e/idle.mjs <chrome-headless-shell.exe> <server url> <profile dir> [seconds idle]
//
// Prints one JSON line: bytes and requests before the first paint and by the end of the load, time to the first
// paint, the heap after connecting, long tasks, and, for a connected idle tab, with the games hub open, and with the tab
// hidden: timers and animation frames run per second (and the busiest callers). No microphone permission is
// granted, audio is muted, nothing of the owner's devices is used.
import { spawn } from 'node:child_process';

const [chrome, base, prof, secs = '10'] = process.argv.slice(2);
if (!base) { console.error('usage: idle.mjs <chrome> <url> <profile dir> [seconds]'); process.exit(2); }
const PORT = 9300 + Math.floor(Math.random() * 500);
const proc = spawn(chrome, [`--remote-debugging-port=${PORT}`, `--user-data-dir=${prof}`, '--mute-audio', '--no-first-run', '--disable-gpu', '--use-fake-ui-for-media-stream=false', '--deny-permission-prompts', 'about:blank'], { stdio: 'ignore' });
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
async function json(path) { for (let i = 0; i < 50; i++) { try { return await (await fetch(`http://127.0.0.1:${PORT}${path}`)).json(); } catch { await sleep(100); } } throw new Error('no chrome'); }

const probe = `(() => {
  const st = { timers: {}, raf: 0, rafBy: {}, long: 0, longMs: 0, listeners: 0, on: true };
  window.__idle = st;
  const where = () => { const m = (new Error().stack || '').split('\\n').slice(3).find((l) => /\\/(app|[a-z0-9]+)\\.js|games\\//.test(l)) || ''; return m.replace(/^.*\\/(web\\/)?/, '').replace(/\\)$/, '').slice(0, 60); };
  for (const fn of ['setInterval', 'setTimeout']) {
    const orig = window[fn];
    window[fn] = function (cb, ms, ...a) {
      if (typeof cb !== 'function') return orig.call(this, cb, ms, ...a);
      const w = fn + ' ' + (ms | 0) + 'ms ' + where();
      return orig.call(this, function (...x) { if (st.on) st.timers[w] = (st.timers[w] || 0) + 1; return cb.apply(this, x); }, ms, ...a);
    };
  }
  const raf = window.requestAnimationFrame;
  window.requestAnimationFrame = function (cb) { const w = where(); return raf.call(this, function (t) { if (st.on) { st.raf++; st.rafBy[w] = (st.rafBy[w] || 0) + 1; } return cb(t); }); };
  const add = EventTarget.prototype.addEventListener;
  EventTarget.prototype.addEventListener = function (t, l, o) { st.listeners++; return add.call(this, t, l, o); };
  try { new PerformanceObserver((l) => { for (const e of l.getEntries()) { st.long++; st.longMs += e.duration; } }).observe({ type: 'longtask', buffered: true }); } catch {}
})()`;

let ws, id = 0; const pend = new Map(); let sess = '';
const send = (method, params = {}, s = sess) => new Promise((res, rej) => { const i = ++id; pend.set(i, [res, rej]); ws.send(JSON.stringify({ id: i, method, params, ...(s ? { sessionId: s } : {}) })); });
const reqs = []; let paintAt = 0, t0 = 0;
const evalJS = async (expr) => { const r = await send('Runtime.evaluate', { expression: expr, returnByValue: true, awaitPromise: true }); if (r.exceptionDetails) throw new Error(JSON.stringify(r.exceptionDetails.exception?.description || r.exceptionDetails)); return r.result.value; };
async function window10(label, ms, out) {
  await evalJS('(() => { const s = window.__idle; s.timers = {}; s.raf = 0; s.rafBy = {}; s.long = 0; s.longMs = 0; })()');
  await sleep(ms);
  const r = await evalJS('JSON.stringify(window.__idle)');
  const s = JSON.parse(r), sec = ms / 1000;
  const sum = Object.values(s.timers).reduce((a, b) => a + b, 0);
  out[label] = { timersPerSec: +(sum / sec).toFixed(2), rafPerSec: +(s.raf / sec).toFixed(2), longTasks: s.long, top: Object.entries({ ...s.timers, ...Object.fromEntries(Object.entries(s.rafBy).map(([k, v]) => ['raf ' + k, v])) }).sort((a, b) => b[1] - a[1]).slice(0, 4).map(([k, v]) => `${k}: ${(v / sec).toFixed(1)}/s`) };
}
try {
  const v = await json('/json/version');
  ws = new WebSocket(v.webSocketDebuggerUrl);
  await new Promise((r) => { ws.onopen = r; });
  ws.onmessage = (ev) => {
    const m = JSON.parse(ev.data);
    if (m.id && pend.has(m.id)) { const [res, rej] = pend.get(m.id); pend.delete(m.id); m.error ? rej(new Error(m.error.message)) : res(m.result); return; }
    if (m.method === 'Network.responseReceived') reqs.push({ url: m.params.response.url, at: Date.now(), len: 0, id: m.params.requestId, type: m.params.type });
    if (m.method === 'Network.loadingFinished') { const r = reqs.find((x) => x.id === m.params.requestId); if (r) { r.len = m.params.encodedDataLength; r.fin = Date.now(); } }
  };
  const { targetId } = await send('Target.createTarget', { url: 'about:blank' }, '');
  sess = (await send('Target.attachToTarget', { targetId, flatten: true }, '')).sessionId;
  await send('Page.enable'); await send('Network.enable'); await send('Runtime.enable'); await send('HeapProfiler.enable');
  await send('Network.setCacheDisabled', { cacheDisabled: true });
  await send('Page.addScriptToEvaluateOnNewDocument', { source: probe });
  await send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });
  t0 = Date.now();
  await send('Page.navigate', { url: base + '/app/' });
  await sleep(200);
  for (let i = 0; i < 100 && !(await evalJS('document.getElementById("uidNote")?.textContent.length > 0')); i++) await sleep(150);
  const paints = JSON.parse(await evalJS('JSON.stringify(performance.getEntriesByType("paint").map((e) => [e.name, e.startTime]))'));
  const fcp = (paints.find((p) => p[0] === 'first-contentful-paint') || [0, 0])[1];
  const nav = JSON.parse(await evalJS('JSON.stringify(performance.getEntriesByType("resource").map((e) => [e.name, e.startTime + e.duration, e.encodedBodySize, e.initiatorType]))'));
  const beforePaint = nav.filter((r) => r[1] <= fcp + 1);
  const out = { firstContentfulPaintMs: Math.round(fcp), requestsBeforeFirstPaint: beforePaint.length, bytesBeforeFirstPaint: beforePaint.reduce((a, r) => a + r[2], 0) };
  await evalJS('(() => { document.getElementById("name").value = "Idle"; document.getElementById("go").click(); })()');
  const tCon = Date.now();
  for (let i = 0; i < 100 && !(await evalJS('!!document.querySelector("#app:not(.hidden) .tree .ch")')); i++) await sleep(150);
  out.connectMs = Date.now() - tCon;
  await sleep(2500);
  const all = JSON.parse(await evalJS('JSON.stringify(performance.getEntriesByType("resource").map((e) => [e.name, e.encodedBodySize]))'));
  out.requestsAfterConnect = all.length; out.bytesAfterConnect = all.reduce((a, r) => a + r[1], 0);
  out.gamesModulesLoaded = all.filter((r) => /\/games\//.test(r[0])).length;
  await send('HeapProfiler.collectGarbage');
  const heap = await send('Runtime.getHeapUsage');
  out.heapMB = +(heap.usedSize / 1048576).toFixed(2);
  out.listenersAfterConnect = await evalJS('window.__idle.listeners');
  const ms = Number(secs) * 1000;
  await window10('idleConnected', ms, out);
  await evalJS('window.svGames && window.svGames.open()');
  await sleep(1000);
  const all2 = JSON.parse(await evalJS('JSON.stringify(performance.getEntriesByType("resource").map((e) => e.name))'));
  out.gamesModulesAfterOpen = all2.filter((r) => /\/games\//.test(r)).length;
  await window10('gamesHubOpen', ms, out);
  await evalJS('document.querySelector("dialog[open]")?.close()');
  await evalJS(`Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => 'hidden' }); Object.defineProperty(document, 'hidden', { configurable: true, get: () => true }); document.dispatchEvent(new Event('visibilitychange'))`);
  await window10('tabHidden', ms, out);
  await evalJS(`delete document.visibilityState; delete document.hidden; document.dispatchEvent(new Event('visibilitychange'))`);
  // A reconnect: the listeners added again?
  const l0 = await evalJS('window.__idle.listeners');
  await evalJS('(() => { const ws = [...(window.__sockets || [])]; })()');
  out.listenersAfterUse = await evalJS('window.__idle.listeners') - l0;
  console.log(JSON.stringify(out));
} finally {
  try { ws?.close(); } catch {}
  proc.kill();
}
