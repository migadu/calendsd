// Unit tests for the event cache (web/shared/store/events.js): which answer
// of the month loads in flight ends up in state.instances. fetch is stubbed.

import test from 'node:test';
import assert from 'node:assert/strict';
import { setRange } from '../web/shared/store/events.js';
import { state } from '../web/shared/store/core.js';
import { installDOMParser } from './xml-stub.js';

const answer = uid => `<?xml version="1.0"?><d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">` +
  `<d:response><d:href>/calendars/bob/work/${uid}.ics</d:href><d:propstat><d:prop><d:getetag>"1"</d:getetag>` +
  `<c:calendar-data>BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:${uid}\r\nDTSTART:20270104T090000Z\r\n` +
  `DTEND:20270104T100000Z\r\nSUMMARY:${uid}\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n</c:calendar-data>` +
  `</d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response></d:multistatus>`;

let savedFetch, removeDOMParser;
test.beforeEach(() => {
  savedFetch = globalThis.fetch;
  removeDOMParser = installDOMParser();
  globalThis.sessionStorage = { getItem: () => null, setItem: () => {}, removeItem: () => {} };
  state.calendars = [{ href: '/calendars/bob/work/', supportsEvents: true }];
  state.instances = new Map();
});
test.afterEach(() => {
  globalThis.fetch = savedFetch;
  removeDOMParser();
  delete globalThis.sessionStorage;
});

// review-2026-12 W7: a slow load of the month paged away from finished after
// the load of the month shown, and replaced its events.
test('a slow load of an earlier range does not overwrite the current one', async () => {
  const pending = [];
  globalThis.fetch = (url, opts = {}) => new Promise(resolve => {
    const uid = opts.body.includes('20270101T') ? 'january' : 'february';
    pending.push({ uid, resolve: () => resolve(new Response(answer(uid),
      { status: 207, headers: { 'Content-Type': 'application/xml' } })) });
  });
  const january = setRange(new Date('2027-01-01T00:00:00Z'), new Date('2027-02-01T00:00:00Z'));
  const february = setRange(new Date('2027-02-01T00:00:00Z'), new Date('2027-03-01T00:00:00Z'));
  await new Promise(r => setTimeout(r, 0));
  pending.find(p => p.uid === 'february').resolve();
  await february;
  pending.find(p => p.uid === 'january').resolve();
  await january;
  assert.deepEqual(state.instances.get('/calendars/bob/work/').map(i => i.uid), ['february']);
});
