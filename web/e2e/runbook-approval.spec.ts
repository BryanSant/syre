import fs from 'node:fs';
import { expect, test } from '@playwright/test';
import { api, eventually, expectNoHorizontalOverflow, gitRepo, loadEnv, login, shot } from './ops-helpers';

/**
 * A runbook's approval card (docs/design/runbooks.md), end to end with the real hub and the
 * suite's machine: a repo whose default branch carries .syre/host.toml (a privileged step
 * and its script) runs its pipeline, which records the revision; asking for it in an
 * environment that requires approval proves it first (on this suite's machine no guest of
 * the target's OS can be made, so the proof is unavailable and the card says so), then
 * waits in Decisions. The card shows why, the proof, the grant it gives, and every file
 * whole (a first apply); denying it ends the application, which Ship shows. The phone opens
 * the same card full screen from the inbox.
 */

const SCRIPT = '#!/bin/sh\necho hello from the runbook > /tmp/syre-e2e-runbook\n';
const HOST_TOML = [
  '[[step]]',
  'name = "hello"',
  'check = "test -f /tmp/syre-e2e-runbook"',
  'apply = ".syre/host/hello.sh"',
  'privileged = true',
  '',
].join('\n');

interface Ids {
  projectId: string;
  projectName: string;
  appSid: string;
  appId: string;
  origin: string;
}

test.describe('Runbook approval card', () => {
  test.setTimeout(240_000);

  async function setUp(page: import('@playwright/test').Page, env: ReturnType<typeof loadEnv>): Promise<Ids> {
    const origin = gitRepo('syre-e2e-runbook-', { '.syre/host.toml': HOST_TOML, '.syre/host/hello.sh': SCRIPT });
    const projectName = `Runbooks ${Date.now()}`;
    const proj = await api<{ id: string }>(page, 'POST', '/api/projects', { name: projectName });
    const repo = await api<{ id: string }>(page, 'POST', `/api/projects/${proj.id}/repos`, {
      name: 'infra',
      remote_url: origin,
      default_branch: 'main',
    });
    const envRow = await api<{ id: string }>(page, 'POST', `/api/projects/${proj.id}/environments`, {
      name: 'staging',
      kind: 'staging',
      requires_approval: true,
    });
    await api(page, 'POST', `/api/environments/${envRow.id}/targets`, { machine: env.workerId });
    await api(page, 'POST', `/api/projects/${proj.id}/repos/${repo.id}/pipeline-runs`, {});
    await eventually(
      async () => {
        const list = await api<{ revision: { problem?: string } }[]>(page, 'GET', `/api/projects/${proj.id}/runbooks`);
        return list.length ? list : undefined;
      },
      120_000,
      'the runbook revision of the passed run',
    );
    const app = await api<{ id: string; sid: string }>(page, 'POST', `/api/projects/${proj.id}/runbooks/${repo.id}/apply`, {
      environment: envRow.id,
    });
    await eventually(
      async () => {
        const a = await api<{ state: string }>(page, 'GET', `/api/runbook-applications/${app.id}`);
        return a.state === 'awaiting_approval' ? a : undefined;
      },
      150_000,
      'the application to wait for approval',
    );
    return { projectId: proj.id, projectName, appSid: app.sid, appId: app.id, origin };
  }

  test('Ship opens the card in Decisions: reasons, proof, grant, whole files; deny ends it', async ({ page, isMobile }) => {
    test.skip(isMobile, 'the phone test below opens the card from the inbox');
    const env = loadEnv();
    await login(page, env, '/ship');
    const ids = await setUp(page, env);
    try {
      const section = page.locator(`[data-testid="ship-project"][data-project="${ids.projectName}"]`);
      const runbook = section.getByTestId('ship-runbooks').locator('[data-testid="runbook"][data-repo="infra"]');
      await expect(runbook).toBeVisible({ timeout: 20_000 });
      await expect(runbook.getByTestId('runbook-privileged')).toHaveText('privileged');
      const application = runbook.locator(`[data-application="${ids.appSid}"]`);
      await expect(application.getByTestId('runbook-application-state')).toHaveText('Awaiting approval');

      await application.getByRole('button', { name: /Open the approval of runbook application/ }).click();
      const card = page.getByTestId('decision-runbook');
      await expect(card).toBeVisible();
      await expect(card.getByTestId('runbook-title')).toContainText("infra's runbook");
      await expect(card.getByTestId('runbook-reasons')).toContainText('as root');
      await expect(card.getByTestId('runbook-reasons')).toContainText('staging asks a person');
      const proof = card.getByTestId('runbook-proof-state').first();
      await expect(proof).toBeVisible();
      if ((await proof.textContent())?.includes('unavailable')) {
        await expect(card.getByTestId('runbook-unproven')).toContainText('Not proven on a disposable guest');
      }
      await expect(card.getByTestId('runbook-grant')).toContainText('staging run infra');
      await expect(card.getByTestId('runbook-against')).toContainText('first apply');
      const script = card.locator('[data-testid="runbook-file"][data-path=".syre/host/hello.sh"]');
      await expect(script.getByTestId('runbook-content')).toContainText('hello from the runbook');
      await expect(script.getByTestId('runbook-file-privileged')).toHaveText('runs as root');
      await shot(page, 'runbook-approval-1440.png');

      await card.getByTestId('runbook-note').fill('not on staging today');
      await card.getByTestId('runbook-deny').click();
      await expect(card.getByTestId('runbook-decided')).toContainText('Denied');
      await page.getByTestId('questions-close').click();
      await expect(application.getByTestId('runbook-application-state')).toHaveText('Canceled');
    } finally {
      await api(page, 'DELETE', `/api/projects/${ids.projectId}`);
      fs.rmSync(ids.origin, { recursive: true, force: true });
    }
  });

  test('the phone opens the card full screen from the inbox, and it fits', async ({ page, isMobile }) => {
    test.skip(!isMobile, 'the desktop test above opens it from Ship');
    const env = loadEnv();
    await login(page, env, '/inbox');
    const ids = await setUp(page, env);
    try {
      const item = page.locator(`[data-testid="decision-item"][data-runbook="${ids.appSid}"]`);
      await expect(item).toBeVisible({ timeout: 20_000 });
      await item.click();
      const card = page.getByTestId('decision-runbook');
      await expect(card).toBeVisible();
      await expect(card.getByTestId('runbook-reasons')).toContainText('as root');
      await expect(card.getByTestId('runbook-files')).toContainText('.syre/host/hello.sh');
      await expectNoHorizontalOverflow(page, '[data-testid="decision-runbook"]');
      await shot(page, 'runbook-approval-390.png');
      await card.getByTestId('runbook-deny').click();
      await expect(card.getByTestId('runbook-decided')).toContainText('Denied');
    } finally {
      await api(page, 'DELETE', `/api/projects/${ids.projectId}`);
      fs.rmSync(ids.origin, { recursive: true, force: true });
    }
  });
});
