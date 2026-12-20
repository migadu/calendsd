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
const stamp = d => `${d.getUTCFullYear()}${pad(d.getUTCMonth() + 1)}${pad(d.getUTCDate())}T${pad(d.getUTCHours())}0000Z`;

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
