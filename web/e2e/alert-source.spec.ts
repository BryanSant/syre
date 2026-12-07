import { expect, test } from '@playwright/test';
import { api, expectNoHorizontalOverflow, fakeServer, loadEnv, login, shot } from './ops-helpers';

/**
 * Alert sources (docs/design/alerts.md), with the real hub polling a fake Alertmanager (the
 * suite has no real one): Projects and repos → Alerts adds a source with its URL, its
 * environment, how often to poll and a password that is sealed and never shown again; Poll
 * now reads what fires, and the source's status line and the firing alert's labels show.
 * The phone's Ship lists the source with its last poll.
 */

const SECRET = 'am-e2e-password-never-rendered-7';

function alertmanager(seen: { auth: string[] }) {
  return fakeServer((req, res) => {
    seen.auth.push(String(req.headers['authorization'] ?? ''));
    if (req.url?.startsWith('/api/v2/alerts')) {
      res.writeHead(200, { 'Content-Type': 'application/json' });
      res.end(
        JSON.stringify([
          {
            labels: { alertname: 'HighLatency', service: 'api', severity: 'page' },
            annotations: { summary: 'p99 over 2s' },
            startsAt: new Date(Date.now() - 60_000).toISOString(),
            fingerprint: 'f00d',
            generatorURL: 'http://prometheus.invalid/graph',
            status: { state: 'active' },
          },
        ]),
      );
      return;
    }
    res.writeHead(404);
    res.end();
  });
}

test.describe('Alert sources', () => {
  test.setTimeout(90_000);

  test('add a source with a sealed password, poll it, and see what fires', async ({ page, isMobile }) => {
    test.skip(isMobile, 'Projects and repos is a desktop dialog; the phone test below reads Ship');
    const env = loadEnv();
    const seen = { auth: [] as string[] };
    const am = await alertmanager(seen);
    await login(page, env, '/plan');
    const proj = await api<{ id: string; sid: string }>(page, 'POST', '/api/projects', { name: `Alerts ${Date.now()}` });
    try {
      await api(page, 'POST', `/api/projects/${proj.id}/environments`, { name: 'staging', kind: 'staging' });
      await page.getByTestId('open-projects').click();
      await page.getByTestId(`project-alerts-${proj.sid}`).click();
      const dialog = page.getByTestId('alert-sources-dialog');
      await expect(dialog).toBeVisible();
      await dialog.getByTestId('alert-new').click();
      const form = dialog.getByTestId('alert-editor');
      await form.getByTestId('alert-name').fill('prom');
      await form.getByTestId('alert-url').fill(am.url);
      await form.getByTestId('alert-environment').selectOption('staging');
      await form.getByTestId('alert-interval').fill('5s');
      await form.getByTestId('alert-save').click();
      await expect(form.getByRole('alert').first()).toContainText('15s to 1h');
      await form.getByTestId('alert-interval').fill('30s');
      await form.getByTestId('alert-username').fill('syre');
      const password = form.getByTestId('alert-secret-password');
      await expect(password).toHaveAttribute('type', 'password');
      await password.fill(SECRET);
      await form.getByTestId('alert-save').click();
      await expect(form).toBeHidden();

      const row = dialog.getByTestId('alert-source');
      await expect(row).toHaveCount(1);
      await expect(row).toContainText('credentials stored');
      await row.getByTestId('alert-poll').click();
      await expect(row.getByTestId('alert-status')).toHaveText('1 firing', { timeout: 15_000 });
      await expect(row.getByTestId('alert-last-poll')).toBeVisible();
      const firing = row.getByTestId('alert-firing');
      await expect(firing).toContainText('alertname=HighLatency');
      await expect(firing).toContainText('severity=page');
      expect(seen.auth.some((a) => a === `Basic ${Buffer.from(`syre:${SECRET}`).toString('base64')}`)).toBe(true);
      expect(await page.content()).not.toContain(SECRET);

      // Editing never fills the secret back; leaving it empty keeps it.
      await row.getByTestId('alert-edit').click();
      await expect(dialog.getByTestId('alert-secret-password')).toHaveValue('');
      await expect(dialog.getByTestId('alert-stored')).toHaveText('stored');
      await dialog.getByTestId('alert-save').click();
      await expect(dialog.getByTestId('alert-source')).toContainText('credentials stored');
      await shot(page, 'alert-source-1440.png');
    } finally {
      await api(page, 'DELETE', `/api/projects/${proj.id}`);
      await am.close();
    }
  });

  test('the phone’s Ship lists a project’s alert source with its last poll', async ({ page, isMobile }) => {
    test.skip(!isMobile, 'the desktop test above adds it in Projects and repos');
    const env = loadEnv();
    const am = await alertmanager({ auth: [] });
    await login(page, env, '/inbox');
    const proj = await api<{ id: string }>(page, 'POST', '/api/projects', { name: `Alerts phone ${Date.now()}` });
    try {
      await api(page, 'POST', `/api/projects/${proj.id}/environments`, { name: 'staging', kind: 'staging' });
      const src = await api<{ id: string; sid: string }>(page, 'POST', '/api/alert-sources', {
        project: proj.id,
        name: 'prom',
        kind: 'alertmanager',
        url: am.url,
        environment: 'staging',
        interval: '30s',
      });
      await api(page, 'POST', `/api/alert-sources/${src.id}/poll`);
      await page.goto(`${env.baseURL}/inbox/ship`);
      const chip = page.getByTestId('ship-alerts').locator(`[data-source="${src.sid}"]`);
      await expect(chip).toContainText('1 firing', { timeout: 20_000 });
      await expectNoHorizontalOverflow(page, '[data-testid="ship-alerts"]');
      await shot(page, 'alert-source-390.png');
    } finally {
      await api(page, 'DELETE', `/api/projects/${proj.id}`);
      await am.close();
    }
  });
});
