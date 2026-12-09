import { execFileSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { type E2EEnv, expect, test } from './fixtures';

/**
 * Autopilot Play/Pause (SYR-08DMH): creates a project, repo, and ready issue with a mock
 * agent hint via REST, presses Play in the Work mode header, observes the issue run to
 * review, and verifies Play turns off automatically (state: finished) when done.
 */

function initLocalGitRepo(env: E2EEnv): string {
  const dir = fs.mkdtempSync(path.join(env.reposDir, 'autopilot-'));
  execFileSync('git', ['init', '-b', 'main'], { cwd: dir, stdio: 'ignore' });
  execFileSync('git', ['config', 'user.email', 'e2e@syre.local'], { cwd: dir, stdio: 'ignore' });
  execFileSync('git', ['config', 'user.name', 'Syre E2E'], { cwd: dir, stdio: 'ignore' });
  fs.writeFileSync(path.join(dir, 'README.md'), '# Autopilot E2E\n');
  execFileSync('git', ['add', 'README.md'], { cwd: dir, stdio: 'ignore' });
  execFileSync('git', ['commit', '-m', 'init'], { cwd: dir, stdio: 'ignore' });
  return dir;
}

test.skip(({ isMobile }) => isMobile, 'the Autopilot header toggle is a desktop Plan view');

test.describe('Autopilot Play/Pause (mock engine)', () => {
  test('plays a ready issue to completion and turns Play off automatically', async ({ page, env, api }) => {
    await page.goto('/work');
    await expect(page.locator('[data-testid="chat-view"]')).toBeVisible();

    const repoDir = initLocalGitRepo(env);
    try {
      const projName = `AutopilotE2E-${Date.now()}`;
      const proj = await api<{ id: string; sid: string; name: string }>('POST', '/api/projects', {
        name: projName,
      });
      const repo = await api<{ id: string }>('POST', `/api/projects/${proj.id}/repos`, {
        name: 'app',
        remote_url: repoDir,
        default_branch: 'main',
      });
      const issue = await api<{ id: string; sid: string }>('POST', '/api/issues', {
        project_id: proj.id,
        kind: 'feature',
        title: 'Autopilot mock job',
        body: 'Complete a short scripted mock run.',
        status: 'ready',
        hints: { agent: 'mock' },
      });
      await api('PUT', `/api/issues/${issue.id}/repos/${repo.id}`, {
        base_branch: 'main',
        target_branch: 'feat/autopilot-e2e',
      });

      // Open Work mode and select our project in the Autopilot header control.
      await page.getByRole('navigation', { name: 'Views' }).locator('[data-view="plan"]').click();
      const scope = page.getByTestId('autopilot-scope');
      await expect(scope).toBeVisible();
      await expect(scope.locator(`option[value="${proj.id}"]`)).toHaveCount(1);
      await scope.selectOption(proj.id);

      const toggle = page.getByTestId('autopilot-toggle');
      const stateBadge = page.getByTestId('autopilot-state');
      await expect(stateBadge).toHaveAttribute('data-state', 'paused');
      await expect(toggle).toHaveAttribute('aria-pressed', 'false');
      await expect(page.getByTestId('autopilot-count-dispatchable')).toContainText('1 dispatchable');

      // Press Play -> issue is dispatched and runs on the mock engine, then Play turns off when done.
      await toggle.click();

      // Issue reaches review on the hub and a task ran for it.
      await expect
        .poll(
          async () =>
            (await api<{ issue: { status: string } }>('GET', `/api/issues/${issue.id}`)).issue.status,
          { timeout: 20_000 },
        )
        .toBe('review');

      // Live fleet update turns Play off and marks state as finished.
      await expect(stateBadge).toHaveAttribute('data-state', 'finished', { timeout: 10_000 });
      await expect(toggle).toHaveAttribute('aria-pressed', 'false');
      await expect(page.getByTestId('autopilot-count-dispatchable')).toContainText('0 dispatchable');
      await expect(page.getByTestId('autopilot-count-running')).toContainText('0 running');
      await expect(page.getByTestId('autopilot-count-decisions')).toContainText('0 decisions');

      const finalState = await api<{ play: boolean; state: string }>('GET',
        `/api/projects/${proj.id}/autopilot`,
      );
      expect(finalState.play).toBe(false);
      expect(finalState.state).toBe('finished');
    } finally {
      fs.rmSync(repoDir, { recursive: true, force: true });
    }
  });
});
