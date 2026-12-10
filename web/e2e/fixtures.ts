import fs from 'node:fs';
import { test as base, expect, type Locator, type Page } from '@playwright/test';
import { E2E_AUTH_FILE, E2E_STATE_FILE } from './global-setup';

/**
 * The one way a spec reaches the suite's hub: `import { test, expect } from './fixtures'`.
 *
 * Every test starts signed in (the session global-setup made with the recovery key, as
 * storageState), with `baseURL` set to the hub, so `page.goto('/work')` lands in the app.
 * A test of the sign-in page itself opts out with `test.use({ storageState: SIGNED_OUT })`
 * and signs in through the page with `signIn`.
 */

/** What global-setup wrote about the suite's hub and its one machine. */
export interface E2EEnv {
  baseURL: string;
  adminToken: string;
  workerName: string;
  workerId: string;
  workerSid: string;
  /** The machine's checkout root. */
  workdir: string;
  /** Where specs create the git repositories they dispatch into (an allowed root). */
  reposDir: string;
  syredBin: string;
  repoRoot: string;
  tmpDir: string;
}

let cached: E2EEnv | undefined;

/** The suite's hub (read once; global-setup writes it before any spec runs). */
export function loadEnv(): E2EEnv {
  cached ??= JSON.parse(fs.readFileSync(E2E_STATE_FILE, 'utf8')) as E2EEnv;
  return cached;
}

/** A browser that has never signed in. */
export const SIGNED_OUT = { cookies: [], origins: [] };

/** A JSON call to the hub as the signed-in browser (its session cookie); an empty answer is undefined. */
export type Api = <T = unknown>(method: string, urlPath: string, body?: unknown) => Promise<T>;

/** Signs in through the login page with the recovery key, at a route (for a signed-out test). */
export async function signIn(page: Page, at = '/', key = loadEnv().adminToken): Promise<void> {
  await page.goto(at);
  await page.getByRole('button', { name: 'Use recovery key' }).click();
  await page.locator('#token').fill(key);
  await page.getByRole('button', { name: 'Sign In' }).click();
  await expect(page.locator('#token')).toBeHidden();
}

/**
 * Opens a fresh new-chat draft in the Work view's chat with a mock account selected
 * ("mock2" by default: never exhausted).
 */
export async function newChat(page: Page, accountId: 'mock' | 'mock2' = 'mock2'): Promise<Locator> {
  const chat = page.locator('[data-testid="chat-view"]');
  const chip = chat.getByTestId('account-chip');
  // New chat makes the session on the hub with the composer's account; clicked before the
  // page knows the accounts (just after a page.goto), it opens a draft instead, which has
  // no session and so no status. The chip names an account once they are known.
  await expect(chip).toContainText('Mock');
  await chat.getByTestId('new-chat').click();
  // The page opens on the last chat, whose turn (the previous test's) may still be running:
  // the new chat is then queued until it ends, and starting it clears the composer.
  await expect(chat.getByTestId('new-chat')).toHaveAttribute('aria-label', 'New chat', { timeout: 15_000 });
  await expect(chat.locator('[data-testid="status-pill"]:visible [data-status]').first()).toHaveAttribute('data-status', 'ready');
  await chip.click();
  const menu = page.getByRole('menu', { name: 'Agent account' });
  await menu.locator(`[data-account="${accountId}"]`).click();
  await expect(menu).toBeHidden();
  await expect(chip).toContainText(accountId === 'mock' ? /Mock(?! 2)/ : /Mock 2/);
  return chat;
}

export const test = base.extend<{ env: E2EEnv; api: Api }>({
  baseURL: async ({}, use) => {
    await use(loadEnv().baseURL);
  },
  storageState: async ({}, use) => {
    await use(E2E_AUTH_FILE);
  },
  env: async ({}, use) => {
    await use(loadEnv());
  },
  api: async ({ page }, use) => {
    await use(async <T,>(method: string, urlPath: string, body?: unknown): Promise<T> => {
      const res = await page.request.fetch(urlPath, {
        method,
        headers: { 'X-Syre-Request': '1' },
        data: body === undefined ? undefined : body,
      });
      if (!res.ok()) throw new Error(`${method} ${urlPath}: ${res.status()} ${await res.text()}`);
      const text = await res.text();
      return (text ? JSON.parse(text) : undefined) as T;
    });
  },
});

export { expect };
