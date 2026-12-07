import { expect, test, type Page } from '@playwright/test';
import { api, expectNoHorizontalOverflow, loadEnv, login, openSettingsSection, shot } from './ops-helpers';

/**
 * Gitops environments (docs/design/gitops.md): Settings → Environments makes one that
 * deploys through a manifests repo (a repo of the project, its branch and directory, an
 * edit writing the api image's digest, and Argo CD to wait for), and Ship shows it as
 * "gitops → repo@branch". A gitops deploy shows its manifests commit with a link to the
 * forge, and Argo CD's sync and health: the suite has no Argo CD or forge, so the deploys
 * list is a fake of what the hub returns for such a deploy.
 */

const COMMIT = '9f1c2b3a4d5e6f708192a3b4c5d6e7f809a1b2c3';

/** The hub's answer for the project's deploys, as a gitops deploy that Argo CD synced. */
async function fakeGitOpsDeploy(page: Page, projectId: string, envId: string): Promise<void> {
  await page.route((url) => url.pathname === '/api/deploys' && url.searchParams.get('project') === projectId, (route) =>
    route.fulfill({
      contentType: 'application/json',
      body: JSON.stringify([
        {
          id: 'd-gitops',
          sid: 'dp7qk3m',
          project_id: projectId,
          release_id: 'rel1',
          environment_id: envId,
          state: 'succeeded',
          trigger: 'release',
          requester: 'syre',
          created_at: new Date(Date.now() - 120_000).toISOString(),
          finished_at: new Date(Date.now() - 60_000).toISOString(),
          updated_at: new Date().toISOString(),
          gitops: {
            commit: COMMIT,
            files: ['apps/api/kustomization.yaml'],
            pushed_at: new Date().toISOString(),
            argo: { sync: 'Synced', health: 'Healthy', revision: COMMIT },
          },
          project: 'gitops',
          environment: 'prod-gitops',
          environment_kind: 'staging',
          release_sid: 'rl7qk3m',
          commits: [],
          services: [],
          targets: [],
        },
      ]),
    }),
  );
}

async function setUpProject(page: Page, name: string): Promise<{ id: string }> {
  const proj = await api<{ id: string }>(page, 'POST', '/api/projects', { name });
  await api(page, 'POST', `/api/projects/${proj.id}/repos`, {
    name: 'deploy',
    remote_url: 'https://github.com/acme/deploy.git',
    default_branch: 'main',
  });
  return proj;
}

// The fake deploys answer is a page route; a service worker's fetches would bypass it.
test.use({ serviceWorkers: 'block' });

test.describe('Gitops environments', () => {
  test('Settings → Environments makes a gitops environment; Ship shows it and its deploy', async ({ page, isMobile }) => {
    test.skip(isMobile, 'Settings is a desktop dialog; the phone test below reads Ship');
    const env = loadEnv();
    await login(page, env, '/work');
    const name = `Gitops ${Date.now()}`;
    const proj = await setUpProject(page, name);
    try {
      await openSettingsSection(page, 'Environments', 'settings-environments');
      const section = page.getByTestId('settings-environments');
      await section.getByTestId('env-project').selectOption({ label: name });
      await section.getByTestId('env-name').fill('prod-gitops');
      await section.getByTestId('env-deployer-new').selectOption('gitops');
      await section.getByTestId('env-add').click();

      const editor = section.getByTestId('gitops-editor');
      await expect(editor).toBeVisible();
      await editor.getByTestId('gitops-save').click();
      await expect(editor.getByRole('alert').first()).toContainText('repo of the project');
      await editor.getByTestId('gitops-repo').selectOption('deploy');
      await editor.getByTestId('gitops-path').fill('apps/api');
      await editor.getByTestId('gitops-edit-service').fill('api');
      await editor.getByTestId('gitops-argo').check();
      await editor.getByTestId('gitops-argo-url').fill('https://argocd.example.com');
      await editor.getByTestId('gitops-argo-app').fill('api');
      await editor.getByTestId('gitops-argo-set').fill('argo');
      await expect(editor).toContainText('ARGOCD_AUTH_TOKEN');
      await editor.getByTestId('gitops-save').click();
      await expect(editor).toBeHidden();

      const row = section.locator('[data-testid="env"][data-env="prod-gitops"]');
      await expect(row.getByTestId('env-deployer')).toHaveAttribute('data-deployer', 'gitops');
      await expect(row.getByTestId('env-gitops-summary')).toHaveText('gitops → deploy@main /apps/api');
      await expect(row.getByTestId('env-targets')).toHaveCount(0);
      const envs = await api<{ id: string; name: string; deployer: string; gitops?: { edits: { service: string; file?: string }[] } }[]>(
        page,
        'GET',
        `/api/projects/${proj.id}/environments`,
      );
      const created = envs.find((e) => e.name === 'prod-gitops');
      expect(created?.deployer).toBe('gitops');
      expect(created?.gitops?.edits).toEqual([{ rule: 'kustomize', service: 'api', file: 'kustomization.yaml' }]);
      await shot(page, 'gitops-settings-1440.png');
      await page.keyboard.press('Escape');

      await fakeGitOpsDeploy(page, proj.id, created?.id ?? '');
      await page.goto(`${env.baseURL}/ship`);
      const ship = page.locator(`[data-testid="ship-project"][data-project="${name}"]`);
      await expect(ship.locator('[data-env="prod-gitops"]').getByTestId('env-gitops')).toContainText('gitops → deploy@main');
      const deploy = ship.getByTestId('gitops-deploy');
      await expect(deploy.getByTestId('gitops-argo-sync')).toHaveText('Argo Synced');
      await expect(deploy.getByTestId('gitops-argo-health')).toHaveText('Healthy');
      await expect(deploy.getByTestId('gitops-commit').locator('a')).toHaveAttribute(
        'href',
        `https://github.com/acme/deploy/commit/${COMMIT}`,
      );
      await shot(page, 'gitops-ship-1440.png');
    } finally {
      await api(page, 'DELETE', `/api/projects/${proj.id}`);
    }
  });

  test('the phone’s Ship shows a gitops environment and its deploy, in one column', async ({ page, isMobile }) => {
    test.skip(!isMobile, 'the desktop test above makes it in Settings');
    const env = loadEnv();
    await login(page, env, '/inbox');
    const name = `Gitops phone ${Date.now()}`;
    const proj = await setUpProject(page, name);
    try {
      const created = await api<{ id: string }>(page, 'POST', `/api/projects/${proj.id}/environments`, {
        name: 'prod-gitops',
        kind: 'staging',
        deployer: 'gitops',
        gitops: { repo: 'deploy', branch: 'main', edits: [{ rule: 'yaml', service: 'api', file: 'values.yaml', key: 'image.tag' }] },
      });
      await fakeGitOpsDeploy(page, proj.id, created.id);
      await page.goto(`${env.baseURL}/inbox/ship`);
      const ship = page.locator(`[data-testid="ship-project"][data-project="${name}"]`);
      await expect(ship.getByTestId('env-gitops')).toContainText('gitops → deploy@main', { timeout: 20_000 });
      await expect(ship.getByTestId('gitops-deploy').getByTestId('gitops-argo-health')).toHaveText('Healthy');
      await expectNoHorizontalOverflow(page, `[data-testid="ship-project"][data-project="${name}"]`);
      await shot(page, 'gitops-ship-390.png');
    } finally {
      await api(page, 'DELETE', `/api/projects/${proj.id}`);
    }
  });
});
