import { For, Show, createMemo, createSignal, onSettled } from 'solid-js';
import { useApp } from '../../core/app-context';
import type { FleetAccount } from '../../core/models/agent-chat.models';
import { accountHealth, spendText, usedPercent, windowDisplayName, bindingWindow } from '../../core/models/agent-usage';
import {
  type SubscriptionMeta,
  type SubscriptionProviderId,
  type SubscriptionStatus,
  SIGN_IN_SUBSCRIPTION_PROVIDERS,
  SUBSCRIPTION_PROVIDERS,
} from '../../core/models/subscription.models';
import { Icon } from '../../shared/Icon';
import { UsageRing } from '../../shared/UsageRing';

/** How a subscription is added: a sign-in on a machine, an API key, or a machine's own sign-in. */
type AddMode = 'sign_in' | 'api_key' | 'import';

const ADD_MODES: ReadonlyArray<{ id: AddMode; label: string }> = [
  { id: 'sign_in', label: 'Sign in' },
  { id: 'api_key', label: 'API key' },
  { id: 'import', label: 'Import from a machine' },
];

function statusLabel(status: SubscriptionStatus): string {
  switch (status) {
    case 'active':
      return 'Active';
    case 'cooling_down':
      return 'Cooling down';
    case 'expired':
      return 'Signed out';
    case 'disabled':
      return 'Paused';
  }
}

function statusClass(status: SubscriptionStatus): string {
  switch (status) {
    case 'active':
      return 'bg-[var(--sy-green-soft)] text-[var(--sy-green)]';
    case 'cooling_down':
      return 'bg-[var(--sy-amber-soft)] text-[var(--sy-amber)]';
    case 'expired':
      return 'bg-[var(--sy-red-soft)] text-[var(--sy-red)]';
    case 'disabled':
      return 'bg-[var(--sy-surface-well)] text-[var(--sy-text-muted)]';
  }
}

function agentLabel(provider: SubscriptionProviderId): string {
  return SUBSCRIPTION_PROVIDERS.find((p) => p.id === provider)?.label ?? provider;
}

function errorText(err: unknown): string {
  return err instanceof Error ? err.message : String(err);
}

/**
 * The Subscriptions view: the fleet's agent accounts, each one signed in once and shared by
 * every machine with its CLI. Syre adds the sign-ins it finds on connecting machines; here a
 * person adds more (sign in, API key, import from a machine), edits, pauses and removes them.
 */
export function SubscriptionsView() {
  const app = useApp();

  const [mode, setMode] = createSignal<AddMode>('sign_in');
  const [busy, setBusy] = createSignal(false);
  const [errorMsg, setErrorMsg] = createSignal<string | null>(null);

  const [formProvider, setFormProvider] = createSignal<SubscriptionProviderId>('claude');
  const [formName, setFormName] = createSignal('');
  const [formApiKey, setFormApiKey] = createSignal('');
  const [formSlots, setFormSlots] = createSignal(2);
  const [formWorkerId, setFormWorkerId] = createSignal('');

  /** The subscription being edited, and its draft. */
  const [editing, setEditing] = createSignal<string | null>(null);
  const [editName, setEditName] = createSignal('');
  const [editSlots, setEditSlots] = createSignal(2);
  const [editApiKey, setEditApiKey] = createSignal('');
  /** The subscription whose Remove asks to be confirmed. */
  const [confirmRemove, setConfirmRemove] = createSignal<string | null>(null);

  const onlineWorkers = createMemo(() => app.fleet.workers().filter((w) => w.status === 'online'));

  const accountsById = createMemo(() => {
    const out: Record<string, FleetAccount> = {};
    for (const a of app.agentAccounts.accounts()) out[a.id] = a;
    return out;
  });

  const rows = createMemo(() =>
    [...app.subscriptions.list()].sort(
      (a, b) => a.provider.localeCompare(b.provider) || a.name.localeCompare(b.name),
    ),
  );

  onSettled(() => {
    void app.subscriptions.refresh();
  });

  function pickMode(next: AddMode): void {
    setErrorMsg(null);
    setMode(next);
    // A provider picked for an API key may have no sign-in to harvest (Kiro).
    if (next !== 'api_key' && !SIGN_IN_SUBSCRIPTION_PROVIDERS.some((p) => p.id === formProvider())) {
      setFormProvider(SIGN_IN_SUBSCRIPTION_PROVIDERS[0].id);
    }
  }

  function closeAdd(): void {
    setErrorMsg(null);
    setFormName('');
    setFormApiKey('');
    app.subscriptions.closeAddAgent();
  }

  async function saveApiKey(): Promise<void> {
    setErrorMsg(null);
    const name = formName().trim();
    const apiKey = formApiKey().trim();
    if (!name || !apiKey) {
      setErrorMsg('A name and an API key are required.');
      return;
    }
    setBusy(true);
    try {
      await app.subscriptions.create({
        name,
        provider: formProvider(),
        auth_type: 'api_key',
        api_key: apiKey,
        max_concurrent_slots: formSlots(),
      });
      closeAdd();
    } catch (err) {
      setErrorMsg(errorText(err));
    } finally {
      setBusy(false);
    }
  }

  async function importFromMachine(): Promise<void> {
    setErrorMsg(null);
    const name = formName().trim();
    if (!name) {
      setErrorMsg('A name is required.');
      return;
    }
    setBusy(true);
    try {
      await app.subscriptions.importFromMachine({
        worker_id: formWorkerId() || undefined,
        provider: formProvider(),
        name,
        max_concurrent_slots: formSlots(),
      });
      closeAdd();
    } catch (err) {
      setErrorMsg(errorText(err));
    } finally {
      setBusy(false);
    }
  }

  function startSignIn(): void {
    setErrorMsg(null);
    const name = formName().trim();
    if (!name) {
      setErrorMsg('A name is required.');
      return;
    }
    app.relogin.show({
      accountId: '',
      provider: formProvider(),
      subscriptionName: name,
      label: name,
      mode: 'add',
      workerId: formWorkerId() || undefined,
      onDone: () => {
        closeAdd();
        void app.subscriptions.refresh();
      },
    });
  }

  function signInAgain(p: SubscriptionMeta): void {
    app.relogin.show({
      accountId: p.id,
      provider: p.provider,
      subscriptionName: p.name,
      label: p.name,
      mode: 'reauth',
      onDone: () => {
        void app.subscriptions.refresh();
      },
    });
  }

  async function act(fn: () => Promise<unknown>): Promise<void> {
    setErrorMsg(null);
    try {
      await fn();
    } catch (err) {
      setErrorMsg(errorText(err));
    }
  }

  function startEdit(p: SubscriptionMeta): void {
    setConfirmRemove(null);
    setEditing(p.id);
    setEditName(p.name);
    setEditSlots(p.max_concurrent_slots);
    setEditApiKey('');
  }

  function toggleEdit(p: SubscriptionMeta): void {
    if (editing() === p.id) setEditing(null);
    else startEdit(p);
  }

  async function saveEdit(p: SubscriptionMeta): Promise<void> {
    const name = editName().trim();
    if (!name) {
      setErrorMsg('A name is required.');
      return;
    }
    const slots = editSlots();
    const req = {
      name: name !== p.name ? name : undefined,
      max_concurrent_slots: slots !== p.max_concurrent_slots ? slots : undefined,
      api_key: editApiKey().trim() || undefined,
    };
    await act(async () => {
      await app.subscriptions.update(p.id, req);
      setEditing(null);
    });
  }

  async function remove(p: SubscriptionMeta): Promise<void> {
    if (confirmRemove() !== p.id) {
      setConfirmRemove(p.id);
      return;
    }
    setConfirmRemove(null);
    await act(() => app.subscriptions.remove(p.id));
  }

  function keeperName(id: string): string {
    const a = accountsById()[id];
    if (!a?.worker_id) return 'No machine yet';
    return a.worker_name || app.fleet.workersById()[a.worker_id]?.name || a.worker_id;
  }

  function usageText(a: FleetAccount | undefined): string {
    if (!a) return '';
    const spend = spendText(a);
    if (spend) return spend;
    const w = bindingWindow(a.usage);
    const pct = usedPercent(a);
    if (!w || pct === null) return '';
    return `${pct}% of ${windowDisplayName(w)}`;
  }

  return (
    <div class="block h-full overflow-y-auto" data-testid="subscriptions-view">
      <div class="px-4 py-3 flex flex-col gap-3 max-w-[1100px]">
        <div class="flex flex-wrap items-center gap-2.5">
          <h2 class="m-0 fs-11.5 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]">
            Subscriptions · {rows().length}
          </h2>
          <span class="flex-1" />
          <button
            type="button"
            class="sy-btn sy-btn-primary fs-12"
            data-testid="subscriptions-add-agent"
            onClick={() => app.subscriptions.openAddAgent()}
          >
            <Icon name="plus" size={12} />
            Add agent
          </button>
        </div>
        <p class="m-0 fs-12.5 text-[var(--sy-text-secondary)]" data-testid="subscriptions-lead">
          Syre finds the agents signed in on your machines and adds them here. Add more any time.
        </p>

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

        <Show when={app.subscriptions.addAgentOpen()}>
          <section
            aria-label="Add agent"
            class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-1)] shadow-[inset_0_0_0_1px_var(--sy-border-subtle)] p-3.5 space-y-3"
            data-testid="subscriptions-add-panel"
          >
            <div class="flex flex-wrap items-center gap-2">
              <span class="fs-12.5 font-semibold text-[var(--sy-text)]">Add agent</span>
              <div class="inline-flex gap-1" role="group" aria-label="How to add it">
                <For each={ADD_MODES}>
                  {(m) => (
                    <button
                      type="button"
                      class={[
                        'sy-btn sy-btn-sm sy-btn-soft',
                        { '!bg-[var(--sy-blue-soft)] !text-[var(--sy-blue)]': mode() === m.id },
                      ]}
                      aria-pressed={mode() === m.id ? 'true' : 'false'}
                      onClick={() => pickMode(m.id)}
                    >
                      {m.label}
                    </button>
                  )}
                </For>
              </div>
              <span class="flex-1" />
              <button type="button" class="sy-btn sy-btn-sm" onClick={closeAdd}>
                Cancel
              </button>
            </div>

            <div class="grid grid-cols-1 md:grid-cols-3 gap-2">
              <Show when={mode() === 'import'}>
                <label class="space-y-1">
                  <span class="fs-11 text-[var(--sy-text-muted)]">Machine</span>
                  <select
                    class="sy-field w-full"
                    name="sub_import_worker"
                    value={formWorkerId()}
                    onChange={(e) => setFormWorkerId(e.currentTarget.value)}
                  >
                    <option value="">First online machine</option>
                    <For each={onlineWorkers()} keyed={(w) => w.id}>
                      {(w) => <option value={w().id}>{w().name}</option>}
                    </For>
                  </select>
                </label>
              </Show>
              <label class="space-y-1">
                <span class="fs-11 text-[var(--sy-text-muted)]">Agent</span>
                <select
                  class="sy-field w-full"
                  name="sub_provider"
                  value={formProvider()}
                  onChange={(e) => setFormProvider(e.currentTarget.value as SubscriptionProviderId)}
                >
                  <For each={mode() === 'api_key' ? SUBSCRIPTION_PROVIDERS : SIGN_IN_SUBSCRIPTION_PROVIDERS}>
                    {(p) => <option value={p.id}>{p.label}</option>}
                  </For>
                </select>
              </label>
              <label class="space-y-1">
                <span class="fs-11 text-[var(--sy-text-muted)]">Name</span>
                <input
                  class="sy-field w-full"
                  type="text"
                  placeholder="e.g. claude-work"
                  name="sub_name"
                  value={formName()}
                  onInput={(e) => setFormName(e.currentTarget.value)}
                />
              </label>
              <Show when={mode() === 'sign_in'}>
                <label class="space-y-1">
                  <span class="fs-11 text-[var(--sy-text-muted)]">Sign in on (optional)</span>
                  <select
                    class="sy-field w-full"
                    name="sub_sign_in_worker"
                    value={formWorkerId()}
                    onChange={(e) => setFormWorkerId(e.currentTarget.value)}
                  >
                    <option value="">Any online machine</option>
                    <For each={onlineWorkers()} keyed={(w) => w.id}>
                      {(w) => <option value={w().id}>{w().name}</option>}
                    </For>
                  </select>
                </label>
              </Show>
              <Show when={mode() === 'api_key'}>
                <label class="space-y-1">
                  <span class="fs-11 text-[var(--sy-text-muted)]">Runs at once</span>
                  <input
                    class="sy-field w-full"
                    type="number"
                    min="1"
                    max="32"
                    name="sub_slots"
                    value={formSlots()}
                    onInput={(e) => setFormSlots(Number(e.currentTarget.value) || 2)}
                  />
                </label>
              </Show>
            </div>

            <Show when={mode() === 'api_key'}>
              <label class="block space-y-1">
                <span class="fs-11 text-[var(--sy-text-muted)]">
                  API key (encrypted at rest; never shown again)
                </span>
                <input
                  class="sy-field w-full font-mono-ide"
                  type="password"
                  autocomplete="off"
                  placeholder="sk-..."
                  name="sub_api_key"
                  value={formApiKey()}
                  onInput={(e) => setFormApiKey(e.currentTarget.value)}
                />
              </label>
            </Show>

            <div class="flex flex-wrap items-center justify-between gap-2">
              <span class="fs-11.5 text-[var(--sy-text-secondary)]">
                <Show when={mode() === 'sign_in'}>
                  Runs the agent&apos;s own sign-in on a machine in a throwaway folder and keeps the
                  result here.
                </Show>
                <Show when={mode() === 'import'}>
                  Copies the sign-in the agent already has on that machine.
                </Show>
              </span>
              <Show when={mode() === 'sign_in'}>
                <button type="button" class="sy-btn sy-btn-primary fs-12 shrink-0" onClick={startSignIn}>
                  Sign in
                </button>
              </Show>
              <Show when={mode() === 'api_key'}>
                <button
                  type="button"
                  class="sy-btn sy-btn-primary fs-12 shrink-0"
                  disabled={busy()}
                  onClick={() => void saveApiKey()}
                >
                  {busy() ? 'Saving…' : 'Save API key'}
                </button>
              </Show>
              <Show when={mode() === 'import'}>
                <button
                  type="button"
                  class="sy-btn sy-btn-primary fs-12 shrink-0"
                  disabled={busy()}
                  onClick={() => void importFromMachine()}
                >
                  {busy() ? 'Importing…' : 'Import'}
                </button>
              </Show>
            </div>
          </section>
        </Show>

        <Show
          when={rows().length > 0}
          fallback={
            <p class="m-0 py-6 fs-12.5 text-[var(--sy-text-muted)]" data-testid="subscriptions-empty">
              No subscriptions yet. Connect a machine with an agent signed in, or add one with Add agent.
            </p>
          }
        >
          <ul class="m-0 p-0 list-none flex flex-col gap-1.5" data-testid="subscriptions-list">
            <For each={rows()} keyed={(p) => p.id}>
              {(p) => {
                const account = () => accountsById()[p().id];
                const health = () => {
                  const a = account();
                  return a ? accountHealth(a) : 'unknown';
                };
                const usage = () => usageText(account());
                return (
                  <li
                    class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-1)] shadow-[inset_0_0_0_1px_var(--sy-border-subtle)] px-3.5 py-2.5"
                    data-subscription={p().id}
                  >
                    <div class="flex flex-wrap items-center gap-x-4 gap-y-2">
                      <div class="flex items-center gap-2 min-w-[220px] flex-1">
                        <Icon name={p().provider} size={16} />
                        <div class="min-w-0">
                          <div class="truncate fs-13 font-medium text-[var(--sy-text)]">{p().name}</div>
                          <div class="fs-11.5 text-[var(--sy-text-muted)]">
                            {agentLabel(p().provider)}
                            {p().auth_type === 'api_key' ? ' · API key' : ''}
                          </div>
                        </div>
                      </div>
                      <span
                        class={['px-1.5 py-0.5 rounded fs-11 font-medium', statusClass(p().status)]}
                        data-testid="subscription-status"
                      >
                        {statusLabel(p().status)}
                      </span>
                      <div class="w-[160px] min-w-0 fs-12 text-[var(--sy-text-secondary)]">
                        <div class="fs-10.5 uppercase tracking-wider text-[var(--sy-text-muted)]">Kept by</div>
                        <div class="truncate" data-testid="subscription-keeper">
                          {keeperName(p().id)}
                        </div>
                      </div>
                      <div class="w-[170px] min-w-0 fs-12 text-[var(--sy-text-secondary)]">
                        <div class="fs-10.5 uppercase tracking-wider text-[var(--sy-text-muted)]">Usage</div>
                        <div class="flex items-center gap-1.5 truncate" data-testid="subscription-usage">
                          <Show when={usage()} fallback={<span class="text-[var(--sy-text-muted)]">—</span>}>
                            {(text) => (
                              <>
                                <Show when={account() && usedPercent(account()!) !== null}>
                                  <UsageRing percent={usedPercent(account()!) ?? 0} tone={health()} size={12} />
                                </Show>
                                <span class="truncate">{text()}</span>
                              </>
                            )}
                          </Show>
                        </div>
                      </div>
                      <div class="fs-11.5 text-[var(--sy-text-muted)] w-[90px]">
                        {p().active_slots}/{p().max_concurrent_slots} running
                      </div>
                      <div class="flex items-center gap-1.5 ml-auto">
                        <Show when={p().auth_type !== 'api_key'}>
                          <button
                            type="button"
                            class={[
                              'sy-btn sy-btn-sm fs-11',
                              p().status === 'expired' ? 'sy-btn-primary' : 'sy-btn-soft',
                            ]}
                            onClick={() => signInAgain(p())}
                          >
                            {p().status === 'expired' ? 'Sign in' : 'Sign in again'}
                          </button>
                        </Show>
                        <Show when={p().status === 'cooling_down'}>
                          <button
                            type="button"
                            class="sy-btn sy-btn-sm sy-btn-soft fs-11"
                            onClick={() => void act(() => app.subscriptions.update(p().id, { clear_cooldown: true }))}
                          >
                            Clear cooldown
                          </button>
                        </Show>
                        <button
                          type="button"
                          class="sy-btn sy-btn-sm sy-btn-soft fs-11"
                          onClick={() =>
                            void act(() =>
                              app.subscriptions.update(p().id, {
                                status: p().status === 'disabled' ? 'active' : 'disabled',
                              }),
                            )
                          }
                        >
                          {p().status === 'disabled' ? 'Resume' : 'Pause'}
                        </button>
                        <button
                          type="button"
                          class="sy-btn sy-btn-sm sy-btn-soft fs-11"
                          aria-expanded={editing() === p().id ? 'true' : 'false'}
                          onClick={() => toggleEdit(p())}
                        >
                          Edit
                        </button>
                        <button
                          type="button"
                          class="sy-btn sy-btn-sm sy-btn-danger fs-11"
                          onClick={() => void remove(p())}
                        >
                          {confirmRemove() === p().id ? 'Remove for good' : 'Remove'}
                        </button>
                      </div>
                    </div>
                    <Show when={p().cooldown_reason}>
                      {(reason) => (
                        <div class="fs-11.5 text-[var(--sy-text-muted)] mt-1.5">
                          {reason()}
                          <Show when={p().cooldown_until}>{(until) => <> · until {until()}</>}</Show>
                        </div>
                      )}
                    </Show>
                    <Show when={editing() === p().id}>
                      <div class="mt-2.5 pt-2.5 border-t border-[var(--sy-hairline)] grid grid-cols-1 md:grid-cols-3 gap-2 items-end">
                        <label class="space-y-1">
                          <span class="fs-11 text-[var(--sy-text-muted)]">Name</span>
                          <input
                            class="sy-field w-full"
                            type="text"
                            name="sub_edit_name"
                            value={editName()}
                            onInput={(e) => setEditName(e.currentTarget.value)}
                          />
                        </label>
                        <label class="space-y-1">
                          <span class="fs-11 text-[var(--sy-text-muted)]">Runs at once</span>
                          <input
                            class="sy-field w-full"
                            type="number"
                            min="1"
                            max="32"
                            name="sub_edit_slots"
                            value={editSlots()}
                            onInput={(e) => setEditSlots(Number(e.currentTarget.value) || 1)}
                          />
                        </label>
                        <Show when={p().auth_type === 'api_key'}>
                          <label class="space-y-1">
                            <span class="fs-11 text-[var(--sy-text-muted)]">New API key (optional)</span>
                            <input
                              class="sy-field w-full font-mono-ide"
                              type="password"
                              autocomplete="off"
                              name="sub_edit_api_key"
                              value={editApiKey()}
                              onInput={(e) => setEditApiKey(e.currentTarget.value)}
                            />
                          </label>
                        </Show>
                        <div class="flex justify-end gap-1.5 md:col-span-3">
                          <button type="button" class="sy-btn sy-btn-sm" onClick={() => setEditing(null)}>
                            Cancel
                          </button>
                          <button
                            type="button"
                            class="sy-btn sy-btn-sm sy-btn-primary"
                            onClick={() => void saveEdit(p())}
                          >
                            Save
                          </button>
                        </div>
                      </div>
                    </Show>
                  </li>
                );
              }}
            </For>
          </ul>
        </Show>
      </div>
    </div>
  );
}

export default SubscriptionsView;
