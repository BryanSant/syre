import fs from 'node:fs';
import { expect, Page, test } from '@playwright/test';
import { E2E_STATE_FILE } from './global-setup';

interface E2EEnv {
  baseURL: string;
  adminToken: string;
}

function loadEnv(): E2EEnv {
  return JSON.parse(fs.readFileSync(E2E_STATE_FILE, 'utf8')) as E2EEnv;
}

type Posted = { type: string; [k: string]: unknown };

async function asDesktopApp(page: Page): Promise<void> {
  await page.addInitScript(() => {
    if (window.top !== window) return;
    const w = window as unknown as Record<string, unknown>;
    const posted: unknown[] = [];
    w['__posted'] = posted;
    Object.defineProperty(window, '__syreHost', {
      value: Object.freeze({ platform: 'macos', bridge: 'webkit', version: 'e2e' }),
    });
    w['webkit'] = {
      messageHandlers: {
        syre: {
          postMessage(json: string) {
            const msg = JSON.parse(json);
            posted.push(msg);
            if (msg.type === 'permission' || msg.type === 'requestPermission') {
              setTimeout(() =>
                window.dispatchEvent(
                  new CustomEvent('syrehost', {
                    detail: { type: 'permission', id: msg.id, state: 'granted' },
                  }),
                ),
              );
            }
          },
        },
      },
    };
  });
}

async function posted(page: Page): Promise<Posted[]> {
  return page.evaluate(() => (window as unknown as { __posted: Posted[] }).__posted.slice());
}

test.describe('Custom Syre context menu (SYR-434MH / SYR-18NWS)', () => {
  test.beforeEach(({ isMobile }) => {
    test.skip(isMobile, 'right-click context menu is desktop-only');
  });

  test('renders custom edit menu on inputs, posts native paste on macOS, and renders tab context menu', async ({
    page,
  }) => {
    const env = loadEnv();
    await asDesktopApp(page);
    await page.goto(env.baseURL);

    // Right-click inside the recovery key input
    await page.getByRole('button', { name: 'Use recovery key' }).click();
    const tokenInput = page.locator('#token');
    await tokenInput.fill('sample-text');
    await tokenInput.click({ button: 'right' });

    const menu = page.getByRole('menu', { name: 'Context menu' });
    await expect(menu).toBeVisible();
    await expect(menu.getByRole('menuitem', { name: /Cut/ })).toBeVisible();
    await expect(menu.getByRole('menuitem', { name: /Copy/ })).toBeVisible();
    await expect(menu.getByRole('menuitem', { name: /Paste/ })).toBeVisible();
    await expect(menu.getByRole('menuitem', { name: /Select All/ })).toBeVisible();

    // Clicking Paste on macOS desktop app posts native paste bridge message
    await menu.getByRole('menuitem', { name: /Paste/ }).click();
    await expect(menu).toBeHidden();
    expect(await posted(page)).toContainEqual({ type: 'paste' });

    // Reopen and verify Escape dismisses
    await tokenInput.click({ button: 'right' });
    await expect(menu).toBeVisible();
    await page.keyboard.press('Escape');
    await expect(menu).toBeHidden();

    // Sign in and verify domain context menu on Command tab
    await tokenInput.fill(env.adminToken);
    await page.getByRole('button', { name: 'Sign In' }).click();
    await expect(tokenInput).toBeHidden();

    const execTab = page.locator('[data-tab="orchestrator"]');
    await expect(execTab).toBeVisible({ timeout: 15_000 });
    await execTab.click({ button: 'right' });

    await expect(menu).toBeVisible();
    await expect(menu.getByRole('menuitem', { name: /Copy Title/ })).toBeVisible();

    // Verify viewport clamping (panel stays inside viewport)
    const box = await menu.boundingBox();
    const vp = page.viewportSize()!;
    expect(box).not.toBeNull();
    expect(box!.x).toBeGreaterThanOrEqual(0);
    expect(box!.y).toBeGreaterThanOrEqual(0);
    expect(box!.x + box!.width).toBeLessThanOrEqual(vp.width);
    expect(box!.y + box!.height).toBeLessThanOrEqual(vp.height);

    // Click outside dismisses
    await page.mouse.click(vp.width - 10, vp.height - 10);
    await expect(menu).toBeHidden();
  });
});
