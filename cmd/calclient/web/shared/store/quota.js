// quota.js — the account's storage quota (RFC 4331) and the size formatting
// every storage figure in the app goes through. Kept apart from storage.js
// (the per-collection scan) so contacts.js can refresh the quota after a write
// without importing the scan, which itself builds on contacts.js.

import * as dav from '../dav.js';
import { state, emit } from './core.js';

const { NS, key } = dav;

// From this share of the limit on, the UI starts warning (Settings and the
// contacts banner).
export const QUOTA_WARN_FRACTION = 0.8;

// formatBytes renders a size with one decimal in KB or MB (1 KB = 1024 bytes),
// GB once a figure reaches it. A whole number drops its ".0" so a limit reads
// "50 MB", not "50.0 MB". This is the one formatter for sizes, so a chip, a
// banner and the settings page can never disagree on the same number.
export function formatBytes(bytes) {
  let value = Math.max(0, Number(bytes) || 0) / 1024, unit = 'KB';
  // Step up on the rounded figure, so a size just under a unit boundary reads
  // "1 MB" rather than "1024 KB".
  for (const next of ['MB', 'GB']) {
    if (Number(value.toFixed(1)) < 1024) break;
    value /= 1024; unit = next;
  }
  return `${value.toFixed(1).replace(/\.0$/, '')} ${unit}`;
}

// byteCount reads a non-negative integer property value, or null when the
// element is missing or does not hold one.
function byteCount(el) {
  const text = el?.textContent?.trim() ?? '';
  return /^\d+$/.test(text) ? Number(text) : null;
}

// parseQuota reads {DAV:}quota-used-bytes / quota-available-bytes off one
// PROPFIND response's props (see dav.msResponses). Returns null when the server
// reports no usage (an older server): the UI then shows no quota information
// at all. `available` is null when the account has no limit, and 0 when it is
// at or over it. `limit` is used + available — and null in both of those cases:
// an unlimited account has none, and at or over the limit the server only says
// "0 left", which does not reveal where the limit lies.
export function parseQuota(props) {
  const used = byteCount(props?.get(key(NS.d, 'quota-used-bytes')));
  if (used == null) return null;
  const available = byteCount(props?.get(key(NS.d, 'quota-available-bytes')));
  // The server states the limit outright; used + available stands in for it
  // on one that does not, and is only right while something is available.
  // {cd}quota-limit-bytes, or {srv} on an older server.
  const stated = byteCount(props?.get(key(NS.cd, 'quota-limit-bytes')))
    ?? byteCount(props?.get(key(NS.srv, 'quota-limit-bytes')));
  return { used, available, limit: stated || (available ? used + available : null) };
}

// quotaLevel classifies a parsed quota: 'none' (not reported), 'unlimited',
// 'ok', 'warn' (at or above QUOTA_WARN_FRACTION of the limit) or 'full' (nothing
// left — adding or growing an item is refused).
export function quotaLevel(quota) {
  if (!quota) return 'none';
  if (quota.available == null) return 'unlimited';
  if (quota.available === 0) return 'full';
  return quota.used / quota.limit >= QUOTA_WARN_FRACTION ? 'warn' : 'ok';
}

// quotaFraction is the filled share of the usage bar (0..1), or null when
// there is no bar to draw (no quota reported, or no limit).
export function quotaFraction(quota) {
  if (!quota || quota.available == null) return null;
  return quota.limit ? Math.min(1, quota.used / quota.limit) : 1;
}

// quotaText is the usage line, and the text equivalent of the bar:
// "18.2 MB of 50 MB used", or just "18.2 MB used" without a known limit.
// Empty when the server reports no quota.
export function quotaText(quota) {
  if (!quota) return '';
  return quota.limit
    ? `${formatBytes(quota.used)} of ${formatBytes(quota.limit)} used`
    : `${formatBytes(quota.used)} used`;
}

// loadQuota refreshes state.quota from the calendar home (the server reports
// the same combined calendars-plus-contacts figure on either home). Best
// effort: on any failure, or a server without quota support, state.quota is
// null and nothing is shown. 'quota' fires only when the figures change, so a
// refresh that finds the same numbers repaints nothing.
export async function loadQuota() {
  const home = state.calHome || state.abHome;
  let quota = null;
  if (home) {
    try {
      const r = await dav.propfind(home, ['d:quota-used-bytes', 'd:quota-available-bytes', 'cd:quota-limit-bytes', 'srv:quota-limit-bytes']);
      if (r.status === 207) quota = parseQuota(dav.msResponses(r.xml)[0]?.props);
    } catch { /* offline: treat as unknown */ }
  }
  const before = state.quota;
  state.quota = quota;
  if (before?.used !== quota?.used || before?.available !== quota?.available) emit('quota');
  return quota;
}
