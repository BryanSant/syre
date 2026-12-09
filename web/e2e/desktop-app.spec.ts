import type { Page } from '@playwright/test';
import { expect, test } from './fixtures';

/**
 * The desktop app (SYR-MAZXQ): the same UI inside the OS's web view, which injects
 * window.__syreHost and a message channel before page scripts run. These tests stand
 * in for the app with an init script that records what the page posts and answers
 * permission questions, as the WebKit hosts (macOS, Linux) do.
 */

type Posted = { type: string; [k: string]: unknown };

/** Makes the page the desktop app's window: a fake host on the WebKit bridge. */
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
    // The window is in the background, so the hub sends it notifications.
    document.hasFocus = () => false;
  });
}

async function posted(page: Page): Promise<Posted[]> {
  return page.evaluate(() => (window as unknown as { __posted: Posted[] }).__posted.slice());
}

async function openDevices(page: Page): Promise<void> {
  await page.getByRole('button', { name: 'Settings' }).click();
  await page.getByTestId('settings-devices').click();
  await expect(page.getByRole('heading', { name: 'Devices' })).toBeVisible();
}

test.describe('Desktop app (SYR-MAZXQ)', () => {
  test.beforeEach(({ isMobile }) => {
    test.skip(isMobile, 'the desktop app has no phone form');
  });

  test('registers no service worker; a browser still gets the installable PWA', async ({
    page,
    browser,
    env,
  }) => {
    test.setTimeout(60_000);
    await asDesktopApp(page);
    await page.goto('/');
    await expect(page.locator('#root')).not.toBeEmpty();

    // The PWA is unchanged in a browser: the manifest is linked and served.
    const ctx = await browser.newContext();
    const tab = await ctx.newPage();
    await tab.goto(env.baseURL);
    const href = await tab.locator('link[rel="manifest"]').getAttribute('href');
    expect(href).toBeTruthy();
    const res = await tab.request.get(new URL(href!, env.baseURL).toString());
    expect(res.ok()).toBe(true);
    expect((await res.json()).display).toBe('standalone');
    // And the browser registers the service worker the app leaves out.
    await expect
      .poll(
        async () =>
          tab.evaluate(async () => (await navigator.serviceWorker.getRegistrations()).length),
        {
          timeout: 40_000,
        },
      )
      .toBeGreaterThan(0);
    await ctx.close();

    // The desktop window loaded first, so it has had at least as long as the browser
    // took to register one: it has none (asserted only now, so it can fail).
    expect(
      await page.evaluate(async () => (await navigator.serviceWorker.getRegistrations()).length),
    ).toBe(0);
  });

  test('notifications come from the hub over the socket and open the session', async ({ page, env, api }) => {
    await asDesktopApp(page);
    await page.goto('/');
    await openDevices(page);
    const box = page.getByTestId('push-settings');
    await expect(box).toContainText('while the Syre app runs');
    await expect(box.getByTestId('push-install-first')).toHaveCount(0);
    await box.getByTestId('push-enable').click();
    await expect(box.getByTestId('push-test')).toBeVisible();
    expect((await posted(page)).map((m) => m.type)).toContain('requestPermission');

    // The test button goes through the hub and comes back as a native notification.
    await box.getByTestId('push-test').click();
    await expect(box.getByTestId('push-test-result')).toContainText('Sent');
    await expect
      .poll(async () =>
        (await posted(page)).find((m) => m.type === 'notify' && m['title'] === 'Syre'),
      )
      .toBeTruthy();

    // A session that waits: the hub's notification carries its path, and a click
    // (the host's "open" event) shows it in the window.
    const res = await api<{ task_id: string }>('POST', '/api/tasks', {
      worker_selector: { worker_id: env.workerId },
      agent: 'mock',
      repo_path: env.workdir,
      prompt: 'Desktop notify\nWAIT_INPUT',
      mode: 'interactive',
      origin: 'orchestrator',
    });
    let note: Posted | undefined;
    await expect
      .poll(
        async () => {
          note = (await posted(page)).find(
            (m) =>
              m.type === 'notify' &&
              typeof m['url'] === 'string' &&
              (m['url'] as string).startsWith('/work/'),
          );
          return !!note;
        },
        { timeout: 20_000 },
      )
      .toBe(true);
    expect(res.task_id).toBeTruthy();
    await page.keyboard.press('Escape');
    await page.evaluate((url) => {
      window.dispatchEvent(new CustomEvent('syrehost', { detail: { type: 'open', url } }));
    }, note!['url'] as string);
    await expect(page).toHaveURL(new RegExp(`${note!['url'] as string}$`));
    // Nothing the page posts names another origin.
    for (const m of await posted(page)) {
      if (m.type === 'notify') expect(String(m['url'])).toMatch(/^\/(?!\/)/);
    }
  });
});
