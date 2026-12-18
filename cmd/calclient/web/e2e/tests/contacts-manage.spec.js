// End-to-end tests for address-book / group management and the reworked import
// (progress + skip-already-present). All artifacts carry a TAG so cleanup only
// touches this spec's data on the shared dev DB.
const { test, expect } = require('@playwright/test');
const { login } = require('./helpers');

const TAG = 'ManageE2E';
const auth = { Authorization: 'Basic ' + Buffer.from('bob:bob').toString('base64') };

async function propfind(request, path) {
  const r = await request.fetch(path, { method: 'PROPFIND', headers: { ...auth, Depth: '1' } });
  if (!r.ok() && r.status() !== 207) return { hrefs: [], body: '' };
  const body = await r.text();
  return { hrefs: [...body.matchAll(/href>([^<]+)</g)].map(m => m[1]), body };
}

// removeTagged deletes tagged vCards and any address book whose displayname or
// path carries the TAG.
async function removeTagged(request) {
  const home = '/addressbooks/bob/';
  const { hrefs: books } = await propfind(request, home);
  for (const book of books.filter(h => h.endsWith('/') && h !== home)) {
    const { hrefs: cards } = await propfind(request, book);
    for (const card of cards.filter(h => h.endsWith('.vcf'))) {
      const cardBody = await (await request.fetch(card, { headers: auth })).text();
      if (cardBody.includes(TAG)) await request.fetch(card, { method: 'DELETE', headers: auth });
    }
    // Only delete a book this suite CREATED (its slug carries the tag). Never key
    // off the listing body: a real book transiently holding a tagged card (e.g.
    // the import test writes into bob's default book) would match and the whole
    // book — plus every unrelated contact in it — would be destroyed.
    if (book.includes(TAG.toLowerCase())) {
      await request.fetch(book, { method: 'DELETE', headers: auth });
    }
  }
}

async function gotoContacts(page) {
  await page.evaluate(() => { history.pushState({}, '', '/cal/contacts'); dispatchEvent(new PopStateEvent('popstate')); });
  await page.locator('#ct-add').waitFor({ state: 'visible' });
}

test.describe('contacts management', () => {
  test.beforeEach(async ({ request }) => { await removeTagged(request); });
  test.afterEach(async ({ request }) => { await removeTagged(request); });

  test('the contact editor saves on Enter and discards on Escape', async ({ page }) => {
    await login(page);
    await gotoContacts(page);
    const name = `${TAG} EnterKey`;

    // Enter in a text field saves, like a form.
    await page.click('#ct-add');
    await page.fill('#cd-first', name);
    await page.locator('#cd-first').press('Enter');
    await expect(page.locator('#cd-save')).toHaveCount(0);
    await expect(page.locator('.contact', { hasText: name })).toBeVisible();

    // Escape closes the editor without creating anything.
    await page.click('#ct-add');
    await page.fill('#cd-first', `${TAG} Discarded`);
    await page.locator('#cd-first').press('Escape');
    await expect(page.locator('#cd-save')).toHaveCount(0);
    await expect(page.locator('.contact', { hasText: 'Discarded' })).toHaveCount(0);
  });

  test('create and delete an address book from the sidebar', async ({ page }) => {
    await login(page);
    await gotoContacts(page);
    const name = `${TAG} Book`;

    await page.getByRole('button', { name: 'Add Address Books' }).click();
    await page.fill('.dialog input', name);
    await page.click('.dialog button.primary');

    const nav = page.locator('.ct-nav', { hasText: name });
    await expect(nav).toBeVisible();

    // Delete it (hover the row to reveal the × control).
    const row = page.locator('.ct-nav-row', { hasText: name });
    await row.hover();
    await row.locator('.ct-nav-del').click();
    await page.locator('[data-ok]').click();               // danger confirm
    await expect(page.locator('.ct-nav', { hasText: name })).toHaveCount(0);
  });

  test('rename an address book from the sidebar', async ({ page }) => {
    await login(page);
    await gotoContacts(page);
    const name = `${TAG} Book`;
    const renamed = `${TAG} Renamed`;

    await page.getByRole('button', { name: 'Add Address Books' }).click();
    await page.fill('.dialog input', name);
    await page.click('.dialog button.primary');
    await expect(page.locator('.ct-nav', { hasText: name })).toBeVisible();

    // Rename via the row's ✎ (revealed on hover).
    const row = page.locator('.ct-nav-row', { hasText: name });
    await row.hover();
    await row.getByRole('button', { name: `Rename ${name}` }).click();
    await page.fill('.dialog input', renamed);
    await page.click('.dialog button.primary');

    await expect(page.locator('.ct-nav', { hasText: renamed })).toBeVisible();
    await expect(page.locator('.ct-nav', { hasText: name })).toHaveCount(0);
  });

  test('create and delete a group from the sidebar', async ({ page }) => {
    await login(page);
    await gotoContacts(page);
    const name = `${TAG} Team`;

    await page.getByRole('button', { name: 'Add Groups' }).click();
    await page.fill('.dialog input', name);
    await page.click('.dialog button.primary');

    const nav = page.locator('.ct-group', { hasText: name });
    await expect(nav).toBeVisible();

    const row = page.locator('.ct-nav-row', { hasText: name });
    await row.hover();
    await row.locator('.ct-nav-del').click();
    await page.locator('[data-ok]').click();
    await expect(page.locator('.ct-group', { hasText: name })).toHaveCount(0);
  });

  test('rename a group from the sidebar', async ({ page }) => {
    await login(page);
    await gotoContacts(page);
    const name = `${TAG} Team`;
    const renamed = `${TAG} Squad`;

    await page.getByRole('button', { name: 'Add Groups' }).click();
    await page.fill('.dialog input', name);
    await page.click('.dialog button.primary');
    await expect(page.locator('.ct-group', { hasText: name })).toBeVisible();

    const row = page.locator('.ct-nav-row', { hasText: name });
    await row.hover();
    await row.getByRole('button', { name: `Rename ${name}` }).click();
    await page.fill('.dialog input', renamed);
    await page.click('.dialog button.primary');

    await expect(page.locator('.ct-group', { hasText: renamed })).toBeVisible();
    await expect(page.locator('.ct-group', { hasText: name })).toHaveCount(0);
  });

  test('re-importing the same .vcf skips existing contacts', async ({ page }) => {
    await login(page);
    await page.evaluate(() => { history.pushState({}, '', '/cal/settings'); dispatchEvent(new PopStateEvent('popstate')); });
    await page.locator('#st-import').waitFor();

    const vcf = [
      'BEGIN:VCARD', 'VERSION:3.0', `UID:${TAG}-1`, `FN:${TAG} One`, 'EMAIL:one@example.org', 'END:VCARD',
      'BEGIN:VCARD', 'VERSION:3.0', `UID:${TAG}-2`, `FN:${TAG} Two`, 'EMAIL:two@example.org', 'END:VCARD',
    ].join('\r\n') + '\r\n';
    const file = { name: 'import.vcf', mimeType: 'text/vcard', buffer: Buffer.from(vcf) };

    // First import creates both.
    await page.setInputFiles('#st-import', file);
    await expect(page.locator('#st-import-note')).toContainText('Imported 2');

    // Second import of the same file adds nothing, so it skips both.
    await page.setInputFiles('#st-import', file);
    await expect(page.locator('#st-import-note')).toContainText('skipped 2 already up to date');
  });

  test('importing a .vcf keeps the birthday and the other modeled properties', async ({ page, request }) => {
    await login(page);
    await page.evaluate(() => { history.pushState({}, '', '/cal/settings'); dispatchEvent(new PopStateEvent('popstate')); });
    await page.locator('#st-import').waitFor();

    // A vCard 4.0 card as Nextcloud/DAVx5 export it: BDAY in the basic date
    // form with VALUE=DATE. The import used to write only FN, EMAIL, TEL and
    // ORG, so BDAY, N, TITLE, ADR, URL and NOTE were dropped.
    const uid = `${TAG}-bday`;
    const vcf = [
      'BEGIN:VCARD', 'VERSION:4.0', 'PRODID:+//IDN bitfire.at//DAVx5/3.4.0.1-ose ez-vcard/0.11.2',
      `UID:${uid}`, `FN:${TAG} Birthday`, `N:Birthday;${TAG};;;`,
      'TEL;TYPE=cell:+41 79 000 00 00', 'REV;VALUE=DATE-AND-OR-TIME:20240101T120000Z',
      'BDAY;VALUE=DATE:20200130', 'TITLE:Tester', 'NOTE:imported note', 'END:VCARD',
    ].join('\r\n') + '\r\n';
    await page.setInputFiles('#st-import', { name: 'nextcloud.vcf', mimeType: 'text/vcard', buffer: Buffer.from(vcf) });
    await expect(page.locator('#st-import-note')).toContainText('Imported 1');

    // Find the stored card in whichever book the import wrote to.
    const home = '/addressbooks/bob/';
    let stored = '';
    for (const book of (await propfind(request, home)).hrefs.filter(h => h.endsWith('/') && h !== home)) {
      const r = await request.fetch(`${book}${encodeURIComponent(uid)}.vcf`, { headers: auth });
      if (r.ok()) { stored = await r.text(); break; }
    }
    expect(stored).toMatch(/^BDAY:20200130\r?$/m);
    expect(stored).toMatch(new RegExp(`^N:Birthday;${TAG};;;\\r?$`, 'm'));
    expect(stored).toMatch(/^TITLE:Tester\r?$/m);
    expect(stored).toMatch(/^NOTE:imported note\r?$/m);
    expect(stored).toMatch(/^TEL;TYPE=CELL:\+41 79 000 00 00\r?$/im);
    expect(stored).toMatch(/^REV/m);   // unmodeled properties are still kept
  });

  test('re-importing fills in what a stored contact lacks and keeps its edits', async ({ page, request }) => {
    // The contact as an earlier import stored it: no birthday, no title, and
    // a name the user has since edited.
    const home = '/addressbooks/bob/';
    const book = (await propfind(request, home)).hrefs.find(h => h.endsWith('/') && h !== home);
    const uid = `${TAG}-refill`;
    const href = `${book}${uid}.vcf`;
    const put = await request.fetch(href, {
      method: 'PUT', headers: { ...auth, 'Content-Type': 'text/vcard; charset=utf-8' },
      data: ['BEGIN:VCARD', 'VERSION:3.0', `UID:${uid}`, `FN:${TAG} Edited`, `N:Edited;${TAG};;;`,
        'TEL;TYPE=CELL:+41 79 111 11 11', 'END:VCARD'].join('\r\n') + '\r\n',
    });
    expect(put.status()).toBe(201);

    await login(page);
    await page.evaluate(() => { history.pushState({}, '', '/cal/settings'); dispatchEvent(new PopStateEvent('popstate')); });
    await page.locator('#st-import').waitFor();

    // The file still has the old name, and the birthday, title and an email
    // the stored card lacks.
    const vcf = [
      'BEGIN:VCARD', 'VERSION:4.0', `UID:${uid}`, `FN:${TAG} Original`, `N:Original;${TAG};;;`,
      'TEL;TYPE=cell:+41 79 111 11 11', 'EMAIL:refill@example.org',
      'BDAY;VALUE=DATE:20200130', 'TITLE:Tester', 'END:VCARD',
    ].join('\r\n') + '\r\n';
    const file = { name: 'nextcloud.vcf', mimeType: 'text/vcard', buffer: Buffer.from(vcf) };
    await page.setInputFiles('#st-import', file);
    await expect(page.locator('#st-import-note')).toContainText('filled in 1 already present');

    const stored = await (await request.fetch(href, { headers: auth })).text();
    expect(stored).toMatch(/^BDAY:20200130\r?$/m);
    expect(stored).toMatch(/^TITLE:Tester\r?$/m);
    expect(stored).toMatch(/^EMAIL.*:refill@example\.org\r?$/m);
    expect(stored).toMatch(new RegExp(`^FN:${TAG} Edited\\r?$`, 'm'));       // the edit is kept
    expect(stored).not.toContain('Original');
    expect(stored.match(/^TEL/gm)).toHaveLength(1);                           // no doubled phone

    // The same file again has nothing left to add.
    await page.setInputFiles('#st-import', file);
    await expect(page.locator('#st-import-note')).toContainText('skipped 1 already up to date');
  });

  test('exporting an address book or calendar downloads the file', async ({ page, request }) => {
    // A tagged card to find in the export.
    const home = '/addressbooks/bob/';
    const book = (await propfind(request, home)).hrefs.find(h => h.endsWith('/') && h !== home);
    const uid = `${TAG}-export`;
    const put = await request.fetch(`${book}${uid}.vcf`, {
      method: 'PUT', headers: { ...auth, 'Content-Type': 'text/vcard; charset=utf-8' },
      data: ['BEGIN:VCARD', 'VERSION:3.0', `UID:${uid}`, `FN:${TAG} Export`, 'END:VCARD'].join('\r\n') + '\r\n',
    });
    expect(put.status()).toBe(201);

    await login(page);
    await page.evaluate(() => { history.pushState({}, '', '/cal/settings'); dispatchEvent(new PopStateEvent('popstate')); });

    // The download must carry the session's credentials: a plain link to
    // ?export got the server's 401 XML page instead of the file.
    const download = async button => {
      const [dl] = await Promise.all([page.waitForEvent('download'), button.click()]);
      return require('fs').readFileSync(await dl.path(), 'utf8');
    };
    // The card is in one of bob's books; the buttons' order need not match the
    // PROPFIND's, so every book is downloaded.
    const books = page.locator('#st-export button', { hasText: '.vcf' });
    await expect(books.first()).toBeVisible();
    let vcards = '';
    for (let i = 0; i < await books.count(); i++) vcards += await download(books.nth(i));
    expect(vcards).toContain(`FN:${TAG} Export`);
    expect(vcards).not.toContain('NotAuthenticated');

    const ics = await download(page.locator('#st-export button', { hasText: '.ics' }).first());
    expect(ics).toContain('BEGIN:VCALENDAR');
  });

  test('Apple item-grouped emails/phones become editable fields and normalize on save', async ({ page, request }) => {
    // Isolate this in a dedicated tagged book so cleanup only ever removes THIS
    // book — never one of bob's real address books. (removeTagged deletes any
    // book whose path carries the tag.)
    const bookHref = `/addressbooks/bob/${TAG.toLowerCase()}-apple/`;
    const mkcol = await request.fetch(bookHref, {
      method: 'MKCOL', headers: { ...auth, 'Content-Type': 'application/xml; charset=utf-8' },
      data: '<?xml version="1.0" encoding="utf-8"?>' +
        '<d:mkcol xmlns:d="DAV:" xmlns:card="urn:ietf:params:xml:ns:carddav"><d:set><d:prop>' +
        '<d:resourcetype><d:collection/><card:addressbook/></d:resourcetype>' +
        `<d:displayname>${TAG} Apple</d:displayname></d:prop></d:set></d:mkcol>`,
    });
    expect([201, 405]).toContain(mkcol.status());

    // A card exactly as Contacts.app exports it: value + custom label paired
    // under an item group, no TYPE param. (The filename deliberately omits the
    // tag; the card body carries it via FN so per-card cleanup still catches it.)
    const card = [
      'BEGIN:VCARD', 'VERSION:3.0', 'UID:apple-grouped', `FN:${TAG} Apple`, `N:Apple;${TAG};;;`,
      'item1.EMAIL;type=INTERNET;type=pref:grp.home@example.org',
      'item1.X-ABLabel:_$!<Home>!$_',
      'item2.TEL;type=pref:+1 555 909 0009',
      'item2.X-ABLabel:_$!<Mobile>!$_',
      'END:VCARD',
    ].join('\r\n') + '\r\n';
    const cardHref = bookHref + 'apple-grouped.vcf';
    const put = await request.fetch(cardHref, { method: 'PUT', headers: { ...auth, 'Content-Type': 'text/vcard; charset=utf-8' }, data: card });
    expect(put.status(), `PUT ${cardHref}`).toBeLessThan(300);

    await login(page);
    await gotoContacts(page);
    await page.locator('.contact', { hasText: `${TAG} Apple` }).click();

    // The grouped values show as normal Email/Phone lines in the detail card…
    const detail = page.locator('.detail-body');
    await expect(detail).toContainText('grp.home@example.org');
    await expect(detail).toContainText('555 909 0009');

    // …and as editable rows with the label-derived type in the editor.
    await page.click('#cv-edit');
    await expect(page.locator('#cd-emails .mr-val').first()).toHaveValue('grp.home@example.org');
    await expect(page.locator('#cd-emails .mr-type').first()).toHaveValue('HOME');
    await expect(page.locator('#cd-tels .mr-val').first()).toHaveValue('+1 555 909 0009');
    await expect(page.locator('#cd-tels .mr-type').first()).toHaveValue('CELL');

    // Saving re-emits them as plain TYPE-tagged lines; the item-group + X-ABLABEL
    // are gone (no double-write).
    await page.click('#cd-save');
    await page.locator('#cd-save').waitFor({ state: 'hidden' });
    const saved = await (await request.fetch(cardHref, { headers: auth })).text();
    expect(saved).toMatch(/EMAIL;TYPE=INTERNET;TYPE=HOME:grp\.home@example\.org/);
    expect(saved).toMatch(/TEL;TYPE=CELL:\+1 555 909 0009/);
    expect(saved).not.toMatch(/item1\.|item2\.|X-ABLABEL/i);
  });

  // Two tagged books (the slug carries the tag, so the cleanup removes them).
  const bookA = `/addressbooks/bob/${TAG.toLowerCase()}-a/`, bookB = `/addressbooks/bob/${TAG.toLowerCase()}-b/`;
  async function makeBooks(request) {
    for (const [href, name] of [[bookA, `${TAG} A`], [bookB, `${TAG} B`]]) {
      const r = await request.fetch(href, {
        method: 'MKCOL', headers: { ...auth, 'Content-Type': 'application/xml; charset=utf-8' },
        data: `<?xml version="1.0" encoding="utf-8"?><d:mkcol xmlns:d="DAV:" xmlns:card="urn:ietf:params:xml:ns:carddav"><d:set><d:prop>
          <d:resourcetype><d:collection/><card:addressbook/></d:resourcetype><d:displayname>${name}</d:displayname></d:prop></d:set></d:mkcol>`,
      });
      expect(r.status(), `MKCOL ${href}`).toBe(201);
    }
  }
  const cardsIn = async (request, book) => (await propfind(request, book)).hrefs.filter(h => h.endsWith('.vcf'));

  test('the editor picks the address book of a new contact and moves an existing one', async ({ page, request }) => {
    await makeBooks(request);
    const name = `${TAG} Mover`;

    await login(page);
    await gotoContacts(page);

    // New contact from "All Contacts": the picker decides the book.
    await page.click('#ct-add');
    await page.fill('#cd-first', name);
    await page.selectOption('#cd-book', { label: `${TAG} A` });
    await page.click('#cd-save');
    await page.locator('#cd-save').waitFor({ state: 'hidden' });
    await expect.poll(() => cardsIn(request, bookA)).toHaveLength(1);

    // Editing it and choosing the other book moves the card there.
    await page.locator('.contact', { hasText: name }).click();
    await page.click('#cv-edit');
    await expect(page.locator('#cd-book')).toHaveValue(bookA);
    await page.selectOption('#cd-book', { label: `${TAG} B` });
    await page.click('#cd-save');
    await page.locator('#cd-save').waitFor({ state: 'hidden' });
    await expect.poll(() => cardsIn(request, bookB)).toHaveLength(1);
    expect(await cardsIn(request, bookA)).toHaveLength(0);
  });

  test('moving a contact never replaces a copy with the same UID in the target book', async ({ page, request }) => {
    await makeBooks(request);
    // The same UID in both books, edited apart: the situation the migration
    // leaves behind for contacts that lived in two books.
    const uid = `${TAG.toLowerCase()}-dup-uid`;
    const put = (book, fn) => request.fetch(`${book}${uid}.vcf`, {
      method: 'PUT', headers: { ...auth, 'Content-Type': 'text/vcard; charset=utf-8' },
      data: `BEGIN:VCARD\r\nVERSION:3.0\r\nUID:${uid}\r\nFN:${fn}\r\nN:${fn};;;;\r\nEND:VCARD\r\n`,
    });
    expect((await put(bookA, `${TAG} Copy A`)).status()).toBeLessThan(300);
    expect((await put(bookB, `${TAG} Copy B`)).status()).toBeLessThan(300);

    await login(page);
    await gotoContacts(page);
    await page.locator('.contact', { hasText: `${TAG} Copy A` }).click();
    await page.click('#cv-edit');
    await page.fill('#cd-org', 'Edited');
    await page.selectOption('#cd-book', { label: `${TAG} B` });
    await page.click('#cd-save');

    // The edit is kept, the move refused, and the dialog closes rather than
    // offering a re-save that could only fail on the stale ETag.
    await expect(page.locator('#toast')).toContainText('already has a copy of this contact');
    await expect(page.locator('#cd-save')).toHaveCount(0);
    const inA = await (await request.fetch(`${bookA}${uid}.vcf`, { headers: auth })).text();
    const inB = await (await request.fetch(`${bookB}${uid}.vcf`, { headers: auth })).text();
    expect(inA).toContain('ORG:Edited');
    expect(inB).toContain(`FN:${TAG} Copy B`);
    expect(inB).not.toContain('Edited');
  });
});
