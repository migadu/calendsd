// End-to-end test for importing an .ics file (review-2026-12 W4): events keep
// their VALARMs, VTIMEZONEs and quoted parameters, tasks are imported too, and
// a second import of the same file leaves the stored copies alone.
const { test, expect } = require('@playwright/test');
const { login } = require('./helpers');

const TAG = 'IcsImportE2E';
const auth = { Authorization: 'Basic ' + Buffer.from('bob:bob').toString('base64') };
const UIDS = [`${TAG}-event`, `${TAG}-task`];
const OTHER = 'ics-import-e2e-other-name.ics';

// find returns the hrefs of this spec's objects in bob's calendars.
async function find(request) {
  const r = await request.fetch('/calendars/bob/', { method: 'PROPFIND', headers: { ...auth, Depth: '1' } });
  const cals = [...(await r.text()).matchAll(/href>([^<]+\/)</g)].map(m => m[1])
    .filter(h => h !== '/calendars/bob/');
  const out = [];
  for (const cal of cals) {
    for (const name of [...UIDS.map(uid => encodeURIComponent(uid) + '.ics'), OTHER]) {
      const href = cal + name;
      if ((await request.fetch(href, { headers: auth })).ok()) out.push(href);
    }
  }
  return out;
}

async function cleanup(request) {
  for (const href of await find(request)) await request.fetch(href, { method: 'DELETE', headers: auth });
}

test.describe('.ics import', () => {
  test.beforeEach(async ({ request }) => { await cleanup(request); });
  test.afterEach(async ({ request }) => { await cleanup(request); });

  test('keeps alarms, time zones, quoted parameters and tasks; re-import changes nothing', async ({ page, request }) => {
    await login(page);
    await page.evaluate(() => { history.pushState({}, '', '/cal/settings'); dispatchEvent(new PopStateEvent('popstate')); });
    await page.locator('#st-import').waitFor();

    const ics = [
      'BEGIN:VCALENDAR', 'VERSION:2.0', 'PRODID:-//e2e//EN',
      'BEGIN:VTIMEZONE', 'TZID:Europe/Zurich',
      'BEGIN:STANDARD', 'DTSTART:19701025T030000', 'RRULE:FREQ=YEARLY;BYMONTH=10;BYDAY=-1SU',
      'TZOFFSETFROM:+0200', 'TZOFFSETTO:+0100', 'END:STANDARD',
      'BEGIN:DAYLIGHT', 'DTSTART:19700329T020000', 'RRULE:FREQ=YEARLY;BYMONTH=3;BYDAY=-1SU',
      'TZOFFSETFROM:+0100', 'TZOFFSETTO:+0200', 'END:DAYLIGHT', 'END:VTIMEZONE',
      'BEGIN:VEVENT', `UID:${TAG}-event`, 'DTSTAMP:20261201T000000Z',
      'DTSTART;TZID=Europe/Zurich:20261221T100000', 'DTEND;TZID=Europe/Zurich:20261221T110000',
      `SUMMARY:${TAG} event`, 'LOCATION;ALTREP="http://example.org/a;b":Room 1',
      'BEGIN:VALARM', 'ACTION:DISPLAY', 'DESCRIPTION:Reminder', 'TRIGGER:-PT15M', 'END:VALARM',
      'END:VEVENT',
      'BEGIN:VTODO', `UID:${TAG}-task`, 'DTSTAMP:20261201T000000Z', `SUMMARY:${TAG} task`, 'END:VTODO',
      'END:VCALENDAR',
    ].join('\r\n') + '\r\n';
    const file = { name: 'import.ics', mimeType: 'text/calendar', buffer: Buffer.from(ics) };

    await page.setInputFiles('#st-import', file);
    await expect(page.locator('#st-import-note')).toContainText('Imported 2');

    const hrefs = await find(request);
    expect(hrefs).toHaveLength(2);
    const event = await (await request.fetch(hrefs.find(h => h.includes('-event')), { headers: auth })).text();
    expect(event).toContain('BEGIN:VALARM');
    expect(event).toContain('TRIGGER:-PT15M');
    expect(event).toContain('TZID:Europe/Zurich');
    expect(event).toContain('ALTREP="http://example.org/a;b"');

    // Edited since the import: a second import of the file must not undo it.
    const href = hrefs.find(h => h.includes('-event'));
    const put = await request.fetch(href, {
      method: 'PUT', headers: { ...auth, 'Content-Type': 'text/calendar' },
      data: event.replace(`SUMMARY:${TAG} event`, `SUMMARY:${TAG} edited`),
    });
    expect(put.ok()).toBeTruthy();

    await page.setInputFiles('#st-import', file);
    await expect(page.locator('#st-import-note')).toContainText('skipped 2 already in the calendar');
    const after = await (await request.fetch(href, { headers: auth })).text();
    expect(after).toContain(`SUMMARY:${TAG} edited`);
  });

  test('an event stored under another name counts as already in the calendar', async ({ page, request }) => {
    await login(page);
    const cal = await page.evaluate(() => JSON.parse(localStorage.getItem('calweb.prefs') || '{}').defaultCal);
    expect(cal).toBeTruthy();
    const event = ['BEGIN:VCALENDAR', 'VERSION:2.0', 'PRODID:-//e2e//EN',
      'BEGIN:VEVENT', `UID:${TAG}-event`, 'DTSTAMP:20261201T000000Z',
      'DTSTART:20261221T100000Z', 'DTEND:20261221T110000Z', `SUMMARY:${TAG} event`,
      'END:VEVENT', 'END:VCALENDAR'].join('\r\n') + '\r\n';
    const put = await request.fetch(cal + OTHER, {
      method: 'PUT', headers: { ...auth, 'Content-Type': 'text/calendar' }, data: event,
    });
    expect(put.ok()).toBeTruthy();

    await page.evaluate(() => { history.pushState({}, '', '/cal/settings'); dispatchEvent(new PopStateEvent('popstate')); });
    await page.locator('#st-import').waitFor();
    await page.setInputFiles('#st-import', { name: 'import.ics', mimeType: 'text/calendar', buffer: Buffer.from(event) });
    await expect(page.locator('#st-import-note')).toContainText('skipped 1 already in the calendar');
    await expect(page.locator('#st-import-note')).not.toContainText('failed');
  });
});
