import { expect, test } from '@playwright/test';
import { api, expectNoHorizontalOverflow, loadEnv, login, openSettingsSection, shot } from './ops-helpers';

/**
 * Scheduled maintenance (docs/design/maintenance.md), with the real hub's timers: a disk
 * check made in Settings → Maintenance runs on the hub at its next tick, and its verdict and
 * summary show in the list; Ship shows it with its results, and Run now adds another. The
 * phone's Ship lists the same check and its results, in one column.
 */

interface Schedule {
  id: string;
  sid: string;
  verdict?: string;
  last_run_at?: string;
}

test.describe('Maintenance', () => {
  test.setTimeout(120_000);

  test('a disk check made in Settings runs, and Ship shows its verdict and results', async ({ page, isMobile }) => {
    test.skip(isMobile, 'Settings is a desktop dialog; the phone test below reads Ship');
    const env = loadEnv();
    await login(page, env, '/work');
    const name = `Maintenance ${Date.now()}`;
    const proj = await api<{ id: string }>(page, 'POST', '/api/projects', { name });
    try {
      await openSettingsSection(page, 'Maintenance', 'settings-maintenance');
      const section = page.getByTestId('settings-maintenance');
      await section.getByTestId('maint-project').selectOption({ label: name });
      await section.getByTestId('maint-new').click();

      const dialog = page.getByTestId('maintenance-dialog');
      await expect(dialog).toBeVisible();
      await expect(dialog.getByTestId('maint-kind-disk')).toBeChecked();
      await expect(dialog.getByTestId('maint-machine')).toHaveValue('hub');
      // The form says what the hub would refuse before asking it.
      await dialog.getByTestId('maint-warnPercent').fill('99');
      await dialog.getByTestId('maint-save').click();
      await expect(dialog.getByText('Warn at 99% is above fail at 95%.')).toBeVisible();
      await dialog.getByTestId('maint-warnPercent').fill('80');
      await dialog.getByTestId('maint-interval').fill('1m');
      await dialog.getByTestId('maint-save').click();
      await expect(dialog).toBeHidden();

      const row = section.locator('[data-testid="maint-schedule"][data-kind="disk"]');
      await expect(row).toBeVisible();
      await expect(row).toContainText('every 1m');
      // The hub's timers run it at their next tick (every 15 s).
      await expect(row.getByTestId('maint-verdict')).not.toHaveText('not run yet', { timeout: 45_000 });
      await expect(row.getByTestId('maint-summary')).toContainText('warn at 80%');
      await shot(page, 'maintenance-settings-1440.png');
      await page.keyboard.press('Escape');

      await page.goto(`${env.baseURL}/ship`);
      const ship = page.locator(`[data-testid="ship-project"][data-project="${name}"]`).getByTestId('ship-maintenance');
      const shipRow = ship.locator('[data-testid="maint-schedule"][data-kind="disk"]');
      await expect(shipRow).toBeVisible();
      await shipRow.getByTestId('maint-results-toggle').click();
      const results = shipRow.getByTestId('maint-results');
      await expect(results.getByTestId('maint-result')).toHaveCount(1, { timeout: 20_000 });
      await shipRow.getByTestId('maint-run').click();
      await expect(results.getByTestId('maint-result')).toHaveCount(2, { timeout: 30_000 });
      await expect(results.getByTestId('maint-result').first()).toContainText('used');
      await shot(page, 'maintenance-ship-1440.png');
    } finally {
      await api(page, 'DELETE', `/api/projects/${proj.id}`);
    }
  });

  test('the phone’s Ship lists the check with its verdict and results', async ({ page, isMobile }) => {
    test.skip(!isMobile, 'the desktop test above makes it in Settings');
    const env = loadEnv();
    await login(page, env, '/inbox');
    const name = `Maintenance phone ${Date.now()}`;
    const proj = await api<{ id: string }>(page, 'POST', '/api/projects', { name });
    try {
      const sch = await api<Schedule>(page, 'POST', '/api/maintenance', { project: proj.id, kind: 'disk', interval: '1h' });
      await page.goto(`${env.baseURL}/inbox/ship`);
      const row = page.locator(`[data-schedule="${sch.sid}"]`);
      await expect(row).toBeVisible({ timeout: 20_000 });
      await expect(row.getByTestId('maint-verdict')).not.toHaveText('not run yet', { timeout: 45_000 });
      await row.getByTestId('maint-results-toggle').click();
      await expect(row.getByTestId('maint-result').first()).toBeVisible({ timeout: 20_000 });
      await expectNoHorizontalOverflow(page, `[data-schedule="${sch.sid}"]`);
      await shot(page, 'maintenance-ship-390.png');
    } finally {
      await api(page, 'DELETE', `/api/projects/${proj.id}`);
    }
  });
});
