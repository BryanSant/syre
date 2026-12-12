import { fireEvent, render, screen, waitFor, within } from '@solidjs/testing-library';
import { flush } from 'solid-js';
import { describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer } from '../../core/app-context';
import type { FleetAccount } from '../../core/models/agent-chat.models';
import type { SubscriptionMeta } from '../../core/models/subscription.models';
import type { Worker } from '../../core/models/syre.models';
import AgentsView from './AgentsView';

function sub(id: string, provider: SubscriptionMeta['provider'], position: number, more: Partial<SubscriptionMeta> = {}) {
  return {
    id,
    name: id,
    provider,
    auth_type: 'oauth_bundle',
    billing: 'plan',
    status: 'active',
    refresh_supported: true,
    max_concurrent_slots: 2,
    active_slots: 0,
    position,
    created_at: '',
    updated_at: '',
    ...more,
  } as SubscriptionMeta;
}

const box = {
  id: 'w1',
  name: 'box',
  status: 'online',
  agents: ['claude', 'grok', 'pi', 'kiro', 'shell'],
  transport: 'local',
} as unknown as Worker;

function setup(list: SubscriptionMeta[], inactive: string[] = []) {
  const app = createAppContainer({ hostWindow: null });
  app.fleet.upsertWorker(box);
  vi.spyOn(app.api, 'listSubscriptions').mockResolvedValue({ subscriptions: list });
  vi.spyOn(app.api, 'agentRoster').mockResolvedValue({ inactive, order: ['claude', 'pi', 'kiro'], by_use: true, arranged: false, login_flows: {} });
  app.agentAccounts.apply([
    {
      id: 'one',
      agent: 'claude',
      label: 'one',
      auth: { state: 'ok' },
      chat_supported: true,
      models: [
        { id: 'opus', display_name: 'Opus', efforts: [{ id: 'low', label: 'Low' }, { id: 'high', label: 'High' }] },
        { id: 'sonnet', display_name: 'Sonnet' },
      ],
    } as FleetAccount,
  ]);
  const view = render(() => (
    <AppContext value={app}>
      <AgentsView />
    </AppContext>
  ));
  return { app, view };
}

const names = () => screen.getAllByTestId('agent-row').map((r) => r.getAttribute('data-subscription'));

describe('AgentsView', () => {
  it('lists the subscriptions in their order and moves one with the arrow keys', async () => {
    const list = [sub('one', 'claude', 1), sub('two', 'claude', 2), sub('three', 'grok', 3)];
    const { app, view } = setup(list);
    await waitFor(() => expect(names()).toEqual(['one', 'two', 'three']));
    const reorder = vi
      .spyOn(app.api, 'reorderSubscriptions')
      .mockResolvedValue({ subscriptions: [list[1]!, list[0]!, list[2]!] });

    fireEvent.keyDown(screen.getAllByTestId('agent-move')[0]!, { key: 'ArrowDown' });
    // Until a person moves one, the view says what the order is from.
    expect(screen.getByTestId('agents-order-source')).toHaveTextContent('Ordered by which agents you used most');
    await waitFor(() => expect(reorder).toHaveBeenCalledWith(['two', 'one', 'three']));
    await waitFor(() => expect(names()).toEqual(['two', 'one', 'three']));
    await waitFor(() => expect(screen.queryByTestId('agents-order-source')).toBeNull());

    // The first cannot move up: nothing is sent.
    reorder.mockClear();
    fireEvent.keyDown(screen.getAllByTestId('agent-move')[0]!, { key: 'ArrowUp' });
    flush();
    expect(reorder).not.toHaveBeenCalled();
    view.unmount();
    app.dispose();
  });

  it('moves a dragged row to where it is dropped', async () => {
    const list = [sub('one', 'claude', 1), sub('two', 'claude', 2), sub('three', 'grok', 3)];
    const { app, view } = setup(list);
    await waitFor(() => expect(names()).toEqual(['one', 'two', 'three']));
    const reorder = vi
      .spyOn(app.api, 'reorderSubscriptions')
      .mockResolvedValue({ subscriptions: [list[1]!, list[2]!, list[0]!] });
    const rows = screen.getAllByTestId('agent-row');
    fireEvent.dragStart(screen.getAllByTestId('agent-move')[0]!);
    flush();
    fireEvent.dragOver(rows[2]!);
    fireEvent.drop(rows[2]!);
    await waitFor(() => expect(reorder).toHaveBeenCalledWith(['two', 'three', 'one']));
    view.unmount();
    app.dispose();
  });

  it('crowns one subscription for the Orchestrator, and turns one off and on', async () => {
    const list = [sub('one', 'claude', 1, { orchestrator: true }), sub('two', 'claude', 2, { status: 'disabled' })];
    const { app, view } = setup(list);
    await waitFor(() => expect(names()).toEqual(['one', 'two']));
    const crowns = screen.getAllByTestId('agent-crown');
    expect(crowns.map((c) => c.getAttribute('aria-checked'))).toEqual(['true', 'false']);
    // One that is off cannot take the crown.
    expect(crowns[1]).toBeDisabled();

    const switches = screen.getAllByTestId('agent-active') as HTMLInputElement[];
    expect(switches.map((s) => s.checked)).toEqual([true, false]);
    const update = vi.spyOn(app.api, 'updateSubscription').mockResolvedValue(sub('two', 'claude', 2));
    fireEvent.click(switches[1]!);
    await waitFor(() => expect(update).toHaveBeenCalledWith('two', { status: 'active' }));
    await waitFor(() => expect(screen.getAllByTestId('agent-crown')[1]).not.toBeDisabled());

    const crown = vi
      .spyOn(app.api, 'setOrchestratorSubscription')
      .mockResolvedValue({ subscriptions: [sub('one', 'claude', 1), sub('two', 'claude', 2, { orchestrator: true })] });
    fireEvent.click(screen.getAllByTestId('agent-crown')[1]!);
    await waitFor(() => expect(crown).toHaveBeenCalledWith('two'));
    await waitFor(() =>
      expect(screen.getAllByTestId('agent-crown').map((c) => c.getAttribute('aria-checked'))).toEqual(['false', 'true']),
    );
    view.unmount();
    app.dispose();
  });

  it('sets a subscription’s model and effort from what its agent offers', async () => {
    const { app, view } = setup([sub('one', 'claude', 1, { default_model: 'opus' })]);
    await waitFor(() => expect(names()).toEqual(['one']));
    const model = screen.getByTestId('agent-model') as HTMLSelectElement;
    const effort = screen.getByTestId('agent-effort') as HTMLSelectElement;
    expect([...model.options].map((o) => o.value)).toEqual(['', 'opus', 'sonnet']);
    expect([...effort.options].map((o) => o.value)).toEqual(['', 'low', 'high']);
    const update = vi
      .spyOn(app.api, 'updateSubscription')
      .mockResolvedValue(sub('one', 'claude', 1, { default_model: 'opus', default_effort: 'high' }));
    fireEvent.change(effort, { target: { value: 'high' } });
    await waitFor(() => expect(update).toHaveBeenCalledWith('one', { default_effort: 'high' }));
    fireEvent.change(model, { target: { value: 'sonnet' } });
    await waitFor(() => expect(update).toHaveBeenCalledWith('one', { default_model: 'sonnet', default_effort: '' }));
    view.unmount();
    app.dispose();
  });

  it('lists installed agents with no subscription, and turns one off', async () => {
    const { app, view } = setup([sub('one', 'claude', 1), sub('three', 'grok', 2)], ['kiro']);
    await waitFor(() => expect(names()).toEqual(['one', 'three']));
    const rows = await screen.findAllByTestId('agent-installed-row');
    expect(rows.map((r) => r.getAttribute('data-agent'))).toEqual(['pi', 'kiro']);
    await waitFor(() =>
      expect((within(rows[1]!).getByTestId('agent-installed-active') as HTMLInputElement).checked).toBe(false),
    );
    const pi = within(rows[0]!).getByTestId('agent-installed-active') as HTMLInputElement;
    expect(pi.checked).toBe(true);
    const set = vi
      .spyOn(app.api, 'setAgentActive')
      .mockResolvedValue({ inactive: ['kiro', 'pi'], order: ['claude', 'pi', 'kiro'], by_use: true, arranged: false, login_flows: {} });
    fireEvent.click(pi);
    await waitFor(() => expect(set).toHaveBeenCalledWith('pi', false));
    await waitFor(() => expect(within(rows[0]!).getByText('Off: Syre does not use it')).toBeInTheDocument());
    view.unmount();
    app.dispose();
  });
});
