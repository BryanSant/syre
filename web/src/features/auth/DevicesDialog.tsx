import { For, Match, Show, Switch, createEffect, createMemo, createSignal, onSettled } from 'solid-js';
import { useApp } from '../../core/app-context';
import type { McpCredential, NetworkStatus, PairingCode } from '../../core/models/device.models';
import { displayId } from '../../shared/DisplayId';
import { Icon } from '../../shared/Icon';
import { ModalDialog } from '../../shared/ModalDialog';
import { PushSettings } from './PushSettings';
import { GitSshKeys } from '../githost/GitSshKeys';
import { formatCountdown } from './device-name';
import {
  KIND_ICON,
  KIND_LABEL,
  ago,
  claudeMcpCommand,
  expiresIn,
  mcpJsonSnippet,
  whereFrom,
} from './devices-logic';

export type DevicesView = 'list' | 'add' | 'mcp';

export interface DevicesDialogProps {
  /** Controlled open state; defaults to `true` when conditionally rendered. */
  open?: boolean;
  initialView?: DevicesView;
  onClose: () => void;
}

/**
 * Settings → Devices: every signed-in browser, phone, CLI and MCP client, with Rename and
 * Revoke; "Add a device" (QR + link + code) and "Connect an MCP client".
 */
export function DevicesDialog(props: DevicesDialogProps) {
  const app = useApp();

  const [view, setView] = createSignal<DevicesView>('list');
  const [editingId, setEditingId] = createSignal('');
  const [editName, setEditName] = createSignal('');
  const [confirmId, setConfirmId] = createSignal('');
  const [copied, setCopied] = createSignal('');
  const [actionError, setActionError] = createSignal('');

  const [pc, setPc] = createSignal<PairingCode | null>(null);
  const [pairError, setPairError] = createSignal('');
  const [paired, setPaired] = createSignal<{ name: string } | null>(null);
  const [network, setNetwork] = createSignal<NetworkStatus | null>(null);
  const [networkBusy, setNetworkBusy] = createSignal(false);
  const [networkError, setNetworkError] = createSignal('');
  const [selectedCandidateIdx, setSelectedCandidateIdx] = createSignal(0);
  const [now, setNow] = createSignal(Date.now());

  const [mcp, setMcp] = createSignal<McpCredential | null>(null);
  const [mcpName, setMcpName] = createSignal('Claude Code');
  const [mcpBusy, setMcpBusy] = createSignal(false);
  const [mcpError, setMcpError] = createSignal('');

  let copyTimer: ReturnType<typeof setTimeout> | undefined;

  const loopbackBlocked = createMemo(() => {
    const net = network();
    const c = pc();
    if (c) return !!c.loopback_only;
    return !!net?.loopback_only;
  });

  const candidates = createMemo(() => pc()?.candidates ?? []);

  const activeCandidate = createMemo(() => {
    const list = candidates();
    if (!list.length) return null;
    const idx = Math.min(Math.max(0, selectedCandidateIdx()), list.length - 1);
    return list[idx];
  });

  const activeUrl = createMemo(() => activeCandidate()?.url ?? pc()?.url ?? '');
  const activeQr = createMemo(
    () => activeCandidate()?.qr ?? pc()?.qr ?? { size: 21, path: '' },
  );
  const activeInsecurePublic = createMemo(
    () => !!(activeCandidate()?.insecure_public ?? pc()?.insecure_public),
  );
  const expired = createMemo(() => {
    const c = pc();
    return !!c && now() >= Date.parse(c.expires_at);
  });
  const countdown = createMemo(() => {
    const c = pc();
    return formatCountdown((c ? Date.parse(c.expires_at) : 0) - now());
  });

  const claudeCommand = createMemo(() => {
    const m = mcp();
    return m ? claudeMcpCommand(m.mcp_url, m.token) : '';
  });
  const jsonSnippet = createMemo(() => {
    const m = mcp();
    return m ? mcpJsonSnippet(m.mcp_url, m.token) : '';
  });

  const title = createMemo(
    () => ({ list: 'Devices', add: 'Add a device', mcp: 'Connect an MCP client' })[view()],
  );
  const listError = createMemo(() => actionError() || app.devices.error());

  async function loadNetwork(): Promise<NetworkStatus | null> {
    if (typeof app.api.getNetworkStatus !== 'function') return null;
    try {
      const net = await app.api.getNetworkStatus();
      setNetwork(net);
      return net;
    } catch {
      return null;
    }
  }

  async function mintPairingCode(): Promise<void> {
    try {
      setPc(await app.api.createPairingCode());
      setSelectedCandidateIdx(0);
      setNow(Date.now());
    } catch (err) {
      setPairError(err instanceof Error ? err.message : 'Could not create a code');
    }
  }

  async function openAdd(): Promise<void> {
    setView('add');
    setPc(null);
    setPaired(null);
    setPairError('');
    setNetworkError('');
    setSelectedCandidateIdx(0);
    const net = network() ?? (await loadNetwork());
    if (net?.loopback_only) return;
    await mintPairingCode();
  }

  onSettled(() => {
    void app.devices.load();
    void loadNetwork();
    const timer = setInterval(() => setNow(Date.now()), 1000);
    return () => {
      clearInterval(timer);
      if (copyTimer !== undefined) clearTimeout(copyTimer);
    };
  });

  createEffect(
    () => props.initialView ?? 'list',
    (initial) => {
      if (initial === 'add') void openAdd();
      else setView(initial);
    },
  );

  // The device that redeems the shown code appears live (fleet.update "device").
  createEffect(
    () => app.devices.lastAdded(),
    (d) => {
      const c = pc();
      if (d && c && d.created_by === `pairing code ${c.sid}`) {
        setPaired({ name: d.name });
      }
    },
  );

  async function toggleNetworkAccess(enabled: boolean): Promise<void> {
    setNetworkBusy(true);
    setNetworkError('');
    try {
      const net = await app.api.setNetworkAccess(enabled);
      setNetwork(net);
    } catch (err) {
      setNetworkError(err instanceof Error ? err.message : 'Could not update network access');
    } finally {
      setNetworkBusy(false);
    }
  }

  async function enableNetworkAndPair(): Promise<void> {
    setNetworkBusy(true);
    setNetworkError('');
    try {
      const net = await app.api.setNetworkAccess(true);
      setNetwork(net);
      await mintPairingCode();
    } catch (err) {
      setNetworkError(err instanceof Error ? err.message : 'Could not enable network access');
    } finally {
      setNetworkBusy(false);
    }
  }

  function kindIcon(kind: string): string {
    return KIND_ICON[kind as keyof typeof KIND_ICON] ?? 'monitor';
  }

  function kindLabel(kind: string): string {
    return KIND_LABEL[kind as keyof typeof KIND_LABEL] ?? kind;
  }

  function startRename(id: string, name: string): void {
    setConfirmId('');
    setEditingId(id);
    setEditName(name);
  }

  async function saveRename(event: SubmitEvent, id: string): Promise<void> {
    event.preventDefault();
    const trimmed = editName().trim();
    if (!trimmed) return;
    setActionError('');
    try {
      await app.devices.rename(id, trimmed);
      setEditingId('');
    } catch (err) {
      setActionError(err instanceof Error ? err.message : 'Rename failed');
    }
  }

  async function revoke(id: string): Promise<void> {
    setConfirmId('');
    setActionError('');
    try {
      await app.devices.revoke(id);
    } catch (err) {
      setActionError(err instanceof Error ? err.message : 'Revoke failed');
    }
  }

  async function createMcp(event: SubmitEvent): Promise<void> {
    event.preventDefault();
    setMcpBusy(true);
    setMcpError('');
    try {
      setMcp(await app.api.createMcpCredential(mcpName().trim() || 'MCP client'));
    } catch (err) {
      setMcpError(err instanceof Error ? err.message : 'Could not create a credential');
    } finally {
      setMcpBusy(false);
    }
  }

  async function copy(text: string, which: string): Promise<void> {
    try {
      await navigator.clipboard.writeText(text);
      setCopied(which);
      if (copyTimer !== undefined) clearTimeout(copyTimer);
      copyTimer = setTimeout(() => {
        copyTimer = undefined;
        setCopied((cur) => (cur === which ? '' : cur));
      }, 1500);
    } catch {
      // Clipboard unavailable (insecure context): the text stays selectable.
    }
  }

  return (
    <ModalDialog
      open={props.open ?? true}
      onOpenChange={(next) => {
        if (!next) props.onClose();
      }}
      labelledBy="devices-title"
      panelClass="w-full max-w-xl max-h-[88vh] flex flex-col rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-2)] overflow-hidden"
    >
      <div
        data-dialog-header=""
        class="flex items-center gap-2 px-4 h-12 shrink-0 border-b border-[var(--sy-hairline)]"
      >
        <Show when={view() !== 'list'}>
          <button
            type="button"
            class="sy-icon-btn"
            aria-label="Back to devices"
            onClick={() => setView('list')}
          >
            <Icon name="chevron-right" size={14} class="rotate-180" />
          </button>
        </Show>
        <h2 id="devices-title" class="m-0 flex-1 fs-14 font-semibold">
          {title()}
        </h2>
        <button type="button" class="sy-icon-btn" aria-label="Close" onClick={() => props.onClose()}>
          <Icon name="close" size={15} />
        </button>
      </div>

      <div class="flex-1 min-h-0 overflow-y-auto p-4 fs-12.5">
        <Switch>
          <Match when={view() === 'list'}>
            <Show when={!app.devices.authRequired()}>
              <p class="mb-3 rounded-md bg-[#f0c895]/10 px-3 py-2 text-[var(--sy-amber-fg)]">
                Authentication is off (--no-auth): anyone who can reach this hub is signed in.
              </p>
            </Show>

            <PushSettings />

            <Show when={network()}>
              {(net) => (
                <div
                  class="mb-4 rounded-lg border border-[var(--sy-hairline)] bg-[var(--sy-surface-well)] px-3 py-2.5"
                  data-testid="network-access-card"
                >
                  <div class="flex items-center justify-between gap-2">
                    <div class="min-w-0">
                      <div class="font-medium text-[var(--sy-text)]">
                        Network access:{' '}
                        <Switch
                          fallback={<span class="text-[var(--sy-text-muted)]">Local only</span>}
                        >
                          <Match when={net().network_enabled}>
                            <span class="text-[var(--sy-green)]">On</span>
                          </Match>
                          <Match when={!net().loopback_only}>
                            <span class="text-[var(--sy-green)]">Via proxy / Public URL</span>
                          </Match>
                        </Switch>
                      </div>
                      <div class="fs-11 text-[var(--sy-text-muted)] truncate">
                        Listening on <code class="font-mono-ide">{net().listen_addr}</code>
                      </div>
                    </div>
                    <Show when={net().can_toggle}>
                      <button
                        type="button"
                        class="sy-btn sy-btn-sm shrink-0"
                        data-testid="toggle-network-access"
                        disabled={networkBusy()}
                        onClick={() => void toggleNetworkAccess(!net().network_enabled)}
                      >
                        {networkBusy()
                          ? 'Updating…'
                          : net().network_enabled
                            ? 'Restrict to local'
                            : 'Enable network access'}
                      </button>
                    </Show>
                  </div>

                  <Show when={networkError()}>
                    {(err) => (
                      <p role="alert" class="mt-2 mb-0 fs-11.5 text-[var(--sy-red)]">
                        {err()}
                      </p>
                    )}
                  </Show>

                  <Show when={net().firewall?.state === 'blocked' ? net().firewall : undefined}>
                    {(fw) => (
                      <div
                        class="mt-2 flex items-center justify-between gap-2 rounded-md bg-[#f0c895]/10 px-2.5 py-1.5 fs-11.5 text-[var(--sy-amber-fg)]"
                        data-testid="firewall-warning"
                      >
                        <span class="min-w-0">{fw().summary}</span>
                        <Show when={fw().open_command}>
                          {(cmd) => (
                            <button
                              type="button"
                              class="sy-btn sy-btn-sm shrink-0"
                              onClick={() => void copy(cmd(), 'fw')}
                            >
                              {copied() === 'fw' ? 'Copied' : 'Copy command'}
                            </button>
                          )}
                        </Show>
                      </div>
                    )}
                  </Show>
                </div>
              )}
            </Show>

            <div class="flex flex-wrap gap-2 mb-4">
              <button
                type="button"
                class="sy-btn sy-btn-primary"
                data-testid="add-device"
                onClick={() => void openAdd()}
              >
                <Icon name="plus" size={13} /> Add a device
              </button>
              <button
                type="button"
                class="sy-btn"
                data-testid="connect-mcp"
                onClick={() => setView('mcp')}
              >
                <Icon name="key" size={13} /> Connect an MCP client
              </button>
            </div>

            <Show when={listError()}>
              {(err) => (
                <p role="alert" class="mb-3 rounded-md bg-[#e05d5d]/10 px-3 py-2 text-[var(--sy-red)]">
                  {err()}
                </p>
              )}
            </Show>

            <ul
              class="list-none m-0 p-0 divide-y divide-[var(--sy-hairline)]"
              aria-label="Signed-in devices"
              data-testid="device-list"
            >
              <For
                each={app.devices.devices()}
                fallback={
                  <Show when={app.devices.loaded()}>
                    <li class="py-6 text-center text-[var(--sy-text-muted)]">
                      No signed-in devices yet.
                    </li>
                  </Show>
                }
              >
                {(d) => {
                  const from = createMemo(() => whereFrom(d));
                  return (
                    <li class="flex items-start gap-3 py-3" data-device={d.sid}>
                      <span class="mt-0.5 text-[var(--sy-text-muted)]">
                        <Icon name={kindIcon(d.kind)} size={16} />
                      </span>
                      <div class="flex-1 min-w-0">
                        <Show
                          when={editingId() === d.id}
                          fallback={
                            <div class="flex items-center gap-2 min-w-0">
                              <span class="truncate font-medium text-[var(--sy-text)]">
                                {d.name}
                              </span>
                              <Show when={d.current}>
                                <span class="shrink-0 rounded-full bg-[#4a668a]/25 px-2 py-0.5 fs-10.5 text-[var(--sy-blue)]">
                                  This device
                                </span>
                              </Show>
                              <Show when={d.expired}>
                                <span class="shrink-0 rounded-full bg-[#e05d5d]/15 px-2 py-0.5 fs-10.5 text-[var(--sy-red)]">
                                  Expired
                                </span>
                              </Show>
                            </div>
                          }
                        >
                          <form class="flex gap-2" onSubmit={(e) => void saveRename(e, d.id)}>
                            <input
                              name="rename"
                              value={editName()}
                              onInput={(e) => setEditName(e.currentTarget.value)}
                              maxlength={60}
                              aria-label="Device name"
                              autofocus
                              class="sy-field flex-1 min-w-0"
                            />
                            <button
                              type="submit"
                              class="sy-btn sy-btn-sm sy-btn-primary"
                              disabled={!editName().trim()}
                            >
                              Save
                            </button>
                            <button
                              type="button"
                              class="sy-btn sy-btn-sm"
                              onClick={() => setEditingId('')}
                            >
                              Cancel
                            </button>
                          </form>
                        </Show>

                        <div class="mt-0.5 fs-11.5 text-[var(--sy-text-muted)] truncate">
                          {kindLabel(d.kind)} · {displayId(d.sid)} · used {ago(d.last_used_at)}
                          <Show when={from()}>{(loc) => <> · {loc()}</>}</Show>
                        </div>

                        <Show when={!d.expired}>
                          <div class="fs-11 text-[var(--sy-text-muted)]">
                            Signed out if unused {expiresIn(d.expires_at)}
                          </div>
                        </Show>

                        <Show when={confirmId() === d.id}>
                          <div
                            class="mt-2 flex flex-wrap items-center gap-2 rounded-md bg-[#e05d5d]/10 px-3 py-2"
                            role="group"
                            aria-label="Confirm revoke"
                          >
                            <span class="text-[var(--sy-red)]">
                              {d.current
                                ? 'Sign this browser out now?'
                                : `Revoke ${d.name}? It is signed out at once.`}
                            </span>
                            <span class="flex-1" />
                            <button
                              type="button"
                              class="sy-btn sy-btn-sm bg-[#e05d5d]/80 text-white"
                              data-testid="confirm-revoke"
                              onClick={() => void revoke(d.id)}
                            >
                              Revoke
                            </button>
                            <button
                              type="button"
                              class="sy-btn sy-btn-sm"
                              onClick={() => setConfirmId('')}
                            >
                              Cancel
                            </button>
                          </div>
                        </Show>
                      </div>

                      <Show when={editingId() !== d.id && confirmId() !== d.id}>
                        <div class="flex shrink-0 gap-1">
                          <button
                            type="button"
                            class="sy-btn sy-btn-sm"
                            aria-label={`Rename ${d.name}`}
                            onClick={() => startRename(d.id, d.name)}
                          >
                            Rename
                          </button>
                          <button
                            type="button"
                            class="sy-btn sy-btn-sm text-[var(--sy-red)]"
                            aria-label={`Revoke ${d.name}`}
                            data-testid="revoke"
                            onClick={() => setConfirmId(d.id)}
                          >
                            Revoke
                          </button>
                        </div>
                      </Show>
                    </li>
                  );
                }}
              </For>
            </ul>

            <GitSshKeys />

            <p class="mt-4 fs-11.5 leading-snug text-[var(--sy-text-muted)]">
              Devices stay signed in while they are used at least every {app.devices.idleDays()}{' '}
              days (change it in Settings). Revoking signs a device out immediately.
            </p>
          </Match>

          <Match when={view() === 'add'}>
            <div
              class="flex flex-col items-center text-center gap-3"
              data-testid="add-device-panel"
            >
              <Show when={pairError()}>
                {(err) => (
                  <p role="alert" class="rounded-md bg-[#e05d5d]/10 px-3 py-2 text-[var(--sy-red)]">
                    {err()}
                  </p>
                )}
              </Show>

              <Switch
                fallback={
                  <p class="text-[var(--sy-text-muted)]" role="status">
                    Creating a code…
                  </p>
                }
              >
                <Match when={paired()}>
                  {(p) => (
                    <>
                      <div
                        role="status"
                        class="flex items-center gap-2 max-w-full whitespace-nowrap rounded-lg bg-[#69b879]/10 px-4 py-3 text-[var(--sy-green)]"
                        data-testid="paired-notice"
                      >
                        <Icon name="check-circle" size={15} />
                        <span class="min-w-0 truncate">
                          <b>{p().name}</b> is signed in.
                        </span>
                      </div>
                      <div class="flex gap-2">
                        <button type="button" class="sy-btn" onClick={() => void openAdd()}>
                          Add another
                        </button>
                        <button
                          type="button"
                          class="sy-btn sy-btn-primary"
                          onClick={() => setView('list')}
                        >
                          Done
                        </button>
                      </div>
                    </>
                  )}
                </Match>

                <Match when={loopbackBlocked()}>
                  <div
                    class="flex flex-col items-center gap-3 max-w-md py-2"
                    data-testid="loopback-pair-gate"
                  >
                    <p class="m-0 text-[var(--sy-text)] font-medium">
                      Network access is off (loopback only)
                    </p>
                    <p class="m-0 text-[var(--sy-text-muted)] leading-snug">
                      This hub only listens on <code class="font-mono-ide">127.0.0.1</code>, so a
                      phone or remote machine cannot scan or open a pairing link. Enable network
                      access (<code class="font-mono-ide">0.0.0.0</code>) to pair another device.
                    </p>
                    <Show
                      when={network()?.can_toggle}
                      fallback={
                        <p class="m-0 fs-11.5 text-[var(--sy-text-muted)]">
                          Run <code class="font-mono-ide">syre setup --lan</code>, set{' '}
                          <code class="font-mono-ide">listen_addr = &quot;:8420&quot;</code>, or
                          configure <code class="font-mono-ide">public_url</code> in{' '}
                          <code class="font-mono-ide">hub.toml</code>.
                        </p>
                      }
                    >
                      <button
                        type="button"
                        class="sy-btn sy-btn-primary"
                        data-testid="enable-network-access"
                        disabled={networkBusy()}
                        onClick={() => void enableNetworkAndPair()}
                      >
                        {networkBusy() ? 'Enabling network access…' : 'Enable network access'}
                      </button>
                    </Show>
                    <Show when={networkError()}>
                      {(err) => (
                        <p
                          role="alert"
                          class="m-0 rounded-md bg-[#e05d5d]/10 px-3 py-2 text-[var(--sy-red)]"
                        >
                          {err()}
                        </p>
                      )}
                    </Show>
                  </div>
                </Match>

                <Match when={pc()}>
                  {(c) => (
                    <>
                      <p class="text-[var(--sy-text-muted)] max-w-sm">
                        Scan with the phone&apos;s camera, or open the link on the other device. The
                        code works once.
                      </p>

                      <Show when={candidates().length > 1}>
                        <div
                          class="flex flex-wrap justify-center gap-1.5"
                          role="group"
                          aria-label="Reachable address"
                          data-testid="pair-address-selector"
                        >
                          <For each={candidates()}>
                            {(cand, idx) => (
                              <button
                                type="button"
                                class={[
                                  'sy-btn sy-btn-sm',
                                  { 'sy-btn-primary': selectedCandidateIdx() === idx() },
                                ]}
                                onClick={() => setSelectedCandidateIdx(idx())}
                              >
                                {cand.label}
                              </button>
                            )}
                          </For>
                        </div>
                      </Show>

                      <Show when={activeInsecurePublic()}>
                        <p
                          role="alert"
                          class="m-0 max-w-md rounded-md bg-[#f0c895]/10 px-3 py-2 fs-11.5 text-[var(--sy-amber-fg)] text-left"
                          data-testid="insecure-public-warning"
                        >
                          Warning: this link uses unencrypted HTTP over a public internet address.
                          Use HTTPS (such as Tailscale Serve or a reverse proxy) for remote internet
                          access.
                        </p>
                      </Show>

                      <svg
                        role="img"
                        aria-label="QR code for the sign-in link"
                        class={['w-52 h-52 rounded-lg bg-white p-1', { 'opacity-30': expired() }]}
                        viewBox={`0 0 ${activeQr().size} ${activeQr().size}`}
                        shape-rendering="crispEdges"
                      >
                        <path d={activeQr().path} fill="#000" />
                      </svg>

                      <div
                        class="font-mono-ide fs-22 tracking-[0.25em] text-[var(--sy-text)]"
                        data-testid="pair-code-display"
                      >
                        {c().code}
                      </div>

                      <div class="flex items-center gap-2 max-w-full">
                        <code
                          class="truncate rounded-md bg-[var(--sy-surface-well)] px-2.5 py-1.5 font-mono-ide fs-11.5"
                          data-testid="pair-link"
                        >
                          {activeUrl()}
                        </code>
                        <button
                          type="button"
                          class="sy-btn sy-btn-sm"
                          onClick={() => void copy(activeUrl(), 'link')}
                        >
                          {copied() === 'link' ? 'Copied' : 'Copy'}
                        </button>
                      </div>

                      <Show when={network()?.firewall?.state === 'blocked' ? network()?.firewall : undefined}>
                        {(fw) => (
                          <div
                            class="max-w-md rounded-md bg-[#f0c895]/10 px-3 py-2 fs-11.5 text-[var(--sy-amber-fg)] text-left"
                            data-testid="pair-firewall-hint"
                          >
                            {fw().summary}
                          </div>
                        )}
                      </Show>

                      <Show
                        when={expired()}
                        fallback={
                          <p class="fs-11.5 text-[var(--sy-text-muted)]" aria-live="off">
                            Expires in{' '}
                            <span class="font-mono-ide" data-testid="pair-countdown">
                              {countdown()}
                            </span>{' '}
                            · waiting for the device…
                          </p>
                        }
                      >
                        <p class="text-[var(--sy-amber-fg)]">This code expired.</p>
                        <button
                          type="button"
                          class="sy-btn sy-btn-primary"
                          onClick={() => void openAdd()}
                        >
                          New code
                        </button>
                      </Show>
                    </>
                  )}
                </Match>
              </Switch>
            </div>
          </Match>

          <Match when={view() === 'mcp'}>
            <div class="space-y-3" data-testid="mcp-panel">
              <Show
                when={mcp()}
                fallback={
                  <>
                    <p class="text-[var(--sy-text-muted)]">
                      Creates a credential that works only on this hub&apos;s{' '}
                      <code class="font-mono-ide">/mcp</code> endpoint (it cannot change the LLM API
                      key). It appears in Devices, where you can revoke it.
                    </p>
                    <form class="flex gap-2" onSubmit={(e) => void createMcp(e)}>
                      <label for="mcp-name" class="sr-only">
                        Client name
                      </label>
                      <input
                        id="mcp-name"
                        name="mcpName"
                        class="sy-field flex-1 min-w-0"
                        value={mcpName()}
                        onInput={(e) => setMcpName(e.currentTarget.value)}
                        maxlength={60}
                        placeholder="Claude Code"
                      />
                      <button type="submit" class="sy-btn sy-btn-primary" disabled={mcpBusy()}>
                        Create credential
                      </button>
                    </form>
                    <Show when={mcpError()}>
                      {(err) => (
                        <p
                          role="alert"
                          class="rounded-md bg-[#e05d5d]/10 px-3 py-2 text-[var(--sy-red)]"
                        >
                          {err()}
                        </p>
                      )}
                    </Show>
                  </>
                }
              >
                <p class="rounded-md bg-[#f0c895]/10 px-3 py-2 text-[var(--sy-amber-fg)]">
                  Copy it now: the credential is shown only once.
                </p>
                <div>
                  <div class="flex items-center justify-between mb-1">
                    <span class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
                      Claude Code
                    </span>
                    <button
                      type="button"
                      class="sy-btn sy-btn-sm"
                      onClick={() => void copy(claudeCommand(), 'claude')}
                    >
                      {copied() === 'claude' ? 'Copied' : 'Copy'}
                    </button>
                  </div>
                  <pre
                    class="m-0 whitespace-pre-wrap break-all rounded-md bg-[var(--sy-surface-well)] p-2.5 font-mono-ide fs-11.5"
                    data-testid="mcp-claude-command"
                  >
                    {claudeCommand()}
                  </pre>
                </div>
                <div>
                  <div class="flex items-center justify-between mb-1">
                    <span class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
                      Other clients (JSON)
                    </span>
                    <button
                      type="button"
                      class="sy-btn sy-btn-sm"
                      onClick={() => void copy(jsonSnippet(), 'json')}
                    >
                      {copied() === 'json' ? 'Copied' : 'Copy'}
                    </button>
                  </div>
                  <pre class="m-0 whitespace-pre-wrap break-all rounded-md bg-[var(--sy-surface-well)] p-2.5 font-mono-ide fs-11.5">
                    {jsonSnippet()}
                  </pre>
                </div>
                <button
                  type="button"
                  class="sy-btn"
                  onClick={() => {
                    setMcp(null);
                    setView('list');
                  }}
                >
                  Done
                </button>
              </Show>
            </div>
          </Match>
        </Switch>
      </div>
    </ModalDialog>
  );
}

export default DevicesDialog;
