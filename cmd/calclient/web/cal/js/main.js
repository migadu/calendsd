// main.js — calweb boot: login flow, top bar, sidebar, view routing. The
// app-level helpers (toast, formatting) live in ./ui.js and the DOM
// construction helpers in /shared/dom.js.

import * as store from '/shared/store.js';
import { $, html, frag } from '/shared/dom.js';
import { icon } from '/shared/icons.js';
import { toast, showError, enableOnValid, busyWhile } from './ui.js';
import { confirmDialog, openOverlay, submitOnEnter } from '/shared/dialogs.js';
import { renderGrid, gridNav, setGridView, applyCalendarRoute, currentCalendarRoute, onCursorChange } from './grid.js';
import { openEventDialog } from './event-dialog.js';
import { openEventDetail } from './event-detail.js';
import * as router from './router.js';
import { renderInvites, toggleInvites } from './invites.js';
import { renderTasks } from './tasks.js';
import { renderContacts, updateContactsBanner } from './contacts.js';
import { renderSettings, updateImportProgress, updateStorage, updateExports } from './settings.js';
import * as pushSync from './push-sync.js';
import { createMiniMonth, wireTitlePopover } from './mini-month.js';
import { newCollectionDialog } from './new-collection.js';

// ---- routing -------------------------------------------------------------
//
// The URL is the source of truth (see router.js): a section path picks the
// chrome, /cal/calendar/… feeds the grid its view+date+filter, and /cal/event/…
// mounts a detail or editor overlay over the calendar. route() runs for every
// navigation (link click, popstate, or programmatic router.navigate).

let currentView = 'calendar';   // the section behind any overlay
let eventOverlay = null;        // the mounted event overlay element, if any
let overlayKey = null;          // identifies which event route it represents

function route(r = router.parseRoute()) {
  // Bus events (prefs/calendars) can fire during login, before the chrome is up.
  if ($('#topbar').hidden) return;
  if (r.name === 'event') { routeEvent(r); return; }

  closeEventOverlay();
  setSection(r.name);
  if (r.name === 'calendar') {
    applyCalendarRoute({ view: r.view, date: r.date, q: r.q });
    // Canonicalize when the path is bare (/cal, /cal/calendar) or the shown view
    // differs from what the URL asked — e.g. a narrow screen coerced week→day —
    // so the address bar stays shareable and matches the grid (replace only, no
    // re-render). A ?cal= target and ?invites=1 stay, so a reload or a sign-in
    // as another account retries them.
    const cur = currentCalendarRoute();
    if (!r.view || cur.view !== r.view) {
      router.replaceUrl(router.calendarPath({ ...cur, cal: r.cal, invites: r.invites }));
    }
    setCalTarget(r.cal);
    // A cross-domain invitation email links here: the invitation is in the
    // panel, and its calendar is not in the list until it is accepted.
    if (r.invites) toggleInvites(true);
  } else {
    render();
    // The two sections that show storage figures re-read the quota on entry
    // (one Depth:0 PROPFIND; 'quota' repaints only if the numbers moved).
    if (r.name === 'contacts' || r.name === 'settings') store.loadQuota();
  }
}

// ---- ?cal= target (share-invite email links) ------------------------------
//
// /cal/calendar?cal=<uri> names one of my calendars by its segment in my home.
// Once per navigation (route() re-arms it; bus-driven re-renders don't), after
// the calendar list has loaded: make sure it is shown, scroll it into view and
// flash it — then, once the share notifications have loaded, open the
// invitations panel if a share is still waiting for an answer, so Decline is
// one click away. An unknown target says so without naming anyone.

let calTarget = null;   // { cal, focused } while a target is pending

function setCalTarget(cal) {
  calTarget = cal ? { cal, focused: false } : null;
  applyCalTarget();
}

function applyCalTarget() {
  const t = calTarget;
  if (!t || $('#topbar').hidden || !store.state.calendarsLoaded) return;
  if (!t.focused) {
    t.focused = true;
    const cal = store.state.calendars.find(c =>
      !c.delegatedFrom && c.name === t.cal && c.href.startsWith(store.state.calHome));
    if (!cal) {
      calTarget = null;
      toast('This calendar isn\u2019t available to this account. It may have been removed, ' +
        'or you may need to sign in with another account.');
      return;
    }
    if (store.state.hidden.has(cal.href)) store.setCalendarHidden(cal.href, false);
    renderSidebar();
    const li = [...document.querySelectorAll('#cal-list li')].find(x => x.dataset.href === cal.href);
    if (li) {
      li.scrollIntoView({ block: 'nearest' });
      li.classList.add('flash-change');
      li.addEventListener('animationend', () => li.classList.remove('flash-change'), { once: true });
    }
  }
  if (!store.state.shareNotificationsLoaded) return;   // the 'sharenotifs' event re-enters
  calTarget = null;
  if (store.state.shareNotifications.some(n => n.status === 'noresponse')) toggleInvites(true);
}

// setSection switches the top-level chrome. The CSS keys off body.dataset.view
// to hide the calendar sidebar and date/view controls on non-calendar sections.
function setSection(name) {
  currentView = name;
  document.body.dataset.view = name;
  for (const a of document.querySelectorAll('#mainnav a')) {
    a.classList.toggle('active', a.dataset.nav === name);
  }
  closeMenus();
}

// routeEvent draws the calendar behind, then mounts the detail or editor overlay
// for the event the URL names. Closing the overlay navigates back to the
// calendar path, which re-enters route() as a section route and removes it.
async function routeEvent(r) {
  setSection('calendar');
  render();   // calendar behind the overlay (also kicks a range load on cold open)
  const kkey = `${r.uid}|${r.edit ? 'edit' : 'view'}|${r.occ || ''}`;
  if (overlayKey === kkey && eventOverlay && document.body.contains(eventOverlay)) return;
  closeEventOverlay();
  overlayKey = kkey;
  const back = () => router.navigate(router.calendarPath(currentCalendarRoute()), { replace: true });
  let inst;
  try { inst = await store.resolveEvent(r.uid, r.occ); }
  catch (e) { showError(e); overlayKey = null; back(); return; }
  if (overlayKey !== kkey) return;   // a newer navigation superseded this one
  if (!inst) { toast('That event could no longer be found.'); overlayKey = null; back(); return; }
  const overlay = r.edit ? await openEventDialog(inst, null, null, back) : openEventDetail(inst, back);
  // openEventDialog awaits the stored object; a navigation during that load may
  // have superseded us (openOverlay already mounted the element). Don't adopt an
  // overlay for a route that's no longer current — tear the stray one down.
  if (overlayKey !== kkey) { if (overlay) overlay.remove(); return; }
  eventOverlay = overlay;
  if (!eventOverlay) { overlayKey = null; back(); }   // editor bailed (e.g. load failed)
}

function closeEventOverlay() {
  if (eventOverlay) {
    eventOverlay.remove();
    // Return focus to whatever opened the overlay (see openOverlay) — a
    // direct remove() skips the close() path the router normally takes.
    eventOverlay._restoreFocus?.();
    eventOverlay = null;
  }
  overlayKey = null;
}

// closeMenus collapses the transient top-bar affordances (identity dropdown
// and the narrow-screen calendar drawer) — called on navigation and Escape.
function closeMenus() {
  document.body.classList.remove('sidebar-open');
  $('#menu-toggle').setAttribute('aria-expanded', 'false');
  $('#user-pop').hidden = true;
  $('#user-btn').setAttribute('aria-expanded', 'false');
}


export function render() {
  // Don't render (and don't let the grid kick off a range fetch) until the
  // app chrome is actually shown — bus events like 'prefs' can fire during
  // login, before calendars have loaded.
  if ($('#topbar').hidden) return;
  const main = $('#content');
  if (currentView === 'calendar') renderGrid(main);
  else if (currentView === 'tasks') renderTasks(main);
  else if (currentView === 'contacts') renderContacts(main);
  else renderSettings(main);
}

// ---- session UI ----------------------------------------------------------

function showApp(loggedIn) {
  $('#login').hidden = loggedIn;
  $('#topbar').hidden = !loggedIn;
  $('#layout').hidden = !loggedIn;
  if (loggedIn) {
    const who = store.state.displayName || store.state.user || '';
    $('#whoami').textContent = who;
    $('#user-avatar').textContent = (who.trim()[0] || '?').toUpperCase();
    route();
  }
}

$('#login-form').addEventListener('submit', async e => {
  e.preventDefault();
  $('#login-error').textContent = '';
  const btn = $('#login-form button');
  btn.disabled = true;
  try {
    await store.login($('#login-user').value.trim(), $('#login-pass').value, $('#login-stay').checked);
    showApp(true);
  } catch (err) {
    $('#login-error').textContent = err.message || 'Sign-in failed.';
  } finally {
    btn.disabled = false;
  }
});

$('#signout').addEventListener('click', () => {
  store.logout();
  showApp(false);
  // Start over from a fresh page: the store kept the previous user's
  // calendars, delegations and invitations in memory, and whoever signed in
  // next in the tab saw them until a reload (review-2026-12 W11).
  location.reload();
});

// ---- top bar / sidebar wiring -------------------------------------------

router.onRoute(route);
router.interceptLinks();

// The sidebar mini-month follows the grid's cursor; the title doubles as a
// date-picker trigger (its popover carries a second mini-month — the only
// jump-to-date affordance on narrow screens, where the sidebar is hidden).
const miniMonth = createMiniMonth();
$('#mini-month').append(miniMonth.el);
miniMonth.refresh();
onCursorChange(() => miniMonth.refresh());
store.bus.addEventListener('prefs', () => miniMonth.refresh());
wireTitlePopover();

$('#nav-today').addEventListener('click', () => gridNav(0));
$('#nav-prev').addEventListener('click', () => gridNav(-1));
$('#nav-next').addEventListener('click', () => gridNav(1));
for (const b of document.querySelectorAll('#view-seg button')) {
  b.addEventListener('click', () => setGridView(b.dataset.view));
}
// Narrow screens swap the segmented control for a select (see cal.css).
$('#view-select').addEventListener('change', ev => setGridView(ev.target.value));
$('#bell').addEventListener('click', () => toggleInvites());
$('#invites-close').addEventListener('click', () => toggleInvites(false));
$('#new-event').addEventListener('click', () => { closeMenus(); openEventDialog(null); });

// Identity dropdown (name → Settings / Sign out) in the top-right.
$('#user-btn').addEventListener('click', e => {
  e.stopPropagation();
  const pop = $('#user-pop');
  pop.hidden = !pop.hidden;
  $('#user-btn').setAttribute('aria-expanded', String(!pop.hidden));
});
$('#user-pop').addEventListener('click', () => { $('#user-pop').hidden = true; });
document.addEventListener('click', e => {
  if (!$('#usermenu').contains(e.target)) {
    $('#user-pop').hidden = true;
    $('#user-btn').setAttribute('aria-expanded', 'false');
  }
});

// Narrow-screen calendar drawer: the hamburger and a full-screen scrim.
$('#menu-toggle').addEventListener('click', () => {
  const open = document.body.classList.toggle('sidebar-open');
  $('#menu-toggle').setAttribute('aria-expanded', String(open));
});
$('#scrim').addEventListener('click', closeMenus);

$('#new-calendar').addEventListener('click', async () => {
  closeMenus();
  const r = await newCollectionDialog({ title: 'New calendar' });
  if (!r?.name) return;
  try {
    await store.createCalendar(r.name.toLowerCase().replace(/[^a-z0-9-]+/g, '-'), r.name, r.color);
    toast(`Calendar “${r.name}” created.`);
  } catch (e) { showError(e); }
});

function renderSidebar() {
  const ul = $('#cal-list');
  ul.innerHTML = '';
  // Wire drag-reordering once (the <ul> persists across re-renders): while a
  // calendar is dragged, slot it before whichever row the pointer is over.
  if (!ul.__dndWired) {
    ul.__dndWired = true;
    ul.addEventListener('dragover', ev => {
      const dragging = ul.querySelector('li.dragging');
      if (!dragging) return;
      ev.preventDefault();
      const after = [...ul.querySelectorAll('li:not(.dragging)')]
        .find(li => ev.clientY < li.getBoundingClientRect().top + li.offsetHeight / 2);
      if (after) ul.insertBefore(dragging, after);
      else ul.append(dragging);
    });
  }
  // calweb is an events app; a task/journal-only collection has nothing to show
  // here, so keep it out of the calendar list entirely.
  for (const cal of store.state.calendars.filter(c => c.supportsEvents)) {
    const li = html`<li data-href="${cal.href}">
      <label><input type="checkbox" class="dot" style="--c:${store.calColor(cal.href)};--c-ink:${store.calInk(cal.href)}" ${store.state.hidden.has(cal.href) ? '' : 'checked'}>
        <span class="name" title="${cal.displayName || cal.name}">${cal.displayName || cal.name}</span>
        ${cal.delegatedFrom && frag`<span class="type-tag" title="Delegated by ${cal.delegatedFrom}">${cal.delegatedFrom}</span>`}
        ${cal.readOnly && frag`<span class="ro-badge" title="Shared with you (read-only)">${icon('lock', 12)}</span>`}</label>
      ${!cal.delegatedFrom && frag`<button class="gear" title="${cal.readOnly ? 'Shared calendar' : 'Calendar settings'}">${icon('gear', 14)}</button>`}
    </li>`;
    $('input', li).addEventListener('change', ev => {
      store.setCalendarHidden(cal.href, !ev.target.checked);
    });
    // Drag to reorder my own calendars (calendar-order); delegated ones aren't
    // draggable (I can't set properties on someone else's calendar).
    if (!cal.delegatedFrom) {
      li.draggable = true;
      li.addEventListener('dragstart', () => li.classList.add('dragging'));
      li.addEventListener('dragend', async () => {
        li.classList.remove('dragging');
        const order = [...ul.children].map(x => x.dataset.href);
        try { await store.reorderCalendars(order); } catch (e) { showError(e); }
      });
    }
    // A delegated calendar has no settings gear — you can't manage someone
    // else's calendar's properties.
    $('.gear', li)?.addEventListener('click', () => calendarMenu(cal));
    ul.append(li);
  }
}

function calendarMenu(cal) {
  closeMenus();
  const ro = cal.readOnly;
  const dialog = html`<div class="overlay"><div class="dialog" role="dialog" aria-modal="true">
    <h2>${cal.displayName || cal.name}</h2>
    ${ro && frag`<p class="note">${icon('lock', 14)} This calendar is shared with you, read-only. You can hide it or remove it from your list, but not edit its events or settings.</p>`}
    <div class="grid">
      <label>Name<input id="cm-name" value="${cal.displayName || cal.name}" ${ro ? 'disabled' : ''}></label>
      <label>Color<input id="cm-color" type="color" value="${store.calColor(cal.href)}" ${ro ? 'disabled' : ''}></label>
      <label class="full">Description<textarea id="cm-desc" rows="2" placeholder="What this calendar is for (optional)" ${ro ? 'disabled' : ''}>${cal.description ?? ''}</textarea></label>
    </div>
    ${!ro && frag`<label class="row cm-private"><input type="checkbox" id="cm-private" ${cal.private ? 'checked' : ''}> Private</label>
      <p class="hint cm-private-hint">Hides this calendar's busy times from other people's free/busy and scheduling.</p>`}
    ${!ro && frag`<section class="share">
      <h3>Shared with</h3>
      <div id="cm-sharees" class="sharee-list"><p class="note">Loading…</p></div>
      <p class="note">Invite someone by email. They'll see the calendar in their own list and get an invitation to accept.
        People in other domains get an invitation and see the calendar once they accept. They need an account on this server.</p>
      <div class="share-row">
        <input id="cm-share-email" type="email" placeholder="person@example.org" autocomplete="off">
        <label class="row"><input type="checkbox" id="cm-share-rw"> Can edit</label>
      </div>
      <div class="share-actions">
        <button class="primary" id="cm-share">Share</button>
      </div>
    </section>`}
    <div class="actions">
      <button class="danger" id="cm-delete">${ro ? 'Remove from my calendars' : 'Delete calendar…'}</button>
      <button id="cm-cancel">${ro ? 'Close' : 'Cancel'}</button>
      ${!ro && frag`<button class="primary" id="cm-save">Save</button>`}
    </div>
  </div></div>`;
  const close = () => dialog.remove();
  openOverlay(dialog, close);
  // Enter saves — except in the share-email field, whose Enter runs the Share
  // action it sits next to (a read-only share has no Save; Enter does nothing).
  const saveBtn = $('#cm-save', dialog);
  if (saveBtn) submitOnEnter(dialog, saveBtn, t => t.id === 'cm-share-email');
  $('#cm-share-email', dialog)?.addEventListener('keydown', ev => {
    if (ev.key === 'Enter') { ev.preventDefault(); $('#cm-share', dialog).click(); }
  });
  $('#cm-cancel', dialog).addEventListener('click', close);
  saveBtn?.addEventListener('click', busyWhile(saveBtn, async () => {
    try {
      await store.updateCalendar(cal.href, {
        displayName: $('#cm-name', dialog).value,
        color: $('#cm-color', dialog).value,
        private: $('#cm-private', dialog).checked,
        description: $('#cm-desc', dialog).value,
      });
      close();
    } catch (e) { showError(e); }
  }));

  // Sharing (owned calendars only): the live roster plus an invite form.
  const shareEmail = () => $('#cm-share-email', dialog).value.trim();
  async function refreshSharees() {
    const box = $('#cm-sharees', dialog);
    if (!box) return;
    try {
      const sharees = await store.loadSharees(cal.href);
      box.innerHTML = '';
      if (!sharees.length) { box.append(html`<p class="note">Not shared with anyone yet.</p>`); return sharees; }
      for (const s of sharees) {
        const detail = (s.readWrite ? 'can edit' : 'read-only') +
          (s.status === 'pending' ? ' · invited' : s.status === 'declined' ? ' · declined' : '');
        const row = html`<div class="sharee">
          <span class="who">${s.commonName || s.email}</span>
          <span class="lvl">${detail}</span>
          <button class="ghost" data-remove aria-label="Remove ${s.email}">Remove</button>
        </div>`;
        $('[data-remove]', row).addEventListener('click', async ev => {
          if (!await confirmDialog(`Stop sharing “${cal.displayName || cal.name}” with ${s.email}? They lose access immediately.`,
            { confirmLabel: 'Remove', danger: true })) return;
          ev.target.disabled = true;
          ev.target.classList.add('is-busy');
          try { await store.unshareCalendar(cal.href, s.email); toast(`Removed ${s.email}.`); await refreshSharees(); }
          catch (e) { showError(e); ev.target.disabled = false; ev.target.classList.remove('is-busy'); }
        });
        box.append(row);
      }
      return sharees;
    } catch {
      box.innerHTML = '';
      box.append(html`<p class="note">Couldn’t load the sharing list.</p>`);
    }
  }
  const shareBtn = $('#cm-share', dialog);
  const shareInput = $('#cm-share-email', dialog);
  if (shareBtn && shareInput) {
    // The button only lights up once the field holds a plausible address, so an
    // empty or half-typed value can't be submitted (and Enter no-ops too).
    enableOnValid(shareInput, shareBtn, v => /.+@.+/.test(v.trim()));
    shareBtn.addEventListener('click', busyWhile(shareBtn, async () => {
      const email = shareEmail();
      try {
        await store.shareCalendar(cal.href, { email, readWrite: $('#cm-share-rw', dialog).checked });
        // Inside the owner's domain the server answers 200 even for an address
        // it won't share with (no account, or an alias rather than the primary
        // address) and just leaves it off the roster, so the roster is the
        // only way to tell whether the share took. An address of another
        // domain is always added, as an invitation awaiting an answer; the
        // roster cannot say whether it reaches anyone, and must not.
        const sharees = await refreshSharees();
        const added = sharees?.find(s => s.email.toLowerCase() === email.toLowerCase());
        if (sharees && !added) {
          toast(`${email} wasn’t added. In your own domain you can only share with people who have an account, using their primary address.`, true);
          return;
        }
        toast(added?.status === 'pending'
          ? `Invited ${email}. They’ll see the calendar once they accept.`
          : `Shared with ${email}.`);
        shareInput.value = '';
        $('#cm-share-rw', dialog).checked = false;
      } catch (e) { showError(e); }
    }));
  }
  if (!ro) refreshSharees();

  $('#cm-delete', dialog).addEventListener('click', async () => {
    const name = cal.displayName || cal.name;
    const ok = ro
      ? await confirmDialog(`Remove “${name}” from your calendars? The owner keeps it; you can be re-invited later.`,
        { confirmLabel: 'Remove', danger: true })
      : await confirmDialog(`Delete “${name}” and all its events? This cannot be undone.`,
        { confirmLabel: 'Delete', danger: true });
    if (!ok) return;
    try { await store.deleteCalendar(cal.href); close(); } catch (e) { showError(e); }
  });
  (ro ? $('#cm-cancel', dialog) : $('#cm-name', dialog)).focus();
}

// ---- store subscriptions -------------------------------------------------

store.bus.addEventListener('calendars', renderSidebar);
// WebDAV-Push: refresh instantly on an incoming push, and keep the browser's
// subscriptions in step with the user's calendars (a no-op unless enabled).
pushSync.wirePushRefresh();
store.bus.addEventListener('calendars', () => pushSync.syncSubscriptions());
store.bus.addEventListener('events', () => { if (currentView === 'calendar') render(); });
store.bus.addEventListener('tasks', () => { if (currentView === 'tasks') render(); });
// The tasks view re-renders on calendar refreshes too: renderTasks calls the
// ctag-guarded loadTasks, so the 30 s poll picks up remote task changes.
store.bus.addEventListener('calendars', () => { if (currentView === 'tasks') render(); });
store.bus.addEventListener('contacts', () => {
  if (currentView === 'contacts') render();
  else if (currentView === 'settings') updateExports();
});
// The export list updates in place, like the import progress below.
store.bus.addEventListener('calendars', () => { if (currentView === 'settings') updateExports(); });
// Import runs in the store, so its progress bar survives view switches: update
// the Settings panel in place (a no-op when it isn't mounted) rather than
// re-rendering, so the file input and focus are left alone.
store.bus.addEventListener('import', () => { if (currentView === 'settings') updateImportProgress(); });
// Storage figures update in place for the same reason: a repaint of the whole
// contacts view would drop the search field's focus, and of Settings its
// scroll position.
store.bus.addEventListener('quota', () => {
  if (currentView === 'contacts') updateContactsBanner();
  else if (currentView === 'settings') updateStorage();
});
store.bus.addEventListener('storage', () => { if (currentView === 'settings') updateStorage(); });
// The bell counts scheduling invitations plus still-unanswered calendar shares.
function updateBell() {
  // Only actionable schedule items count: REQUESTs awaiting a reply and CANCELs
  // awaiting removal. REPLY/other cards are dismiss-only notifications and would
  // otherwise inflate the badge with nothing to act on.
  const pending = store.state.invites
    .filter(i => i.method === 'REQUEST' || i.method === 'CANCEL').length;
  const n = pending +
    store.state.shareNotifications.filter(s => s.status === 'noresponse').length;
  const badge = $('#bell-badge');
  badge.hidden = n === 0;
  badge.textContent = n > 9 ? '9+' : n;
  renderInvites();
}
store.bus.addEventListener('invites', updateBell);
store.bus.addEventListener('sharenotifs', updateBell);
store.bus.addEventListener('sharenotifs', applyCalTarget);
// The open panel derives conflict lines and its empty-state pointer from the
// instance cache — refresh it when that cache changes.
store.bus.addEventListener('events', () => {
  if (!$('#invites-panel').hidden) renderInvites();
});
store.bus.addEventListener('prefs', render);

document.addEventListener('keydown', e => {
  if (e.key === 'Escape') {
    const overlays = document.querySelectorAll('#dialog-host .overlay');
    if (overlays.length) {
      // Close the topmost dialog via its registered handler (see openOverlay)
      // so promise-based dialogs resolve; fall back to removal for overlays
      // opened without one.
      const top = overlays[overlays.length - 1];
      if (typeof top.close === 'function') top.close(); else top.remove();
    }
    else if (!$('#user-pop').hidden || document.body.classList.contains('sidebar-open')) closeMenus();
    else toggleInvites(false);
  }
});

// ---- keyboard shortcuts --------------------------------------------------
// Single-letter shortcuts (Google-calendar style): views, navigation, create,
// search, help. Skipped while typing, while a modal dialog is open (Escape is
// theirs), and before login. '?' opens the cheat sheet.
function focusSearch() {
  if (currentView === 'contacts') { $('#ct-search')?.focus(); return; }
  if (currentView === 'calendar' && currentCalendarRoute().view === 'agenda') {
    $('#agenda-q')?.focus();
    return;
  }
  setGridView('agenda');   // render is synchronous; the input exists now
  $('#agenda-q')?.focus();
}

function shortcutsDialog() {
  const row = (k, what) => frag`<div class="sc-row"><kbd>${k}</kbd><span>${what}</span></div>`;
  const dlg = html`<div class="overlay"><div class="dialog" role="dialog" aria-modal="true" aria-label="Keyboard shortcuts">
    <button class="dialog-close icon-btn" id="sc-x" aria-label="Close">${icon('x', 16)}</button>
    <h2>Keyboard shortcuts</h2>
    <div class="sc-list">
      ${row('t', 'Today')}
      ${row('d / w / m / a', 'Day, Week, Month, Agenda view')}
      ${row('← / →', 'Previous or next period')}
      ${row('c', 'New event')}
      ${row('/', 'Search events (or contacts)')}
      ${row('Esc', 'Close dialogs and panels')}
      ${row('?', 'This list')}
    </div>
  </div></div>`;
  openOverlay(dlg, () => dlg.remove());
  $('#sc-x', dlg).addEventListener('click', () => dlg.remove());
}

document.addEventListener('keydown', e => {
  if ($('#topbar').hidden) return;
  if (e.metaKey || e.ctrlKey || e.altKey) return;
  const t = e.target;
  if (t?.closest?.('input, textarea, select, [contenteditable]')) return;
  if (document.querySelector('#dialog-host .overlay')) return;
  switch (e.key) {
    case 't': gridNav(0); break;
    case 'd': setGridView('day'); break;
    case 'w': setGridView('week'); break;
    case 'm': setGridView('month'); break;
    case 'a': setGridView('agenda'); break;
    case 'ArrowLeft': gridNav(-1); break;
    case 'ArrowRight': gridNav(1); break;
    case 'c': if (currentView === 'calendar') openEventDialog(null); break;
    case '/': e.preventDefault(); focusSearch(); break;
    case '?': shortcutsDialog(); break;
  }
});

// ---- boot ----------------------------------------------------------------

(async () => {
  // Show the login screen up front so a slow or failing restore can never
  // leave a blank page; hide it only once restore confirms a live session.
  showApp(false);
  try {
    if (await store.restore()) showApp(true);
  } catch (e) {
    console.error('restore failed', e);
    store.logout();
    showApp(false);
  }
})();
