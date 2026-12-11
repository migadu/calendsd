// End-to-end tests for changing an event's calendar from the editor: the
// Calendar picker of an existing event moves the stored object to the chosen
// calendar on save (event-dialog.js → store.moveObject, a WebDAV MOVE).
const { test, expect } = require('@playwright/test');
const { login, deleteEventsContaining } = require('./helpers');

const TAG = 'movecal-e2e-';
const auth = { Authorization: 'Basic ' + Buffer.from('bob:bob').toString('base64') };
const XMLNS = 'xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav"';
const HOME = '/calendars/bob/calendar/';

let other;                       // the second calendar's href, per test

test.beforeEach(async ({ request }) => {
  const name = `${TAG}cal-${Date.now()}`;
  other = `/calendars/bob/${name}/`;
  const mk = await request.fetch(other, {
    method: 'MKCALENDAR', headers: { ...auth, 'Content-Type': 'application/xml' },
    data: `<?xml version="1.0"?><c:mkcalendar ${XMLNS}><d:set><d:prop><d:displayname>${name}</d:displayname>` +
      '<c:supported-calendar-component-set><c:comp name="VEVENT"/></c:supported-calendar-component-set>' +
      '</d:prop></d:set></c:mkcalendar>',
  });
  expect(mk.status(), `MKCALENDAR ${other}`).toBe(201);
});

test.afterEach(async ({ request }) => {
  await deleteEventsContaining(request, TAG);
  await request.fetch(other, { method: 'DELETE', headers: auth });
});

const utc = d => d.toISOString().replace(/[-:]/g, '').replace(/\.\d+Z$/, 'Z');

// seed puts an event at noon on the 1st of the current month (so it is in the
// visible month grid) on bob's default calendar; rrule makes it a series.
async function seed(request, title, rrule) {
  const now = new Date();
  const first = new Date(now.getFullYear(), now.getMonth(), 1, 12, 0, 0);
  const href = `${HOME}${title}.ics`;
  const ics = [
    'BEGIN:VCALENDAR', 'VERSION:2.0', 'PRODID:-//e2e//EN', 'BEGIN:VEVENT',
    `UID:${title}`, `DTSTAMP:${utc(first)}`, `DTSTART:${utc(first)}`,
    `DTEND:${utc(new Date(+first + 30 * 60000))}`, `SUMMARY:${title}`,
    ...(rrule ? [`RRULE:${rrule}`] : []), 'END:VEVENT', 'END:VCALENDAR', '',
  ].join('\r\n');
  const put = await request.fetch(href, {
    method: 'PUT', headers: { ...auth, 'Content-Type': 'text/calendar; charset=utf-8' }, data: ics,
  });
  expect(put.status(), `PUT ${href}`).toBeLessThan(300);
  return href;
}

const status = async (request, href) => (await request.fetch(href, { headers: auth })).status();

test('changing the calendar of an event moves it there', async ({ page, request }) => {
  const title = TAG + 'plain-' + Date.now();
  const href = await seed(request, title);
  await login(page);

  const chip = page.locator('.chip', { hasText: title });
  await expect(chip).toHaveCount(1);
  await chip.click();
  await page.click('#ed-edit');
  await expect(page.locator('#ev-cal')).toBeEnabled();
  await expect(page.locator('#ev-cal')).toHaveValue(HOME);
  await page.selectOption('#ev-cal', other);
  await page.click('#ev-save');
  await expect(page.locator('#ev-title')).toHaveCount(0);   // saved + closed

  // Still shown once, now stored on the other calendar and gone from the first.
  await expect(chip).toHaveCount(1);
  expect(await status(request, `${other}${title}.ics`)).toBe(200);
  expect(await status(request, href)).toBe(404);

  // Reopening the editor shows the new calendar.
  await chip.click();
  await page.click('#ed-edit');
  await expect(page.locator('#ev-cal')).toHaveValue(other);
});

test('a whole series can be moved; a single occurrence cannot', async ({ page, request }) => {
  const title = TAG + 'series-' + Date.now();
  const href = await seed(request, title, 'FREQ=WEEKLY;COUNT=3');
  await login(page);

  const chips = page.locator('.chip', { hasText: title });
  await expect(chips).toHaveCount(3);
  await chips.nth(1).click();
  await page.click('#ed-edit');
  await expect(page.locator('#ev-scope')).toHaveValue('one');
  await expect(page.locator('#ev-cal')).toBeDisabled();     // one occurrence stays with its series
  await expect(page.locator('#ev-cal-hint')).toBeVisible(); // …and the editor says why
  await page.selectOption('#ev-scope', 'all');
  await expect(page.locator('#ev-cal')).toBeEnabled();
  await expect(page.locator('#ev-cal-hint')).toBeHidden();
  await page.selectOption('#ev-cal', other);
  await page.click('#ev-save');
  await expect(page.locator('#ev-title')).toHaveCount(0);

  await expect(chips).toHaveCount(3);
  expect(await status(request, `${other}${title}.ics`)).toBe(200);
  expect(await status(request, href)).toBe(404);
});
