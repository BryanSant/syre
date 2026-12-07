import fs from 'node:fs';
import { expect, Page, test } from '@playwright/test';
import { E2E_STATE_FILE } from './global-setup';

/**
 * Anchored popovers (pickers, menus): on a phone a bottom sheet over a scrim, in thumb
 * reach and on screen; a tap on the scrim closes it without reaching the page under it. On
 * a desktop they hang off their trigger. ArrowDown on a trigger opens one.
 */

interface E2EEnv {
  baseURL: string;
  adminToken: string;
}

function loadEnv(): E2EEnv {
  return JSON.parse(fs.readFileSync(E2E_STATE_FILE, 'utf8')) as E2EEnv;
}

async function signIn(page: Page, env: E2EEnv): Promise<void> {
  await page.goto(`${env.baseURL}/work`);
  await page.getByRole('button', { name: 'Use recovery key' }).click();
  await page.locator('#token').fill(env.adminToken);
  await page.getByRole('button', { name: 'Sign In' }).click();
  await expect(page.locator('#token')).toBeHidden();
  await expect(page.locator('[data-testid="chat-view"]')).toBeVisible();
}

test.describe('popover presentation', () => {
  test.beforeEach(async ({ page }) => {
    await signIn(page, loadEnv());
  });

  test('pickers are bottom sheets on a phone and anchored on a desktop', async ({ page, isMobile }) => {
    const chat = page.locator('[data-testid="chat-view"]');
    await chat.getByTestId('new-chat').click();
    const chip = chat.getByTestId('account-chip');
    await expect(chip).toContainText('Mock');
    const viewport = page.viewportSize()!;

    for (const [trigger, panel] of [
      [chip, page.getByRole('menu', { name: 'Agent account' })],
      [chat.getByTestId('approval-chip'), page.getByRole('menu', { name: 'Approval mode' })],
      [chat.getByTestId('model-trigger'), page.getByRole('dialog', { name: 'Model and effort' })],
    ] as const) {
      await trigger.click();
      await expect(panel).toBeVisible();
      // Measure where it settles, not mid fly-in.
      await panel.evaluate((el) => Promise.all(el.getAnimations().map((a) => a.finished)));
      const box = (await panel.boundingBox())!;
      if (isMobile) {
        // A sheet: 8px from the sides and the bottom (no safe area in the emulator).
        expect(Math.round(box.x)).toBe(8);
        expect(Math.round(box.width)).toBe(viewport.width - 16);
        expect(Math.round(box.y + box.height)).toBe(viewport.height - 8);
        // A tap on the scrim closes it and reaches nothing under it.
        const before = page.url();
        await page.mouse.click(viewport.width / 2, 20);
        await expect(panel).toBeHidden();
        expect(page.url()).toBe(before);
      } else {
        // Anchored: narrower than the window, near its trigger.
        expect(box.width).toBeLessThan(viewport.width / 2);
        const t = (await trigger.boundingBox())!;
        expect(Math.abs(box.y + box.height - t.y)).toBeLessThan(40);
        await page.keyboard.press('Escape');
        await expect(panel).toBeHidden();
      }
    }
  });

  test('ArrowDown on a menu trigger opens the menu', async ({ page }) => {
    const chat = page.locator('[data-testid="chat-view"]');
    await chat.getByTestId('new-chat').click();
    const approval = chat.getByTestId('approval-chip');
    await expect(approval).toBeVisible();
    await approval.focus();
    await page.keyboard.press('ArrowDown');
    const menu = page.getByRole('menu', { name: 'Approval mode' });
    await expect(menu).toBeVisible();
    // Focus moves into the menu, and back to the trigger when Escape closes it.
    await expect(menu.locator(':focus')).toHaveCount(1);
    await page.keyboard.press('Escape');
    await expect(menu).toBeHidden();
    await expect(approval).toBeFocused();
  });
});
