import { For, Show, createMemo, createSignal, onSettled } from 'solid-js';
import { useApp } from '../../core/app-context';
import type { FleetAccount } from '../../core/models/agent-chat.models';
import { accountHealth, spendText, usedPercent, windowDisplayName, bindingWindow } from '../../core/models/agent-usage';
import {
  type SubscriptionMeta,
  type SubscriptionProviderId,
  type SubscriptionStatus,
  SUBSCRIPTION_PROVIDERS,
  authTypeLabel,
  expiryText,
} from '../../core/models/subscription.models';
import { Icon } from '../../shared/Icon';
import { UsageRing } from '../../shared/UsageRing';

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
 * person adds more (Add agent: the wizard), edits, pauses and removes them.
 */
export function SubscriptionsView() {
  const app = useApp();

  const [errorMsg, setErrorMsg] = createSignal<string | null>(null);

  /** The subscription being edited, and its draft. */
  const [editing, setEditing] = createSignal<string | null>(null);
  const [editName, setEditName] = createSignal('');
  const [editSlots, setEditSlots] = createSignal(2);
  const [editSecret, setEditSecret] = createSignal('');
  /** The subscription whose Remove asks to be confirmed. */
  const [confirmRemove, setConfirmRemove] = createSignal<string | null>(null);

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
    setEditSecret('');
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
      secret: editSecret().trim() || undefined,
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
                            {authTypeLabel(p().auth_type) ? ` · ${authTypeLabel(p().auth_type)}` : ''}
                          </div>
                          <Show when={expiryText(p(), new Date())}>
                            {(text) => (
                              <div
                                class={[
                                  'fs-11.5',
                                  p().expires_soon ? 'text-[var(--sy-amber)] font-medium' : 'text-[var(--sy-text-muted)]',
                                ]}
                                data-testid="subscription-expiry"
                              >
                                {text()}
                                {p().expires_soon ? ': replace the token (Edit)' : ''}
                              </div>
                            )}
                          </Show>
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
                                <Show when={p().auth_type === 'long_lived_token'}>
                                  <span class="shrink-0 text-[var(--sy-text-muted)]" data-testid="subscription-usage-source">
                                    from recent chats
                                  </span>
                                </Show>
                              </>
                            )}
                          </Show>
                        </div>
                      </div>
                      <div class="fs-11.5 text-[var(--sy-text-muted)] w-[90px]">
                        {p().active_slots}/{p().max_concurrent_slots} running
                      </div>
                      <div class="flex items-center gap-1.5 ml-auto">
                        <Show when={p().auth_type === 'oauth_bundle'}>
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
                        <Show when={p().auth_type !== 'oauth_bundle'}>
                          <label class="space-y-1">
                            <span class="fs-11 text-[var(--sy-text-muted)]">New token or API key (optional)</span>
                            <input
                              class="sy-field w-full font-mono-ide"
                              type="password"
                              autocomplete="off"
                              name="sub_edit_secret"
                              value={editSecret()}
                              onInput={(e) => setEditSecret(e.currentTarget.value)}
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
