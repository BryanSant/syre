import fs from 'node:fs';
import path from 'node:path';
import type { ChildProcess } from 'node:child_process';
import { expect, test } from '@playwright/test';
import { api, loadEnv, signIn } from './changes-fixture';
import { createJoinCode, spawnJoin, stopProcess, waitFor } from './global-setup';

/**
 * Switching an idle chat to another machine (D4, docs/design/agent-chat.md "Switching
 * machines"), end to end: a second mock machine joins; a direct chat on the suite's machine
 * answers a turn; the machine pill in the chat's header lists the other machine and moves
 * the chat there; the transcript shows the move as a divider, and the next turn runs on the
 * new machine.
 */

test.use({ serviceWorkers: 'block' });
test.skip(({ isMobile }) => isMobile, 'the machine pill is in the desktop chat header');

let proc: ChildProcess | null = null;
let box = { id: '', sid: '', name: '' };

test.afterAll(async () => {
  const env = loadEnv();
  if (proc) await stopProcess(proc);
  if (box.sid) {
    const login = await fetch(`${env.baseURL}/api/auth/login`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ token: env.adminToken }),
    });
    const cookie = (login.headers.get('set-cookie') || '').split(';')[0];
    await waitFor(
      async () => {
        await fetch(`${env.baseURL}/api/workers/${box.sid}`, { method: 'DELETE', headers: { Cookie: cookie, 'X-Syre-Request': '1' } });
        const f = (await (await fetch(`${env.baseURL}/api/fleet`, { headers: { Cookie: cookie } })).json()) as { workers?: { id: string }[] };
        return !(f.workers ?? []).some((w) => w.id === box.id);
      },
      15_000,
      `${box.name} removed`,
    );
  }
});

test('the machine pill moves an idle chat to another machine', async ({ page }) => {
  test.setTimeout(180_000);
  const env = loadEnv();
  await signIn(page, env, '/work');

  // A second machine with the mock driver.
  const stamp = Date.now().toString(36);
  const login = await fetch(`${env.baseURL}/api/auth/login`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ token: env.adminToken }),
  });
  const cookie = (login.headers.get('set-cookie') || '').split(';')[0];
  const code = await createJoinCode(env.baseURL, cookie);
  const name = `switch-box-${stamp}`;
  const root = path.join(env.tmpDir, `switch-root-${stamp}`);
  fs.mkdirSync(root, { recursive: true });
  proc = spawnJoin(env.syredBin, env.repoRoot, env.baseURL, code, path.join(env.tmpDir, `switch-state-${stamp}`), [
    '--name',
    name,
    '--enable-mock-driver',
    '--allowed-roots',
    root,
    '--checkout-roots',
    root,
  ]);
  await expect
    .poll(
      async () => {
        const f = await api<{ workers?: { id: string; sid: string; name: string; status: string }[] }>(page, 'GET', '/api/fleet');
        const w = f.workers?.find((x) => x.name === name && x.status === 'online');
        if (w) box = { id: w.id, sid: w.sid, name };
        return !!w;
      },
      { timeout: 30_000, message: `${name} online` },
    )
    .toBe(true);
  // It has the mock agent; the fleet's mock subscriptions chat on it.
  await expect
    .poll(
      async () => {
        const f = await api<{ workers?: { id: string; agents?: string[] }[] }>(page, 'GET', '/api/fleet');
        return !!f.workers?.find((w) => w.id === box.id)?.agents?.includes('mock');
      },
      { timeout: 30_000, message: `${name} has the mock agent` },
    )
    .toBe(true);

  // A direct chat on the suite's machine, one turn.
  const chat = await api<{ id: string; sid: string }>(page, 'POST', '/api/chats', {
    title: `Switch me ${stamp}`,
    agent: 'mock',
    worker_id: env.workerId,
  });
  await page.goto(`${env.baseURL}/work/${chat.sid}`);
  const tab = page.locator('[data-testid="session-tab"]');
  const reply = tab.getByTestId('composer-input');
  await reply.fill('hello from the first machine');
  await reply.press('Enter');
  await expect(tab.getByTestId('turn-end').first()).toBeVisible({ timeout: 30_000 });

  // The pill lists the other machine; Switch moves the chat.
  const pill = tab.getByTestId('machine-switch-pill');
  await expect(pill).toContainText(env.workerName);
  await pill.click();
  const panel = page.getByTestId('machine-switch-panel');
  const option = panel.locator(`[data-testid="machine-switch-option"][data-machine="${name}"]`);
  await expect(option).toBeVisible();
  await expect(panel.locator(`[data-testid="machine-switch-option"][data-machine="${env.workerName}"]`)).toHaveCount(0);
  await option.click();
  await panel.getByTestId('machine-switch-submit').click();
  await expect(panel).toHaveCount(0, { timeout: 90_000 });

  // The move in the transcript, and the chat on the new machine.
  const divider = tab.getByTestId('machine-switched');
  await expect(divider).toContainText(`Moved from ${env.workerName} to ${name}`, { timeout: 20_000 });
  await expect(pill).toContainText(name, { timeout: 20_000 });
  const moved = await api<{ worker_id?: string }>(page, 'GET', `/api/chats/${chat.id}`);
  expect(moved.worker_id).toBe(box.id);

  // The next turn runs there.
  await reply.fill('hello from the second machine');
  await reply.press('Enter');
  await expect(tab.getByTestId('turn-end')).toHaveCount(2, { timeout: 30_000 });
});
