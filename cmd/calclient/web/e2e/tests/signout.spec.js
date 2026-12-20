const { test, expect } = require('@playwright/test');
const { login } = require('./helpers');

// Signing out starts a fresh page, so nothing of the previous user's stays
// in memory for whoever signs in next in the tab: their delegated calendars
// used to show until a reload (review-2026-12 W11).
test('signing out leaves nothing of the previous session in memory', async ({ page }) => {
  await login(page);
  await page.evaluate(() => { window.__previousSession = true; });
  await page.click('#user-btn');
  await page.click('#signout');
  await expect(page.locator('#login-user')).toBeVisible();
  await expect.poll(() => page.evaluate(() => window.__previousSession === true)).toBe(false);
  // And signing in again works.
  await page.fill('#login-user', 'bob');
  await page.fill('#login-pass', 'bob');
  await page.click('#login-form button');
  await expect(page.locator('#login')).toBeHidden();
});
