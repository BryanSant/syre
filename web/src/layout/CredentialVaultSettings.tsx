import { For, Show, createMemo, createSignal, onSettled } from 'solid-js';
import { useApp } from '../core/app-context';
import {
  type CredentialProfileMeta,
  type CredentialProviderId,
  SIGN_IN_VAULT_PROVIDERS,
  VAULT_PROVIDERS,
} from '../core/models/credential.models';

function statusClass(status: string): string {
  switch (status) {
    case 'active':
      return 'bg-emerald-500/15 text-emerald-400';
    case 'cooling_down':
      return 'bg-amber-500/15 text-amber-400';
    case 'expired':
      return 'bg-rose-500/15 text-rose-400';
    default:
      return 'bg-[var(--sy-surface-well)] text-[var(--sy-text-muted)]';
  }
}

/**
 * Settings → Credential Vault: API keys, relayed subscription OAuth logins, worker
 * credential harvesting, cooldown management, and profile enable/pause/delete.
 */
export function CredentialVaultSettings() {
  const app = useApp();

  const [mode, setMode] = createSignal<'none' | 'api_key' | 'oauth' | 'import'>('none');
  const [busy, setBusy] = createSignal(false);
  const [errorMsg, setErrorMsg] = createSignal<string | null>(null);

  const [formProvider, setFormProvider] = createSignal<CredentialProviderId>('claude');
  const [formName, setFormName] = createSignal('');
  const [formApiKey, setFormApiKey] = createSignal('');
  const [formSlots, setFormSlots] = createSignal(2);
  const [formWorkerId, setFormWorkerId] = createSignal('');

  const onlineWorkers = createMemo(() =>
    app.fleet.workers().filter((w) => w.status === 'online'),
  );

  onSettled(() => {
    void app.vault.refresh();
  });

  function toggleMode(next: 'api_key' | 'oauth' | 'import'): void {
    setErrorMsg(null);
    setMode((cur) => (cur === next ? 'none' : next));
    // A provider picked for an API key may have no sign-in to harvest (Kiro).
    if (next !== 'api_key' && !SIGN_IN_VAULT_PROVIDERS.some((p) => p.id === formProvider())) {
      setFormProvider(SIGN_IN_VAULT_PROVIDERS[0].id);
    }
  }

  async function saveApiKey(): Promise<void> {
    setErrorMsg(null);
    const name = formName().trim();
    const apiKey = formApiKey().trim();
    if (!name || !apiKey) {
      setErrorMsg('Profile name and API key are required.');
      return;
    }
    setBusy(true);
    try {
      await app.vault.create({
        name,
        provider: formProvider(),
        auth_type: 'api_key',
        api_key: apiKey,
        max_concurrent_slots: formSlots(),
      });
      setFormName('');
      setFormApiKey('');
      setMode('none');
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  }

  async function importFromWorker(): Promise<void> {
    setErrorMsg(null);
    const name = formName().trim();
    if (!name) {
      setErrorMsg('Profile name is required.');
      return;
    }
    setBusy(true);
    try {
      await app.vault.importFromWorker({
        worker_id: formWorkerId() || undefined,
        provider: formProvider(),
        name,
        max_concurrent_slots: formSlots(),
      });
      setFormName('');
      setMode('none');
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  }

  function startRelayedLogin(): void {
    setErrorMsg(null);
    const name = formName().trim();
    if (!name) {
      setErrorMsg('Profile name is required.');
      return;
    }
    app.relogin.show({
      accountId: '',
      provider: formProvider(),
      profileName: name,
      label: name,
      mode: 'add',
      workerId: formWorkerId() || undefined,
      onDone: () => {
        setFormName('');
        setMode('none');
        void app.vault.refresh();
      },
    });
  }

  function reconnectProfile(p: CredentialProfileMeta): void {
    app.relogin.show({
      accountId: p.id,
      provider: p.provider,
      profileName: p.name,
      label: p.name,
      mode: 'reauth',
      onDone: () => {
        void app.vault.refresh();
      },
    });
  }

  async function clearCooldown(p: CredentialProfileMeta): Promise<void> {
    await app.vault.update(p.id, { clear_cooldown: true });
  }

  async function toggleDisabled(p: CredentialProfileMeta, disable: boolean): Promise<void> {
    await app.vault.update(p.id, { status: disable ? 'disabled' : 'active' });
  }

  async function deleteProfile(p: CredentialProfileMeta): Promise<void> {
    await app.vault.remove(p.id);
  }

  return (
    <div
      id="settings-credentials"
      class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-4"
      data-testid="settings-credentials"
    >
      <div class="flex flex-wrap items-center justify-between gap-2">
        <div>
          <div class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
            Credential Vault
          </div>
          <p class="m-0 mt-1 fs-12 text-[var(--sy-text-secondary)]">
            Authenticate once per subscription or API key. Syre injects credentials ephemerally into
            isolated worker slots and automatically fails over on rate limits.
          </p>
        </div>
        <div class="flex items-center gap-1.5">
          <button
            type="button"
            class="sy-btn sy-btn-soft fs-11.5"
            onClick={() => toggleMode('api_key')}
          >
            {mode() === 'api_key' ? 'Close' : '+ API Key'}
          </button>
          <button
            type="button"
            class="sy-btn sy-btn-soft fs-11.5"
            onClick={() => toggleMode('oauth')}
          >
            {mode() === 'oauth' ? 'Close' : '+ Subscription Login'}
          </button>
          <button
            type="button"
            class="sy-btn sy-btn-soft fs-11.5"
            onClick={() => toggleMode('import')}
          >
            {mode() === 'import' ? 'Close' : 'Import from Worker'}
          </button>
        </div>
      </div>

      <Show when={errorMsg()}>
        {(err) => (
          <div
            role="alert"
            class="rounded-[var(--sy-radius-md)] bg-[var(--sy-red-soft)] text-[var(--sy-red)] px-3 py-2 fs-12"
          >
            {err()}
          </div>
        )}
      </Show>

      <Show when={mode() === 'api_key'}>
        <div class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-3 space-y-2.5">
          <div class="grid grid-cols-1 md:grid-cols-3 gap-2">
            <label class="space-y-1">
              <span class="fs-11 text-[var(--sy-text-muted)]">Provider</span>
              <select
                class="sy-field w-full"
                name="vault_api_provider"
                value={formProvider()}
                onChange={(e) => setFormProvider(e.currentTarget.value as CredentialProviderId)}
              >
                <For each={VAULT_PROVIDERS}>
                  {(p) => <option value={p.id}>{p.label}</option>}
                </For>
              </select>
            </label>
            <label class="space-y-1">
              <span class="fs-11 text-[var(--sy-text-muted)]">Profile name</span>
              <input
                class="sy-field w-full"
                type="text"
                placeholder="e.g. claude-work"
                name="vault_api_name"
                value={formName()}
                onInput={(e) => setFormName(e.currentTarget.value)}
              />
            </label>
            <label class="space-y-1">
              <span class="fs-11 text-[var(--sy-text-muted)]">Max concurrent slots</span>
              <input
                class="sy-field w-full"
                type="number"
                min="1"
                max="32"
                name="vault_api_slots"
                value={formSlots()}
                onInput={(e) => setFormSlots(Number(e.currentTarget.value) || 2)}
              />
            </label>
          </div>
          <label class="block space-y-1">
            <span class="fs-11 text-[var(--sy-text-muted)]">
              API Key (encrypted at rest with AES-256-GCM; never shown again)
            </span>
            <input
              class="sy-field w-full font-mono-ide"
              type="password"
              autocomplete="off"
              placeholder="sk-..."
              name="vault_api_key"
              value={formApiKey()}
              onInput={(e) => setFormApiKey(e.currentTarget.value)}
            />
          </label>
          <div class="flex justify-end">
            <button
              type="button"
              class="sy-btn sy-btn-primary fs-12"
              disabled={busy()}
              onClick={() => void saveApiKey()}
            >
              {busy() ? 'Saving…' : 'Save to Vault'}
            </button>
          </div>
        </div>
      </Show>

      <Show when={mode() === 'oauth'}>
        <div class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-3 space-y-2.5">
          <div class="grid grid-cols-1 md:grid-cols-3 gap-2">
            <label class="space-y-1">
              <span class="fs-11 text-[var(--sy-text-muted)]">Provider</span>
              <select
                class="sy-field w-full"
                name="vault_oauth_provider"
                value={formProvider()}
                onChange={(e) => setFormProvider(e.currentTarget.value as CredentialProviderId)}
              >
                <For each={SIGN_IN_VAULT_PROVIDERS}>
                  {(p) => <option value={p.id}>{p.label}</option>}
                </For>
              </select>
            </label>
            <label class="space-y-1">
              <span class="fs-11 text-[var(--sy-text-muted)]">Profile name</span>
              <input
                class="sy-field w-full"
                type="text"
                placeholder="e.g. codex-pro-1"
                name="vault_oauth_name"
                value={formName()}
                onInput={(e) => setFormName(e.currentTarget.value)}
              />
            </label>
            <label class="space-y-1">
              <span class="fs-11 text-[var(--sy-text-muted)]">Staging worker (optional)</span>
              <select
                class="sy-field w-full"
                name="vault_oauth_worker"
                value={formWorkerId()}
                onChange={(e) => setFormWorkerId(e.currentTarget.value)}
              >
                <option value="">Any online worker</option>
                <For each={onlineWorkers()} keyed={(w) => w.id}>
                  {(w) => <option value={w().id}>{w().name}</option>}
                </For>
              </select>
            </label>
          </div>
          <div class="flex items-center justify-between gap-2">
            <span class="fs-11.5 text-[var(--sy-text-secondary)]">
              Runs the official CLI login in an isolated temporary directory, harvests credentials
              into the vault, and wipes the worker staging directory.
            </span>
            <button
              type="button"
              class="sy-btn sy-btn-primary fs-12 shrink-0"
              onClick={startRelayedLogin}
            >
              Start Sign-In
            </button>
          </div>
        </div>
      </Show>

      <Show when={mode() === 'import'}>
        <div class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-3 space-y-2.5">
          <div class="grid grid-cols-1 md:grid-cols-3 gap-2">
            <label class="space-y-1">
              <span class="fs-11 text-[var(--sy-text-muted)]">Source worker</span>
              <select
                class="sy-field w-full"
                name="vault_imp_worker"
                value={formWorkerId()}
                onChange={(e) => setFormWorkerId(e.currentTarget.value)}
              >
                <option value="">First online worker</option>
                <For each={onlineWorkers()} keyed={(w) => w.id}>
                  {(w) => <option value={w().id}>{w().name}</option>}
                </For>
              </select>
            </label>
            <label class="space-y-1">
              <span class="fs-11 text-[var(--sy-text-muted)]">Provider</span>
              <select
                class="sy-field w-full"
                name="vault_imp_provider"
                value={formProvider()}
                onChange={(e) => setFormProvider(e.currentTarget.value as CredentialProviderId)}
              >
                <For each={SIGN_IN_VAULT_PROVIDERS}>
                  {(p) => <option value={p.id}>{p.label}</option>}
                </For>
              </select>
            </label>
            <label class="space-y-1">
              <span class="fs-11 text-[var(--sy-text-muted)]">Profile name</span>
              <input
                class="sy-field w-full"
                type="text"
                placeholder="e.g. claude-personal"
                name="vault_imp_name"
                value={formName()}
                onInput={(e) => setFormName(e.currentTarget.value)}
              />
            </label>
          </div>
          <div class="flex justify-end">
            <button
              type="button"
              class="sy-btn sy-btn-primary fs-12"
              disabled={busy()}
              onClick={() => void importFromWorker()}
            >
              {busy() ? 'Harvesting…' : 'Harvest & Import'}
            </button>
          </div>
        </div>
      </Show>

      <Show
        when={app.vault.profiles().length > 0}
        fallback={
          <p class="m-0 fs-12 text-[var(--sy-text-muted)]">
            No vaulted credential profiles yet. Add an API key, run a relayed subscription login, or
            import from an online worker.
          </p>
        }
      >
        <div class="divide-y divide-[var(--sy-hairline)] rounded-[var(--sy-radius-md)] border border-[var(--sy-hairline)]">
          <For each={app.vault.profiles()} keyed={(p) => p.id}>
            {(p) => (
              <div class="flex flex-wrap items-center justify-between gap-2 px-3 py-2.5">
                <div class="min-w-0">
                  <div class="flex items-center gap-2">
                    <span class="fs-12.5 font-medium text-[var(--sy-text)]">{p().name}</span>
                    <span class="px-1.5 py-0.5 rounded bg-[var(--sy-surface-well)] fs-10.5 uppercase tracking-wide text-[var(--sy-text-secondary)]">
                      {p().provider}
                    </span>
                    <span class={['px-1.5 py-0.5 rounded fs-10.5 font-medium', statusClass(p().status)]}>
                      {p().status}
                    </span>
                    <span class="fs-11 text-[var(--sy-text-muted)]">
                      {p().active_slots}/{p().max_concurrent_slots} slots
                    </span>
                  </div>
                  <Show when={p().cooldown_reason}>
                    {(reason) => (
                      <div class="fs-11 text-[var(--sy-text-muted)] mt-0.5">
                        {reason()}
                        <Show when={p().cooldown_until}>
                          {(until) => <> · until {until()}</>}
                        </Show>
                      </div>
                    )}
                  </Show>
                </div>
                <div class="flex items-center gap-1.5">
                  <Show when={p().auth_type !== 'api_key'}>
                    <button
                      type="button"
                      class={[
                        'sy-btn sy-btn-sm fs-11',
                        p().status === 'expired' ? 'sy-btn-primary' : 'sy-btn-soft',
                      ]}
                      onClick={() => reconnectProfile(p())}
                    >
                      {p().status === 'expired' ? 'Reconnect' : 'Reauthorize'}
                    </button>
                  </Show>
                  <Show when={p().status === 'cooling_down'}>
                    <button
                      type="button"
                      class="sy-btn sy-btn-sm sy-btn-soft fs-11"
                      onClick={() => void clearCooldown(p())}
                    >
                      Clear Cooldown
                    </button>
                  </Show>
                  <Show
                    when={p().status === 'disabled'}
                    fallback={
                      <button
                        type="button"
                        class="sy-btn sy-btn-sm sy-btn-soft fs-11"
                        onClick={() => void toggleDisabled(p(), true)}
                      >
                        Pause
                      </button>
                    }
                  >
                    <button
                      type="button"
                      class="sy-btn sy-btn-sm sy-btn-soft fs-11"
                      onClick={() => void toggleDisabled(p(), false)}
                    >
                      Enable
                    </button>
                  </Show>
                  <button
                    type="button"
                    class="sy-btn sy-btn-sm sy-btn-danger fs-11"
                    onClick={() => void deleteProfile(p())}
                  >
                    Delete
                  </button>
                </div>
              </div>
            )}
          </For>
        </div>
      </Show>
    </div>
  );
}

export default CredentialVaultSettings;
