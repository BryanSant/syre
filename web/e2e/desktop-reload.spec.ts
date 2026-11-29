import { ChildProcess, spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { expect, test } from '@playwright/test';
import { getFreePort, subscriptionOnlyEnv, waitFor } from './global-setup';

/**
 * The desktop app reloads itself when the hub restarts (`syre setup`, an upgrade):
 * no "reload" prompt in a window that is the app. A browser tab keeps the prompt, and
 * only for a new version. Each run starts its own hub, then a new one on the same port
 * and database.
 */

const repoRoot = path.resolve(__dirname, '..', '..');

function startHub(tmpDir: string, port: number): ChildProcess {
  return spawn(path.join(repoRoot, 'bin', 'syre'), ['serve', '--listen', `127.0.0.1:${port}`, '--db', path.join(tmpDir, 'syre.db')], {
    cwd: repoRoot,
    stdio: 'ignore',
    env: subscriptionOnlyEnv({
      SYRE_HOME: path.join(tmpDir, 'home'),
      SYRED_HOME: path.join(tmpDir, 'home'),
      SYRE_INSTALL_DRY_RUN: '1',
      SYRE_DISABLE_AGENT_DISCOVERY: '1',
    }),
  });
}

async function stopHub(proc: ChildProcess): Promise<void> {
  const exited = new Promise<void>((resolve) => proc.once('exit', () => resolve()));
  proc.kill('SIGTERM');
  await Promise.race([exited, new Promise((r) => setTimeout(r, 8000))]);
  if (proc.exitCode === null) proc.kill('SIGKILL');
}

async function healthy(baseURL: string): Promise<string> {
  let instance = '';
  await waitFor(
    async () => {
      const r = await fetch(`${baseURL}/api/health`);
      if (!r.ok) return false;
      instance = ((await r.json()) as { instance?: string }).instance ?? '';
      return instance !== '';
    },
    15_000,
    'hub health',
  );
  return instance;
}

test.describe('Desktop app reload (hub restart)', () => {
  test.beforeEach(({ isMobile }) => {
    test.skip(isMobile, 'the desktop app has no phone form');
  });

  test('the desktop app reloads itself when it reconnects to a restarted hub', async ({ page }) => {
    test.setTimeout(60_000);
    const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), 'syre-e2e-reload-'));
    const port = await getFreePort();
    const baseURL = `http://127.0.0.1:${port}`;
    let hub = startHub(tmpDir, port);
    try {
      const first = await healthy(baseURL);
      await page.addInitScript(() => {
        if (window.top !== window) return;
        Object.defineProperty(window, '__syreHost', {
          value: Object.freeze({ platform: 'macos', bridge: 'webkit', version: 'e2e' }),
        });
        (window as unknown as Record<string, unknown>)['webkit'] = { messageHandlers: { syre: { postMessage() {} } } };
      });
      const key = /recovery_key:\s*(\S+)/.exec(fs.readFileSync(path.join(tmpDir, 'syre-tokens.yaml'), 'utf8'))?.[1] ?? '';
      await page.goto(baseURL);
      await page.getByRole('button', { name: 'Use recovery key' }).click();
      await page.locator('#token').fill(key);
      await page.getByRole('button', { name: 'Sign In' }).click();
      await expect(page.locator('#token')).toBeHidden();
      // Something only this page load has.
      await page.evaluate(() => ((window as unknown as Record<string, unknown>)['__beforeRestart'] = true));

      const reloaded = page.waitForEvent('load', { timeout: 30_000 });
      await stopHub(hub);
      hub = startHub(tmpDir, port);
      const second = await healthy(baseURL);
      expect(second).not.toBe(first);

      // The socket reconnects, sees another instance and reloads the page on its own:
      // a new page load, without the marker, and no prompt was shown.
      await reloaded;
      expect(await page.evaluate(() => (window as unknown as Record<string, unknown>)['__beforeRestart'] === true)).toBe(false);
      await expect(page.getByText('reload', { exact: false }).filter({ has: page.locator('button') })).toHaveCount(0);
      await expect(page.getByTestId('open-palette')).toBeVisible();
    } finally {
      await stopHub(hub);
      fs.rmSync(tmpDir, { recursive: true, force: true });
    }
  });
});
