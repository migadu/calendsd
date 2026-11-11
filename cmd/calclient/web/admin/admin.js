// admin.js — the quota console (/admin/): look an account up, set and remove
// storage limits per user and per email domain, list the largest accounts.
// It talks to calclient's own /admin/api/ (cmd/calclient/admin.go); the web
// server in front has already asked for the operator's login.
//
// Everything shown comes from the database: account names, domains, numbers.
// It all goes through the escaping templates of /shared/dom.js.

import { $, html, frag } from '../shared/dom.js';

// ---- pure helpers (unit-tested) ---------------------------------------------

// formatBytes renders a size with one decimal in KB/MB/GB (1 KB = 1024 bytes),
// dropping a trailing ".0", as the calendar app does.
export function formatBytes(n) {
  let v = Math.max(0, Number(n) || 0) / 1024;
  let unit = 'KB';
  for (const next of ['MB', 'GB', 'TB']) {
    if (Math.round(v * 10) / 10 < 1024) break;
    v /= 1024;
    unit = next;
  }
  return `${(Math.round(v * 10) / 10).toString()} ${unit}`;
}

// limitText words a limit: "unlimited", or its size.
export function limitText(maxBytes) {
  return maxBytes > 0 ? formatBytes(maxBytes) : 'unlimited';
}

// usageLevel classifies an account report for the bar: 'unlimited', 'ok',
// 'warn' (80% and over) or 'full' (at or over the limit).
export function usageLevel(report) {
  if (report.unlimited || !(report.limitBytes > 0)) return 'unlimited';
  if (report.usedBytes >= report.limitBytes) return 'full';
  return report.usedBytes / report.limitBytes >= 0.8 ? 'warn' : 'ok';
}

// loginOf turns a principal URI back into the login an operator types.
export function loginOf(principal) {
  return String(principal ?? '').replace(/^principals\//, '');
}

// ---- requests ---------------------------------------------------------------

// api calls the console's API. A write names itself with the
// X-Calclient-Admin header and a JSON body: the server refuses a write that
// lacks them, which is what keeps another site from making this browser send
// one with the operator's login attached.
async function api(path, body) {
  const init = body === undefined
    ? { headers: { Accept: 'application/json' } }
    : {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'X-Calclient-Admin': '1', Accept: 'application/json' },
      body: JSON.stringify(body),
    };
  let res;
  try {
    res = await fetch(path, init);
  } catch {
    throw new Error('The server could not be reached.');
  }
  let data = null;
  try { data = await res.json(); } catch { /* not JSON: a proxy's error page */ }
  if (!res.ok) throw new Error(data?.error || `The request failed (${res.status}).`);
  return data ?? {};
}

function notify(message, isError = false) {
  const el = $('#notice');
  el.textContent = message;
  el.classList.toggle('error', isError);
  el.hidden = !message;
}

// run wraps an action started from a form or a button: the control is
// disabled while it runs, and a failure is shown instead of thrown. The
// notice of the action before is taken away, so that an old error does not
// stand next to a new success.
async function run(control, action) {
  if (control) control.disabled = true;
  notify('');
  try {
    await action();
  } catch (e) {
    notify(e.message, true);
  } finally {
    if (control) control.disabled = false;
  }
}

// ---- account ----------------------------------------------------------------

// sizeOf reads a size field. An empty one is refused here and by the server:
// "required" lets a lone space through, and nothing typed is never a size.
function sizeOf(input) {
  const size = input.value.trim();
  if (!size) throw new Error('Give a size: a byte count or a number with K, M or G; 0 means unlimited.');
  return size;
}

// changed says what a change did and reads again what it may have altered.
// The change is made by then: if reading again fails, that is said next to
// the outcome, not instead of it.
async function changed(message) {
  notify(message);
  try {
    await Promise.all([showOverrides(), refreshUser()]);
  } catch (e) {
    notify(`${message} Showing the new state failed: ${e.message}`, true);
  }
}

// removeOverride removes one override by its stored name and says what
// happened, also when someone else had removed it first.
async function removeOverride(scope, storedName, shownName) {
  const { removed } = await api('/admin/api/override', { scope, name: storedName, remove: true });
  await changed(removed ? `Override of ${shownName} removed.` : `${shownName} had no override any more.`);
}

// The account in the Account panel, and a count of the look-ups started: an
// answer that arrives after a later look-up was started is dropped, so the
// panel never shows another account than the one asked for last.
let shownLogin = '';
let lookups = 0;

async function showUser(name, isRefresh = false) {
  // A refresh after a change is not a new look-up: it must not make the
  // answer of a look-up the operator started meanwhile look stale.
  const mine = isRefresh ? lookups : ++lookups;
  const report = await api(`/admin/api/user?name=${encodeURIComponent(name)}`);
  if (mine !== lookups) return;
  // The handlers below act on this account, whatever is shown by the time
  // they run.
  const login = loginOf(report.principal);
  shownLogin = login;
  const level = usageLevel(report);
  const fraction = level === 'unlimited' ? 0 : Math.min(1, report.usedBytes / report.limitBytes);
  const overridden = report.limitSource === 'user override';
  const el = html`<div>
    <dl class="facts">
      <dt>Account</dt><dd>${login}</dd>
      <dt>Used</dt><dd>${formatBytes(report.usedBytes)} in ${report.objects} items
        (${report.calendars} calendars, ${report.addressBooks} address books)</dd>
      <dt>Limit</dt><dd>${report.unlimited ? 'unlimited' : formatBytes(report.limitBytes)}
        <span class="tag">${report.limitSource}</span></dd>
      ${level !== 'unlimited' && frag`<dt>Available</dt><dd>${formatBytes(report.availableBytes)}</dd>`}
    </dl>
    ${level !== 'unlimited' && frag`<div class="bar ${level}" role="img"
      aria-label="${formatBytes(report.usedBytes)} of ${formatBytes(report.limitBytes)} used"><span></span></div>`}
    <form class="row" id="user-limit-form">
      <label for="user-limit">${overridden ? 'Change the override' : 'Set an override'}</label>
      <input id="user-limit" class="limit-input" type="text" autocomplete="off" spellcheck="false" placeholder="100M" required>
      <button type="submit">Set</button>
      ${overridden && frag`<button type="button" class="danger" id="user-limit-remove">Remove override</button>`}
    </form>
    <p class="sub">A size is a byte count or a number with K, M or G; 0 means unlimited.</p>
  </div>`;
  // The width is set from script, not markup: the page's policy allows no
  // inline styles in HTML.
  const bar = $('.bar > span', el);
  if (bar) bar.style.width = `${(fraction * 100).toFixed(1)}%`;
  $('#user-limit-form', el).addEventListener('submit', ev => {
    ev.preventDefault();
    run(ev.submitter, async () => {
      const size = sizeOf($('#user-limit', el));
      const { maxBytes } = await api('/admin/api/override', { scope: 'user', name: login, size });
      await changed(`Limit of ${login} set to ${limitText(maxBytes)}.`);
    });
  });
  $('#user-limit-remove', el)?.addEventListener('click', ev => run(ev.currentTarget, async () => {
    await removeOverride('user', report.principal, login);
  }));
  $('#user-result').replaceChildren(el);
}

// refreshUser reads the shown account again after a change that may have
// moved its limit.
function refreshUser() {
  return shownLogin ? showUser(shownLogin, true) : Promise.resolve();
}

function lookUp(login) {
  $('#user-name').value = login;
  return showUser(login);
}

// ---- overrides --------------------------------------------------------------

// Like the look-ups: of two listings asked for, only the later is shown.
let listings = 0;

async function showOverrides() {
  const mine = ++listings;
  const { overrides = [], defaultBytes = 0 } = await api('/admin/api/overrides');
  if (mine !== listings) return;
  $('#default-line').textContent = `Default limit: ${limitText(defaultBytes)} per account. `
    + 'An account override beats its domain\'s, which beats the default.';
  const box = $('#overrides');
  if (!overrides.length) {
    box.replaceChildren(html`<p class="empty">No overrides: every account has the default limit.</p>`);
    return;
  }
  const table = html`<table>
    <thead><tr><th>For</th><th>Name</th><th class="num">Limit</th><th>Changed</th><th></th></tr></thead>
    <tbody></tbody></table>`;
  const body = $('tbody', table);
  for (const o of overrides) {
    const isUser = o.scope === 'user';
    const name = isUser ? loginOf(o.name) : o.name;
    const row = html`<tr>
      <td><span class="tag">${isUser ? 'account' : 'domain'}</span></td>
      <td>${isUser ? frag`<button type="button" class="name-link">${name}</button>` : name}</td>
      <td class="num">${limitText(o.maxBytes)}</td>
      <td>${String(o.updatedAt ?? '').slice(0, 10)}</td>
      <td class="act"><button type="button" class="danger" data-act="remove">Remove</button></td>
    </tr>`;
    $('.name-link', row)?.addEventListener('click', ev => run(ev.currentTarget, () => lookUp(name)));
    $('[data-act="remove"]', row).addEventListener('click', ev => run(ev.currentTarget, async () => {
      // By the stored name, so that any row can be removed.
      await removeOverride(o.scope, o.name, name);
    }));
    body.append(row);
  }
  box.replaceChildren(table);
}

// ---- largest accounts ---------------------------------------------------------

async function showTop(n) {
  const { users = [] } = await api(`/admin/api/top?n=${encodeURIComponent(n)}`);
  const box = $('#top');
  if (!users.length) {
    box.replaceChildren(html`<p class="empty">Nothing is stored yet.</p>`);
    return;
  }
  const table = html`<table>
    <thead><tr><th>Account</th><th class="num">Items</th><th class="num">Used</th></tr></thead>
    <tbody></tbody></table>`;
  const body = $('tbody', table);
  for (const u of users) {
    const name = loginOf(u.principal);
    const row = html`<tr>
      <td><button type="button" class="name-link">${name}</button></td>
      <td class="num">${u.objects}</td>
      <td class="num">${formatBytes(u.bytes)}</td>
    </tr>`;
    $('.name-link', row).addEventListener('click', ev => run(ev.currentTarget, () => lookUp(name)));
    body.append(row);
  }
  box.replaceChildren(table);
}

// ---- wiring -----------------------------------------------------------------

function start() {
  $('#user-form').addEventListener('submit', ev => {
    ev.preventDefault();
    run(ev.submitter, () => showUser($('#user-name').value.trim()));
  });
  $('#domain-form').addEventListener('submit', ev => {
    ev.preventDefault();
    run(ev.submitter, async () => {
      const name = $('#domain-name').value.trim().toLowerCase();
      const size = sizeOf($('#domain-size'));
      const { maxBytes } = await api('/admin/api/override', { scope: 'domain', name, size });
      $('#domain-form').reset();
      await changed(`Limit for every account of ${name} set to ${limitText(maxBytes)}.`);
    });
  });
  $('#top-form').addEventListener('submit', ev => {
    ev.preventDefault();
    run(ev.submitter, () => showTop($('#top-n').value));
  });
  run(null, showOverrides);
}

// Imported by the unit tests under node, where there is no page to wire up.
if (typeof document !== 'undefined') start();
