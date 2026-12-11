import type { Locator, Page } from '@playwright/test';
import { type Api, expect, newChat, test } from './fixtures';

/**
 * Questions and steering (SYR-2Q0CH, PRD §5.8b) against the mock engine, which calls
 * Syre's ask_user over MCP like a real agent ("question"), forks its session for side
 * conversations and decides delegated questions as the orchestrator. Desktop and phone
 * (390px): answer via an option, via free text, after a side conversation, and by letting
 * the orchestrator decide.
 */

const QUESTION = 'Accept the shortened exit criteria on SYR-2Q0CH?';

async function send(chat: Locator, text: string): Promise<void> {
  await chat.getByTestId('composer-input').fill(text);
  await chat.getByTestId('send-button').click();
  // The newest bubble: an earlier Syre message can mention the same word.
  await expect(chat.getByTestId('user-bubble').filter({ hasText: text }).last()).toBeVisible();
}

/** Sends ASK_USER and returns the sid of the question card that appears in the chat. */
async function askQuestion(chat: Locator): Promise<string> {
  await send(chat, 'ASK_USER');
  const inline = chat.getByTestId('question-card').filter({ hasText: QUESTION });
  await expect(inline).toBeVisible();
  const sid = await inline.getAttribute('data-question');
  expect(sid).toMatch(/^q[0-9a-z]{5,12}$/);
  return sid!;
}

interface AccountRow {
  id: string;
  worker_online: boolean;
  fork?: boolean;
}

/**
 * Waits until the account's machine has reported that its agent can fork a session. A
 * side conversation asked before that goes to the orchestrator instead of a fork (the hub
 * reads the account's reported Fork flag; until the report it is unset).
 */
async function expectForkable(api: Api, accountId: 'mock' | 'mock2' = 'mock2'): Promise<void> {
  await expect
    .poll(
      async () =>
        (await api<{ accounts: AccountRow[] }>('GET', '/api/agents/accounts')).accounts.some(
          (a) => a.id === accountId && a.worker_online && a.fork === true,
        ),
      { timeout: 15_000 },
    )
    .toBe(true);
}

/**
 * Opens the Decisions dialog on the given question: from the mode header's count and the
 * dialog's queue, or on a phone (where one decision is the whole screen) from the card in
 * the asking chat.
 */
async function openQueue(page: Page, sid: string, isMobile = false): Promise<Locator> {
  const panel = page.getByTestId('questions-panel');
  if (isMobile) {
    await page.locator(`[data-testid="question-card"][data-question="${sid}"]`).getByTestId('question-open-queue').click();
    await expect(panel).toBeVisible();
    return panel;
  }
  await page.getByTestId('decisions-count').click();
  await expect(panel).toBeVisible();
  await panel.locator(`[data-queue-item="${sid}"]`).click();
  return panel;
}

/** Closes the Decisions dialog unless it already moved on and closed by itself. */
async function closeDialog(panel: Locator): Promise<void> {
  const close = panel.getByTestId('questions-close');
  if (await close.isVisible()) await close.click({ timeout: 3000 }).catch(() => undefined);
}

interface QuestionRow {
  sid: string;
  status?: string;
  delegation?: unknown;
  answer?: { by?: { actor: string } };
}

/**
 * Waits until the orchestrator's decision has reached the asking agent as the question's
 * answer. A timeout reports the question's delegation state, so a stall says which hop
 * (orchestrator turn, decision, delivery) it was stuck on.
 */
async function expectOrchestratorAnswered(api: Api, sid: string): Promise<void> {
  const find = async () =>
    (await api<{ questions: QuestionRow[] }>('GET', '/api/questions?status=all')).questions.find((x) => x.sid === sid);
  try {
    await expect.poll(async () => (await find())?.answer?.by?.actor, { timeout: 60_000 }).toBe('orchestrator');
  } catch (err) {
    const q = await find().catch(() => undefined);
    throw new Error(`${(err as Error).message}\nquestion ${sid}: status=${q?.status} delegation=${JSON.stringify(q?.delegation)}`, {
      cause: err,
    });
  }
}

function assistant(chat: Locator, text: string): Locator {
  return chat.getByTestId('assistant-message').filter({ hasText: text });
}

test.describe('Questions (mock engine)', () => {
  test.beforeEach(async ({ page }) => {
    await page.goto('/work');
    await expect(page.locator('[data-testid="chat-view"]')).toBeVisible();
  });

  test('answer via an option: the card explains the question; the agent gets the answer in-turn', async ({ page, isMobile }) => {
    const chat = await newChat(page);
    const sid = await askQuestion(chat);
    const panel = await openQueue(page, sid, isMobile);
    const card = panel.getByTestId('questions-detail').getByTestId('question-card');
    await expect(card).toHaveAttribute('data-question', sid);
    await expect(card.getByTestId('question-kind')).toHaveText(/Choice/);
    await expect(card.getByTestId('question-title')).toHaveText(QUESTION);
    await expect(card.getByTestId('question-context')).toContainText('requires a live phone run');
    await expect(card.getByTestId('question-context')).toContainText('Closing the epic waits on this');
    await expect(card.getByTestId('question-refs')).toContainText('SYR-2Q0CH');
    const yes = card.getByTestId('question-option-option_1');
    await expect(yes).toContainText('Recommended by');
    await expect(yes).toContainText('The mobile e2e covers the same flow');
    await expect(card.getByTestId('question-option-option_2')).toContainText('stays open until someone does the phone run');

    await card.getByTestId('question-option-option_2').click();
    await expect(card.getByTestId('question-receipt')).toContainText('Sent “No, keep the strict exit criteria”');
    // Answering moves the dialog on (to the next decision, or to All caught up).
    await expect(panel.getByTestId('questions-detail').locator(`[data-question="${sid}"]`)).toHaveCount(0, {
      timeout: 5000,
    });
    await closeDialog(panel);
    await expect(assistant(chat, 'Ask result: The user chose: "No, keep the strict exit criteria".')).toBeVisible();
  });

  test('answer with free text, using the keyboard to move through the queue', async ({ page, isMobile }) => {
    const chat = await newChat(page);
    const sid = await askQuestion(chat);
    const panel = await openQueue(page, sid, isMobile);
    const card = panel.getByTestId('questions-detail').getByTestId('question-card');
    await expect(card).toHaveAttribute('data-question', sid);
    if (!isMobile) {
      // j/k move the selection (other open questions may be queued) and come back.
      await page.keyboard.press('j');
      await page.keyboard.press('k');
      await panel.locator(`[data-queue-item="${sid}"]`).click();
    }
    // The typed answer is always there; a shortcut key typed in it is only text.
    await card.getByTestId('question-reply-input').fill('Do the phone run on Friday, then close');
    await card.getByTestId('question-reply-send').click();
    await expect(card.getByTestId('question-receipt')).toContainText('Sent “Do the phone run on Friday, then close”');
    if (isMobile) await closeDialog(panel);
    else if (await panel.isVisible()) await page.keyboard.press('Escape');
    await expect(panel).toBeHidden();
    await expect(assistant(chat, 'Ask result: The user answered: Do the phone run on Friday, then close')).toBeVisible();
  });

  test('side conversation with a fork of the agent, then answer with a summary', async ({ page, isMobile, api }) => {
    await expectForkable(api);
    const chat = await newChat(page);
    const sid = await askQuestion(chat);
    // "Discuss in a side chat" from the card in the chat opens the dialog on that question.
    await chat.getByTestId('question-card').filter({ hasText: QUESTION }).getByTestId('question-discuss').click();
    const panel = page.getByTestId('questions-panel');
    const thread = panel.getByTestId('side-conversation');
    await expect(thread).toBeVisible();
    await expect(panel.getByTestId('questions-detail').getByTestId('question-card')).toHaveAttribute('data-question', sid);
    await expect(thread.getByTestId('thread-pinned-options')).toContainText('No, keep the strict exit criteria');

    await thread.getByTestId('thread-input').fill('What is SYR-2Q0CH, why change the exit criteria, and why do you recommend Yes?');
    await thread.getByTestId('thread-send').click();
    await expect(thread.getByTestId('thread-user')).toContainText('why do you recommend Yes?');
    await expect(thread.getByTestId('thread-answer')).toContainText('read-only fork of');
    await expect(thread.getByTestId('thread-answerer')).toContainText('Read-only copy');
    // The original is still blocked on its question.
    await expect(chat.locator('[data-testid="status-pill"]:visible [data-status]').first()).toHaveAttribute('data-status', 'awaiting_decision');

    await expect(thread.getByTestId('thread-draft')).toContainText('Yes');
    await thread.getByTestId('thread-use-draft').click();
    await expect(thread.getByTestId('thread-receipt')).toContainText('with a summary of your side conversation', { timeout: 20_000 });
    if (isMobile && (await thread.isVisible())) await thread.getByTestId('thread-close').click(); // the sheet covers the header
    await closeDialog(panel);
    await expect(assistant(chat, 'Side conversation: The user asked what SYR-2Q0CH is')).toBeVisible();
  });

  test('let the orchestrator decide: a receipt with its reason, then the agent gets it', async ({ page, api, isMobile }) => {
    // The orchestrator's turn starts a fresh agent session and its MCP connection, then the
    // decision waits out the grace period: three hops that can each be slow on a loaded
    // machine. Give the whole test room so the 30s default never cuts the wait short.
    test.setTimeout(90_000);
    await api('PUT', '/api/questions/settings', { auto_delegate: [], delegation_grace_seconds: 1 });
    await api('POST', '/api/chats/orchestrator', {});
    const chat = await newChat(page);
    const sid = await askQuestion(chat);
    const panel = await openQueue(page, sid, isMobile);
    const card = panel.getByTestId('questions-detail').getByTestId('question-card');
    await card.getByTestId('question-delegate').click();
    // Handing it to the orchestrator moves the dialog on; the answer arrives in the chat.
    await expect(panel.getByTestId('questions-detail').locator(`[data-question="${sid}"]`)).toHaveCount(0, { timeout: 15_000 });
    await closeDialog(panel);
    await expectOrchestratorAnswered(api, sid);
    await expect(assistant(chat, "The orchestrator answered on the user's behalf")).toBeVisible();
  });
});

test.describe('Questions on a phone (390px)', () => {
  test.skip(({ isMobile }) => !isMobile, 'phone layout');
  test.beforeEach(async ({ page }) => {
    await page.goto('/work');
    await expect(page.locator('[data-testid="chat-view"]')).toBeVisible();
  });

  test('inbox, full-screen question, side-conversation sheet with pinned options, answer', async ({ page, api }) => {
    await expectForkable(api);
    const chat = await newChat(page);
    const sid = await askQuestion(chat);

    // The phone's inbox lists it; the item opens the dialog as a full-screen sheet.
    await page.getByTestId('back-to-inbox').click();
    await expect(page).toHaveURL(/\/inbox$/);
    await page.locator(`[data-testid="mobile-decisions"] [data-question="${sid}"]`).click();
    const panel = page.getByTestId('questions-panel');
    await expect(panel).toBeInViewport();
    // Full-screen question: the options are reachable.
    const card = panel.getByTestId('questions-detail').getByTestId('question-card');
    await expect(card).toHaveAttribute('data-question', sid);
    await expect(card.getByTestId('question-option-option_1')).toBeVisible();
    // The actions are pinned at the bottom, in thumb reach, while what is asked scrolls.
    await panel.evaluate((el) => Promise.all(el.closest('[role="dialog"]')!.getAnimations().map((a) => a.finished)));
    const actions = card.getByTestId('question-actions');
    await expect(actions).toBeInViewport({ ratio: 1 });
    const box = (await actions.boundingBox())!;
    expect(Math.round(box.y + box.height)).toBe(page.viewportSize()!.height);
    for (const id of ['question-snooze', 'question-delegate']) {
      expect((await card.getByTestId(id).boundingBox())!.height).toBeGreaterThanOrEqual(44);
    }
    await expect(panel.getByTestId('decisions-position-phone')).toHaveText(/\d+ of \d+/);

    await card.getByTestId('question-discuss').click();
    const sheet = panel.getByTestId('side-conversation');
    await expect(sheet).toBeVisible();
    const pinned = sheet.getByTestId('thread-pinned-options');
    await expect(pinned).toBeInViewport();
    await sheet.getByTestId('thread-input').fill('Why now?');
    await sheet.getByTestId('thread-send').click();
    await expect(sheet.getByTestId('thread-answer')).toContainText('read-only fork of');
    await expect(pinned).toBeInViewport();

    await pinned.getByTestId('thread-option-option_1').click();
    await expect(sheet.getByTestId('thread-receipt')).toContainText('Sent “Yes”', { timeout: 20_000 });
    if (await sheet.isVisible()) await sheet.getByTestId('thread-close').click().catch(() => undefined);
    await closeDialog(panel);
    await expect(page.locator(`[data-testid="mobile-decisions"] [data-question="${sid}"]`)).toHaveCount(0);
    // Back in the orchestrator chat, the agent got the answer.
    await page.goBack();
    await expect(page).toHaveURL(/\/work$/);
    await expect(assistant(chat, 'Side conversation:')).toBeVisible();
  });
});
