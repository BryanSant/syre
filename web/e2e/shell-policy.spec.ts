import fs from 'node:fs';
import path from 'node:path';
import type { Page, WebSocketRoute } from '@playwright/test';
import { expect, test } from './fixtures';

/**
 * Shells left running by finished sessions (SYR-DCEZV), against the suite's hub and
 * syred: Settings → Shells left running saves the global mode, idle period and a
 * per-project mode; a "shells left running" Decisions item offers Kill all, which really
 * terminates the shell a finished mock task left behind (BG_SHELL).
 *
 * The hub raises the item after the idle period (30 min by default, at least 1 min), so
 * the test pushes the hub's fleet.update frame for the real session into the page's socket;
 * the hub's timing (remind, ask, stop after idle, Keep, holds) is covered by the Go tests
 * with an injected clock. Set SYRE_SHOTS_DIR to save screenshots.
 */

async function shot(page: Page, name: string): Promise<void> {
  const dir = process.env['SYRE_SHOTS_DIR'];
  if (!dir) return;
  fs.mkdirSync(dir, { recursive: true });
  await page.screenshot({ path: path.join(dir, name) });
}

/** Proxies the browser's hub socket so the test can push frames to the page. */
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

interface ShellPolicy {
  mode: string;
  idle_minutes: number;
  projects: Record<string, string>;
}

interface Activity {
  task_id?: string;
  nodes?: Array<{ id: string; kind: string; pid?: number; command?: string; state: string }>;
}

test.skip(({ isMobile }) => isMobile, 'desktop Settings and Decisions');

test.describe('Shells left running', () => {
  test('Settings saves the policy: global mode, idle period and a project override', async ({ page, api }) => {
    await page.goto('/work');
    await expect(page.locator('[data-testid="chat-view"]')).toBeVisible();
    const before = await api<ShellPolicy>('GET', '/api/settings/shells');
    expect(before.mode).toBe('remind');
    expect(before.idle_minutes).toBe(30);
    const projects = await api<Array<{ id: string; sid: string }> | { projects: Array<{ id: string; sid: string }> }>('GET', '/api/projects');
    const list = Array.isArray(projects) ? projects : (projects.projects ?? []);
    // The hub always has its default project, so the override is always exercised.
    expect(list.length).toBeGreaterThan(0);
    const project = list[0];

    try {
      await page.getByRole('button', { name: 'Settings' }).click();
      const sec = page.getByTestId('settings-shells');
      await sec.scrollIntoViewIfNeeded();
      await expect(sec.getByTestId('shells-hint')).toContainText('After 30 min idle, one Decisions item per session');
      await sec.getByTestId('shells-mode').selectOption('stop');
      await sec.getByTestId('shells-idle').fill('45');
      await expect(sec.getByTestId('shells-hint')).toContainText('idle for 45 min');
      await sec.getByTestId('shells-projects').locator('summary').click();
      await sec.getByTestId(`shells-project-${project.sid}`).selectOption('ask');
      await sec.getByTestId('shells-save').click();
      await expect(sec.getByRole('status')).toHaveText('Saved');
      await shot(page, 'settings-shells.png');
      const saved = await api<ShellPolicy>('GET', '/api/settings/shells');
      expect(saved.mode).toBe('stop');
      expect(saved.idle_minutes).toBe(45);
      expect(saved.projects[project.id]).toBe('ask');
    } finally {
      // Back to the defaults for the rest of the suite, whatever happened above.
      await api('PUT', '/api/settings/shells', { mode: 'remind', idle_minutes: 30, projects: {} });
    }
  });

  test('a shells-left-running item kills the shell a finished task left behind', async ({ page, env, api }) => {
    // Windows has no such shell: a session's Job Object (KILL_ON_JOB_CLOSE) ends every
    // process the session started when it ends.
    test.skip(process.platform === 'win32', 'on Windows the Job Object of a finished session ends its shells');
    const sock = await proxySocket(page);
    await page.goto('/work');
    await expect(page.locator('[data-testid="chat-view"]')).toBeVisible();
    const res = await api<{ task_id: string }>('POST', '/api/tasks', {
      worker_selector: { worker_id: env.workerId },
      agent: 'mock',
      repo_path: env.workdir,
      prompt: 'Leave a dev server running BG_SHELL=300 SLEEP=3',
      mode: 'oneshot',
      // A direct session: an Orchestrator dispatch to a chat-capable account (the mock)
      // runs as an agent chat, and this needs the mock's scripted terminal session.
      origin: 'direct',
    });
    const id = res.task_id;
    await expect
      .poll(async () => ['completed', 'idle'].includes((await api<{ status: string }>('GET', `/api/tasks/${id}`)).status), { timeout: 15_000 })
      .toBe(true);
    let act: Activity | undefined;
    await expect
      .poll(
        async () => {
          act = (await api<{ activity?: Activity[] }>('GET', '/api/fleet')).activity?.find((a) => a.task_id === id);
          return (act?.nodes ?? []).filter((n) => n.kind === 'shell').length;
        },
        { timeout: 15_000 },
      )
      .toBe(1);
    // Nothing raised yet: the session has not been idle for 30 minutes.
    expect((await api<{ reminders: unknown[] }>('GET', '/api/shells/reminders')).reminders).toEqual([]);

    // The hub's item for this session, as it sends it after the idle period.
    sock.push('fleet.update', {
      kind: 'shell_reminder',
      shell_reminder: {
        id: `task:${id}`,
        task_id: id,
        worker_id: env.workerId,
        title: '1 shell left running by Leave a dev server running',
        session_title: 'Leave a dev server running',
        shells: 1,
        shell_list: (act?.nodes ?? []).filter((n) => n.kind === 'shell'),
        idle_since: new Date(Date.now() - 31 * 60_000).toISOString(),
        can_ask: false,
        mode: 'remind',
        created_at: new Date().toISOString(),
      },
    });
    const item = page.getByTestId('decisions-rail').locator(`[data-shells="task-${id}"]`);
    await expect(item).toContainText('1 shell left running by Leave a dev server running');
    await item.click();
    const card = page.getByTestId('decision-shells');
    await expect(card).toContainText('sleep 300');
    // The task ended, so its agent can't be asked: Kill all and Keep running are offered.
    await expect(card.getByTestId('shells-ask')).toHaveCount(0);
    await expect(card.getByTestId('shells-keep')).toBeVisible();
    await shot(page, 'decisions-shells.png');
    const kill = page.waitForRequest((r) => r.url().endsWith(`/api/tasks/${id}/shells/kill`) && r.method() === 'POST');
    await card.getByTestId('shells-kill').click();
    await kill;
    await expect(page.getByTestId('decisions-rail').locator(`[data-shells="task-${id}"]`)).toHaveCount(0);
    // syred really terminated it.
    await expect
      .poll(async () => ((await api<{ activity?: Activity[] }>('GET', '/api/fleet')).activity?.find((a) => a.task_id === id)?.nodes ?? []).filter((n) => n.kind === 'shell').length, {
        timeout: 15_000,
      })
      .toBe(0);
    const audit = await api<{ events: Array<{ action: string; task_id?: string }> }>('GET', '/api/audit?action=session.shell_kill');
    expect(audit.events.some((e) => e.task_id === id)).toBe(true);
  });
});
