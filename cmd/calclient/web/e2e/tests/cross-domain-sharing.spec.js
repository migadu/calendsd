// End-to-end tests for sharing a calendar with someone in another domain
// (docs/cross-domain-sharing.md). bob (example.org) invites xena, an account
// of partner.example, whose domain admits invitations from example.org. The
// invitation waits in xena's invitations panel; the calendar is in her list
// only once she accepts. A decline leaves bob's roster as it was, and a new
// invitation does not reach her again.
//
// xena, her domain's policy and its partner row are seeded into the shared
// dev DB through psql (the dev DB has no other second-domain account); the
// calendars carry the TAG so cleanup only touches this spec's data.
const { test, expect } = require('@playwright/test');
const { execFileSync } = require('child_process');
const crypto = require('crypto');
const path = require('path');
const { login } = require('./helpers');

const TAG = 'XDomE2E';
const XENA = 'xena@partner.example';
const ROOT = path.resolve(__dirname, '../../../../..');        // services/calserver
const DSN = `postgres://${process.env.USER}@/calserver?host=${ROOT}/.dev/pg`;
const bobAuth = { Authorization: 'Basic ' + Buffer.from('bob:bob').toString('base64') };
const xenaAuth = { Authorization: 'Basic ' + Buffer.from('xena:xena').toString('base64') };

function psql(sql) {
  execFileSync('psql', [DSN, '-q', '-v', 'ON_ERROR_STOP=1', '-c', sql], { stdio: ['ignore', 'ignore', 'inherit'] });
}

function seedXena() {
  const digest = crypto.createHash('md5').update('xena:SabreDAV:xena').digest('hex');
  psql(`
    INSERT INTO users (username, digesta1) VALUES ('xena', '${digest}') ON CONFLICT DO NOTHING;
    INSERT INTO principals (uri, email, displayname)
      SELECT * FROM (VALUES ('principals/xena', '${XENA}', 'Xena'),
                            ('principals/xena/calendar-proxy-read', NULL, NULL),
                            ('principals/xena/calendar-proxy-write', NULL, NULL)) v(uri, email, displayname)
       WHERE NOT EXISTS (SELECT 1 FROM principals p WHERE p.uri = v.uri);
    INSERT INTO domain_scheduling_policy (domain, share_from) VALUES ('partner.example', 'partners')
      ON CONFLICT (domain) DO UPDATE SET share_from = 'partners';
    INSERT INTO domain_share_partners (domain, partner_domain) VALUES ('partner.example', 'example.org')
      ON CONFLICT DO NOTHING;
    DELETE FROM notifications WHERE principaluri = 'principals/xena';`);
  // Her own calendar, so her home is not empty.
  psql(`
    INSERT INTO calendars (synctoken, components)
      SELECT 1, 'VEVENT,VTODO' WHERE NOT EXISTS
        (SELECT 1 FROM calendarinstances WHERE principaluri = 'principals/xena' AND uri = 'default');
    INSERT INTO calendarinstances (calendarid, principaluri, access, displayname, uri, description, calendarorder, transparent)
      SELECT currval('calendars_id_seq'), 'principals/xena', 1, 'Xena calendar', 'default', '', 0, 0
       WHERE NOT EXISTS
        (SELECT 1 FROM calendarinstances WHERE principaluri = 'principals/xena' AND uri = 'default');`);
}

async function newCalendarSettings(page, name) {
  await page.click('#new-calendar');
  await page.fill('.dialog input', name);
  await page.click('.dialog button.primary');
  const li = page.locator('#cal-list li', { hasText: name });
  await expect(li).toBeVisible();
  await li.hover();
  await li.locator('.gear').click();
  return page.locator('.overlay .dialog');
}

async function homeNames(request, user, auth) {
  const r = await request.fetch(`/calendars/${user}/`, {
    method: 'PROPFIND',
    headers: { ...auth, Depth: '1', 'Content-Type': 'application/xml; charset=utf-8' },
    data: '<?xml version="1.0" encoding="utf-8"?>' +
      '<d:propfind xmlns:d="DAV:"><d:prop><d:displayname/></d:prop></d:propfind>',
  });
  return r.text();
}

// notificationCount is how many invitations to bob's calendars are in xena's
// inbox.
function notificationCount() {
  return Number(execFileSync('psql', [DSN, '-tAc',
    `SELECT count(*) FROM notifications WHERE principaluri = 'principals/xena' AND organizer = 'principals/bob'`],
  { encoding: 'utf8' }).trim());
}

async function removeTaggedCalendars(request) {
  const home = '/calendars/bob/';
  const r = await request.fetch(home, { method: 'PROPFIND', headers: { ...bobAuth, Depth: '1' } });
  if (!r.ok() && r.status() !== 207) return;
  const hrefs = [...(await r.text()).matchAll(/href>([^<]+)</g)].map(m => m[1]);
  for (const h of hrefs) {
    if (h !== home && h.endsWith('/') && h.includes(TAG.toLowerCase())) {
      await request.fetch(h, { method: 'DELETE', headers: bobAuth });
    }
  }
}

// shareWith invites an address from the open manage dialog.
async function shareWith(dialog, address) {
  await dialog.locator('#cm-share-email').fill(address);
  await dialog.locator('#cm-share').click();
  const row = dialog.locator('.sharee', { hasText: address });
  await expect(row).toBeVisible();
  return row;
}

test.describe('sharing with another domain', () => {
  test.beforeAll(() => seedXena());
  test.beforeEach(async ({ request }) => {
    await removeTaggedCalendars(request);
    psql(`DELETE FROM notifications WHERE principaluri = 'principals/xena';`);
  });
  test.afterEach(async ({ request }) => { await removeTaggedCalendars(request); });

  test('an invitation waits until it is accepted', async ({ page, browser, request }) => {
    await login(page);
    const name = `${TAG} Team`;
    const dialog = await newCalendarSettings(page, name);

    const row = await shareWith(dialog, XENA);
    await expect(row.locator('.lvl')).toContainText('invited');
    await expect(page.locator('#toast')).toContainText(`Invited ${XENA}`);
    expect(await homeNames(request, 'xena', xenaAuth)).not.toContain(name);

    // The invitation email's link opens the invitations panel after sign-in.
    const ctx = await browser.newContext();
    const xena = await ctx.newPage();
    await xena.goto('/cal/calendar?invites=1');
    await xena.locator('#login-user').waitFor({ state: 'visible' });
    await xena.fill('#login-user', 'xena');
    await xena.fill('#login-pass', 'xena');
    await xena.click('#login-form button');
    const panel = xena.locator('#invites-panel');
    await expect(panel).toBeVisible();
    const card = panel.locator('.invite', { hasText: name });
    await expect(card).toContainText('bob@example.org');
    await expect(xena.locator('#cal-list li', { hasText: name })).toHaveCount(0);

    await card.locator('[data-share="accept"]').click();
    await expect(xena.locator('#cal-list li', { hasText: name })).toBeVisible();
    expect(await homeNames(request, 'xena', xenaAuth)).toContain(name);
    await ctx.close();
  });

  test('a decline leaves the roster as it was and stays quiet', async ({ page, browser, request }) => {
    await login(page);
    const name = `${TAG} Quiet`;
    const dialog = await newCalendarSettings(page, name);
    await shareWith(dialog, XENA);
    expect(notificationCount()).toBe(1);

    const ctx = await browser.newContext();
    const xena = await ctx.newPage();
    await login(xena, 'xena', 'xena');
    await xena.click('#bell');
    await xena.locator('#invites-panel .invite', { hasText: name }).locator('[data-share="decline"]').click();
    await expect(xena.locator('#toast')).toContainText('Invitation declined.');
    await ctx.close();

    // bob's roster is unchanged.
    await page.reload();
    const li = page.locator('#cal-list li', { hasText: name });
    await li.hover();
    await li.locator('.gear').click();
    const again = page.locator('.overlay .dialog');
    await expect(again.locator('.sharee', { hasText: XENA }).locator('.lvl')).toContainText('invited');

    // Removing and inviting again does not reach her.
    await again.locator('.sharee', { hasText: XENA }).locator('[data-remove]').click();
    await page.locator('.dialog [data-ok]').click();
    await expect(again.locator('.sharee', { hasText: XENA })).toHaveCount(0);
    await shareWith(again, XENA);
    expect(notificationCount()).toBe(0);
    expect(await homeNames(request, 'xena', xenaAuth)).not.toContain(name);
  });

  test('an address that reaches nobody looks the same on the roster', async ({ page }) => {
    await login(page);
    const dialog = await newCalendarSettings(page, `${TAG} Nobody`);
    const nobody = await shareWith(dialog, 'nobody@nowhere.example');
    const real = await shareWith(dialog, XENA);
    await expect(nobody.locator('.lvl')).toHaveText(await real.locator('.lvl').textContent());
  });
});
