// Unit tests for web/shared/store/storage.js: the pure decisions (large
// contacts, the banner, photo dimensions, ownership, breakdown and top-N, item
// descriptions) and the store-level scan against a stubbed fetch — which also
// pins the exact requests the Storage section makes. The contact listing's
// getcontentlength is covered here too, since the size on a contact model is
// what the large-contact logic reads. xml-stub.js stands in for DOMParser.

import test from 'node:test';
import assert from 'node:assert/strict';
import * as storage from '../web/shared/store/storage.js';
import { loadContacts } from '../web/shared/store/contacts.js';
import { state, bus } from '../web/shared/store/core.js';
import { installDOMParser } from './xml-stub.js';

const KB = 1024, MB = 1024 * KB;

// ---- fixtures --------------------------------------------------------------

const contact = (fn, size, extra = {}) => ({ href: `/addressbooks/bob/main/${fn}.vcf`, fn, size, ...extra });
const quotaOf = (used, limit) => ({ used, available: limit - used, limit });

const multistatus = (...responses) => `<?xml version="1.0" encoding="utf-8"?>
<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav" xmlns:card="urn:ietf:params:xml:ns:carddav">${responses.join('')}</d:multistatus>`;
const response = (href, props) => `<d:response><d:href>${href}</d:href>
  <d:propstat><d:prop>${props}</d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`;
const sized = (href, size) => response(href, `<d:getcontentlength>${size}</d:getcontentlength>`);

const vcard = (fn, extra = []) => ['BEGIN:VCARD', 'VERSION:3.0', `UID:${fn}`, `FN:${fn}`, `N:${fn};;;;`,
  ...extra, 'END:VCARD'].join('\r\n') + '\r\n';
const vevent = (summary, extra = []) => ['BEGIN:VCALENDAR', 'VERSION:2.0', 'BEGIN:VEVENT', `UID:${summary}`,
  `SUMMARY:${summary}`, 'DTSTART:20260810T100000Z', 'DTEND:20260810T110000Z',
  ...extra, 'END:VEVENT', 'END:VCALENDAR'].join('\r\n') + '\r\n';

// stubFetch answers from a routing function (method, url, requestBody) →
// {status, body} and records every exchange.
function stubFetch(route) {
  const calls = [];
  globalThis.fetch = async (url, opts = {}) => {
    const method = opts.method || 'GET';
    calls.push({ method, url, depth: opts.headers?.Depth, body: opts.body ?? null });
    const { status = 207, body = '', type = 'application/xml; charset=utf-8' } = route(method, url, opts.body || '');
    return new Response(status === 204 ? null : body, { status, headers: { 'Content-Type': type, ETag: '"e1"' } });
  };
  return calls;
}

let savedFetch, removeDOMParser, savedConsoleError;
test.beforeEach(() => {
  savedFetch = globalThis.fetch;
  removeDOMParser = installDOMParser();
  globalThis.sessionStorage = { getItem: () => null, setItem: () => {}, removeItem: () => {} };
  savedConsoleError = console.error;
  console.error = () => {};      // DavError logs each failed exchange
  Object.assign(state, {
    calHome: '/calendars/bob/', abHome: '/addressbooks/bob/', addresses: [],
    calendars: [], books: [], contacts: [], groups: [], range: null,
    quota: null, storage: { status: 'idle' },
  });
  state.instances.clear();
  state.tasks.clear();
});
test.afterEach(() => {
  globalThis.fetch = savedFetch;
  removeDOMParser();
  delete globalThis.sessionStorage;
  console.error = savedConsoleError;
});

// ---- large contacts --------------------------------------------------------

test('a contact is large only above 100 KB', () => {
  assert.equal(storage.isLargeContact(contact('a', 100 * KB)), false);     // at the bar: not large
  assert.equal(storage.isLargeContact(contact('a', 100 * KB + 1)), true);
  assert.equal(storage.isLargeContact(contact('a', 800)), false);
  assert.equal(storage.isLargeContact({ fn: 'no size' }), false);          // server sent no length
  assert.equal(storage.isLargeContact(null), false);
});

test('largeContacts filters to the large ones, largest first, without reordering the input', () => {
  const all = [contact('small', 900), contact('mid', 300 * KB), contact('huge', 7 * MB), contact('big', 1.2 * MB)];
  assert.deepEqual(storage.largeContacts(all).map(c => c.fn), ['huge', 'big', 'mid']);
  assert.deepEqual(all.map(c => c.fn), ['small', 'mid', 'huge', 'big']);
  assert.deepEqual(storage.largeContacts([contact('x', 10)]), []);
});

test('contactsBanner stays silent below 80% and when the quota is unknown or unlimited', () => {
  const big = [contact('a', 7 * MB)];
  assert.equal(storage.contactsBanner(null, big), null);
  assert.equal(storage.contactsBanner({ used: 49 * MB, available: null, limit: null }, big), null);
  assert.equal(storage.contactsBanner(quotaOf(39.9 * MB, 50 * MB), big), null);
});

test('contactsBanner names the large contacts and the limit from 80% on', () => {
  const five = [7, 7, 7, 5, 5].map((mb, i) => contact(`c${i}`, mb * MB));
  const b = storage.contactsBanner(quotaOf(40 * MB, 50 * MB), [...five, contact('small', 500)]);
  assert.deepEqual(b, { level: 'warn', text: '5 contacts are using 31 MB of your 50 MB.', large: 5 });

  const one = storage.contactsBanner(quotaOf(45 * MB, 50 * MB), [contact('solo', 1.2 * MB)]);
  assert.equal(one.text, '1 contact is using 1.2 MB of your 50 MB.');
});

test('contactsBanner without large contacts reports the usage and offers no filter', () => {
  const b = storage.contactsBanner(quotaOf(42 * MB, 50 * MB), [contact('small', 500)]);
  assert.deepEqual(b, { level: 'warn', text: 'You are using 42 MB of your 50 MB.', large: 0 });
});

test('contactsBanner at the limit says the storage is full', () => {
  const full = { used: 52 * MB, available: 0, limit: null };
  assert.deepEqual(storage.contactsBanner(full, [contact('a', 3 * MB), contact('b', 2 * MB)]),
    { level: 'full', text: 'Your storage is full. 2 contacts are using 5 MB.', large: 2 });
  assert.equal(storage.contactsBanner(full, []).text, 'Your storage is full.');
});

// ---- photos ----------------------------------------------------------------

test('photoTargetSize caps the longer side at 512 px and keeps the aspect ratio', () => {
  assert.deepEqual(storage.photoTargetSize(4000, 3000), { width: 512, height: 384 });
  assert.deepEqual(storage.photoTargetSize(3000, 4000), { width: 384, height: 512 });
  assert.deepEqual(storage.photoTargetSize(1024, 1024), { width: 512, height: 512 });
  assert.deepEqual(storage.photoTargetSize(512, 100), { width: 512, height: 100 });   // already within
  assert.deepEqual(storage.photoTargetSize(200, 100), { width: 200, height: 100 });   // never enlarged
  assert.deepEqual(storage.photoTargetSize(5000, 3), { width: 512, height: 1 });      // never 0
  assert.deepEqual(storage.photoTargetSize(4000, 3000, 256), { width: 256, height: 192 });
  assert.deepEqual(storage.photoTargetSize(0, 0), { width: 1, height: 1 });
});

test('photoBytes measures an embedded photo and ignores a linked one', () => {
  assert.equal(storage.photoBytes('data:image/jpeg;base64,' + 'A'.repeat(4000)), 3000);
  assert.equal(storage.photoBytes('data:image/png;base64,QUJD'), 3);       // "ABC"
  assert.equal(storage.photoBytes('data:image/png;base64,QUI='), 2);       // "AB" + padding
  assert.equal(storage.photoBytes('data:image/png;base64,QQ=='), 1);
  assert.equal(storage.photoBytes('https://example.org/me.jpg'), 0);
  assert.equal(storage.photoBytes(''), 0);
  assert.equal(storage.photoBytes(undefined), 0);
});

// ---- ownership, breakdown, top-N -------------------------------------------

const cal = (name, extra = {}) => ({ href: `/calendars/bob/${name}/`, name, displayName: name, ...extra });

test('ownedCalendars drops read-only shares, delegated calendars and read-write shares', () => {
  const calendars = [cal('mine'), cal('ro-share', { readOnly: true }), cal('rw-share'),
    { href: '/calendars/alice/work/', name: 'work', delegatedFrom: 'alice' }];
  const canShare = new Map([['/calendars/bob/mine/', true], ['/calendars/bob/ro-share/', false],
    ['/calendars/bob/rw-share/', false]]);
  assert.deepEqual(storage.ownedCalendars(calendars, '/calendars/bob/', canShare).map(c => c.name), ['mine']);
});

test('ownedCalendars takes every writable calendar in my home as mine when privileges are unknown', () => {
  const calendars = [cal('mine'), cal('ro-share', { readOnly: true }), cal('rw-share')];
  assert.deepEqual(storage.ownedCalendars(calendars, '/calendars/bob/', null).map(c => c.name),
    ['mine', 'rw-share']);
});

test('collectionItems keeps member objects with their sizes', () => {
  const lengths = { '/c/': null, '/c/a.ics': '1200', '/c/b.ics': null, '/c/sub/': '9', '/c/c.ics': 'x' };
  const responses = Object.entries(lengths).map(([href, len]) => ({
    href, props: new Map(len == null ? [] : [['{DAV:}getcontentlength', { textContent: len }]]),
  }));
  assert.deepEqual(storage.collectionItems(responses), [
    { href: '/c/a.ics', size: 1200 },
    { href: '/c/b.ics', size: 0 },        // no length reported
    { href: '/c/c.ics', size: 0 },        // unusable length
  ]);
});

const scanned = [
  { href: '/cal/work/', name: 'Work', kind: 'calendar', error: '',
    items: [{ href: '/cal/work/a.ics', size: 500 }, { href: '/cal/work/b.ics', size: 900 * KB }] },
  { href: '/ab/main/', name: 'Contacts', kind: 'addressbook', error: '',
    items: [{ href: '/ab/main/x.vcf', size: 7 * MB }, { href: '/ab/main/y.vcf', size: 700 },
      { href: '/ab/main/z.vcf', size: 0 }] },
  { href: '/cal/empty/', name: 'Empty', kind: 'calendar', error: '', items: [] },
  { href: '/cal/broken/', name: 'Broken', kind: 'calendar', error: 'HTTP 500', items: [] },
];

test('buildBreakdown totals each collection, largest first, failures last', () => {
  assert.deepEqual(storage.buildBreakdown(scanned), [
    { href: '/ab/main/', name: 'Contacts', kind: 'addressbook', error: '', count: 3, bytes: 7 * MB + 700 },
    { href: '/cal/work/', name: 'Work', kind: 'calendar', error: '', count: 2, bytes: 900 * KB + 500 },
    { href: '/cal/empty/', name: 'Empty', kind: 'calendar', error: '', count: 0, bytes: 0 },
    { href: '/cal/broken/', name: 'Broken', kind: 'calendar', error: 'HTTP 500', count: 0, bytes: 0 },
  ]);
});

test('largestItems ranks objects across collections and tags each with its collection', () => {
  assert.deepEqual(storage.largestItems(scanned, 3), [
    { href: '/ab/main/x.vcf', size: 7 * MB, collHref: '/ab/main/', collName: 'Contacts', collKind: 'addressbook' },
    { href: '/cal/work/b.ics', size: 900 * KB, collHref: '/cal/work/', collName: 'Work', collKind: 'calendar' },
    { href: '/ab/main/y.vcf', size: 700, collHref: '/ab/main/', collName: 'Contacts', collKind: 'addressbook' },
  ]);
  // Objects of unknown size are never "largest"; the default cut is 20.
  assert.equal(storage.largestItems(scanned).length, 4);
  const many = [{ href: '/c/', name: 'C', kind: 'calendar',
    items: Array.from({ length: 30 }, (_, i) => ({ href: `/c/${i}.ics`, size: i + 1 })) }];
  const top = storage.largestItems(many);
  assert.equal(top.length, 20);
  assert.equal(top[0].size, 30);
  assert.equal(top[19].size, 11);
});

// ---- item descriptions -----------------------------------------------------

test('describeCard names the contact and hints at an embedded photo only', () => {
  assert.deepEqual(storage.describeCard(vcard('Ada Lovelace', ['PHOTO;ENCODING=b;TYPE=JPEG:/9j/4AAQ'])),
    { kind: 'contact', title: 'Ada Lovelace', hint: 'photo' });
  assert.deepEqual(storage.describeCard(vcard('Apple Ada', ['item1.PHOTO;ENCODING=b;TYPE=PNG:iVBORw0'])).hint, 'photo');
  // A linked photo takes no storage, so it explains nothing.
  assert.equal(storage.describeCard(vcard('Linked', ['PHOTO;VALUE=uri:https://example.org/a.jpg'])).hint, '');
  assert.equal(storage.describeCard(vcard('Plain')).hint, '');
  assert.equal(storage.describeCard(vcard('Team', ['X-ADDRESSBOOKSERVER-KIND:group'])).kind, 'group');
  assert.deepEqual(storage.describeCard('not a card'), { kind: 'contact', title: '', hint: '' });
});

test('describeCalendarObject names an event and hints at inline attachments only', () => {
  const d = storage.describeCalendarObject(
    vevent('Budget review', ['ATTACH;FMTTYPE=application/pdf;ENCODING=BASE64;VALUE=BINARY:JVBERi0x']),
    '/calendars/bob/work/e.ics', '/calendars/bob/work/', '"e9"');
  assert.equal(d.kind, 'event');
  assert.equal(d.title, 'Budget review');
  assert.equal(d.hint, 'attachment');
  // The model the event editor opens on.
  assert.equal(d.inst.href, '/calendars/bob/work/e.ics');
  assert.equal(d.inst.calHref, '/calendars/bob/work/');
  assert.equal(d.inst.etag, '"e9"');

  const linked = storage.describeCalendarObject(vevent('Linked', ['ATTACH:https://example.org/doc.pdf']), '/c/l.ics', '/c/', '');
  assert.equal(linked.hint, '');
});

test('describeCalendarObject titles a series by its master and sees an attachment on an override', () => {
  const text = ['BEGIN:VCALENDAR', 'VERSION:2.0',
    'BEGIN:VEVENT', 'UID:s', 'RECURRENCE-ID:20260817T100000Z', 'SUMMARY:Moved once',
    'DTSTART:20260817T120000Z', 'DTEND:20260817T130000Z', 'ATTACH;ENCODING=BASE64;VALUE=BINARY:AAAA', 'END:VEVENT',
    'BEGIN:VEVENT', 'UID:s', 'SUMMARY:Weekly sync', 'RRULE:FREQ=WEEKLY',
    'DTSTART:20260810T100000Z', 'DTEND:20260810T110000Z', 'END:VEVENT',
    'END:VCALENDAR'].join('\r\n') + '\r\n';
  const d = storage.describeCalendarObject(text, '/c/s.ics', '/c/', '');
  assert.equal(d.title, 'Weekly sync');
  assert.equal(d.inst.recurring, true);
  assert.equal(d.hint, 'attachment');
});

test('describeCalendarObject names a task', () => {
  const text = ['BEGIN:VCALENDAR', 'VERSION:2.0', 'BEGIN:VTODO', 'UID:t', 'SUMMARY:File taxes',
    'END:VTODO', 'END:VCALENDAR'].join('\r\n') + '\r\n';
  const d = storage.describeCalendarObject(text, '/c/t.ics', '/c/', '"t1"');
  assert.equal(d.kind, 'task');
  assert.equal(d.title, 'File taxes');
  assert.equal(d.task.href, '/c/t.ics');
  assert.equal(d.hint, '');
});

// ---- the scan --------------------------------------------------------------

// An account with one owned calendar, a read-only share, a read-write share
// and a delegated calendar, plus two address books (one of which fails).
function account() {
  state.calendars = [cal('work'), cal('ro-share', { readOnly: true }), cal('rw-share'),
    { href: '/calendars/alice/team/', name: 'team', displayName: 'Team', delegatedFrom: 'alice' }];
  state.books = [{ href: '/addressbooks/bob/main/', displayName: 'Contacts' },
    { href: '/addressbooks/bob/broken/', displayName: 'Broken' }];
  // The full contact list is already in memory, as it is in the running app.
  state.contacts = [
    { href: '/addressbooks/bob/main/ada.vcf', fn: 'Ada Lovelace', kind: 'individual',
      photo: 'data:image/jpeg;base64,AAAA', size: 3 * MB },
    { href: '/addressbooks/bob/main/bob.vcf', fn: 'Bob Stub', kind: 'individual', partial: true, size: 2 * MB },
  ];
  const priv = share => `<d:current-user-privilege-set><d:privilege><d:read/></d:privilege><d:privilege><d:write/></d:privilege>${
    share ? '<d:privilege><d:share/></d:privilege>' : ''}</d:current-user-privilege-set>`;
  return (method, url, asked) => {
    // The quota and the privilege PROPFIND both go to the home; the request
    // body says which one is being answered.
    if (method === 'PROPFIND' && url === '/calendars/bob/') {
      if (!/current-user-privilege-set/.test(asked)) return { body: multistatus(response(url, '<d:quota-used-bytes>6291456</d:quota-used-bytes>')) };
      return { body: multistatus(response(url, priv(false)), response('/calendars/bob/work/', priv(true)),
        response('/calendars/bob/ro-share/', priv(false)), response('/calendars/bob/rw-share/', priv(false))) };
    }
    if (method === 'PROPFIND' && url === '/calendars/bob/work/') {
      return { body: multistatus(response(url, ''), sized('/calendars/bob/work/big.ics', 900 * KB),
        sized('/calendars/bob/work/small.ics', 600)) };
    }
    if (method === 'PROPFIND' && url === '/addressbooks/bob/main/') {
      return { body: multistatus(response(url, ''), sized('/addressbooks/bob/main/ada.vcf', 3 * MB),
        sized('/addressbooks/bob/main/bob.vcf', 2 * MB), sized('/addressbooks/bob/main/gone.vcf', 400)) };
    }
    if (method === 'PROPFIND' && url === '/addressbooks/bob/broken/') return { status: 500, body: 'boom' };
    if (method === 'GET' && url === '/calendars/bob/work/big.ics') {
      return { status: 200, type: 'text/calendar', body: vevent('Offsite', ['ATTACH;ENCODING=BASE64;VALUE=BINARY:AAAA']) };
    }
    if (method === 'GET' && url === '/calendars/bob/work/small.ics') return { status: 200, type: 'text/calendar', body: vevent('Lunch') };
    if (method === 'GET' && url === '/addressbooks/bob/main/bob.vcf') {
      return { status: 200, type: 'text/vcard', body: vcard('Bob Full', ['PHOTO;ENCODING=b;TYPE=JPEG:/9j/4AAQ']) };
    }
    if (method === 'DELETE') return { status: 204 };
    return { status: 404, body: '' };
  };
}
const stubAccount = () => stubFetch(account());

test('scanStorage sizes only owned collections, one Depth:1 getcontentlength PROPFIND each', async () => {
  const calls = stubAccount();
  await storage.scanStorage();

  const sizing = calls.filter(c => c.method === 'PROPFIND' && /getcontentlength/.test(c.body));
  assert.deepEqual(sizing.map(c => c.url).sort(),
    ['/addressbooks/bob/broken/', '/addressbooks/bob/main/', '/calendars/bob/work/']);
  for (const c of sizing) {
    assert.equal(c.depth, '1');
    assert.match(c.body, /<d:prop><d:getcontentlength\/><\/d:prop>/);   // nothing else is asked for
  }
  // Ownership is learned from one Depth:1 PROPFIND of the home.
  const priv = calls.filter(c => /current-user-privilege-set/.test(c.body || ''));
  assert.equal(priv.length, 1);
  assert.equal(priv[0].url, '/calendars/bob/');
  assert.equal(priv[0].depth, '1');
  // No collection is downloaded: no REPORT at all.
  assert.equal(calls.filter(c => c.method === 'REPORT').length, 0);
});

test('scanStorage reads only the objects it has to name', async () => {
  const calls = stubAccount();
  await storage.scanStorage();
  // Ada is already in memory in full; the stub contact, the gone one and the
  // calendar objects are fetched.
  assert.deepEqual(calls.filter(c => c.method === 'GET').map(c => c.url).sort(), [
    '/addressbooks/bob/main/bob.vcf', '/addressbooks/bob/main/gone.vcf',
    '/calendars/bob/work/big.ics', '/calendars/bob/work/small.ics']);
});

test('scanStorage publishes the breakdown and the named largest items', async () => {
  stubAccount();
  const steps = [];
  const onStorage = () => steps.push(state.storage.status);
  bus.addEventListener('storage', onStorage);
  try { await storage.scanStorage(); } finally { bus.removeEventListener('storage', onStorage); }

  assert.deepEqual(steps, ['loading', 'naming', 'done']);
  assert.deepEqual(state.storage.breakdown, [
    { href: '/addressbooks/bob/main/', name: 'Contacts', kind: 'addressbook', error: '', count: 3, bytes: 5 * MB + 400 },
    { href: '/calendars/bob/work/', name: 'work', kind: 'calendar', error: '', count: 2, bytes: 900 * KB + 600 },
    // The failing address book is reported, and does not break the rest.
    { href: '/addressbooks/bob/broken/', name: 'Broken', kind: 'addressbook',
      error: 'Something went wrong (HTTP 500).', count: 0, bytes: 0 },
  ]);
  const brief = state.storage.largest.map(i => [i.title, i.kind, i.hint, i.size, i.collName]);
  assert.deepEqual(brief, [
    ['Ada Lovelace', 'contact', 'photo', 3 * MB, 'Contacts'],
    ['Bob Full', 'contact', 'photo', 2 * MB, 'Contacts'],
    ['Offsite', 'event', 'attachment', 900 * KB, 'work'],
    ['Lunch', 'event', '', 600, 'work'],
    ['gone.vcf', 'other', '', 400, 'Contacts'],     // unreadable: named by its file
  ]);
  assert.equal(state.storage.largest[2].inst.href, '/calendars/bob/work/big.ics');
  // The quota is refreshed alongside the scan.
  assert.deepEqual(state.quota, { used: 6 * MB, available: null, limit: null });
});

test('scanStorage names at most the 20 largest objects', async () => {
  state.calendars = [cal('work')];
  const members = Array.from({ length: 30 }, (_, i) => sized(`/calendars/bob/work/${i}.ics`, 1000 + i));
  const calls = stubFetch((method, url) => {
    if (method === 'PROPFIND' && url === '/calendars/bob/work/') return { body: multistatus(response(url, ''), ...members) };
    if (method === 'PROPFIND') return { status: 404 };
    return { status: 200, type: 'text/calendar', body: vevent('E') };
  });
  await storage.scanStorage();
  assert.equal(state.storage.breakdown[0].count, 30);
  assert.equal(state.storage.largest.length, 20);
  assert.equal(calls.filter(c => c.method === 'GET').length, 20);
  assert.equal(state.storage.largest[0].href, '/calendars/bob/work/29.ics');
});

test('deleteStorageItem deletes the object and scans again', async () => {
  const calls = stubAccount();
  await storage.scanStorage();
  const offsite = state.storage.largest.find(i => i.title === 'Offsite');
  calls.length = 0;

  await storage.deleteStorageItem(offsite);
  assert.deepEqual(calls.filter(c => c.method === 'DELETE').map(c => c.url), ['/calendars/bob/work/big.ics']);
  assert.ok(calls.some(c => c.method === 'PROPFIND' && /getcontentlength/.test(c.body)));
  assert.equal(state.storage.status, 'done');
});

test('resetStorage forgets the scan and the quota', () => {
  state.storage = { status: 'done', breakdown: [], largest: [] };
  state.quota = { used: 1, available: 1, limit: 2 };
  storage.resetStorage();
  assert.deepEqual(state.storage, { status: 'idle' });
  assert.equal(state.quota, null);
});

// ---- the contact listing ---------------------------------------------------

test('the contact listing asks for getcontentlength and each model carries its size', async () => {
  const calls = stubFetch((method, url) => {
    if (method === 'PROPFIND' && url === '/addressbooks/bob/') {
      return { body: multistatus(response(url, '<d:resourcetype><d:collection/></d:resourcetype>'),
        response('/addressbooks/bob/main/',
          '<d:resourcetype><d:collection/><card:addressbook/></d:resourcetype><d:displayname>Contacts</d:displayname>')) };
    }
    if (method === 'REPORT') {
      const data = text => `<card:address-data>${text}</card:address-data>`;
      return { body: multistatus(
        response('/addressbooks/bob/main/ada.vcf',
          `<d:getetag>"a"</d:getetag><d:getcontentlength>1258291</d:getcontentlength>${data(vcard('Ada'))}`),
        response('/addressbooks/bob/main/bo.vcf', `<d:getetag>"b"</d:getetag>${data(vcard('Bo'))}`)) };
    }
    return { status: 404 };
  });
  await loadContacts();

  const report = calls.find(c => c.method === 'REPORT');
  assert.equal(report.url, '/addressbooks/bob/main/');
  assert.match(report.body, /<d:prop><d:getetag\/><d:getcontentlength\/><card:address-data\/><\/d:prop>/);
  assert.equal(calls.filter(c => c.method === 'REPORT').length, 1);      // no extra request for sizes

  const byName = Object.fromEntries(state.contacts.map(c => [c.fn, c.size]));
  assert.deepEqual(byName, { Ada: 1258291, Bo: 0 });                     // a server sending none: 0, no chip
  assert.deepEqual(storage.largeContacts(state.contacts).map(c => c.fn), ['Ada']);
});

test('scanStorage goes by which calendars report the quota, not by the share privilege', async () => {
  // An administrator holds every privilege on everything, {DAV:}share on a
  // calendar shared to them included; the server reports the account's quota
  // only on the collections that count toward it.
  const base = account();
  const all = (quota = false) => `${quota ? '<d:quota-used-bytes>10</d:quota-used-bytes>' : ''
  }<d:current-user-privilege-set><d:privilege><d:share/></d:privilege></d:current-user-privilege-set>`;
  const calls = stubFetch((method, url, asked) => {
    if (method === 'PROPFIND' && url === '/calendars/bob/' && /current-user-privilege-set/.test(asked)) {
      return { body: multistatus(response(url, all(true)), response('/calendars/bob/work/', all(true)),
        response('/calendars/bob/ro-share/', all()), response('/calendars/bob/rw-share/', all())) };
    }
    return base(method, url, asked);
  });
  await storage.scanStorage();
  const sized = calls.filter(c => c.method === 'PROPFIND' && /getcontentlength/.test(c.body)).map(c => c.url);
  assert.ok(sized.includes('/calendars/bob/work/'));
  assert.ok(!sized.includes('/calendars/bob/rw-share/'), 'a calendar shared to me was counted as mine');
});
