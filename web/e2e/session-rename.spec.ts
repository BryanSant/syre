import { expect, test } from './fixtures';

test.skip(({ isMobile }) => isMobile, 'tabs and the Work Pipeline rail are the desktop Work view');

/**
 * A chat has one title. Renamed from its tab's menu or from its Work Pipeline row's menu, the
 * other one shows the new title too.
 */
test('a session renamed on its tab or its Work Pipeline row has the new title in both', async ({ page, api }) => {
  const chat = await api<{ id: string; sid: string }>('POST', '/api/chats', { title: 'Rename me', agent: 'mock' });
  try {
    await page.goto(`/work/${chat.sid}`);
    const tab = page.locator(`[data-tab="${chat.sid}"]`);
    const row = page.locator(`.sy-pipeline-line[data-work-item="${chat.sid}"]`);
    const menu = page.getByRole('menu', { name: 'Context menu' });
    await expect(tab).toContainText('Rename me');
    await expect(row).toContainText('Rename me');

    // From the tab.
    await tab.click({ button: 'right' });
    await menu.getByRole('menuitem', { name: 'Rename' }).click();
    const tabInput = page.getByTestId('tab-rename-input');
    await expect(tabInput).toBeFocused();
    await tabInput.fill('From the tab');
    await tabInput.press('Enter');
    await expect(tab).toContainText('From the tab');
    await expect(row).toContainText('From the tab');

    // From the Work Pipeline row.
    await row.click({ button: 'right' });
    await menu.getByRole('menuitem', { name: 'Rename' }).click();
    const rowInput = row.getByTestId('line-rename-input');
    await expect(rowInput).toBeFocused();
    await expect(rowInput).toHaveValue('From the tab');
    await rowInput.fill('From the queue');
    await rowInput.press('Enter');
    await expect(rowInput).toHaveCount(0);
    await expect(row).toContainText('From the queue');
    await expect(tab).toContainText('From the queue');

    // Escape leaves the title as it was.
    await row.click({ button: 'right' });
    await menu.getByRole('menuitem', { name: 'Rename' }).click();
    await rowInput.fill('Never mind');
    await rowInput.press('Escape');
    await expect(rowInput).toHaveCount(0);
    await expect(row).toContainText('From the queue');
    expect((await api<{ title: string }>('GET', `/api/chats/${chat.id}`)).title).toBe('From the queue');
  } finally {
    await api('DELETE', `/api/chats/${chat.id}`).catch(() => undefined);
  }
});
