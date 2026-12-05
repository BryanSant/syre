import fs from 'node:fs';
import { expect, Page, test } from '@playwright/test';
import { E2E_STATE_FILE } from './global-setup';

// Check for Updates… (SYR-AXR9K): the dialog opens from ⌘K, Settings and the /updates
// deep link, and checks at once. The e2e hub reads an empty local release site, so the
// check says no release is published.

interface E2EEnv {
  baseURL: string;
  adminToken: string;
}

function loadEnv(): E2EEnv {
  return JSON.parse(fs.readFileSync(E2E_STATE_FILE, 'utf8')) as E2EEnv;
}

async function signIn(page: Page, env: E2EEnv, path = '/'): Promise<void> {
  await page.goto(`${env.baseURL}${path}`);
  await page.getByRole('button', { name: 'Use recovery key' }).click();
  await page.locator('#token').fill(env.adminToken);
  await page.getByRole('button', { name: 'Sign In' }).click();
  await expect(page.locator('#token')).toBeHidden();
}

test.skip(({ isMobile }) => isMobile, 'desktop palette and Settings');

test.describe('Check for Updates', () => {
  test('opens from the command palette and checks at once', async ({ page }) => {
    const env = loadEnv();
    await signIn(page, env, '/work');
    await page.getByTestId('open-palette').click();
    await page.getByRole('option', { name: /Check for Updates/ }).click();
    const dialog = page.getByRole('dialog', { name: 'Software update' });
    await expect(dialog).toBeVisible();
    await expect(dialog.getByTestId('update-current')).toContainText('is running');
    await expect(dialog.getByTestId('update-state')).toContainText('No Syre release has been published');
    // The machine of the e2e fleet is listed, on the hub's version.
    await expect(dialog.getByTestId('update-machines')).toBeVisible();
    await dialog.getByTestId('update-settings-toggle').click();
    await expect(dialog.getByTestId('update-settings')).toContainText('Interrupted chats continue on their own');
    await dialog.getByRole('button', { name: 'Done' }).click();
    await expect(dialog).toBeHidden();
  });

  test('the /updates deep link opens it over Command', async ({ page }) => {
    const env = loadEnv();
    await signIn(page, env, '/work');
    await page.goto(`${env.baseURL}/updates`);
    await expect(page.getByRole('dialog', { name: 'Software update' })).toBeVisible();
    await expect(page).toHaveURL(/\/work$/);
  });

  test('Settings has a Software update row that opens it', async ({ page }) => {
    const env = loadEnv();
    await signIn(page, env, '/work');
    await page.getByTestId('nav-settings').click();
    await page.getByTestId('settings-check-updates').click();
    await expect(page.getByRole('dialog', { name: 'Software update' })).toBeVisible();
  });
});
