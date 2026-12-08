import fs from 'node:fs';
import path from 'node:path';
import type { ChildProcess } from 'node:child_process';
import { expect, Page, test } from '@playwright/test';
import { E2E_MACHINE_POLICY, E2E_STATE_FILE, createJoinCode, spawnJoin, stopProcess, waitFor } from './global-setup';

/**
 * Agent CLI auto-updates (docs/design/agent-cli-updates.md), against the suite's hub.
 * Updates are automatic; pinning is the only way to keep a version: Settings → Agent
 * updates pins an agent on every machine (held at the installed version, or at a given
 * one), a machine's policy editor pins one on that machine, and each machine's state
 * follows the hub's agent_update.status frames live. The suite's daemons run no real
 * agent CLI (SYRE_DISABLE_AGENT_DISCOVERY): one joined here advertises a stub kiro-cli,
 * so the hub really asks it to update, and it really answers (checking, then
 * unsupported) without touching anything. The Go tests cover snapshots and rollbacks.
 * Set SYRE_SHOTS_DIR to save screenshots.
 */

interface E2EEnv {
  baseURL: string;
  adminToken: string;
  workerId: string;
  workerSid: string;
  syredBin: string;
  repoRoot: string;
  tmpDir: string;
}

type AgentPins = Record<string, string>;

interface AgentUpdateSettings {
  enabled: boolean;
  interval_hours: number;
  pin: AgentPins;
}

interface AgentUpdateEntry {
  worker_id: string;
  agent: string;
  state: string;
  detail?: string;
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

async function openSettings(page: Page, env: E2EEnv, isMobile: boolean) {
  await page.goto(`${env.baseURL}/settings`);
  if (!isMobile) {
    await page.getByTestId('settings-nav').getByRole('button', { name: 'Agent updates' }).click();
  }
  const sec = page.getByTestId('settings-agent-updates');
  await sec.scrollIntoViewIfNeeded();
  await expect(sec).toBeVisible();
  return sec;
}

const defaults: AgentUpdateSettings = { enabled: true, interval_hours: 6, pin: {} };

test.use({ serviceWorkers: 'block' });

test('Settings → Agent updates pins agents on every machine, then turns the fleet switch off', async ({ page, isMobile }) => {
  const env = loadEnv();
  await signIn(page, env, '/work');
  const before = await api<{ settings: AgentUpdateSettings }>(page, 'GET', '/api/agent-updates');
  // A hub that never stored the setting keeps agent CLIs current, nothing pinned.
  expect(before.settings).toEqual(defaults);
  try {
    const sec = await openSettings(page, env, isMobile);
    await expect(sec.getByRole('button', { name: /apply|update now/i })).toHaveCount(0);
    const enabled = sec.getByRole('switch', { name: 'Keep agent CLIs up to date' });
    await expect(enabled).toBeChecked();
    const pi = sec.getByLabel('Pi updates');
    await expect(pi).toHaveValue('unpinned');

    await pi.selectOption('version');
    const piVersion = sec.getByLabel('Pi pinned version');
    await piVersion.fill('latest');
    await sec.getByTestId('agent-updates-save').click();
    // Not a version: refused before the hub is asked.
    await expect(sec.getByRole('alert')).toContainText('Pi');
    await piVersion.fill('0.80.1');
    await sec.getByLabel('Claude updates').selectOption('hold');
    await sec.getByTestId('agent-updates-save').click();
    await expect(sec.getByRole('status')).toHaveText('Saved');
    await expect
      .poll(async () => (await api<{ settings: AgentUpdateSettings }>(page, 'GET', '/api/agent-updates')).settings.pin)
      .toEqual({ claude: '', pi: '0.80.1' });
    await shot(page, `settings-agent-updates-${isMobile ? 'phone' : 'desktop'}.png`);

    await enabled.click();
    // Pins still apply with updates off (they keep a pinned agent's own updater off).
    await expect(pi).toBeEnabled();
    await sec.getByTestId('agent-updates-save').click();
    await expect
      .poll(async () => (await api<{ settings: AgentUpdateSettings }>(page, 'GET', '/api/agent-updates')).settings)
      .toEqual({ enabled: false, interval_hours: 6, pin: { claude: '', pi: '0.80.1' } });

    // A reopened Settings reads what was saved.
    const again = await openSettings(page, env, isMobile);
    await expect(again.getByRole('switch', { name: 'Keep agent CLIs up to date' })).not.toBeChecked();
    await expect(again.getByLabel('Pi updates')).toHaveValue('version');
    await expect(again.getByLabel('Pi pinned version')).toHaveValue('0.80.1');
    await expect(again.getByLabel('Claude updates')).toHaveValue('hold');
    await expect(again.getByLabel('Codex updates')).toHaveValue('unpinned');
  } finally {
    await api(page, 'PUT', '/api/agent-updates/settings', defaults);
  }
});

test("a machine's policy pins an agent on that machine", async ({ page, isMobile }) => {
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
    const claude = agents.getByLabel('Claude updates');
    await expect(claude).toHaveValue('unpinned');
    await claude.selectOption('version');
    await agents.getByLabel('Claude pinned version').fill('2.1.0');
    await agents.getByLabel('Codex updates').selectOption('hold');
    await editor.getByTestId('policy-save').click();
    await expect(editor.getByTestId('policy-saved')).toBeVisible();
    await expect
      .poll(async () => (await api<{ policy: { agent_update_pin?: AgentPins } }>(page, 'GET', `/api/workers/${env.workerId}/policy`)).policy.agent_update_pin)
      .toEqual({ claude: '2.1.0', codex: '' });
    await shot(page, 'machine-policy-agent-updates.png');
    // The fleet-wide settings are untouched: the pins are this machine's.
    const st = await api<{ settings: AgentUpdateSettings }>(page, 'GET', '/api/agent-updates');
    expect(st.settings.pin).toEqual({});
  } finally {
    await api(page, 'PUT', `/api/workers/${env.workerId}/policy`, E2E_MACHINE_POLICY);
  }
});

let proc: ChildProcess | null = null;
let box = { id: '', sid: '' };

test.afterAll(async () => {
  const env = loadEnv();
  if (proc) await stopProcess(proc);
  proc = null;
  if (!box.sid) return;
  const login = await fetch(`${env.baseURL}/api/auth/login`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ token: env.adminToken }),
  });
  const cookie = (login.headers.get('set-cookie') || '').split(';')[0];
  const gone = box;
  await waitFor(
    async () => {
      await fetch(`${env.baseURL}/api/workers/${gone.sid}`, { method: 'DELETE', headers: { Cookie: cookie, 'X-Syre-Request': '1' } });
      const f = (await (await fetch(`${env.baseURL}/api/fleet`, { headers: { Cookie: cookie } })).json()) as { workers?: { id: string }[] };
      return !(f.workers ?? []).some((w) => w.id === gone.id);
    },
    15_000,
    'the agent update machine removed',
  );
  box = { id: '', sid: '' };
});

test("each machine's update state follows the hub live as pins change", async ({ page, isMobile }) => {
  test.setTimeout(120_000);
  const env = loadEnv();
  await signIn(page, env, '/work');

  // A machine whose PATH has a stub kiro-cli: it advertises kiro, and (with agent
  // discovery off) answers every update request without running anything.
  const stamp = `${Date.now().toString(36)}${isMobile ? 'm' : 'd'}`;
  const stubDir = path.join(env.tmpDir, `agent-stub-${stamp}`);
  fs.mkdirSync(stubDir, { recursive: true });
  if (process.platform === 'win32') {
    fs.writeFileSync(path.join(stubDir, 'kiro-cli.cmd'), '@echo kiro-cli 3.9.0\r\n');
  } else {
    fs.writeFileSync(path.join(stubDir, 'kiro-cli'), '#!/bin/sh\necho "kiro-cli 3.9.0"\n', { mode: 0o755 });
  }
  const pathKey = Object.keys(process.env).find((k) => k.toUpperCase() === 'PATH') ?? 'PATH';
  const login = await fetch(`${env.baseURL}/api/auth/login`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ token: env.adminToken }),
  });
  const cookie = (login.headers.get('set-cookie') || '').split(';')[0];
  const code = await createJoinCode(env.baseURL, cookie);
  const name = `upd-box-${stamp}`;
  proc = spawnJoin(env.syredBin, env.repoRoot, env.baseURL, code, path.join(env.tmpDir, `upd-state-${stamp}`), ['--name', name], {
    [pathKey]: stubDir + path.delimiter + (process.env[pathKey] ?? ''),
  });
  await expect
    .poll(
      async () => {
        const f = await api<{ workers?: { id: string; sid: string; name: string; status: string; agents?: string[] }[] }>(page, 'GET', '/api/fleet');
        const w = f.workers?.find((x) => x.name === name && x.status === 'online');
        if (w) box = { id: w.id, sid: w.sid };
        return !!w?.agents?.includes('kiro');
      },
      { timeout: 45_000, message: `${name} online with kiro` },
    )
    .toBe(true);

  try {
    const sec = await openSettings(page, env, isMobile);
    const line = sec.getByTestId(`agent-updates-entry-${box.id}-kiro`);
    await expect(line).toBeVisible();

    // Pinned through the API (not this page): the broadcast shows it here.
    await api(page, 'PUT', '/api/agent-updates/settings', { ...defaults, pin: { kiro: '' } });
    await expect(line).toHaveAttribute('data-state', 'pinned');
    await expect(line).toHaveAttribute('title', 'Pinned at the installed version on every machine');

    // Unpinned: the hub asks the machine at once, and its answers arrive live.
    await api(page, 'PUT', '/api/agent-updates/settings', defaults);
    await expect(line).toHaveAttribute('data-state', 'unsupported', { timeout: 30_000 });
    await expect(line).toHaveAttribute('title', /SYRE_DISABLE_AGENT_DISCOVERY/);
    await shot(page, `agent-updates-live-${isMobile ? 'phone' : 'desktop'}.png`);
    const st = await api<{ entries: AgentUpdateEntry[] }>(page, 'GET', '/api/agent-updates');
    expect(st.entries.find((e) => e.worker_id === box.id && e.agent === 'kiro')?.state).toBe('unsupported');
  } finally {
    await api(page, 'PUT', '/api/agent-updates/settings', defaults);
  }
});
