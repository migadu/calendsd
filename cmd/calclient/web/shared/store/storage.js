// storage.js — what is using the account's storage: which contacts are large,
// and the Settings scan that sizes every collection the user owns and names
// its largest items. The scan asks each collection only for the sizes of its
// members (one Depth:1 PROPFIND) and then reads just the few largest objects
// for their titles — it never downloads a whole calendar or address book.
//
// The decisions (what counts as large, what the banner says, the breakdown,
// the top-N) are pure functions over plain data so they can be unit-tested;
// the DAV requests sit at the bottom.

import * as dav from '../dav.js';
import * as ical from '../ical.js';
import { state, emit, check } from './core.js';
import { getObject, deleteObject } from './objects.js';
import { instanceFrom, refreshEvents } from './events.js';
import { taskFrom, loadTasks } from './tasks.js';
import { deleteContact } from './contacts.js';
import { formatBytes, quotaLevel, loadQuota } from './quota.js';

const { NS, key } = dav;

// A contact above this is almost always one with an embedded photo; an
// ordinary card is well under 1 KB. The same bar decides when the editor
// offers to reduce a photo.
export const LARGE_CONTACT_BYTES = 100 * 1024;
export const LARGE_PHOTO_BYTES = 100 * 1024;
// How many of the largest objects the scan names.
export const LARGEST_COUNT = 20;

// ---- large contacts -------------------------------------------------------

export function isLargeContact(c) {
  return (c?.size || 0) > LARGE_CONTACT_BYTES;
}

// largeContacts is the "Large contacts" filter: the contacts over the bar,
// largest first.
export function largeContacts(contacts) {
  return contacts.filter(isLargeContact).sort((a, b) => b.size - a.size);
}

// contactsBanner decides the banner above the contact list. It appears only
// from 80% of the quota on — below that, and whenever the quota is unknown or
// unlimited, it returns null. `large` is how many contacts the "Large contacts"
// filter would show (0 = offer no such link: the space is used elsewhere).
export function contactsBanner(quota, contacts) {
  const level = quotaLevel(quota);
  if (level !== 'warn' && level !== 'full') return null;
  const large = largeContacts(contacts);
  const bytes = large.reduce((n, c) => n + c.size, 0);
  const who = large.length === 1 ? '1 contact is' : `${large.length} contacts are`;
  let text;
  if (level === 'full') {
    // At the limit the server reports no room left, not the limit itself.
    text = 'Your storage is full.' + (large.length ? ` ${who} using ${formatBytes(bytes)}.` : '');
  } else if (large.length) {
    text = `${who} using ${formatBytes(bytes)} of your ${formatBytes(quota.limit)}.`;
  } else {
    text = `You are using ${formatBytes(quota.used)} of your ${formatBytes(quota.limit)}.`;
  }
  return { level, text, large: large.length };
}

// ---- photos ---------------------------------------------------------------

// photoTargetSize scales an image so its longer side is at most `max` pixels,
// keeping the aspect ratio and never enlarging.
export function photoTargetSize(width, height, max = 512) {
  const scale = Math.min(1, max / Math.max(width, height, 1));
  return { width: Math.max(1, Math.round(width * scale)), height: Math.max(1, Math.round(height * scale)) };
}

// photoBytes is the decoded size of an embedded (data: URL) photo. A photo
// that is only a link to an image elsewhere takes no storage: 0.
export function photoBytes(src) {
  const m = /^data:[^,]*?(;base64)?,(.*)$/is.exec(src || '');
  if (!m) return 0;
  if (!m[1]) return m[2].length;
  const b64 = m[2].replace(/\s+/g, '');
  const pad = b64.endsWith('==') ? 2 : b64.endsWith('=') ? 1 : 0;
  return Math.max(0, Math.floor(b64.length * 3 / 4) - pad);
}

// ---- the scan: pure parts -------------------------------------------------

// ownedCalendars narrows the calendar list to the ones whose contents count
// against this user's quota. A calendar shared with me sits in my own home
// too, but its objects count for its owner. A read-only share is marked as
// such; a read-write one is only told apart by the {DAV:}share privilege,
// which the server grants on the owner's view alone — `canShare` maps a
// calendar href to whether I hold it, or is null when that could not be
// learned (then every writable calendar in my home is taken as mine).
export function ownedCalendars(calendars, calHome, canShare) {
  return calendars.filter(c => !c.delegatedFrom && !c.readOnly && c.href.startsWith(calHome)
    && (!canShare || canShare.get(c.href) !== false));
}

// collectionItems turns a Depth:1 PROPFIND's responses (see dav.msResponses)
// into [{href, size}] for the member objects: the collection's own response
// and any sub-collection are dropped, and a member without a usable
// getcontentlength counts as 0.
export function collectionItems(responses) {
  return responses.filter(r => r.href && !r.href.endsWith('/')).map(r => ({
    href: r.href,
    size: parseInt(r.props.get(key(NS.d, 'getcontentlength'))?.textContent ?? '', 10) || 0,
  }));
}

// buildBreakdown sums each scanned collection ({href, name, kind, items,
// error}) into a row {href, name, kind, count, bytes, error}, largest first. A
// collection that could not be read keeps its row (with its error) at the end,
// so one failure is visible without hiding the rest.
export function buildBreakdown(collections) {
  return collections.map(c => ({
    href: c.href, name: c.name, kind: c.kind, error: c.error || '',
    count: c.items.length,
    bytes: c.items.reduce((n, i) => n + i.size, 0),
  })).sort((a, b) => (!!a.error - !!b.error) || b.bytes - a.bytes || a.name.localeCompare(b.name));
}

// largestItems picks the n largest objects across all scanned collections,
// each tagged with the collection it lives in. Objects without a size (0) are
// never "largest".
export function largestItems(collections, n = LARGEST_COUNT) {
  return collections
    .flatMap(c => c.items.map(i => ({
      href: i.href, size: i.size, collHref: c.href, collName: c.name, collKind: c.kind })))
    .filter(i => i.size > 0)
    .sort((a, b) => b.size - a.size || a.href.localeCompare(b.href))
    .slice(0, n);
}

function isInlineAttach(p) {
  return p.name === 'ATTACH' && ((p.params.ENCODING || '').toUpperCase() === 'BASE64'
    || (p.params.VALUE || '').toUpperCase() === 'BINARY');
}

// describeCard names a stored vCard for the "Largest items" list: its FN, and
// the 'photo' hint when it embeds one (a linked photo takes no space).
export function describeCard(text) {
  const card = ical.components(ical.parse(text), 'VCARD')[0];
  if (!card) return { kind: 'contact', title: '', hint: '' };
  const kind = (ical.propValue(card, 'X-ADDRESSBOOKSERVER-KIND') || ical.propValue(card, 'KIND'))
    .toLowerCase() === 'group' ? 'group' : 'contact';
  const photo = card.props.find(p => /^(?:ITEM\d+\.)?PHOTO$/.test(p.name));
  return {
    kind,
    title: ical.icalUnescape(ical.propValue(card, 'FN')),
    hint: ical.photoSrc(photo).startsWith('data:') ? 'photo' : '',
  };
}

// describeCalendarObject names a stored calendar object: the master VEVENT's
// (or VTODO's) SUMMARY, the 'attachment' hint when any component carries inline
// ATTACH data, and the model the existing editors open on — `inst` for an
// event (see events.js instanceFrom), `task` for a to-do.
export function describeCalendarObject(text, href, calHref, etag) {
  const tree = ical.parse(text);
  const master = type => {
    const all = ical.components(tree, type);
    return all.find(v => !ical.prop(v, 'RECURRENCE-ID')) || all[0];
  };
  const hint = [...ical.components(tree, 'VEVENT'), ...ical.components(tree, 'VTODO')]
    .some(c => c.props.some(isInlineAttach)) ? 'attachment' : '';
  const ev = master('VEVENT');
  const inst = ev && instanceFrom(ev, href, calHref, etag);
  if (inst) return { kind: 'event', title: inst.summary, hint, inst };
  const todo = master('VTODO');
  if (todo) {
    const task = taskFrom(todo, href, calHref, etag);
    return { kind: 'task', title: task.summary, hint, task };
  }
  const any = ev || master('VJOURNAL');
  return { kind: 'other', title: any ? ical.icalUnescape(ical.propValue(any, 'SUMMARY')) : '', hint };
}

// ---- the scan: requests ---------------------------------------------------

// sharePrivileges learns, in one Depth:1 PROPFIND of my calendar home, which
// calendars are mine (see ownedCalendars): a map of href → owned, or null
// when it could not be learned.
//
// The server reports the account's quota on the collections that count
// toward it and on no other, so a calendar carrying {DAV:}quota-used-bytes
// is one of mine. That is the signal to go by: it is the server's own
// statement of what it counts. Where no calendar carries it (quotas switched
// off, an older server) the {DAV:}share privilege stands in, which the
// owner's view alone grants — but an administrator holds every privilege on
// everything, so it cannot be the first choice. Null when neither is
// reported at all: a server that exposes neither must not make every
// calendar look shared-in.
async function sharePrivileges() {
  try {
    const r = await dav.propfind(state.calHome, ['d:quota-used-bytes', 'd:current-user-privilege-set'], '1');
    if (r.status !== 207) return null;
    const responses = dav.msResponses(r.xml).filter(x => x.href !== state.calHome);
    const counted = new Map(responses.map(x => [x.href,
      !!x.props.get(key(NS.d, 'quota-used-bytes'))?.textContent?.trim()]));
    if ([...counted.values()].some(Boolean)) return counted;
    const shareable = new Map(responses.map(x => [x.href,
      dav.privilegeNames(x.props.get(key(NS.d, 'current-user-privilege-set'))).includes('d:share')]));
    return [...shareable.values()].some(Boolean) ? shareable : null;
  } catch { return null; }
}

// measureCollections sizes every collection I own, in parallel. A collection
// that fails is returned with its error and no items rather than failing the
// scan.
async function measureCollections() {
  const cals = state.calHome
    ? ownedCalendars(state.calendars, state.calHome, await sharePrivileges()) : [];
  const targets = [
    ...cals.map(c => ({ href: c.href, name: c.displayName || c.name, kind: 'calendar' })),
    ...state.books.map(b => ({ href: b.href, name: b.displayName, kind: 'addressbook' })),
  ];
  return Promise.all(targets.map(async t => {
    try {
      const r = check(await dav.propfind(t.href, ['d:getcontentlength'], '1'), [207]);
      return { ...t, items: collectionItems(dav.msResponses(r.xml)), error: '' };
    } catch (e) {
      return { ...t, items: [], error: e.message || 'Could not be read.' };
    }
  }));
}

// describeItem fills in an item's title, hint and editor model. A contact the
// list already holds in full is named from memory; anything else is fetched —
// these are the largest objects in the account, so every GET avoided matters.
// An object that cannot be read keeps its place, named by its file name.
async function describeItem(item) {
  const fallback = { kind: 'other', title: '', hint: '' };
  let d = fallback;
  try {
    if (item.collKind === 'addressbook') {
      const cached = [...state.contacts, ...state.groups].find(c => c.href === item.href && !c.partial);
      d = cached
        ? { kind: cached.kind === 'group' ? 'group' : 'contact', title: cached.fn,
          hint: (cached.photo || '').startsWith('data:') ? 'photo' : '' }
        : describeCard((await getObject(item.href)).text);
    } else {
      const { text, etag } = await getObject(item.href);
      d = describeCalendarObject(text, item.href, item.collHref, etag);
    }
  } catch { /* unreadable: fall through to the file name */ }
  return { ...item, ...d, title: d.title || dav.lastSegment(item.href) };
}

// describeItems runs describeItem over the list a few at a time: the objects
// are large by construction, and twenty multi-megabyte GETs at once would
// compete with each other and with the rest of the app.
async function describeItems(items, width = 4) {
  const out = new Array(items.length);
  let next = 0;
  const worker = async () => {
    while (next < items.length) {
      const i = next++;
      out[i] = await describeItem(items[i]);
    }
  };
  await Promise.all(Array.from({ length: Math.min(width, items.length) }, worker));
  return out;
}

// A newer scan (or a reset) supersedes one still in flight.
let scanSeq = 0;

// scanStorage measures the account for the Settings "Storage" section and
// publishes the result as state.storage, emitting 'storage' at each step:
//   {status: 'loading'}                       sizing the collections
//   {status: 'naming', breakdown, largest}    sizes known; reading the titles
//   {status: 'done', breakdown, largest}      largest items named
// It runs only when asked (the section is opened, Refresh, after a delete) —
// never at sign-in. The quota is refreshed alongside so bar and breakdown
// describe the same moment.
export async function scanStorage() {
  const seq = ++scanSeq;
  state.storage = { status: 'loading' };
  emit('storage');
  const quotaRead = loadQuota();   // alongside the sizing; never rejects
  const collections = await measureCollections();
  if (seq !== scanSeq) return;
  const breakdown = buildBreakdown(collections);
  const largest = largestItems(collections);
  state.storage = { status: 'naming', breakdown, largest };
  emit('storage');
  const named = await describeItems(largest);
  await quotaRead;
  if (seq !== scanSeq) return;
  state.storage = { status: 'done', breakdown, largest: named };
  emit('storage');
}

// resetStorage forgets the scan (a new session must not show the previous
// account's items).
export function resetStorage() {
  scanSeq++;
  state.storage = { status: 'idle' };
  state.quota = null;
  emit('storage');
}

// deleteStorageItem removes one object listed by the scan, refreshes the view
// that shows it elsewhere (contact list, calendar grid, task list), and scans
// again so the figures reflect the freed space.
export async function deleteStorageItem(item) {
  if (item.collKind === 'addressbook') {
    await deleteContact(item.href);
  } else {
    await deleteObject(item.href);
    if (item.kind === 'task') loadTasks(true).catch(() => {});
    else refreshEvents().catch(() => {});
  }
  await scanStorage();
}
