import { ChildProcess } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import type { Page } from '@playwright/test';
import { expect, test } from './fixtures';
import { spawnJoin } from './global-setup';

/**
 * Manual machines join with a one-time code (SYR-RK9YD): Add machine → Manual shows one
 * `syred join` command; a syred started with it appears live; Fleet → Details →
 * Revoke credential disconnects it; Settings → Security rotation lists joined machines.
 */

const shots = process.env['SYRE_UI_SHOTS'];
if (shots) fs.mkdirSync(shots, { recursive: true });
async function shot(page: Page, name: string): Promise<void> {
  if (shots) await page.screenshot({ path: path.join(shots, name) });
}

test.skip(({ isMobile }) => isMobile, 'desktop Fleet and Settings');

test.describe('Manual machine join', () => {
  const procs: ChildProcess[] = [];
  test.afterAll(() => {
    for (const p of procs) p.kill('SIGTERM');
  });

  test('Manual shows a join command; a syred started with it appears; revoke disconnects it', async ({ page, env, api }) => {
    await page.goto('/fleet');
    await page.getByTestId('fleet-add-machine').click();
    const modal = page.locator('[data-testid="add-machine-panel"]');
    await modal.getByTestId('add-machine-tab-manual').click();
    const cmd = modal.getByTestId('join-command');
    await expect(cmd).toHaveText(/^syred join http:\/\/\S+ [0-9A-HJKMNP-TV-Z]{4}-[0-9A-HJKMNP-TV-Z]{4}$/);
    await expect(modal.getByTestId('join-expiry')).toHaveText(/expires in 1[45] min/);
    await shot(page, 'add-machine-manual.png');

    // Run the shown command (against the suite's loopback hub URL) with --foreground.
    const code = (await cmd.textContent())!.trim().split(' ').pop()!;
    const name = 'e2e-joined';
    procs.push(
      spawnJoin(env.syredBin, env.repoRoot, env.baseURL, code, path.join(env.tmpDir, 'joined-state'), [
        '--name',
        name,
        '--enable-mock-driver',
      ]),
    );
    const joined = modal.getByTestId('joined-machine');
    await expect(joined).toContainText(name, { timeout: 15_000 });
    await expect(modal.getByTestId('joined-state')).toHaveText(/Online/, { timeout: 15_000 });
    await shot(page, 'add-machine-manual-joined.png');
    // Shown uppercase (SYR-B98N4); test ids and routes use the lowercase ID.
    const sid = (await joined.locator('.font-mono-ide').textContent())!.trim().toLowerCase();
    await page.keyboard.press('Escape');
    await expect(modal).toBeHidden();

    // Fleet → Details → Revoke credential (confirmed) disconnects it.
    await page.getByTestId(`machine-details-${sid}`).click();
    const details = page.locator('[data-testid="machine-detail-modal"]');
    const cred = details.getByTestId('machine-credential');
    await expect(cred).toContainText('joined with a code');
    await cred.getByTestId('revoke-credential').click();
    await shot(page, 'machine-details-revoke-confirm.png');
    await cred.getByTestId('confirm-revoke-credential').click();
    await expect(cred.getByTestId('credential-none')).toBeVisible();
    await expect(details.getByText('offline', { exact: true })).toBeVisible({ timeout: 10_000 });
    await shot(page, 'machine-details-revoked.png');
    await page.keyboard.press('Escape');

    // The machine that joined at suite start is still online.
    await expect(page.getByTestId(`machine-details-${env.workerSid}`)).toBeVisible();

    // Remove the revoked machine so later specs see only the suite's worker.
    for (const p of procs.splice(0)) p.kill('SIGTERM');
    await api('DELETE', `/api/workers/${sid}`);
  });

  test('Settings → Security rotation needs confirmation and lists joined machines', async ({ page }) => {
    // Rotation would disconnect the suite's worker; check the dialog, then cancel.
    await page.goto('/fleet');
    // The app is up (its hotkeys too) once Fleet renders.
    await expect(page.getByTestId('fleet-add-machine')).toBeVisible();
    await page.keyboard.press('ControlOrMeta+k');
    const palette = page.getByRole('dialog', { name: 'Search and commands' });
    await palette.getByRole('combobox').fill('Settings');
    await palette.getByRole('option', { name: /^Settings/ }).first().click();
    const sec = page.getByTestId('security-machine-credentials');
    await sec.scrollIntoViewIfNeeded();
    await sec.getByTestId('rotate-machine-credentials').click();
    await expect(sec.getByText(/Disconnect every machine that joined with a code/)).toBeVisible();
    await shot(page, 'settings-security-rotate.png');
    await sec.getByRole('button', { name: 'Cancel' }).click();
    await expect(sec.getByTestId('rotate-machine-credentials')).toBeVisible();
  });
});
