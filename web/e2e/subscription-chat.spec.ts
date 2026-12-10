import type { Locator, Page } from '@playwright/test';
import { type Api, expect, newChat, test } from './fixtures';

/**
 * Subscription-only acceptance flow (SYR-8Y5PS): chat with a logged-in agent CLI account and
 * no API key anywhere. syred runs with --enable-mock-driver and agent discovery disabled,
 * so the only subscriptions are the hub-seeded subscriptions "mock" and
 * "mock2" (one fleet-wide entry each, SYR-2Q6YJ); prompt directives drive the
 * scripted behaviour (see internal/worker/chat/mock.go).
 *
 * All tests share one hub and one syred. The HIT_LIMIT directive marks the mock account's
 * weekly window exhausted for later probes, so every test picks its account explicitly and
 * the usage-limit test copes with "mock" already being exhausted (CI retries). A used-up
 * window is only a warning (the turn still runs). Each usage-limit test ends by resetting
 * both accounts (resetMockLimits), so no later test or spec finds them used up.
 */

/** The visible status pill (header on desktop, under the header on mobile). */
function statusPill(chat: Locator): Locator {
  return chat.locator('[data-testid="status-pill"]:visible [data-status]').first();
}

/**
 * Records every status the pill shows from now on, so fast transitions (a short mock turn is
 * over in well under a second) are asserted from the DOM history instead of by racing polls.
 */
async function recordStatuses(page: Page): Promise<() => Promise<string[]>> {
  await page.evaluate(() => {
    const w = window as unknown as { __ksStatuses: string[]; __ksObs?: MutationObserver };
    w.__ksObs?.disconnect();
    w.__ksStatuses = [];
    const root = document.querySelector('[data-testid="chat-view"]')!;
    const note = (el: Element) => {
      const s = el.getAttribute('data-status');
      if (s && w.__ksStatuses[w.__ksStatuses.length - 1] !== s) w.__ksStatuses.push(s);
    };
    w.__ksObs = new MutationObserver((muts) => {
      for (const m of muts) {
        if (m.type === 'attributes') note(m.target as Element);
        m.addedNodes.forEach((n) => {
          if (n instanceof Element) {
            if (n.hasAttribute('data-status')) note(n);
            n.querySelectorAll('[data-status]').forEach(note);
          }
        });
      }
    });
    w.__ksObs.observe(root, {
      subtree: true,
      childList: true,
      attributes: true,
      attributeFilter: ['data-status'],
    });
  });
  return () =>
    page.evaluate(() => (window as unknown as { __ksStatuses: string[] }).__ksStatuses.slice());
}

async function send(chat: Locator, text: string): Promise<void> {
  const input = chat.getByTestId('composer-input');
  await input.fill(text);
  await chat.getByTestId('send-button').click();
  await expect(chat.getByTestId('user-bubble').filter({ hasText: text })).toBeVisible();
}

const MOCK_ACCOUNTS = ['mock', 'mock2'] as const;

/**
 * Undoes HIT_LIMIT on both mock accounts (the mock engine's RESET_LIMITS directive) and waits
 * until the hub has both usable again. A chat aimed at a used-up account runs on its healthy
 * sibling instead (provider substitution), which would send the reset to the wrong account,
 * so the sibling is paused (an account provider.disable) while each account is reset: with no
 * sibling to move to, the chat keeps the account it names.
 */
async function resetMockLimits(page: Page, api: Api): Promise<void> {
  await page.goto('/work');
  for (const accountId of MOCK_ACCOUNTS) {
    const sibling = MOCK_ACCOUNTS.find((id) => id !== accountId)!;
    const pause = await api<{ id: string }>('POST', '/api/directives', {
      kind: 'provider.disable',
      target: sibling,
      reason: `e2e: reset ${accountId}`,
      params: { scope: 'account' },
    });
    try {
      const chat = await newChat(page, accountId);
      await send(chat, 'RESET_LIMITS');
      await expect(
        chat.getByTestId('assistant-message').filter({ hasText: 'Mock usage limits reset.' }),
      ).toBeVisible();
      // Still on the account it names (a substitution would show the sibling here).
      await expect(chat.getByTestId('account-chip')).toContainText(
        accountId === 'mock' ? /Mock(?! 2)/ : /Mock 2/,
      );
    } finally {
      await api('POST', `/api/directives/${pause.id}/end`);
    }
  }
  await expect
    .poll(async () => {
      const [{ accounts }, { subscriptions }] = await Promise.all([
        api<{ accounts: Array<{ id: string; exhausted?: boolean }> }>('GET', '/api/agents/accounts'),
        api<{ subscriptions: Array<{ id: string; status: string }> }>('GET', '/api/subscriptions'),
      ]);
      return MOCK_ACCOUNTS.map((id) => ({
        id,
        exhausted: accounts.find((a) => a.id === id)?.exhausted ?? false,
        status: subscriptions.find((s) => s.id === id)?.status,
      }));
    })
    .toEqual(MOCK_ACCOUNTS.map((id) => ({ id, exhausted: false, status: 'active' })));
}

test.describe('Subscription-only agent chat (mock engine, no API key)', () => {
  test.beforeEach(async ({ page }) => {
    await page.goto('/work');
    await expect(page.locator('[data-testid="chat-view"]')).toBeVisible();
  });

  test.afterEach(async ({ page, api }, testInfo) => {
    if (testInfo.title.startsWith('usage limit:') && testInfo.status !== 'skipped') {
      await resetMockLimits(page, api);
    }
  });

  test('no API key is configured and the composer offers the mock account, models, efforts and approvals', async ({ page, api }) => {
    const settings = await api<{ llm_api_key_set: boolean }>('GET', '/api/settings');
    expect(settings.llm_api_key_set).toBe(false);

    const chat = await newChat(page, 'mock');

    // (a) model popover: mock models with descriptions; effort row follows the model. A new
    // chat keeps the model of the chat open before it, which an earlier test (or the other
    // project's run on this hub) may have changed: start from Mock Smart.
    const trigger = chat.getByTestId('model-trigger');
    await trigger.click();
    const picker = page.getByRole('dialog', { name: 'Model and effort' });
    const models = picker.getByRole('listbox', { name: 'Models' });
    await expect(models.getByRole('option')).toHaveCount(3);
    await expect(models.locator('[data-model="mock-smart"]')).toContainText(
      'Deterministic scripted replies',
    );
    await expect(models.locator('[data-model="mock-fast"]')).toContainText(
      'Same script, fewer efforts',
    );
    await expect(models.locator('[data-model="mock-mini"]')).toContainText('No effort levels');
    await models.locator('[data-model="mock-smart"]').click();
    const efforts = picker.getByTestId('effort-row').getByRole('radio');
    await expect(efforts).toHaveText(['Low', 'Med', 'High', 'Max']);
    await picker.getByRole('radio', { name: 'High' }).click();
    await expect(trigger).toHaveText('Mock Smart High');
    await expect(picker.locator('[data-effort="high"]')).toHaveAttribute('aria-checked', 'true');

    await picker.getByRole('radio', { name: 'Max' }).click();
    await expect(trigger).toHaveText('Mock Smart Max');

    await models.locator('[data-model="mock-fast"]').click();
    await expect(efforts).toHaveText(['Low', 'Med']);
    await expect(trigger).toHaveText('Mock Fast Med');

    await models.locator('[data-model="mock-mini"]').click();
    // No efforts: the popover closes on pick and the trigger has no effort suffix.
    await expect(picker).toBeHidden();
    await expect(trigger).toHaveText('Mock Mini');
    await trigger.click();
    await expect(picker.getByTestId('effort-row')).toHaveCount(0);
    // Escape inside the popover closes it (press it from the search box, not before focus
    // has moved into the freshly opened panel).
    await picker.getByTestId('model-search').press('Escape');
    await expect(picker).toBeHidden();

    // (b) approval popover: the account's own modes; choosing one updates the chip.
    // The four session permission modes. The chat keeps the approval mode of the chat open
    // before it too (see the model above): start from Auto.
    const approval = chat.getByTestId('approval-chip');
    const modes = page.getByRole('menu', { name: 'Approval mode' });
    await approval.click();
    await modes.locator('[data-mode="auto"]').click();
    await expect(modes).toBeHidden();
    await expect(approval).toHaveAttribute('aria-label', 'Approval mode: Auto');
    await approval.click();
    await expect(modes.getByRole('menuitemradio')).toHaveCount(4);
    for (const [id, label] of [
      ['plan', 'Plan'],
      ['ask', 'Ask'],
      ['auto', 'Auto'],
      ['full-access', 'Full access'],
    ]) {
      await expect(modes.locator(`[data-mode="${id}"]`)).toContainText(label);
    }
    await expect(modes.locator('[data-mode="plan"]')).toContainText('Read-only planning and exploration');
    await modes.locator('[data-mode="ask"]').click();
    await expect(modes).toBeHidden();
    await expect(approval).toHaveAttribute('aria-label', 'Approval mode: Ask');
  });

  test('a normal prompt streams a reply and a tool card; status goes working to done', async ({ page }) => {
    const chat = await newChat(page, 'mock2');
    const statuses = await recordStatuses(page);
    // A long prompt makes the streamed echo take a while (one delta per word).
    const prompt =
      'Hello from the subscription e2e suite, please reply with a friendly greeting and keep this sentence going for a few more words so the stream lasts';
    await send(chat, prompt);

    // The reply names the chat's model, which an earlier test may have changed: any mock
    // model streams the same reply.
    const reply = chat
      .getByTestId('assistant-message')
      .filter({ hasText: /Mock reply from mock-(smart|fast|mini)/ });
    // One delta per word: a loaded machine streams it slowly.
    await expect(reply).toContainText('so the stream lasts', { timeout: 30_000 });
    // The steps before the answer fold into the turn's work trace.
    await chat.getByRole('button', { name: 'Work trace', exact: true }).click();
    await expect(
      chat.getByTestId('assistant-message').filter({ hasText: 'Let me look at the files.' }),
    ).toBeVisible();
    // The card shows the path from the chat's folder (SYR-AGZBX), so match the verb and file.
    const tool = chat.locator('[data-testid="tool-call-card"]').filter({ hasText: /Read\b.*README\.md/ });
    await expect(tool.locator('[data-tool-status]')).toHaveAttribute(
      'data-tool-status',
      'completed',
    );
    await expect(statusPill(chat)).toHaveAttribute('data-status', 'done');

    const seen = await statuses();
    expect(seen).toContain('working');
    expect(seen.lastIndexOf('done')).toBeGreaterThan(seen.indexOf('working'));
  });

  test('permission: the card asks, Allow completes the turn', async ({ page }) => {
    const chat = await newChat(page, 'mock2');
    await send(chat, 'ASK_PERMISSION to clean up');

    // A Syre permission question: the command, and Allow / Always allow / Deny.
    const card = chat.locator('[data-elicitation-kind="permission"]');
    await expect(card.getByRole('article', { name: 'Allow command' })).toContainText('rm -rf build/');
    await expect(statusPill(chat)).toHaveAttribute('data-status', 'awaiting_decision');
    await card.getByRole('group', { name: 'Permission: rm -rf build/' }).getByRole('button', { name: 'Allow', exact: true }).click();

    await expect(
      chat.getByTestId('assistant-message').filter({ hasText: 'Done: build/ was removed.' }),
    ).toBeVisible();
    await expect(statusPill(chat)).toHaveAttribute('data-status', 'done');
    await expect(chat.locator('[data-elicitation-state="resolved"]')).toBeVisible();
  });

  test('ask_user: the question card takes a typed answer and the turn continues', async ({ page }) => {
    const chat = await newChat(page, 'mock2');
    await send(chat, 'ASK_QUESTION which color to use');

    const card = chat.locator('[data-elicitation-kind="question"]');
    await expect(
      card.getByRole('heading', { name: 'Which color should the button be?' }),
    ).toBeVisible();
    await expect(card.getByRole('button', { name: 'Blue' })).toBeVisible();
    await expect(statusPill(chat)).toHaveAttribute('data-status', 'awaiting_decision');
    // Free text sits behind "Other…" on the question card (the same card as the queue).
    await card.getByTestId('question-other').click();
    await card.getByTestId('question-other-input').fill('Purple');
    await card.getByRole('button', { name: 'Send' }).click();

    await expect(
      chat.getByTestId('assistant-message').filter({ hasText: 'You answered: Purple' }),
    ).toBeVisible();
    await expect(statusPill(chat)).toHaveAttribute('data-status', 'done');
  });

  test('Stop cancels a long turn', async ({ page }) => {
    const chat = await newChat(page, 'mock2');
    await send(chat, 'SLOW_TURN');
    await expect(statusPill(chat)).toHaveAttribute('data-status', 'working');
    await expect(chat.getByTestId('assistant-message').filter({ hasText: 'tick 1' })).toBeVisible();

    await chat.getByTestId('stop-button').click();
    await expect(statusPill(chat)).toHaveAttribute('data-status', 'canceled');
    await expect(chat.getByTestId('send-button')).toBeVisible();
  });

  test('fail auth: the error card offers to sign the subscription in again', async ({ page }) => {
    const chat = await newChat(page, 'mock2');
    await send(chat, 'FAIL_AUTH');

    const card = chat.locator('[data-error-kind="auth"]');
    await expect(card.getByTestId('error-title')).toHaveText('Mock 2 needs you to sign in again');
    await expect(statusPill(chat)).toHaveAttribute('data-status', 'failed');
    // mock2 is a subscription: Sign in again opens the sign-in dialog for it
    // (no per-machine command any more, SYR-2Q6YJ).
    await expect(card.getByTestId('relogin-command')).toHaveCount(0);
    await card.getByTestId('error-sign-in').click();
    const dialog = page.getByRole('dialog', { name: 'Reconnect Mock 2' });
    await expect(dialog).toBeVisible();
    await dialog.getByRole('button', { name: 'Close' }).first().click();
    await expect(dialog).toBeHidden();
  });

  test('crash: the exit card shows the code and expandable stderr', async ({ page }) => {
    const chat = await newChat(page, 'mock2');
    await send(chat, 'CRASH_AGENT');

    const card = chat.locator('[data-error-kind="exit"]');
    await expect(card.getByTestId('error-title')).toHaveText('mock exited with code 3');
    await expect(card.getByTestId('error-stderr')).toHaveCount(0);
    const toggle = card.getByRole('button', { name: 'Error output' });
    await expect(toggle).toHaveAttribute('aria-expanded', 'false');
    await toggle.click();
    await expect(card.getByTestId('error-stderr')).toContainText('fatal: simulated crash');
    await expect(toggle).toHaveAttribute('aria-expanded', 'true');
    await expect(statusPill(chat)).toHaveAttribute('data-status', 'failed');
  });

  test('usage lists the mock accounts (fleet strip on desktop, the fleet quota on a phone)', async ({ page, isMobile }) => {
    if (isMobile) {
      // A phone has no fleet strip: the read-only fleet lists each subscription's usage.
      await page.getByTestId('back-to-inbox').click();
      await page.getByTestId('mobile-fleet-link').click();
      const quota = page.getByTestId('mobile-quota');
      await expect(quota.getByText('Mock', { exact: true })).toBeVisible();
      await expect(quota.getByText('Mock 2', { exact: true })).toBeVisible();
      const box = await quota.boundingBox();
      expect(box?.width ?? 999).toBeLessThanOrEqual(page.viewportSize()!.width);
      return;
    }
    const strip = page.getByTestId('fleet-strip');
    await expect(strip.getByTestId('footer-usage')).toContainText('Mock');
    await strip.getByTestId('footer-usage').click();
    const popover = page.getByRole('dialog', { name: 'Usage', exact: true });
    await expect(popover).toBeVisible();
    await expect(popover.locator('[data-account-row="mock"]')).toContainText('Mock');
    const mock2 = popover.locator('[data-account-row="mock2"]');
    await expect(mock2).toContainText('Mock 2');
    // mock2's 5-hour window is at 87%: shown as a warning with its percentage.
    await expect(mock2).toHaveAttribute('data-health', 'warning');
    await expect(mock2.getByTestId('usage-state')).toContainText('87% of 5-hour');
    const box = await popover.boundingBox();
    expect(box?.width ?? 999).toBeLessThanOrEqual(page.viewportSize()!.width);
  });

  // Runs late on purpose: it exhausts "mock" (reset after it).
  test('usage limit: limit card, exhausted account, switch to mock2 and continue', async ({
    page,
    api,
  }, testInfo) => {
    test.skip(
      testInfo.project.name !== 'desktop',
      'desktop only',
    );
    const chat = await newChat(page, 'mock');
    await send(chat, 'HIT_LIMIT');

    // The limit card: window name plus reset time and countdown.
    const card = chat.locator('[data-error-kind="usage_limit"]');
    await expect(card.getByTestId('error-title')).toContainText(/Out of 5-hour usage until \S/);
    await expect(card.getByTestId('error-reset')).toContainText(/Resets in .+ · \S/);
    await expect(statusPill(chat)).toHaveAttribute('data-status', 'failed');

    // syred folds the rate-limit event into the account's capabilities and the hub
    // reports the account exhausted.
    await expect
      .poll(async () => {
        const { accounts } = await api<{
          accounts: Array<{ id: string; exhausted?: boolean }>;
        }>('GET', '/api/agents/accounts');
        return accounts.find((a) => a.id === 'mock')?.exhausted;
      })
      .toBe(true);

    // The hub pushes the account change live (fleet.update agent_accounts carries the whole list).
    const chip = chat.getByTestId('account-chip');
    await expect(chip).toContainText('Out');
    const strip = page.getByTestId('fleet-strip');
    await expect(strip.locator('[data-usage-account="mock"] [data-exhausted="true"]')).toBeVisible();
    await expect(strip.locator('[data-usage-account="mock"]')).toContainText('usage exhausted');
    await strip.getByTestId('footer-usage').click();
    const usage = page.getByRole('dialog', { name: 'Usage', exact: true });
    const mockRow = usage.locator('[data-account-row="mock"]');
    await expect(mockRow).toHaveAttribute('data-health', 'exhausted');
    await expect(mockRow.getByTestId('usage-state')).toContainText(
      /Exhausted until .+ \((5-hour|weekly)\)/,
    );
    await usage.press('Escape');
    await expect(usage).toBeHidden();

    // The pre-send warning says the next message moves to another account (the hub picks
    // it) and offers one to choose now; switching works and the next turn succeeds.
    const warning = chat.getByTestId('composer-warning');
    await expect(warning).toContainText(/Mock is out of (5-hour|weekly) usage until/);
    await expect(warning).toContainText('Your next message runs on another account that has usage left.');
    await warning.getByTestId('switch-account').click();
    await expect(chip).toContainText('Mock 2');
    await expect(warning).toBeHidden();

    await send(chat, 'continue on the second account');
    // Any mock model streams the same reply: the chat keeps the model of the chat open
    // before it, which an earlier test may have changed (switching accounts keeps it too).
    await expect(
      chat
        .getByTestId('assistant-message')
        .filter({ hasText: /Mock reply from mock-(smart|fast|mini): continue on the second account/ }),
    ).toBeVisible();
    await expect(statusPill(chat)).toHaveAttribute('data-status', 'done');
    // The hub moved the chat itself to mock2 (not just the composer).
    const { sessions } = await api<{ sessions: Array<{ title: string; account_id?: string }> }>('GET', '/api/chats',
    );
    expect(sessions.filter((s) => s.title === 'HIT_LIMIT').map((s) => s.account_id)).toContain('mock2');
  });

  // SYR-PYG35 regression: the chip must turn exhausted from the live push alone (no reload,
  // no Refresh). It exhausts mock2 too (reset after it).
  test('usage limit: the account chip turns exhausted live, without a refresh', async ({
    page,
  }, testInfo) => {
    test.skip(testInfo.project.name !== 'desktop', 'desktop only');
    const chat = await newChat(page, 'mock2');
    await send(chat, 'HIT_LIMIT');
    await expect(chat.locator('[data-error-kind="usage_limit"]')).toBeVisible();
    await expect(chat.getByTestId('account-chip')).toContainText('Out', { timeout: 5_000 });
  });
});
