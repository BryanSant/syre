import { For, Match, Show, Switch, createEffect, createMemo, createSignal, onSettled, untrack } from 'solid-js';
import { useApp } from '../../core/app-context';
import { installDone, type AgentInstallStatus } from '../../core/models/agent-install.models';
import {
  SIGN_IN_SUBSCRIPTION_PROVIDERS,
  SUBSCRIPTION_PROVIDERS,
  type SubscriptionProviderId,
  authTypeLabel,
  expiryText,
} from '../../core/models/subscription.models';
import { Icon } from '../../shared/Icon';
import { ModalDialog } from '../../shared/ModalDialog';
import {
  type AddAgentStep,
  type SignInWay,
  freshSubscriptionName,
  installedOn,
  endOfDayISO,
  subscriptionHealth,
} from './add-agent-logic';
import { errorText } from '../../shared/error-text';

const STEPS: ReadonlyArray<{ id: AddAgentStep; label: string }> = [
  { id: 'pick', label: 'Agent' },
  { id: 'install', label: 'Install' },
  { id: 'sign_in', label: 'Sign in' },
  { id: 'check', label: 'Check' },
];

/** How long the check waits for a machine to report the new subscription. */
const CHECK_TIMEOUT_MS = 90_000;

function agentLabel(id: SubscriptionProviderId): string {
  return SUBSCRIPTION_PROVIDERS.find((p) => p.id === id)?.label ?? id;
}

/**
 * The Add Agent wizard: pick an agent and a machine; Syre installs the agent's CLI there
 * with its official installer when it's missing; sign in with a subscription (the agent's
 * own sign-in, run by syred) or paste a long-lived token or an API key; then wait until a machine reports the
 * new subscription signed in, when it is in every agent picker.
 */
export default function AddAgentWizard(props: { onClose: () => void }) {
  const app = useApp();

  const [step, setStep] = createSignal<AddAgentStep>('pick');
  const [agent, setAgent] = createSignal<SubscriptionProviderId>(
    untrack(() => app.subscriptions.addAgentFor()) ?? 'claude',
  );
  const [workerId, setWorkerId] = createSignal('');
  const [install, setInstall] = createSignal<AgentInstallStatus | null>(null);
  const [way, setWay] = createSignal<SignInWay>('sign_in');
  const [name, setName] = createSignal('');
  const [secret, setSecret] = createSignal('');
  const [expires, setExpires] = createSignal('');
  const [busy, setBusy] = createSignal(false);
  const [error, setError] = createSignal('');
  /** The subscription the wizard added (or found), checked in the last step. */
  const [subId, setSubId] = createSignal('');
  const [timedOut, setTimedOut] = createSignal(false);

  const machines = createMemo(() => app.fleet.workers().filter((w) => w.status === 'online'));
  const machine = createMemo(() => machines().find((w) => w.id === workerId()));
  const canSignIn = createMemo(() => SIGN_IN_SUBSCRIPTION_PROVIDERS.some((p) => p.id === agent()));
  const existing = createMemo(() => app.subscriptions.list().filter((s) => s.provider === agent()));
  const account = createMemo(() => app.agentAccounts.accounts().find((a) => a.id === subId()));
  const added = createMemo(() => app.subscriptions.list().find((x) => x.id === subId()));
  const health = createMemo(() => subscriptionHealth(account()));
  // The sign-in dialog opens over the wizard's place, not on top of it.
  const signingIn = createMemo(() => app.relogin.request() !== null);

  // Default machine: the hub's own, else the first online one.
  createEffect(
    () => ({ list: machines(), picked: workerId() }),
    ({ list, picked }) => {
      if (picked && list.some((w) => w.id === picked)) return;
      const local = list.find((w) => w.transport === 'local') ?? list[0];
      setWorkerId(local?.id ?? '');
    },
  );

  /** The machine's install progress, for the install this wizard asked for. */
  function onInstallStatus(st: AgentInstallStatus): void {
    if (untrack(() => st.worker_id !== workerId() || st.agent !== agent() || step() !== 'install')) return;
    setInstall(st);
    if (st.state === 'installed' || st.state === 'present') untrack(toSignIn);
  }

  onSettled(() => app.socket.onAgentInstallStatus(onInstallStatus));

  // The check gives up waiting after a while (the subscription still shows once reported).
  createEffect(
    () => (step() === 'check' ? subId() : ''),
    (id) => {
      setTimedOut(false);
      if (!id) return;
      const t = setTimeout(() => setTimedOut(true), CHECK_TIMEOUT_MS);
      return () => clearTimeout(t);
    },
  );

  function toSignIn(): void {
    setError('');
    setWay(canSignIn() ? 'sign_in' : 'secret');
    setName(freshSubscriptionName(agentLabel(agent()), machine()?.name ?? '', app.subscriptions.list()));
    setStep('sign_in');
  }

  async function next(): Promise<void> {
    setError('');
    const w = machine();
    if (!w) {
      setError('Pick a machine that is online.');
      return;
    }
    if (installedOn(w, agent())) {
      toSignIn();
      return;
    }
    setInstall({ worker_id: w.id, agent: agent(), state: 'installing' });
    setStep('install');
    try {
      await app.api.installAgent(w.id, agent());
    } catch (err) {
      setInstall({ worker_id: w.id, agent: agent(), state: 'failed', error: errorText(err) });
    }
  }

  function signIn(): void {
    setError('');
    const n = name().trim();
    if (!n) {
      setError('Give the subscription a name.');
      return;
    }
    app.relogin.show({
      accountId: '',
      provider: agent(),
      loginFlows: app.subscriptions.loginFlows(agent()),
      subscriptionName: n,
      label: n,
      mode: 'add',
      workerId: workerId() || undefined,
      onDone: () => {
        void app.subscriptions.refresh().then(() => {
          const added = app.subscriptions.list().find((s) => s.name === n);
          if (added) {
            setSubId(added.id);
            setStep('check');
          }
        });
      },
    });
  }

  async function saveSecret(): Promise<void> {
    setError('');
    const n = name().trim();
    const value = secret().trim();
    if (!n || !value) {
      setError('A name and a token or an API key are both needed.');
      return;
    }
    setBusy(true);
    try {
      const created = await app.subscriptions.create({
        name: n,
        provider: agent(),
        secret: value,
        expires_at: endOfDayISO(expires()) || undefined,
      });
      setSecret('');
      setExpires('');
      setSubId(created.id);
      setStep('check');
    } catch (err) {
      setError(errorText(err));
    } finally {
      setBusy(false);
    }
  }

  function useExisting(id: string): void {
    setSubId(id);
    setStep('check');
  }

  const stepIndex = () => STEPS.findIndex((s) => s.id === step());

  return (
    <ModalDialog
      open={!signingIn()}
      onOpenChange={(open) => {
        if (!open) props.onClose();
      }}
      title="Add agent"
      testId="add-agent-wizard"
      panelClass="w-[min(40rem,calc(100vw-2rem))] rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-2)] p-4 sm:p-5 max-h-[90vh] overflow-y-auto"
    >
      <ol class="m-0 mb-4 p-0 list-none flex gap-1.5" aria-label="Steps">
        <For each={STEPS}>
          {(s, i) => (
            <li
              class={[
                'flex-1 rounded-full px-2 py-0.5 text-center fs-11',
                i() < stepIndex()
                  ? 'bg-[var(--sy-green-soft)] text-[var(--sy-green)]'
                  : i() === stepIndex()
                    ? 'bg-[var(--sy-blue-soft)] text-[var(--sy-blue)] font-semibold'
                    : 'bg-[var(--sy-surface-well)] text-[var(--sy-text-muted)]',
              ]}
              aria-current={i() === stepIndex() ? 'step' : undefined}
            >
              {s.label}
            </li>
          )}
        </For>
      </ol>

      <Show when={error()}>
        {(e) => (
          <div role="alert" class="mb-3 rounded-[var(--sy-radius-md)] bg-[var(--sy-red-soft)] text-[var(--sy-red)] px-3 py-2 fs-12">
            {e()}
          </div>
        )}
      </Show>

      <Switch>
        <Match when={step() === 'pick'}>
          <div class="space-y-4" data-testid="add-agent-pick">
            <div class="grid grid-cols-3 gap-1.5" role="radiogroup" aria-label="Agent">
              <For each={SUBSCRIPTION_PROVIDERS}>
                {(p) => (
                  <button
                    type="button"
                    role="radio"
                    aria-checked={agent() === p.id ? 'true' : 'false'}
                    data-agent={p.id}
                    class={[
                      'sy-btn sy-btn-soft justify-start fs-12.5',
                      { '!bg-[var(--sy-blue-soft)] !text-[var(--sy-blue)]': agent() === p.id },
                    ]}
                    onClick={() => setAgent(p.id)}
                  >
                    {p.label}
                  </button>
                )}
              </For>
            </div>
            <label class="block space-y-1">
              <span class="fs-11 text-[var(--sy-text-muted)]">On machine</span>
              <select
                class="sy-field w-full"
                name="add_agent_machine"
                value={workerId()}
                onChange={(e) => setWorkerId(e.currentTarget.value)}
              >
                <For each={machines()} keyed={(w) => w.id}>
                  {(w) => (
                    <option value={w().id}>
                      {w().name}
                      {installedOn(w(), agent()) ? ' · installed' : ''}
                    </option>
                  )}
                </For>
              </select>
            </label>
            <p class="m-0 fs-12 text-[var(--sy-text-secondary)]">
              <Show
                when={machine() && installedOn(machine(), agent())}
                fallback={<>Syre installs {agentLabel(agent())} there with its official installer.</>}
              >
                {agentLabel(agent())} is installed there.
              </Show>{' '}
              <Show when={existing().length > 0}>
                The fleet already has {existing().length === 1 ? 'a subscription' : `${existing().length} subscriptions`} for
                it; this adds another.
              </Show>
            </p>
            <div class="flex justify-end">
              <button
                type="button"
                class="sy-btn sy-btn-primary fs-12"
                data-testid="add-agent-next"
                disabled={!machine()}
                onClick={() => void next()}
              >
                Next
              </button>
            </div>
          </div>
        </Match>

        <Match when={step() === 'install'}>
          <div class="space-y-3" data-testid="add-agent-install">
            <Show
              when={install() && installDone(install()!.state)}
              fallback={
                <p class="m-0 flex items-center gap-2 fs-12.5 text-[var(--sy-text)]">
                  <Icon name="refresh" size={14} class="animate-spin" />
                  Installing {agentLabel(agent())} on {machine()?.name ?? 'the machine'}… This can take a few minutes.
                </p>
              }
            >
              <div role="alert" class="rounded-[var(--sy-radius-md)] bg-[var(--sy-red-soft)] text-[var(--sy-red)] px-3 py-2 fs-12 whitespace-pre-wrap break-words">
                {install()?.state === 'unsupported' ? "Syre can't install it there: " : 'The install failed: '}
                {install()?.error}
              </div>
              <div class="flex justify-between">
                <button type="button" class="sy-btn fs-12" onClick={() => setStep('pick')}>
                  Back
                </button>
                <button type="button" class="sy-btn sy-btn-primary fs-12" onClick={() => void next()}>
                  Try again
                </button>
              </div>
            </Show>
          </div>
        </Match>

        <Match when={step() === 'sign_in'}>
          <div class="space-y-3" data-testid="add-agent-sign-in">
            <Show when={install()?.state === 'installed'}>
              <p class="m-0 fs-12 text-[var(--sy-green)]">
                Installed {agentLabel(agent())} {install()?.version}.
              </p>
            </Show>
            <Show when={existing().length > 0}>
              <div class="space-y-1">
                <span class="fs-11 text-[var(--sy-text-muted)]">Use one the fleet has</span>
                <div class="flex flex-wrap gap-1.5">
                  <For each={existing()} keyed={(s) => s.id}>
                    {(s) => (
                      <button type="button" class="sy-btn sy-btn-sm sy-btn-soft" onClick={() => useExisting(s().id)}>
                        {s().name}
                      </button>
                    )}
                  </For>
                </div>
              </div>
            </Show>
            <div class="inline-flex gap-1" role="group" aria-label="How it signs in">
              <Show when={canSignIn()}>
                <button
                  type="button"
                  class={['sy-btn sy-btn-sm sy-btn-soft', { '!bg-[var(--sy-blue-soft)] !text-[var(--sy-blue)]': way() === 'sign_in' }]}
                  aria-pressed={way() === 'sign_in' ? 'true' : 'false'}
                  onClick={() => setWay('sign_in')}
                >
                  Sign in with a subscription
                </button>
              </Show>
              <button
                type="button"
                class={['sy-btn sy-btn-sm sy-btn-soft', { '!bg-[var(--sy-blue-soft)] !text-[var(--sy-blue)]': way() === 'secret' }]}
                aria-pressed={way() === 'secret' ? 'true' : 'false'}
                onClick={() => setWay('secret')}
              >
                Paste a token or an API key
              </button>
            </div>
            <label class="block space-y-1">
              <span class="fs-11 text-[var(--sy-text-muted)]">Name</span>
              <input
                class="sy-field w-full"
                type="text"
                name="add_agent_name"
                value={name()}
                onInput={(e) => setName(e.currentTarget.value)}
              />
            </label>
            <Show
              when={way() === 'secret'}
              fallback={
                <div class="flex items-center justify-between gap-2">
                  <span class="fs-11.5 text-[var(--sy-text-secondary)]">
                    Runs {agentLabel(agent())}&apos;s own sign-in on {machine()?.name ?? 'the machine'}; every machine
                    shares it after.
                  </span>
                  <button type="button" class="sy-btn sy-btn-primary fs-12 shrink-0" data-testid="add-agent-sign-in-start" onClick={signIn}>
                    Sign in
                  </button>
                </div>
              }
            >
              <label class="block space-y-1">
                <span class="fs-11 text-[var(--sy-text-muted)]">
                  Long-lived token or API key (encrypted at rest; never shown again)
                </span>
                <input
                  class="sy-field w-full font-mono-ide"
                  type="password"
                  autocomplete="off"
                  name="add_agent_secret"
                  value={secret()}
                  onInput={(e) => setSecret(e.currentTarget.value)}
                />
              </label>
              <p class="m-0 fs-11.5 text-[var(--sy-text-secondary)]">
                Syre tells which it is. A long-lived token runs on the account&apos;s plan; an API key is billed per
                token. Every machine can use it after.
              </p>
              <label class="block space-y-1">
                <span class="fs-11 text-[var(--sy-text-muted)]">
                  Expires on (optional)
                  <Show when={agent() === 'claude'}>
                    {' '}
                    A <code>claude setup-token</code> token lasts a year: leave this empty for one made today.
                  </Show>
                </span>
                <input
                  class="sy-field"
                  type="date"
                  name="add_agent_expires"
                  value={expires()}
                  onInput={(e) => setExpires(e.currentTarget.value)}
                />
              </label>
              <div class="flex justify-end">
                <button
                  type="button"
                  class="sy-btn sy-btn-primary fs-12"
                  data-testid="add-agent-save-secret"
                  disabled={busy()}
                  onClick={() => void saveSecret()}
                >
                  {busy() ? 'Saving…' : 'Save'}
                </button>
              </div>
            </Show>
          </div>
        </Match>

        <Match when={step() === 'check'}>
          <div class="space-y-3" data-testid="add-agent-check">
            <Switch>
              <Match when={health() === 'ready'}>
                <p class="m-0 flex items-center gap-2 fs-12.5 text-[var(--sy-green)]" data-testid="add-agent-ready">
                  <Icon name="check" size={14} />
                  {account()?.label ?? agentLabel(agent())} works
                  {account()?.auth?.email ? ` (${account()?.auth?.email})` : ''}. It&apos;s in the agent picker.
                </p>
                <Show when={added() && authTypeLabel(added()!.auth_type)}>
                  <p class="m-0 fs-12 text-[var(--sy-text-secondary)]" data-testid="add-agent-kind">
                    {authTypeLabel(added()!.auth_type)}
                    {added()!.billing === 'metered' ? ', billed per token' : ", on the account's plan"}
                    {expiryText(added()!, new Date()) ? `. ${expiryText(added()!, new Date())}.` : '.'}
                  </p>
                </Show>
              </Match>
              <Match when={health() === 'signed_out'}>
                <div role="alert" class="rounded-[var(--sy-radius-md)] bg-[var(--sy-red-soft)] text-[var(--sy-red)] px-3 py-2 fs-12">
                  {account()?.auth?.detail || 'The sign-in was refused.'}
                </div>
              </Match>
              <Match when={timedOut()}>
                <p class="m-0 fs-12.5 text-[var(--sy-text-secondary)]">
                  No machine has checked it yet. It shows in the agent picker once one does.
                </p>
              </Match>
              <Match when={true}>
                <p class="m-0 flex items-center gap-2 fs-12.5 text-[var(--sy-text)]">
                  <Icon name="refresh" size={14} class="animate-spin" />
                  Checking that {agentLabel(agent())} answers…
                </p>
              </Match>
            </Switch>
            <div class="flex justify-between">
              <Show when={health() === 'signed_out'} fallback={<span />}>
                <button type="button" class="sy-btn fs-12" onClick={toSignIn}>
                  Sign in again
                </button>
              </Show>
              <button type="button" class="sy-btn sy-btn-primary fs-12" data-testid="add-agent-done" onClick={() => props.onClose()}>
                Done
              </button>
            </div>
          </div>
        </Match>
      </Switch>
    </ModalDialog>
  );
}
