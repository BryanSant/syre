import fs from 'node:fs';
import { expect, Page, WebSocketRoute, test } from '@playwright/test';
import { E2E_STATE_FILE } from './global-setup';

/**
 * The background-jobs dock above a chat's composer (SYR-SWDVX), against the suite's hub:
 * a mock chat opens in a Command tab, and fleet.update activity frames pushed into the
 * page's socket give it shells and sub-agents. The dock shows a row for each, three at a
 * time; a row expands to its details; a job that leaves the activity shows finished.
 */

interface E2EEnv {
  baseURL: string;
  adminToken: string;
  workerId: string;
}

function loadEnv(): E2EEnv {
  return JSON.parse(fs.readFileSync(E2E_STATE_FILE, 'utf8')) as E2EEnv;
}

async function api<T>(page: Page, method: string, path: string, body?: unknown): Promise<T> {
  return page.evaluate(
    async ({ method, path, body }) => {
      const res = await fetch(path, {
        method,
        credentials: 'same-origin',
        headers: { 'Content-Type': 'application/json', 'X-Syre-Request': '1' },
        body: body === undefined ? undefined : JSON.stringify(body),
      });
      if (!res.ok) throw new Error(`${method} ${path}: ${res.status} ${await res.text()}`);
      return res.json();
    },
    { method, path, body },
  ) as Promise<T>;
}

async function proxySocket(page: Page): Promise<{ push: (type: string, payload: unknown) => void }> {
  let client: WebSocketRoute | null = null;
  await page.routeWebSocket(/\/ws\/client/, (ws) => {
    const server = ws.connectToServer();
    ws.onMessage((m) => server.send(m));
    server.onMessage((m) => ws.send(m));
    client = ws;
  });
  return { push: (type, payload) => client?.send(JSON.stringify({ type, payload, ts: new Date().toISOString() })) };
}

test.describe('Background jobs dock', () => {
  test('shows a chat’s shells and sub-agents as rows above the composer', async ({ page }) => {
    const env = loadEnv();
    const sock = await proxySocket(page);
    await page.goto(env.baseURL);
    await page.getByRole('button', { name: 'Use recovery key' }).click();
    await page.locator('#token').fill(env.adminToken);
    await page.getByRole('button', { name: 'Sign In' }).click();
    await expect(page.locator('#token')).toBeHidden();

    const chat = await api<{ id: string; sid: string }>(page, 'POST', '/api/chats', { title: 'Dock check', agent: 'mock' });
    await page.goto(`${env.baseURL}/command/${chat.sid}`);
    await expect(page.getByTestId('session-reply')).toBeVisible();
    await expect(page.locator('[data-testid="background-jobs"]:visible')).toHaveCount(0);

    const ago = (s: number) => new Date(Date.now() - s * 1000).toISOString();
    const activity = (extra: Record<string, unknown>) =>
      sock.push('fleet.update', {
        kind: 'activity',
        activity: { chat_id: chat.id, worker_id: env.workerId, state: 'working', since: ago(1), at: new Date().toISOString(), ...extra },
      });
    activity({
      shell_list: [
        { pid: 4101, command: 'go test -count=1 ./internal/...', summary: 'running Go tests', started_at: ago(192), since: ago(190), busy: true },
        { pid: 4102, command: 'npx ng serve --port 4311', started_at: ago(900), since: ago(880) },
        { pid: 4103, command: 'gh run watch 1234 --exit-status', summary: 'watching CI', started_at: ago(45), since: ago(44), busy: true },
      ],
      subagents: [
        { id: 'A', title: 'Survey the activity publisher', state: 'working', label: 'Grep: SetShells', since: ago(30) },
        { id: 'B', title: 'Draft the release notes', state: 'thinking', since: ago(12) },
      ],
    });

    const dock = page.locator('[data-testid="background-jobs"]:visible');
    await expect(dock).toBeVisible();
    await expect(dock).toHaveAttribute('aria-label', 'Running in the background: 3 shells, 2 running · 2 sub-agents');
    const rows = dock.getByTestId('background-job');
    await expect(rows).toHaveCount(3);
    await expect(dock.getByTestId('background-jobs-more')).toHaveText('+2 more');
    // Live jobs first: the idle dev server waits behind "+2 more".
    await expect(rows.filter({ hasText: 'ng serve' })).toHaveCount(0);
    await dock.getByTestId('background-jobs-more').click();
    await expect(rows).toHaveCount(5);

    const tests = rows.filter({ hasText: 'running Go tests' });
    await tests.getByRole('button', { expanded: false }).click();
    const detail = tests.getByTestId('background-job-detail');
    await expect(detail).toContainText('go test -count=1 ./internal/...');
    await expect(detail).toContainText('pid 4101');
    await expect(detail.getByTestId('background-job-kill')).toBeVisible();
    await page.screenshot({ path: test.info().outputPath('dock.png') });

    // Sub-agent A ends: its row shows finished, then leaves the dock.
    activity({
      shell_list: [{ pid: 4101, command: 'go test -count=1 ./internal/...', summary: 'running Go tests', started_at: ago(194), since: ago(192), busy: true }],
      subagents: [{ id: 'B', title: 'Draft the release notes', state: 'speaking', since: ago(1) }],
    });
    const a = rows.filter({ hasText: 'Survey the activity publisher' });
    await expect(a.getByTestId('background-job-state')).toHaveText('finished');
    await expect(a).toHaveCount(0, { timeout: 10_000 });
  });
});
