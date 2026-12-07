import { For, Match, Show, Switch, createMemo, createSignal, onSettled } from 'solid-js';
import { useApp } from '../core/app-context';
import {
  type DiscoveredGuest,
  type HostGuestDiscovery,
  type LocalHostInfo,
  type SSHBootstrapResult,
  type SSHHost,
  type SSHHostKey,
  SSH_STAGE_HOST_KEY_CONFIRMATION,
  type Worker,
} from '../core/models/syre.models';
import type { GuestBootstrapEvent, SSHBootstrapEvent } from '../core/services/api-client.service';
import { Icon } from '../shared/Icon';
import { Tooltip } from '../shared/Tooltip';
import { onTabListKeyDown } from '../shared/tablist-keys';
import { ManualJoin } from './ManualJoin';

/** Matches an ~/.ssh/config host to a registered machine (by name, host group or hostname). */
export function workerMatchesHost(w: Worker, host: SSHHost): boolean {
  const alias = host.alias.toLowerCase();
  // A machine the hub installed over ssh is exactly its target (aliases may share a HostName).
  if (w.ssh_target) return w.ssh_target.toLowerCase() === alias;
  return (
    w.name.toLowerCase() === alias ||
    w.host_group.toLowerCase() === alias ||
    (!!host.hostname && w.name.toLowerCase() === host.hostname.toLowerCase())
  );
}

function needsHostKeyConfirmation(r: SSHBootstrapResult): boolean {
  return (
    !r.ok &&
    (!!r.host_key_confirmation_required || r.stage === SSH_STAGE_HOST_KEY_CONFIRMATION) &&
    (r.host_keys?.length ?? 0) > 0
  );
}

/** What adding this machine will do, shown under its name. */
export function localHostSummary(local: LocalHostInfo): string {
  if (local.connected) return local.added ? 'syred is running · added' : 'syred is running — will attach';
  if (!local.syred_found) return `syred not found: ${local.fix || 'install syred next to syre or on PATH'}`;
  if (local.error) return local.error;
  if (local.launch_state === 'failed') return `Could not start syred: ${local.launch_error || 'unknown error'}`;
  return 'Will start syred (installed to start at login)';
}

function isAbort(err: unknown): boolean {
  return err instanceof DOMException && err.name === 'AbortError';
}

export interface AddMachinePanelProps {
  /** Opened automatically on a hub's first run. */
  firstRun?: boolean;
  /** User asked to see an already-added machine. */
  onInspectMachine?: (workerId: string) => void;
  class?: string;
}

/**
 * Add a machine: this machine, hosts from ~/.ssh/config with one-click bootstrap, or a
 * one-time join code. The Machines dialog's add pane (SYR-FJA2T).
 */
export function AddMachinePanel(props: AddMachinePanelProps) {
  const app = useApp();

  const [sshHosts, setSshHosts] = createSignal<SSHHost[]>([]);
  const [sshHostsLoading, setSshHostsLoading] = createSignal(false);
  const [customSshTarget, setCustomSshTarget] = createSignal('');
  const [bootstrappingTarget, setBootstrappingTarget] = createSignal('');
  const [sshStageLabel, setSshStageLabel] = createSignal('');
  const [sshStageDetail, setSshStageDetail] = createSignal('');
  const [sshStatusMsg, setSshStatusMsg] = createSignal('');
  const [sshErrorMsg, setSshErrorMsg] = createSignal('');
  /** Which way to add: this machine and ssh hosts, or a manual join code. */
  const [tab, setTab] = createSignal<'auto' | 'manual'>('auto');
  const [sandbox, setSandbox] = createSignal(false);
  const [enableMock, setEnableMock] = createSignal(false);
  /** Unknown host key awaiting the operator's fingerprint confirmation. */
  const [hostKeyPrompt, setHostKeyPrompt] = createSignal<{ target: string; keys: SSHHostKey[] } | null>(null);

  const [guestHosts, setGuestHosts] = createSignal<HostGuestDiscovery[]>([]);
  const [guestsLoading, setGuestsLoading] = createSignal(false);
  const [bootstrappingGuestKey, setBootstrappingGuestKey] = createSignal('');
  const [guestStageLabel, setGuestStageLabel] = createSignal('');
  const [guestStageDetail, setGuestStageDetail] = createSignal('');
  const [guestStatusMsg, setGuestStatusMsg] = createSignal('');
  const [guestErrorMsg, setGuestErrorMsg] = createSignal('');
  const [expandedContainers, setExpandedContainers] = createSignal<Record<string, boolean>>({});
  const [containerFilter, setContainerFilter] = createSignal('');

  /** The local machine being added (by worker id), followed until it is online. */
  const [localAddId, setLocalAddId] = createSignal('');
  const [localBusy, setLocalBusy] = createSignal(false);
  const [localMsg, setLocalMsg] = createSignal('');
  const [localError, setLocalError] = createSignal('');

  let bootstrapAbort: AbortController | null = null;
  const timers = new Set<ReturnType<typeof setTimeout>>();
  let destroyed = false;

  const hostKeyChanged = createMemo(() => /host key .* has changed/i.test(sshErrorMsg()));
  const local = () => app.setup.local();
  const localWSLDefault = () => app.setup.localWSLDefault();

  const localSummary = createMemo(() => {
    const lh = local();
    return lh ? localHostSummary(lh) : '';
  });

  const localPhase = createMemo<'idle' | 'starting' | 'online' | 'failed'>(() => {
    const id = localAddId();
    if (!id) return 'idle';
    const w = app.fleet.workersById()[id];
    if (w?.status === 'online') return 'online';
    if (w?.launch_state === 'failed') return 'failed';
    return 'starting';
  });

  function hostVMs(host: HostGuestDiscovery): DiscoveredGuest[] {
    const localWSL = localWSLDefault()?.distro.toLowerCase() ?? '';
    return (host.guests ?? []).filter((g) => {
      if (g.is_container) return false;
      // Avoid duplicating the local default WSL distro already shown under "This machine".
      if (host.is_local && g.kind === 'wsl' && localWSL && g.target.toLowerCase() === localWSL) {
        return false;
      }
      return true;
    });
  }

  function hostContainers(host: HostGuestDiscovery): DiscoveredGuest[] {
    return (host.guests ?? []).filter((g) => !!g.is_container);
  }

  const visibleGuestHosts = createMemo(() =>
    guestHosts().filter((h) => hostVMs(h).length > 0 || hostContainers(h).length > 0),
  );

  function filteredContainers(host: HostGuestDiscovery): DiscoveredGuest[] {
    const q = containerFilter().trim().toLowerCase();
    const list = hostContainers(host);
    if (!q) return list;
    return list.filter((c) => c.label.toLowerCase().includes(q) || c.target.toLowerCase().includes(q));
  }

  function toggleContainers(hostKey: string): void {
    setExpandedContainers((m) => ({ ...m, [hostKey]: !m[hostKey] }));
  }

  function containersExpanded(hostKey: string): boolean {
    return !!expandedContainers()[hostKey];
  }

  function guestKey(hostId: string, kind: string, target: string): string {
    return `${hostId}:${kind}:${target}`;
  }

  function later(fn: () => void, ms: number): void {
    const t = setTimeout(() => {
      timers.delete(t);
      fn();
    }, ms);
    timers.add(t);
  }

  async function loadGuests(refresh: boolean): Promise<void> {
    setGuestsLoading(true);
    try {
      const res = await app.api.discoverGuests({ refresh });
      if (!destroyed) setGuestHosts(res.hosts ?? []);
    } catch {
      if (!destroyed) setGuestHosts([]);
    } finally {
      if (!destroyed) setGuestsLoading(false);
    }
  }

  function watchLocal(): void {
    if (destroyed) return;
    const phase = localPhase();
    if (phase === 'online' || phase === 'failed') {
      void app.setup.load();
      return;
    }
    later(() => {
      void app.fleet.refresh().then(() => watchLocal());
    }, 2000);
  }

  async function addLocal(): Promise<void> {
    if (localBusy()) return;
    setLocalBusy(true);
    setLocalMsg('');
    setLocalError('');
    try {
      const res = await app.api.addLocalWorker();
      app.setup.markCompleted();
      setLocalAddId(res.worker_id);
      await app.fleet.refresh();
      if (res.state === 'connected') {
        setLocalMsg(`Attached the syred running on ${local()?.hostname ?? 'this machine'}.`);
      }
      watchLocal();
    } catch (err) {
      setLocalError(err instanceof Error ? err.message : 'Could not add this machine');
    } finally {
      setLocalBusy(false);
    }
  }

  function inspectSSHHostMachine(host: SSHHost): void {
    const match = app.fleet.workers().find((w) => workerMatchesHost(w, host));
    if (match) {
      props.onInspectMachine?.(match.id);
    }
  }

  function onBootstrapEvent(ev: SSHBootstrapEvent): void {
    switch (ev.type) {
      case 'stage': {
        const stage = ev as { label?: string; detail?: string };
        setSshStageLabel(stage.label || 'Working');
        setSshStageDetail(stage.detail || '');
        break;
      }
      default:
        break;
    }
  }

  async function bootstrapSSHHost(target: string, acceptHostKey?: string): Promise<void> {
    const clean = target.trim();
    if (!clean || bootstrappingTarget()) return;
    setHostKeyPrompt(null);
    setBootstrappingTarget(clean);
    setSshStageLabel('Connecting');
    setSshStageDetail(`Reaching ${clean} over SSH...`);
    setSshStatusMsg('');
    setSshErrorMsg('');
    const abort = new AbortController();
    bootstrapAbort = abort;
    try {
      const result = await app.api.bootstrapSSH(
        {
          target: clean,
          sandbox: sandbox(),
          enable_mock: enableMock(),
          accept_host_key: acceptHostKey || undefined,
        },
        { signal: abort.signal, onEvent: (ev) => onBootstrapEvent(ev) },
      );
      if (needsHostKeyConfirmation(result)) {
        setHostKeyPrompt({ target: clean, keys: result.host_keys ?? [] });
        return;
      }
      if (!result.ok) {
        setSshErrorMsg(result.error || `Failed to add ${clean}`);
        return;
      }
      app.setup.markCompleted();
      setSshStatusMsg(result.message || `syred ready on ${clean}.`);
      setSshHosts((list) =>
        list.map((h) => (h.alias === clean || h.display === clean ? { ...h, added: true } : h)),
      );
      later(() => void app.fleet.refresh(), 1200);
    } catch (err) {
      if (isAbort(err)) return;
      setSshErrorMsg(err instanceof Error ? err.message : `SSH bootstrap failed for ${clean}`);
    } finally {
      if (bootstrapAbort === abort) bootstrapAbort = null;
      setBootstrappingTarget('');
      setSshStageLabel('');
      setSshStageDetail('');
    }
  }

  async function confirmHostKey(key: SSHHostKey): Promise<void> {
    const prompt = hostKeyPrompt();
    if (!prompt) return;
    await bootstrapSSHHost(prompt.target, key.fingerprint);
  }

  async function bootstrapCustomSSH(ev: SubmitEvent): Promise<void> {
    ev.preventDefault();
    const target = customSshTarget().trim();
    if (!target) return;
    await bootstrapSSHHost(target);
    if (!sshErrorMsg() && !hostKeyPrompt()) {
      setCustomSshTarget('');
    }
  }

  async function bootstrapGuest(hostWorkerId: string, kind: string, target: string): Promise<void> {
    const key = guestKey(hostWorkerId, kind, target);
    if (bootstrappingGuestKey()) return;
    setBootstrappingGuestKey(key);
    setGuestStageLabel('Probing guest');
    setGuestStageDetail(`Preparing ${target}...`);
    setGuestStatusMsg('');
    setGuestErrorMsg('');
    const abort = new AbortController();
    bootstrapAbort = abort;
    try {
      const result = await app.api.bootstrapGuest(
        {
          host_worker_id: hostWorkerId || undefined,
          kind,
          target,
          sandbox: sandbox(),
          enable_mock: enableMock(),
        },
        {
          signal: abort.signal,
          onEvent: (ev: GuestBootstrapEvent) => {
            if (ev.type === 'stage') {
              const st = ev as { label?: string; detail?: string };
              setGuestStageLabel(st.label || 'Working');
              setGuestStageDetail(st.detail || '');
            }
          },
        },
      );
      if (!result.ok) {
        setGuestErrorMsg(result.error || `Failed to add ${target}`);
        return;
      }
      app.setup.markCompleted();
      setGuestStatusMsg(`syred ready on ${result.name || target}.`);
      await Promise.all([app.setup.load(), loadGuests(true), app.fleet.refresh()]);
    } catch (err) {
      if (isAbort(err)) return;
      setGuestErrorMsg(err instanceof Error ? err.message : `Guest bootstrap failed for ${target}`);
    } finally {
      if (bootstrapAbort === abort) bootstrapAbort = null;
      setBootstrappingGuestKey('');
      setGuestStageLabel('');
      setGuestStageDetail('');
    }
  }

  onSettled(() => {
    destroyed = false;
    void app.setup.load();
    void loadGuests(false);
    setSshHostsLoading(true);
    void app.api
      .listSSHHosts()
      .then((res) => {
        if (!destroyed) setSshHosts(res.hosts ?? []);
      })
      .catch(() => {
        if (!destroyed) setSshHosts([]);
      })
      .finally(() => {
        if (!destroyed) setSshHostsLoading(false);
      });

    return () => {
      destroyed = true;
      bootstrapAbort?.abort();
      for (const t of timers) clearTimeout(t);
      timers.clear();
    };
  });

  return (
    <div class={['space-y-5', props.class]} data-testid="add-machine-panel">
      <div class="flex items-start justify-between gap-3">
        <div>
          <h3 class="fs-15 font-semibold text-[var(--sy-text)] m-0" id="add-machine-title">
            {props.firstRun ? 'Add your first machine' : 'Add a machine'}
          </h3>
          <p class="fs-12 text-[var(--sy-text-muted)] mt-1 mb-0 leading-relaxed">
            <Show
              when={props.firstRun}
              fallback={
                <>
                  A VPS, a Mac mini, a box at home: Syre reaches it over ssh, or it joins with a
                  one-time code. Agents there keep running while your laptop sleeps.
                </>
              }
            >
              Agents run on machines you connect. Start with this one, add others over ssh, or close
              this to use Syre as a control plane only.
            </Show>
          </p>
        </div>
      </div>

      <div
        class="flex items-center gap-1 rounded-lg bg-[var(--sy-surface-well)] p-1 fs-12"
        role="tablist"
        aria-label="How to add the machine"
        onKeyDown={onTabListKeyDown}
      >
        <button
          type="button"
          role="tab"
          id="add-machine-tab-auto"
          aria-selected={tab() === 'auto' ? 'true' : 'false'}
          tabindex={tab() === 'auto' ? 0 : -1}
          onClick={() => setTab('auto')}
          class={[
            'flex-1 rounded-md px-3 py-1.5 transition cursor-pointer',
            {
              'bg-[var(--sy-surface-2)] text-[var(--sy-text)] font-medium shadow-[var(--sy-shadow-raised)]':
                tab() === 'auto',
              'text-[var(--sy-text-secondary)] hover:text-[var(--sy-text)] hover:bg-[var(--sy-raised)]':
                tab() !== 'auto',
            },
          ]}
          data-testid="add-machine-tab-auto"
        >
          This machine &amp; ssh
        </button>
        <button
          type="button"
          role="tab"
          id="add-machine-tab-manual"
          aria-selected={tab() === 'manual' ? 'true' : 'false'}
          tabindex={tab() === 'manual' ? 0 : -1}
          onClick={() => setTab('manual')}
          class={[
            'flex-1 rounded-md px-3 py-1.5 transition cursor-pointer',
            {
              'bg-[var(--sy-surface-2)] text-[var(--sy-text)] font-medium shadow-[var(--sy-shadow-raised)]':
                tab() === 'manual',
              'text-[var(--sy-text-secondary)] hover:text-[var(--sy-text)] hover:bg-[var(--sy-raised)]':
                tab() !== 'manual',
            },
          ]}
          data-testid="add-machine-tab-manual"
        >
          Manual
        </button>
      </div>

      <Show
        when={tab() === 'auto'}
        fallback={
          <div role="tabpanel" aria-labelledby="add-machine-tab-manual">
            <ManualJoin />
          </div>
        }
      >
        {/* This machine (the hub's host) */}
        <div class="space-y-2" data-testid="local-host">
          <div class="fs-11 text-[var(--sy-text-muted)]">This machine</div>
          <Switch>
            <Match when={app.setup.loading() && !local()}>
              <div class="rounded-lg bg-[var(--sy-surface-card)] px-3 py-3 fs-12 text-[var(--sy-text-muted)]">
                Looking for syred...
              </div>
            </Match>
            <Match when={local()}>
              {(lh) => (
                <div class="flex items-center justify-between gap-3 rounded-lg px-2 py-1.5 hover:bg-[var(--sy-raised)] transition">
                  <div class="flex items-center gap-2.5 min-w-0">
                    <Icon name="monitor" size={14} class="text-[var(--sy-text-muted)]" />
                    <div class="min-w-0">
                      <div class="fs-12.5 font-medium text-[var(--sy-text)] truncate">
                        This machine ({lh().hostname})
                      </div>
                      <Tooltip text={localSummary()}>
                        <div
                          class={[
                            'fs-11.5 truncate',
                            {
                              'text-[var(--sy-text-muted)]':
                                lh().syred_found && !lh().error && lh().launch_state !== 'failed',
                              'text-[var(--sy-red)]':
                                !lh().syred_found || !!lh().error || lh().launch_state === 'failed',
                            },
                          ]}
                          data-testid="local-host-state"
                        >
                          {localSummary()}
                        </div>
                      </Tooltip>
                    </div>
                  </div>
                  <div class="shrink-0">
                    <Switch>
                      <Match when={localPhase() === 'online' || (lh().added && lh().connected)}>
                        <span class="inline-flex items-center gap-1.5 px-2 py-1 fs-11 text-[var(--sy-green)]">
                          <Icon name="check-circle" size={13} />
                          <span>Online</span>
                        </span>
                      </Match>
                      <Match when={localPhase() === 'starting'}>
                        <span class="inline-flex items-center gap-1.5 rounded-md bg-[var(--sy-raised)] px-3 py-1 fs-11 text-[var(--sy-text)]">
                          <span class="h-2.5 w-2.5 rounded-full border-[1.5px] border-[var(--sy-blue)] border-t-transparent sy-ring-spin" />
                          <span>Starting syred...</span>
                        </span>
                      </Match>
                      <Match when={lh().syred_found || lh().connected}>
                        <button
                          type="button"
                          disabled={localBusy() || (!lh().connected && !lh().worker_id)}
                          onClick={() => void addLocal()}
                          class="sy-btn sy-btn-sm sy-btn-soft"
                          data-testid="add-local"
                        >
                          {lh().connected
                            ? 'Attach'
                            : localPhase() === 'failed' || lh().launch_state === 'failed'
                              ? 'Retry'
                              : 'Add'}
                        </button>
                      </Match>
                    </Switch>
                  </div>
                </div>
              )}
            </Match>
            <Match when={app.setup.error()}>
              {(err) => (
                <div class="rounded-lg bg-[var(--sy-surface-card)] px-3 py-3 fs-12 text-[var(--sy-text-muted)]">
                  Could not check this machine: {err()}
                </div>
              )}
            </Match>
          </Switch>

          <Show when={localMsg()}>
            {(msg) => (
              <div class="rounded-lg bg-[var(--sy-green-soft)] px-3 py-2.5 fs-11.5 text-[var(--sy-green)]">
                {msg()}
              </div>
            )}
          </Show>
          <Show when={localError()}>
            {(err) => (
              <div
                role="alert"
                class="rounded-lg bg-[var(--sy-red-soft)] px-3 py-2.5 fs-11.5 text-[var(--sy-red)] break-words"
              >
                {err()}
              </div>
            )}
          </Show>

          <Show when={localWSLDefault()}>
            {(wsl) => (
              <div
                class="flex items-center justify-between gap-3 rounded-lg px-2 py-1.5 hover:bg-[var(--sy-raised)] transition"
                data-testid="local-wsl-default"
              >
                <div class="flex items-center gap-2.5 min-w-0">
                  <Icon name="shell" size={14} class="text-[var(--sy-text-muted)]" />
                  <div class="min-w-0">
                    <div class="fs-12.5 font-medium text-[var(--sy-text)] truncate">
                      WSL · {wsl().distro}
                    </div>
                    <div class="fs-11.5 text-[var(--sy-text-muted)] truncate">
                      {wsl().added
                        ? wsl().connected
                          ? 'Default local WSL · online'
                          : 'Default local WSL · added'
                        : 'Default local WSL distro — proxied without SSH'}
                    </div>
                  </div>
                </div>
                <div class="shrink-0">
                  <Switch>
                    <Match when={wsl().added && wsl().worker_id}>
                      <button
                        type="button"
                        onClick={() => props.onInspectMachine?.(wsl().worker_id!)}
                        class="sy-btn sy-btn-sm"
                      >
                        <Icon name="check-circle" size={13} />
                        <span>{wsl().connected ? 'Online · Details' : 'Added · Details'}</span>
                      </button>
                    </Match>
                    <Match when={bootstrappingGuestKey() === guestKey('', 'wsl', wsl().distro)}>
                      <span class="inline-flex items-center gap-1.5 rounded-md bg-[var(--sy-raised)] px-3 py-1 fs-11 text-[var(--sy-text)]">
                        <span class="h-2.5 w-2.5 rounded-full border-[1.5px] border-[var(--sy-blue)] border-t-transparent sy-ring-spin" />
                        <span>{guestStageLabel() || 'Installing...'}</span>
                      </span>
                    </Match>
                    <Match when={true}>
                      <button
                        type="button"
                        disabled={!!bootstrappingGuestKey()}
                        onClick={() => void bootstrapGuest('', 'wsl', wsl().distro)}
                        class="sy-btn sy-btn-sm sy-btn-soft"
                        data-testid="add-local-wsl"
                      >
                        Add
                      </button>
                    </Match>
                  </Switch>
                </div>
              </div>
            )}
          </Show>
        </div>

        {/* Discovered WSL distros, VMs & containers on connected hosts (Tier 2 on-demand) */}
        <Show when={guestsLoading() || visibleGuestHosts().length > 0}>
          <div class="space-y-2" data-testid="discovered-guests">
            <div class="flex items-center justify-between">
              <div class="fs-11 text-[var(--sy-text-muted)]">WSL, VMs &amp; containers</div>
              <button
                type="button"
                disabled={guestsLoading()}
                onClick={() => void loadGuests(true)}
                class="fs-11 text-[var(--sy-text-muted)] hover:text-[var(--sy-text)] transition cursor-pointer"
              >
                {guestsLoading() ? 'Scanning...' : 'Refresh'}
              </button>
            </div>
            <For each={visibleGuestHosts()} keyed={(host) => host.host_worker_id || host.host_name}>
              {(host) => {
                const hostKey = () => host().host_worker_id || host().host_name;
                return (
                  <div class="space-y-1 rounded-lg bg-[var(--sy-surface-card)] p-2">
                    <div class="fs-11 font-medium text-[var(--sy-text-secondary)] px-1">
                      {host().is_local ? 'This machine' : host().host_name}
                    </div>
                    <For each={hostVMs(host())}>
                      {(g) => (
                        <div
                          class="flex items-center justify-between gap-3 rounded-md px-2 py-1 hover:bg-[var(--sy-raised)] transition"
                          data-testid="guest-vm-row"
                        >
                          <div class="min-w-0">
                            <div class="fs-12 font-medium text-[var(--sy-text)] truncate">
                              {g.label}
                              <span class="ml-1 fs-10.5 text-[var(--sy-text-muted)] uppercase">
                                {g.kind}
                              </span>
                            </div>
                            <div class="fs-11 text-[var(--sy-text-muted)] truncate">
                              {g.is_default ? 'Default · ' : ''}
                              {g.state}
                            </div>
                          </div>
                          <div class="shrink-0">
                            <Switch>
                              <Match when={g.added && g.worker_id}>
                                <button
                                  type="button"
                                  onClick={() => props.onInspectMachine?.(g.worker_id!)}
                                  class="sy-btn sy-btn-sm"
                                >
                                  <Icon name="check-circle" size={13} />
                                  <span>Added · Details</span>
                                </button>
                              </Match>
                              <Match
                                when={
                                  bootstrappingGuestKey() ===
                                  guestKey(host().host_worker_id || '', g.kind, g.target)
                                }
                              >
                                <span class="inline-flex items-center gap-1.5 rounded-md bg-[var(--sy-raised)] px-2.5 py-1 fs-11 text-[var(--sy-text)]">
                                  <span class="h-2.5 w-2.5 rounded-full border-[1.5px] border-[var(--sy-blue)] border-t-transparent sy-ring-spin" />
                                  <span>{guestStageLabel() || 'Installing...'}</span>
                                </span>
                              </Match>
                              <Match when={true}>
                                <button
                                  type="button"
                                  disabled={!!bootstrappingGuestKey()}
                                  onClick={() =>
                                    void bootstrapGuest(host().host_worker_id || '', g.kind, g.target)
                                  }
                                  class="sy-btn sy-btn-sm sy-btn-soft"
                                >
                                  Add
                                </button>
                              </Match>
                            </Switch>
                          </div>
                        </div>
                      )}
                    </For>
                    <Show when={hostContainers(host()).length > 0}>
                      <div class="pt-1">
                        <button
                          type="button"
                          onClick={() => toggleContainers(hostKey())}
                          class="w-full flex items-center justify-between px-2 py-1 fs-11 text-[var(--sy-text-muted)] hover:text-[var(--sy-text)] cursor-pointer"
                          data-testid="toggle-containers"
                        >
                          <span>Containers ({hostContainers(host()).length})</span>
                          <span>{containersExpanded(hostKey()) ? 'Hide' : 'Show'}</span>
                        </button>
                        <Show when={containersExpanded(hostKey())}>
                          <div class="space-y-1 pt-1">
                            <input
                              type="text"
                              value={containerFilter()}
                              onInput={(e) => setContainerFilter(e.currentTarget.value)}
                              placeholder="Filter containers..."
                              aria-label="Filter containers"
                              class="sy-field w-full fs-11.5"
                            />
                            <For each={filteredContainers(host())}>
                              {(c) => (
                                <div
                                  class="flex items-center justify-between gap-3 rounded-md px-2 py-1 hover:bg-[var(--sy-raised)] transition"
                                  data-testid="guest-container-row"
                                >
                                  <div class="min-w-0">
                                    <div class="fs-12 text-[var(--sy-text)] truncate">
                                      {c.label}
                                      <Show when={c.is_dev_container}>
                                        <span class="ml-1 fs-10 text-[var(--sy-blue)]">
                                          devcontainer
                                        </span>
                                      </Show>
                                    </div>
                                    <div class="fs-11 text-[var(--sy-text-muted)]">
                                      {c.kind} · {c.state}
                                    </div>
                                  </div>
                                  <div class="shrink-0">
                                    <Switch>
                                      <Match when={c.added && c.worker_id}>
                                        <button
                                          type="button"
                                          onClick={() => props.onInspectMachine?.(c.worker_id!)}
                                          class="sy-btn sy-btn-sm"
                                        >
                                          Added
                                        </button>
                                      </Match>
                                      <Match
                                        when={
                                          bootstrappingGuestKey() ===
                                          guestKey(host().host_worker_id || '', c.kind, c.target)
                                        }
                                      >
                                        <span class="fs-11 text-[var(--sy-text-muted)]">
                                          {guestStageLabel() || 'Installing...'}
                                        </span>
                                      </Match>
                                      <Match when={true}>
                                        <button
                                          type="button"
                                          disabled={!!bootstrappingGuestKey()}
                                          onClick={() =>
                                            void bootstrapGuest(
                                              host().host_worker_id || '',
                                              c.kind,
                                              c.target,
                                            )
                                          }
                                          class="sy-btn sy-btn-sm sy-btn-soft"
                                        >
                                          Add
                                        </button>
                                      </Match>
                                    </Switch>
                                  </div>
                                </div>
                              )}
                            </For>
                          </div>
                        </Show>
                      </div>
                    </Show>
                  </div>
                );
              }}
            </For>
            <Show when={bootstrappingGuestKey() && guestStageDetail()}>
              <div class="rounded-lg bg-[var(--sy-surface-1)] px-3 py-2 flex items-center gap-2 fs-11.5 text-[var(--sy-text-secondary)]">
                <span class="h-2.5 w-2.5 rounded-full border-[1.5px] border-[var(--sy-blue)] border-t-transparent sy-ring-spin shrink-0" />
                <span class="font-medium text-[var(--sy-text)]">{guestStageLabel()}:</span>
                <span class="truncate">{guestStageDetail()}</span>
              </div>
            </Show>
            <Show when={guestStatusMsg()}>
              {(msg) => (
                <div class="rounded-lg bg-[var(--sy-green-soft)] px-3 py-2 fs-11.5 text-[var(--sy-green)]">
                  {msg()}
                </div>
              )}
            </Show>
            <Show when={guestErrorMsg()}>
              {(err) => (
                <div
                  role="alert"
                  class="rounded-lg bg-[var(--sy-red-soft)] px-3 py-2 fs-11.5 text-[var(--sy-red)] break-words"
                >
                  {err()}
                </div>
              )}
            </Show>
          </div>
        </Show>

        {/* From your ssh config */}
        <div class="space-y-2">
          <div class="fs-11 text-[var(--sy-text-muted)]">From your ssh config</div>

          <Switch>
            <Match when={sshHostsLoading()}>
              <div class="py-6 text-center fs-12 text-[var(--sy-text-muted)]">
                Reading ~/.ssh/config...
              </div>
            </Match>
            <Match when={sshHosts().length === 0}>
              <div class="rounded-lg bg-[var(--sy-surface-card)] px-3 py-3 fs-12 text-[var(--sy-text-muted)]">
                No hosts found in{' '}
                <code class="font-mono-ide text-[var(--sy-text-secondary)]">~/.ssh/config</code>.
                Enter an SSH target below or use the manual command.
              </div>
            </Match>
            <Match when={true}>
              <div class="max-h-[290px] overflow-y-auto -mx-1 px-1 space-y-1">
                <For each={sshHosts()} keyed={(host) => host.alias}>
                  {(host) => (
                    <div class="flex items-center justify-between gap-3 rounded-lg px-2 py-1.5 hover:bg-[var(--sy-raised)] transition">
                      <div class="flex items-center gap-2.5 min-w-0">
                        <Icon name="server" size={14} class="text-[var(--sy-text-muted)]" />
                        <span class="fs-12.5 font-medium text-[var(--sy-text)] shrink-0">
                          {host().alias}
                        </span>
                        <span class="fs-12 text-[var(--sy-text-muted)] truncate">
                          {host().display}
                        </span>
                      </div>

                      <div class="shrink-0">
                        <Switch>
                          <Match when={host().added}>
                            <Tooltip text="View machine details or remove">
                              <button
                                type="button"
                                onClick={() => inspectSSHHostMachine(host())}
                                class="sy-btn sy-btn-sm"
                              >
                                <Icon name="check-circle" size={13} />
                                <span>Added · Details</span>
                              </button>
                            </Tooltip>
                          </Match>
                          <Match when={bootstrappingTarget() === host().alias}>
                            <span class="inline-flex items-center gap-1.5 rounded-md bg-[var(--sy-raised)] px-3 py-1 fs-11 text-[var(--sy-text)]">
                              <span class="h-2.5 w-2.5 rounded-full border-[1.5px] border-[var(--sy-blue)] border-t-transparent sy-ring-spin" />
                              <span>{sshStageLabel() || 'Connecting...'}</span>
                            </span>
                          </Match>
                          <Match when={true}>
                            <button
                              type="button"
                              disabled={!!bootstrappingTarget()}
                              onClick={() => void bootstrapSSHHost(host().alias)}
                              class="sy-btn sy-btn-sm sy-btn-soft"
                            >
                              Add
                            </button>
                          </Match>
                        </Switch>
                      </div>
                    </div>
                  )}
                </For>
              </div>
            </Match>
          </Switch>
        </div>

        {/* Or type how ssh reaches it */}
        <div class="pt-1 space-y-1.5">
          <div class="fs-11 text-[var(--sy-text-muted)]">Or type how ssh reaches it</div>
          <form onSubmit={(e) => void bootstrapCustomSSH(e)} class="flex items-center gap-2">
            <input
              type="text"
              name="customSshTarget"
              value={customSshTarget()}
              onInput={(e) => setCustomSshTarget(e.currentTarget.value)}
              placeholder="user@host"
              aria-label="How ssh reaches the machine (user@host)"
              autocomplete="off"
              spellcheck="false"
              class="sy-field flex-1 fs-12.5"
            />
            <button
              type="submit"
              disabled={!customSshTarget().trim() || !!bootstrappingTarget()}
              class="sy-btn sy-btn-soft shrink-0"
            >
              {bootstrappingTarget() && bootstrappingTarget() === customSshTarget().trim()
                ? 'Adding...'
                : 'Add'}
            </button>
          </form>
        </div>

        <Show when={bootstrappingTarget() && sshStageDetail()}>
          <div class="rounded-lg bg-[var(--sy-surface-1)] px-3 py-2.5 flex items-center gap-2 fs-11.5 text-[var(--sy-text-secondary)]">
            <span class="h-2.5 w-2.5 rounded-full border-[1.5px] border-[var(--sy-blue)] border-t-transparent sy-ring-spin shrink-0" />
            <span class="font-medium text-[var(--sy-text)]">{sshStageLabel()}:</span>
            <span class="truncate">{sshStageDetail()}</span>
          </div>
        </Show>

        <Show when={sshStatusMsg()}>
          {(msg) => (
            <div class="rounded-lg bg-[var(--sy-green-soft)] px-3 py-2.5 fs-11.5 text-[var(--sy-green)]">
              {msg()}
            </div>
          )}
        </Show>

        <Show when={hostKeyPrompt()}>
          {(prompt) => (
            <div
              role="alertdialog"
              aria-labelledby="sy-hostkey-title"
              aria-describedby="sy-hostkey-desc"
              class="rounded-lg bg-[var(--sy-amber-soft)] px-3 py-3 space-y-2.5 fs-11.5 text-[var(--sy-text-secondary)]"
            >
              <div id="sy-hostkey-title" class="fs-12.5 font-semibold text-[var(--sy-amber)]">
                Verify the host key for {prompt().target}
              </div>
              <p id="sy-hostkey-desc" class="leading-relaxed m-0">
                Syre has never connected to this machine. Before trusting it, check that a
                fingerprint below matches the one on the machine itself (for example{' '}
                <code class="font-mono-ide text-[var(--sy-text)]">
                  ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub
                </code>
                ). If it does not match, do not continue.
              </p>
              <ul class="space-y-1.5 m-0 p-0 list-none">
                <For each={prompt().keys}>
                  {(key) => (
                    <li class="flex items-center justify-between gap-2 rounded-md bg-[var(--sy-surface-well)] px-3 py-1.5">
                      <div class="min-w-0">
                        <div class="fs-10.5 text-[var(--sy-text-muted)]">{key.type}</div>
                        <code class="font-mono-ide fs-11 text-[var(--sy-text)] break-all">
                          {key.fingerprint}
                        </code>
                      </div>
                      <button
                        type="button"
                        onClick={() => void confirmHostKey(key)}
                        aria-label={`Fingerprint matches; trust ${key.type} key and continue`}
                        class="sy-btn sy-btn-sm sy-btn-soft shrink-0"
                      >
                        It matches, trust it
                      </button>
                    </li>
                  )}
                </For>
              </ul>
              <div class="flex justify-end">
                <button
                  type="button"
                  onClick={() => setHostKeyPrompt(null)}
                  class="rounded-md px-2.5 py-1 fs-11 text-[var(--sy-text-secondary)] hover:text-[var(--sy-text)] cursor-pointer"
                >
                  Cancel
                </button>
              </div>
            </div>
          )}
        </Show>

        <Show when={sshErrorMsg()}>
          {(err) => (
            <Show
              when={hostKeyChanged()}
              fallback={
                <div
                  role="alert"
                  class="rounded-lg bg-[var(--sy-red-soft)] px-3 py-2.5 fs-11.5 text-[var(--sy-red)] break-words"
                >
                  {err()}
                </div>
              }
            >
              <div
                role="alert"
                class="rounded-lg bg-[var(--sy-red-soft)] px-3 py-2.5 fs-12 text-[var(--sy-red)] break-words space-y-1"
              >
                <div class="fs-13 font-semibold text-[var(--sy-red)]">
                  Host key changed: possible man-in-the-middle
                </div>
                <div>{err()}</div>
              </div>
            </Show>
          )}
        </Show>

        <div class="flex items-center gap-3 pt-1 fs-11">
          <label class="inline-flex items-center gap-1.5 text-[var(--sy-text-secondary)] cursor-pointer">
            <input
              type="checkbox"
              checked={sandbox()}
              onChange={(e) => setSandbox(e.currentTarget.checked)}
              class="accent-[var(--sy-blue)]"
            />
            <span>Opt-in sandboxed mode</span>
          </label>
          <label class="inline-flex items-center gap-1.5 text-[var(--sy-text-secondary)] cursor-pointer">
            <input
              type="checkbox"
              checked={enableMock()}
              onChange={(e) => setEnableMock(e.currentTarget.checked)}
              class="accent-[var(--sy-blue)]"
            />
            <span>Include mock driver</span>
          </label>
        </div>
      </Show>
    </div>
  );
}

export default AddMachinePanel;
