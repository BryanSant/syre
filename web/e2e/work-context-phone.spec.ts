import { execFileSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { expect, Page, test } from '@playwright/test';
import { E2E_STATE_FILE, resumeFleetIfPaused } from './global-setup';

/**
 * The New session dialog on a phone (SYR-F74TA): the work context goes one step per
 * screen, the summary line grows as steps are answered, and the last screen holds where,
 * what and Start. One flow from nothing known to a started session, and the inbox's own
 * New session entry point (SYR-NNM5M), which knows nothing either.
 */

interface E2EEnv {
  baseURL: string;
  adminToken: string;
  workerName: string;
  workerId: string;
  workerSid: string;
  workdir: string;
}

/** Screenshots for the ticket's evidence; override with SYRE_E2E_SHOTS. */
const SHOTS = process.env['SYRE_E2E_SHOTS'] ?? '/var/tmp/syre-nnm5m';

function loadEnv(): E2EEnv {
  return JSON.parse(fs.readFileSync(E2E_STATE_FILE, 'utf8')) as E2EEnv;
}

async function api<T>(page: Page, method: string, url: string, body?: unknown): Promise<T> {
  return page.evaluate(
    async ({ method, url, body }) => {
      const res = await fetch(url, {
        method,
        credentials: 'same-origin',
        headers: { 'Content-Type': 'application/json', 'X-Syre-Request': '1' },
        body: body === undefined ? undefined : JSON.stringify(body),
      });
      if (!res.ok) throw new Error(`${method} ${url}: ${res.status} ${await res.text()}`);
      return res.json();
    },
    { method, url, body },
  ) as Promise<T>;
}

test.describe('work context on a phone', () => {
  test.skip(({ isMobile }) => !isMobile, 'phone layout');

  test('nothing known: project, work item, folder, then where, what and Start', async ({ page }) => {
    const env = loadEnv();
    await resumeFleetIfPaused(env.baseURL, env.adminToken);
    const stamp = Date.now().toString(36);
    const projectName = `Phone ${stamp}`;
    // A folder of its own on the e2e machine, typed in the repo step.
    const folder = path.join(env.workdir, `f74ta-${stamp}`);
    fs.mkdirSync(folder, { recursive: true });
    execFileSync('git', ['init', '-q'], { cwd: folder });

    await page.goto(`${env.baseURL}/work`);
    await page.getByRole('button', { name: 'Use recovery key' }).click();
    await page.locator('#token').fill(env.adminToken);
    await page.getByRole('button', { name: 'Sign In' }).click();
    await expect(page.locator('#token')).toBeHidden();
    const project = await api<{ id: string }>(page, 'POST', '/api/projects', { name: projectName });
    await page.reload();

    await page.getByTestId('work-new').click();
    await page.getByText('New agent chat…').click();
    const dialog = page.getByRole('dialog', { name: 'New session' });

    // 1. Project: choosing one moves on; nothing is on the summary line yet.
    await expect(dialog.getByTestId('wc-screen-project')).toBeVisible();
    await expect(dialog.getByTestId('wc-summary')).toHaveCount(0);
    await expect(dialog.getByTestId('dispatch-submit')).toHaveCount(0);
    await dialog.getByTestId(`wc-project-${project.id}`).click();

    // 2. Work item: a new task typed as one line.
    await expect(dialog.getByTestId('wc-screen-work')).toBeVisible();
    await expect(dialog.getByTestId('wc-summary-project')).toHaveText(projectName);
    await dialog.getByTestId('wc-work').fill('Fix the flaky proctree test');
    await dialog.getByTestId('wc-new-task').click();

    // 3. Repo: the project has none, so type the folder. Back and forth keeps the answers.
    await expect(dialog.getByTestId('wc-screen-repo')).toBeVisible();
    await expect(dialog.getByTestId('wc-summary-work')).toHaveText('New task: Fix the flaky proctree test');
    await dialog.getByTestId('wc-back').click();
    await expect(dialog.getByTestId('wc-screen-work')).toBeVisible();
    await expect(dialog.getByTestId('wc-summary-work')).toHaveCount(0);
    await dialog.getByTestId('wc-next').click();
    await expect(dialog.getByTestId('wc-screen-repo')).toBeVisible();
    await dialog.getByTestId('wc-repo-input').fill(folder);
    await dialog.getByTestId('wc-repo-input').press('Enter');
    await dialog.getByTestId('wc-next').click();

    // 4. The last screen: branch, where, what and Start, under the full summary line.
    await expect(dialog.getByTestId('wc-screen-final')).toBeVisible();
    await expect(dialog.locator('[data-testid^="wc-summary-"]')).toHaveText([projectName, 'New task: Fix the flaky proctree test', folder]);
    await expect(dialog.getByTestId('wc-branch')).toHaveValue('fix-the-flaky-proctree-test');
    // Where: the folder is on the e2e machine, so pick it (the session defaults follow the
    // last machine a chat started on, which other specs change).
    await dialog.getByTestId('context-machine').click();
    await page.getByTestId(`pick-machine-${env.workerSid}`).click();
    await expect(dialog.getByTestId('wc-where-row')).toContainText(env.workerName);
    await dialog.getByTestId('wc-no-worktree').check();
    await dialog.getByTestId('dispatch-kind-terminal').click();
    // Nothing on the screen is wider than the phone.
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390);

    // Tapping a part of the summary goes back to that step.
    await dialog.getByTestId('wc-summary-project').click();
    await expect(dialog.getByTestId('wc-screen-project')).toBeVisible();
    await expect(dialog.locator('[data-testid^="wc-summary-"]')).toHaveCount(0);
    // The same project again: the later answers are kept.
    await dialog.getByTestId(`wc-project-${project.id}`).click();
    await expect(dialog.getByTestId('wc-work-picked')).toContainText('Fix the flaky proctree test');
    await dialog.getByTestId('wc-next').click();
    await expect(dialog.getByTestId(`wc-path-${folder}`)).toBeVisible();
    await dialog.getByTestId('wc-next').click();
    await expect(dialog.getByTestId('wc-screen-final')).toBeVisible();
    await expect(dialog.getByTestId('wc-no-worktree')).toBeChecked();

    const sent = page.waitForRequest((r) => r.url().endsWith('/api/sessions') && r.method() === 'POST');
    await dialog.getByTestId('dispatch-submit').click();
    const body = (await sent).postDataJSON() as Record<string, unknown>;
    expect(body).toMatchObject({ worker_selector: { worker_id: env.workerId }, project_id: project.id, new_task: { title: 'Fix the flaky proctree test' }, repo_path: folder, use_worktree: false, session_kind: 'terminal' });
    await expect(dialog).toBeHidden();
  });

  test('inbox New session: knows nothing, asks project then folder, and starts a shell', async ({ page }) => {
    const env = loadEnv();
    await resumeFleetIfPaused(env.baseURL, env.adminToken);
    fs.mkdirSync(SHOTS, { recursive: true });

    await page.goto(`${env.baseURL}/inbox`);
    await page.getByRole('button', { name: 'Use recovery key' }).click();
    await page.locator('#token').fill(env.adminToken);
    await page.getByRole('button', { name: 'Sign In' }).click();
    await expect(page.locator('#token')).toBeHidden();

    // The signed-in inbox, with the fleet loaded (no New session on first run).
    const btn = page.getByTestId('mobile-new-session');
    await expect(btn).toBeVisible();
    await expect(page.getByTestId('mobile-fleet-state')).toHaveText('FLEET: RUNNING');
    // Thumb-reachable: a full touch target in the bottom area, beside Tell the orchestrator.
    const box = (await btn.boundingBox())!;
    expect(box.height).toBeGreaterThanOrEqual(44);
    const orchestrator = (await page.getByTestId('mobile-orchestrator').boundingBox())!;
    expect(Math.abs(box.y - orchestrator.y)).toBeLessThan(2);
    expect(box.y).toBeGreaterThan(844 / 2);
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390);
    await page.screenshot({ path: path.join(SHOTS, 'inbox.png') });

    await btn.click();
    const dialog = page.getByRole('dialog', { name: 'New session' });
    // Nothing known: the first screen is the project, with nothing on the summary line.
    await expect(dialog.getByTestId('wc-screen-project')).toBeVisible();
    await expect(dialog.getByTestId('wc-summary')).toHaveCount(0);
    await page.screenshot({ path: path.join(SHOTS, 'dialog-project.png') });
    await dialog.getByTestId('wc-project-none').click();

    // No project skips the work item: the folder, home by default.
    await expect(dialog.getByTestId('wc-screen-repo')).toBeVisible();
    await expect(dialog.getByTestId('wc-summary-project')).toHaveText('No project');
    await dialog.getByTestId('wc-next').click();

    await expect(dialog.getByTestId('wc-screen-final')).toBeVisible();
    await expect(dialog.locator('[data-testid^="wc-summary-"]')).toHaveText(['No project', 'Home folder']);
    // Where: the e2e machine (the session defaults follow the last machine a chat
    // started on, which other specs change).
    await dialog.getByTestId('context-machine').click();
    await page.getByTestId(`pick-machine-${env.workerSid}`).click();
    await expect(dialog.getByTestId('wc-where-row')).toContainText(env.workerName);
    await dialog.getByTestId('dispatch-kind-terminal').click();
    await expect(dialog.getByTestId('dispatch-kind-terminal')).toHaveAttribute('aria-pressed', 'true');
    await expect(dialog.getByTestId('dispatch-kind-chat')).toHaveAttribute('aria-pressed', 'false');
    await page.screenshot({ path: path.join(SHOTS, 'dialog-final.png'), animations: 'disabled' });

    const sent = page.waitForRequest((r) => r.url().endsWith('/api/sessions') && r.method() === 'POST');
    await dialog.getByTestId('dispatch-submit').click();
    const body = (await sent).postDataJSON() as Record<string, unknown>;
    expect(body).toMatchObject({ worker_selector: { worker_id: env.workerId }, session_kind: 'terminal' });
    expect(body['project_id']).toBeFalsy();
    expect(body['ticket_id']).toBeFalsy();
    expect(body['new_task']).toBeUndefined();
    await expect(dialog).toBeHidden();
  });
});
