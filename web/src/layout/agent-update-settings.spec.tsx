import { fireEvent, render, screen, waitFor } from '@solidjs/testing-library';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer, type AppContainer } from '../core/app-context';
import type {
  AgentUpdateFleetStatus,
  AgentUpdateSettings as Settings,
  FleetAgentUpdateState,
} from '../core/models/agent-update.models';
import { agentUpdateStateLabel, pinDrafts, pinsFromDrafts } from '../core/models/agent-update.models';
import { AgentUpdateSettings } from './AgentUpdateSettings';

/** Lets Solid apply the writes an event made before the next one reads them. */
const flush = () => new Promise((r) => setTimeout(r, 0));

const initial: AgentUpdateFleetStatus = {
  settings: { enabled: true, interval_hours: 6, pin: { codex: '' } },
  entries: [
    { worker_id: 'w-a', worker_name: 'devbox', agent: 'claude', state: 'up_to_date', version: '2.1.0', busy: 0 },
    {
      worker_id: 'w-b',
      worker_name: 'laptop',
      agent: 'claude',
      state: 'pinned',
      version: '2.0.5',
      detail: 'Pinned to 2.0.5 on this machine',
      pin_scope: 'machine',
      pin_version: '2.0.5',
      busy: 0,
    },
    {
      worker_id: 'w-a',
      worker_name: 'devbox',
      agent: 'codex',
      state: 'pinned',
      version: '0.171.0',
      pin_scope: 'fleet',
      busy: 0,
    },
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

  it('shows the fleet switch, each agent pin, and every machine state under its agent', async () => {
    open();
    const enabled = (await screen.findByTestId('agent-updates-enabled')) as HTMLInputElement;
    expect(enabled.checked).toBe(true);
    expect(enabled.getAttribute('role')).toBe('switch');
    expect(screen.getByLabelText('Keep agent CLIs up to date')).toBe(enabled);
    expect((screen.getByLabelText('Claude updates') as HTMLSelectElement).value).toBe('unpinned');
    expect((screen.getByLabelText('Codex updates') as HTMLSelectElement).value).toBe('hold');
    const claude = screen.getByTestId('agent-updates-machines-claude');
    expect(claude.textContent).toContain('devbox: Up to date (2.1.0)');
    expect(claude.textContent).toContain('laptop: Pinned (2.0.5), this machine');
    expect(screen.queryByTestId('agent-updates-machines-pi')).toBeNull();
    expect(screen.queryByRole('button', { name: /apply|update now/i })).toBeNull();
  });

  it('saves a hold, a version pin and an unpin, in protocol order', async () => {
    open();
    const pi = (await screen.findByLabelText('Pi updates')) as HTMLSelectElement;
    fireEvent.change(pi, { target: { value: 'hold' } });
    fireEvent.change(screen.getByLabelText('Codex updates'), { target: { value: 'unpinned' } });
    fireEvent.change(screen.getByLabelText('Claude updates'), { target: { value: 'version' } });
    const ver = (await screen.findByLabelText('Claude pinned version')) as HTMLInputElement;
    fireEvent.input(ver, { target: { value: '2.0.5' } });
    await flush();
    fireEvent.click(screen.getByTestId('agent-updates-save'));
    await waitFor(() => expect(saved).toHaveLength(1));
    expect(saved[0]).toEqual({ enabled: true, interval_hours: 6, pin: { claude: '2.0.5', pi: '' } });
    expect(Object.keys(saved[0].pin)).toEqual(['claude', 'pi']);
    expect(await screen.findByRole('status')).toHaveTextContent('Saved');
  });

  it('refuses a pin that is not a version before asking the hub', async () => {
    open();
    fireEvent.change(await screen.findByLabelText('Grok updates'), { target: { value: 'version' } });
    fireEvent.input(await screen.findByLabelText('Grok pinned version'), { target: { value: 'latest' } });
    await flush();
    fireEvent.click(screen.getByTestId('agent-updates-save'));
    expect(await screen.findByRole('alert')).toHaveTextContent('Grok');
    expect(saved).toHaveLength(0);
  });

  it('turns updates off for the fleet and keeps the pins editable', async () => {
    open();
    const enabled = (await screen.findByTestId('agent-updates-enabled')) as HTMLInputElement;
    fireEvent.click(enabled);
    await waitFor(() => expect(screen.getByTestId('agent-updates-interval')).toBeDisabled());
    expect(screen.getByLabelText('Pi updates')).not.toBeDisabled();
    fireEvent.click(screen.getByTestId('agent-updates-save'));
    await waitFor(() => expect(saved).toHaveLength(1));
    expect(saved[0]).toEqual({ enabled: false, interval_hours: 6, pin: { codex: '' } });
  });

  it('follows the hub’s agent_update.status live, without a reload', async () => {
    open();
    await screen.findByTestId('agent-updates-machines-claude');
    const line = () => screen.getByTestId('agent-updates-entry-w-a-claude');
    expect(line().dataset['state']).toBe('up_to_date');
    for (const [state, detail] of [
      ['checking', 'Checking for an update'],
      ['updating', 'Updating via native'],
      ['rolled_back', 'Rolled back to 2.1.0 and pinned it on this machine'],
    ] as [FleetAgentUpdateState, string][]) {
      app.agentUpdates.apply({
        ...structuredClone(initial),
        entries: [
          { ...initial.entries[0], state, detail, pin_scope: state === 'rolled_back' ? 'machine' : undefined },
          ...initial.entries.slice(1),
        ],
      });
      await waitFor(() => expect(line().dataset['state']).toBe(state));
      expect(line().getAttribute('title')).toBe(detail);
    }
    expect(line().textContent).toBe('devbox: Rolled back (2.1.0)');
    expect(request).toHaveBeenCalledTimes(1);
  });

  it('labels every state', () => {
    const all: FleetAgentUpdateState[] = [
      'idle',
      'waiting',
      'checking',
      'updating',
      'updated',
      'up_to_date',
      'failed',
      'unsupported',
      'rolled_back',
      'pinned',
    ];
    expect(new Set(all.map(agentUpdateStateLabel)).size).toBe(all.length);
  });

  it('round-trips pins through the editor drafts', () => {
    const pins = { claude: '', codex: '0.171.0' };
    expect(pinsFromDrafts(pinDrafts(pins))).toEqual({ pins });
  });
});
