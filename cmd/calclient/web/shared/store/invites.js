// invites.js — iTIP invitations: the schedule inbox listing and the
// accept/tentative/decline answers that make the server deliver a REPLY to
// the organizer. CANCELs get a remove-from-calendar action; re-sent REQUESTs
// for the same UID are collapsed to the newest (by SEQUENCE) and flagged as
// updates of an event already on the calendar.

import * as dav from '../dav.js';
import * as ical from '../ical.js';
import { state, emit, myEmail } from './core.js';
import { getObject, putObject, deleteObject } from './objects.js';
import { instanceFrom, refreshEvents, eventHref, ridLine, masterDtstart, findByUid } from './events.js';

// copiesOf lists the hrefs of every loaded instance carrying a UID — the
// server auto-delivers invite copies onto the attendee's default calendar,
// so an inbox REQUEST's event may already be stored (answer it in place,
// label it "Updated") and a CANCEL may have several copies to remove.
function copiesOf(uid) {
  const out = [];
  for (const list of state.instances.values()) {
    for (const i of list) if (i.uid === uid && !out.includes(i.href)) out.push(i.href);
  }
  return out;
}

// occurrencesOf reads which occurrences an iTIP message is about: the
// RECURRENCE-ID lines of its VEVENTs, or none when it is about the whole
// series (any VEVENT without one, as a series REQUEST or CANCEL has).
function occurrencesOf(text) {
  const lines = ical.unfold(text);
  const events = lines.filter(l => /^BEGIN:VEVENT$/i.test(l)).length;
  const rids = lines.filter(l => /^RECURRENCE-ID/i.test(l));
  return rids.length && rids.length === events ? rids : [];
}

export async function loadInvites() {
  const r = await dav.propfind(state.inbox, ['d:getetag'], '1');
  if (r.status !== 207) { state.invitesLoaded = true; emit('invites'); return; }
  const hrefs = dav.msResponses(r.xml).map(x => x.href)
    .filter(h => h !== state.inbox && !h.endsWith('/'));
  const items = [];
  for (const href of hrefs) {
    try {
      const { text, etag } = await getObject(href);
      const tree = ical.parse(text);
      const ev = ical.components(tree, 'VEVENT')[0];
      const method = (tree.children[0] ? ical.propValue(tree.children[0], 'METHOD') : '') || 'REQUEST';
      const inst = ev ? instanceFrom(ev, href, '', etag) : null;
      const dtstart = ev && ical.prop(ev, 'DTSTART');
      const rids = occurrencesOf(text);
      items.push({
        href, etag, text, method, rids,
        // Which part of the event the message is about: '' for the series,
        // else its occurrences, by instant.
        part: rids.map(ical.lineInstant).sort((a, b) => a - b).join(','),
        seq: ev ? +ical.propValue(ev, 'SEQUENCE') || 0 : 0,
        // The zone the organizer wrote the times in; the panel hints when it
        // differs from the zone the times are displayed in.
        tzid: dtstart ? (dtstart.params.TZID || (dtstart.value.endsWith('Z') ? 'UTC' : '')) : '',
        ...(inst ?? { summary: '(scheduling message)' }),
      });
    } catch { /* skip unreadable items */ }
  }

  // Collapse re-sent REQUESTs: one card per UID and part (the series, or the
  // occurrences a message is about), newest SEQUENCE wins; the superseded
  // inbox copies are deleted together with the answered one. A CANCEL moots
  // the pending REQUESTs it covers — a series CANCEL all of the UID's, an
  // occurrence CANCEL those for the same occurrences — and acting on it
  // cleans them up too.
  const byKey = new Map(), out = [];
  for (const it of items) {
    if (it.method !== 'REQUEST' || !it.uid) { out.push(it); continue; }
    const key = `${it.uid}\n${it.part}`;
    const prev = byKey.get(key);
    if (!prev) { byKey.set(key, it); continue; }
    const [win, lose] = it.seq >= prev.seq ? [it, prev] : [prev, it];
    win.superseded = [...(win.superseded ?? []), ...(lose.superseded ?? []), lose.href];
    byKey.set(key, win);
  }
  for (const it of [...out]) { // copy: stale CANCELs are spliced out of `out`
    if (it.method !== 'CANCEL' || !it.uid) continue;
    // The card the REQUESTs this CANCEL moots are cleaned up with: the CANCEL,
    // or the newer REQUEST that superseded it. One left on neither would
    // vanish from the panel and stay in the inbox.
    let into = it;
    for (const [key, req] of [...byKey]) {
      if (req.uid !== it.uid || (it.part && req.part !== it.part) || req === into) continue;
      if (it.seq >= req.seq) {
        into.superseded = [...(into.superseded ?? []), ...(req.superseded ?? []), req.href];
        byKey.delete(key);
      } else if (into === it) {
        // A re-invitation after a cancellation: the newer REQUEST wins and the
        // stale CANCEL is cleaned up alongside it.
        req.superseded = [...(req.superseded ?? []), ...(it.superseded ?? []), it.href];
        out.splice(out.indexOf(it), 1);
        into = req;
      }
    }
  }
  for (const it of byKey.values()) {
    it.existingHref = copiesOf(it.uid)[0];
    it.updated = !!it.existingHref || (it.superseded ?? []).length > 0;
    out.push(it);
  }
  out.sort((a, b) => {
    // Two startless items must compare equal — Infinity - Infinity is NaN,
    // which makes the sort order undefined (cards jump between renders).
    const as = a.start ? +a.start : Infinity, bs = b.start ? +b.start : Infinity;
    return as === bs ? 0 : as - bs;
  });
  state.invites = out;
  state.invitesLoaded = true;
  emit('invites');
}

// dropLocal removes an inbox item from the rendered list immediately — the
// optimistic half of every answer; a failed request reloads to reconcile.
function dropLocal(invite) {
  state.invites = state.invites.filter(i => i.href !== invite.href);
  emit('invites');
}

function writableCalendars() {
  return state.calendars.filter(c => c.supportsEvents && !c.readOnly);
}

// answerInvite: ACCEPTED | TENTATIVE | DECLINED, stored onto calHref (the
// card's calendar picker; defaults to the preferred calendar). Storing our
// copy with the new PARTSTAT makes the server deliver the iTIP REPLY to the
// organizer; then the inbox item (and any superseded copies) are removed.
export async function answerInvite(invite, partstat, calHref = state.prefs.defaultCal) {
  dropLocal(invite);
  try {
    // The server may have auto-delivered a copy of this event onto one of our
    // calendars already; answering must rewrite that copy in place — storing a
    // second one under the picked calendar would duplicate the event. A copy
    // outside the loaded range is looked up by UID: the server files it under
    // a name of its own, so the UID-derived href would miss it, and a copy
    // there would have been overwritten unseen (review-2026-12 W10).
    const existing = copiesOf(invite.uid)[0] ?? invite.existingHref
      ?? (invite.uid ? (await findByUid(invite.uid, writableCalendars()))?.href : undefined);
    if (existing) {
      const { text, etag } = await getObject(existing);
      await putObject(existing, answerCopy(text, invite, partstat), etag);
    } else {
      const writable = writableCalendars();
      const target = writable.some(c => c.href === calHref) ? calHref : writable[0]?.href;
      if (!target) throw new Error('No writable calendar to add this event to.');
      const text = ical.setPartstat(invite.text, myEmail(), partstat);
      // Create-only: no stored copy was found, so one appearing meanwhile (a
      // delivery racing the answer) fails the PUT instead of being replaced.
      await putObject(eventHref(target, invite.uid), text, null);
    }
    for (const href of [invite.href, ...(invite.superseded ?? [])]) {
      await deleteObject(href).catch(() => {});
    }
  } catch (e) {
    await loadInvites().catch(() => {});
    throw e;
  }
  await Promise.all([loadInvites(), refreshEvents()]);
}

// answerCopy sets our PARTSTAT on a stored copy for what the invitation is
// about: the whole event, or only the occurrences it names (their overrides,
// created from the master where the copy has none). Setting it across the
// copy answered a one-occurrence REQUEST for the whole series.
function answerCopy(text, invite, partstat) {
  if (!invite.rids?.length) return ical.setPartstat(text, myEmail(), partstat);
  const lines = ical.unfold(invite.text);
  let out = text;
  for (let i = 0; i < lines.length; i++) {
    if (!/^BEGIN:VEVENT$/i.test(lines[i])) continue;
    const end = lines.findIndex((l, j) => j > i && /^END:VEVENT$/i.test(l));
    // The VEVENT's own lines, not those of a VALARM inside it.
    const top = [];
    let depth = 0;
    for (const l of lines.slice(i + 1, end < 0 ? lines.length : end)) {
      if (/^BEGIN:/i.test(l)) depth++;
      else if (/^END:/i.test(l)) depth--;
      else if (depth === 0) top.push(l);
    }
    const find = re => top.find(l => re.test(l)) ?? null;
    const ridLine = find(/^RECURRENCE-ID[;:]/i);
    const dtstartLine = find(/^DTSTART[;:]/i);
    if (!ridLine || !dtstartLine) continue;
    out = ical.setOccurrencePartstat(out, myEmail(), partstat, { ridLine, dtstartLine, dtendLine: find(/^DTEND[;:]/i) });
  }
  return out;
}

// answerEvent updates our PARTSTAT on an event already stored on the
// calendar (e.g. an invitation auto-delivered by the server, or changing an
// earlier answer). As with answerInvite, rewriting the stored copy makes the
// server deliver the iTIP REPLY to the organizer. scope 'one' answers only
// for the occurrence inst is (review-2026-12 W3), 'all' for the whole event.
export async function answerEvent(inst, partstat, scope = 'all') {
  const { text, etag } = await getObject(inst.href);
  let out;
  if (scope === 'one') {
    const ds = masterDtstart(text);
    const m0 = ical.components(ical.parse(text), 'VEVENT').find(v => !ical.prop(v, 'RECURRENCE-ID'));
    const de = m0 && ical.prop(m0, 'DTEND');
    out = ical.setOccurrencePartstat(text, myEmail(), partstat, {
      ridLine: ridLine('RECURRENCE-ID', inst, ds),
      dtstartLine: ical.occurrenceLine('DTSTART', inst.start, inst.allDay, ds),
      dtendLine: de ? ical.occurrenceLine('DTEND', inst.end, inst.allDay, de) : null,
    });
  } else {
    out = ical.setPartstat(text, myEmail(), partstat);
  }
  await putObject(inst.href, out, etag);
  await refreshEvents();
}

// removeCancelled acts on a CANCEL for every stored copy of the event (the
// server's auto-delivered copy and an accepted one can coexist on different
// calendars; for copies outside the loaded range the fallback derives the UID
// href on every writable calendar), then removes the inbox item. A CANCEL for
// the whole series deletes the copies; one for some occurrences removes just
// those from each copy (ical.cancelOccurrences) and leaves the rest of the
// series.
export async function removeCancelled(invite) {
  dropLocal(invite);
  try {
    let targets = copiesOf(invite.uid);
    if (!targets.length && invite.uid) {
      // Copies outside the loaded range aren't in the instance cache. An invite
      // may have been accepted onto any writable calendar, not just the default,
      // so derive the UID href on each and let the 404s for calendars without a
      // copy fall away.
      targets = writableCalendars().map(c => eventHref(c.href, invite.uid));
    }
    const rids = invite.rids ?? [];
    for (const t of targets) {
      if (!rids.length) { await deleteObject(t).catch(() => {}); continue; }
      let copy;
      try { copy = await getObject(t); } catch { continue; } // no copy there
      const left = ical.cancelOccurrences(copy.text, rids);
      if (!left) await deleteObject(t);
      // Schedule-Reply: F — the organizer cancelled these occurrences; the
      // server must not answer them with a decline in the user's name.
      else if (left !== copy.text) await putObject(t, left, copy.etag, undefined, { 'Schedule-Reply': 'F' });
    }
    for (const href of [invite.href, ...(invite.superseded ?? [])]) {
      await deleteObject(href).catch(() => {});
    }
  } catch (e) {
    await loadInvites().catch(() => {});
    throw e;
  }
  await Promise.all([loadInvites(), refreshEvents()]);
}

export async function dismissInvite(invite) {
  dropLocal(invite);
  for (const href of [invite.href, ...(invite.superseded ?? [])]) {
    await deleteObject(href).catch(() => {});
  }
  await loadInvites();
}
