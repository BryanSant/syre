import fs from 'node:fs';
import path from 'node:path';
import type { Page } from '@playwright/test';
import { expect, test } from './fixtures';

/**
 * Settings → Editor (SYR-1KFC1, SYR-X4DDA), against the suite's hub: the browser is on the
 * hub's machine, so it picks the editor the hub starts, including a custom command. The
 * hub's own machine has no SSH host row (its files open directly). Nothing is opened here:
 * that would start a real editor; the Go tests cover the opens with a fake launcher.
 * Set SYRE_SHOTS_DIR to save screenshots.
 */

interface EditorSettings {
  app: string;
  command: string;
  local: boolean;
  resolved: { kind: string; name: string };
  machines: { worker_id: string; local: boolean }[];
}

async function shot(page: Page, name: string): Promise<void> {
  const dir = process.env['SYRE_SHOTS_DIR'];
  if (!dir) return;
  fs.mkdirSync(dir, { recursive: true });
  await page.screenshot({ path: path.join(dir, name) });
}

test.use({ serviceWorkers: 'block' });

test.skip(({ isMobile }) => isMobile, 'desktop Settings');

test('Settings → Editor picks the editor the hub opens files in', async ({ page, env, api }) => {
  await page.goto('/work');
  await expect(page.locator('[data-testid="chat-view"]')).toBeVisible();

  const before = await api<EditorSettings>('GET', '/api/settings/editor');
  expect(before.local).toBe(true);
  try {
    await page.getByRole('button', { name: 'Settings' }).click();
    await expect(page.getByTestId('settings-nav')).toBeVisible();
    await page.getByTestId('settings-nav').getByRole('button', { name: 'Editor' }).click();
    const sec = page.getByTestId('settings-editor');
    await expect(sec).toBeVisible();
    await expect(sec.getByTestId('editor-app').locator('option').first()).toHaveText(/^Automatic \(/);
    await expect(sec.getByTestId(`editor-machine-${env.workerId}`)).toHaveCount(0);

    await sec.getByTestId('editor-app').selectOption('system');
    await sec.getByTestId('editor-save').click();
    await expect(sec.getByTestId('editor-resolved')).toHaveText('Opens in the system default app');
    // With no editor installed (CI), Automatic already reads so: wait for the save itself.
    await expect.poll(async () => (await api<EditorSettings>('GET', '/api/settings/editor')).app).toBe('system');

    await sec.getByTestId('editor-app').selectOption('custom');
    await sec.getByTestId('editor-command').fill('myedit --goto {path}:{line}');
    await sec.getByTestId('editor-save').click();
    await expect(sec.getByTestId('editor-resolved')).toHaveText('Opens in your editor command');
    await shot(page, 'settings-editor.png');

    const saved = await api<EditorSettings>('GET', '/api/settings/editor');
    expect(saved.app).toBe('custom');
    expect(saved.command).toBe('myedit --goto {path}:{line}');
  } finally {
    await api('PUT', '/api/settings/editor', { app: before.app === 'custom' ? 'auto' : before.app });
  }
});
