import { For, Show, createEffect, createMemo, createSignal, createUniqueId } from 'solid-js';
import type { ChatStatus } from '../../../core/models/agent-chat.models';
import type { ChatSession } from '../../../core/models/syre.models';
import { useApp } from '../../../core/app-context';
import { Contained } from '../../../shared/Contained';
import { Icon } from '../../../shared/Icon';
import { Popover } from '../../../shared/Popover';
import type { SwitchRequest, SwitchResult } from './machine-switch.models';
import { checkoutLocality, headroomLabel, localityLabel, notSwitchableWhy, switchable } from './machine-switch-logic';

export interface MachineSwitchPillProps {
  chat: ChatSession;
  status: ChatStatus | undefined;
  /** The chat's machine, as the strip names it. */
  machineName: string;
}

const errText = (e: unknown) => (e instanceof Error ? e.message : 'The switch failed');

/**
 * The chat's machine as a pill in the chat's header: while the chat is idle it opens the
 * machines the chat can move to (with a subscription of its agent that can chat), each with
 * whether it has a checkout of the chat's repos and its headroom, a subscription and model
 * pick, and Switch. The move runs on the hub (capture, restore, session) and shows here
 * until it answers.
 */
export function MachineSwitchPill(props: MachineSwitchPillProps) {
  const app = useApp();
  // The arrow keys move among radios of one name in the document: one name per pill.
  const radioName = `sy-switch-machine-${createUniqueId()}`;
  const [open, setOpen] = createSignal(false);
  const [target, setTarget] = createSignal('');
  const [account, setAccount] = createSignal('');
  const [model, setModel] = createSignal('');
  const [moving, setMoving] = createSignal<string | null>(null);
  const [error, setError] = createSignal('');

  const can = createMemo(() => switchable(props.status));
  const why = createMemo(() => notSwitchableWhy(props.status));

  createEffect(
    () => props.chat.id,
    (id) => app.changes.ensure(id),
  );
  /** The chat's repos, from the repos its turns snapshotted. */
  const repos = createMemo(() => {
    const ids = new Set<string>();
    for (const t of app.changes.snapshotsOf(props.chat.id)?.turns ?? []) for (const r of t.repos) ids.add(r.repo_id);
    return app.fleet.repos().filter((r) => ids.has(r.id));
  });

  /**
   * Online machines other than the chat's own with the chat's agent installed, while the
   * fleet has a subscription of it that can chat (the vault's subscriptions run on any
   * machine with the CLI; the hub checks the machine can chat with it).
   */
  const machines = createMemo(() => {
    const agent = props.chat.agent ?? props.chat.provider;
    const usable = app.agentAccounts.accounts().filter((a) => a.agent === agent && a.chat_supported && a.auth.state !== 'logged_out');
    if (usable.length === 0) return [];
    return app.fleet
      .workers()
      .filter((w) => w.status === 'online' && w.id !== props.chat.worker_id && (w.agents ?? []).includes(agent))
      .map((w) => ({
        worker: w,
        account: usable.find((a) => a.worker_id === w.id) ?? usable.find((a) => a.id === props.chat.account_id) ?? usable[0],
        locality: checkoutLocality(w, repos()),
        headroom: headroomLabel(w),
      }));
  });

  createEffect(
    () => ({ list: machines(), t: target(), o: open() }),
    ({ list, t, o }) => {
      if (o && list.length > 0 && !list.some((m) => m.worker.id === t)) setTarget(list[0].worker.id);
    },
  );

  const picked = createMemo(() => machines().find((m) => m.worker.id === target()));
  const models = createMemo(() => picked()?.account?.models ?? []);
  const subscriptions = createMemo(() => {
    const agent = props.chat.agent ?? '';
    return app.vault.profiles().filter((p) => p.provider === agent);
  });

  const doSwitch = async () => {
    const m = picked();
    if (!m) return;
    setMoving(m.worker.name);
    setError('');
    try {
      const res = await app.api.request<SwitchResult>(`/api/chats/${encodeURIComponent(props.chat.id)}/switch-machine`, {
        method: 'POST',
        body: JSON.stringify({ worker_id: m.worker.id, account_id: account() || undefined, model: model() || undefined } satisfies SwitchRequest),
      });
      setOpen(false);
      app.toast.showInfo(`Moved to ${m.worker.name}${res.session === 'native' ? '; the session came along.' : '.'}`);
    } catch (e) {
      setError(errText(e));
    } finally {
      setMoving(null);
    }
  };

  return (
    <Contained name="The machine switch" inline>
      <Show
        when={can() || moving()}
        fallback={
          <span
            class="inline-flex items-center gap-1 rounded-full bg-[var(--sy-raised)] px-2 py-0.5 fs-11 text-[var(--sy-text-secondary)]"
            title={why()}
            data-testid="machine-switch-pill"
            aria-disabled="true"
          >
            <Icon name="server" size={11} />
            {props.machineName}
          </span>
        }
      >
        <Popover
          open={open()}
          onOpenChange={(o) => {
            setOpen(o);
            if (o) setError('');
          }}
          label="Switch machine"
          placement="bottom-start"
          triggerClass="inline-flex items-center gap-1 rounded-full bg-[var(--sy-raised)] px-2 py-0.5 fs-11 text-[var(--sy-text-secondary)] hover:bg-[var(--sy-raised-strong)] hover:text-[var(--sy-text)] cursor-pointer sy-focusable"
          triggerTestId="machine-switch-pill"
          triggerAriaLabel={moving() ? `Moving to ${moving()}` : `Machine: ${props.machineName}. Switch machine`}
          trigger={
            <>
              <Show when={moving()} fallback={<Icon name="server" size={11} />}>
                <span class="sy-spinner" style={{ width: '9px', height: '9px' }} />
              </Show>
              <span>{moving() ? `Moving to ${moving()}…` : props.machineName}</span>
              <Icon name="chevron-down" size={10} />
            </>
          }
          panelClass="w-[min(360px,calc(100vw-16px))]"
          panelTestId="machine-switch-panel"
        >
          <form
            class="flex flex-col gap-2 p-2 fs-12"
            onSubmit={(e) => {
              e.preventDefault();
              void doSwitch();
            }}
          >
            <div class="sy-menu-heading">Move this chat to</div>
            <Show
              when={machines().length > 0}
              fallback={
                <p class="m-0 px-2 text-[var(--sy-text-muted)]" role="status">
                  No other online machine has a {props.chat.agent ?? 'matching'} subscription that can chat.
                </p>
              }
            >
              <div role="radiogroup" aria-label="Machine" class="flex flex-col gap-0.5">
                <For each={machines()} keyed={(m) => m.worker.id}>
                  {(m) => (
                    <label
                      class={['flex cursor-pointer items-start gap-2 rounded-[var(--sy-radius-md)] px-2 py-1.5', { 'bg-[var(--sy-raised)]': target() === m().worker.id }]}
                      data-testid="machine-switch-option"
                      data-machine={m().worker.name}
                    >
                      <input
                        type="radio"
                        name={radioName}
                        class="mt-0.5 accent-[var(--sy-blue)]"
                        value={m().worker.id}
                        checked={target() === m().worker.id}
                        onChange={() => setTarget(m().worker.id)}
                      />
                      <span class="flex min-w-0 flex-col">
                        <span class="font-semibold text-[var(--sy-text)]">{m().worker.name}</span>
                        <span class="fs-11 text-[var(--sy-text-muted)]">
                          {[localityLabel(m().locality), m().headroom].filter(Boolean).join(' · ') || 'online'}
                        </span>
                      </span>
                    </label>
                  )}
                </For>
              </div>
              <label class="flex flex-col gap-0.5 px-2">
                <span class="fs-11 text-[var(--sy-text-secondary)]">Subscription</span>
                <select class="sy-field sy-field-sm" value={account()} data-testid="machine-switch-account" onChange={(e) => setAccount(e.currentTarget.value)}>
                  <option value="">Keep this chat's</option>
                  <For each={subscriptions()} keyed={(p) => p.id}>
                    {(p) => <option value={p().id}>{p().name}</option>}
                  </For>
                </select>
              </label>
              <Show when={models().length > 0}>
                <label class="flex flex-col gap-0.5 px-2">
                  <span class="fs-11 text-[var(--sy-text-secondary)]">Model</span>
                  <select class="sy-field sy-field-sm" value={model()} data-testid="machine-switch-model" onChange={(e) => setModel(e.currentTarget.value)}>
                    <option value="">Keep {props.chat.model || 'the default'}</option>
                    <For each={models()} keyed={(md) => md.id}>
                      {(md) => <option value={md().id}>{md().display_name || md().id}</option>}
                    </For>
                  </select>
                </label>
              </Show>
            </Show>
            <Show when={error()}>
              {(e) => (
                <p class="m-0 px-2 text-[var(--sy-red)]" role="alert" data-testid="machine-switch-error">
                  {e()}
                </p>
              )}
            </Show>
            <div class="flex justify-end gap-1.5 px-2 pb-1">
              <button type="button" class="sy-btn sy-btn-sm" onClick={() => setOpen(false)}>
                Cancel
              </button>
              <button type="submit" class="sy-btn sy-btn-sm sy-btn-primary" disabled={!picked() || !!moving()} data-testid="machine-switch-submit">
                {moving() ? 'Moving…' : 'Switch'}
              </button>
            </div>
          </form>
        </Popover>
      </Show>
    </Contained>
  );
}
