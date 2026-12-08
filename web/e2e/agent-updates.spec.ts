import fs from 'node:fs';
import path from 'node:path';
import { expect, Page, test } from '@playwright/test';
import { E2E_MACHINE_POLICY, E2E_STATE_FILE } from './global-setup';

/**
 * Agent CLI auto-updates (docs/design/agent-cli-updates.md), against the suite's hub:
 * Settings → Agent updates turns an agent off on every machine and the fleet switch off,
 * and a machine's policy editor turns an agent off on that machine. The suite's syred
 * runs no real agent CLI (SYRE_DISABLE_AGENT_DISCOVERY), so nothing is ever queued or
 * run; the Go tests cover the scheduling. Set SYRE_SHOTS_DIR to save screenshots.
 */

interface E2EEnv {
  baseURL: string;
  adminToken: string;
  workerId: string;
  workerSid: string;
}

interface AgentUpdateSettings {
  enabled: boolean;
  interval_hours: number;
  opt_out: string[];
}

function loadEnv(): E2EEnv {
  return JSON.parse(fs.readFileSync(E2E_STATE_FILE, 'utf8')) as E2EEnv;
}

async function api<T>(page: Page, method: string, p: string, body?: unknown): Promise<T> {
  return page.evaluate(
    async ({ method, p, body }) => {
      const res = await fetch(p, {
        method,
        credentials: 'same-origin',
        headers: { 'Content-Type': 'application/json', 'X-Syre-Request': '1' },
        body: body === undefined ? undefined : JSON.stringify(body),
      });
      if (!res.ok) throw new Error(`${method} ${p}: ${res.status} ${await res.text()}`);
      return res.json();
    },
    { method, p, body },
  ) as Promise<T>;
}

async function shot(page: Page, name: string): Promise<void> {
  const dir = process.env['SYRE_SHOTS_DIR'];
  if (!dir) return;
  fs.mkdirSync(dir, { recursive: true });
  await page.screenshot({ path: path.join(dir, name) });
}

async function signIn(page: Page, env: E2EEnv, at: string): Promise<void> {
  await page.goto(`${env.baseURL}${at}`);
  await page.getByRole('button', { name: 'Use recovery key' }).click();
  await page.locator('#token').fill(env.adminToken);
  await page.getByRole('button', { name: 'Sign In' }).click();
  await expect(page.locator('#token')).toBeHidden();
}

const defaults: AgentUpdateSettings = { enabled: true, interval_hours: 6, opt_out: [] };

test.use({ serviceWorkers: 'block' });

test('Settings → Agent updates turns an agent off everywhere, then the fleet switch off', async ({ page, isMobile }) => {
  const env = loadEnv();
  await signIn(page, env, '/work');
  const before = await api<{ settings: AgentUpdateSettings }>(page, 'GET', '/api/agent-updates');
  // A hub that never stored the setting keeps agent CLIs current.
  expect(before.settings).toEqual(defaults);
  try {
    await page.goto(`${env.baseURL}/settings`);
    if (!isMobile) {
      await page.getByTestId('settings-nav').getByRole('button', { name: 'Agent updates' }).click();
    }
    const sec = page.getByTestId('settings-agent-updates');
    await sec.scrollIntoViewIfNeeded();
    await expect(sec).toBeVisible();
    const enabled = sec.getByRole('switch', { name: 'Keep agent CLIs up to date' });
    await expect(enabled).toBeChecked();
    const pi = sec.getByRole('switch', { name: 'Auto-update Pi' });
    await expect(pi).toBeChecked();

    await pi.click();
    await expect(pi).not.toBeChecked();
    await sec.getByTestId('agent-updates-save').click();
    await expect(sec.getByRole('status')).toHaveText('Saved');
    await expect
      .poll(async () => (await api<{ settings: AgentUpdateSettings }>(page, 'GET', '/api/agent-updates')).settings.opt_out)
      .toEqual(['pi']);
    await shot(page, `settings-agent-updates-${isMobile ? 'phone' : 'desktop'}.png`);

    await enabled.click();
    // The per-agent switches sit in a fieldset that the fleet switch disables.
    await expect(pi).toBeDisabled();
    await sec.getByTestId('agent-updates-save').click();
    await expect
      .poll(async () => (await api<{ settings: AgentUpdateSettings }>(page, 'GET', '/api/agent-updates')).settings)
      .toEqual({ enabled: false, interval_hours: 6, opt_out: ['pi'] });

    // A reopened Settings reads what was saved.
    await page.goto(`${env.baseURL}/settings`);
    const again = page.getByTestId('settings-agent-updates');
    await again.scrollIntoViewIfNeeded();
    await expect(again.getByRole('switch', { name: 'Keep agent CLIs up to date' })).not.toBeChecked();
    await expect(again.getByRole('switch', { name: 'Auto-update Pi' })).not.toBeChecked();
    await expect(again.getByRole('switch', { name: 'Auto-update Claude' })).toBeChecked();
  } finally {
    await api(page, 'PUT', '/api/agent-updates/settings', defaults);
  }
});

test("a machine's policy turns an agent's auto-update off on that machine", async ({ page, isMobile }) => {
  test.skip(isMobile, 'machine details is a desktop dialog');
  const env = loadEnv();
  await signIn(page, env, '/fleet');
  const row = page.locator(`[data-machine="${env.workerSid}"]`);
  await expect(row).toBeVisible();
  try {
    await row.getByTestId(`machine-details-${env.workerSid}`).click();
    const section = page.getByTestId('machine-policy-section');
    await section.locator('summary').filter({ hasText: 'Policy: limits, quiet hours, allowed work' }).click();
    const editor = section.getByTestId('machine-policy');
    await editor.getByTestId('policy-advanced').locator('summary').click();
    const agents = editor.getByTestId('policy-agent-updates');
    await agents.scrollIntoViewIfNeeded();
    const claude = agents.getByRole('checkbox', { name: 'Claude' });
    await expect(claude).toBeChecked();
    await claude.click();
    await expect(claude).not.toBeChecked();
    await editor.getByTestId('policy-save').click();
    await expect(editor.getByTestId('policy-saved')).toBeVisible();
    await expect
      .poll(async () => (await api<{ policy: { agent_update_opt_out?: string[] } }>(page, 'GET', `/api/workers/${env.workerId}/policy`)).policy.agent_update_opt_out)
      .toEqual(['claude']);
    await shot(page, 'machine-policy-agent-updates.png');
    // The fleet-wide settings are untouched: the opt-out is this machine's.
    const st = await api<{ settings: AgentUpdateSettings }>(page, 'GET', '/api/agent-updates');
    expect(st.settings.opt_out).toEqual([]);
  } finally {
    await api(page, 'PUT', `/api/workers/${env.workerId}/policy`, E2E_MACHINE_POLICY);
  }
});
