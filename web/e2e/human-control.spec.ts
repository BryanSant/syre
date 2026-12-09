import type { Locator, Page } from '@playwright/test';
import { type Api, type E2EEnv, expect, test } from './fixtures';
import { resumeFleetIfPaused } from './global-setup';

/**
 * Human control (SYR-H6HJN, PRD §5.8a) against the mock engine: suspend/resume a chat
 * mid-turn, veto with a reason, drain a machine, Pause everything, release a hold.
 * Shares the hub and syred started by global-setup (--enable-mock-driver).
 */

/** Opens a fresh new-chat draft with a mock account selected ("mock2": never exhausted). */
async function newChat(page: Page): Promise<Locator> {
  const chat = page.locator('[data-testid="chat-view"]');
  await chat.getByTestId('new-chat').click();
  const chip = chat.getByTestId('account-chip');
  await expect(chip).toContainText('Mock');
  await chip.click();
  const menu = page.getByRole('menu', { name: 'Agent account' });
  await menu.locator('[data-account="mock2"]').click();
  await expect(menu).toBeHidden();
  return chat;
}

async function send(chat: Locator, text: string): Promise<void> {
  await chat.getByTestId('composer-input').fill(text);
  await chat.getByTestId('send-button').click();
  await expect(chat.getByTestId('user-bubble').filter({ hasText: text })).toBeVisible();
}

function statusPill(chat: Locator): Locator {
  return chat.locator('[data-testid="status-pill"]:visible [data-status]').first();
}

/** Text of the last streamed assistant message (the SLOW_TURN script appends "tick N"). */
async function transcriptText(chat: Locator): Promise<string> {
  return (await chat.locator('[data-testid="chat-transcript"]').innerText()) ?? '';
}

async function dispatchMockTask(
  api: Api,
  env: E2EEnv,
): Promise<{ task_id: string; task_sid: string; status: string }> {
  return api<{ task_id: string; task_sid: string; status: string }>('POST', '/api/tasks', {
    worker_selector: { worker_id: env.workerSid },
    agent: 'mock',
    repo_path: env.workdir,
    prompt: 'WAIT_INPUT',
    mode: 'interactive',
    origin: 'orchestrator',
  });
}

async function taskStatus(api: Api, id: string): Promise<string> {
  return (await api<{ status: string }>('GET', `/api/tasks/${id}`)).status;
}

test.skip(({ isMobile }) => isMobile, 'desktop Work, Fleet and Decisions');

test.describe('Human control (mock engine)', () => {
  test.beforeEach(async ({ page }) => {
    await page.goto('/work');
    await expect(page.locator('[data-testid="chat-view"]')).toBeVisible();
  });
  test.afterEach(async ({ env }) => {
    await resumeFleetIfPaused(env.baseURL, env.adminToken);
  });

  test('suspends a chat mid-turn and resumes it intact', async ({ page }) => {
    const chat = await newChat(page);
    await send(chat, 'SLOW_TURN suspend test');
    await expect(statusPill(chat)).toHaveAttribute('data-status', 'working');
    await expect(chat.locator('[data-testid="chat-transcript"]')).toContainText('tick 2');

    await chat.getByTestId('session-suspend').click();
    await expect(statusPill(chat)).toHaveAttribute('data-status', 'suspended');
    // Frozen: no progress while suspended.
    const frozen = await transcriptText(chat);
    // Kept on purpose: a window in which nothing may change.
    await page.waitForTimeout(1200);
    expect(await transcriptText(chat)).toBe(frozen);
    // The composer refuses new turns while suspended.
    await chat.getByTestId('composer-input').fill('another turn');
    await expect(chat.getByTestId('send-button')).toBeDisabled();
    await chat.getByTestId('composer-input').fill('');

    await chat.getByTestId('session-resume').click();
    await expect(statusPill(chat)).toHaveAttribute('data-status', 'working');
    await expect.poll(() => transcriptText(chat), { timeout: 10_000 }).not.toBe(frozen);

    await chat.getByTestId('header-stop').click();
    await expect(statusPill(chat)).toHaveAttribute('data-status', 'cancelled');
  });

  test('vetoes a running chat with a reason the orchestrator can see', async ({ page, api }) => {
    const chat = await newChat(page);
    await send(chat, 'SLOW_TURN veto test');
    await expect(statusPill(chat)).toHaveAttribute('data-status', 'working');

    await chat.getByTestId('session-veto').click();
    const dialog = page.getByRole('dialog', { name: 'Veto' });
    await expect(dialog).toBeVisible();
    await expect(dialog.getByTestId('veto-submit')).toBeDisabled();
    await dialog.getByTestId('veto-reason-wrong_approach').click();
    await dialog.getByTestId('veto-note').fill('do not rewrite the parser');
    await dialog.getByTestId('veto-submit').click();
    await expect(dialog).toBeHidden();
    await expect(statusPill(chat)).toHaveAttribute('data-status', 'cancelled');

    await expect
      .poll(async () => {
        const res = await api<{
          events: Array<{ kind: string; summary: string; meta_json?: string }>;
        }>('GET', '/api/events?limit=50');
        return res.events.some(
          (e) =>
            e.kind === 'veto' &&
            /wrong.approach|do not rewrite/i.test(`${e.summary} ${e.meta_json ?? ''}`),
        );
      })
      .toBe(true);

    // The veto shows in Actions (Work's Decisions rail).
    await expect(page.getByTestId('decisions-rail').getByTestId('actions-timeline')).toContainText(
      /veto/i,
    );
  });

  test('drains a machine so it receives no new work, then undrains it', async ({ page, env, api }) => {
    await page.getByRole('navigation', { name: 'Views' }).locator('[data-view="fleet"]').click();
    const row = page.getByTestId('fleet-machines').locator(`[data-machine="${env.workerSid}"]`);
    const badge = row.locator('.sy-badge').first();
    await expect(badge).not.toHaveText('DRAINING');

    await row.getByRole('button', { name: 'Drain', exact: true }).click();
    let taskId = '';
    // The suite has one machine: it is undrained (and the task cancelled) whatever fails.
    try {
      await expect(badge).toHaveText('DRAINING');
      await expect(row.getByRole('button', { name: 'Undrain', exact: true })).toBeVisible();
      await expect
        .poll(
          async () =>
            (
              await api<{ workers: Array<{ id: string; drained?: boolean }> }>('GET', '/api/fleet')
            ).workers.find((w) => w.id === env.workerId)?.drained,
        )
        .toBe(true);

      // A task pinned to the drained machine waits in the queue.
      const t = await dispatchMockTask(api, env);
      taskId = t.task_id;
      // Kept on purpose: a window in which the drained machine must not take the task.
      await page.waitForTimeout(800);
      expect(await taskStatus(api, t.task_id)).toBe('queued');
      // Fleet's queue says it is waiting.
      await expect(
        page.getByTestId('fleet-queue').locator(`[data-queued="${t.task_sid}"]`),
      ).toBeVisible();

      // The machine's Details dialog shows the drain too, and undrains.
      await page.getByTestId(`machine-details-${env.workerSid}`).click();
      const modal = page.locator('[data-testid="machine-detail-modal"]');
      await expect(modal.getByTestId('machine-drained')).toBeVisible();
      await expect(modal.getByTestId('machine-drain')).toHaveText(/Undrain/);
      await modal.getByTestId('machine-drain').click();
      await expect(modal.getByTestId('machine-drained')).toBeHidden();
      await page.keyboard.press('Escape');
      await expect(modal).toBeHidden();
      await expect(badge).not.toHaveText('DRAINING');
      await expect.poll(() => taskStatus(api, t.task_id), { timeout: 10_000 }).not.toBe('queued');
      await expect(
        page.getByTestId('fleet-queue').locator(`[data-queued="${t.task_sid}"]`),
      ).toHaveCount(0);
    } finally {
      await api('POST', `/api/workers/${encodeURIComponent(env.workerId)}/drain`, { drained: false });
      if (taskId) await api('POST', `/api/tasks/${taskId}/cancel`, {}).catch(() => undefined);
    }
  });

  test('pauses everything with a banner and resumes what the pause suspended', async ({ page, api }) => {
    const chat = await newChat(page);
    await send(chat, 'SLOW_TURN pause test');
    await expect(statusPill(chat)).toHaveAttribute('data-status', 'working');

    await page.getByTestId('pause-everything').click();
    await expect(page.getByRole('dialog', { name: 'Pause everything?' })).toBeVisible();
    await page.getByTestId('pause-confirm').click();
    const banner = page.getByTestId('paused-banner');
    await expect(banner).toBeVisible();
    await expect(banner).toContainText('Everything is paused');
    // The pause suspends running sessions one by one: allow a slow CI machine.
    await expect(statusPill(chat)).toHaveAttribute('data-status', 'suspended', { timeout: 15_000 });
    expect((await api<{ paused: boolean }>('GET', '/api/fleet/pause')).paused).toBe(true);

    // Survives a reload (persisted on the hub).
    await page.reload();
    await expect(page.getByTestId('paused-banner')).toBeVisible();

    await page.getByTestId('resume-everything').click();
    await expect(page.getByTestId('paused-banner')).toBeHidden();
    await expect(page.getByTestId('pause-everything')).toBeVisible();
    expect((await api<{ paused: boolean }>('GET', '/api/fleet/pause')).paused).toBe(false);
    await expect(statusPill(chat)).toHaveAttribute('data-status', 'working');
    await chat.getByTestId('header-stop').click();
  });

  test('approves and denies the orchestrator’s override requests from Decisions', async ({ page, env, api }) => {
    const ask = (reason: string) =>
      api<{ id: string; sid: string }>('POST', '/api/overrides', {
        scope: 'policy',
        rules: ['max_sessions'],
        target: env.workerSid,
        duration_minutes: 30,
        reason,
      });
    const first = await ask(
      'The e2e suite must run next to the build to finish before the release',
    );
    const second = await ask('A second lint run in parallel');
    expect(first.sid).toMatch(/^o[0-9a-z]{5,12}$/);

    // Both show in Work's Decisions rail; the item opens the dialog on its card.
    const rail = page.getByTestId('decisions-rail');
    await expect(rail.locator(`[data-override="${first.sid}"]`)).toContainText(
      `Suspend max_sessions on ${env.workerName} for 30m`,
    );
    await expect(rail.locator(`[data-override="${second.sid}"]`)).toBeVisible();
    await rail.locator(`[data-override="${first.sid}"]`).click();
    const card = page
      .getByTestId('questions-detail')
      .locator(`[data-testid="decision-override"][data-override="${first.sid}"]`);
    await expect(card).toBeVisible();
    await expect(card.getByTestId('override-scope')).toContainText(
      `${env.workerName}: suspend max_sessions`,
    );
    await expect(card.getByTestId('override-duration')).toContainText('30m');
    await expect(card.getByTestId('override-reason')).toContainText('finish before the release');
    await expect(card.getByTestId('override-consequences')).toContainText(
      'may take work its machine policy rules out (max_sessions)',
    );
    await card.getByTestId('override-note').fill('today only');
    await card.getByTestId('override-approve').click();
    await expect(card.getByTestId('override-decided')).toContainText('Approved');

    // Pick the other request from the dialog's queue and deny it.
    await page.getByTestId('decisions-dialog').locator(`[data-queue-item="${second.sid}"]`).click();
    const next = page
      .getByTestId('questions-detail')
      .locator(`[data-testid="decision-override"][data-override="${second.sid}"]`);
    await expect(next).toBeVisible();
    await next.getByTestId('override-deny').click();
    await expect(next.getByTestId('override-decided')).toContainText('Denied');
    await page.keyboard.press('Escape');
    await expect(rail.locator(`[data-override="${first.sid}"]`)).toHaveCount(0);
    await expect(rail.locator(`[data-override="${second.sid}"]`)).toHaveCount(0);

    // Enforced and measured on the hub: approved with an expiry, the note kept; denied.
    const { overrides } = await api<{
      overrides: Array<{
        id: string;
        status: string;
        decision_note?: string;
        expires_at?: string;
        use_count: number;
      }>;
    }>('GET', '/api/overrides');
    const a = overrides.find((o) => o.id === first.id)!;
    expect(a.status).toBe('approved');
    expect(a.decision_note).toBe('today only');
    expect(Date.parse(a.expires_at!) - Date.now()).toBeGreaterThan(25 * 60_000);
    expect(overrides.find((o) => o.id === second.id)?.status).toBe('denied');
  });

  test('a vetoed task: the orchestrator acknowledges it on its next turn and Decisions clears by itself', async ({
    page,
    env,
    api,
  }) => {
    await api('POST', '/api/chats/orchestrator', {});
    const t = await dispatchMockTask(api, env);
    await expect
      .poll(() => taskStatus(api, t.task_id), { timeout: 10_000 })
      .not.toMatch(/queued|assigned/);
    await api('POST', `/api/tasks/${t.task_id}/veto`, {
      reason: 'not_now',
      note: 'after the release',
    });

    type VetoRow = {
      sid: string;
      task_id?: string;
      status: string;
      delivered_to?: string;
      acked_by?: string;
    };
    const vetoFor = async () =>
      (await api<{ vetoes: VetoRow[] }>('GET', '/api/vetoes')).vetoes.find(
        (v) => v.task_id === t.task_id,
      );
    // Syre tells the orchestrator in a turn of its own; that turn ending acknowledges it.
    await expect
      .poll(async () => (await vetoFor())?.status, { timeout: 20_000 })
      .toBe('acknowledged');
    const v = (await vetoFor())!;
    expect(v.acked_by).toMatch(/^the orchestrator \(chat c[0-9a-z]/);
    // Nothing is left for the user: no "Got it" to click, no item in the rail.
    await expect(page.getByTestId('decisions-rail').locator(`[data-veto="${v.sid}"]`)).toHaveCount(
      0,
    );
    const open = await api<{ vetoes: VetoRow[] }>('GET', '/api/vetoes?open=1');
    expect(open.vetoes.some((x) => x.sid === v.sid)).toBe(false);
    // The timeline records the acknowledgement.
    await expect
      .poll(async () => {
        const res = await api<{
          events: Array<{ kind: string; action?: string; summary: string }>;
        }>('GET', '/api/events?limit=100');
        return res.events.some((e) => e.action === 'veto_ack' && e.summary.includes(v.sid));
      })
      .toBe(true);
  });

  test('releases a hold placed by taking control of a terminal task', async ({ page, env, api }) => {
    const t = await dispatchMockTask(api, env);
    const res = await api<{ hold_id?: string }>('POST', `/api/tasks/${t.task_id}/control`, {
      enabled: true,
    });
    expect(res.hold_id).toBeTruthy();
    const { holds } = await api<{
      holds: Array<{ id: string; sid: string; task_id?: string }>;
    }>('GET', '/api/holds?active=1');
    const hold = holds.find((h) => h.task_id === t.task_id);
    expect(hold).toBeTruthy();

    // Holds you placed are listed in Work's Decisions rail.
    const list = page.getByTestId('decisions-rail');
    await expect(list.locator(`[data-hold="${hold!.sid}"]`)).toBeVisible();
    await list.getByTestId(`hold-release-${hold!.sid}`).click();
    await expect(list.locator(`[data-hold="${hold!.sid}"]`)).toHaveCount(0);

    const after = await api<{ holds: Array<{ id: string }> }>('GET', '/api/holds?active=1');
    expect(after.holds.some((h) => h.id === hold!.id)).toBe(false);
    await api('POST', `/api/tasks/${t.task_id}/cancel`, {});
  });
});
