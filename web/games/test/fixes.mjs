// The web games' screens and keeper after the PC round's class of bugs: node web/games/test/fixes.mjs (TestWebGamesRules
// runs it). A fake DOM stands in for the browser. Prints "OK n".

import assert from 'node:assert/strict';
import { seeded } from '../util.js';
import * as R from '../rules.js';
import { createHub } from '../hub.js';

class Fake {
  constructor(tag) { this.tagName = tag; this.children = []; this.dataset = {}; this.attrs = {}; this.className = ''; this.textContent = ''; this.style = {}; this.disabled = false; }
  append(...k) { this.children.push(...k); }
  setAttribute(a, v) { this.attrs[a] = v; }
  walk(f) { f(this); for (const c of this.children) if (c instanceof Fake) c.walk(f); }
  find(pred) { const out = []; this.walk((e) => { if (pred(e)) out.push(e); }); return out; }
}
globalThis.document = { createElement: (t) => new Fake(t), getElementById: () => null };
const { views } = await import('../views.js');

let n = 0;
const failures = [];
function test(name, f) { try { f(); n++; } catch (e) { failures.push(name + ': ' + (e.stack || e)); } }

const players = [{ uid: 'a', name: 'A' }, { uid: 'b', name: 'B' }];
function view(kind, purse, ui = {}, seat = 0, n2 = 1) {
  const ps = players.slice(0, n2);
  const o = R.start(kind, { players: ps, host: true, purse: () => purse }, null, seeded(5));
  const plays = [];
  return { v: { t: { id: 't1', kind, players: ps }, st: o.state, seat, host: true, purse, priv: null, ui, play: (m) => plays.push(m), redraw() {} }, plays };
}
const click = (e) => e.onclick();

test('slots: a typed stake above the purse (after a loss) is brought down, shown and played', () => {
  const { v, plays } = view('SLOTS', 40, { stake: '500' });
  const root = views.SLOTS(v);
  const inp = root.find((e) => e.tagName === 'input')[0];
  assert.equal(inp.value, 40, 'the box shows what can be played');
  click(root.find((e) => e.id === 'gmSpin')[0]);
  assert.deepEqual(plays, [{ op: 'spin', v: 40 }]);
});

test('slots: a stake of 0 or junk is raised to 1; over the table top is lowered', () => {
  for (const [typed, purse, want] of [['0', 100, 1], ['abc', 100, 10], ['-5', 100, 1], ['999999', 99999, 2000]]) {
    const { v, plays } = view('SLOTS', purse, { stake: typed });
    click(views.SLOTS(v).find((e) => e.id === 'gmSpin')[0]);
    assert.equal(plays[0].v, want, typed);
  }
});

test('blackjack: the bet is brought down to the purse', () => {
  const { v, plays } = view('BLACKJACK', 30, { bet: '200', lastBet: 200 });
  const root = views.BLACKJACK(v);
  assert.equal(root.find((e) => e.tagName === 'input')[0].value, 30);
  click(root.find((e) => e.id === 'gmBet')[0]);
  assert.deepEqual(plays, [{ op: 'bet', v: 30 }]);
});

test('roulette: the chip in hand drops to one the purse covers; none fits: the cells are off', () => {
  let { v, plays } = view('ROULETTE', 30, { chip: 500 });
  let root = views.ROULETTE(v);
  click(root.find((e) => e.dataset.bet === 'red:0')[0]);
  assert.deepEqual(plays, [{ op: 'bet', type: 'red', value: 0, v: 25 }]);
  assert.ok(root.find((e) => e.className.includes('gm-chipbtn on')).length === 1);
  ({ v, plays } = view('ROULETTE', 3, { chip: 100 }));
  root = views.ROULETTE(v);
  const cells = root.find((e) => e.dataset.bet);
  assert.ok(cells.length > 10 && cells.every((c) => c.disabled), 'a purse under the smallest chip bets nothing');
  assert.deepEqual(plays, []);
});

test('poker: a typed raise above what the purse allows is brought down', () => {
  const o = R.start('POKER', { players, host: true, purse: () => 1000 }, null, seeded(7));
  const st = o.state;
  const plays = [];
  const v = { t: { id: 't2', kind: 'POKER', players }, st, seat: st.turn, host: true, purse: 60, priv: null, ui: { raise: '9999' }, play: (m) => plays.push(m), redraw() {} };
  const root = views.POKER(v);
  click(root.find((e) => e.id === 'gmRaise')[0]);
  const most = st.bet[st.turn] + Math.min(st.stack[st.turn], 60);
  assert.equal(plays[0].v, most);
  assert.ok(most <= st.bet[st.turn] + 60);
});

// ====== The keeper's moves passed on to the server ======

function houseHub() {
  const msgs = [];
  const hub = createHub({ send: (m) => { msgs.push(m); return true; }, kept: () => ({ lei: {}, scores: {}, pots: {} }), caps: () => new Set(['add', 'incr', 'pot', 'house', 'lei']), online: () => true, me: () => ({ uid: 'ana', name: 'Ana' }), present: () => null, now: () => 1_700_000_000_000, text: (k) => k, rnd: seeded(4) });
  return { hub, msgs };
}

test('a move the server refuses is not left pending', () => {
  const { hub, msgs } = houseHub();
  const id = hub.create('SLOTS');
  hub.server({ t: 'housed', id, ref: msgs.find((m) => m.t === 'pot')?.ref, state: hub.tables.get(id).state });
  hub.play(id, { op: 'spin', v: 25 });
  const sent = msgs.filter((m) => m.t === 'house').at(-1);
  assert.ok(sent && hub.housePending(id) >= 1);
  hub.server({ t: 'error', op: 'house', why: 'funds', id, ref: sent.ref });
  assert.equal(hub.housePending(id), 0);
});

test('leaving a table forgets its pending moves; a new connection forgets them all', () => {
  const { hub, msgs } = houseHub();
  const id = hub.create('SLOTS');
  hub.play(id, { op: 'spin', v: 25 });
  hub.play(id, { op: 'spin', v: 25 });
  assert.ok(hub.housePending(id) >= 2);
  hub.leave(id);
  assert.equal(hub.housePending(), 0, 'nobody waits for answers of a table that is gone');
  const b = houseHub();
  const id2 = b.hub.create('SLOTS');
  b.hub.play(id2, { op: 'spin', v: 25 });
  assert.ok(b.hub.housePending() >= 1);
  b.hub.server({ t: 'open' });
  assert.equal(b.hub.housePending(), 0, 'what was sent on the old connection is never answered');
  const c = houseHub();
  const id3 = c.hub.create('SLOTS');
  c.hub.play(id3, { op: 'spin', v: 25 });
  c.hub.leftServer();
  assert.equal(c.hub.housePending(), 0);
});

if (failures.length) { for (const f of failures) console.error('FAIL ' + f); process.exit(1); }
console.log('OK ' + n);
