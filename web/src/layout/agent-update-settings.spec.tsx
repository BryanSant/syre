import { fireEvent, render, screen, waitFor } from '@solidjs/testing-library';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer, type AppContainer } from '../core/app-context';
import type {
  AgentUpdateFleetStatus,
  AgentUpdateSettings as Settings,
  FleetAgentUpdateState,
} from '../core/models/agent-update.models';
import { agentUpdateStateLabel } from '../core/models/agent-update.models';
import { AgentUpdateSettings } from './AgentUpdateSettings';

const initial: AgentUpdateFleetStatus = {
  settings: { enabled: true, interval_hours: 6, opt_out: ['codex'] },
  entries: [
    { worker_id: 'w-a', worker_name: 'devbox', agent: 'claude', state: 'up_to_date', version: '2.1.0', busy: 0 },
    {
      worker_id: 'w-b',
      worker_name: 'laptop',
      agent: 'claude',
      state: 'opted_out',
      detail: 'Auto-update is off for claude on this machine',
      busy: 0,
    },
    { worker_id: 'w-a', worker_name: 'devbox', agent: 'codex', state: 'opted_out', busy: 0 },
  ],
};

describe('agent CLI update settings', () => {
  let app: AppContainer;
  let request: ReturnType<typeof vi.fn>;
  let saved: Settings[];

  beforeEach(() => {
    app = createAppContainer({ hostWindow: null });
    saved = [];
    request = vi.fn(async (path: string, init?: RequestInit) => {
      if (path === '/api/agent-updates' && !init?.method) return structuredClone(initial);
      if (path === '/api/agent-updates/settings' && init?.method === 'PUT') {
        const body = JSON.parse(String(init.body)) as Settings;
        saved.push(body);
        return { ...structuredClone(initial), settings: body };
      }
      throw new Error('unexpected ' + path);
    });
    vi.spyOn(app.api, 'request').mockImplementation(request as never);
  });

  afterEach(() => vi.restoreAllMocks());

  const open = () =>
    render(() => (
      <AppContext value={app}>
        <AgentUpdateSettings />
      </AppContext>
    ));

  it('shows the fleet switch on, each agent switch, and every machine state under its agent', async () => {
    open();
    const enabled = (await screen.findByTestId('agent-updates-enabled')) as HTMLInputElement;
    expect(enabled.checked).toBe(true);
    expect(enabled.getAttribute('role')).toBe('switch');
    expect(screen.getByLabelText('Keep agent CLIs up to date')).toBe(enabled);
    expect((screen.getByLabelText('Auto-update Claude') as HTMLInputElement).checked).toBe(true);
    expect((screen.getByLabelText('Auto-update Codex') as HTMLInputElement).checked).toBe(false);
    const claude = screen.getByTestId('agent-updates-machines-claude');
    expect(claude.textContent).toContain('devbox: Up to date (2.1.0)');
    expect(claude.textContent).toContain('laptop: Auto-update off');
    expect(screen.queryByTestId('agent-updates-machines-pi')).toBeNull();
  });

  it('saves an agent turned off and one turned back on, in protocol order', async () => {
    open();
    const pi = (await screen.findByLabelText('Auto-update Pi')) as HTMLInputElement;
    fireEvent.click(pi);
    fireEvent.click(screen.getByLabelText('Auto-update Codex'));
    fireEvent.click(screen.getByLabelText('Auto-update Claude'));
    await waitFor(() => expect(screen.getByLabelText('Auto-update Codex')).toBeChecked());
    expect(screen.getByLabelText('Auto-update Pi')).not.toBeChecked();
    expect(screen.getByLabelText('Auto-update Claude')).not.toBeChecked();
    fireEvent.click(screen.getByTestId('agent-updates-save'));
    await waitFor(() => expect(saved).toHaveLength(1));
    expect(saved[0]).toEqual({ enabled: true, interval_hours: 6, opt_out: ['claude', 'pi'] });
    expect(await screen.findByRole('status')).toHaveTextContent('Saved');
  });

  it('turns updates off for the fleet and disables the per-agent switches', async () => {
    open();
    const enabled = (await screen.findByTestId('agent-updates-enabled')) as HTMLInputElement;
    fireEvent.click(enabled);
    await waitFor(() => expect(screen.getByTestId('agent-updates-agents')).toBeDisabled());
    expect(screen.getByTestId('agent-updates-interval')).toBeDisabled();
    fireEvent.click(screen.getByTestId('agent-updates-save'));
    await waitFor(() => expect(saved).toHaveLength(1));
    expect(saved[0]).toEqual({ enabled: false, interval_hours: 6, opt_out: ['codex'] });
  });

  it('labels every state, opted_out included', () => {
    const all: FleetAgentUpdateState[] = [
      'idle',
      'waiting',
      'updating',
      'updated',
      'up_to_date',
      'failed',
      'unsupported',
      'opted_out',
    ];
    expect(new Set(all.map(agentUpdateStateLabel)).size).toBe(all.length);
    expect(agentUpdateStateLabel('opted_out')).toBe('Auto-update off');
  });
});
