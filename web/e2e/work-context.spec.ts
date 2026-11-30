import { ChildProcess, execFileSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { expect, Locator, Page, Request, test } from '@playwright/test';
import { E2E_STATE_FILE, createJoinCode, spawnJoin, waitFor } from './global-setup';

/**
 * The New session work context (docs/design/work-context.md; SYR-K4JBS, SYR-AMPHF,
 * SYR-177GB): each entry point prefills what it knows and the dialog skips those steps
 * (they collapse into the summary line), the branch defaults to `<type>/<ticket-ref>`,
 * New task creates a ticket that lands in Running, Terminal stays a one-click home shell
 * (⌥-click and "Terminal in a project…" open the dialog), and a repo with no checkout on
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
  syredBin: string;
  repoRoot: string;
  tmpDir: string;
}

interface Fixture {
  stamp: string;
  project: { id: string; name: string };
  repo: { id: string; name: string };
  otherRepo: { id: string; name: string };
  feature: Ticket;
  bug: Ticket;
  chore: Ticket;
  box: { id: string; sid: string; name: string };
}

interface Ticket {
  id: string;
  sid: string;
  title: string;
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

/** The ticket panel in the Work view's review column. */
function ticketPanel(page: Page): Locator {
  return page.locator('aside[aria-label="Review"]').getByTestId('ticket-panel');
}

function dialog(page: Page): Locator {
  return page.getByRole('dialog', { name: 'New session' });
}

/**
 * Opens the palette and runs an action by its exact label. ⌘K is only heard once the
 * signed-in shell is up (the hotkey is registered with it, after the auth check), so
 * after a page load the key waits for the shell's palette button.
 */
async function palette(page: Page, label: string, opts: { alt?: boolean } = {}): Promise<void> {
  await expect(page.getByTestId('open-palette')).toBeVisible();
  await page.keyboard.press('ControlOrMeta+k');
  const pal = page.getByRole('dialog', { name: 'Search and commands' });
  await pal.getByRole('combobox').fill(label.replace('…', ''));
  const option = pal.getByRole('option', { name: new RegExp(`^${label.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')}`) }).first();
  await expect(option).toBeVisible();
  await option.click({ modifiers: opts.alt ? ['Alt'] : [] });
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

/** Records every POST /api/sessions the page sends. */
function recordSessions(page: Page): Request[] {
  const seen: Request[] = [];
  page.on('request', (r) => {
    if (r.method() === 'POST' && new URL(r.url()).pathname === '/api/sessions') seen.push(r);
  });
  return seen;
}

interface ChatRow {
  id: string;
  status?: string;
  backend?: string;
  fleet_tools?: boolean;
}

/**
 * Ends every session still open, so Live work shows its empty state with the Terminal
 * button: tasks are cancelled; agent chats still open on a machine (or busy) are deleted,
 * since a chat's engine stays open after its turn (an autopilot run leaves one). The
 * commander chat (fleet tools) is left alone.
 */
async function endLiveSessions(env: E2EEnv): Promise<void> {
  const done = ['completed', 'failed', 'canceled'];
  const busy = ['starting', 'working', 'needs_you', 'suspended'];
  let left: string[] = [];
  for (let i = 0; i < 50; i++) {
    const res = await hub<{ tasks: Array<{ task_id: string; status: string }> }>(env, 'GET', '/api/tasks?limit=10000');
    const tasks = (res.tasks ?? []).filter((t) => !done.includes(t.status));
    const fleet = await hub<{ workers?: Array<{ metrics?: { open_chats?: string[] } }> }>(env, 'GET', '/api/fleet');
    const open = new Set((fleet.workers ?? []).flatMap((w) => w.metrics?.open_chats ?? []));
    const list = await hub<{ sessions?: ChatRow[] }>(env, 'GET', '/api/chats');
    const chats = (list.sessions ?? []).filter(
      (c) => !c.fleet_tools && (!c.backend || c.backend === 'agent') && (open.has(c.id) || busy.includes(c.status ?? '')),
    );
    left = [...tasks.map((t) => `task ${t.task_id} ${t.status}`), ...chats.map((c) => `chat ${c.id} ${c.status}`)];
    if (left.length === 0) return;
    if (i % 10 === 0) {
      await Promise.all([
        ...tasks.map((t) => hub(env, 'POST', `/api/tasks/${t.task_id}/cancel`, {}).catch(() => undefined)),
        ...chats.map((c) => hub(env, 'DELETE', `/api/chats/${c.id}`).catch(() => undefined)),
      ]);
    }
    await new Promise((r) => setTimeout(r, 300));
  }
  throw new Error(`sessions still open: ${left.join('; ')}`);
}

test.describe('Work context (desktop)', () => {
  test.skip(({ isMobile }) => isMobile, 'desktop New session dialog');
  test.describe.configure({ mode: 'serial' });

  const procs: ChildProcess[] = [];
  const started: string[] = [];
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

    // Tickets in backlog, each bound to app: nothing picks them up on its own.
    const ticket = async (kind: string, title: string): Promise<Ticket> => {
      const t = await hub<Ticket>(env, 'POST', '/api/tickets', { project_id: project.id, kind, title, status: 'backlog' });
      await hub(env, 'PUT', `/api/tickets/${t.id}/repos/${repo.id}`, {});
      return t;
    };
    const feature = await ticket('feature', `Speed up the board load ${stamp}`);
    const bug = await ticket('bug', `Fix the flaky proctree test ${stamp}`);
    const chore = await ticket('chore', `Bump the lint rules ${stamp}`);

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

  test('ticket panel Work on it: project, ticket and repo collapse into the summary; branch is feat/<ticket-ref>', async ({ page }) => {
    const env = loadEnv();
    await signIn(page, env, `/work/${fx.feature.sid}`);
    const panel = ticketPanel(page);
    await expect(panel).toHaveAttribute('data-ticket', fx.feature.sid);
    await expect(panel.getByTestId('ticket-repos')).toContainText(fx.repo.name);
    await panel.getByTestId('ticket-work-on-it').click();

    const d = dialog(page);
    await expect(d).toBeVisible();
    await expect(d.getByTestId('dispatch-kind-chat')).toHaveAttribute('aria-pressed', 'true');
    await expect(d.getByTestId('wc-summary-project')).toHaveText(fx.project.name);
    await expect(d.getByTestId('wc-summary-work')).toHaveText(`${fx.feature.sid.toUpperCase()} ${fx.feature.title}`);
    await expect(d.getByTestId('wc-summary-repo')).toHaveText(fx.repo.name);
    await expect(d.getByTestId('wc-project-row')).toHaveCount(0);
    await expect(d.getByTestId('wc-work-row')).toHaveCount(0);
    await expect(d.getByTestId('wc-repo-row')).toHaveCount(0);
    await expect(d.getByTestId('wc-branch')).toHaveValue(`feat/${fx.feature.sid.toLowerCase()}-${slug(fx.feature.title)}`);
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
      await signIn(page, env, `/work/${fx.feature.sid}`);
      await ticketPanel(page).getByTestId('ticket-work-on-it').click();
      const d = dialog(page);
      await expect(d).toBeVisible();
      await expect(d.getByTestId('wc-branch')).toHaveValue(`${slug(fx.project.name)}/${fx.feature.sid}`);
      await closeDialog(page);
    } finally {
      await hub(env, 'PATCH', `/api/projects/${fx.project.id}`, { branch_template: '' });
    }
  });

  test('palette New agent chat… on a ticket prefills it; the branch type follows the ticket kind', async ({ page }) => {
    const env = loadEnv();
    await signIn(page, env, `/work/${fx.bug.sid}`);
    await expect(ticketPanel(page)).toHaveAttribute('data-ticket', fx.bug.sid);
    await palette(page, 'New agent chat…');

    const d = dialog(page);
    await expect(d.getByTestId('wc-summary-project')).toHaveText(fx.project.name);
    await expect(d.getByTestId('wc-summary-work')).toHaveText(`${fx.bug.sid.toUpperCase()} ${fx.bug.title}`);
    // The palette passes the ticket; its single repo binding answers the repo step.
    await expect(d.getByTestId('wc-summary-repo')).toHaveText(fx.repo.name);
    await expect(d.getByTestId('wc-work-row')).toHaveCount(0);
    await expect(d.getByTestId('wc-branch')).toHaveValue(`bug/${fx.bug.sid.toLowerCase()}-${slug(fx.bug.title)}`);

    // Changing the work item from the summary line: a chore gets chore/.
    await d.getByTestId('wc-summary-work').click();
    await d.getByRole('button', { name: 'Change work item' }).click();
    await d.getByTestId('wc-work').fill(fx.chore.sid);
    await d.getByTestId(`wc-work-${fx.chore.sid}`).click();
    await expect(d.getByTestId('wc-work-picked')).toContainText(fx.chore.title);
    await expect(d.getByTestId('wc-branch')).toHaveValue(`chore/${fx.chore.sid.toLowerCase()}-${slug(fx.chore.title)}`);
    // No worktree (work in the checkout): the branch field turns off.
    await d.getByTestId('wc-no-worktree').check();
    await expect(d.getByTestId('wc-branch')).toBeDisabled();
    await closeDialog(page);
  });

  test('Projects Chat here: project and repo are known, the work item is asked; no branch until there is one', async ({ page }) => {
    const env = loadEnv();
    await signIn(page, env, '/work');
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

    // Picking a ticket by ref fills in its branch.
    await d.getByTestId('wc-work').fill(fx.feature.sid);
    await d.getByTestId('wc-work').press('Enter');
    await expect(d.getByTestId('wc-work-picked')).toContainText(fx.feature.title);
    await expect(d.getByTestId('wc-branch')).toHaveValue(`feat/${fx.feature.sid.toLowerCase()}-${slug(fx.feature.title)}`);
    await closeDialog(page);
  });

  test('machine detail: Terminal in a project… opens the dialog on that machine; a repo with no checkout there blocks Start', async ({ page }) => {
    const env = loadEnv();
    await signIn(page, env, '/fleet');
    await page.getByTestId(`machine-details-${env.workerSid}`).click();
    const details = page.locator('app-machine-detail-modal .sy-modal');
    await details.getByTestId('terminal-menu').click();
    await page.getByTestId('terminal-in-project').click();

    const d = dialog(page);
    await expect(d).toBeVisible();
    await expect(d.getByTestId('dispatch-kind-terminal')).toHaveAttribute('aria-pressed', 'true');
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
    await d.getByTestId('context-machine').click();
    await page.getByTestId(`pick-machine-${fx.box.sid}`).click();
    await expect(d.getByTestId('wc-where-hint')).toContainText('checkout here');
    await expect(d.getByTestId('dispatch-submit')).toBeEnabled();
    await closeDialog(page);
  });

  test('machine detail: New Chat opens the dialog on that machine, nothing else known', async ({ page }) => {
    const env = loadEnv();
    await signIn(page, env, '/fleet');
    await page.getByTestId(`machine-details-${fx.box.sid}`).click();
    const details = page.locator('app-machine-detail-modal .sy-modal');
    await details.getByRole('button', { name: 'New Chat' }).click();

    const d = dialog(page);
    await expect(d).toBeVisible();
    await expect(d.getByTestId('dispatch-kind-chat')).toHaveAttribute('aria-pressed', 'true');
    await expect(d.getByTestId('wc-summary')).toHaveCount(0);
    await expect(d.getByTestId('wc-project-row')).toBeVisible();
    await expect(d.getByTestId('context-machine')).toContainText(fx.box.name);
    await closeDialog(page);
  });

  test('Work New task: creates a ticket in Running with its repo binding and the branch from the dialog', async ({ page }) => {
    const env = loadEnv();
    const posts = recordSessions(page);
    // The board passes the open ticket's project.
    await signIn(page, env, `/work/${fx.feature.sid}`);
    await expect(ticketPanel(page)).toHaveAttribute('data-ticket', fx.feature.sid);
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
    const resp = page.waitForResponse((r) => r.request().method() === 'POST' && new URL(r.url()).pathname === '/api/sessions');
    await d.getByTestId('dispatch-submit').click();
    const res = await resp;
    expect(res.status(), await res.text()).toBe(201);
    const sent = posts.at(-1)!.postDataJSON() as Record<string, unknown>;
    expect(sent['new_task']).toEqual({ title, repo_ids: [fx.repo.id] });
    expect(sent).toMatchObject({ project_id: fx.project.id, repo_id: fx.repo.id, branch, use_worktree: true });
    const body = (await res.json()) as { task_id: string; ticket_id?: string; worker_id?: string };
    started.push(body.task_id);
    expect(body.worker_id).toBe(fx.box.id);
    await expect(d).toHaveCount(0);

    // The ticket exists, bound to app with the dialog's branch, and is running.
    expect(body.ticket_id).toBeTruthy();
    const tk = await hub<{ ticket: { sid: string; title: string; status: string; kind: string }; repo_bindings: Array<{ repo_id: string; target_branch?: string }> }>(
      env,
      'GET',
      `/api/tickets/${body.ticket_id}`,
    );
    expect(tk.ticket.title).toBe(title);
    expect(tk.ticket.kind).toBe('chore');
    expect(tk.repo_bindings).toEqual([expect.objectContaining({ repo_id: fx.repo.id, target_branch: branch })]);

    await page.goto(`${env.baseURL}/work`);
    const card = page.getByTestId('work-board').locator(`[data-card="${tk.ticket.sid}"]`);
    await expect(card).toContainText(title);
    await expect.poll(() => card.evaluate((el) => el.closest('[data-cell]')?.getAttribute('data-cell') ?? '')).toBe('running');
    await card.click();
    const panel = ticketPanel(page);
    await expect(panel).toHaveAttribute('data-ticket', tk.ticket.sid);
    await expect(panel.getByTestId('ticket-repos')).toContainText(fx.repo.name);
  });

  test('Live work Terminal: a plain click opens a home shell at once; ⌥-click and the menu open the dialog', async ({ page }) => {
    const env = loadEnv();
    await endLiveSessions(env);
    // Sessions that just ended linger on Live work for five minutes: start the page's
    // clock past that, so Live work shows its empty state with the Terminal button.
    await page.clock.install({ time: Date.now() + 6 * 60_000 });
    const posts = recordSessions(page);
    await signIn(page, env, '/command');
    const term = page.getByTestId('live-work-terminal');
    await expect(term).toBeVisible();

    // ⌥-click: the dialog, as a terminal, nothing known.
    await term.getByTestId('terminal-shell').click({ modifiers: ['Alt'] });
    const d = dialog(page);
    await expect(d).toBeVisible();
    await expect(d.getByTestId('dispatch-kind-terminal')).toHaveAttribute('aria-pressed', 'true');
    await expect(d.getByTestId('wc-summary')).toHaveCount(0);
    await expect(d.getByTestId('wc-project-row')).toBeVisible();
    await closeDialog(page);

    // The menu next to it: Terminal in a project… does the same.
    await term.getByTestId('terminal-menu').click();
    await page.getByTestId('terminal-in-project').click();
    await expect(d).toBeVisible();
    await expect(d.getByTestId('dispatch-kind-terminal')).toHaveAttribute('aria-pressed', 'true');
    await expect(d.getByTestId('wc-project-row')).toBeVisible();
    await closeDialog(page);
    expect(posts).toHaveLength(0);

    // A plain click: no dialog, a shell in the home folder with no project, opened in Command.
    const resp = page.waitForResponse((r) => r.request().method() === 'POST' && new URL(r.url()).pathname === '/api/sessions');
    await term.getByTestId('terminal-shell').click();
    const res = await resp;
    expect(res.status()).toBe(201);
    const { task_id } = (await res.json()) as { task_id: string };
    started.push(task_id);
    const sent = posts[0].postDataJSON() as Record<string, unknown>;
    expect(sent).toMatchObject({ session_kind: 'terminal', agent: 'shell', repo_path: '~', use_worktree: false });
    expect(sent['project_id']).toBeUndefined();
    expect(sent['ticket_id']).toBeUndefined();
    const task = await hub<{ task_sid: string }>(env, 'GET', `/api/tasks/${task_id}`);
    await expect(page).toHaveURL(new RegExp(`/command/${task.task_sid}$`));
    await expect(d).toHaveCount(0);
  });

  test('Command + and the palette: New terminal is one click, Terminal in a project… asks', async ({ page }) => {
    const env = loadEnv();
    const posts = recordSessions(page);
    await signIn(page, env, '/command');

    await page.getByTestId('command-new').click();
    await page.getByTestId('command-terminal-in-project').click();
    const d = dialog(page);
    await expect(d.getByTestId('dispatch-kind-terminal')).toHaveAttribute('aria-pressed', 'true');
    await expect(d.getByTestId('wc-project-row')).toBeVisible();
    await closeDialog(page);

    await palette(page, 'Terminal in a project…');
    await expect(d.getByTestId('dispatch-kind-terminal')).toHaveAttribute('aria-pressed', 'true');
    await closeDialog(page);
    // ⌥ on the palette's New terminal asks too.
    await palette(page, 'New terminal', { alt: true });
    await expect(d.getByTestId('dispatch-kind-terminal')).toHaveAttribute('aria-pressed', 'true');
    await closeDialog(page);
    expect(posts).toHaveLength(0);

    // On a machine's Fleet page the palette's New terminal opens a shell there at once.
    // The palette reads the machine off the Fleet list, so wait until wc-box is on it.
    await page.goto(`${env.baseURL}/fleet/${fx.box.sid}`);
    await expect(page.getByTestId(`machine-details-${fx.box.sid}`)).toBeVisible();
    const resp = page.waitForResponse((r) => r.request().method() === 'POST' && new URL(r.url()).pathname === '/api/sessions');
    await palette(page, 'New terminal');
    const res = await resp;
    expect(res.status()).toBe(201);
    started.push(((await res.json()) as { task_id: string }).task_id);
    expect(posts[0].postDataJSON()).toMatchObject({ session_kind: 'terminal', repo_path: '~', worker_selector: { worker_id: fx.box.id } });
    await expect(page).toHaveURL(/\/command\/[^/]+$/);
    await expect(d).toHaveCount(0);
  });
});

test.describe('Work context (phone)', () => {
  test.skip(({ isMobile }) => !isMobile, 'phone width');

  test('ticket Work on it prefills the dialog; with no checkout on the machine Start stays off', async ({ page }) => {
    const env = loadEnv();
    const stamp = Date.now().toString(36);
    const project = await hub<{ id: string; name: string }>(env, 'POST', '/api/projects', { name: `Phone ${stamp}` });
    const repo = await hub<{ id: string; name: string }>(env, 'POST', `/api/projects/${project.id}/repos`, {
      name: `pocket-${stamp}`,
      remote_url: `https://example.invalid/phone-${stamp}/pocket.git`,
      default_branch: 'main',
    });
    const t = await hub<Ticket>(env, 'POST', '/api/tickets', { project_id: project.id, kind: 'bug', title: `Fix the phone sheet ${stamp}`, status: 'backlog' });
    await hub(env, 'PUT', `/api/tickets/${t.id}/repos/${repo.id}`, {});

    await signIn(page, env, `/work/${t.sid}`);
    const panel = page.getByRole('dialog', { name: 'Ticket' }).getByTestId('ticket-panel');
    await expect(panel).toHaveAttribute('data-ticket', t.sid);
    await expect(panel.getByTestId('ticket-repos')).toContainText(repo.name);
    await panel.getByTestId('ticket-work-on-it').click();

    const d = dialog(page);
    await expect(d).toBeVisible();
    await expect(d.getByTestId('wc-summary-project')).toHaveText(project.name);
    await expect(d.getByTestId('wc-summary-work')).toHaveText(`${t.sid.toUpperCase()} ${t.title}`);
    await expect(d.getByTestId('wc-project-row')).toHaveCount(0);
    await expect(d.getByTestId('wc-work-row')).toHaveCount(0);
    await expect(d.getByTestId('wc-branch')).toHaveValue(`bug/${t.sid.toLowerCase()}-${slug(t.title)}`);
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
