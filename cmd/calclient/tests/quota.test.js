// Unit tests for web/shared/store/quota.js (size formatting, RFC 4331 quota
// parsing and classification, the loadQuota request) and for the storage
// refusals core.js maps to specific messages. loadQuota runs against a stubbed
// fetch, as in sharing.test.js, with xml-stub.js standing in for the browser's
// DOMParser so the multistatus is really parsed.

import test from 'node:test';
import assert from 'node:assert/strict';
import * as quota from '../web/shared/store/quota.js';
import { state, bus, DavError, quotaProblem } from '../web/shared/store/core.js';
import { installDOMParser } from './xml-stub.js';

const MB = 1024 * 1024;

// props builds the Map a dav.msResponses entry carries, from {local: text}.
function props(o) {
  return new Map(Object.entries(o).map(([local, text]) => [`{DAV:}${local}`, { textContent: text }]));
}

// multistatus answers a Depth:0 PROPFIND: `found` props with 200, `missing`
// ones in a 404 propstat (how a server reports a property it doesn't have).
function multistatus(href, found, missing = '') {
  return `<?xml version="1.0" encoding="utf-8"?>
<d:multistatus xmlns:d="DAV:"><d:response><d:href>${href}</d:href>
  <d:propstat><d:prop>${found}</d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat>
  ${missing && `<d:propstat><d:prop>${missing}</d:prop><d:status>HTTP/1.1 404 Not Found</d:status></d:propstat>`}
</d:response></d:multistatus>`;
}

function stubFetch(answer) {
  const calls = [];
  globalThis.fetch = async (url, opts = {}) => {
    calls.push({ method: opts.method || 'GET', url, headers: opts.headers || {}, body: opts.body ?? null });
    const { status = 207, body = '' } = answer();
    return new Response(body, { status, headers: { 'Content-Type': 'application/xml; charset=utf-8' } });
  };
  return calls;
}

let savedFetch, removeDOMParser, savedConsoleError;
test.beforeEach(() => {
  savedFetch = globalThis.fetch;
  removeDOMParser = installDOMParser();
  globalThis.sessionStorage = { getItem: () => null, setItem: () => {}, removeItem: () => {} };
  // DavError logs every failed exchange; keep the test output readable.
  savedConsoleError = console.error;
  console.error = () => {};
  state.calHome = '/calendars/bob/';
  state.abHome = '/addressbooks/bob/';
  state.quota = null;
});
test.afterEach(() => {
  globalThis.fetch = savedFetch;
  removeDOMParser();
  delete globalThis.sessionStorage;
  console.error = savedConsoleError;
});

test('formatBytes shows one decimal in KB/MB with 1 KB = 1024 bytes', () => {
  assert.equal(quota.formatBytes(0), '0 KB');
  assert.equal(quota.formatBytes(512), '0.5 KB');
  assert.equal(quota.formatBytes(1024), '1 KB');
  assert.equal(quota.formatBytes(150 * 1024), '150 KB');
  assert.equal(quota.formatBytes(1.2 * MB), '1.2 MB');
  assert.equal(quota.formatBytes(18.2 * MB), '18.2 MB');
  assert.equal(quota.formatBytes(50 * MB), '50 MB');          // whole numbers drop ".0"
  assert.equal(quota.formatBytes(MB - 1), '1 MB');            // not "1024 KB"
  assert.equal(quota.formatBytes(3 * 1024 * MB), '3 GB');
  assert.equal(quota.formatBytes(undefined), '0 KB');
  assert.equal(quota.formatBytes(-5), '0 KB');
});

test('parseQuota reads used and available and derives the limit', () => {
  const q = quota.parseQuota(props({ 'quota-used-bytes': '19084083', 'quota-available-bytes': '33344717' }));
  assert.deepEqual(q, { used: 19084083, available: 33344717, limit: 50 * MB });
});

test('parseQuota: no available-bytes means no limit', () => {
  assert.deepEqual(quota.parseQuota(props({ 'quota-used-bytes': '2048' })),
    { used: 2048, available: null, limit: null });
});

test('parseQuota: available 0 is "full", and the limit is then unknown', () => {
  assert.deepEqual(quota.parseQuota(props({ 'quota-used-bytes': '60000000', 'quota-available-bytes': '0' })),
    { used: 60000000, available: 0, limit: null });
});

test('parseQuota: an older server (no used-bytes, or nonsense) yields null', () => {
  assert.equal(quota.parseQuota(new Map()), null);
  assert.equal(quota.parseQuota(undefined), null);
  assert.equal(quota.parseQuota(props({ 'quota-available-bytes': '100' })), null);
  assert.equal(quota.parseQuota(props({ 'quota-used-bytes': '' })), null);
  assert.equal(quota.parseQuota(props({ 'quota-used-bytes': 'lots' })), null);
  // A malformed available figure degrades to "no limit", never to a bogus bar.
  assert.deepEqual(quota.parseQuota(props({ 'quota-used-bytes': '10', 'quota-available-bytes': '-1' })),
    { used: 10, available: null, limit: null });
});

test('quotaLevel warns from 80% and is full at nothing left', () => {
  const at = (used, available) => quota.quotaLevel({ used, available, limit: available ? used + available : null });
  assert.equal(quota.quotaLevel(null), 'none');
  assert.equal(quota.quotaLevel({ used: 5, available: null, limit: null }), 'unlimited');
  assert.equal(at(0, 100), 'ok');
  assert.equal(at(799, 201), 'ok');
  assert.equal(at(800, 200), 'warn');      // exactly 80%
  assert.equal(at(999, 1), 'warn');
  assert.equal(at(1000, 0), 'full');
  assert.equal(at(1500, 0), 'full');       // over the limit
});

test('quotaFraction and quotaText describe the bar', () => {
  const q = { used: 18.2 * MB, available: 31.8 * MB, limit: 50 * MB };
  assert.equal(quota.quotaText(q), '18.2 MB of 50 MB used');
  assert.ok(Math.abs(quota.quotaFraction(q) - 0.364) < 1e-9);

  const unlimited = { used: 18.2 * MB, available: null, limit: null };
  assert.equal(quota.quotaText(unlimited), '18.2 MB used');
  assert.equal(quota.quotaFraction(unlimited), null);       // no bar

  const full = { used: 52 * MB, available: 0, limit: null };
  assert.equal(quota.quotaText(full), '52 MB used');
  assert.equal(quota.quotaFraction(full), 1);

  assert.equal(quota.quotaText(null), '');
  assert.equal(quota.quotaFraction(null), null);
});

test('loadQuota PROPFINDs the calendar home at Depth 0 for the two quota props', async () => {
  const calls = stubFetch(() => ({ body: multistatus('/calendars/bob/',
    '<d:quota-used-bytes>1048576</d:quota-used-bytes><d:quota-available-bytes>51380224</d:quota-available-bytes>') }));
  let events = 0;
  const onQuota = () => events++;
  bus.addEventListener('quota', onQuota);
  try {
    const q = await quota.loadQuota();
    assert.equal(calls.length, 1);
    assert.equal(calls[0].method, 'PROPFIND');
    assert.equal(calls[0].url, '/calendars/bob/');
    assert.equal(calls[0].headers.Depth, '0');
    assert.match(calls[0].body, /<d:prop><d:quota-used-bytes\/><d:quota-available-bytes\/><cd:quota-limit-bytes\/><srv:quota-limit-bytes\/><\/d:prop>/);
    assert.deepEqual(q, { used: MB, available: 49 * MB, limit: 50 * MB });
    assert.deepEqual(state.quota, q);
    assert.equal(events, 1);

    await quota.loadQuota();              // same figures: no repaint
    assert.equal(events, 1);
  } finally { bus.removeEventListener('quota', onQuota); }
});

test('loadQuota: a server reporting usage but no limit', async () => {
  stubFetch(() => ({ body: multistatus('/calendars/bob/',
    '<d:quota-used-bytes>4096</d:quota-used-bytes>', '<d:quota-available-bytes/>') }));
  assert.deepEqual(await quota.loadQuota(), { used: 4096, available: null, limit: null });
});

test('loadQuota: a server without quota support leaves state.quota null, without throwing', async () => {
  state.quota = { used: 1, available: 1, limit: 2 };          // stale figures must be dropped
  stubFetch(() => ({ body: multistatus('/calendars/bob/', '',
    '<d:quota-used-bytes/><d:quota-available-bytes/>') }));
  assert.equal(await quota.loadQuota(), null);
  assert.equal(state.quota, null);

  stubFetch(() => ({ status: 500, body: 'boom' }));
  assert.equal(await quota.loadQuota(), null);

  globalThis.fetch = async () => { throw new Error('offline'); };
  assert.equal(await quota.loadQuota(), null);
});

test('loadQuota falls back to the address-book home when there is no calendar home', async () => {
  state.calHome = '';
  const calls = stubFetch(() => ({ body: multistatus('/addressbooks/bob/',
    '<d:quota-used-bytes>1</d:quota-used-bytes>') }));
  await quota.loadQuota();
  assert.equal(calls[0].url, '/addressbooks/bob/');
});

// ---- quota refusals on writes ---------------------------------------------

const errorBody = precondition => `<?xml version="1.0" encoding="UTF-8"?>
<error xmlns="DAV:">${precondition}
  <exception xmlns="urn:calendsd">InsufficientStorage</exception>
</error>`;

test('quotaProblem recognises a 507 carrying quota-not-exceeded', () => {
  assert.equal(quotaProblem({ status: 507, text: errorBody('<quota-not-exceeded></quota-not-exceeded>') }), 'full');
  assert.equal(quotaProblem({ status: 507, text: '<d:error xmlns:d="DAV:"><d:quota-not-exceeded/></d:error>' }), 'full');
  // The precondition is required: a bare 507 is not about this user's quota.
  assert.equal(quotaProblem({ status: 507, text: '' }), '');
  assert.equal(quotaProblem({ status: 507 }), '');
  // …and so is the status: the element name alone proves nothing.
  assert.equal(quotaProblem({ status: 403, text: errorBody('<quota-not-exceeded/>') }), '');
});

test('quotaProblem recognises a 403 max-resource-size from CalDAV or CardDAV', () => {
  const caldav = '<max-resource-size xmlns="urn:ietf:params:xml:ns:caldav"></max-resource-size>';
  const carddav = '<card:max-resource-size xmlns:card="urn:ietf:params:xml:ns:carddav"/>';
  assert.equal(quotaProblem({ status: 403, text: errorBody(caldav) }), 'too-large');
  assert.equal(quotaProblem({ status: 403, text: errorBody(carddav) }), 'too-large');
  assert.equal(quotaProblem({ status: 403, text: errorBody('<need-privileges/>') }), '');
  assert.equal(quotaProblem({ status: 507, text: errorBody(caldav) }), '');
});

test('DavError carries a specific message for the two storage refusals', () => {
  const full = new DavError({ status: 507, text: errorBody('<quota-not-exceeded/>') });
  assert.equal(full.quota, 'full');
  assert.match(full.message, /^Your storage is full/);
  assert.equal(full.conflict, false);

  const big = new DavError({ status: 403,
    text: errorBody('<max-resource-size xmlns="urn:ietf:params:xml:ns:carddav"/>') });
  assert.equal(big.quota, 'too-large');
  assert.match(big.message, /^This item is too large for the server/);
});

test('DavError keeps the generic messages for everything else', () => {
  const denied = new DavError({ status: 403, text: errorBody('<need-privileges/>') });
  assert.equal(denied.quota, '');
  assert.equal(denied.message, "You don't have permission to do that.");

  const bare507 = new DavError({ status: 507, text: '' });
  assert.equal(bare507.quota, '');
  assert.equal(bare507.message, 'Something went wrong (HTTP 507).');

  const conflict = new DavError({ status: 412, text: '' });
  assert.equal(conflict.conflict, true);
  assert.equal(conflict.quota, '');
});

test('parseQuota: the server-stated limit is used, also when nothing is available', () => {
  const stated = (used, available) => {
    const m = props({ 'quota-used-bytes': String(used), 'quota-available-bytes': String(available) });
    m.set('{urn:calendsd}quota-limit-bytes', { textContent: String(50 * MB) });
    return quota.parseQuota(m);
  };
  // Over the limit: used + available would be the usage, not the limit.
  const over = stated(52 * MB, 0);
  assert.deepEqual(over, { used: 52 * MB, available: 0, limit: 50 * MB });
  assert.equal(quota.quotaLevel(over), 'full');
  assert.equal(quota.quotaText(over), '52 MB of 50 MB used');
  assert.equal(quota.quotaFraction(over), 1);
  // Below it the stated figure and the sum agree.
  assert.equal(stated(10 * MB, 40 * MB).limit, 50 * MB);
});

test('parseQuota reads the limit under its old name from an older server, and prefers the new one', () => {
  const withLimits = limits => {
    const m = props({ 'quota-used-bytes': String(10 * MB), 'quota-available-bytes': String(0) });
    for (const [ns, bytes] of Object.entries(limits)) m.set(`{${ns}}quota-limit-bytes`, { textContent: String(bytes) });
    return quota.parseQuota(m).limit;
  };
  assert.equal(withLimits({ 'urn:x-calserver': 20 * MB }), 20 * MB);
  assert.equal(withLimits({ 'urn:calendsd': 30 * MB, 'urn:x-calserver': 20 * MB }), 30 * MB);
  // Either one missing (an empty 404 element) is skipped, not read as 0.
  assert.equal(withLimits({ 'urn:calendsd': '', 'urn:x-calserver': 20 * MB }), 20 * MB);
});
