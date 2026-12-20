// objects.js — raw object-level DAV operations (GET/PUT/DELETE/MOVE on a
// single .ics/.vcf resource), with ETag-conditional writes.

import * as dav from '../dav.js';
import { check } from './core.js';

export async function getObject(href) {
  const r = check(await dav.req('GET', href), [200]);
  return { text: r.text, etag: r.headers.get('ETag') ?? '' };
}

// exportCollection fetches a whole calendar or address book as one file (GET
// ?export). It goes through dav.req so the request carries the session's
// credentials: a plain link to the URL sends none, and calclient strips the
// Basic challenge from the 401, so the browser showed the server's XML error.
// A large collection takes longer than an object GET, hence the longer timeout.
export async function exportCollection(href) {
  const r = check(await dav.req('GET', href + '?export', { timeout: 120000 }), [200]);
  return { text: r.text, type: (r.headers.get('Content-Type') || 'text/plain').split(';')[0] };
}

export async function putObject(href, text, etag, contentType = 'text/calendar; charset=utf-8', extraHeaders = {}) {
  const headers = { ...extraHeaders, 'Content-Type': contentType };
  if (etag) headers['If-Match'] = etag;
  else if (etag === null) headers['If-None-Match'] = '*';
  return check(await dav.req('PUT', href, { headers, body: text }), [201, 204]);
}

// deleteObject removes a resource. Pass an etag to make the DELETE conditional
// (If-Match) so a resource edited elsewhere since we last read it 412s instead
// of being silently destroyed — the merge path relies on this.
export async function deleteObject(href, etag) {
  const headers = etag ? { 'If-Match': etag } : {};
  check(await dav.req('DELETE', href, { headers }), [204]);
}

// moveObject relocates an object to another collection via WebDAV MOVE — the
// path for changing an event's calendar. The server re-homes the object
// without re-sending scheduling messages (MOVE is exempt from the CANCEL that
// a DELETE would fire). Destination must be an absolute URI. Overwrite is left
// at its default (true): the destination filename is UID-derived, so a name
// clash means a stale copy of the same event (e.g. from an interrupted move) —
// replacing it is correct, and refusing (Overwrite:F) would 412 forever.
// Contacts pass overwrite:false: the same UID in two address books is a
// separately edited copy, not a leftover, and must not be silently replaced.
export async function moveObject(href, destHref, { overwrite = true } = {}) {
  const dest = new URL(destHref, location.origin).href;
  const headers = { Destination: dest };
  if (!overwrite) headers.Overwrite = 'F';
  check(await dav.req('MOVE', href, { headers }), [201, 204]);
}
