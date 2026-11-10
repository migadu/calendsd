// core.js — the store's shared foundation: the mutable state tree, the
// event bus views subscribe to, persisted preferences, and DAV error
// mapping. Every other store module builds on this one; it imports nothing
// itself, so it can never be part of an import cycle.

export const state = {
  user: '', principal: '', displayName: '',
  calHome: '', abHome: '', inbox: '', outbox: '', addresses: [],
  calendars: [],           // {href,name,displayName,color,ctag,description}
  calendarsLoaded: false,  // first calendar-list fetch finished (drives the grid's loading state)
  hidden: new Set(),       // calendar hrefs toggled off in the sidebar
  range: null,             // {start: Date, end: Date} currently loaded
  instances: new Map(),    // calHref -> [instance]
  tasks: new Map(),        // calHref -> [task] (task lists, see store/tasks.js)
  invites: [],             // parsed inbox items
  invitesLoaded: false,    // first inbox fetch finished (drives the panel's loading state)
  shareNotifications: [],  // parsed calendar-share invitations (cs:notification)
  shareNotificationsLoaded: false, // first notification fetch finished (see main.js applyCalTarget)
  books: [], contacts: [], groups: [], // carddav (groups = X-ADDRESSBOOKSERVER-KIND:group cards)
  contactsLoaded: false,   // first contacts pass finished (drives the view's loading spinner)
  importJob: null,         // in-flight/last file import; survives view switches (see store/import.js)
  quota: null,             // {used, available, limit} or null when the server reports none (see store/quota.js)
  storage: { status: 'idle' }, // the Settings storage scan (see store/storage.js)
  prefs: loadPrefs(),
};

export const bus = new EventTarget();
export const emit = type => bus.dispatchEvent(new Event(type));

// ---- preferences ---------------------------------------------------------

function loadPrefs() {
  // tz: IANA name for display, '' = the device's own time zone.
  const defaults = { weekStart: 1, hour12: false, tz: '', defaultCal: '', staySignedIn: false,
    defaultView: 'month', defaultDuration: 60 };
  try {
    return { ...defaults, ...JSON.parse(localStorage.getItem('calweb.prefs') || '{}') };
  } catch { return { ...defaults }; }
}
export function savePrefs(patch) {
  Object.assign(state.prefs, patch);
  localStorage.setItem('calweb.prefs', JSON.stringify(state.prefs));
  emit('prefs');
}

// ---- errors --------------------------------------------------------------

export class DavError extends Error {
  constructor(res, fallback) {
    const quota = quotaProblem(res);
    super(QUOTA_MESSAGES[quota] || friendly(res.status, fallback));
    this.status = res.status;
    this.conflict = res.status === 412 || res.status === 409;
    // 'full' | 'too-large' | '' — lets showError add the link to the Storage
    // settings, and the importer stop instead of failing item after item.
    this.quota = quota;
    this.detail = res.text?.slice(0, 500) ?? '';
    // The friendly message hides the exchange; log it so a report like
    // "changed elsewhere" can be traced to the concrete request (method,
    // path, status, the If-Match sent) from the browser console.
    const cond = res.reqHeaders?.['If-Match'] ? ` if-match=${res.reqHeaders['If-Match']}`
      : res.reqHeaders?.['If-None-Match'] ? ` if-none-match=${res.reqHeaders['If-None-Match']}` : '';
    console.error(`DAV ${res.method ?? '?'} ${res.path ?? res.url ?? '?'} -> ${res.status}${cond}`, this.detail);
  }
}

// quotaProblem recognises the two storage refusals among failed writes: a 507
// carrying {DAV:}quota-not-exceeded (the account is full) and a 403 carrying a
// max-resource-size precondition (this one object is over the per-object
// limit; CalDAV and CardDAV each name it in their own namespace). Both need the
// precondition element, not just the status: a bare 403 is a permission
// problem and a bare 507 says nothing about the user's own quota. The body is
// matched as text rather than through res.xml so the element is found under
// whichever prefix the server chose.
export function quotaProblem(res) {
  const body = res?.text || '';
  const has = local => new RegExp(`<(?:[\\w.-]+:)?${local}[\\s/>]`).test(body);
  if (res?.status === 507 && has('quota-not-exceeded')) return 'full';
  if (res?.status === 403 && has('max-resource-size')) return 'too-large';
  return '';
}

// The limit is quoted as the server's default (1 MiB per object); the server
// does not send the figure with the refusal.
const QUOTA_MESSAGES = {
  full: 'Your storage is full, so this could not be saved. Delete large items to free space.',
  'too-large': 'This item is too large for the server. Remove an attachment or use a smaller photo, then save again.',
};

export function friendly(status, fallback) {
  switch (status) {
    case 401: return 'Wrong username or password.';
    case 403: return "You don't have permission to do that.";
    case 404: return "That item doesn't exist any more.";
    case 409: case 412: return 'This item was changed elsewhere — your view has been refreshed. Please re-apply your edit.';
    case 415: return "That file doesn't look like a calendar or contact file.";
    case 502: case 503: return "Can't reach the calendar server.";
    default: return fallback || 'Something went wrong (HTTP ' + status + ').';
  }
}
export function check(res, okStatuses = [200, 201, 204, 207]) {
  if (!okStatuses.includes(res.status)) throw new DavError(res);
  return res;
}

export function myEmail() {
  const m = state.addresses.find(a => a.startsWith('mailto:'));
  return m ? m.slice(7) : '';
}
