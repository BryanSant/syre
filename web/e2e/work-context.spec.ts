import { ChildProcess, execFileSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { expect, Locator, Page, Request, test } from '@playwright/test';
import { E2E_STATE_FILE, createJoinCode, spawnJoin, waitFor } from './global-setup';

/**
 * The New session work context (docs/design/work-context.md; SYR-K4JBS, SYR-AMPHF,
 * SYR-177GB): each entry point prefills what it knows and the dialog skips those steps
 * (they collapse into the summary line), the branch defaults to `<type>/<issue-ref>`,
 * New task creates an issue that lands in Running, a Terminal is a one-click shell on its
 * machine (SYR-82KQ8: the dialog only starts agent chats), and a repo with no checkout on
 * the chosen machine blocks Start and names the machines that have one.
 *
 * Besides the suite's e2e-box, the spec joins a second mock machine (wc-box) whose
 * checkout root holds a real git checkout of the project's repo, so checkout locality,
 * "checkout here" and the no-checkout case are real facts reported by syred.
 */

interface E2EEnv {
  baseURL: string;
  adminToken: string;
  workerId: string;
  workerName: string;
  workerSid: string;
  workdir: string;
  syredBin: string;
  repoRoot: string;
  tmpDir: string;
}

interface Fixture {
  stamp: string;
  project: { id: string; name: string };
  repo: { id: string; name: string };
  otherRepo: { id: string; name: string };
  feature: Issue;
  bug: Issue;
  chore: Issue;
  box: { id: string; sid: string; name: string };
}

interface Issue {
  id: string;
  sid: string;
  title: string;
  /** The hub's slug of the title (1-4 words). */
  slug: string;
}

/** An issue as people see it: its ID uppercase, then its slug (`I7QK3M-auth-retry`). */
function ref(t: Issue): string {
  return `${t.sid.toUpperCase()}-${t.slug}`;
}

function loadEnv(): E2EEnv {
  return JSON.parse(fs.readFileSync(E2E_STATE_FILE, 'utf8')) as E2EEnv;
}

/** The hub API as the admin (Node side, no page needed). */
async function hub<T>(env: E2EEnv, method: string, p: string, body?: unknown): Promise<T> {
  const res = await fetch(`${env.baseURL}${p}`, {
    method,
    headers: { Authorization: `Bearer ${env.adminToken}`, 'Content-Type': 'application/json', 'X-Syre-Request': '1' },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  if (!res.ok) throw new Error(`${method} ${p}: ${res.status} ${await res.text()}`);
  const text = await res.text();
  return (text ? JSON.parse(text) : {}) as T;
}

async function signIn(page: Page, env: E2EEnv, at = '/'): Promise<void> {
  await page.goto(`${env.baseURL}${at}`);
  await page.getByRole('button', { name: 'Use recovery key' }).click();
  await page.locator('#token').fill(env.adminToken);
  await page.getByRole('button', { name: 'Sign In' }).click();
  await expect(page.locator('#token')).toBeHidden();
}

/** Lower-case words joined by '-', at most 4 words / 24 characters (work-context-logic slugify). */
function slug(text: string, maxWords = 4, maxLen = 24): string {
  const words = text
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, ' ')
    .trim()
    .split(/\s+/)
    .filter(Boolean);
  let out = '';
  for (const w of words.slice(0, maxWords)) {
    const next = out ? `${out}-${w}` : w;
    if (next.length > maxLen) {
      if (!out) out = w.slice(0, maxLen);
      break;
    }
    out = next;
  }
  return out;
}

/** The issue panel in the Work view's review column. */
function issuePanel(page: Page): Locator {
  return page.locator('aside[aria-label="Review"]').getByTestId('issue-panel');
}

function dialog(page: Page): Locator {
  return page.getByRole('dialog', { name: 'New session' });
}

/**
 * Opens the palette and runs an action by its exact label. ⌘K is only heard once the
 * signed-in shell is up (the hotkey is registered with it, after the auth check), so
 * after a page load the key waits for the shell's palette button.
 */
async function palette(page: Page, label: string): Promise<void> {
  await expect(page.getByTestId('open-palette')).toBeVisible();
  await page.keyboard.press('ControlOrMeta+k');
  const pal = page.getByRole('dialog', { name: 'Search and commands' });
  await pal.getByRole('combobox').fill(label.replace('…', ''));
  const option = pal.getByRole('option', { name: new RegExp(`^${label.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')}`) }).first();
  await expect(option).toBeVisible();
  await option.click();
}

/**
 * Picks the dialog's machine in its Where row. Tests that read what a machine has (its
 * checkouts, its name in a hint) pick it themselves: the session defaults follow the last
 * machine a chat started on, which other tests change.
 */
async function pickMachine(page: Page, sid: string): Promise<void> {
  await dialog(page).getByTestId('context-machine').click();
  await page.getByTestId(`pick-machine-${sid}`).click();
}

async function closeDialog(page: Page): Promise<void> {
  await dialog(page).getByRole('button', { name: 'Close dialog' }).click();
  await expect(dialog(page)).toHaveCount(0);
}

/** Records every POST to path (/api/tasks: terminals; /api/chats: New session) the page sends. */
function recordSessions(page: Page, path = '/api/tasks'): Request[] {
  const seen: Request[] = [];
  page.on('request', (r) => {
    if (r.method() === 'POST' && new URL(r.url()).pathname === path) seen.push(r);
  });
  return seen;
}

test.describe('Work context (desktop)', () => {
  test.skip(({ isMobile }) => isMobile, 'desktop New session dialog');
  test.describe.configure({ mode: 'serial' });

  const procs: ChildProcess[] = [];
  const started: string[] = [];
  const chats: string[] = [];
  let fx: Fixture;

  test.beforeAll(async () => {
    const env = loadEnv();
    const stamp = Date.now().toString(36);

    // A project with two repos: app has a checkout on wc-box only, lib nowhere.
    const project = await hub<{ id: string; name: string }>(env, 'POST', '/api/projects', { name: `Ctx ${stamp}` });
    const appRemote = `https://example.invalid/ctx-${stamp}/app.git`;
    const repo = await hub<{ id: string; name: string }>(env, 'POST', `/api/projects/${project.id}/repos`, {
      name: `app-${stamp}`,
      remote_url: appRemote,
      default_branch: 'main',
    });
    const otherRepo = await hub<{ id: string; name: string }>(env, 'POST', `/api/projects/${project.id}/repos`, {
      name: `lib-${stamp}`,
      remote_url: `https://example.invalid/ctx-${stamp}/lib.git`,
      default_branch: 'main',
    });

    // Issues in backlog, each bound to app: nothing picks them up on its own.
    const issue = async (kind: string, title: string): Promise<Issue> => {
      const t = await hub<Issue>(env, 'POST', '/api/issues', { project_id: project.id, kind, title, status: 'backlog' });
      await hub(env, 'PUT', `/api/issues/${t.id}/repos/${repo.id}`, {});
      return t;
    };
    const feature = await issue('feature', `Speed up the board load ${stamp}`);
    const bug = await issue('bug', `Fix the flaky proctree test ${stamp}`);
    const chore = await issue('chore', `Bump the lint rules ${stamp}`);

    // wc-box: a second mock machine with a git checkout of app in its checkout root
    // (outside e2e-box's roots), reported in its facts at startup.
    const root = path.join(env.tmpDir, `wc-root-${stamp}`);
    const checkout = path.join(root, 'app');
    fs.mkdirSync(checkout, { recursive: true });
    const git = (...args: string[]) => execFileSync('git', args, { cwd: checkout, stdio: 'ignore' });
    git('init', '-q', '-b', 'main');
    git('-c', 'user.email=e2e@example.invalid', '-c', 'user.name=e2e', 'commit', '-q', '--allow-empty', '-m', 'init');
    git('remote', 'add', 'origin', appRemote);

    const login = await fetch(`${env.baseURL}/api/auth/login`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ token: env.adminToken }),
    });
    const cookie = (login.headers.get('set-cookie') || '').split(';')[0];
    const code = await createJoinCode(env.baseURL, cookie);
    const name = `wc-box-${stamp}`;
    procs.push(
      spawnJoin(env.syredBin, env.repoRoot, env.baseURL, code, path.join(env.tmpDir, `wc-state-${stamp}`), [
        '--name',
        name,
        '--enable-mock-driver',
        '--allowed-roots',
        root,
        '--checkout-roots',
        root,
      ]),
    );
    let box = { id: '', sid: '', name };
    await waitFor(
      async () => {
        const f = await hub<{ workers?: Array<{ id: string; sid: string; name: string; status: string; facts?: { checkouts?: Array<{ remote_url: string }> } }> }>(
          env,
          'GET',
          '/api/fleet',
        );
        const w = f.workers?.find((x) => x.name === name && x.status === 'online');
        if (!w || !(w.facts?.checkouts ?? []).some((c) => c.remote_url.includes(`ctx-${stamp}/app`))) return false;
        box = { id: w.id, sid: w.sid, name };
        return true;
      },
      20_000,
      `${name} online with its checkout`,
    );

    fx = { stamp, project, repo, otherRepo, feature, bug, chore, box };
  });

  test.afterAll(async () => {
    const env = loadEnv();
    for (const id of started) await hub(env, 'POST', `/api/tasks/${id}/cancel`, {}).catch(() => undefined);
    for (const id of chats) await hub(env, 'DELETE', `/api/chats/${id}`).catch(() => undefined);
    for (const p of procs.splice(0)) p.kill('SIGTERM');
    // wc-box must be gone before later tests (the phone ones) open the dialog: a machine
    // left online is one the session defaults can pick. Removal is checked on the fleet
    // list, not taken from the DELETE's answer, and a failure here is reported.
    if (fx?.box.sid) {
      await waitFor(
        async () => {
          await hub(env, 'DELETE', `/api/workers/${fx.box.sid}`).catch(() => undefined);
          const f = await hub<{ workers?: Array<{ id: string }> }>(env, 'GET', '/api/fleet');
          return !(f.workers ?? []).some((w) => w.id === fx.box.id);
        },
        10_000,
        `${fx.box.name} removed`,
      );
    }
  });

  test('issue panel Work on it: project, issue and repo collapse into the summary; branch is feat/<issue-ref>', async ({ page }) => {
    const env = loadEnv();
    await signIn(page, env, `/plan/${fx.feature.sid}`);
    const panel = issuePanel(page);
    await expect(panel).toHaveAttribute('data-issue', fx.feature.sid);
    await expect(panel.getByTestId('issue-repos')).toContainText(fx.repo.name);
    await panel.getByTestId('issue-work-on-it').click();

    const d = dialog(page);
    await expect(d).toBeVisible();
    await expect(d.getByTestId('dispatch-composer')).toBeVisible();
    await expect(d.getByTestId('wc-summary-project')).toHaveText(fx.project.name);
    await expect(d.getByTestId('wc-summary-work')).toHaveText(`${ref(fx.feature)} ${fx.feature.title}`);
    await expect(d.getByTestId('wc-summary-repo')).toHaveText(fx.repo.name);
    await expect(d.getByTestId('wc-project-row')).toHaveCount(0);
    await expect(d.getByTestId('wc-work-row')).toHaveCount(0);
    await expect(d.getByTestId('wc-repo-row')).toHaveCount(0);
    await expect(d.getByTestId('wc-branch')).toHaveValue(`feat/${fx.feature.sid}-${fx.feature.slug}`);
    // Checkout locality: the machine with the checkout is picked, and says so.
    await expect(d.getByTestId('context-machine')).toContainText(fx.box.name);
    await expect(d.getByTestId('wc-where-hint')).toContainText('checkout here');
    await expect(d.getByTestId('dispatch-submit')).toBeEnabled();
    await closeDialog(page);
  });

  test("a project's branch template names the suggested branch (SYR-3XZER)", async ({ page }) => {
    const env = loadEnv();
    await hub(env, 'PATCH', `/api/projects/${fx.project.id}`, { branch_template: '{project}/{ref}' });
    try {
      await signIn(page, env, `/plan/${fx.feature.sid}`);
      await issuePanel(page).getByTestId('issue-work-on-it').click();
      const d = dialog(page);
      await expect(d).toBeVisible();
      await expect(d.getByTestId('wc-branch')).toHaveValue(`${slug(fx.project.name)}/${fx.feature.sid}`);
      await closeDialog(page);
    } finally {
      await hub(env, 'PATCH', `/api/projects/${fx.project.id}`, { branch_template: '' });
    }
  });

  test('palette New agent chat… on an issue prefills it; the branch type follows the issue kind', async ({ page }) => {
    const env = loadEnv();
    await signIn(page, env, `/plan/${fx.bug.sid}`);
    await expect(issuePanel(page)).toHaveAttribute('data-issue', fx.bug.sid);
    await palette(page, 'New agent chat…');

    const d = dialog(page);
    await expect(d.getByTestId('wc-summary-project')).toHaveText(fx.project.name);
    await expect(d.getByTestId('wc-summary-work')).toHaveText(`${ref(fx.bug)} ${fx.bug.title}`);
    // The palette passes the issue; its single repo binding answers the repo step.
    await expect(d.getByTestId('wc-summary-repo')).toHaveText(fx.repo.name);
    await expect(d.getByTestId('wc-work-row')).toHaveCount(0);
    await expect(d.getByTestId('wc-branch')).toHaveValue(`bug/${fx.bug.sid}-${fx.bug.slug}`);

    // Changing the work item from the summary line: a chore gets chore/.
    await d.getByTestId('wc-summary-work').click();
    await d.getByRole('button', { name: 'Change work item' }).click();
    await d.getByTestId('wc-work').fill(fx.chore.sid);
    await d.getByTestId(`wc-work-${fx.chore.sid}`).click();
    await expect(d.getByTestId('wc-work-picked')).toContainText(fx.chore.title);
    await expect(d.getByTestId('wc-branch')).toHaveValue(`chore/${fx.chore.sid}-${fx.chore.slug}`);
    // No Syre checkout (work in your own): the branch field turns off.
    await d.getByTestId('wc-no-checkout').check();
    await expect(d.getByTestId('wc-branch')).toBeDisabled();
    await closeDialog(page);
  });

  test('Projects Chat here: project and repo are known, the work item is asked; no branch until there is one', async ({ page }) => {
    const env = loadEnv();
    await signIn(page, env, '/plan');
    await page.getByTestId('open-projects').click();
    await page.getByRole('button', { name: `Start a chat in ${fx.repo.name}` }).click();

    const d = dialog(page);
    await expect(d).toBeVisible();
    await expect(d.getByTestId('wc-summary-project')).toHaveText(fx.project.name);
    await expect(d.getByTestId('wc-summary-repo')).toHaveText(fx.repo.name);
    await expect(d.getByTestId('wc-summary-work')).toHaveCount(0);
    await expect(d.getByTestId('wc-project-row')).toHaveCount(0);
    await expect(d.getByTestId('wc-work-row')).toBeVisible();
    await expect(d.getByTestId('wc-repo-row')).toHaveCount(0);
    await expect(d.getByTestId('wc-branch')).toHaveValue('');
    await expect(d.getByTestId('context-machine')).toContainText(fx.box.name);
    await expect(d.getByTestId('wc-where-hint')).toContainText('checkout here');

    // Picking an issue by ref fills in its branch.
    await d.getByTestId('wc-work').fill(fx.feature.sid);
    await d.getByTestId('wc-work').press('Enter');
    await expect(d.getByTestId('wc-work-picked')).toContainText(fx.feature.title);
    await expect(d.getByTestId('wc-branch')).toHaveValue(`feat/${fx.feature.sid}-${fx.feature.slug}`);
    await closeDialog(page);
  });

  test('machine detail: Terminal opens a home shell on that machine at once, no dialog', async ({ page }) => {
    const env = loadEnv();
    const posts = recordSessions(page);
    await signIn(page, env, '/fleet');
    await page.getByTestId(`machine-details-${env.workerSid}`).click();
    const details = page.locator('[data-testid="machine-detail-modal"]');
    const resp = page.waitForResponse((r) => r.request().method() === 'POST' && new URL(r.url()).pathname === '/api/tasks');
    await details.getByTestId('machine-terminal').click();
    const res = await resp;
    expect(res.status(), await res.text()).toBe(201);
    const { task_id } = (await res.json()) as { task_id: string };
    started.push(task_id);
    expect(posts).toHaveLength(1);
    const sent = posts[0].postDataJSON() as Record<string, unknown>;
    expect(sent).toMatchObject({
      session_kind: 'terminal',
      agent: 'shell',
      repo_path: '~',
      use_checkout: false,
      worker_selector: { worker_id: env.workerId },
    });
    expect(sent['project_id']).toBeUndefined();
    // The shell itself is refused on the e2e machine, which allows only its workspace (the
    // chat's Terminal below opens one there); the hub took it for that machine.
    const task = await hub<{ worker_id: string; agent: string }>(env, 'GET', `/api/tasks/${task_id}`);
    expect(task).toMatchObject({ worker_id: env.workerId, agent: 'shell' });
    await expect(dialog(page)).toHaveCount(0);
  });

  test('machine detail: New Chat opens the dialog on that machine, nothing else known; a repo with no checkout there blocks Start', async ({ page }) => {
    const env = loadEnv();
    await signIn(page, env, '/fleet');
    await page.getByTestId(`machine-details-${env.workerSid}`).click();
    const details = page.locator('[data-testid="machine-detail-modal"]');
    await details.getByRole('button', { name: 'New Chat' }).click();

    const d = dialog(page);
    await expect(d).toBeVisible();
    await expect(d.getByTestId('dispatch-composer')).toBeVisible();
    // The machine is all it knows: nothing on the summary line, the project is asked.
    await expect(d.getByTestId('wc-summary')).toHaveCount(0);
    await expect(d.getByTestId('wc-project-row')).toBeVisible();
    await expect(d.getByTestId('context-machine')).toContainText(env.workerName);

    await d.getByTestId('wc-project').selectOption(fx.project.id);
    await expect(d.getByTestId('wc-work-row')).toBeVisible();
    await d.getByTestId(`wc-repo-${fx.repo.name}`).click();
    // e2e-box has no checkout of app; wc-box does, and the dialog says so.
    await expect(d.getByTestId('wc-where-hint')).toHaveText(
      `No checkout of ${fx.repo.name} on ${env.workerName}. ${fx.box.name} has one; pick it, or type its folder.`,
    );
    await expect(d.getByTestId('dispatch-submit')).toBeDisabled();
    // A repo no machine has a checkout of: no machine to name.
    await d.getByTestId(`wc-repo-${fx.repo.name}`).click();
    await d.getByTestId(`wc-repo-${fx.otherRepo.name}`).click();
    await expect(d.getByTestId('wc-where-hint')).toHaveText(
      `No checkout of ${fx.otherRepo.name} on ${env.workerName}. Type its folder, or pick a machine that has one.`,
    );
    await expect(d.getByTestId('dispatch-submit')).toBeDisabled();
    // Back to app, on the machine that has it: Start is allowed.
    await d.getByTestId(`wc-repo-${fx.otherRepo.name}`).click();
    await d.getByTestId(`wc-repo-${fx.repo.name}`).click();
    await pickMachine(page, fx.box.sid);
    await expect(d.getByTestId('wc-where-hint')).toContainText('checkout here');
    await expect(d.getByTestId('dispatch-submit')).toBeEnabled();
    await closeDialog(page);
  });

  test('Work New task: creates an issue in Running with its repo binding and the branch from the dialog', async ({ page }) => {
    const env = loadEnv();
    // New session starts an agent chat (POST /api/chats); New task makes its issue.
    const posts = recordSessions(page, '/api/chats');
    // The board passes the open issue's project.
    await signIn(page, env, `/plan/${fx.feature.sid}`);
    await expect(issuePanel(page)).toHaveAttribute('data-issue', fx.feature.sid);
    await page.getByTestId('new-task').click();

    const d = dialog(page);
    await expect(d.getByTestId('wc-summary-project')).toHaveText(fx.project.name);
    await expect(d.getByTestId('wc-work-row')).toBeVisible();
    const title = `Tidy the hub logs ${fx.stamp}`;
    await d.getByTestId('wc-work').fill(title);
    await d.getByTestId('wc-new-task').click();
    await expect(d.getByTestId('wc-work-picked')).toContainText('New task:');
    await expect(d.getByTestId('wc-work-picked')).toContainText(title);
    await d.getByTestId(`wc-repo-${fx.repo.name}`).click();
    // A new task's branch is a slug of its line.
    await expect(d.getByTestId('wc-branch')).toHaveValue(slug(title, 6, 40));
    const branch = `chore/hub-logs-${fx.stamp}`;
    await d.getByTestId('wc-branch').fill(branch);
    await expect(d.getByTestId('context-machine')).toContainText(fx.box.name);

    // A mock agent, so the session really starts on wc-box.
    await d.getByTestId('account-chip').click();
    await page.getByRole('menu', { name: 'Agent account' }).locator('[data-account="mock"]').click();
    const resp = page.waitForResponse((r) => r.request().method() === 'POST' && new URL(r.url()).pathname === '/api/chats');
    await d.getByTestId('dispatch-submit').click();
    const res = await resp;
    expect(res.status(), await res.text()).toBe(201);
    const sent = posts.at(-1)!.postDataJSON() as Record<string, unknown>;
    expect(sent['new_task']).toEqual({ title, repo_ids: [fx.repo.id] });
    expect(sent).toMatchObject({ project_id: fx.project.id, repo_id: fx.repo.id, branch, use_checkout: true, agent: 'mock' });
    const body = (await res.json()) as { id: string; sid: string; issue_id?: string; task_id?: string; worker_id?: string };
    chats.push(body.id);
    expect(body.worker_id).toBe(fx.box.id);
    await expect(d).toHaveCount(0);

    // The issue exists, bound to app with the dialog's branch, and is running.
    expect(body.issue_id).toBeTruthy();
    const tk = await hub<{ issue: { sid: string; title: string; status: string; kind: string }; repo_bindings: Array<{ repo_id: string; target_branch?: string }> }>(
      env,
      'GET',
      `/api/issues/${body.issue_id}`,
    );
    expect(tk.issue.title).toBe(title);
    expect(tk.issue.kind).toBe('chore');
    expect(tk.repo_bindings).toEqual([expect.objectContaining({ repo_id: fx.repo.id, target_branch: branch })]);

    await page.goto(`${env.baseURL}/plan`);
    const card = page.getByTestId('work-board').locator(`[data-card="${tk.issue.sid}"]`);
    await expect(card).toContainText(title);
    await expect.poll(() => card.evaluate((el) => el.closest('[data-cell]')?.getAttribute('data-cell') ?? '')).toBe('running');
    await card.click();
    const panel = issuePanel(page);
    await expect(panel).toHaveAttribute('data-issue', tk.issue.sid);
    await expect(panel.getByTestId('issue-repos')).toContainText(fx.repo.name);

    // The chat is one session on the issue for as long as it is open: the agent's reply
    // leaves the card in Running, waiting for you, and the chat's End session settles it
    // (back to the backlog: the turn changed nothing).
    expect(body.task_id).toBeTruthy();
    const session = async () => (await hub<{ status: string }>(env, 'GET', `/api/tasks/${body.task_id}`)).status;
    expect(await session()).toBe('idle');
    await page.goto(`${env.baseURL}/work/${body.sid}`);
    const composer = page.locator('[data-testid="session-tab"]').getByTestId('composer-input');
    await composer.fill('Have a look around');
    await composer.press('Enter');
    // The agent replied (the turn ended) and the session waits for the user.
    await expect.poll(async () => (await hub<{ status: string }>(env, 'GET', `/api/chats/${body.id}`)).status, { timeout: 20_000 }).toBe('done');
    expect(await session()).toBe('idle');
    await page.goto(`${env.baseURL}/plan`);
    await expect(card).toContainText(title);
    await expect.poll(() => card.evaluate((el) => el.closest('[data-cell]')?.getAttribute('data-cell') ?? '')).toBe('running');
    await expect(card.getByTestId('card-waiting')).toHaveText('Waiting for you');
    expect((await hub<{ issue: { status: string } }>(env, 'GET', `/api/issues/${body.issue_id}`)).issue.status).toBe('running');

    // The issue panel lists the open session, with End session beside it.
    await card.click();
    await expect(panel.getByTestId('issue-sessions')).toContainText('Waiting for you');
    await expect(panel.getByTestId('issue-sessions').getByTestId('end-session')).toBeVisible();

    // End session in the chat: between turns it acts at once (no confirmation), the chat
    // and its transcript stay, and the transcript says where the issue went.
    const issueStatus = async () => (await hub<{ issue: { status: string } }>(env, 'GET', `/api/issues/${body.issue_id}`)).issue.status;
    await page.goto(`${env.baseURL}/work/${body.sid}`);
    const tab = page.locator('[data-testid="session-tab"]');
    const endSession = tab.getByTestId('end-session');
    await expect(endSession).toBeVisible();
    const stopped = page.waitForResponse((r) => r.request().method() === 'POST' && new URL(r.url()).pathname === `/api/chats/${body.id}/stop`);
    await endSession.click();
    const stopRes = await stopped;
    expect(stopRes.status(), await stopRes.text()).toBe(200);
    expect(stopRes.request().postDataJSON()).toEqual({ grace_s: 10 });
    await expect(page.getByRole('dialog', { name: 'End session?' })).toHaveCount(0);
    await expect.poll(issueStatus).toBe('backlog');
    expect(await session()).toBe('completed');
    await expect(tab.getByTestId('chat-notice').filter({ hasText: 'Session ended: issue moved to Backlog.' })).toBeVisible();
    await expect(endSession).toHaveCount(0);
    await expect(tab.getByText('Have a look around').first()).toBeVisible();
    await page.goto(`${env.baseURL}/plan`);
    await expect(page.getByTestId('work-board')).toBeVisible();
    await expect(card).toHaveCount(0); // the card left Running (the backlog column is hidden)

    // Another message starts a new session: the issue runs again and End session is back.
    await page.goto(`${env.baseURL}/work/${body.sid}`);
    await composer.fill('One more thing');
    await composer.press('Enter');
    await expect.poll(issueStatus, { timeout: 20_000 }).toBe('running');
    const next = (await hub<{ task_id?: string }>(env, 'GET', `/api/chats/${body.id}`)).task_id;
    expect(next).toBeTruthy();
    expect(next).not.toBe(body.task_id);
    await expect(endSession).toBeVisible();
    await page.goto(`${env.baseURL}/plan`);
    await expect.poll(() => card.evaluate((el) => el.closest('[data-cell]')?.getAttribute('data-cell') ?? '')).toBe('running');
  });

  test("a chat's Terminal opens a shell on its machine in the chat's folder at once", async ({ page }) => {
    const env = loadEnv();
    const chat = await hub<{ id: string; sid: string }>(env, 'POST', '/api/chats', {
      title: `Terminal from a chat ${fx.stamp}`,
      backend: 'agent',
      worker_id: env.workerId,
      agent: 'mock',
      cwd: env.workdir,
    });
    try {
      const posts = recordSessions(page);
      await signIn(page, env, `/work/${chat.sid}`);
      const resp = page.waitForResponse((r) => r.request().method() === 'POST' && new URL(r.url()).pathname === '/api/tasks');
      await page.getByTestId('session-open-terminal').click();
      const res = await resp;
      expect(res.status(), await res.text()).toBe(201);
      const { task_id } = (await res.json()) as { task_id: string };
      started.push(task_id);
      expect(posts).toHaveLength(1);
      expect(posts[0].postDataJSON()).toMatchObject({
        session_kind: 'terminal',
        agent: 'shell',
        repo_path: env.workdir,
        use_checkout: false,
        worker_selector: { worker_id: env.workerId },
      });
      const task = await hub<{ task_sid: string }>(env, 'GET', `/api/tasks/${task_id}`);
      await expect(page).toHaveURL(new RegExp(`/work/${task.task_sid}$`));
      await expect(dialog(page)).toHaveCount(0);
    } finally {
      await hub(env, 'DELETE', `/api/chats/${chat.id}`).catch(() => undefined);
    }
  });

  test("Work's + asks for a new chat; the palette's Open terminal on a machine is one click", async ({ page }) => {
    const env = loadEnv();
    const posts = recordSessions(page);
    await signIn(page, env, '/work');

    await page.getByTestId('work-new').click();
    const d = dialog(page);
    await expect(d.getByTestId('dispatch-composer')).toBeVisible();
    await closeDialog(page);
    expect(posts).toHaveLength(0);

    // The palette lists each online machine's terminal; picking one opens a shell there.
    const resp = page.waitForResponse((r) => r.request().method() === 'POST' && new URL(r.url()).pathname === '/api/tasks');
    await palette(page, `Open terminal on ${fx.box.name}`);
    const res = await resp;
    expect(res.status(), await res.text()).toBe(201);
    started.push(((await res.json()) as { task_id: string }).task_id);
    expect(posts[0].postDataJSON()).toMatchObject({ session_kind: 'terminal', repo_path: '~', worker_selector: { worker_id: fx.box.id } });
    await expect(d).toHaveCount(0);
  });
});

test.describe('Work context (phone)', () => {
  test.skip(({ isMobile }) => !isMobile, 'phone width');

  test('issue Work on it prefills the dialog; with no checkout on the machine Start stays off', async ({ page }) => {
    const env = loadEnv();
    const stamp = Date.now().toString(36);
    const project = await hub<{ id: string; name: string }>(env, 'POST', '/api/projects', { name: `Phone ${stamp}` });
    const repo = await hub<{ id: string; name: string }>(env, 'POST', `/api/projects/${project.id}/repos`, {
      name: `pocket-${stamp}`,
      remote_url: `https://example.invalid/phone-${stamp}/pocket.git`,
      default_branch: 'main',
    });
    const t = await hub<Issue>(env, 'POST', '/api/issues', { project_id: project.id, kind: 'bug', title: `Fix the phone sheet ${stamp}`, status: 'backlog' });
    await hub(env, 'PUT', `/api/issues/${t.id}/repos/${repo.id}`, {});

    await signIn(page, env, `/plan/${t.sid}`);
    const panel = page.getByRole('dialog', { name: 'Issue' }).getByTestId('issue-panel');
    await expect(panel).toHaveAttribute('data-issue', t.sid);
    await expect(panel.getByTestId('issue-repos')).toContainText(repo.name);
    await panel.getByTestId('issue-work-on-it').click();

    const d = dialog(page);
    await expect(d).toBeVisible();
    await expect(d.getByTestId('wc-summary-project')).toHaveText(project.name);
    await expect(d.getByTestId('wc-summary-work')).toHaveText(`${ref(t)} ${t.title}`);
    await expect(d.getByTestId('wc-project-row')).toHaveCount(0);
    await expect(d.getByTestId('wc-work-row')).toHaveCount(0);
    await expect(d.getByTestId('wc-branch')).toHaveValue(`bug/${t.sid}-${t.slug}`);
    // No machine has a checkout of the repo: the repo step opens for a folder, and Start is off.
    await expect(d.getByTestId('wc-repo-row')).toBeVisible();
    await pickMachine(page, env.workerSid);
    await expect(d.getByTestId('wc-where-hint')).toHaveText(
      `No checkout of ${repo.name} on ${env.workerName}. Type its folder, or pick a machine that has one.`,
    );
    await expect(d.getByTestId('dispatch-submit')).toBeDisabled();
    // Taller than the phone, the dialog scrolls: its title and close button and its Start
    // button can all be reached (the panel used to be centered and cut off at both ends).
    await d.getByRole('button', { name: 'Close dialog' }).scrollIntoViewIfNeeded();
    await expect(d.getByRole('heading', { name: 'New session' })).toBeInViewport();
    await d.getByTestId('dispatch-submit').scrollIntoViewIfNeeded();
    await expect(d.getByTestId('dispatch-submit')).toBeInViewport();
    // The dialog fits the phone: no sideways scroll.
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true);
    await closeDialog(page);
  });
});
