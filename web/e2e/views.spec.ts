import { execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { expect, Locator, Page, test } from '@playwright/test';
import { E2E_STATE_FILE, resumeFleetIfPaused } from './global-setup';

/**
 * The mode UI (SYR-88NN9): users land in Work on desktop and in the Decisions inbox on a
 * phone. Work has one Decisions area (the right rail); Plan is the board with the review
 * panel; Fleet has the machine rows with their load strips and the queue; Wall tiles stream and stay put.
 * Runs against the suite's hub with the mock worker.
 */

interface E2EEnv {
  baseURL: string;
  adminToken: string;
  workerId: string;
  workerName: string;
  workerSid: string;
  workdir: string;
  /** Where specs create the git repositories they dispatch into (an allowed root). */
  reposDir: string;
}

const QUESTION = 'Accept the shortened exit criteria on SYR-2Q0CH?';

function loadEnv(): E2EEnv {
  return JSON.parse(fs.readFileSync(E2E_STATE_FILE, 'utf8')) as E2EEnv;
}

async function signIn(page: Page, env: E2EEnv, path = '/'): Promise<void> {
  await page.goto(`${env.baseURL}${path}`);
  // Signed out, the login page offers pairing; the recovery key is the fallback.
  await page.getByRole('button', { name: 'Use recovery key' }).click();
  await page.locator('#token').fill(env.adminToken);
  await page.getByRole('button', { name: 'Sign In' }).click();
  await expect(page.locator('#token')).toBeHidden();
}

async function api<T>(page: Page, method: string, path: string, body?: unknown): Promise<T> {
  return page.evaluate(
    async ({ method, path, body }) => {
      const res = await fetch(path, {
        method,
        credentials: 'same-origin',
        headers: { 'Content-Type': 'application/json', 'X-Syre-Request': '1' },
        body: body === undefined ? undefined : JSON.stringify(body),
      });
      if (!res.ok) throw new Error(`${method} ${path}: ${res.status} ${await res.text()}`);
      return res.json();
    },
    { method, path, body },
  ) as Promise<T>;
}

/** Dispatches a mock task that waits for input (so it stays live) and returns its sid. */
async function dispatchWaiting(
  page: Page,
  env: E2EEnv,
  title: string,
): Promise<{ id: string; sid: string }> {
  const res = await api<{ task_id: string }>(page, 'POST', '/api/tasks', {
    worker_selector: { worker_id: env.workerId },
    agent: 'mock',
    repo_path: env.workdir,
    prompt: `${title}\nWAIT_INPUT`,
    mode: 'interactive',
    // A direct session: an Orchestrator dispatch to a chat-capable account (the mock)
    // runs as an agent chat, and this needs the mock's scripted terminal session.
    origin: 'direct',
  });
  let sid = '';
  await expect
    .poll(async () => {
      const t = await api<{ task_sid: string; status: string }>(
        page,
        'GET',
        `/api/tasks/${res.task_id}`,
      );
      sid = t.task_sid;
      return t.status;
    })
    .toBe('waiting_input');
  return { id: res.task_id, sid };
}

async function cancel(page: Page, id: string): Promise<void> {
  await api(page, 'POST', `/api/tasks/${id}/cancel`).catch(() => undefined);
}

/**
 * The Orchestrator chats a test started. Each test deletes its own afterwards: one left
 * behind is still an Orchestrator, so the hub starts a turn there to tell it about a later
 * test's cancelled task, and that turn queues the later test's New chat until it ends.
 */
const orchestratorChats: string[] = [];

async function deleteOrchestratorChats(env: E2EEnv): Promise<void> {
  const headers = { Authorization: `Bearer ${env.adminToken}`, 'X-Syre-Request': '1' };
  for (const id of orchestratorChats.splice(0)) {
    const res = await fetch(`${env.baseURL}/api/chats/${encodeURIComponent(id)}`, {
      method: 'DELETE',
      headers,
    });
    if (!res.ok) throw new Error(`DELETE /api/chats/${id}: ${res.status} ${await res.text()}`);
  }
}

/** Starts a mock agent chat in the orchestrator tab and has it ask the canned question. */
async function askFromOrchestrator(page: Page): Promise<string> {
  const chat = page.locator('[data-testid="chat-view"]');
  await chat.getByTestId('new-chat').click();
  const chip = chat.getByTestId('account-chip');
  await chip.click();
  await page.getByRole('menu', { name: 'Agent account' }).locator('[data-account="mock2"]').click();
  // Typed only once the draft is on the picked account (picking it redraws the composer).
  await expect(chip).toContainText('Mock 2');
  const input = chat.getByTestId('composer-input');
  await input.fill('ASK_USER');
  await expect(input).toHaveValue('ASK_USER');
  await chat.getByTestId('send-button').click();
  let sid = '';
  let chatId = '';
  await expect
    .poll(async () => {
      const res = await api<{
        questions: Array<{
          sid: string;
          chat_id: string;
          prompt: string;
          status: string;
          created_at: string;
        }>;
      }>(page, 'GET', '/api/questions');
      const q = res.questions
        .filter((x) => x.prompt === QUESTION && x.status === 'open')
        .sort((a, b) => b.created_at.localeCompare(a.created_at))[0];
      sid = q?.sid ?? '';
      chatId = q?.chat_id ?? '';
      return sid;
    })
    .toMatch(/^q[0-9a-z]{5,12}$/);
  orchestratorChats.push(chatId);
  return sid;
}

function rail(page: Page): Locator {
  return page.getByTestId('decisions-rail');
}

test.describe('Mode UI (desktop)', () => {
  test.afterEach(async () => {
    const env = loadEnv();
    await resumeFleetIfPaused(env.baseURL, env.adminToken);
    await deleteOrchestratorChats(env);
  });
  test.skip(({ isMobile }) => isMobile, 'desktop modes');

  test('lands in Command with the mode header; keys 1–4 switch modes and the URL follows', async ({
    page,
  }) => {
    const env = loadEnv();
    await signIn(page, env);
    await expect(page).toHaveURL(/\/work$/);
    const nav = page.getByRole('navigation', { name: 'Views' });
    // The Nav Bar's links are icons, named by aria-label, with keys 1–6.
    const links = nav.getByRole('link');
    await expect(links).toHaveCount(6);
    for (const [i, [label, key]] of [
      ['Work', '1'],
      ['Plan', '2'],
      ['Ship', '3'],
      ['Fleet', '4'],
      ['Subscriptions', '5'],
      ['Observe', '6'],
    ].entries()) {
      await expect(links.nth(i)).toHaveAccessibleName(label);
      await expect(links.nth(i)).toHaveAttribute('aria-keyshortcuts', key);
    }
    // Settings sits at the Nav Bar's foot; the status bar spans the window below it.
    await expect(nav.getByRole('button', { name: 'Settings' })).toBeVisible();
    const navBox = (await nav.boundingBox())!;
    const stripBox = (await page.getByTestId('fleet-strip').boundingBox())!;
    expect(stripBox.x).toBeLessThanOrEqual(navBox.x);
    expect(Math.abs(stripBox.y - (navBox.y + navBox.height))).toBeLessThanOrEqual(1);
    await expect(page.getByTestId('connection-dot')).toBeVisible();
    await expect(nav.locator('[data-view="work"]')).toHaveAttribute('aria-current', 'page');
    await expect(page.getByTestId('fleet-state')).toHaveText('FLEET: RUNNING');
    await expect(page.getByTestId('pause-everything')).toBeVisible();

    // The orchestrator tab is pinned: no close button.
    const tabs = page.getByTestId('work-tabs');
    await expect(tabs.getByRole('tab', { name: 'Orchestrator' })).toHaveAttribute(
      'aria-selected',
      'true',
    );
    await expect(tabs.getByRole('button', { name: /^Close Orchestrator/ })).toHaveCount(0);
    // The tablist owns only its tabs (axe aria-required-children, SYR-WKJM6): close buttons
    // and New session sit beside it.
    await expect(tabs.getByRole('tablist').getByRole('button')).toHaveCount(0);

    await page.evaluate(() => (document.activeElement as HTMLElement | null)?.blur());
    for (const [key, view] of [
      ['2', 'plan'],
      ['3', 'ship'],
      ['4', 'fleet'],
      ['5', 'subscriptions'],
      ['6', 'observe'],
      ['1', 'work'],
    ]) {
      await page.evaluate(() => (document.activeElement as HTMLElement | null)?.blur());
      await page.keyboard.press(key);
      await expect(page).toHaveURL(new RegExp(`/${view}$`));
      await expect(nav.locator(`[data-view="${view}"]`)).toHaveAttribute('aria-current', 'page');
    }

    // ⌘K palette jumps between modes too.
    await page.getByTestId('open-palette').click();
    const palette = page.getByRole('dialog', { name: 'Search and commands' });
    await palette.getByRole('combobox').fill('fleet');
    await palette.getByRole('combobox').press('Enter');
    await expect(page).toHaveURL(/\/fleet$/);
  });

  test('the header\'s layout buttons hide and show the side panels, like VS Code\'s', async ({
    page,
  }) => {
    const env = loadEnv();
    await signIn(page, env, '/work');
    const layout = page.getByRole('group', { name: 'Layout' });
    const left = layout.getByRole('button', { name: 'Work Queue panel' });
    const right = layout.getByRole('button', { name: 'Decisions panel' });
    const queue = page.getByRole('complementary', { name: 'Work Queue' });
    await expect(left).toHaveAttribute('aria-pressed', 'true');
    await expect(right).toHaveAttribute('aria-pressed', 'true');
    await expect(queue).toBeVisible();
    await expect(rail(page)).toBeVisible();

    await left.click();
    await expect(left).toHaveAttribute('aria-pressed', 'false');
    await expect(queue).toHaveCount(0);
    await right.click();
    await expect(rail(page)).toHaveCount(0);
    // The conversation takes the room, and the choice survives a reload.
    await page.reload();
    await expect(left).toHaveAttribute('aria-pressed', 'false');
    await expect(queue).toHaveCount(0);
    await expect(rail(page)).toHaveCount(0);

    // Work's Review panel is its own; Fleet has no side panels.
    await page.getByRole('navigation', { name: 'Views' }).getByRole('link', { name: 'Plan' }).click();
    await expect(layout.getByRole('button')).toHaveCount(1);
    await expect(layout.getByRole('button', { name: 'Review panel' })).toHaveAttribute('aria-pressed', 'true');
    await page.getByRole('navigation', { name: 'Views' }).getByRole('link', { name: 'Fleet' }).click();
    await expect(layout).toHaveCount(0);

    await page.getByRole('navigation', { name: 'Views' }).getByRole('link', { name: 'Work' }).click();
    // VS Code's keys: ⌘B / ⌥⌘B on a Mac, Ctrl+B / Ctrl+Alt+B elsewhere.
    await page.keyboard.press('ControlOrMeta+KeyB');
    await expect(left).toHaveAttribute('aria-pressed', 'true');
    await expect(queue).toBeVisible();
    await page.keyboard.press('ControlOrMeta+Alt+KeyB');
    await expect(right).toHaveAttribute('aria-pressed', 'true');
    await expect(rail(page)).toBeVisible();
  });

  test('Command: a session opens as a closable tab with GOAL/NOW and controls; holds land in the rail', async ({
    page,
  }) => {
    const env = loadEnv();
    await signIn(page, env);
    const task = await dispatchWaiting(page, env, 'Tidy the release notes');
    try {
      // Queue is the project story: the line sits in its project's section with the
      // spinner; a task waiting for input is asking and offers "→ Decisions".
      const queue = page.locator('aside[aria-label="Work Queue"]');
      const row = queue.locator(`[data-project] [data-work-item="${task.sid}"]`);
      await expect(row).toContainText('Tidy the release notes');
      await expect(row).toHaveAttribute('data-state', 'asking');
      await expect(row.locator('[data-spinner="asking"]')).toBeVisible();
      await expect(row.getByTestId('line-decisions')).toBeVisible();
      await row.locator('button.sy-queue-open').click();
      await expect(page).toHaveURL(new RegExp(`/work/${task.sid}$`));

      const tab = page.getByTestId('work-tabs').locator(`[data-tab="${task.sid}"]`);
      await expect(tab.getByRole('tab')).toHaveAttribute('aria-selected', 'true');
      // Its close button is named for it and sits over the tab's right end, on top.
      const closeBtn = page
        .getByTestId('work-tabs')
        .getByRole('button', { name: /^Close Tidy the release notes/ });
      await expect(closeBtn).toHaveAttribute('data-testid', `close-tab-${task.sid}`);
      // Measured once the new tab has grown to its width (it animates in).
      await expect(async () => {
        const tb = (await tab.getByRole('tab').boundingBox())!;
        const cb = (await closeBtn.boundingBox())!;
        expect(cb.x).toBeGreaterThan(tb.x + tb.width / 2);
        expect(cb.x + cb.width).toBeLessThanOrEqual(tb.x + tb.width);
        expect(cb.y).toBeGreaterThanOrEqual(tb.y);
        expect(cb.y + cb.height).toBeLessThanOrEqual(tb.y + tb.height);
      }).toPass();
      expect(
        await closeBtn.evaluate((el) => {
          const r = el.getBoundingClientRect();
          return document.elementFromPoint(r.x + r.width / 2, r.y + r.height / 2)?.closest('button') === el;
        }),
      ).toBe(true);

      const tabs = page.getByTestId('work-tabs');
      const orchestratorTab = tabs.getByRole('tab', { name: 'Orchestrator' });
      const viewport = tabs.locator('.sy-tab-viewport');
      const left = tabs.getByRole('button', { name: 'Scroll tabs left' });
      const right = tabs.getByRole('button', { name: 'Scroll tabs right' });
      await expect(right).toBeHidden();
      // Narrow the row until the tabs overflow their viewport by 20px, whatever else the
      // row holds beside them (New session, the fleet meter).
      await tabs.evaluate((el) => {
        const vp = el.querySelector('.sy-tab-viewport') as HTMLElement;
        const track = el.querySelector('.sy-tab-viewport > div') as HTMLElement;
        const spare = vp.clientWidth - track.offsetWidth;
        el.style.width = `${el.getBoundingClientRect().width - spare - 20}px`;
      });
      await expect(tabs.locator('button[aria-label="Scroll tabs right"]')).toBeAttached();
      await viewport.evaluate((el) => { el.scrollLeft = 0; });
      await expect(right).toBeVisible();
      await expect(left).toBeHidden();
      await expect(viewport).toHaveCSS('scrollbar-width', 'none');
      await expect(viewport).toHaveCSS('overflow-y', 'hidden');
      const execBoxBefore = (await orchestratorTab.boundingBox())!;
      await right.click();
      await expect(right).toBeHidden();
      await expect(left).toBeVisible();
      await expect(orchestratorTab).toBeVisible();
      const execBoxAfter = (await orchestratorTab.boundingBox())!;
      const leftBox = (await left.boundingBox())!;
      const viewportBox = (await viewport.boundingBox())!;
      expect(execBoxAfter.x).toBeCloseTo(execBoxBefore.x, 1);
      expect(leftBox.x).toBeGreaterThanOrEqual(execBoxAfter.x + execBoxAfter.width - 1);
      expect(leftBox.x + leftBox.width).toBeLessThanOrEqual(viewportBox.x + 1);
      await left.click();
      await expect(left).toBeHidden();
      await expect(right).toBeVisible();
      await expect(tab.getByRole('tab')).toHaveAttribute('aria-selected', 'true');
      await tabs.evaluate((el) => { el.style.removeProperty('width'); });
      await expect(right).toBeHidden();

      const strip = page.getByTestId('session-strip');
      await expect(strip).toContainText('GOAL');
      await expect(strip).toContainText('Tidy the release notes');
      await expect(strip).toContainText(/Waiting for (your )?input/);
      await expect(strip.locator('[data-control="ASKING"]')).toBeVisible();

      // Take control and hand back.
      const take = strip.getByTestId('take-control');
      await take.click();
      await expect(take).toHaveAttribute('aria-pressed', 'true');
      await expect(strip.locator('[data-control="YOU"]')).toBeVisible();
      await take.click();
      await expect(take).toHaveAttribute('aria-pressed', 'false');

      // Hold: the hub places a session hold; it shows in the rail, released from the strip.
      await strip.getByTestId('session-hold-btn').click();
      await expect(rail(page).locator('[data-hold]:not([data-leaving] *)').filter({ hasText: task.sid })).toBeVisible();
      await expect(
        strip.locator('[data-control="HELD"], [data-control="ASKING"]').first(),
      ).toBeVisible();
      await strip.getByTestId('session-release-hold').click();
      await expect(rail(page).locator('[data-hold]:not([data-leaving] *)').filter({ hasText: task.sid })).toHaveCount(0);

      // Deep link survives a reload, then the tab closes back to the orchestrator.
      await page.reload();
      await expect(page.getByTestId('session-strip')).toContainText('Tidy the release notes');
      await page.getByTestId(`close-tab-${task.sid}`).click();
      await expect(page).toHaveURL(/\/work$/);
      await expect(
        page.getByTestId('work-tabs').locator(`[data-tab="${task.sid}"]`),
      ).toHaveCount(0);
    } finally {
      await cancel(page, task.id);
    }
  });

  test('Decisions: every item opens the one dialog; it walks the queue and answering moves on', async ({
    page,
  }) => {
    const env = loadEnv();
    await signIn(page, env);
    const sid = await askFromOrchestrator(page);

    // The rail lists it as the shared compact item; the left pane carries none.
    const item = rail(page).locator(`[data-testid="decision-item"][data-question="${sid}"]`);
    await expect(item).toContainText(QUESTION);
    await expect(page.locator('aside[aria-label="Work Queue"] [data-decision]')).toHaveCount(0);

    // The rail item opens the dialog on that question, with its position in the queue.
    await item.click();
    const dialog = page.getByTestId('questions-panel');
    await expect(dialog).toBeVisible();
    const card = dialog.getByTestId('questions-detail').getByTestId('question-card');
    await expect(card).toHaveAttribute('data-question', sid);
    await expect(dialog.getByTestId('decisions-position')).toHaveText(/\d+ of \d+/);
    await expect(dialog.locator(`[data-queue-item="${sid}"]`)).toHaveAttribute(
      'aria-current',
      'step',
    );
    // Esc closes and focus goes back to the item we came from.
    await page.keyboard.press('Escape');
    await expect(dialog).toBeHidden();
    await expect(item).toBeFocused();

    // The card in the asking chat stays; its Ask about this opens the same dialog with the side conversation.
    const chat = page.locator('[data-testid="chat-view"]');
    await chat
      .getByTestId('question-card')
      .filter({ hasText: QUESTION })
      .getByTestId('question-ask')
      .click();
    await expect(dialog.getByTestId('side-conversation')).toBeVisible();
    await expect(
      dialog.getByTestId('questions-detail').getByTestId('question-card'),
    ).toHaveAttribute('data-question', sid);
    await page.keyboard.press('Escape'); // closes the side conversation first
    await expect(dialog.getByTestId('side-conversation')).toHaveCount(0);

    // The header count opens it too; answering moves on (or says All caught up and closes).
    await page.getByTestId('questions-close').click();
    await page.getByTestId('decisions-count').click();
    await dialog.locator(`[data-queue-item="${sid}"]`).click();
    await dialog.getByTestId('questions-detail').getByTestId('question-option-option_2').click();
    await expect(
      dialog.getByTestId('questions-detail').locator(`[data-question="${sid}"]`),
    ).toHaveCount(0, { timeout: 5000 });
    await expect(
      chat
        .getByTestId('assistant-message')
        .filter({ hasText: 'The user chose: "No, keep the strict exit criteria"' }),
    ).toBeVisible();
    if (await dialog.isVisible()) await page.keyboard.press('Escape');
  });

  test('Work: board with lanes and columns, review panel, board/list toggle', async ({ page }) => {
    const env = loadEnv();
    await signIn(page, env, '/plan');
    const task = await dispatchWaiting(
      page,
      env,
      'Write the migration guide\n- cover the new config keys\n- link the changelog',
    );
    try {
      const board = page.getByTestId('work-board');
      await expect(board.locator('[data-column]')).toHaveText([
        /Queued/,
        /Running/,
        /Awaiting decision/,
        /Review/,
        /Done/,
      ]);
      await expect(board.locator('[data-lane="Expedite"]')).toBeVisible();
      const card = board.locator(`[data-card="${task.sid}"]`);
      await expect(card).toContainText('Write the migration guide');
      await card.click();
      await expect(page).toHaveURL(new RegExp(`/plan/${task.sid}$`));
      const panel = page.locator('aside[aria-label="Review"]').getByTestId('review-panel');
      await expect(panel).toContainText('Write the migration guide');
      await expect(panel).toContainText('cover the new config keys');
      await expect(panel).toContainText('Receipts vs acceptance');
      // Acceptance comes from the hub: the prompt's bullets (no ka issue linked).
      await expect(panel.getByTestId('acceptance-source')).toHaveText(
        'Asked for (from the prompt)',
      );
      await expect(panel.getByTestId('acceptance').locator('li')).toHaveCount(2);

      // Expedite moves the card into the Expedite lane, and it is kept on the hub: it
      // survives a reload (and any other client sees it).
      await panel.getByTestId('toggle-expedite').click();
      await expect(
        board.locator('[data-lane="Expedite"]').locator(`[data-card="${task.sid}"]`),
      ).toBeVisible();
      const reviews = await api<{
        reviews: Array<{ task_id?: string; expedite: boolean; sid: string }>;
      }>(page, 'GET', '/api/reviews');
      expect(reviews.reviews.find((r) => r.task_id === task.id)).toMatchObject({
        expedite: true,
        sid: expect.stringMatching(/^rv[0-9a-z]{5,12}$/),
      });
      await page.reload();
      await expect(
        board.locator('[data-lane="Expedite"]').locator(`[data-card="${task.sid}"]`),
      ).toBeVisible();
      await expect(panel.getByTestId('toggle-expedite')).toHaveText(/Remove from Expedite/);
      await expect(panel.getByTestId('toggle-expedite')).toHaveAttribute('aria-pressed', 'true');
      await panel.getByTestId('toggle-expedite').click();
      await expect(
        board.locator('[data-lane="Expedite"]').locator(`[data-card="${task.sid}"]`),
      ).toHaveCount(0);
      expect(
        await page.evaluate(() =>
          Object.keys(localStorage).filter((k) => k.startsWith('syre.review')),
        ),
      ).toEqual([]);

      await page.getByTestId('view-list').click();
      await expect(page.getByTestId('work-list').locator(`[data-row="${task.sid}"]`)).toBeVisible();
      await page.keyboard.press('ControlOrMeta+b');
      await expect(page.getByTestId('work-board')).toBeVisible();
    } finally {
      await cancel(page, task.id);
    }
  });

  test('Work: a finished change waits in Review; Approve moves it to Done today', async ({
    page,
  }) => {
    const env = loadEnv();
    await signIn(page, env, '/plan');
    // A git checkout for the agent to change (the mock touches a file and leaves it uncommitted).
    const repo = fs.mkdtempSync(path.join(env.reposDir, 'review-'));
    try {
      const git = (...args: string[]) =>
        execFileSync('git', ['-C', repo, ...args], { stdio: 'ignore' });
      git('init', '-q', '-b', 'main');
      git('config', 'user.email', 'e2e@example.invalid');
      git('config', 'user.name', 'e2e');
      fs.writeFileSync(path.join(repo, 'README.md'), '# demo\n');
      git('add', 'README.md');
      git('commit', '-qm', 'init');
      const res = await api<{ task_id: string }>(page, 'POST', '/api/tasks', {
        worker_selector: { worker_id: env.workerId },
        agent: 'mock',
        repo_path: repo,
        use_checkout: true,
        branch: 'syre/e2e-review',
        prompt: 'Add the changelog entry\n- mention the new modes\nTOUCH_FILE=CHANGELOG.md',
        mode: 'oneshot',
        // A direct session: an Orchestrator dispatch to a chat-capable account (the mock)
        // runs as an agent chat, and this needs the mock's scripted terminal session.
        origin: 'direct',
      });
      let sid = '';
      await expect
        .poll(async () => {
          const t = await api<{ task_sid: string; status: string }>(
            page,
            'GET',
            `/api/tasks/${res.task_id}`,
          );
          sid = t.task_sid;
          return t.status;
        })
        .toBe('completed');
      const board = page.getByTestId('work-board');
      const card = board.locator(`[data-card="${sid}"]`);
      const column = () =>
        card.evaluate((el) => el.closest('[role="cell"]')?.getAttribute('data-cell') ?? '');
      await expect.poll(column).toBe('review');
      // A review is a decision item: the card opens the shared dialog with the review body.
      await card.click();
      const dialog = page.getByTestId('questions-panel');
      const panel = dialog.getByTestId('decision-review').getByTestId('review-panel');
      await expect(panel).toContainText('mention the new modes');
      await expect(panel.getByTestId('review-receipts')).toContainText('CHANGELOG.md');
      // No remote: defaults to direct local-only merge.
      await expect(panel.getByTestId('review-delivery-action')).toContainText('local only');
      await panel.getByTestId('review-approve').click();
      await expect(panel.getByTestId('review-message')).toContainText('Approved');
      await expect(panel.getByTestId('review-message')).toContainText('local only');
      await expect.poll(column).toBe('done');
      if (await dialog.isVisible()) await page.keyboard.press('Escape');

      // The decision and delivery outcome are kept on the hub across a reload.
      await page.reload();
      await expect.poll(column).toBe('done');
      await card.click();
      const aside = page.locator('aside[aria-label="Review"]').getByTestId('review-panel');
      await expect(aside.getByTestId('review-decision')).toContainText('Approved');
      await expect(aside.getByTestId('review-decision')).toContainText('local only');
      await expect(aside.getByTestId('review-approve')).toHaveCount(0);
    } finally {
      await fs.promises.rm(repo, { recursive: true, force: true, maxRetries: 20, retryDelay: 250 });
    }
  });

  test('Work: Approve in direct mode pushes to a local bare remote; pr_merge without forge shows compare URL text', async ({
    page,
  }) => {
    const env = loadEnv();
    await signIn(page, env, '/plan');
    const base = fs.mkdtempSync(path.join(env.reposDir, 'delivery-'));
    const bare = path.join(base, 'origin.git');
    const repoDirect = path.join(base, 'repo-direct');
    const repoPR = path.join(base, 'repo-pr');
    let repoDirectId = '';
    let repoPRId = '';
    try {
      fs.mkdirSync(bare, { recursive: true });
      fs.mkdirSync(repoDirect, { recursive: true });
      fs.mkdirSync(repoPR, { recursive: true });
      const gitIn = (dir: string, ...args: string[]) =>
        execFileSync('git', ['-C', dir, ...args], { encoding: 'utf8' }).trim();

      gitIn(bare, 'init', '--bare', '-b', 'main');
      gitIn(repoDirect, 'init', '-b', 'main');
      gitIn(repoDirect, 'config', 'user.email', 'e2e@example.invalid');
      gitIn(repoDirect, 'config', 'user.name', 'e2e');
      fs.writeFileSync(path.join(repoDirect, 'README.md'), '# direct\n');
      gitIn(repoDirect, 'add', 'README.md');
      gitIn(repoDirect, 'commit', '-qm', 'init');
      gitIn(repoDirect, 'remote', 'add', 'origin', bare);
      gitIn(repoDirect, 'push', '-u', 'origin', 'main');

      const createdDirect = await api<{ id: string }>(page, 'POST', '/api/projects/p00000/repos', {
        name: 'e2e-direct',
        remote_url: bare,
        default_branch: 'main',
        delivery_mode: 'direct',
        merge_style: 'squash',
      });
      repoDirectId = createdDirect.id;

      const directTask = await api<{ task_id: string }>(page, 'POST', '/api/tasks', {
        worker_selector: { worker_id: env.workerId },
        repo_id: repoDirectId,
        agent: 'mock',
        repo_path: repoDirect,
        use_checkout: true,
        branch: 'syre/e2e-direct',
        prompt: 'Direct delivery test\nTOUCH_FILE=DIRECT.md',
        mode: 'oneshot',
        // A direct session: an Orchestrator dispatch to a chat-capable account (the mock)
        // runs as an agent chat, and this needs the mock's scripted terminal session.
        origin: 'direct',
      });
      let directSid = '';
      await expect
        .poll(async () => {
          const t = await api<{ task_sid: string; status: string }>(
            page,
            'GET',
            `/api/tasks/${directTask.task_id}`,
          );
          directSid = t.task_sid;
          return t.status;
        })
        .toBe('completed');

      const board = page.getByTestId('work-board');
      const directCard = board.locator(`[data-card="${directSid}"]`);
      await expect(directCard).toBeVisible();
      await directCard.click();
      const dialog = page.getByTestId('questions-panel');
      const panel = dialog.getByTestId('decision-review').getByTestId('review-panel');
      await expect(panel.getByTestId('review-delivery-action')).toContainText(
        'Approve → squash-merge into main and push',
      );
      await panel.getByTestId('review-approve').click();
      await expect(panel.getByTestId('review-message')).toContainText(
        'pushed to origin/main; your local main is behind — pull when ready',
      );
      if (await dialog.isVisible()) await page.keyboard.press('Escape');

      // Confirm the file actually landed on the bare remote's main branch,
      // while the user's primary checkout on main was left untouched.
      expect(gitIn(bare, 'ls-tree', '-r', '--name-only', 'main')).toContain('DIRECT.md');
      expect(fs.existsSync(path.join(repoDirect, 'DIRECT.md'))).toBe(false);

      // Now verify the panel text in pr_merge mode with no forge credential.
      gitIn(repoPR, 'init', '-b', 'main');
      gitIn(repoPR, 'config', 'user.email', 'e2e@example.invalid');
      gitIn(repoPR, 'config', 'user.name', 'e2e');
      fs.writeFileSync(path.join(repoPR, 'README.md'), '# pr\n');
      gitIn(repoPR, 'add', 'README.md');
      gitIn(repoPR, 'commit', '-qm', 'init');
      gitIn(repoPR, 'remote', 'add', 'origin', bare);

      const createdPR = await api<{ id: string }>(page, 'POST', '/api/projects/p00000/repos', {
        name: 'e2e-pr-merge',
        remote_url: `${bare}#pr`,
        default_branch: 'main',
        delivery_mode: 'pr_merge',
        merge_style: 'squash',
      });
      repoPRId = createdPR.id;

      const prTask = await api<{ task_id: string }>(page, 'POST', '/api/tasks', {
        worker_selector: { worker_id: env.workerId },
        repo_id: repoPRId,
        agent: 'mock',
        repo_path: repoPR,
        use_checkout: true,
        branch: 'syre/e2e-pr',
        prompt: 'PR merge panel test\nTOUCH_FILE=PRMERGE.md',
        mode: 'oneshot',
        // A direct session: an Orchestrator dispatch to a chat-capable account (the mock)
        // runs as an agent chat, and this needs the mock's scripted terminal session.
        origin: 'direct',
      });
      let prSid = '';
      await expect
        .poll(async () => {
          const t = await api<{ task_sid: string; status: string }>(
            page,
            'GET',
            `/api/tasks/${prTask.task_id}`,
          );
          prSid = t.task_sid;
          return t.status;
        })
        .toBe('completed');

      const prCard = board.locator(`[data-card="${prSid}"]`);
      await expect(prCard).toBeVisible();
      await prCard.click();
      const prPanel = dialog.getByTestId('decision-review').getByTestId('review-panel');
      await expect(prPanel.getByTestId('review-delivery-action')).toContainText(
        'Approve → push branch and show compare URL (no forge credential)',
      );
      if (await dialog.isVisible()) await page.keyboard.press('Escape');
    } finally {
      if (repoDirectId)
        await api(page, 'DELETE', `/api/projects/p00000/repos/${repoDirectId}`).catch(
          () => undefined,
        );
      if (repoPRId)
        await api(page, 'DELETE', `/api/projects/p00000/repos/${repoPRId}`).catch(() => undefined);
      // Retried: on Windows a git the machine ran in these checkouts can still be exiting.
      await fs.promises.rm(base, { recursive: true, force: true, maxRetries: 20, retryDelay: 250 });
    }
  });

  test('Fleet: machine rows with sessions, load strips over the range picker (12h default), the queue', async ({
    page,
  }) => {
    const env = loadEnv();
    await signIn(page, env, '/fleet');
    const task = await dispatchWaiting(page, env, 'Fleet row session');
    try {
      const row = page.getByTestId('fleet-machines').locator(`[data-machine="${env.workerSid}"]`);
      await expect(row.getByRole('heading', { name: env.workerName })).toBeVisible();
      await expect(row.locator('.sy-badge').first()).toHaveText(/^(OK|IDLE|FULL)$/);
      await expect(row.getByTestId('machine-load')).not.toBeEmpty();
      for (const name of ['Drain', 'Suspend', 'Details']) {
        await expect(row.getByRole('button', { name, exact: true })).toBeVisible();
      }
      // The session runs on its machine's row as a card with the spinner.
      const card = row.locator(`[data-session="${task.sid}"]`);
      await expect(card).toContainText('Fleet row session');
      await expect(card.locator('[data-spinner]')).toBeVisible();

      // The load strip follows the range picker.
      const strip = row.getByTestId('load-strip');
      await expect(strip).toHaveAttribute('aria-label', /last 12 hours/);
      const ranges = page.getByRole('radiogroup', { name: 'Load over the last' });
      await expect(ranges.locator('[data-range="12h"]')).toHaveAttribute('aria-checked', 'true');
      for (const [id, title] of [
        ['24h', '24 hours'],
        ['3d', '3 days'],
        ['1w', 'week'],
      ]) {
        await ranges.locator(`[data-range="${id}"]`).click();
        await expect(ranges.locator(`[data-range="${id}"]`)).toHaveAttribute(
          'aria-checked',
          'true',
        );
        await expect(ranges.locator('[aria-checked="true"]')).toHaveCount(1);
        await expect(strip).toHaveAttribute('aria-label', new RegExp(`last ${title}`));
        // 24h reads hourly roll-ups: one cell per hour.
        if (id === '24h') await expect(strip.locator('span')).toHaveCount(24);
      }
      // Retention is stated in plain words on the range label.
      await page.getByTestId('load-retention').hover();
      await expect(page.getByRole('tooltip')).toContainText(
        'every sample for 12 hours, hourly summaries for 30 days',
      );

      // Details asks the machine for its listening ports (not in heartbeats any more); the
      // hub itself listens on this machine, so there is at least one.
      await row.getByTestId(`machine-details-${env.workerSid}`).click();
      await expect(page.getByTestId('machine-ports')).toBeVisible();
      await expect(page.getByTestId('machine-ports')).toContainText('live');
      await page.keyboard.press('Escape');

      await expect(page.getByTestId('fleet-queue')).toContainText('Queue');
      // The session card opens the session in Command.
      await card.click();
      await expect(page).toHaveURL(new RegExp(`/work/${task.sid}$`));
    } finally {
      await cancel(page, task.id);
    }
  });

  test('Wall: tiles stream live sessions, layouts and pins; tiles stay where they are', async ({
    page,
  }) => {
    const env = loadEnv();
    await signIn(page, env);
    const a = await dispatchWaiting(page, env, 'Wall tile A');
    const b = await dispatchWaiting(page, env, 'Wall tile B');
    try {
      await page.goto(`${env.baseURL}/observe`);
      const grid = page.getByTestId('observe-grid');
      await expect(grid.locator(`[data-tile="${a.sid}"]`)).toBeVisible();
      await expect(grid.locator(`[data-tile="${b.sid}"]`)).toBeVisible();
      // The terminal streams into the tile.
      await expect(grid.locator(`[data-tile="${a.sid}"] .xterm`)).toBeVisible();

      await page.getByTestId(`pin-${b.sid}`).click();
      await page.getByTestId(`pin-${a.sid}`).click();
      await expect(page.getByTestId('observe-summary')).toContainText('pinned 2');
      const order = async () =>
        grid
          .locator('[data-tile]')
          .evaluateAll((els) => els.map((e) => e.getAttribute('data-tile')));
      const before = await order();
      expect(before.indexOf(b.sid)).toBeLessThan(before.indexOf(a.sid));

      // Tiles don't move when a session changes state.
      await api(page, 'POST', '/api/holds', { task_id: a.id });
      await expect(grid.locator(`[data-tile="${a.sid}"] [data-control="HELD"]`)).toBeVisible();
      expect(await order()).toEqual(before);

      // Moving is up to the user.
      await grid.getByRole('button', { name: `Move ${a.sid} earlier` }).click();
      await expect
        .poll(async () => {
          const after = await order();
          return after.indexOf(a.sid) < after.indexOf(b.sid);
        })
        .toBe(true);

      // Layouts: 1×2 shows two tiles per page and pages the rest.
      await page.locator('[data-layout="1x2"]').click();
      await expect(page.locator('[data-layout="1x2"]')).toHaveAttribute('aria-pressed', 'true');
      await expect(grid.locator('[data-tile]')).toHaveCount(2);
      await page.locator('[data-layout="3x3"]').click();
      await expect(page.getByTestId('observe-summary')).toContainText('9 per page');

      // Take control from a tile.
      const take = page.getByTestId(`take-control-${b.sid}`);
      await take.click();
      await expect(take).toHaveAttribute('aria-pressed', 'true');
      await take.click();

      await grid.getByTestId(`remove-${a.sid}`).click();
      await grid.getByTestId(`remove-${b.sid}`).click();
      await expect(page.getByTestId('observe-summary')).toContainText('pinned 0');
    } finally {
      await cancel(page, a.id);
      await cancel(page, b.id);
    }
  });

  test('Pause all is quiet and asks first (Cancel is the default); Resume needs no confirmation', async ({
    page,
  }) => {
    const env = loadEnv();
    await signIn(page, env, '/plan');
    await page.getByTestId('pause-everything').click();
    const dialog = page.getByRole('dialog', { name: 'Pause everything?' });
    await expect(dialog).toBeVisible();
    await expect(dialog.getByTestId('pause-cancel')).toBeFocused();
    await dialog.getByTestId('pause-cancel').click();
    await expect(page.getByTestId('fleet-state')).toHaveText('FLEET: RUNNING');

    await page.getByTestId('pause-everything').click();
    await page.getByTestId('pause-confirm').click();
    await expect(page.getByTestId('fleet-state')).toHaveText(/FLEET: PAUSED/);
    await page.getByTestId('resume-everything').click();
    await expect(page.getByTestId('fleet-state')).toHaveText('FLEET: RUNNING');
  });

  test('desktop keeps its compact sizes: the touch tokens stay off (SYR-9JXAV)', async ({
    page,
  }) => {
    const env = loadEnv();
    await signIn(page, env, '/work');
    const chat = page.locator('[data-testid="chat-view"]');
    const fs = await chat
      .getByTestId('composer-input')
      .evaluate((el) => getComputedStyle(el).fontSize);
    // fs-13.5 in the chat's own scale: the chat font size (14 px by default) over the
    // 13 px baseline.
    expect(parseFloat(fs)).toBeCloseTo((13.5 * 14) / 13, 3);
    const send = (await chat.getByTestId('send-button').boundingBox())!;
    expect(send.width).toBe(32);
    // An icon button (Settings is a 48px Activity Bar item, so use New session).
    const iconBtn = (await page.getByTestId('work-new').boundingBox())!;
    expect(iconBtn.height).toBe(30);
  });
});

test.describe('Mode UI (phone)', () => {
  test.afterEach(async () => {
    const env = loadEnv();
    await resumeFleetIfPaused(env.baseURL, env.adminToken);
    await deleteOrchestratorChats(env);
  });
  test.skip(({ isMobile }) => !isMobile, 'phone inbox');

  test('lands in the Decisions inbox; session detail has big controls; fleet is read-only', async ({
    page,
  }) => {
    const env = loadEnv();
    await signIn(page, env);
    await expect(page).toHaveURL(/\/inbox$/);
    await expect(page.getByTestId('mobile-banner')).toBeVisible();
    const task = await dispatchWaiting(page, env, 'Phone check task');
    try {
      await page.getByTestId('mobile-working').click();
      const line = page.locator(`[data-work-item="${task.sid}"]`);
      await expect(line.locator('[data-spinner]')).toBeVisible();
      await line.click();
      await expect(page).toHaveURL(new RegExp(`/inbox/${task.sid}$`));
      await expect(page.getByRole('heading', { level: 1 })).toContainText('Phone check task');
      const hold = page.getByTestId('mobile-hold');
      const box = await hold.boundingBox();
      expect(box!.height).toBeGreaterThanOrEqual(44);
      await hold.click();
      await expect(page.getByTestId('mobile-release')).toBeVisible();
      await expect(page.getByTestId('mobile-receipts')).toContainText('held task');
      await page.getByTestId('mobile-release').click();
      await expect(page.getByTestId('mobile-hold')).toBeVisible();

      await page.getByTestId('mobile-veto').click();
      const sheet = page.getByRole('dialog', { name: 'Veto: why?' });
      await sheet.getByRole('radio', { name: 'Not now' }).click();
      await sheet.getByTestId('mobile-veto-confirm').click();
      await expect(sheet).toBeHidden();

      await page.getByTestId('mobile-back').click();
      await expect(page).toHaveURL(/\/inbox$/);
      await page.getByTestId('mobile-fleet-link').click();
      await expect(
        page.getByTestId('mobile-fleet').locator(`[data-machine="${env.workerName}"]`),
      ).toBeVisible();
    } finally {
      await cancel(page, task.id);
    }
  });

  test('the emergency pause is a quiet link behind a confirm sheet with Cancel first', async ({
    page,
  }) => {
    const env = loadEnv();
    await signIn(page, env);
    const link = page.getByTestId('mobile-pause');
    await expect(link).toHaveText(/Emergency: pause everything/);
    expect((await link.boundingBox())!.height).toBeGreaterThanOrEqual(44);
    await link.click();
    const sheet = page.getByRole('dialog', { name: 'Pause everything?' });
    await expect(sheet.getByTestId('mobile-pause-cancel')).toBeFocused();
    await sheet.getByTestId('mobile-pause-cancel').click();
    await expect(sheet).toBeHidden();
    await expect(page.getByTestId('mobile-fleet-state')).toHaveText('FLEET: RUNNING');
  });

  test('nothing floats over the terminal quick keys after Take control (SYR-WKJM6)', async ({
    page,
  }) => {
    const env = loadEnv();
    await signIn(page, env);
    const task = await dispatchWaiting(page, env, 'Phone quick keys task');
    try {
      await page.goto(`${env.baseURL}/work/${task.sid}`);
      await page.getByTestId('take-control').click();
      for (const name of ['Ctrl+C', 'Esc', 'Tab', 'Enter']) {
        const key = page.getByRole('button', { name, exact: true });
        await expect(key).toBeInViewport({ ratio: 1 });
        // The key itself must be what a tap at its centre hits.
        const topmost = await key.evaluate((el) => {
          const r = el.getBoundingClientRect();
          const hit = document.elementFromPoint(r.left + r.width / 2, r.top + r.height / 2);
          return hit === el || el.contains(hit);
        });
        expect(topmost, `${name} key is covered`).toBe(true);
      }
    } finally {
      await cancel(page, task.id);
    }
  });

  test('touch sizing: 16px type, 44px composer and session controls along the bottom (SYR-9JXAV)', async ({
    page,
  }) => {
    const env = loadEnv();
    await signIn(page, env, '/work');
    const chat = page.locator('[data-testid="chat-view"]');
    // 16px fields, so iOS doesn't zoom in on focus.
    const fs = await chat
      .getByTestId('composer-input')
      .evaluate((el) => getComputedStyle(el).fontSize);
    expect(parseFloat(fs)).toBeGreaterThanOrEqual(16);
    const targets = [chat.getByTestId('send-button')];
    if ((await chat.getByTestId('mic-button').count()) > 0)
      targets.push(chat.getByTestId('mic-button'));
    for (const t of targets) {
      const box = (await t.boundingBox())!;
      expect(box.width).toBeGreaterThanOrEqual(44);
      expect(box.height).toBeGreaterThanOrEqual(44);
    }

    const task = await dispatchWaiting(page, env, 'Phone sizing task');
    try {
      await page.goto(`${env.baseURL}/work/${task.sid}`);
      // The session's actions sit along the bottom, in thumb reach, every one 44px.
      const bar = page.getByTestId('session-actions');
      await expect(bar.getByTestId('take-control')).toBeVisible();
      const barBox = (await bar.boundingBox())!;
      expect(barBox.y + barBox.height).toBeGreaterThan(844 - 4);
      const close = page.getByTestId(`close-tab-${task.sid}`);
      // Polled: a session's tab pops in (scaled up from 0.96) right after it opens.
      for (const b of [bar.getByTestId('take-control'), bar.getByTestId('pin-to-observe'), close]) {
        await expect.poll(async () => (await b.boundingBox())!.width).toBeGreaterThanOrEqual(44);
        await expect.poll(async () => (await b.boundingBox())!.height).toBeGreaterThanOrEqual(44);
      }
    } finally {
      await cancel(page, task.id);
    }
  });

  test('a decision item opens the dialog as a full-screen sheet; answering moves on', async ({
    page,
  }) => {
    const env = loadEnv();
    await signIn(page, env, '/work');
    const sid = await askFromOrchestrator(page);
    await page.goto(`${env.baseURL}/inbox`);
    const item = page.locator(`[data-testid="mobile-decisions"] [data-question="${sid}"]`);
    expect((await item.boundingBox())!.height).toBeGreaterThanOrEqual(44);
    await item.click();
    const panel = page.getByTestId('questions-panel');
    await expect(panel).toBeInViewport();
    // A full-screen sheet once its entrance animation settles.
    await expect.poll(async () => (await panel.boundingBox())!.width).toBeGreaterThanOrEqual(389);
    await expect.poll(async () => (await panel.boundingBox())!.height).toBeGreaterThanOrEqual(840);
    const card = panel.getByTestId('questions-detail').getByTestId('question-card');
    await expect(card).toHaveAttribute('data-question', sid);
    await card.getByTestId('question-option-option_1').click();
    await expect(
      panel.getByTestId('questions-detail').locator(`[data-question="${sid}"]`),
    ).toHaveCount(0, { timeout: 5000 });
    if (await panel.isVisible())
      await panel
        .getByTestId('questions-close')
        .click()
        .catch(() => undefined);
    await expect(
      page.locator(`[data-testid="mobile-decisions"] [data-question="${sid}"]`),
    ).toHaveCount(0);
  });
});
