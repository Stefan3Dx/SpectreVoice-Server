// A private message's encrypted attachment, fetched and opened here (dm.js): no DOM, so node can test it
// (TestDebug1DmPreviewCap). The size a message says its file has is the sender's word: what is fetched for a
// preview nobody asked for is capped by the bytes that really come, and the object URLs made here are revoked when
// the conversation changes (forgetFiles).

import * as E from './e2e.js';

// The most a picture's preview may fetch on its own: 15 MB of picture, sealed (16 bytes more per E.CHUNK), and
// some room. Bigger ones open on a click only.
export const PREVIEW_CAP = 16 * 1024 * 1024;
// What a preview's message may say it is (the sender's word: a cheap first filter, PREVIEW_CAP is the gate).
export const PREVIEW_SAYS = 15 * 1024 * 1024;

const blobs = new Map(); // url -> object URL, for this conversation
const tooBig = new Set(); // urls whose preview passed the cap (not fetched again on every render)
let gen = 0;

export const cachedFile = (url) => blobs.get(url);
export const previewRefused = (url) => tooBig.has(url);

// readCapped: the body of r, or null once it has more than cap bytes (the rest isn't downloaded). cap 0: all.
export async function readCapped(r, cap) {
  if (!cap) return new Uint8Array(await r.arrayBuffer());
  const said = Number(r.headers.get('content-length'));
  if (said > cap) {
    try { await r.body?.cancel(); } catch { /* gone already */ }
    return null;
  }
  if (!r.body) {
    const all = new Uint8Array(await r.arrayBuffer());
    return all.length > cap ? null : all;
  }
  const reader = r.body.getReader();
  const parts = [];
  let total = 0;
  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;
    total += value.length;
    if (total > cap) {
      try { await reader.cancel(); } catch { /* gone already */ }
      return null;
    }
    parts.push(value);
  }
  const out = new Uint8Array(total);
  let at = 0;
  for (const p of parts) { out.set(p, at); at += p.length; }
  return out;
}

// openFile: an object URL of the attachment decrypted, or null (a bad link, or past cap: a preview's
// PREVIEW_CAP; 0 or none for a download the person asked for).
export async function openFile(att, cap = 0) {
  if (!/^\/f\/[0-9a-f]{32}\/[A-Za-z0-9._-]{1,120}$/.test(att.url)) return null;
  if (blobs.has(att.url)) return blobs.get(att.url);
  if (cap && tooBig.has(att.url)) return null;
  const mine = gen;
  const r = await fetch(att.url);
  if (!r.ok) throw new Error('HTTP ' + r.status);
  const data = await readCapped(r, cap);
  if (!data) {
    if (mine === gen) tooBig.add(att.url);
    return null;
  }
  const plain = await E.decryptFile(data, att.k, att.np);
  const u = URL.createObjectURL(new Blob([plain], { type: /^image\/(png|jpeg|gif|webp)$/.test(att.mime) ? att.mime : 'application/octet-stream' }));
  if (mine !== gen) {
    // The conversation changed meanwhile: not kept (a preview's is shown nowhere now; a download asked for still
    // gets a minute to start)
    if (cap) { URL.revokeObjectURL(u); return null; }
    setTimeout(() => URL.revokeObjectURL(u), 60_000);
    return u;
  }
  blobs.set(att.url, u);
  return u;
}

// forgetFiles: another conversation is open: this one's object URLs go (and what's on the way isn't kept).
export function forgetFiles() {
  gen++;
  for (const u of blobs.values()) URL.revokeObjectURL(u);
  blobs.clear();
  tooBig.clear();
}
