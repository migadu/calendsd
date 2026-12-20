// settings.js — preferences, storage usage, import and export.

import * as store from '/shared/store.js';
import * as pushSync from './push-sync.js';
import { $, html, frag } from '/shared/dom.js';
import { icon } from '/shared/icons.js';
import { toast, showError, enableOnValid, busyWhile } from './ui.js';
import { confirmDialog } from '/shared/dialogs.js';
import { contactsDedupSweep, openContactEditor } from './contacts.js';
import { openEventDialog } from './event-dialog.js';
import { taskDialog } from './tasks.js';
import * as router from './router.js';

export function renderSettings(main) {
  main.innerHTML = '';
  const p = store.state.prefs;
  const el = html`<div class="settings">
    <section>
      <h2>Display</h2>
      <label>Week starts on
        <select id="st-weekstart">
          <option value="1" ${p.weekStart === 1 ? 'selected' : ''}>Monday</option>
          <option value="0" ${p.weekStart === 0 ? 'selected' : ''}>Sunday</option>
        </select></label>
      <label>Time format
        <select id="st-hour12">
          <option value="0" ${!p.hour12 ? 'selected' : ''}>24-hour</option>
          <option value="1" ${p.hour12 ? 'selected' : ''}>12-hour</option>
        </select></label>
      <label>Time zone
        <select id="st-tz"></select></label>
      <label>Default view
        <select id="st-defview">
          <option value="day" ${p.defaultView === 'day' ? 'selected' : ''}>Day</option>
          <option value="week" ${p.defaultView === 'week' ? 'selected' : ''}>Week</option>
          <option value="month" ${p.defaultView === 'month' ? 'selected' : ''}>Month</option>
          <option value="agenda" ${p.defaultView === 'agenda' ? 'selected' : ''}>Agenda</option>
        </select></label>
      <label>Default event length
        <select id="st-defdur">
          <option value="15" ${p.defaultDuration === 15 ? 'selected' : ''}>15 minutes</option>
          <option value="30" ${p.defaultDuration === 30 ? 'selected' : ''}>30 minutes</option>
          <option value="60" ${p.defaultDuration === 60 ? 'selected' : ''}>1 hour</option>
          <option value="90" ${p.defaultDuration === 90 ? 'selected' : ''}>1.5 hours</option>
          <option value="120" ${p.defaultDuration === 120 ? 'selected' : ''}>2 hours</option>
        </select></label>
      <label>Default calendar for new events and invitations
        <select id="st-defcal"></select></label>
      <p class="note">Times are stored in UTC and shown in the time zone selected above.</p>
    </section>
    <section>
      <h2>Import</h2>
      <label>Add events or contacts from a file (.ics or .vcf)
        <input id="st-import" type="file" accept=".ics,.vcf,text/calendar,text/vcard"></label>
      <progress id="st-import-bar" class="import-bar" value="0" max="1" hidden></progress>
      <div class="import-status">
        <p class="note" id="st-import-note"></p>
        <button type="button" id="st-import-cancel" class="ghost" hidden>Cancel</button>
      </div>
    </section>
    <section>
      <h2>Contacts</h2>
      <p><button id="st-dedup">Find duplicate contacts…</button></p>
      <p class="note">Scans each address book for cards that share an email, phone, or name, and lets you review and merge them.</p>
    </section>
    <section id="st-storage">
      <h2>Storage</h2>
      <div id="st-quota"></div>
      <details id="st-usage" class="st-usage">
        <summary>What is using space</summary>
        <div id="st-usage-body"></div>
      </details>
    </section>
    <section>
      <h2>Export</h2>
      <div id="st-export"></div>
    </section>
    <section>
      <h2>Notifications</h2>
      <label class="row"><input type="checkbox" id="st-push" ${pushSync.pushEnabled() ? 'checked' : ''} ${pushSync.pushSupported() ? '' : 'disabled'}>
        Instant updates (push)</label>
      <p class="note">${pushSync.pushSupported()
        ? 'Get changes within seconds via WebDAV-Push instead of waiting for the periodic refresh. Your browser will ask permission to show notifications.'
        : 'This browser cannot receive push (it needs a secure context — https, or localhost during development).'}</p>
    </section>
    <section>
      <h2>Delegation</h2>
      <p class="note">Let other people manage your calendars on your behalf. “Can edit” lets them add and change events; “read-only” lets them see them. To open a calendar shared with you this way, just sign in — it appears in your sidebar.</p>
      <div id="st-delegates" class="delegates">Loading…</div>
      <div class="delegate-add">
        <input id="st-del-email" type="email" placeholder="person@example.org" autocomplete="off">
        <select id="st-del-access">
          <option value="read">read-only</option>
          <option value="write">can edit</option>
        </select>
        <button id="st-del-add">Add delegate</button>
      </div>
      <p class="error" id="st-del-error" role="alert" aria-live="assertive"></p>
    </section>
    <section>
      <h2>Account</h2>
      <p>Signed in as <strong>${store.state.displayName || store.state.user}</strong>
        ${store.myEmail() && frag`(${store.myEmail()})`}</p>
      <p class="note">${p.staySignedIn
        ? 'You stay signed in on this device until you sign out.'
        : 'You are signed in for this browser session only.'}</p>
    </section>
  </div>`;
  main.append(el);

  // Only calendars that can hold new events/invitations — a read-only share or
  // a task/journal collection can't be the default target.
  const defSel = $('#st-defcal', el);
  for (const c of store.eventCalendars()) {
    defSel.append(html`<option value="${c.href}" ${c.href === p.defaultCal ? 'selected' : ''}>${c.displayName || c.name}</option>`);
  }

  // Time zone list: the browser's own IANA set when available, otherwise a
  // short curated fallback. First entry follows the device zone.
  const tzSel = $('#st-tz', el);
  const device = Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC';
  // Current UTC offset of the device zone, e.g. "UTC+02:00" — shown so the
  // label is transparent when the browser resolves the system zone to an
  // unexpected IANA name (a machine set to UTC/GMT resolves to Reykjavik).
  const offMin = -new Date().getTimezoneOffset();
  const off = `UTC${offMin < 0 ? '-' : '+'}${String(Math.floor(Math.abs(offMin) / 60)).padStart(2, '0')}:${String(Math.abs(offMin) % 60).padStart(2, '0')}`;
  let zones;
  try { zones = Intl.supportedValuesOf('timeZone'); }
  catch { zones = ['UTC', 'Europe/Zurich', 'Europe/London', 'America/New_York', 'America/Los_Angeles', 'Asia/Tokyo', device]; }
  tzSel.append(html`<option value="" ${!p.tz ? 'selected' : ''}>Device default — ${device.replace(/_/g, ' ')} (${off})</option>`);
  for (const z of [...new Set(zones)].sort()) {
    tzSel.append(html`<option value="${z}" ${p.tz === z ? 'selected' : ''}>${z.replace(/_/g, ' ')}</option>`);
  }

  $('#st-weekstart', el).addEventListener('change', ev => store.savePrefs({ weekStart: +ev.target.value }));
  $('#st-hour12', el).addEventListener('change', ev => store.savePrefs({ hour12: ev.target.value === '1' }));
  $('#st-defview', el).addEventListener('change', ev => store.savePrefs({ defaultView: ev.target.value }));
  $('#st-defdur', el).addEventListener('change', ev => store.savePrefs({ defaultDuration: +ev.target.value }));
  tzSel.addEventListener('change', ev => store.savePrefs({ tz: ev.target.value }));
  defSel.addEventListener('change', ev => store.savePrefs({ defaultCal: ev.target.value }));

  $('#st-push', el)?.addEventListener('change', async ev => {
    try {
      await pushSync.setPushEnabled(ev.target.checked);
      toast(ev.target.checked ? 'Instant updates on.' : 'Instant updates off.');
    } catch (e) {
      ev.target.checked = pushSync.pushEnabled();
      showError(e);
    }
  });

  $('#st-dedup', el).addEventListener('click', () => contactsDedupSweep());

  // Storage: the usage line comes from the quota the store already holds; the
  // per-collection scan costs a request per calendar and address book, so it
  // runs only when the disclosure is opened (and stays open, showing the last
  // result, across the re-renders a preference change causes).
  const usage = $('#st-usage', el);
  const scanIfIdle = () => {
    if (usage.open && store.state.storage.status === 'idle') store.scanStorage().catch(showError);
  };
  usage.open = store.state.storage.status !== 'idle';
  usage.addEventListener('toggle', scanIfIdle);
  updateStorage(el);
  // /cal/settings#storage (the "Manage storage" links) lands on the section
  // with a fresh scan running — someone sent here by a refused save must not
  // be shown figures from before it. The fragment is consumed so a later
  // re-render doesn't scroll the page back here.
  if (location.hash === '#storage') {
    router.replaceUrl(router.sectionPath('settings'));
    usage.open = true;
    if (store.state.storage.status === 'done') store.scanStorage().catch(showError);
    else scanIfIdle();
    $('#st-storage', el).scrollIntoView({ block: 'start' });
  }

  // Delegation: list who I've granted proxy access to, with add/remove.
  const ACCESS_LABEL = { write: 'can edit', read: 'read-only' };
  async function renderDelegates() {
    const box = $('#st-delegates', el);
    if (!box) return; // navigated away
    let d;
    try { d = await store.loadDelegates(); }
    catch { box.replaceChildren(html`<p class="note">Delegation isn’t available on this server.</p>`); return; }
    const rows = [];
    for (const access of ['write', 'read']) {
      for (const m of d[access]) {
        const row = html`<div class="sharee">
          <span>${m.name || m.email || m.href} <span class="type-tag">${ACCESS_LABEL[access]}</span></span>
          <button class="ghost" data-remove>Remove</button></div>`;
        const rm = $('[data-remove]', row);
        rm.addEventListener('click', busyWhile(rm, async () => {
          const who = m.name || m.email || 'this person';
          if (!await confirmDialog(`Remove ${who}'s access to your calendars?`,
            { confirmLabel: 'Remove', danger: true })) return;
          try { await store.revokeDelegate(access, m.href); renderDelegates(); }
          catch (e) { showError(e); }
        }));
        rows.push(row);
      }
    }
    box.replaceChildren(...(rows.length ? rows : [html`<p class="note">No one yet.</p>`]));
  }
  renderDelegates();

  const delAdd = $('#st-del-add', el);
  // Enable Add once the field is non-empty. Delegation resolves a principal by
  // bare username or email, so we can't require an @ here — the server tells us
  // if no such user exists.
  enableOnValid($('#st-del-email', el), delAdd, v => !!v.trim());
  delAdd.addEventListener('click', busyWhile(delAdd, async () => {
    const email = $('#st-del-email', el).value.trim();
    const access = $('#st-del-access', el).value;
    const err = $('#st-del-error', el);
    err.textContent = '';
    try {
      const who = await store.resolvePrincipal(email);
      if (!who) { err.textContent = `No calendar user found for ${email}.`; return; }
      await store.grantDelegate(access, who.href);
      $('#st-del-email', el).value = '';
      await renderDelegates();
      toast('Delegate added.');
    } catch (e) { showError(e); }
  }));

  updateExports(el);

  // Reflect any import that's already running/finished (e.g. started before we
  // navigated away and back), then wire the file picker and Cancel button.
  updateImportProgress(el);
  $('#st-import', el).addEventListener('change', async ev => {
    const file = ev.target.files[0];
    if (!file) return;
    ev.target.value = ''; // allow re-picking the same file after this run
    try {
      const job = await store.startImport(file);
      if (job.status === 'done' || job.status === 'cancelled') toast(`Imported ${job.added} item(s).`);
    } catch (e) {
      showError(e);
    }
  });
  $('#st-import-cancel', el).addEventListener('click', () => store.cancelImport());
  $('#st-import', el).disabled = store.importRunning();
}

// ---- storage ---------------------------------------------------------------

// quotaNodes renders the usage line, the bar and — from 80% on — what that
// means. Nothing at all when the server reports no quota; no bar when the
// account has no limit. The bar is decoration (aria-hidden): the line above it
// says the same thing in words.
function quotaNodes(quota) {
  const level = store.quotaLevel(quota);
  if (level === 'none') return [];
  const out = [html`<p class="st-quota-text">${store.quotaText(quota)}</p>`];
  const fraction = store.quotaFraction(quota);
  if (fraction != null) {
    out.push(html`<div class="st-meter ${level}" aria-hidden="true"><span style="width:${Math.round(fraction * 100)}%"></span></div>`);
  }
  if (level === 'warn') {
    out.push(html`<p class="dup-banner st-quota-note">You have used more than 80% of your storage. Once it is full, adding new items or making existing ones larger is refused. Removing large items frees space.</p>`);
  } else if (level === 'full') {
    out.push(html`<p class="detail-warn st-quota-note">${icon('warn', 15)} Your storage is full. You can still read everything, edit items as long as they don’t get larger, and delete. Adding new items, or making existing ones larger, is refused until you free space — removing large items frees the most.</p>`);
  }
  return out;
}

const KIND_LABEL = { calendar: 'Calendar', addressbook: 'Address book' };
const plural = (n, one, many) => `${n} ${n === 1 ? one : many}`;

// usageNodes renders the scan (store.state.storage): the per-collection
// breakdown as soon as the sizes are in, then the largest items once their
// titles have been read.
function usageNodes(st) {
  if (st.status === 'idle') return [];
  if (st.status === 'loading') {
    return [html`<p class="ct-loading"><span class="spinner" aria-hidden="true"></span>Measuring your calendars and address books…</p>`];
  }
  const out = [html`<h3>Calendars and address books</h3>`];
  if (!st.breakdown.length) out.push(html`<p class="note">Nothing to measure yet.</p>`);
  const list = html`<ul class="st-list"></ul>`;
  for (const row of st.breakdown) {
    // A collection that failed keeps its row and says so; the others still count.
    list.append(html`<li class="st-row">
      <span class="st-name">${row.name} <span class="type-tag">${KIND_LABEL[row.kind]}</span></span>
      ${row.error
        ? frag`<span class="st-err">Couldn’t be measured: ${row.error}</span>`
        : frag`<span class="st-count">${plural(row.count, 'item', 'items')}</span>
          <span class="st-size">${store.formatBytes(row.bytes)}</span>`}
    </li>`);
  }
  out.push(list);

  out.push(html`<h3>Largest items</h3>`);
  if (st.status === 'naming') {
    out.push(html`<p class="ct-loading"><span class="spinner" aria-hidden="true"></span>Reading the largest items…</p>`);
  } else if (!st.largest.length) {
    out.push(html`<p class="note">No items stored.</p>`);
  } else {
    const items = html`<ul class="st-list"></ul>`;
    for (const item of st.largest) items.append(largestRow(item));
    out.push(items);
  }
  const refresh = html`<p><button type="button" id="st-usage-refresh">Refresh</button></p>`;
  const btn = $('button', refresh);
  btn.disabled = st.status !== 'done';
  btn.addEventListener('click', () => store.scanStorage().catch(showError));
  out.push(refresh);
  return out;
}

const HINT_LABEL = { photo: 'photo', attachment: 'attachment' };

// largestRow is one of the largest objects: its title opens it in the editor
// it belongs to (event, task or contact — a group card or an object of another
// kind has none, so it is plain text), with its size and a delete action.
function largestRow(item) {
  const open = item.kind === 'event' ? () => openEventDialog(item.inst)
    : item.kind === 'task' ? () => taskDialog(item.task)
      : item.kind === 'contact' ? () => openContactEditor(item.href) : null;
  const label = frag`<span class="st-title">${item.title}</span><span class="st-in">${item.collName}</span>`;
  const row = html`<li class="st-row">
    ${open ? frag`<button type="button" class="st-item">${label}</button>` : frag`<span class="st-item">${label}</span>`}
    ${item.hint && frag`<span class="type-tag">${HINT_LABEL[item.hint]}</span>`}
    <span class="st-size">${store.formatBytes(item.size)}</span>
    <button type="button" class="st-del icon-btn" aria-label="Delete ${item.title}" title="Delete">${icon('x', 13)}</button>
  </li>`;
  if (open) $('button.st-item', row).addEventListener('click', open);
  const del = $('.st-del', row);
  del.addEventListener('click', busyWhile(del, async () => {
    const what = item.kind === 'event' && item.inst.recurring
      ? `Delete “${item.title}” and all of its occurrences?` : `Delete “${item.title}”?`;
    if (!await confirmDialog(`${what} This frees ${store.formatBytes(item.size)} and cannot be undone.`,
      { confirmLabel: 'Delete', danger: true })) return;
    try { await store.deleteStorageItem(item); toast('Deleted.'); }
    catch (e) { showError(e); }
  }));
  return row;
}

// updateStorage paints the Storage section from the store (state.quota and
// state.storage). Like updateImportProgress it targets the mounted panel in
// place, so a quota refresh or a scan step doesn't re-render all of Settings.
export function updateStorage(root = document) {
  const quotaBox = $('#st-quota', root);
  if (!quotaBox) return; // Settings not currently mounted
  quotaBox.replaceChildren(...quotaNodes(store.state.quota));
  $('#st-usage-body', root).replaceChildren(...usageNodes(store.state.storage));
}

// importStatusText renders the current job as a one-line status. The running
// line covers the pre-parse "Reading…" phase (total still 0) and the per-item
// progress; terminal states summarize what was written.
function importStatusText(job) {
  if (!job) return '';
  if (job.status === 'running') return job.total ? `Importing… ${job.done}/${job.total}` : 'Reading…';
  if (job.status === 'empty') return 'Nothing to import in that file.';
  if (job.status === 'error') return job.error || 'Import failed.';
  const verb = job.status === 'cancelled' ? 'Cancelled — imported' : 'Imported';
  const parts = [`${verb} ${job.added}`];
  if (job.updated) parts.push(`filled in ${job.updated} already present`);
  if (job.skipped) parts.push(`skipped ${job.skipped} already up to date`);
  if (job.present) parts.push(`skipped ${job.present} already in the calendar`);
  if (job.failed) parts.push(`${job.failed} failed`);
  return parts.join(', ') + '.';
}

// updateExports lists a download for every calendar and address book. It runs
// again in place when either list changes: the address books load in the
// background after sign-in, so Settings opened right away had none to offer.
//
// Buttons, not links to ?export: a link is followed without the session's
// credentials, so the server refused it and the browser showed its XML error.
export function updateExports(root = document) {
  const exp = $('#st-export', root);
  if (!exp) return; // Settings not currently mounted
  const items = [
    ...store.state.calendars.map(c => [c.href, `Download “${c.displayName || c.name}” as .ics`, `${c.name}.ics`]),
    ...store.state.books.map(b => [b.href, `Download “${b.displayName}” as .vcf`, 'contacts.vcf']),
  ];
  // The calendars are reloaded every 30 s poll: rebuilt each time, the list
  // would drop the keyboard focus and a running download's busy state.
  const key = JSON.stringify(items);
  if (exp.dataset.key === key) return;
  exp.dataset.key = key;
  exp.replaceChildren();
  for (const [href, label, filename] of items) {
    const row = html`<label><button type="button" class="link-btn">${label}</button></label>`;
    const btn = $('button', row);
    btn.addEventListener('click', busyWhile(btn, async () => {
      try { saveFile(await store.exportCollection(href), filename); }
      catch (e) { showError(e); }
    }));
    exp.append(row);
  }
}

// updateImportProgress paints the import section from store.state.importJob. It
// queries the live DOM (root defaults to the document) so it always targets the
// currently-mounted Settings panel — the store-held job is the source of truth,
// so leaving and returning to Settings re-attaches to a still-running import.
export function updateImportProgress(root = document) {
  const bar = $('#st-import-bar', root);
  if (!bar) return; // Settings not currently mounted
  const note = $('#st-import-note', root);
  const cancel = $('#st-import-cancel', root);
  const input = $('#st-import', root);
  const job = store.state.importJob;
  const running = job?.status === 'running';

  note.textContent = importStatusText(job);
  cancel.hidden = !running;
  input.disabled = running;
  if (running && job.total) { bar.max = job.total; bar.value = job.done; bar.hidden = false; }
  else if (running) { bar.removeAttribute('value'); bar.hidden = false; } // indeterminate while reading
  else bar.hidden = true;
}

// saveFile hands the browser an export's text as a file download.
function saveFile({ text, type }, filename) {
  const url = URL.createObjectURL(new Blob([text], { type }));
  const a = document.createElement('a');
  a.href = url;
  a.download = filename;
  document.body.append(a);
  a.click();
  a.remove();
  // Revoked a little later: some browsers start the download asynchronously.
  setTimeout(() => URL.revokeObjectURL(url), 10000);
}
