// import.js — importing events and contacts from an uploaded .ics/.vcf file, as
// a single cancelable background job whose progress lives in the store
// (state.importJob). Because the job isn't tied to the Settings DOM, it keeps
// running when you navigate away, and the view can re-attach to its live
// progress when you come back. Each step emits 'import' so the view updates.

import * as ical from '../ical.js';
import { state, emit } from './core.js';
import { putObject } from './objects.js';
import { eventHref, refreshEvents } from './events.js';
import { loadContacts, putContact, normalizeUID, contactFromCard } from './contacts.js';
import { loadQuota } from './quota.js';
import { importFill } from './dedup.js';

// The AbortController for the running job, so cancelImport can stop the loop
// between items. Module-level (not in state) since it isn't serializable.
let controller = null;

export function importRunning() {
  return state.importJob?.status === 'running';
}

// cancelImport stops the in-flight job after the current item finishes; already
// written items stay. A no-op when nothing is running.
export function cancelImport() {
  if (controller) controller.abort();
}

// startImport parses the file and writes its events/contacts, updating
// state.importJob as it goes. Resolves when done (or cancelled/failed); the
// caller reads state.importJob for the outcome. Rejects only on a parse/read
// error, with state.importJob.status === 'error'.
export async function startImport(file) {
  if (importRunning()) throw new Error('An import is already running.');
  controller = new AbortController();
  const { signal } = controller;
  const job = state.importJob = {
    status: 'running', name: file.name,
    done: 0, total: 0, added: 0, updated: 0, skipped: 0, failed: 0, error: '',
  };
  const tick = () => { job.done++; emit('import'); };
  emit('import');

  try {
    const text = await file.text();
    const tree = ical.parse(text);
    const events = ical.components(tree, 'VEVENT');
    const cards = ical.components(tree, 'VCARD');
    // Events grouped by UID (a recurring event and its overrides share one file).
    const byUid = new Map();
    for (const ev of events) {
      const uid = ical.propValue(ev, 'UID') || crypto.randomUUID();
      if (!byUid.has(uid)) byUid.set(uid, []);
      byUid.get(uid).push(ev);
    }
    job.total = byUid.size + cards.length;
    if (!job.total) { job.status = 'empty'; emit('import'); return job; }
    emit('import');

    // Know what's already here, by UID, so a card already stored is filled in
    // from the file (importFill) instead of failing on the create-only PUT.
    // loadContacts reads whole cards, which importFill needs. A contact stored
    // in several books is filled in the first; a group card and a UID this
    // run has already written map to null and are skipped.
    await loadContacts();
    const existing = new Map();
    for (const c of state.contacts) {
      const k = normalizeUID(c.uid);
      if (!existing.has(k)) existing.set(k, c);
    }
    for (const g of state.groups) existing.set(normalizeUID(g.uid), null);
    let full = null;   // the quota refusal that ended the run early, if any

    for (const [uid, group] of byUid) {
      if (signal.aborted) break;
      try {
        const lines = ['BEGIN:VCALENDAR', 'VERSION:2.0', 'PRODID:-//calweb import//EN'];
        for (const ev of group) {
          lines.push('BEGIN:VEVENT');
          for (const prop of ev.props) {
            const params = Object.entries(prop.params).map(([k, v]) => `;${k}=${v}`).join('');
            lines.push(ical.foldLong(`${prop.name}${params}:${prop.value}`));
          }
          lines.push('END:VEVENT');
        }
        lines.push('END:VCALENDAR');
        await putObject(eventHref(state.prefs.defaultCal, uid), lines.join('\r\n') + '\r\n', undefined);
        job.added++;
      } catch (e) { job.failed++; if (e.quota === 'full') full = e; }
      tick();
      if (full) break;
    }
    for (const card of cards) {
      if (signal.aborted || full) break;
      const uid = ical.propValue(card, 'UID') || crypto.randomUUID();
      const key = normalizeUID(uid);
      try {
        // The card read the way a stored one is, so every modeled property
        // (N, TITLE, ADR, URL, BDAY, NOTE, the email and phone types) is
        // written too, not only the few the import used to pick out.
        const model = contactFromCard(card);
        if (existing.has(key)) {
          const stored = existing.get(key);
          const filled = stored && model.kind !== 'group' ? importFill(stored, model) : null;
          if (!filled) { job.skipped++; tick(); continue; }
          // Written over the stored card with its ETag: one changed elsewhere
          // since loadContacts read it fails rather than being overwritten.
          await putContact(filled);
          existing.set(key, null);
          job.updated++;
        } else {
          const fn = model.fn || (model.first || model.last ? '' : 'Imported contact');
          await putContact({ ...model, uid, fn });
          existing.set(key, null);
          job.added++;
        }
      } catch (e) { job.failed++; if (e.quota === 'full') full = e; }
      tick();
      if (full) break;
    }

    // One refresh reflects everything written, instead of one per item.
    await Promise.all([refreshEvents(), loadContacts()]);
    loadQuota();
    // Out of storage: every further item would be refused the same way, so the
    // run stops at the first refusal and reports it (the catch below sets the
    // job's error state) rather than counting the rest of the file as failed.
    if (full) throw new Error(`Imported ${job.added} of ${job.total}, then stopped: ${full.message}`);
    job.status = signal.aborted ? 'cancelled' : 'done';
    emit('import');
    return job;
  } catch (e) {
    job.status = 'error';
    job.error = e.message || String(e);
    emit('import');
    throw e;
  } finally {
    controller = null;
  }
}
