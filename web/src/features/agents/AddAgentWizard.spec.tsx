import { fireEvent, render, screen, waitFor } from '@solidjs/testing-library';
import { flush } from 'solid-js';
import { describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer } from '../../core/app-context';
import type { FleetAccount } from '../../core/models/agent-chat.models';
import type { AgentInstallStatus } from '../../core/models/agent-install.models';
import type { SubscriptionMeta } from '../../core/models/subscription.models';
import type { Worker } from '../../core/models/syre.models';
import AddAgentWizard from './AddAgentWizard';

const box = { id: 'w1', name: 'box', status: 'online', agents: ['claude'], transport: 'local' } as unknown as Worker;

describe('AddAgentWizard', () => {
  it('installs a missing agent, saves an API key, and checks it works', async () => {
    const app = createAppContainer({ hostWindow: null });
    app.fleet.upsertWorker(box);
    let emit: ((st: AgentInstallStatus) => void) | undefined;
    vi.spyOn(app.socket, 'onAgentInstallStatus').mockImplementation((fn) => {
      emit = fn;
      return () => {};
    });
    const install = vi.spyOn(app.api, 'installAgent').mockResolvedValue({ state: 'installing' });
    vi.spyOn(app.api, 'createSubscription').mockResolvedValue({
      id: 'sub_pi',
      name: 'Pi · box',
      provider: 'pi',
      auth_type: 'api_key',
      billing: 'metered',
      status: 'active',
    } as SubscriptionMeta);
    flush();

    const onClose = vi.fn();
    const { unmount } = render(() => (
      <AppContext value={app}>
        <AddAgentWizard onClose={onClose} />
      </AppContext>
    ));

    fireEvent.click(await screen.findByRole('radio', { name: 'Pi' }));
    flush();
    fireEvent.click(screen.getByTestId('add-agent-next'));
    await waitFor(() => expect(install).toHaveBeenCalledWith('w1', 'pi'));
    expect(screen.getByTestId('add-agent-install')).toHaveTextContent('Installing Pi on box');

    emit!({ worker_id: 'w1', agent: 'pi', state: 'installed', version: '1.5.2', method: 'npm' });
    await screen.findByTestId('add-agent-sign-in');
    expect(screen.getByTestId('add-agent-sign-in')).toHaveTextContent('Installed Pi 1.5.2');

    fireEvent.click(screen.getByRole('button', { name: 'Paste a token or an API key' }));
    flush();
    fireEvent.input(screen.getByRole('textbox', { name: 'Name' }), { target: { value: 'Pi · box' } });
    const key = document.querySelector('input[name="add_agent_secret"]') as HTMLInputElement;
    fireEvent.input(key, { target: { value: 'sk-test-0123456789' } });
    flush();
    fireEvent.click(screen.getByTestId('add-agent-save-secret'));
    await screen.findByTestId('add-agent-check');
    // The page sends what was pasted; the hub tells whether it is a token or a key.
    expect(app.api.createSubscription).toHaveBeenCalledWith({ name: 'Pi · box', provider: 'pi', secret: 'sk-test-0123456789', expires_at: undefined });

    app.agentAccounts.apply([
      { id: 'sub_pi', agent: 'pi', label: 'Pi · box', auth: { state: 'ok' }, chat_supported: true, worker_id: 'w1' } as FleetAccount,
    ]);
    await screen.findByTestId('add-agent-ready');
    fireEvent.click(screen.getByTestId('add-agent-done'));
    expect(onClose).toHaveBeenCalled();

    unmount();
    app.dispose();
  });

  it('skips the install when the machine has the agent, and says why an install cannot run', async () => {
    const app = createAppContainer({ hostWindow: null });
    app.fleet.upsertWorker(box);
    let emit: ((st: AgentInstallStatus) => void) | undefined;
    vi.spyOn(app.socket, 'onAgentInstallStatus').mockImplementation((fn) => {
      emit = fn;
      return () => {};
    });
    const install = vi.spyOn(app.api, 'installAgent').mockResolvedValue({ state: 'installing' });
    flush();
    const { unmount } = render(() => (
      <AppContext value={app}>
        <AddAgentWizard onClose={() => {}} />
      </AppContext>
    ));

    fireEvent.click(await screen.findByRole('radio', { name: 'Claude' }));
    flush();
    fireEvent.click(screen.getByTestId('add-agent-next'));
    await screen.findByTestId('add-agent-sign-in');
    expect(install).not.toHaveBeenCalled();

    unmount();

    const again = render(() => (
      <AppContext value={app}>
        <AddAgentWizard onClose={() => {}} />
      </AppContext>
    ));
    fireEvent.click(await screen.findByRole('radio', { name: 'Kiro' }));
    flush();
    fireEvent.click(screen.getByTestId('add-agent-next'));
    await waitFor(() => expect(install).toHaveBeenCalledWith('w1', 'kiro'));
    emit!({ worker_id: 'w1', agent: 'kiro', state: 'unsupported', error: 'kiro has no Windows installer: install it in WSL' });
    await waitFor(() => expect(screen.getByRole('alert')).toHaveTextContent('install it in WSL'));
    again.unmount();
    app.dispose();
  });

  it('opens on the agent it was opened for', async () => {
    const app = createAppContainer({ hostWindow: null });
    app.fleet.upsertWorker(box);
    vi.spyOn(app.socket, 'onAgentInstallStatus').mockImplementation(() => () => {});
    app.subscriptions.openAddAgent('grok');
    flush();
    const { unmount } = render(() => (
      <AppContext value={app}>
        <AddAgentWizard onClose={() => {}} />
      </AppContext>
    ));
    expect(await screen.findByRole('radio', { name: 'Grok' })).toBeChecked();
    unmount();
    app.dispose();
  });
});
