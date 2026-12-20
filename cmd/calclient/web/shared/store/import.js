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
import { loadTasks, writableTaskLists } from './tasks.js';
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
    done: 0, total: 0, added: 0, updated: 0, skipped: 0, present: 0, failed: 0, error: '',
  };
  const tick = () => { job.done++; emit('import'); };
  emit('import');

  try {
    const text = await file.text();
    const tree = ical.parse(text);
    const cards = ical.components(tree, 'VCARD');
    // Events and tasks, one object per UID (a recurring event and its
    // overrides share one), copied as the file has them.
    const objects = ical.splitObjects(text);
    const taskList = state.calendars.find(c => c.href === state.prefs.defaultCal && c.supportsTasks)
      || writableTaskLists()[0];
    job.total = objects.length + cards.length;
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

    for (const { uid, type, text: body } of objects) {
      if (signal.aborted) break;
      const cal = type === 'VTODO' ? taskList?.href : state.prefs.defaultCal;
      try {
        if (!cal) throw new Error('No task list to import tasks into.');
        // Create-only: an object already stored (an earlier import of the same
        // file, or edits made since the export) is left as it is, and no
        // invitations go out again for it.
        await putObject(eventHref(cal, uid), body, null);
        job.added++;
      } catch (e) {
        // 412: stored under this name. 403 no-uid-conflict: stored under
        // another name, as a client or the server's delivery named it.
        if (e.status === 412 || (e.status === 403 && /no-uid-conflict/.test(e.detail))) job.present++;
        else { job.failed++; if (e.quota === 'full') full = e; }
      }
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
    await Promise.all([refreshEvents(), loadContacts(), loadTasks(true)]);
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
