// The private messages' attachment fetcher (web/dmfiles.js) in node, no browser: driven by
// TestDebug1DmPreviewCap (debug1_test.go):
//
//	node web/e2e/dmfiles-test.mjs
//
// A picture's preview counts the bytes that really come (the size in the message is the sender's word); a download
// asked for isn't capped; another conversation revokes the object URLs. Prints OK at the end.

import { openFile, forgetFiles, cachedFile, PREVIEW_CAP } from '../dmfiles.js';
import { encryptFile } from '../e2e.js';

const fail = (why) => { console.error('FAIL: ' + why); process.exit(1); };
const url = (n) => '/f/' + String(n).padStart(32, '0') + '/file.sve';
const MB = 1024 * 1024;

// fetch is faked: each url serves a body, in 1 MB pieces; how much was pulled is counted
const bodies = new Map();
let pulled = 0;
let fetches = 0;
let cancelled = 0;
globalThis.fetch = async (u, opts = {}) => {
  fetches++;
  const b = bodies.get(u);
  if (!b) return new Response('', { status: 404 });
  let at = 0;
  const stream = new ReadableStream({
    pull(ctl) {
      if (at >= b.data.length) { ctl.close(); return; }
      const piece = b.data.subarray(at, at + MB);
      at += piece.length;
      pulled += piece.length;
      ctl.enqueue(piece);
    },
    cancel() { cancelled++; },
  }, { highWaterMark: 0 });
  const headers = b.length != null ? { 'content-length': String(b.length) } : {};
  return new Response(stream, { status: 200, headers });
};
const revoked = new Set();
const realRevoke = URL.revokeObjectURL.bind(URL);
URL.revokeObjectURL = (u) => { revoked.add(u); realRevoke(u); };

// 1. A hostile message: "image/png, 1 byte", the link a 40 MB upload, no length said: cut at the cap
const big = await encryptFile(new Uint8Array(40 * MB));
bodies.set(url(1), { data: big.data });
const hostile = { url: url(1), k: big.k, np: big.np, size: 1, mime: 'image/png', name: 'x.png' };
if (await openFile(hostile, PREVIEW_CAP) !== null) fail('a 40 MB body previewed');
if (pulled > PREVIEW_CAP + MB) fail('pulled ' + pulled + ' bytes for a preview');
if (!cancelled) fail('the download was not cancelled');
// Not fetched again for the next render
const f0 = fetches;
if (await openFile(hostile, PREVIEW_CAP) !== null || fetches !== f0) fail('fetched again after the cap');
// 2. A length said past the cap: nothing read
pulled = 0;
bodies.set(url(2), { data: big.data, length: big.data.length });
if (await openFile({ ...hostile, url: url(2) }, PREVIEW_CAP) !== null || pulled > MB) fail('a said length past the cap read: ' + pulled);
// A length that lies (says 1): the counted bytes still stop it
pulled = 0;
bodies.set(url(3), { data: big.data, length: 1 });
if (await openFile({ ...hostile, url: url(3) }, PREVIEW_CAP) !== null || pulled > PREVIEW_CAP + MB) fail('a lying length read ' + pulled);
// 3. A download asked for (a click): the whole file, decrypted
const got = await openFile({ ...hostile, url: url(1) });
if (!got || !got.startsWith('blob:')) fail('the download: ' + got);
// 4. An honest small picture previews, and is kept for this conversation
const png = new Uint8Array(5000).fill(7);
const small = await encryptFile(png);
bodies.set(url(4), { data: small.data, length: small.data.length });
const att = { url: url(4), k: small.k, np: small.np, size: png.length, mime: 'image/png', name: 'dot.png' };
const u = await openFile(att, PREVIEW_CAP);
if (!u || cachedFile(att.url) !== u) fail('a small picture: ' + u);
// 5. Another conversation: its URLs revoked, fetched again when it's back
forgetFiles();
if (!revoked.has(u) || !revoked.has(got) || cachedFile(att.url)) fail('not revoked');
const f1 = fetches;
const u2 = await openFile(att, PREVIEW_CAP);
if (!u2 || u2 === u || fetches !== f1 + 1) fail('not fetched again');
// 6. One that finishes after the switch isn't kept
const late = openFile(hostile, PREVIEW_CAP * 4);
forgetFiles();
if (await late !== null || cachedFile(url(1))) fail('kept after the switch');
console.log('OK');
