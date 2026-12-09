import { execFileSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import type { Locator, Page } from '@playwright/test';
import { type Api, type E2EEnv, expect, loadEnv, test } from './fixtures';

/**
 * Stall handling (docs/design/stall-handling.md) against the suite's hub and its mock
 * machine. The hub runs with SYRE_STALL_MINUTE=5s (global-setup), so one minute of the
 * stall settings lasts five seconds; the mock engine's stall directives run real processes
 * (an inert `waitfor`, a polling `ping` on Windows; `sleep` / a read loop elsewhere), so
 * syred's process sampling and the hub's ladder run for real:
 *
 *   - a chat that left a silent background job shows "Quiet …" in the Work view;
 *   - one that answers Syre's note with waiting_on shows "Waiting on the release build until …";
 *   - an issue run blocked in a polling command is never interrupted, gets its notes, and
 *     ends as stalled: its Plan board card says "Stalled: attempt ended".
 */

interface StallSettings {
  quiet_minutes: number;
  interrupt_minutes: number;
  second_note_minutes: number;
  third_note_minutes: number;
  orchestrator_minutes: number;
  end_minutes: number;
  max_wait_minutes: number;
  note_user_sessions: boolean;
}

/** The ladder in seconds (×5 s): quiet 10 s, interrupt 20 s, notes and steps 10 s apart. */
const FAST: StallSettings = {
  quiet_minutes: 2,
  interrupt_minutes: 4,
  second_note_minutes: 2,
  third_note_minutes: 2,
  orchestrator_minutes: 2,
  end_minutes: 2,
  max_wait_minutes: 10,
  note_user_sessions: true,
};

/**
 * Starts a plain mock agent chat (POST /api/chats: no fleet tools, so it has Syre's
 * wait_for / waiting_on) and sends text from its session tab; returns its id.
 */
async function startChat(page: Page, api: Api, text: string): Promise<string> {
  const chat = await api<{ id: string; sid: string }>('POST', '/api/chats', { title: text, agent: 'mock', account_id: 'mock2' });
  await page.goto(`/work/${chat.sid}`);
  const tab = page.locator('[data-testid="session-tab"]');
  await tab.getByTestId('composer-input').fill(text);
  await tab.getByTestId('send-button').click();
  await expect(tab.getByTestId('user-bubble').filter({ hasText: text })).toBeVisible();
  return chat.id;
}

function nowLine(page: Page, pattern: RegExp): Locator {
  return page.getByTestId('live-now').filter({ hasText: pattern });
}

function initLocalGitRepo(env: E2EEnv): string {
  const dir = fs.mkdtempSync(path.join(env.reposDir, 'stall-'));
  execFileSync('git', ['init', '-b', 'main'], { cwd: dir, stdio: 'ignore' });
  execFileSync('git', ['config', 'user.email', 'e2e@syre.local'], { cwd: dir, stdio: 'ignore' });
  execFileSync('git', ['config', 'user.name', 'Syre E2E'], { cwd: dir, stdio: 'ignore' });
  fs.writeFileSync(path.join(dir, 'README.md'), '# Stall E2E\n');
  execFileSync('git', ['add', 'README.md'], { cwd: dir, stdio: 'ignore' });
  execFileSync('git', ['commit', '-m', 'init'], { cwd: dir, stdio: 'ignore' });
  return dir;
}

test.skip(({ isMobile }) => isMobile, 'the Work rail and Plan board lines are checked on desktop');

test.describe.serial('Stall handling (mock engine, SYRE_STALL_MINUTE=5s)', () => {
  let saved: StallSettings | undefined;
  const chats: string[] = [];
  const issues: string[] = [];

  test.beforeEach(async ({ page, api }) => {
    await page.goto('/work');
    await expect(page.locator('[data-testid="chat-view"]')).toBeVisible();
    if (!saved) saved = (await api<{ stall: StallSettings }>('GET', '/api/settings')).stall;
    await api('PUT', '/api/settings', { stall: FAST });
  });

  test.afterAll(async ({ playwright }) => {
    const env = loadEnv();
    // A request context of its own: the tests' pages are gone by now.
    const ctx = await playwright.request.newContext({
      baseURL: env.baseURL,
      extraHTTPHeaders: { Authorization: `Bearer ${env.adminToken}`, 'X-Syre-Request': '1' },
    });
    const api = async (method: string, urlPath: string, body?: unknown) => {
      const res = await ctx.fetch(urlPath, { method, data: body });
      if (!res.ok()) throw new Error(`${method} ${urlPath}: ${res.status()} ${await res.text()}`);
    };
    // Ending the sessions ends the mock commands they run (real processes).
    for (const id of issues) await api('POST', `/api/issues/${id}/cancel`, {}).catch(() => undefined);
    for (const id of chats) await api('DELETE', `/api/chats/${id}`).catch(() => undefined);
    if (saved) await api('PUT', '/api/settings', { stall: saved });
    await ctx.dispose();
  });

  test('a chat that left a silent background job shows Quiet in the Work view', async ({ page, api }) => {
    test.setTimeout(120_000);
    chats.push(await startChat(page, api, 'LEAVE_SILENT_JOB IGNORE_PRODS quiet check'));
    // Quiet after 10 s; the note it ignores does not change that.
    await expect(nowLine(page, /Quiet \d+[sm]: .+ shows no CPU or output/).first()).toBeVisible({ timeout: 90_000 });
  });

  test('a chat that answers the note with waiting_on shows its declared wait', async ({ page, api }) => {
    test.setTimeout(120_000);
    chats.push(await startChat(page, api, 'LEAVE_SILENT_JOB DECLARE_ON_PROD wait check'));
    await expect(nowLine(page, /Waiting on the release build until \d\d:\d\d/).first()).toBeVisible({ timeout: 90_000 });
  });

  test('an issue run blocked in a polling command ends as stalled on the Plan board', async ({ page, api }) => {
    test.setTimeout(300_000);
    const env = loadEnv();
    const repoDir = initLocalGitRepo(env);
    let projID = '';
    try {
      const proj = await api<{ id: string }>('POST', '/api/projects', { name: `StallE2E-${Date.now()}` });
      projID = proj.id;
      const repo = await api<{ id: string }>('POST', `/api/projects/${proj.id}/repos`, { name: 'app', remote_url: repoDir, default_branch: 'main' });
      const issue = await api<{ id: string; sid: string }>('POST', '/api/issues', {
        project_id: proj.id,
        kind: 'feature',
        title: 'Wait on a remote that never answers',
        body: 'HANG_POLLING: the command polls a remote and never finishes.',
        status: 'ready',
        hints: { agent: 'mock' },
      });
      issues.push(issue.id);
      await api('PUT', `/api/issues/${issue.id}/repos/${repo.id}`, { base_branch: 'main', target_branch: 'feat/stall-e2e' });
      await page.getByRole('navigation', { name: 'Views' }).locator('[data-view="plan"]').click();
      await api('POST', `/api/projects/${proj.id}/autopilot`, { play: true });

      const card = page.locator(`[data-card="${issue.sid}"]`);
      // Quiet: the command polls (I/O, no CPU), so it is never interrupted …
      await expect(card.getByTestId('card-stall')).toContainText(/Quiet \d+[sm]: .+ shows I\/O only/, { timeout: 90_000 });
      // … and after its notes and the Orchestrator wake the attempt ends as stalled.
      await expect(card.getByTestId('card-stall')).toHaveText('Stalled: attempt ended', { timeout: 180_000 });
      // The hub recorded the ended attempt as stalled.
      const { attempts } = await api<{ attempts: { failure_category?: string }[] }>('GET', `/api/issues/${issue.id}/attempts`);
      expect(attempts.map((a) => a.failure_category)).toContain('stalled');
    } finally {
      if (projID) await api('POST', `/api/projects/${projID}/autopilot`, { play: false }).catch(() => undefined);
      fs.rmSync(repoDir, { recursive: true, force: true });
    }
  });
});
