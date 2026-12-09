import { test, expect } from './fixtures';

// Check for Updates… (SYR-AXR9K): the dialog opens from ⌘K, Settings and the /updates
// deep link, and checks at once. The e2e hub reads an empty local release site, so the
// check says no release is published.

test.skip(({ isMobile }) => isMobile, 'desktop palette and Settings');

test.describe('Check for Updates', () => {
  test('opens from the command palette and checks at once', async ({ page }) => {
    await page.goto('/work');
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

  test('the /updates deep link opens it over Command', async ({ page, env }) => {
    await page.goto('/work');
    await page.goto('/updates');
    await expect(page.getByRole('dialog', { name: 'Software update' })).toBeVisible();
    await expect(page).toHaveURL(/\/work$/);
  });

  test('Settings has a Software update row that opens it', async ({ page }) => {
    await page.goto('/work');
    await page.getByTestId('nav-settings').click();
    await page.getByTestId('settings-check-updates').click();
    await expect(page.getByRole('dialog', { name: 'Software update' })).toBeVisible();
  });
});
