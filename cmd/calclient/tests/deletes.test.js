// Unit tests for conditional deletes (web/shared/store/events.js,
// tasks.js): a delete carries the ETag the shown event or task was loaded
// with, so one changed elsewhere since is not removed unseen
// (review-2026-12, calweb). fetch is stubbed.

import test from 'node:test';
import assert from 'node:assert/strict';
import { deleteEvent } from '../web/shared/store/events.js';
import { deleteTask } from '../web/shared/store/tasks.js';
import { installDOMParser } from './xml-stub.js';

const event = ['BEGIN:VCALENDAR', 'BEGIN:VEVENT', 'UID:e', 'DTSTART:20270104T090000Z', 'DTEND:20270104T100000Z',
  'RRULE:FREQ=WEEKLY', 'SUMMARY:Weekly', 'END:VEVENT', 'END:VCALENDAR', ''].join('\r\n');

let writes, savedFetch, removeDOMParser;
test.beforeEach(() => {
  savedFetch = globalThis.fetch;
  removeDOMParser = installDOMParser();
  globalThis.sessionStorage = { getItem: () => null, setItem: () => {}, removeItem: () => {} };
  writes = [];
  globalThis.fetch = async (url, opts = {}) => {
    const method = opts.method || 'GET';
    if (method === 'GET') {
      // The stored object has changed since it was loaded: its ETag now is "new".
      return new Response(event, { status: 200, headers: { ETag: '"new"', 'Content-Type': 'text/calendar' } });
    }
    if (method === 'REPORT' || method === 'PROPFIND') {
      return new Response('<?xml version="1.0"?><d:multistatus xmlns:d="DAV:"/>', { status: 207, headers: { 'Content-Type': 'application/xml' } });
    }
    writes.push({ method, url, ifMatch: opts.headers?.['If-Match'] });
    return new Response(null, { status: 204 });
  };
});
test.afterEach(() => {
  globalThis.fetch = savedFetch;
  removeDOMParser();
  delete globalThis.sessionStorage;
});

const inst = { href: '/calendars/bob/work/e.ics', etag: '"loaded"', start: new Date('2027-01-11T09:00:00Z'), allDay: false };

for (const scope of ['all', 'one', 'future']) {
  test(`deleting an event (scope ${scope}) is conditional on the ETag it was loaded with`, async () => {
    await deleteEvent(inst, scope);
    assert.equal(writes.length, 1);
    assert.equal(writes[0].ifMatch, '"loaded"');
  });
}

test('deleting a task is conditional on the ETag it was loaded with', async () => {
  await deleteTask({ href: '/calendars/bob/tasks/t.ics', etag: '"loaded"' }).catch(() => {});
  assert.equal(writes[0]?.method, 'DELETE');
  assert.equal(writes[0].ifMatch, '"loaded"');
});
