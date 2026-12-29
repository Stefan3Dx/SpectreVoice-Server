// The web client's size checks before an upload (web/filelimit.js), in node: driven by TestWebFileLimit:
//
//	node web/e2e/filelimit-test.mjs
import { uploadVerdict, DM_WEB_CAP, MB, setFileMax, fileMax } from '../filelimit.js';

const fail = (why) => { console.error('FAIL: ' + why); process.exit(1); };
const eq = (a, b, what) => { if (a !== b) fail(what + ': ' + a + ' != ' + b); };

// the welcome's tier limits say 1024 MB: a file at the limit goes, one byte over is refused before any upload
setFileMax({ tier: { limits: { fileMB: 1024 } } });
eq(fileMax(), 1024 * MB, 'max from the welcome');
eq(uploadVerdict(1024 * MB, fileMax()), '', 'at the limit');
eq(uploadVerdict(1024 * MB + 1, fileMax()), 'fileTooBig', 'one byte over');
// a server that says nothing: the server answers (413)
setFileMax({});
eq(uploadVerdict(5000 * MB, fileMax()), '', 'limit unknown');
// private files are encrypted in memory in one piece: 256 MB in the browser, bigger from the app
setFileMax({ tier: { limits: { fileMB: 1024 } } });
eq(uploadVerdict(DM_WEB_CAP, fileMax(), true), '', 'a private file at the web cap');
eq(uploadVerdict(DM_WEB_CAP + 1, fileMax(), true), 'dmWebCap', 'a private file over the web cap');
eq(uploadVerdict(DM_WEB_CAP + 1, fileMax(), false), '', 'a channel file of that size is fine');
eq(uploadVerdict(2000 * MB, fileMax(), true), 'fileTooBig', 'the server limit is checked first');
console.log('OK');
