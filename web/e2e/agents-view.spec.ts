import { type Api, expect, test } from './fixtures';

/**
 * The Agents view (/agents): the fleet's subscriptions in the order work uses them, the
 * Orchestrator's crown, and the Active switch. The hub seeds the subscriptions "mock" and
 * "mock2"; every test puts the order, the crown and the switches back, because the other
 * specs share this hub.
 */

interface Sub {
  id: string;
  status: string;
  orchestrator?: boolean;
}

async function subs(api: Api): Promise<Sub[]> {
  return (await api<{ subscriptions: Sub[] }>('GET', '/api/subscriptions')).subscriptions;
}

test('a person orders the subscriptions, crowns one for the Orchestrator and turns one off', async ({ page, api, isMobile }) => {
  test.skip(isMobile, 'the roster is arranged on a desktop');
  const before = (await subs(api)).map((s) => s.id);
  expect(before.length).toBeGreaterThanOrEqual(2);
  try {
    await page.goto('/agents');
    const rows = page.getByTestId('agent-row');
    await expect(rows).toHaveCount(before.length);
    await expect
      .poll(() => rows.evaluateAll((els) => els.map((e) => e.getAttribute('data-subscription'))))
      .toEqual(before);

    // Order: the handle's arrow keys move a row, and the hub keeps the order.
    await rows.first().getByTestId('agent-move').focus();
    await page.keyboard.press('ArrowDown');
    const moved = [before[1]!, before[0]!, ...before.slice(2)];
    await expect.poll(async () => (await subs(api)).map((s) => s.id)).toEqual(moved);
    await expect
      .poll(() => rows.evaluateAll((els) => els.map((e) => e.getAttribute('data-subscription'))))
      .toEqual(moved);
    await page.reload();
    await expect
      .poll(() => rows.evaluateAll((els) => els.map((e) => e.getAttribute('data-subscription'))))
      .toEqual(moved);

    // The crown: one at a time.
    const first = page.locator(`[data-subscription="${moved[0]}"]`);
    const second = page.locator(`[data-subscription="${moved[1]}"]`);
    await first.getByTestId('agent-crown').click();
    await expect(first.getByTestId('agent-crown')).toHaveAttribute('aria-checked', 'true');
    await second.getByTestId('agent-crown').click();
    await expect(second.getByTestId('agent-crown')).toHaveAttribute('aria-checked', 'true');
    await expect(first.getByTestId('agent-crown')).toHaveAttribute('aria-checked', 'false');
    expect((await subs(api)).filter((s) => s.orchestrator).map((s) => s.id)).toEqual([moved[1]]);
    await second.getByTestId('agent-crown').click();
    await expect(second.getByTestId('agent-crown')).toHaveAttribute('aria-checked', 'false');

    // Active: off keeps the subscription and takes it out of use.
    await second.getByTestId('agent-active').uncheck();
    await expect(second.getByTestId('subscription-status')).toHaveText('Off');
    expect((await subs(api)).find((s) => s.id === moved[1])?.status).toBe('disabled');
    await second.getByTestId('agent-active').check();
    await expect(second.getByTestId('subscription-status')).toHaveText('Active');
  } finally {
    await api('PUT', '/api/subscriptions/orchestrator', { id: '' });
    for (const s of await subs(api)) {
      if (s.status === 'disabled') await api('PATCH', `/api/subscriptions/${s.id}`, { status: 'active' });
    }
    await api('PUT', '/api/subscriptions/order', { ids: before });
  }
});
