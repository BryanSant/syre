import { test, expect } from './fixtures';

/**
 * Anchored popovers (pickers, menus): on a phone a bottom sheet over a scrim, in thumb
 * reach and on screen; a tap on the scrim closes it without reaching the page under it. On
 * a desktop they hang off their trigger. ArrowDown on a trigger opens one.
 */

test.describe('popover presentation', () => {
  test.beforeEach(async ({ page }) => {
    // A phone lands on its inbox at /; the composer's pickers are in the Work view.
    await page.goto('/work');
    await expect(page.locator('[data-testid="chat-view"]')).toBeVisible();
  });

  test('pickers are bottom sheets on a phone and anchored on a desktop', async ({ page, isMobile }) => {
    const chat = page.locator('[data-testid="chat-view"]');
    await chat.getByTestId('new-chat').click();
    const chip = chat.getByTestId('account-chip');
    await expect(chip).toContainText('Mock');
    const viewport = page.viewportSize()!;

    for (const [trigger, panel] of [
      [chip, page.getByRole('menu', { name: 'Agent account' })],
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
    // The Orchestrator's composer has no approval menu: it acts through Syre's tools.
    await expect(chat.getByTestId('approval-chip')).toHaveCount(0);
    await expect(chat.getByTestId('orchestrator-access')).toBeVisible();
    const chip = chat.getByTestId('account-chip');
    await expect(chip).toBeVisible();
    await chip.focus();
    await page.keyboard.press('ArrowDown');
    const menu = page.getByRole('menu', { name: 'Agent account' });
    await expect(menu).toBeVisible();
    // Focus moves into the menu, and back to the trigger when Escape closes it.
    await expect(menu.locator(':focus')).toHaveCount(1);
    await page.keyboard.press('Escape');
    await expect(menu).toBeHidden();
    await expect(chip).toBeFocused();
  });
});
