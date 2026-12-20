// End-to-end test for editing an event's meeting link. The in-place save
// paths didn't write URL, so a changed or cleared link was dropped while the
// toast said "Saved." (review-2026-12 W6).
const { test, expect } = require('@playwright/test');
const { login, deleteEventsContaining } = require('./helpers');

const TAG = 'link-e2e-';

test.afterEach(async ({ request }) => {
  await deleteEventsContaining(request, TAG);
});

const pad = n => String(n).padStart(2, '0');
const todayYMD = () => {
  const d = new Date();
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}`;
};

async function showMore(page) {
  const more = page.locator('#ev-more');
  if (await more.isVisible()) await more.click();
}
async function save(page) {
  await page.click('#ev-save');
  await expect(page.locator('#ev-title')).toHaveCount(0);
}
async function reopen(page, title) {
  await page.locator('.chip', { hasText: title }).first().click();
  await page.click('#ed-edit');
  await expect(page.locator('#ev-title')).toBeVisible();
  await showMore(page);
}

test('a changed or cleared meeting link is saved', async ({ page }) => {
  await login(page);
  const title = TAG + Date.now();
  const ymd = todayYMD();
  await page.click('#new-event');
  await page.fill('#ev-title', title);
  await page.fill('#ev-start', ymd);
  await page.fill('#ev-start-time', '11:00');
  await page.fill('#ev-end', ymd);
  await page.fill('#ev-end-time', '11:30');
  await showMore(page);
  await page.fill('#ev-url', 'https://meet.example/first');
  await save(page);

  await reopen(page, title);
  await expect(page.locator('#ev-url')).toHaveValue('https://meet.example/first');
  await page.fill('#ev-url', 'https://meet.example/second');
  await save(page);

  await page.reload();
  await reopen(page, title);
  await expect(page.locator('#ev-url')).toHaveValue('https://meet.example/second');
  await page.fill('#ev-url', '');
  await save(page);

  await page.reload();
  await reopen(page, title);
  await expect(page.locator('#ev-url')).toHaveValue('');
});
