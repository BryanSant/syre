import { execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { expect, Page, test } from '@playwright/test';
import { E2E_STATE_FILE } from './global-setup';

/**
 * A repo's pipeline runs (docs/design/factory.md, "Pipeline runs"): Projects and repos →
 * Runs lists the repo's runs, a run started from the dialog appears at once and follows the
 * hub's updates to its end: a repo whose remote does not exist ends in error and says why;
 * a repo with a .syre/pipeline.toml runs its steps on the suite's machine, and the failing
 * step's output and the run's digest show; a passing run lists the artifact its release
 * step built, and its link downloads the blob. Set SYRE_SHOTS_DIR to save screenshots.
 */

/** A git repo whose pipeline passes a test step and fails a build step. */
function pipelineRepo(): string {
  return gitRepo([
    '[[step]]',
    'name = "test"',
    'run = "echo all tests pass"',
    '',
    '[[step]]',
    'name = "build"',
    'run = "echo \'--- FAIL: TestBuildArtifact (0.00s)\' && echo \'dist/api missing\' && exit 2"',
    'needs = ["test"]',
    '',
    '[[step]]',
    'name = "ship"',
    'run = "echo shipped"',
    'needs = ["build"]',
    'release = true',
    '',
  ]);
}

/** What the passing pipeline's release step writes to dist/api. */
const ARTIFACT_TEXT = 'api release binary';

/** A git repo whose pipeline passes and builds dist/api, which it declares an artifact. */
function artifactRepo(): string {
  return gitRepo([
    '[[step]]',
    'name = "build"',
    `run = "mkdir -p dist && echo ${ARTIFACT_TEXT} > dist/api"`,
    'release = true',
    'artifacts = ["dist/api"]',
    '',
  ]);
}

/** A git repo on main whose .syre/pipeline.toml is lines. */
function gitRepo(lines: string[]): string {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'syre-e2e-pipeline-'));
  const git = (...args: string[]) => execFileSync('git', ['-C', dir, ...args], { stdio: 'ignore' });
  git('init', '-q', '-b', 'main');
  git('config', 'user.email', 'e2e@example.com');
  git('config', 'user.name', 'E2E');
  fs.mkdirSync(path.join(dir, '.syre'));
  fs.writeFileSync(path.join(dir, '.syre', 'pipeline.toml'), lines.join('\n'));
  git('add', '-A');
  git('commit', '-q', '-m', 'pipeline');
  return dir;
}

interface E2EEnv {
  baseURL: string;
  adminToken: string;
}

function loadEnv(): E2EEnv {
  return JSON.parse(fs.readFileSync(E2E_STATE_FILE, 'utf8')) as E2EEnv;
}

async function shot(page: Page, name: string): Promise<void> {
  const dir = process.env['SYRE_SHOTS_DIR'];
  if (!dir) return;
  fs.mkdirSync(dir, { recursive: true });
  await page.screenshot({ path: path.join(dir, (process.env['SYRE_SHOT_PREFIX'] ?? '') + name) });
}

async function api<T>(page: Page, method: string, urlPath: string, body?: unknown): Promise<T> {
  return page.evaluate(
    async ({ method, urlPath, body }) => {
      const res = await fetch(urlPath, {
        method,
        credentials: 'same-origin',
        headers: { 'Content-Type': 'application/json', 'X-Syre-Request': '1' },
        body: body === undefined ? undefined : JSON.stringify(body),
      });
      if (!res.ok) throw new Error(`${method} ${urlPath}: ${res.status} ${await res.text()}`);
      return res.json();
    },
    { method, urlPath, body },
  );
}

async function login(page: Page, env: E2EEnv, at: string): Promise<void> {
  await page.goto(`${env.baseURL}${at}`);
  await page.getByRole('button', { name: 'Use recovery key' }).click();
  await page.locator('#token').fill(env.adminToken);
  await page.getByRole('button', { name: 'Sign In' }).click();
  await expect(page.locator('#token')).toBeHidden();
}

test.describe('Pipeline runs', () => {
  test.skip(({ isMobile }) => isMobile, 'Projects and repos is a desktop dialog');

  test("Projects and repos → Runs shows a repo's runs live and starts one", async ({ page }) => {
    const env = loadEnv();
    await login(page, env, '/plan');
    const proj = await api<{ id: string; sid: string }>(page, 'POST', '/api/projects', { name: `Pipelines ${Date.now()}` });
    try {
      const repo = await api<{ id: string; sid: string }>(page, 'POST', `/api/projects/${proj.id}/repos`, {
        name: 'api',
        remote_url: `https://example.invalid/acme/api-${Date.now()}.git`,
        default_branch: 'main',
      });
      await api(page, 'POST', `/api/projects/${proj.id}/repos/${repo.id}/pipeline-runs`, { sha: '4f2a9c1d7e3b5a6c' });

      await page.getByTestId('open-projects').click();
      await page.getByTestId(`repo-pipeline-runs-${repo.sid}`).click();
      const list = page.getByTestId('pipeline-runs-list');
      await expect(list.locator('[data-run]')).toHaveCount(1);
      await expect(list).toContainText('4f2a9c1d7e3b');

      await page.getByTestId('pipeline-run-at').fill('main');
      await page.getByTestId('pipeline-run-start').click();
      await expect(list.locator('[data-run]')).toHaveCount(2);
      // The new run is selected; the machine cannot clone the repo, so it ends in error
      // and the dialog shows why, live.
      await expect(page.getByTestId('pipeline-run-state')).toHaveText('error', { timeout: 30_000 });
      await expect(page.getByTestId('pipeline-run-error')).toBeVisible();
      await shot(page, 'pipeline-runs-1440.png');
    } finally {
      await api(page, 'DELETE', `/api/projects/${proj.id}`);
    }
  });

  test("a repo's pipeline runs its steps on a machine, and a failing step shows its output", async ({ page }) => {
    test.setTimeout(90_000);
    const env = loadEnv();
    await login(page, env, '/plan');
    const origin = pipelineRepo();
    const proj = await api<{ id: string; sid: string }>(page, 'POST', '/api/projects', { name: `Pipeline steps ${Date.now()}` });
    try {
      const repo = await api<{ id: string; sid: string }>(page, 'POST', `/api/projects/${proj.id}/repos`, {
        name: 'app',
        remote_url: origin,
        default_branch: 'main',
      });
      await page.getByTestId('open-projects').click();
      await page.getByTestId(`repo-pipeline-runs-${repo.sid}`).click();
      await expect(page.getByTestId('pipeline-runs-empty')).toBeVisible();
      await page.getByTestId('pipeline-run-start').click();

      await expect(page.getByTestId('pipeline-run-state')).toHaveText('failed', { timeout: 60_000 });
      const detail = page.getByTestId('pipeline-run-detail');
      await expect(detail.locator('li[data-step="test"]')).toContainText('passed');
      await expect(detail.locator('li[data-step="build"]')).toContainText('failed (exit 2)');
      await expect(detail.locator('li[data-step="ship"]')).toContainText('skipped');
      await expect(page.getByTestId('pipeline-run-digest')).toContainText('step build failed');

      await detail.locator('li[data-step="build"] button').click();
      await expect(page.getByTestId('pipeline-step-tail-1')).toContainText('dist/api missing');
      await shot(page, 'pipeline-run-failed-1440.png');
    } finally {
      await api(page, 'DELETE', `/api/projects/${proj.id}`);
      fs.rmSync(origin, { recursive: true, force: true });
    }
  });

  test("a passed run lists its artifact, and the link downloads the blob's bytes", async ({ page }) => {
    test.setTimeout(90_000);
    const env = loadEnv();
    await login(page, env, '/plan');
    const origin = artifactRepo();
    const proj = await api<{ id: string; sid: string }>(page, 'POST', '/api/projects', { name: `Pipeline artifacts ${Date.now()}` });
    try {
      const repo = await api<{ id: string; sid: string }>(page, 'POST', `/api/projects/${proj.id}/repos`, {
        name: 'api',
        remote_url: origin,
        default_branch: 'main',
      });
      await page.getByTestId('open-projects').click();
      await page.getByTestId(`repo-pipeline-runs-${repo.sid}`).click();
      await page.getByTestId('pipeline-run-start').click();

      await expect(page.getByTestId('pipeline-run-state')).toHaveText('passed', { timeout: 60_000 });
      await expect(page.getByTestId('pipeline-run-artifacts')).toContainText('sha256:');
      const link = page.getByTestId('pipeline-artifact-api');
      await expect(link).toBeVisible();
      await shot(page, 'pipeline-run-artifacts-1440.png');

      const [download] = await Promise.all([page.waitForEvent('download'), link.click()]);
      expect(download.suggestedFilename()).toBe('api');
      expect(fs.readFileSync(await download.path(), 'utf8').trim()).toBe(ARTIFACT_TEXT);
    } finally {
      await api(page, 'DELETE', `/api/projects/${proj.id}`);
      fs.rmSync(origin, { recursive: true, force: true });
    }
  });
});
