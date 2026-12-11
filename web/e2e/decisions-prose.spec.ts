import fs from 'node:fs';
import path from 'node:path';
import type { Locator, Page } from '@playwright/test';
import { type Api, expect, newChat, test } from './fixtures';

/**
 * Prose questions in the Decisions dialog. The mock engine ends its turn by repeating what
 * it was sent, so a message that closes on an ask becomes a prose question of that shape:
 * a confirm (Go ahead, No), a choice (one button per alternative) and an open question
 * (the typed answer leads, plus You decide). Desktop: the queue by project, the three
 * cards, the keys, and "Go ahead on all N confirms". Phone: one decision as a full screen
 * with its actions pinned at the bottom. Set SYRE_SHOTS_DIR to save screenshots.
 */

const tag = Date.now().toString(36);
const CONFIRM = `Should I implement the retry fix in the upload worker (${tag})?`;
const CONFIRM_2 = `Should I push the branch and open the PR (${tag})?`;
const CHOICE = `Which store should I use for the rate limiter (${tag})?`;
const OPEN = `What should the empty board say (${tag})?`;

const ASKS = [
  `The retry fix is ready. I recommend touching only upload/worker.go and one test. ${CONFIRM}`,
  `The limiter needs a store. ${CHOICE}\n\n1. Redis, shared across hub replicas (recommended)\n2. In-process token bucket\n3. SQLite table with a sweep`,
  `The board is done except for its empty state. ${OPEN}`,
  `The branch is green. I recommend a draft PR against main. ${CONFIRM_2}`,
];

interface QuestionRow {
  id: string;
  sid: string;
  prompt: string;
  status: string;
  answer?: { option_id?: string; text?: string };
}

async function shot(page: Page, name: string): Promise<void> {
  const dir = process.env['SYRE_SHOTS_DIR'];
  if (!dir) return;
  fs.mkdirSync(dir, { recursive: true });
  // Past the detail's entrance and the queue row's highlight.
  await page.waitForTimeout(450);
  await page.screenshot({ path: path.join(dir, `${name}.png`) });
}

async function questions(api: Api): Promise<QuestionRow[]> {
  const all = (await api<{ questions: QuestionRow[] }>('GET', '/api/questions?status=all')).questions;
  return all.filter((q) => q.prompt.includes(tag));
}

async function find(api: Api, prompt: string): Promise<QuestionRow> {
  const q = (await questions(api)).find((x) => x.prompt === prompt);
  expect(q, prompt).toBeTruthy();
  return q!;
}

/** Each ask in its own chat: a chat's next turn would close the question before it. */
async function ask(page: Page, api: Api): Promise<void> {
  for (const text of ASKS) {
    const chat = await newChat(page);
    await chat.getByTestId('composer-input').fill(text);
    await chat.getByTestId('send-button').click();
    const prompt = [CONFIRM, CHOICE, OPEN, CONFIRM_2].find((p) => text.includes(p))!;
    await expect.poll(async () => (await questions(api)).some((q) => q.prompt === prompt), { timeout: 20_000 }).toBe(true);
  }
}

function detailCard(panel: Locator): Locator {
  return panel.getByTestId('questions-detail').getByTestId('question-card');
}

test.describe('Decisions: prose questions', () => {
  test.afterEach(async ({ api }) => {
    for (const q of await questions(api)) {
      if (q.status === 'open') await api('POST', `/api/questions/${q.id}/dismiss`, {}).catch(() => undefined);
    }
  });

  test('desktop: the queue, the three kinds of card, the keys and the confirm batch', async ({ page, api, isMobile }) => {
    test.skip(isMobile, 'the two-pane dialog');
    test.setTimeout(120_000);
    await page.goto('/work');
    await expect(page.locator('[data-testid="chat-view"]')).toBeVisible();
    await ask(page, api);
    const confirm = await find(api, CONFIRM);
    const choice = await find(api, CHOICE);
    const open = await find(api, OPEN);

    await page.getByTestId('decisions-rail').locator(`[data-question="${confirm.sid}"]`).click();
    const panel = page.getByTestId('questions-panel');
    await expect(panel).toBeVisible();
    const card = detailCard(panel);

    // The dialog keeps one size whatever it shows.
    const size = async () => {
      const box = (await panel.boundingBox())!;
      return [Math.round(box.width), Math.round(box.height)];
    };
    // Once its entrance has played.
    await panel.evaluate((el) => Promise.all(el.closest('[role="dialog"]')!.getAnimations().map((a) => a.finished)));
    const fixed = await size();
    expect(fixed).toEqual([1180, 740]);

    // Confirm: the recommendation quoted, one primary, No beside it, the side chat on the row.
    await expect(card).toHaveAttribute('data-question', confirm.sid);
    await expect(card.getByTestId('question-kind')).toHaveText(/Confirm/);
    await expect(card.getByTestId('question-title')).toHaveText(CONFIRM);
    await expect(card.getByTestId('question-recommendation')).toContainText('recommends');
    await expect(card.getByTestId('question-recommendation')).toContainText('touching only upload/worker.go and one test');
    await expect(card.getByTestId('question-option-go_ahead')).toHaveText(/Go ahead/);
    await expect(card.getByTestId('question-option-no')).toHaveText(/No/);
    await expect(card.getByTestId('question-action-row').getByTestId('question-discuss')).toBeVisible();
    await expect(card.getByTestId('question-reply-input')).toBeVisible();
    await expect(card.getByTestId('question-context')).toBeHidden();
    await expect(panel.getByTestId('decisions-need')).toHaveText(/\d+ need you/);
    await expect(panel.getByTestId('decisions-position')).toHaveText(/\d+ of \d+/);
    const row = panel.locator(`[data-queue-item="${confirm.sid}"]`);
    await expect(row).toHaveAttribute('aria-current', 'true');
    await expect(row).toContainText('confirm');
    await expect(row).toContainText(/waiting/);
    await shot(page, 'decisions-confirm-dark-1440');
    await card.getByTestId('question-context-toggle').click();
    await expect(card.getByTestId('question-context')).toContainText('The retry fix is ready');
    expect(await size()).toEqual(fixed);

    // Choice: one button per alternative, as the agent wrote it; the recommended one marked.
    await panel.locator(`[data-queue-item="${choice.sid}"]`).click();
    await expect(card).toHaveAttribute('data-question', choice.sid);
    await expect(card.getByTestId('question-kind')).toHaveText(/Choice/);
    await expect(card.getByTestId('question-option-option_1')).toContainText('Redis, shared across hub replicas');
    await expect(card.getByTestId('question-option-option_1')).toContainText('Recommended by');
    await expect(card.getByTestId('question-option-option_2')).toContainText('In-process token bucket');
    await expect(card.getByTestId('question-option-option_3')).toContainText('SQLite table with a sweep');
    expect(await size()).toEqual(fixed);
    await shot(page, 'decisions-choice-dark-1440');

    // Open: the typed answer leads; You decide is there for when you have no opinion.
    await panel.locator(`[data-queue-item="${open.sid}"]`).click();
    await expect(card).toHaveAttribute('data-question', open.sid);
    await expect(card.getByTestId('question-kind')).toHaveText(/Question/);
    await expect(card.getByTestId('question-option-you_decide')).toHaveText(/You decide/);
    await expect(card.getByTestId('question-reply-send')).toBeVisible();
    expect(await size()).toEqual(fixed);
    await shot(page, 'decisions-open-dark-1440');

    // Light theme.
    await panel.locator(`[data-queue-item="${confirm.sid}"]`).click();
    await expect(card).toHaveAttribute('data-question', confirm.sid);
    await page.evaluate(() => document.documentElement.setAttribute('data-theme', 'light'));
    await shot(page, 'decisions-confirm-light-1440');
    await panel.locator(`[data-queue-item="${choice.sid}"]`).click();
    await expect(card).toHaveAttribute('data-question', choice.sid);
    await shot(page, 'decisions-choice-light-1440');
    await page.evaluate(() => document.documentElement.removeAttribute('data-theme'));

    // The batch lists the confirms and sends nothing until asked.
    await panel.getByTestId('decisions-batch-open').click();
    const batch = panel.getByTestId('decisions-batch');
    await expect(batch.getByTestId('batch-row')).toHaveCount(2);
    await expect(batch).toContainText(CONFIRM);
    await expect(batch).toContainText(CONFIRM_2);
    expect(await size()).toEqual(fixed);
    await shot(page, 'decisions-batch-dark-1440');
    await batch.getByTestId('batch-cancel').click();
    expect((await find(api, CONFIRM_2)).status).toBe('open');

    // Keys: typing in the field is only text; K and J move; Enter is the primary.
    await panel.locator(`[data-queue-item="${open.sid}"]`).click();
    await expect(card).toHaveAttribute('data-question', open.sid);
    await card.getByTestId('question-reply-input').fill('njd1');
    await expect(card).toHaveAttribute('data-question', open.sid);
    expect((await find(api, OPEN)).status).toBe('open');
    await card.getByTestId('question-reply-input').fill('');
    await card.getByTestId('question-title').click();
    await page.keyboard.press('k');
    await expect(card).not.toHaveAttribute('data-question', open.sid);
    await page.keyboard.press('j');
    await expect(card).toHaveAttribute('data-question', open.sid);
    await page.keyboard.press('Enter');
    await expect.poll(async () => (await find(api, OPEN)).answer?.option_id).toBe('you_decide');
    // Answered: the dialog moves on by itself.
    await expect(card).not.toHaveAttribute('data-question', open.sid, { timeout: 5000 });

    // Go ahead on the first confirm reaches the agent as Syre's composed reply.
    await panel.locator(`[data-queue-item="${confirm.sid}"]`).click();
    await expect(card).toHaveAttribute('data-question', confirm.sid);
    await card.getByTestId('question-option-go_ahead').click();
    await expect.poll(async () => (await find(api, CONFIRM)).answer?.option_id).toBe('go_ahead');
    await page.keyboard.press('Escape');
    await expect(panel).toBeHidden();
  });

  test('phone: the inbox lists it; one decision is the whole screen with its actions pinned at the bottom', async ({ page, api, isMobile }) => {
    test.skip(!isMobile, 'phone layout');
    test.setTimeout(120_000);
    await page.goto('/work');
    await expect(page.locator('[data-testid="chat-view"]')).toBeVisible();
    await ask(page, api);
    const confirm = await find(api, CONFIRM);

    await page.goto('/inbox');
    const list = page.getByTestId('mobile-decisions');
    const item = list.locator(`[data-question="${confirm.sid}"]`);
    await expect(item).toContainText(CONFIRM);
    await expect(item).toContainText('confirm');
    await expect(list.getByTestId('mobile-batch-open')).toHaveText(/Go ahead on all \d+ confirms…/);
    await item.scrollIntoViewIfNeeded();
    await shot(page, 'decisions-inbox-390');

    await item.click();
    const panel = page.getByTestId('questions-panel');
    await expect(panel).toBeInViewport();
    const card = detailCard(panel);
    await expect(card).toHaveAttribute('data-question', confirm.sid);
    await expect(panel.getByTestId('decisions-position-phone')).toHaveText(/\d+ of \d+/);
    await expect(panel.getByTestId('decisions-queue')).toBeHidden();

    // Pinned at the bottom: the primary across the width (56px), then No and Discuss first,
    // the typed answer, and three quiet links at least 44px tall.
    await panel.evaluate((el) => Promise.all(el.closest('[role="dialog"]')!.getAnimations().map((a) => a.finished)));
    const vp = page.viewportSize()!;
    const actions = card.getByTestId('question-actions');
    await expect.poll(async () => Math.round((await actions.boundingBox())!.y + (await actions.boundingBox())!.height)).toBe(vp.height);
    const primary = (await card.getByTestId('question-option-go_ahead').boundingBox())!;
    expect(primary.height).toBeGreaterThanOrEqual(56);
    expect(primary.width).toBeGreaterThan(vp.width - 40);
    const no = (await card.getByTestId('question-option-no').boundingBox())!;
    const discuss = (await card.getByTestId('question-discuss').boundingBox())!;
    expect(no.y).toBeGreaterThan(primary.y + primary.height - 1);
    expect(Math.round(discuss.y)).toBe(Math.round(no.y));
    await expect(card.getByTestId('question-discuss')).toHaveText(/Discuss first/);
    const field = (await card.getByTestId('question-reply-input').boundingBox())!;
    expect(field.y).toBeGreaterThan(no.y + no.height - 1);
    for (const id of ['question-snooze', 'question-delegate', 'question-dismiss']) {
      const link = (await card.getByTestId(id).boundingBox())!;
      expect(link.height, id).toBeGreaterThanOrEqual(44);
      expect(link.y, id).toBeGreaterThan(field.y + field.height - 1);
    }
    await shot(page, 'decisions-confirm-dark-390');
    await page.evaluate(() => document.documentElement.setAttribute('data-theme', 'light'));
    await shot(page, 'decisions-confirm-light-390');
    await page.evaluate(() => document.documentElement.removeAttribute('data-theme'));

    await card.getByTestId('question-option-go_ahead').click();
    await expect.poll(async () => (await find(api, CONFIRM)).answer?.option_id).toBe('go_ahead');
    await expect(card).not.toHaveAttribute('data-question', confirm.sid, { timeout: 5000 });
    await shot(page, 'decisions-next-dark-390');
    await panel.getByTestId('questions-close').click();
    await expect(panel).toBeHidden();
    await expect(list.locator(`[data-question="${confirm.sid}"]`)).toHaveCount(0);
  });
});
