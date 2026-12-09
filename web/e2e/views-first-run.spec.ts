import { ChildProcess, spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { expect, Page, test } from '@playwright/test';
import { getFreePort, keepOutput, repoBinary, stopProcess, subscriptionOnlyEnv, waitFor } from './global-setup';

/**
 * First run in the mode UI: a fresh hub (no machines) opens Add Machine over Command's
 * welcome (never a blank screen behind it); "Add this machine" uses the hub's auto-start
 * (SYRE_INSTALL_DRY_RUN keeps it from registering a real service: the daemon runs as the
 * hub's child and dies with it); its mock agent brings subscriptions, so Add Agent stays
 * closed. A phone gets the inbox with an Add a machine card. Each test has its own empty hub.
 */

interface Hub {
  baseURL: string;
  proc: ChildProcess;
  tmpDir: string;
}

const ADMIN = 'modes-first-run-admin';

async function startHub(): Promise<Hub> {
  const repoRoot = path.resolve(import.meta.dirname, '..', '..');
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), 'syre-fr-'));
  const work = path.join(tmpDir, 'work');
  fs.mkdirSync(work);
  const port = await getFreePort();
  const baseURL = `http://127.0.0.1:${port}`;
  // Its output is drained: a pipe nobody reads fills up and blocks the hub on its next
  // log line.
  const proc = keepOutput(spawn(
    repoBinary(repoRoot, 'syre'),
    ['serve', '--listen', `127.0.0.1:${port}`, '--db', path.join(tmpDir, 'syre.db'), '--recovery-key', ADMIN],
    {
      cwd: repoRoot,
      stdio: ['ignore', 'pipe', 'pipe'],
      env: subscriptionOnlyEnv({
        SYRE_HOME: path.join(tmpDir, 'home'),
        SYRED_HOME: path.join(tmpDir, 'home'),
        SYRE_INSTALL_DRY_RUN: '1',
        SYRE_DISABLE_AGENT_DISCOVERY: '1',
        // The daemon the hub starts for "Add this machine" inherits these: an empty
        // workspace, never the developer's ~/src (its repositories would open the
        // project onboarding wizard over the page).
        SYRE_ALLOWED_ROOTS: work,
        SYRE_CHECKOUT_ROOTS: work,
      }),
    },
  ), 'first-run hub');
  // A fresh hub on a loaded machine can take a while to answer (a new database, the
  // binary scanned on first start).
  await waitFor(async () => (await fetch(`${baseURL}/api/health`)).ok, 30_000, 'modes first-run hub /api/health').catch(
    async (err) => {
      await stopProcess(proc);
      throw err;
    },
  );
  return { baseURL, proc, tmpDir };
}

async function stopHub(hub: Hub): Promise<void> {
  await stopProcess(hub.proc);
  await fs.promises.rm(hub.tmpDir, { recursive: true, force: true, maxRetries: 10, retryDelay: 200 });
}

async function login(page: Page, hub: Hub): Promise<void> {
  await page.goto(hub.baseURL, { waitUntil: 'networkidle' });
  // Signed out, the login page offers pairing; the recovery key is the fallback.
  await page.getByRole('button', { name: 'Use recovery key' }).click();
  await page.locator('#token').fill(ADMIN);
  await page.getByRole('button', { name: 'Sign In' }).click();
  await expect(page.locator('#token')).toBeHidden();
}

/** First run opens Add Machine by itself; closing it dismisses setup. */
async function closeFirstRunMachines(page: Page): Promise<void> {
  const dialog = page.getByRole('dialog');
  await expect(dialog.getByRole('heading', { name: /Add (your first|a) machine/ })).toBeVisible();
  await dialog.getByRole('button', { name: 'Close dialog', exact: true }).click();
  await expect(page.getByRole('dialog')).toHaveCount(0);
}

async function api<T>(page: Page, url: string): Promise<T> {
  return page.evaluate(async (u) => {
    const res = await fetch(u, { credentials: 'same-origin' });
    return (await res.json()) as T;
  }, url) as Promise<T>;
}

test.describe('Mode UI first run', () => {
  let hub: Hub;

  test.beforeEach(async () => {
    hub = await startHub();
  });

  test.afterEach(async () => {
    if (hub) await stopHub(hub);
  });

  test('desktop: Command welcomes, adds this machine, then the orchestrator chat takes over', async ({ page, isMobile }) => {
    test.skip(isMobile, 'desktop first run');
    await login(page, hub);
    await expect(page).toHaveURL(/\/work$/);
    await closeFirstRunMachines(page);
    const welcome = page.getByTestId('first-run');
    await expect(welcome.getByRole('heading', { name: 'Welcome to Syre' })).toBeVisible();
    await expect(page.getByTestId('fleet-state')).toHaveText('FLEET: no machines yet');
    // The side panels explain what will appear there; the composer waits for a machine.
    await expect(page.getByTestId('queue-empty')).toContainText('Every agent session on your machines');
    await expect(page.getByTestId('decisions-rail')).toContainText('Ask about this');
    await expect(page.getByTestId('first-run-composer')).toBeDisabled();
    await expect(page.getByTestId('pause-everything')).toHaveCount(0);

    await expect(page.getByTestId('first-run-local')).toHaveText(/Will start syred/);
    await page.getByTestId('first-run-add-local').click();
    await expect(page.getByTestId('first-run-online')).toContainText(`${os.hostname()} is online`, { timeout: 20_000 });
    // Icon and text sit on one line (the icon used to break the line before the text).
    expect(
      await page.getByTestId('first-run-online').evaluate((el) => {
        const icon = el.querySelector('[data-testid="icon"]')!.getBoundingClientRect();
        const text = el.querySelector('span:not([data-testid="icon"])')!.getBoundingClientRect();
        const mid = icon.top + icon.height / 2;
        return mid > text.top && mid < text.bottom && text.height < 2 * icon.height + 8;
      }),
    ).toBe(true);
    await expect(page.getByTestId('first-run-composer')).toBeEnabled();
    await expect(page.getByTestId('pause-everything')).toBeVisible();

    await page.getByTestId('first-run-composer').fill('Summarize what is running');
    await page.getByTestId('first-run-composer').press('Enter');
    const chat = page.locator('[data-testid="chat-view"]');
    await expect(chat).toBeVisible();
    await expect(chat.getByTestId('composer-input')).toHaveValue('Summarize what is running');
    await expect(page.getByTestId('first-run')).toHaveCount(0);

    // The hub runs the daemon itself ("local" launch); setup is complete, so a reload goes
    // straight to the orchestrator chat with no welcome and no Add Machine dialog.
    const fleet = await api<{ workers: Array<{ status: string; launch?: string }> }>(page, '/api/fleet');
    expect(fleet.workers).toHaveLength(1);
    expect(fleet.workers[0]).toMatchObject({ status: 'online', launch: 'local' });
    await page.reload({ waitUntil: 'networkidle' });
    await expect(page.locator('[data-testid="chat-view"]')).toBeVisible();
    await expect(page.getByTestId('first-run')).toHaveCount(0);
    await expect(page.getByRole('dialog')).toHaveCount(0);
  });

  test('desktop: closing Add Machine leaves a control-plane-only hub; the welcome stays, the dialog does not reopen', async ({ page, isMobile }) => {
    test.skip(isMobile, 'desktop first run');
    await login(page, hub);
    await closeFirstRunMachines(page);
    await expect(page.getByTestId('first-run')).toBeVisible();

    await expect.poll(async () => (await api<{ needs_setup: boolean }>(page, '/api/setup')).needs_setup).toBe(false);
    await page.reload({ waitUntil: 'networkidle' });
    // Never a blank screen: with no machines Command still welcomes, and nothing pops up.
    await expect(page.getByTestId('first-run').getByRole('heading', { name: 'Welcome to Syre' })).toBeVisible();
    await expect(page.getByRole('dialog')).toHaveCount(0);
    expect((await api<{ workers: unknown[] }>(page, '/api/fleet')).workers).toHaveLength(0);
  });

  test('phone: the inbox explains itself and offers Add a machine, never a blank screen', async ({ page, isMobile }) => {
    test.skip(!isMobile, 'phone first run');
    await login(page, hub);
    await expect(page).toHaveURL(/\/inbox$/);
    await closeFirstRunMachines(page);
    await expect(page.getByTestId('mobile-fleet-state')).toHaveText('FLEET: no machines');
    await expect(page.getByRole('button', { name: 'Add a machine' })).toBeVisible();
    await expect(page.getByTestId('mobile-pause')).toHaveCount(0);
    await page.getByRole('button', { name: 'Add a machine' }).click();
    await expect(page.getByRole('dialog')).toBeVisible();
  });
});
