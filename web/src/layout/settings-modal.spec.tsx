import { fireEvent, render, screen, waitFor } from '@solidjs/testing-library';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer, type AppContainer } from '../core/app-context';
import type { FleetAccount } from '../core/models/agent-chat.models';
import type { AppSettings } from '../core/models/syre.models';
import { SettingsModal } from './SettingsModal';

const settings: AppSettings = {
  llm_provider: 'anthropic',
  llm_model: 'claude-haiku',
  llm_base_url: '',
  llm_api_key_set: false,
  default_agent: 'claude',
  default_account_id: 'claude1',
  default_model: 'opus',
  default_permission_mode: 'sandboxed',
  terminal_font_size: 15,
  notify_sound: true,
  notify_desktop: false,
  default_merge_style: 'merge',
};

function account(id: string, models: string[]): FleetAccount {
  return {
    id,
    agent: 'claude',
    label: id,
    is_default: false,
    auth: { state: 'ok' },
    models: models.map((m) => ({ id: m, display_name: m })),
    checked_at: '2026-12-01T00:00:00Z',
    chat_supported: true,
    worker_id: 'w1',
    worker_online: true,
    updated_at: '2026-12-01T00:00:00Z',
    exhausted: false,
  };
}

describe('SettingsModal', () => {
  let app: AppContainer;

  beforeEach(() => {
    app = createAppContainer({ hostWindow: null });
    vi.spyOn(app.api, 'getSettings').mockResolvedValue(structuredClone(settings));
    vi.spyOn(app.api, 'getPeople').mockResolvedValue({ people: [] });
    // Every other section's reads fail quietly; this spec is about the hub settings form.
    vi.spyOn(app.api, 'request').mockRejectedValue(new Error('not in this test'));
    app.agentAccounts.apply([account('claude1', ['opus', 'sonnet']), account('claude2', ['sonnet'])]);
  });

  afterEach(() => vi.restoreAllMocks());

  const open = () =>
    render(() => (
      <AppContext value={app}>
        <SettingsModal onClose={() => {}} />
      </AppContext>
    ));

  it('opens clean once the hub settings are applied', async () => {
    open();
    const model = (await screen.findByLabelText('Default model')) as HTMLSelectElement;
    await waitFor(() => expect(model.value).toBe('opus'));
    expect(screen.getByTestId('settings-save')).toBeDisabled();
  });

  it('clears a default model the newly picked account lacks', async () => {
    open();
    const model = (await screen.findByLabelText('Default model')) as HTMLSelectElement;
    await waitFor(() => expect(model.value).toBe('opus'));
    const accountSelect = screen.getByLabelText('Default agent account') as HTMLSelectElement;
    fireEvent.change(accountSelect, { target: { value: 'claude:claude2' } });
    const update = vi.spyOn(app.api, 'updateSettings').mockImplementation(async (p) => ({ ...settings, ...p }) as AppSettings);
    await waitFor(() => expect(screen.getByTestId('settings-save')).not.toBeDisabled());
    fireEvent.click(screen.getByTestId('settings-save'));
    await waitFor(() => expect(update).toHaveBeenCalledTimes(1));
    expect(update.mock.calls[0][0]).toMatchObject({ default_account_id: 'claude2', default_model: '' });
  });

  it('leaves a section\'s own form submit to that section', async () => {
    const update = vi.spyOn(app.api, 'updateSettings');
    open();
    const model = (await screen.findByLabelText('Default model')) as HTMLSelectElement;
    await waitFor(() => expect(model.value).toBe('opus'));
    fireEvent.change(model, { target: { value: 'sonnet' } });
    await waitFor(() => expect(screen.getByTestId('settings-save')).not.toBeDisabled());
    // A section's editor form inside the settings form, as Environments and Registries mount.
    const inner = document.createElement('form');
    inner.addEventListener('submit', (e) => e.preventDefault());
    screen.getByTestId('settings-form').append(inner);
    fireEvent.submit(inner);
    await new Promise((r) => setTimeout(r, 0));
    expect(update).not.toHaveBeenCalled();
  });

  it('lists every section in the nav', async () => {
    open();
    await screen.findByLabelText('Default model');
    const sections = [
      ...screen.getByTestId('settings-sections').querySelectorAll(':scope > [id^="settings-"]'),
    ].map((el) => el.id.replace(/^settings-/, ''));
    const nav = [...screen.getByTestId('settings-nav').querySelectorAll('[data-section]')].map(
      (el) => el.getAttribute('data-section'),
    );
    expect(sections.filter((id) => !nav.includes(id))).toEqual([]);
  });
});
