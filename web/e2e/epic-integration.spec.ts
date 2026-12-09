import fs from 'node:fs';
import path from 'node:path';
import { expect, type Page, test } from '@playwright/test';
import { api, loadEnv, makeOrigin, signIn, type E2EEnv } from './changes-fixture';

/**
 * The epic consolidator in Plan (docs/design/epic-consolidator.md), end to end: an epic's
 * child is merged into the epic's integration branch on the hub; then another issue of
 * the project lands on main (direct delivery into the bare origin), and the hub merges
 * main's new head into the open epic's integration branch. The epic's issue panel shows
 * the child's fan-in and main's head merged in, on the desktop panel and the phone sheet.
 * A child no machine can take holds the final gate back so the epic stays open.
 */

test.use({ serviceWorkers: 'block' });

interface Integration {
  merges: { issue_id: string; state: string }[];
  syncs: { head: string; branch: string; state: string }[];
}

/** An epic whose child merged into its integration branch, and main's head merged in. */
interface EpicRun {
  epicSid: string;
  childSid: string;
  /** Main's head that the integration branch took in. */
  head: string;
}

/**
 * The desktop test's epic, for the phone test: the mobile project runs after the desktop
 * one, whose usage-limit tests leave both mock subscriptions exhausted, so no issue run
 * could start then (subscription-chat.spec.ts).
 */
const runFile = (env: E2EEnv) => path.join(env.tmpDir, 'epic-integration-run.json');

async function runEpic(page: Page, env: E2EEnv): Promise<EpicRun> {
  const stamp = `epic-${Date.now().toString(36)}`;
  const origin = makeOrigin(env, 'epic');
  const project = await api<{ id: string; sid: string }>(page, 'POST', '/api/projects', { name: `E2E ${stamp}` });
  // A repo name of its own: the machine keeps one clone per repo name, and another spec's
  // "api" clone would be another origin.
  const repo = await api<{ id: string }>(page, 'POST', `/api/projects/${project.id}/repos`, {
    name: stamp,
    remote_url: origin,
    default_branch: 'main',
    delivery_mode: 'direct',
    merge_style: 'squash',
  });
  const issue = (body: Record<string, unknown>) =>
    api<{ id: string; sid: string }>(page, 'POST', '/api/issues', { project_id: project.id, status: 'ready', ...body });
  const epic = await issue({ kind: 'epic', title: `Checkout ${stamp}` });
  const child = await issue({
    kind: 'feature',
    parent_id: epic.id,
    title: `Child ${stamp}`,
    body: 'mock_write epic.txt from the child',
    hints: { agent: 'mock', machine: env.workerName },
  });
  await api(page, 'PUT', `/api/issues/${child.id}/repos/${repo.id}`, {});
  await issue({ kind: 'chore', parent_id: epic.id, title: `Hold ${stamp}`, hints: { agent: 'mock', machine: 'nowhere' } });
  const other = await issue({
    kind: 'feature',
    title: `Main ${stamp}`,
    body: 'mock_write main.txt from main',
    hints: { agent: 'mock', machine: env.workerName },
  });
  await api(page, 'PUT', `/api/issues/${other.id}/repos/${repo.id}`, {});
  await api(page, 'POST', `/api/projects/${project.id}/autopilot`, { play: true });

  try {
    const integration = () => api<Integration>(page, 'GET', `/api/epics/${epic.id}/integration`);
    await expect
      .poll(async () => (await integration()).merges.find((m) => m.issue_id === child.id)?.state, {
        timeout: 120_000,
        message: 'the child merged into the integration branch',
      })
      .toBe('merged');
    await expect
      .poll(async () => (await api<{ issue: { status: string } }>(page, 'GET', `/api/issues/${other.id}`)).issue.status, {
        timeout: 120_000,
        message: 'the other issue reaches review',
      })
      .toBe('review');
    let taskId = '';
    await expect
      .poll(
        async () => {
          const f = await api<{ tasks?: { id: string; issue_id?: string }[] }>(page, 'GET', '/api/fleet');
          taskId = (f.tasks ?? []).find((t) => t.issue_id === other.id)?.id ?? '';
          return taskId;
        },
        { timeout: 20_000, message: 'the other issue’s task' },
      )
      .not.toBe('');

    // The other issue lands on main: the epic's integration branch takes main's new head in.
    const decided = await api<{ review?: { delivery_status?: string } }>(page, 'POST', `/api/tasks/${taskId}/review`, {
      decision: 'approved',
      note: '',
    });
    expect(decided.review?.delivery_status).toBe('delivered');
    await expect
      .poll(async () => (await integration()).syncs.map((s) => `${s.branch} ${s.state}`), {
        timeout: 120_000,
        message: 'main’s new head merged into the integration branch',
      })
      .toContain('main merged');
    const head = (await integration()).syncs.find((s) => s.state === 'merged')!.head;
    return { epicSid: epic.sid, childSid: child.sid, head };
  } finally {
    // Paused, the held child waits for no one: the epic stays open, its gate never runs.
    await api(page, 'POST', `/api/projects/${project.id}/autopilot`, { play: false }).catch(() => undefined);
  }
}

/** The epic's panel in Plan: the child's fan-in and main's head merged in. */
async function expectEpicPanel(page: Page, env: E2EEnv, run: EpicRun): Promise<void> {
  await page.goto(`${env.baseURL}/plan/${run.epicSid}`);
  // The desktop side panel, or the phone's sheet (the hidden one is in the page too).
  const panel = page.getByTestId('epic-integration').filter({ visible: true });
  await expect(panel).toBeVisible({ timeout: 20_000 });
  await expect(panel.locator(`[data-testid="epic-child"][data-issue="${run.childSid}"] [data-testid="epic-merge"]`)).toHaveAttribute(
    'data-state',
    'merged',
  );
  const sync = panel.locator(`[data-testid="epic-sync"][data-head="${run.head}"]`);
  await expect(sync).toHaveAttribute('data-state', 'merged');
  await expect(sync).toContainText(`main moved to ${run.head.slice(0, 12)}`);
  await expect(sync.getByTestId('epic-sync-state')).toHaveText('merged');
}

test('an open epic’s integration branch takes in main’s new head', async ({ page, isMobile }) => {
  test.skip(isMobile, 'the phone test below opens this epic in the sheet');
  test.setTimeout(300_000);
  const env = loadEnv();
  await signIn(page, env, '/plan');
  const run = await runEpic(page, env);
  fs.writeFileSync(runFile(env), JSON.stringify(run));
  await expectEpicPanel(page, env, run);
});

test('on a phone the epic’s sheet shows its integration', async ({ page, isMobile }) => {
  test.skip(!isMobile, 'the phone layout');
  test.setTimeout(300_000);
  const env = loadEnv();
  await signIn(page, env, '/plan');
  const run: EpicRun = fs.existsSync(runFile(env))
    ? (JSON.parse(fs.readFileSync(runFile(env), 'utf8')) as EpicRun)
    : await runEpic(page, env);
  await expectEpicPanel(page, env, run);
});
