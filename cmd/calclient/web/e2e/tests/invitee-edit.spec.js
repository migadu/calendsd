// End-to-end test for editing an invitation someone else organizes. The
// editor used to write ORGANIZER:<me> on every save with guests, so an
// invitee who only added a reminder became the meeting's organizer and the
// server sent it to every attendee again in their name (review-2026-12 W1).
// Now the invitee can change only their reminders and the calendar, and the
// stored copy keeps everything the organizer sent.
const { test, expect } = require('@playwright/test');
const { login, deleteEventsContaining } = require('./helpers');

const TAG = 'invitee-e2e-';
const auth = { Authorization: 'Basic ' + Buffer.from('bob:bob').toString('base64') };
const ORGANIZER = 'organizer@elsewhere.example';

test.afterEach(async ({ request }) => {
  await deleteEventsContaining(request, TAG);
});

const pad = n => String(n).padStart(2, '0');
const stamp = d => `${d.getUTCFullYear()}${pad(d.getUTCMonth() + 1)}${pad(d.getUTCDate())}T${pad(d.getUTCHours())}${pad(d.getUTCMinutes())}00Z`;

// bobsCalendar returns bob's first calendar that holds events, and his address.
async function bobsCalendar(request) {
  const r = await request.fetch('/calendars/bob/', {
    method: 'PROPFIND', headers: { ...auth, Depth: '1', 'Content-Type': 'application/xml' },
    data: '<?xml version="1.0"?><d:propfind xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav"><d:prop><d:resourcetype/><c:supported-calendar-component-set/></d:prop></d:propfind>',
  });
  const body = await r.text();
  const cal = [...body.matchAll(/<d:response>([\s\S]*?)<\/d:response>/g)]
    .map(m => m[1])
    .find(x => /<cal:calendar\/>/.test(x) && /name="VEVENT"/.test(x));
  const href = /<d:href>([^<]+)<\/d:href>/.exec(cal)[1];
  const p = await request.fetch('/principals/bob/', {
    method: 'PROPFIND', headers: { ...auth, Depth: '0', 'Content-Type': 'application/xml' },
    data: '<?xml version="1.0"?><d:propfind xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav"><d:prop><c:calendar-user-address-set/></d:prop></d:propfind>',
  });
  const email = /mailto:([^<]+)</.exec(await p.text())[1];
  return { href, email };
}

test('an invitee edits only their reminders, and the organizer stays', async ({ page, request }) => {
  const { href, email } = await bobsCalendar(request);
  const uid = TAG + Date.now();
  const title = uid;
  const start = new Date(); start.setUTCHours(start.getUTCHours() + 1, 0, 0, 0);
  const end = new Date(+start + 3600e3);
  const objHref = `${href}${uid}.ics`;
  const ics = [
    'BEGIN:VCALENDAR', 'VERSION:2.0', 'PRODID:-//e2e//EN', 'BEGIN:VEVENT',
    `UID:${uid}`, `DTSTAMP:${stamp(new Date())}`, `DTSTART:${stamp(start)}`, `DTEND:${stamp(end)}`,
    `SUMMARY:${title}`,
    `ORGANIZER;CN=Olga:mailto:${ORGANIZER}`,
    `ATTENDEE;CN=Olga;PARTSTAT=ACCEPTED:mailto:${ORGANIZER}`,
    `ATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:${email}`,
    'END:VEVENT', 'END:VCALENDAR', '',
  ].join('\r\n');
  const put = await request.fetch(objHref, {
    method: 'PUT', headers: { ...auth, 'Content-Type': 'text/calendar; charset=utf-8' }, data: ics,
  });
  expect(put.status(), 'PUT the invitation').toBeLessThan(300);

  await login(page);
  await page.locator('.chip', { hasText: title }).first().click();
  await page.click('#ed-edit');
  await expect(page.locator('#ev-invitee')).toContainText(ORGANIZER);
  // What the organizer decides is read-only; reminders and the calendar aren't.
  for (const sel of ['#ev-title', '#ev-start', '#ev-start-time', '#ev-loc', '#ev-allday']) {
    await expect(page.locator(sel), sel).toBeDisabled();
  }
  await expect(page.locator('#ev-cal')).toBeEnabled();
  const more = page.locator('#ev-more');
  if (await more.isVisible()) await more.click();
  await page.locator('#ev-remind-field .rem-add').click();
  await page.locator('#ev-remind-field .rem-row').last().locator('.rem-preset').selectOption('-PT15M');
  await page.click('#ev-save');
  await expect(page.locator('#ev-title')).toHaveCount(0);

  const stored = await (await request.fetch(objHref, { headers: auth })).text();
  const unfolded = stored.replace(/\r\n[ \t]/g, '');
  // The server may add SCHEDULE-STATUS to the line; the organizer is Olga's.
  expect(unfolded).toMatch(new RegExp(`\r\nORGANIZER;CN=Olga[^:\r\n]*:mailto:${ORGANIZER.replace(/[.+]/g, '\\$&')}\r\n`));
  expect(unfolded).not.toMatch(new RegExp(`ORGANIZER[^\\r\\n]*${email.replace(/[.+]/g, '\\$&')}`, 'i'));
  expect(unfolded).toContain(`ATTENDEE;CN=Olga;PARTSTAT=ACCEPTED:mailto:${ORGANIZER}`);
  expect(unfolded).toContain(`SUMMARY:${title}`);
  expect(unfolded).toMatch(/BEGIN:VALARM[\s\S]*TRIGGER[^:]*:-PT15M/);
});

// Declining one occurrence of a weekly invitation answers for that occurrence
// only (review-2026-12 W3): the stored copy gets an override with DECLINED,
// the series keeps its answer, and the other occurrences stay on the grid.
test('declining one occurrence of a series leaves the others', async ({ page, request }) => {
  const { href, email } = await bobsCalendar(request);
  const uid = TAG + 'rsvp-' + Date.now();
  // Today at noon (local), so the first occurrence is in this week's view.
  const start = new Date(); start.setHours(12, 0, 0, 0);
  const end = new Date(+start + 3600e3);
  const objHref = `${href}${uid}.ics`;
  const ics = [
    'BEGIN:VCALENDAR', 'VERSION:2.0', 'PRODID:-//e2e//EN', 'BEGIN:VEVENT',
    `UID:${uid}`, `DTSTAMP:${stamp(new Date())}`, `DTSTART:${stamp(start)}`, `DTEND:${stamp(end)}`,
    'RRULE:FREQ=DAILY;COUNT=3', `SUMMARY:${uid}`,
    `ORGANIZER;CN=Olga:mailto:${ORGANIZER}`,
    `ATTENDEE;CN=Olga;PARTSTAT=ACCEPTED:mailto:${ORGANIZER}`,
    `ATTENDEE;PARTSTAT=ACCEPTED;RSVP=TRUE:mailto:${email}`,
    'END:VEVENT', 'END:VCALENDAR', '',
  ].join('\r\n');
  const put = await request.fetch(objHref, {
    method: 'PUT', headers: { ...auth, 'Content-Type': 'text/calendar; charset=utf-8' }, data: ics,
  });
  expect(put.status(), 'PUT the invitation').toBeLessThan(300);

  await login(page);
  await page.click('#view-seg button[data-view="week"]');
  const chips = page.locator('.week .block', { hasText: uid });
  await expect(chips.first()).toBeVisible();
  const before = await chips.count();
  await chips.first().click();
  await page.locator('.rsvp button[data-ps="DECLINED"]').click();
  await page.getByRole('button', { name: 'This event' }).click();
  await expect(page.locator('.rsvp')).toHaveCount(0);

  const stored = (await (await request.fetch(objHref, { headers: auth })).text()).replace(/\r\n[ \t]/g, '');
  const blocks = stored.split('BEGIN:VEVENT').slice(1);
  expect(blocks).toHaveLength(2);
  const mine = b => new RegExp(`ATTENDEE[^\\r\\n]*PARTSTAT=([A-Z-]+)[^\\r\\n]*:mailto:${email.replace(/[.+]/g, '\\$&')}`).exec(b)?.[1];
  expect(mine(blocks[0])).toBe('ACCEPTED');
  expect(blocks[1]).toMatch(/RECURRENCE-ID/);
  expect(mine(blocks[1])).toBe('DECLINED');
  if (before > 1) await expect(chips).toHaveCount(before - 1);
});
