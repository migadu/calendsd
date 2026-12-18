// Unit tests for reading calendsd's extensions under both of their names:
// urn:calendsd, and the names an older calendsd serves (sabre's namespace for
// read-only and email-address, urn:x-calserver for an invitation's
// calendar-name). See docs/design/CALENDSD-NAMES-PLAN.md §3.3 and §4.3. The
// quota limit's two names are covered in quota.test.js.

import test from 'node:test';
import assert from 'node:assert/strict';
import * as dav from '../web/shared/dav.js';
import { mapCalendar, loadCalendars } from '../web/shared/store/calendars.js';
import { resolvePrincipal } from '../web/shared/store/proxy.js';
import { loadShareNotifications } from '../web/shared/store/sharing.js';
import { state } from '../web/shared/store/core.js';
import { installDOMParser } from './xml-stub.js';

const SABRE = 'http://sabredav.org/ns';
const OLD = 'urn:x-calserver';
const NEW = 'urn:calendsd';

let savedFetch, removeDOMParser;
test.beforeEach(() => {
  savedFetch = globalThis.fetch;
  removeDOMParser = installDOMParser();
  globalThis.sessionStorage = { getItem: () => null, setItem: () => {}, removeItem: () => {} };
  state.calHome = '/calendars/bob/';
});
test.afterEach(() => {
  globalThis.fetch = savedFetch;
  removeDOMParser();
  delete globalThis.sessionStorage;
});

// calendarFrom parses one calendar's PROPFIND response, whose 200 propstat
// holds `found` and whose 404 propstat holds `missing`.
function calendarFrom(found, missing) {
  const xml = new DOMParser().parseFromString(`<?xml version="1.0" encoding="utf-8"?>
<d:multistatus xmlns:d="DAV:" xmlns:cd="${NEW}" xmlns:s="${SABRE}"><d:response><d:href>/calendars/bob/team/</d:href>
  <d:propstat><d:prop><d:displayname>Team</d:displayname>${found}</d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat>
  <d:propstat><d:prop>${missing}</d:prop><d:status>HTTP/1.1 404 Not Found</d:status></d:propstat>
</d:response></d:multistatus>`);
  return mapCalendar(dav.msResponses(xml)[0]);
}

test('a share is read-only under either name, and writable without one', () => {
  assert.equal(calendarFrom('<cd:read-only>1</cd:read-only>', '<s:read-only/>').readOnly, true);
  assert.equal(calendarFrom('<s:read-only>1</s:read-only>', '<cd:read-only/>').readOnly, true);
  assert.equal(calendarFrom('', '<cd:read-only/><s:read-only/>').readOnly, false);
  assert.equal(calendarFrom('<cd:read-only>0</cd:read-only>', '<s:read-only/>').readOnly, false);
});

test('the calendar listing asks for both read-only names', async () => {
  const bodies = [];
  globalThis.fetch = async (url, opts = {}) => {
    if (opts.method === 'PROPFIND') bodies.push(opts.body ?? '');
    return new Response('', { status: 207 });
  };
  await loadCalendars().catch(() => {});
  assert.match(bodies[0] ?? '', /<cd:read-only\/><s:read-only\/>/);
  assert.match(bodies[0], new RegExp(`xmlns:cd="${NEW}"`));
  assert.match(bodies[0], new RegExp(`xmlns:s="${SABRE}"`));
});

test('the delegate search names both email-address properties under anyof', async () => {
  const calls = [];
  globalThis.fetch = async (url, opts = {}) => {
    calls.push({ method: opts.method, url, body: opts.body });
    return new Response(`<?xml version="1.0" encoding="utf-8"?>
<d:multistatus xmlns:d="DAV:"><d:response><d:href>/principals/alice/</d:href>
  <d:propstat><d:prop><d:displayname>Alice</d:displayname></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat>
</d:response></d:multistatus>`, { status: 207, headers: { 'Content-Type': 'application/xml' } });
  };
  const found = await resolvePrincipal(' Alice@Example.org ');
  assert.deepEqual(found, { href: '/principals/alice/', name: 'Alice', email: ' Alice@Example.org ' });

  const { method, url, body } = calls[0];
  assert.equal(method, 'REPORT');
  assert.equal(url, '/principals/');
  assert.match(body, /<d:principal-property-search [^>]*test="anyof"/);
  assert.match(body, /<d:prop><cd:email-address\/><s:email-address\/><\/d:prop><d:match>alice@example\.org<\/d:match>/);
  assert.match(body, new RegExp(`xmlns:cd="${NEW}"`));
  assert.match(body, new RegExp(`xmlns:s="${SABRE}"`));
});

// invitationsNamed loads the notification inbox holding one invitation whose
// calendar-name is in namespace ns (none when ns is null).
async function invitationsNamed(ns) {
  const name = ns ? `<calendar-name xmlns="${ns}">Team calendar</calendar-name>` : '';
  globalThis.fetch = async (url, opts = {}) => {
    if ((opts.method || 'GET') === 'PROPFIND') {
      return new Response(`<?xml version="1.0" encoding="utf-8"?>
<d:multistatus xmlns:d="DAV:"><d:response><d:href>/calendars/bob/notifications/invite.xml</d:href>
  <d:propstat><d:prop><d:getetag>"1"</d:getetag></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat>
</d:response></d:multistatus>`, { status: 207, headers: { 'Content-Type': 'application/xml' } });
    }
    return new Response(`<?xml version="1.0" encoding="utf-8"?>
<cs:notification xmlns:cs="http://calendarserver.org/ns/" xmlns:d="DAV:"><cs:invite-notification>
  <cs:uid>u1</cs:uid><d:href>mailto:bob@example.org</d:href><cs:invite-noresponse/>
  <cs:hosturl><d:href>/calendars/alice/team/</d:href></cs:hosturl>
  <cs:access><cs:read/></cs:access>${name}
  <cs:organizer><d:href>/principals/alice/</d:href><cs:common-name>alice@example.org</cs:common-name></cs:organizer>
</cs:invite-notification></cs:notification>`, { status: 200, headers: { 'Content-Type': 'application/xml' } });
  };
  await loadShareNotifications();
  return state.shareNotifications.map(n => n.calendarName);
}

test("an invitation's calendar-name is read in either namespace", async () => {
  assert.deepEqual(await invitationsNamed(NEW), ['Team calendar']);
  assert.deepEqual(await invitationsNamed(OLD), ['Team calendar']);
  assert.deepEqual(await invitationsNamed(null), ['']);
  assert.deepEqual(await invitationsNamed('urn:somebody-else'), ['']);
});
