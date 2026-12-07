import { execFileSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { expect, type Page } from '@playwright/test';
import { E2E_STATE_FILE } from './global-setup';

/**
 * Shared setup of the code-review specs (turn snapshots, review, blame, machine switch):
 * an issue of a project with Autopilot playing, worked by the mock agent on the suite's
 * machine in a Syre checkout (every turn snapshotted to the hub's shadow repo).
 */

export interface E2EEnv {
  baseURL: string;
  adminToken: string;
  workerName: string;
  workerId: string;
  workerSid: string;
  workdir: string;
  reposDir: string;
  syredBin: string;
  repoRoot: string;
  tmpDir: string;
}

export function loadEnv(): E2EEnv {
  return JSON.parse(fs.readFileSync(E2E_STATE_FILE, 'utf8')) as E2EEnv;
}

export async function signIn(page: Page, env: E2EEnv, to = '/work'): Promise<void> {
  await page.goto(`${env.baseURL}${to}`);
  await page.getByRole('button', { name: 'Use recovery key' }).click();
  await page.locator('#token').fill(env.adminToken);
  await page.getByRole('button', { name: 'Sign In' }).click();
  await expect(page.locator('#token')).toBeHidden();
}

export async function api<T>(page: Page, method: string, urlPath: string, body?: unknown): Promise<T> {
  return page.evaluate(
    async ({ method, urlPath, body }) => {
      const res = await fetch(urlPath, {
        method,
        credentials: 'same-origin',
        headers: { 'Content-Type': 'application/json', 'X-Syre-Request': '1' },
        body: body !== undefined ? JSON.stringify(body) : undefined,
      });
      if (!res.ok) throw new Error(`${method} ${urlPath}: ${res.status} ${await res.text()}`);
      return res.status === 204 ? null : res.json();
    },
    { method, urlPath, body },
  ) as Promise<T>;
}

/** A bare origin with one commit on main (README.md), in the specs' repos dir. */
export function makeOrigin(env: E2EEnv, prefix: string): string {
  const base = fs.mkdtempSync(path.join(env.reposDir, `${prefix}-`));
  const origin = path.join(base, 'origin.git');
  const seed = path.join(base, 'seed');
  const git = (cwd: string, ...args: string[]) => execFileSync('git', args, { cwd, stdio: 'ignore' });
  fs.mkdirSync(origin);
  git(origin, 'init', '-q', '--bare', '-b', 'main');
  git(base, 'clone', '-q', origin, seed);
  fs.writeFileSync(path.join(seed, 'README.md'), 'api\n');
  git(seed, 'add', '-A');
  git(seed, '-c', 'user.email=e2e@example.invalid', '-c', 'user.name=e2e', 'commit', '-q', '-m', 'init');
  git(seed, 'push', '-q', 'origin', 'HEAD:main');
  return origin;
}

export interface IssueRun {
  project: { id: string; sid: string };
  repo: { id: string; sid?: string };
  issue: { id: string; sid: string };
  /** The issue run's task (its review's {task}). */
  task: { id: string; sid: string };
  /** The issue's chat that did the work. */
  chat: { id: string; sid: string };
  origin: string;
}

interface FleetTask {
  id: string;
  sid: string;
  issue_id?: string;
}

/**
 * Runs an issue to review: the mock agent follows the body's and the acceptance items'
 * `mock_write <file> <text>` lines in one turn. Returns once the turn is in the hub's
 * shadow repo (the review has a head).
 */
export async function runIssue(
  page: Page,
  env: E2EEnv,
  opts: { name: string; body: string; acceptance?: string[]; delivery?: 'direct' },
): Promise<IssueRun> {
  const stamp = `${opts.name}-${Date.now().toString(36)}`;
  const origin = makeOrigin(env, opts.name);
  const project = await api<{ id: string; sid: string }>(page, 'POST', '/api/projects', { name: `E2E ${stamp}` });
  const repo = await api<{ id: string; sid?: string }>(page, 'POST', `/api/projects/${project.id}/repos`, {
    name: 'api',
    remote_url: origin,
    default_branch: 'main',
    delivery_mode: opts.delivery ?? 'direct',
    merge_style: 'squash',
  });
  const issue = await api<{ id: string; sid: string }>(page, 'POST', '/api/issues', {
    project_id: project.id,
    kind: 'feature',
    title: `Write notes ${stamp}`,
    body: opts.body,
    acceptance: (opts.acceptance ?? []).map((text) => ({ text, done: false })),
    status: 'ready',
    hints: { agent: 'mock', machine: env.workerName },
  });
  await api(page, 'PUT', `/api/issues/${issue.id}/repos/${repo.id}`, {});
  await api(page, 'POST', `/api/projects/${project.id}/autopilot`, { play: true });

  await expect
    .poll(async () => (await api<{ issue: { status: string } }>(page, 'GET', `/api/issues/${issue.id}`)).issue.status, {
      timeout: 90_000,
      message: 'the issue reaches review',
    })
    .toBe('review');
  await api(page, 'POST', `/api/projects/${project.id}/autopilot`, { play: false }).catch(() => undefined);

  let task: FleetTask | undefined;
  await expect
    .poll(
      async () => {
        const f = await api<{ tasks?: FleetTask[] }>(page, 'GET', '/api/fleet');
        task = (f.tasks ?? []).find((t) => t.issue_id === issue.id);
        return !!task;
      },
      { timeout: 20_000, message: 'the issue run’s task' },
    )
    .toBe(true);
  let chatId = '';
  await expect
    .poll(
      async () => {
        const v = await api<{ subject: { chat_id?: string }; heads: { commit: string }[] }>(page, 'GET', `/api/tasks/${task!.id}/review`);
        chatId = v.subject.chat_id ?? '';
        return !!chatId && v.heads.length > 0 && v.heads.every((h) => !!h.commit);
      },
      { timeout: 45_000, message: 'the turn in the hub’s shadow repo' },
    )
    .toBe(true);
  await expect
    .poll(
      async () => {
        const d = await api<{ repos: { files: unknown[] }[] }>(page, 'GET', `/api/tasks/${task!.id}/review/diff?scope=merge_base`);
        return d.repos.reduce((n, r) => n + r.files.length, 0);
      },
      { timeout: 30_000, message: 'the change’s files in the review' },
    )
    .toBeGreaterThan(0);
  const snaps = await api<{ chat_sid: string }>(page, 'GET', `/api/chats/${chatId}/snapshots`);
  return { project, repo, issue, task: { id: task!.id, sid: task!.sid }, chat: { id: chatId, sid: snaps.chat_sid }, origin };
}
