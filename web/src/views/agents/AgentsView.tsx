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
  isSubscriptionProvider,
} from '../../core/models/subscription.models';
import { Icon } from '../../shared/Icon';
import { UsageRing } from '../../shared/UsageRing';
import { agentsWithoutSubscription, moveTo } from './agents-logic';

function statusLabel(status: SubscriptionStatus): string {
  switch (status) {
    case 'active':
      return 'Active';
    case 'cooling_down':
      return 'Cooling down';
    case 'expired':
      return 'Signed out';
    case 'disabled':
      return 'Off';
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

function agentLabel(provider: string): string {
  return SUBSCRIPTION_PROVIDERS.find((p) => p.id === provider)?.label ?? provider;
}

function errorText(err: unknown): string {
  return err instanceof Error ? err.message : String(err);
}

/**
 * The Agents view: every agent the fleet can run. First the subscriptions (an agent account
 * signed in once and shared by every machine with its CLI, or an API key), in the order work
 * uses them: a person drags them into place, crowns the one the Orchestrator runs on, picks
 * each one's model and effort, and turns one off without removing it. Then the agents that
 * are installed with no subscription, which can be set up or turned off.
 */
export function AgentsView() {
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

  /** The subscriptions, in the person's order (the hub's list is in it). */
  const rows = createMemo(() => app.subscriptions.list());

  /** The installed agents no subscription is for (none until the subscriptions are known). */
  const bare = createMemo(() =>
    app.subscriptions.loaded()
      ? agentsWithoutSubscription(
          app.fleet.workers().flatMap((w) => w.agents ?? []),
          rows(),
          app.subscriptions.roster().order,
        )
      : [],
  );
  const inactive = createMemo(() => new Set(app.subscriptions.inactiveAgents()));

  /** The row being dragged, and the row it is over. */
  const [dragging, setDragging] = createSignal<string | null>(null);
  const [over, setOver] = createSignal<string | null>(null);

  function place(id: string, to: number): void {
    const ids = rows().map((p) => p.id);
    const next = moveTo(ids, ids.indexOf(id), to);
    if (next.join() === ids.join()) return;
    void act(() => app.subscriptions.reorder(next));
  }

  function drop(onto: string): void {
    const id = dragging();
    setDragging(null);
    setOver(null);
    if (!id || id === onto) return;
    place(
      id,
      rows().findIndex((p) => p.id === onto),
    );
  }

  /** Arrow keys on the handle move the row one place. */
  function nudge(e: KeyboardEvent, id: string): void {
    const delta = e.key === 'ArrowUp' ? -1 : e.key === 'ArrowDown' ? 1 : 0;
    if (!delta) return;
    e.preventDefault();
    place(id, rows().findIndex((p) => p.id === id) + delta);
  }

  onSettled(() => {
    void app.subscriptions.refresh();
  });

  function signInAgain(p: SubscriptionMeta): void {
    app.relogin.show({
      accountId: p.id,
      provider: p.provider,
      loginFlows: app.subscriptions.loginFlows(p.provider),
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
    <div class="block h-full overflow-y-auto" data-testid="agents-view">
      <div class="px-4 py-3 flex flex-col gap-3 max-w-[1100px]">
        <div class="flex flex-wrap items-center gap-2.5">
          <h2 class="m-0 fs-11.5 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]">
            Agents · {rows().length + bare().length}
          </h2>
          <span class="flex-1" />
          <button
            type="button"
            class="sy-btn sy-btn-primary fs-12"
            data-testid="agents-add-agent"
            onClick={() => app.subscriptions.openAddAgent()}
          >
            <Icon name="plus" size={12} />
            Add agent
          </button>
        </div>
        <p class="m-0 fs-12.5 text-[var(--sy-text-secondary)]" data-testid="agents-lead">
          Syre finds the agents on your machines and adds them here. Work uses the first one in the list that can
          take it and moves down as each is used up: drag to set the order. The crown marks the one the
          Orchestrator runs on.
        </p>
        <Show when={!app.subscriptions.roster().arranged && rows().length > 1}>
          <p class="m-0 fs-12 text-[var(--sy-text-muted)]" data-testid="agents-order-source">
            {app.subscriptions.roster().by_use
              ? 'Ordered by which agents you used most on your machines in the last 30 days. Drag one and the order is yours.'
              : 'No record of which agents you use was found on your machines, so the most widely used come first. Drag one and the order is yours.'}
          </p>
        </Show>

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
            <p class="m-0 py-6 fs-12.5 text-[var(--sy-text-muted)]" data-testid="agents-empty">
              No agent is signed in yet. Connect a machine with an agent signed in, or add one with Add agent.
            </p>
          }
        >
          <ul class="m-0 p-0 list-none flex flex-col gap-1.5" data-testid="agents-list">
            <For each={rows()} keyed={(p) => p.id}>
              {(p) => {
                const account = () => accountsById()[p().id];
                const health = () => {
                  const a = account();
                  return a ? accountHealth(a) : 'unknown';
                };
                const usage = () => usageText(account());
                const on = () => p().status !== 'disabled';
                const models = () => account()?.models ?? [];
                const efforts = () => models().find((m) => m.id === p().default_model)?.efforts ?? [];
                return (
                  <li
                    class={[
                      'rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-1)] px-3.5 py-2.5',
                      over() === p().id && dragging() !== p().id
                        ? 'shadow-[inset_0_0_0_2px_var(--sy-blue)]'
                        : 'shadow-[inset_0_0_0_1px_var(--sy-border-subtle)]',
                      dragging() === p().id ? 'opacity-50' : '',
                    ]}
                    data-subscription={p().id}
                    data-testid="agent-row"
                    onDragOver={(e) => {
                      if (!dragging()) return;
                      e.preventDefault();
                      setOver(p().id);
                    }}
                    onDrop={(e) => {
                      e.preventDefault();
                      drop(p().id);
                    }}
                  >
                    <div class="flex flex-wrap items-center gap-x-4 gap-y-2">
                      <div class={['flex items-center gap-2 min-w-[260px] flex-1', on() ? '' : 'opacity-60']}>
                        <button
                          type="button"
                          class="sy-icon-btn sy-icon-btn-sm cursor-grab text-[var(--sy-text-muted)]"
                          draggable="true"
                          aria-label={`Move ${p().name}: drag, or press the up and down arrows`}
                          title="Drag to change the order"
                          data-testid="agent-move"
                          onDragStart={(e) => {
                            setDragging(p().id);
                            if (e.dataTransfer) {
                              e.dataTransfer.effectAllowed = 'move';
                              e.dataTransfer.setData('text/plain', p().id);
                              const row = e.currentTarget.closest('li');
                              if (row) e.dataTransfer.setDragImage(row, 12, 12);
                            }
                          }}
                          onDragEnd={() => {
                            setDragging(null);
                            setOver(null);
                          }}
                          onKeyDown={(e) => nudge(e, p().id)}
                        >
                          <Icon name="grip" size={14} />
                        </button>
                        <button
                          type="button"
                          role="radio"
                          aria-checked={p().orchestrator ? 'true' : 'false'}
                          aria-label={`Run the Orchestrator on ${p().name}`}
                          title={
                            p().orchestrator
                              ? 'The Orchestrator runs on this one. Click to let Syre choose.'
                              : 'Run the Orchestrator on this one'
                          }
                          class={[
                            'sy-icon-btn sy-icon-btn-sm',
                            p().orchestrator ? 'text-[var(--sy-amber)]' : 'text-[var(--sy-text-muted)] opacity-50',
                          ]}
                          data-testid="agent-crown"
                          disabled={!on() && !p().orchestrator}
                          onClick={() => void act(() => app.subscriptions.crown(p().orchestrator ? '' : p().id))}
                        >
                          <Icon name="crown" size={15} />
                        </button>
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
                      <div class="flex items-center gap-1.5">
                        <select
                          class="sy-field fs-12 w-[170px]"
                          aria-label={`Model for ${p().name}`}
                          data-testid="agent-model"
                          disabled={models().length === 0}
                          onChange={(e) => {
                            const model = e.currentTarget.value;
                            void act(() =>
                              app.subscriptions.update(p().id, { default_model: model, default_effort: '' }),
                            );
                          }}
                        >
                          <option value="" selected={!p().default_model}>
                            Agent's default model
                          </option>
                          <For each={models()} keyed={(m) => m.id}>
                            {(m) => (
                              <option value={m().id} selected={m().id === p().default_model}>
                                {m().display_name || m().id}
                              </option>
                            )}
                          </For>
                        </select>
                        <select
                          class="sy-field fs-12 w-[130px]"
                          aria-label={`Effort for ${p().name}`}
                          data-testid="agent-effort"
                          disabled={efforts().length === 0}
                          onChange={(e) => {
                            const effort = e.currentTarget.value;
                            void act(() => app.subscriptions.update(p().id, { default_effort: effort }));
                          }}
                        >
                          <option value="" selected={!p().default_effort}>
                            Default effort
                          </option>
                          <For each={efforts()} keyed={(ef) => ef.id}>
                            {(ef) => (
                              <option value={ef().id} selected={ef().id === p().default_effort}>
                                {ef().label || ef().id}
                              </option>
                            )}
                          </For>
                        </select>
                      </div>
                      <div class="flex items-center gap-1.5 ml-auto">
                        <label class="inline-flex items-center gap-1.5 fs-11.5 text-[var(--sy-text-secondary)] cursor-pointer select-none">
                          <input
                            type="checkbox"
                            role="switch"
                            data-testid="agent-active"
                            aria-label={`${p().name} is active`}
                            checked={on()}
                            aria-checked={on() ? 'true' : 'false'}
                            onChange={(e) => {
                              const next = e.currentTarget.checked;
                              void act(() => app.subscriptions.update(p().id, { status: next ? 'active' : 'disabled' }));
                            }}
                          />
                          Active
                        </label>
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

        <Show when={bare().length > 0}>
          <h3 class="m-0 mt-2 fs-11.5 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]">
            Installed, no subscription · {bare().length}
          </h3>
          <ul class="m-0 p-0 list-none flex flex-col gap-1.5" data-testid="agents-installed">
            <For each={bare()} keyed={(a) => a}>
              {(a) => (
                <li
                  class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-1)] shadow-[inset_0_0_0_1px_var(--sy-border-subtle)] px-3.5 py-2.5 flex flex-wrap items-center gap-x-4 gap-y-2"
                  data-agent={a()}
                  data-testid="agent-installed-row"
                >
                  <div class={['flex items-center gap-2 min-w-[220px] flex-1', inactive().has(a()) ? 'opacity-60' : '']}>
                    <Icon name={a()} size={16} />
                    <div class="min-w-0">
                      <div class="truncate fs-13 font-medium text-[var(--sy-text)]">{agentLabel(a())}</div>
                      <div class="fs-11.5 text-[var(--sy-text-muted)]">
                        {inactive().has(a()) ? 'Off: Syre does not use it' : 'Installed, not signed in through Syre'}
                      </div>
                    </div>
                  </div>
                  <div class="flex items-center gap-1.5 ml-auto">
                    <label class="inline-flex items-center gap-1.5 fs-11.5 text-[var(--sy-text-secondary)] cursor-pointer select-none">
                      <input
                        type="checkbox"
                        role="switch"
                        data-testid="agent-installed-active"
                        aria-label={`${agentLabel(a())} is active`}
                        checked={!inactive().has(a())}
                        aria-checked={!inactive().has(a()) ? 'true' : 'false'}
                        onChange={(e) => {
                          const next = e.currentTarget.checked;
                          void act(() => app.subscriptions.setAgentActive(a(), next));
                        }}
                      />
                      Active
                    </label>
                    <Show when={isSubscriptionProvider(a())}>
                      <button
                        type="button"
                        class="sy-btn sy-btn-sm sy-btn-soft fs-11"
                        data-testid="agent-installed-setup"
                        onClick={() => app.subscriptions.openAddAgent(a() as SubscriptionProviderId)}
                      >
                        Set up
                      </button>
                    </Show>
                  </div>
                </li>
              )}
            </For>
          </ul>
        </Show>
      </div>
    </div>
  );
}

export default AgentsView;
