// File size checks before an upload (1.0.19). The server takes up to welcome.tier.limits.fileMB per file (1024 MB by
// default); a private (DM) file is encrypted in the browser's memory in one piece, so the web client takes those up
// to DM_WEB_CAP and sends bigger ones to the app.
export const MB = 1024 * 1024;

let serverMax = 0; // bytes the server takes per file (the welcome's tier limits; 0: not told)
export const fileMax = () => serverMax;
export function setFileMax(m) { serverMax = Math.max(0, Number(m?.tier?.limits?.fileMB) || 0) * MB; }
export const DM_WEB_CAP = 256 * MB;

// '' (fine), 'fileTooBig' (over the server's limit; maxBytes 0 = not told: the server answers), 'dmWebCap'
export function uploadVerdict(size, maxBytes, dm = false) {
  if (maxBytes > 0 && size > maxBytes) return 'fileTooBig';
  if (dm && size > DM_WEB_CAP) return 'dmWebCap';
  return '';
}
