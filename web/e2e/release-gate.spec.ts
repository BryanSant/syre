import { expect, test } from '@playwright/test';
import { api, loadEnv, login, shot } from './ops-helpers';

/**
 * A repo's release gate on external CI (docs/design/factory.md, "External CI and the
 * release gate"): Projects and repos → the repo's switch makes its releases wait for its
 * external CI too; the hub records who set it, and the switch reads it back after a reload.
 */

interface Gates {
  gates: { repo_id: string; external_checks: boolean; updated_by?: string }[];
}

test.skip(({ isMobile }) => isMobile, 'Projects and repos is a desktop dialog');

test('the external-checks switch of a repo sets its release gate, and stays set', async ({ page }) => {
  const env = loadEnv();
  await login(page, env, '/plan');
  const proj = await api<{ id: string }>(page, 'POST', '/api/projects', { name: `Gates ${Date.now()}` });
  try {
    const repo = await api<{ id: string; sid: string }>(page, 'POST', `/api/projects/${proj.id}/repos`, {
      name: 'api',
      remote_url: `https://example.invalid/acme/api-${Date.now()}.git`,
      default_branch: 'main',
    });
    await page.getByTestId('open-projects').click();
    const toggle = page.getByTestId(`repo-release-gate-${repo.sid}`);
    await expect(toggle).toBeEnabled();
    await expect(toggle).not.toBeChecked();
    await toggle.check();
    await expect(toggle).toBeChecked();
    await expect(page.getByTestId(`repo-release-${repo.sid}`)).toContainText('Set by');
    const gates = await api<Gates>(page, 'GET', `/api/projects/${proj.id}/release-gates`);
    expect(gates.gates.find((g) => g.repo_id === repo.id)?.external_checks).toBe(true);
    await shot(page, 'release-gate-1440.png');

    await page.reload();
    await page.getByTestId('open-projects').click();
    await expect(page.getByTestId(`repo-release-gate-${repo.sid}`)).toBeChecked();
    await page.getByTestId(`repo-release-gate-${repo.sid}`).uncheck();
    await expect(page.getByTestId(`repo-release-gate-${repo.sid}`)).not.toBeChecked();
    const after = await api<Gates>(page, 'GET', `/api/projects/${proj.id}/release-gates`);
    expect(after.gates.find((g) => g.repo_id === repo.id)?.external_checks).toBe(false);
  } finally {
    await api(page, 'DELETE', `/api/projects/${proj.id}`);
  }
});
