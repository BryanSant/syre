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

test.skip(({ isMobile }) => isMobile, 'the jobs dock is a desktop Work view');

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
    await page.goto(`${env.baseURL}/work/${chat.sid}`);
    await expect(page.locator('[data-testid="session-tab"]').getByTestId('composer-input')).toBeVisible();
    await expect(page.getByRole('region', { name: /^Running in the background/ })).toHaveCount(0);

    const ago = (s: number) => new Date(Date.now() - s * 1000).toISOString();
    const activity = (extra: Record<string, unknown>) =>
      sock.push('fleet.update', {
        kind: 'activity',
        activity: { chat_id: chat.id, worker_id: env.workerId, state: 'working', since: ago(1), at: new Date().toISOString(), ...extra },
      });
    const goTest = { id: 'pid:4101', kind: 'shell', pid: 4101, proc_started_at: ago(192), command: 'go test -count=1 ./internal/...', summary: 'running Go tests', state: 'running', started_at: ago(192), since: ago(190), source: 'process' };
    activity({
      nodes: [
        goTest,
        { id: 'pid:4102', kind: 'shell', pid: 4102, proc_started_at: ago(900), command: 'npx ng serve --port 4311', state: 'idle', started_at: ago(900), since: ago(880), source: 'process' },
        { id: 'pid:4103', kind: 'shell', pid: 4103, proc_started_at: ago(45), command: 'gh run watch 1234 --exit-status', summary: 'watching CI', state: 'running', started_at: ago(45), since: ago(44), source: 'process' },
        { id: 'A', kind: 'subagent', title: 'Survey the activity publisher', state: 'working', label: 'Grep: SetShells', started_at: ago(30), since: ago(30), source: 'agent' },
        { id: 'B', kind: 'subagent', title: 'Draft the release notes', state: 'thinking', started_at: ago(12), since: ago(12), source: 'agent' },
      ],
    });

    const dock = page.getByRole('region', { name: /^Running in the background/ });
    await expect(dock).toBeVisible();
    await expect(dock).toHaveAttribute('aria-label', 'Running in the background: 2 agents · 3 shells, 2 running');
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
      nodes: [goTest, { id: 'B', kind: 'subagent', title: 'Draft the release notes', state: 'speaking', started_at: ago(12), since: ago(1), source: 'agent' }],
    });
    const a = rows.filter({ hasText: 'Survey the activity publisher' });
    await expect(a.getByTestId('background-job-state')).toHaveText('finished');
    await expect(a).toHaveCount(0, { timeout: 10_000 });
  });
});

test.describe('Background jobs of an observed session', () => {
  test.use({ serviceWorkers: 'block' });

  test('expanding a job shows what its machine reads: a shell’s output, a sub-agent’s steps', async ({ page }) => {
    const env = loadEnv();
    const sock = await proxySocket(page);
    const ago = (s: number) => new Date(Date.now() - s * 1000).toISOString();
    const now = new Date().toISOString();
    await page.route(/\/api\/tasks\/obs-jobs-1\/transcript/, (route) =>
      route.fulfill({ json: { external_id: 'sess-jobs', available: true, events: [] } }),
    );
    let output = 'ok   internal/store\n';
    await page.route(/\/api\/tasks\/obs-jobs-1\/nodes\/tb$/, (route) =>
      route.fulfill({ json: { node_id: 'tb', available: true, output } }),
    );
    await page.route(/\/api\/tasks\/obs-jobs-1\/nodes\/ta$/, (route) =>
      route.fulfill({
        json: {
          node_id: 'ta',
          available: true,
          prompt: 'Find where shells are published.',
          agent_type: 'Explore',
          events: [
            { chat_id: '', seq: 1, kind: 'tool_call', at: now, tool_call: { id: 'g1', name: 'Grep', title: 'Search: SetShells', status: 'completed' } },
            { chat_id: '', seq: 2, kind: 'tool_call', at: now, tool_call: { id: 'r1', name: 'Read', title: 'Read publisher.go', status: 'running' } },
          ],
        },
      }),
    );

    await page.goto(`${env.baseURL}/work`);
    await page.getByRole('button', { name: 'Use recovery key' }).click();
    await page.locator('#token').fill(env.adminToken);
    await page.getByRole('button', { name: 'Sign In' }).click();
    await expect(page.locator('#token')).toBeHidden();
    await expect(page.getByTestId('connection-dot')).toBeVisible();
    sock.push('fleet.update', {
      kind: 'task',
      task: {
        id: 'obs-jobs-1', sid: 'tobsjob', external_id: 'sess-jobs', worker_id: env.workerId, agent: 'claude', status: 'running',
        origin: 'external', session_kind: 'chat', mode: 'interactive', workdir: '/tmp/obs', prompt: '', title: 'Release checks',
        created_at: now, started_at: now,
      },
    });
    await page.locator('[data-work-item="tobsjob"] button').first().click();
    await expect(page.getByTestId('observed-transcript')).toBeVisible();

    const jobs = (shell: Record<string, unknown>) =>
      sock.push('fleet.update', {
        kind: 'activity',
        activity: {
          task_id: 'obs-jobs-1', worker_id: env.workerId, state: 'working', source: 'passive', coarse: true, since: ago(1), at: new Date().toISOString(),
          nodes: [
            { id: 'tb', kind: 'shell', command: 'go test -count=1 ./...', summary: 'running Go tests', started_at: ago(95), since: ago(95), has_output: true, source: 'both', pid: 4242, proc_started_at: ago(95), ...shell },
            { id: 'ta', kind: 'subagent', title: 'Survey the publisher', state: 'working', label: 'Read publisher.go', agent_type: 'Explore', started_at: ago(40), since: ago(5), has_output: true, background: true },
          ],
        },
      });
    jobs({ state: 'running' });

    const dock = page.getByRole('region', { name: /^Running in the background/ });
    await expect(dock.getByTestId('background-job')).toHaveCount(2);
    const shell = dock.getByTestId('background-job').filter({ hasText: 'running Go tests' });
    await shell.getByRole('button', { expanded: false }).click();
    await expect(shell.getByTestId('background-job-output')).toHaveText('ok   internal/store');
    // While it runs the output is read again.
    output = 'ok   internal/store\nFAIL internal/worker\n';
    await expect(shell.getByTestId('background-job-output')).toContainText('FAIL internal/worker', { timeout: 8_000 });

    const agent = dock.getByTestId('background-job').filter({ hasText: 'Survey the publisher' });
    await agent.getByRole('button', { expanded: false }).click();
    await expect(agent.getByTestId('background-job-steps').locator('li')).toHaveText([/Search: SetShells/, /Read publisher\.go/]);
    await expect(agent.getByTestId('background-job-detail')).toContainText('Explore');
    await page.screenshot({ path: test.info().outputPath('observed-jobs.png') });

    // Inspect opens the sub-agent as a tab under the session: a tab list of Main and it,
    // its transcript the panel, the arrows moving between them, Delete closing it.
    await agent.getByTestId('background-job-open-transcript').click();
    const strip = page.getByTestId('subagent-tab-strip');
    const tablist = strip.getByRole('tablist', { name: 'Session and sub-agent transcripts' });
    await expect(tablist).toBeVisible();
    const subTab = page.getByRole('tab', { name: /Survey the publisher/ });
    await expect(subTab).toHaveAttribute('aria-selected', 'true');
    await expect(tablist.getByRole('button', { name: /^Close / })).toHaveCount(0);
    // The tabs' panel (inside the work tab's own panel).
    const panel = page.locator(`[id="${await subTab.getAttribute('aria-controls')}"]`);
    await expect(panel).toHaveAttribute('role', 'tabpanel');
    await expect(panel).toContainText('Read publisher.go');
    await page.screenshot({ path: test.info().outputPath('subagent-tab.png') });
    await subTab.focus();
    await page.keyboard.press('ArrowLeft');
    const mainTab = page.getByRole('tab', { name: 'Main' });
    await expect(mainTab).toHaveAttribute('aria-selected', 'true');
    await expect(mainTab).toBeFocused();
    await expect(panel.getByTestId('subagent-transcript-bar')).toHaveCount(0);
    await page.keyboard.press('End');
    await expect(subTab).toHaveAttribute('aria-selected', 'true');
    await page.keyboard.press('Delete');
    await expect(strip).toHaveCount(0);
    await expect(agent.getByTestId('background-job-open-transcript')).toHaveText('Inspect');

    // The shell fails: its row says how.
    jobs({ state: 'failed', exit_code: 1, ended_at: new Date().toISOString() });
    await expect(shell.getByTestId('background-job-state')).toHaveText('failed (exit 1)');
  });
});
