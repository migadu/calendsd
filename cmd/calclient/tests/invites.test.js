// Unit tests for the schedule inbox (web/shared/store/invites.js): how
// REQUESTs and CANCELs for the same event are grouped, and what removing a
// cancelled event does to the stored copy (review-2026-12 W2). fetch is
// stubbed; xml-stub.js parses the inbox listing.

import test from 'node:test';
import assert from 'node:assert/strict';
import { loadInvites, removeCancelled, answerInvite } from '../web/shared/store/invites.js';
import { state } from '../web/shared/store/core.js';
import { installDOMParser } from './xml-stub.js';

const series = seq => ['BEGIN:VCALENDAR', 'METHOD:REQUEST', 'BEGIN:VEVENT', 'UID:w', `SEQUENCE:${seq}`,
  'DTSTART:20270104T090000Z', 'DTEND:20270104T100000Z', 'RRULE:FREQ=WEEKLY', 'SUMMARY:Weekly',
  'ORGANIZER:mailto:o@x.example', 'ATTENDEE:mailto:bob@example.org', 'END:VEVENT', 'END:VCALENDAR', ''].join('\r\n');
const occurrence = (method, rid, seq) => ['BEGIN:VCALENDAR', `METHOD:${method}`, 'BEGIN:VEVENT', 'UID:w', `SEQUENCE:${seq}`,
  `RECURRENCE-ID:${rid}`, `DTSTART:${rid}`, 'SUMMARY:Weekly', 'ORGANIZER:mailto:o@x.example',
  'ATTENDEE:mailto:bob@example.org', 'END:VEVENT', 'END:VCALENDAR', ''].join('\r\n');

// serve answers the inbox PROPFIND with the given items and GETs from objects;
// it records every write.
function serve(objects) {
  const writes = [];
  globalThis.fetch = async (url, opts = {}) => {
    const method = opts.method || 'GET';
    if (method === 'PROPFIND') {
      const rows = Object.keys(objects).filter(h => h.startsWith('/calendars/bob/inbox/'))
        .map(h => `<d:response><d:href>${h}</d:href><d:propstat><d:prop><d:getetag>"1"</d:getetag></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`);
      return new Response(`<?xml version="1.0"?><d:multistatus xmlns:d="DAV:">${rows.join('')}</d:multistatus>`,
        { status: 207, headers: { 'Content-Type': 'application/xml' } });
    }
    if (method === 'REPORT') {
      // A calendar-query by UID: every stored object in the calendar asked.
      const rows = Object.entries(objects).filter(([h]) => h.startsWith(url) && !h.startsWith('/calendars/bob/inbox/'))
        .map(([h, t]) => `<d:response><d:href>${h}</d:href><d:propstat><d:prop><d:getetag>"e1"</d:getetag>` +
          `<c:calendar-data>${t}</c:calendar-data></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`);
      return new Response(`<?xml version="1.0"?><d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">${rows.join('')}</d:multistatus>`,
        { status: 207, headers: { 'Content-Type': 'application/xml' } });
    }
    if (method === 'GET') {
      return objects[url] == null ? new Response('', { status: 404 })
        : new Response(objects[url], { status: 200, headers: { ETag: '"e1"', 'Content-Type': 'text/calendar' } });
    }
    writes.push({ method, url, body: opts.body, ifMatch: opts.headers?.['If-Match'], ifNoneMatch: opts.headers?.['If-None-Match'], scheduleReply: opts.headers?.['Schedule-Reply'] });
    if (method === 'DELETE') delete objects[url];
    else objects[url] = opts.body;
    return new Response(null, { status: 204 });
  };
  return writes;
}

let savedFetch, removeDOMParser;
test.beforeEach(() => {
  savedFetch = globalThis.fetch;
  removeDOMParser = installDOMParser();
  globalThis.sessionStorage = { getItem: () => null, setItem: () => {}, removeItem: () => {} };
  state.inbox = '/calendars/bob/inbox/';
  state.addresses = ['mailto:bob@example.org'];
  state.instances = new Map();
  state.calendars = [{ href: '/calendars/bob/work/', supportsEvents: true, readOnly: false }];
});
test.afterEach(() => {
  globalThis.fetch = savedFetch;
  removeDOMParser();
  delete globalThis.sessionStorage;
});

test('an occurrence CANCEL moots only the REQUEST for that occurrence', async () => {
  serve({
    '/calendars/bob/inbox/a.ics': series(0),
    '/calendars/bob/inbox/b.ics': occurrence('REQUEST', '20270111T090000Z', 1),
    '/calendars/bob/inbox/c.ics': occurrence('CANCEL', '20270111T090000Z', 2),
  });
  await loadInvites();
  const cards = state.invites.map(i => `${i.method} ${i.part ? 'occurrence' : 'series'}`).sort();
  assert.deepEqual(cards, ['CANCEL occurrence', 'REQUEST series']);
  const cancel = state.invites.find(i => i.method === 'CANCEL');
  assert.deepEqual(cancel.superseded, ['/calendars/bob/inbox/b.ics']);
});

test('a series CANCEL moots every REQUEST for the event', async () => {
  serve({
    '/calendars/bob/inbox/a.ics': series(0),
    '/calendars/bob/inbox/b.ics': occurrence('REQUEST', '20270111T090000Z', 1),
    '/calendars/bob/inbox/c.ics': series(3).replace('METHOD:REQUEST', 'METHOD:CANCEL'),
  });
  await loadInvites();
  assert.deepEqual(state.invites.map(i => i.method), ['CANCEL']);
  assert.equal(state.invites[0].superseded.length, 2);
});

test('removing an occurrence CANCEL keeps the rest of the series', async () => {
  const stored = '/calendars/bob/work/w.ics';
  const objects = {
    '/calendars/bob/inbox/c.ics': occurrence('CANCEL', '20270111T090000Z', 2),
    [stored]: series(0).replace('METHOD:REQUEST\r\n', ''),
  };
  const writes = serve(objects);
  await loadInvites();
  await removeCancelled(state.invites[0]);
  const put = writes.find(w => w.url === stored);
  assert.equal(put.method, 'PUT');
  assert.equal(put.ifMatch, '"e1"');
  // The organizer cancelled it: no decline goes back in Bob's name.
  assert.equal(put.scheduleReply, 'F');
  assert.match(objects[stored], /RRULE:FREQ=WEEKLY/);
  assert.match(objects[stored], /EXDATE:20270111T090000Z/);
  assert.ok(writes.some(w => w.method === 'DELETE' && w.url === '/calendars/bob/inbox/c.ics'));
});

// A CANCEL superseded by a newer REQUEST hands the older REQUESTs it moots to
// that REQUEST; they used to drop out of the panel and stay in the inbox.
test('a CANCEL superseded by a newer REQUEST keeps the older ones it moots', async () => {
  serve({
    '/calendars/bob/inbox/a.ics': series(5),
    '/calendars/bob/inbox/b.ics': occurrence('REQUEST', '20270111T090000Z', 1),
    '/calendars/bob/inbox/c.ics': series(3).replace('METHOD:REQUEST', 'METHOD:CANCEL'),
  });
  await loadInvites();
  assert.deepEqual(state.invites.map(i => i.method), ['REQUEST']);
  assert.deepEqual([...state.invites[0].superseded].sort(),
    ['/calendars/bob/inbox/b.ics', '/calendars/bob/inbox/c.ics']);
});

// review-2026-12 W10: with no copy in the loaded range, accepting PUT the inbox
// text to the UID-derived href unconditionally, duplicating a copy the server
// had filed under another name and overwriting one stored at that href.
test('accepting answers a stored copy outside the loaded range in place', async () => {
  const stored = series(0).replace('METHOD:REQUEST\r\n', '').replace('SUMMARY:Weekly', 'SUMMARY:Weekly\r\nBEGIN:VALARM\r\nACTION:DISPLAY\r\nTRIGGER:-PT5M\r\nEND:VALARM');
  const objects = {
    '/calendars/bob/inbox/a.ics': series(0),
    '/calendars/bob/work/delivered-by-server.ics': stored,
  };
  const writes = serve(objects);
  await loadInvites();
  await answerInvite(state.invites[0], 'ACCEPTED');
  const puts = writes.filter(w => w.method === 'PUT');
  assert.deepEqual(puts.map(w => [w.url, w.ifMatch]), [['/calendars/bob/work/delivered-by-server.ics', '"e1"']]);
  assert.match(puts[0].body, /TRIGGER:-PT5M/);
  assert.match(puts[0].body, /PARTSTAT=ACCEPTED/);
  assert.equal(objects['/calendars/bob/work/w.ics'], undefined);
});

test('accepting with no stored copy creates one, create-only', async () => {
  const writes = serve({ '/calendars/bob/inbox/a.ics': series(0) });
  await loadInvites();
  await answerInvite(state.invites[0], 'ACCEPTED');
  const puts = writes.filter(w => w.method === 'PUT');
  assert.deepEqual(puts.map(w => [w.url, w.ifNoneMatch]), [['/calendars/bob/work/w.ics', '*']]);
});

// Answering a one-occurrence REQUEST on the stored copy answers only that
// occurrence; setting PARTSTAT across the copy answered the whole series.
test('accepting an occurrence REQUEST answers only that occurrence of the stored copy', async () => {
  const stored = series(0).replace('METHOD:REQUEST\r\n', '');
  const objects = {
    '/calendars/bob/inbox/b.ics': occurrence('REQUEST', '20270111T090000Z', 1),
    '/calendars/bob/work/delivered-by-server.ics': stored,
  };
  const writes = serve(objects);
  await loadInvites();
  await answerInvite(state.invites[0], 'DECLINED');
  const put = writes.find(w => w.method === 'PUT');
  assert.equal(put.url, '/calendars/bob/work/delivered-by-server.ics');
  const events = put.body.split('BEGIN:VEVENT').slice(1);
  assert.equal(events.length, 2);
  assert.doesNotMatch(events[0], /PARTSTAT=DECLINED/, 'the series was declined');
  assert.match(events[1], /RECURRENCE-ID:20270111T090000Z/);
  assert.match(events[1], /PARTSTAT=DECLINED/);
});
