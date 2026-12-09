import { execFileSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { expect, test } from './fixtures';
import { resumeFleetIfPaused } from './global-setup';

/**
 * The New session dialog on a phone (SYR-F74TA): the work context goes one step per
 * screen, the summary line grows as steps are answered, and the last screen holds where,
 * what and Start. One flow from nothing known to a started session, and the inbox's own
 * New session entry point (SYR-NNM5M), which knows nothing either. New session starts an
 * agent chat (POST /api/chats); terminals have their own one-click entry points.
 *
 * Each test makes what it needs (its project, its folder) and picks the e2e machine
 * itself, so neither depends on what the desktop project's specs left behind.
 */

/** Where the issue's evidence screenshots go: SYRE_E2E_SHOTS, else the test's output. */
function shotsDir(): string {
  return process.env['SYRE_E2E_SHOTS'] ?? test.info().outputPath('shots');
}

test.describe('work context on a phone', () => {
  test.skip(({ isMobile }) => !isMobile, 'phone layout');

  test('nothing known: project, work item, folder, then where, what and Start', async ({ page, env, api }) => {
    await resumeFleetIfPaused(env.baseURL, env.adminToken);
    const stamp = Date.now().toString(36);
    const projectName = `Phone ${stamp}`;
    // A folder of its own on the e2e machine, typed in the repo step.
    const folder = path.join(env.workdir, `f74ta-${stamp}`);
    fs.mkdirSync(folder, { recursive: true });
    execFileSync('git', ['init', '-q'], { cwd: folder });

    const project = await api<{ id: string }>('POST', '/api/projects', { name: projectName });
    await page.goto('/work');
    // The signed-in Work view is up (its New session button), with the project loaded.
    await page.getByTestId('work-new').click();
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
    await dialog.getByTestId('wc-no-checkout').check();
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
    await expect(dialog.getByTestId('wc-no-checkout')).toBeChecked();

    const sent = page.waitForRequest((r) => r.url().endsWith('/api/chats') && r.method() === 'POST');
    await dialog.getByTestId('dispatch-submit').click();
    const body = (await sent).postDataJSON() as Record<string, unknown>;
    expect(body).toMatchObject({ worker_id: env.workerId, project_id: project.id, new_task: { title: 'Fix the flaky proctree test' }, cwd: folder, use_checkout: false });
    await expect(dialog).toBeHidden();
  });

  test('inbox New session: knows nothing, asks project then folder, and starts a chat there', async ({ page, env }) => {
    await resumeFleetIfPaused(env.baseURL, env.adminToken);
    const SHOTS = shotsDir();
    fs.mkdirSync(SHOTS, { recursive: true });

    await page.goto('/inbox');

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
    await page.screenshot({ path: path.join(SHOTS, 'dialog-final.png'), animations: 'disabled' });

    const sent = page.waitForRequest((r) => r.url().endsWith('/api/chats') && r.method() === 'POST');
    await dialog.getByTestId('dispatch-submit').click();
    const body = (await sent).postDataJSON() as Record<string, unknown>;
    expect(body).toMatchObject({ worker_id: env.workerId, cwd: '~' });
    expect(body['project_id']).toBeFalsy();
    expect(body['issue_id']).toBeFalsy();
    expect(body['new_task']).toBeUndefined();
    await expect(dialog).toBeHidden();
  });
});
