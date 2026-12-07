import { For, Match, Show, Switch, createSignal, onSettled } from 'solid-js';
import { useApp } from '../core/app-context';
import type { ForgeDeviceStart, ForgeHost, ForgeKind } from '../core/models/forge.models';
import { Icon } from '../shared/Icon';
import { Tooltip } from '../shared/Tooltip';
import { safeHttpUrl } from '../shared/safe-url';

/** Human-readable forge kind label. */
export function forgeKindLabel(kind: string): string {
  switch (kind) {
    case 'github':
      return 'GitHub';
    case 'gitlab':
      return 'GitLab';
    case 'forgejo':
      return 'Forgejo';
    case 'bitbucket':
      return 'Bitbucket';
    default:
      return 'Unknown';
  }
}

/** Plain-word description of where Syre gets credentials for a forge host. */
export function credentialSourceLabel(source: string, kind: string): string {
  switch (source) {
    case 'git-credential':
      return 'from your git credentials';
    case 'gh':
      return 'from gh';
    case 'glab':
      return 'from glab';
    case 'pasted':
      return 'token you pasted';
    case 'device':
      return `signed in with ${kind === 'gitlab' ? 'GitLab' : 'GitHub'}`;
    case 'none':
    case '':
    default:
      return 'not connected';
  }
}

/** True when the hub holds a stored token that the user can remove. */
export function hasStoredToken(source: string): boolean {
  return source === 'pasted' || source === 'device';
}

/** Builds the POST /api/forges/detect payload from a remote URL or bare hostname. */
export function buildDetectPayload(raw: string): { remote_url?: string; host?: string } {
  const trimmed = raw.trim();
  if (trimmed.includes('://') || (trimmed.includes(':') && trimmed.includes('/'))) {
    return { remote_url: trimmed };
  }
  return { host: trimmed };
}

interface ActiveDeviceFlow {
  id: string;
  host: string;
  kind: ForgeKind;
  userCode: string;
  verificationUri: string;
  verificationUriComplete?: string;
  intervalSec: number;
  status: 'pending' | 'authorized' | 'expired' | 'denied' | 'error';
  message?: string;
}

function deviceUnavailableText(kind: string): string {
  if (kind === 'forgejo' || kind === 'bitbucket') {
    return 'Token auth only (device sign-in not supported)';
  }
  return 'Device sign-in needs an OAuth app configured';
}

function deviceUnavailableTooltip(kind: string): string {
  if (kind === 'forgejo') {
    return 'Forgejo does not support OAuth device sign-in; paste a personal access token instead.';
  }
  if (kind === 'bitbucket') {
    return 'Bitbucket has no device sign-in; paste an access token, or user:app-password.';
  }
  return 'Configure forges.github_client_id or forges.gitlab_client_id on the hub to enable device sign-in.';
}

/**
 * Settings → Forges (SYR-CK7S2): lists every forge host Syre has seen with its kind
 * and credential source, lets you add a host with detection, paste or remove an encrypted
 * token, and sign in via OAuth device flow when configured on the hub.
 */
export function ForgeSettings() {
  const app = useApp();

  const [forges, setForges] = createSignal<ForgeHost[]>([]);
  const [loading, setLoading] = createSignal(true);
  const [error, setError] = createSignal('');
  const [notice, setNotice] = createSignal('');

  const [addInput, setAddInput] = createSignal('');
  const [detecting, setDetecting] = createSignal(false);

  const [pasteHost, setPasteHost] = createSignal<string | null>(null);
  const [tokenDraft, setTokenDraft] = createSignal('');
  const [savingToken, setSavingToken] = createSignal(false);

  const [confirmRemoveHost, setConfirmRemoveHost] = createSignal<string | null>(null);
  const [removingHost, setRemovingHost] = createSignal<string | null>(null);

  const [startingDeviceHost, setStartingDeviceHost] = createSignal<string | null>(null);
  const [deviceFlow, setDeviceFlow] = createSignal<ActiveDeviceFlow | null>(null);
  const [copiedCode, setCopiedCode] = createSignal(false);

  let pollTimer: ReturnType<typeof setTimeout> | null = null;
  let copyTimer: ReturnType<typeof setTimeout> | null = null;

  function stopPolling(): void {
    if (pollTimer) {
      clearTimeout(pollTimer);
      pollTimer = null;
    }
  }

  async function load(): Promise<void> {
    setError('');
    try {
      const res = await app.api.listForges();
      setForges(res.forges ?? []);
    } catch (e) {
      setError(e instanceof Error ? e.message : 'Could not load forges');
    } finally {
      setLoading(false);
    }
  }

  function schedulePoll(): void {
    stopPolling();
    const cur = deviceFlow();
    if (!cur || cur.status !== 'pending') return;
    pollTimer = setTimeout(() => void pollOnce(), cur.intervalSec * 1000);
  }

  async function pollOnce(): Promise<void> {
    const cur = deviceFlow();
    if (!cur || cur.status !== 'pending') return;
    try {
      const res = await app.api.pollForgeDevice(cur.host, cur.id);
      if (deviceFlow()?.id !== cur.id) return;
      switch (res.status) {
        case 'authorized':
          stopPolling();
          setDeviceFlow({ ...cur, status: 'authorized' });
          await load();
          return;
        case 'expired':
          stopPolling();
          setDeviceFlow({ ...cur, status: 'expired', message: 'Sign-in code expired. Try again.' });
          return;
        case 'denied':
          stopPolling();
          setDeviceFlow({
            ...cur,
            status: 'denied',
            message: res.error || 'Sign-in was cancelled.',
          });
          return;
        case 'slow_down':
        case 'pending':
        default: {
          const nextInterval = Math.max(1, res.interval || cur.intervalSec);
          setDeviceFlow({ ...cur, intervalSec: nextInterval });
          schedulePoll();
          return;
        }
      }
    } catch (e) {
      if (deviceFlow()?.id !== cur.id) return;
      stopPolling();
      setDeviceFlow({
        ...cur,
        status: 'error',
        message: e instanceof Error ? e.message : 'Sign-in failed. Try again.',
      });
    }
  }

  async function addForge(): Promise<void> {
    const raw = addInput().trim();
    if (!raw || detecting()) return;
    setDetecting(true);
    setError('');
    setNotice('');
    try {
      const detected = await app.api.detectForge(buildDetectPayload(raw));
      setAddInput('');
      await load();
      setNotice(`Added ${detected.host} (${forgeKindLabel(detected.kind)}).`);
    } catch (e) {
      setError(e instanceof Error ? e.message : 'Could not detect forge');
    } finally {
      setDetecting(false);
    }
  }

  function cancelPaste(): void {
    setTokenDraft('');
    setPasteHost(null);
  }

  function openPaste(host: string): void {
    setError('');
    setNotice('');
    setConfirmRemoveHost(null);
    if (pasteHost() === host) {
      cancelPaste();
      return;
    }
    setTokenDraft('');
    setPasteHost(host);
  }

  async function saveToken(host: ForgeHost): Promise<void> {
    const token = tokenDraft().trim();
    if (!token || savingToken()) return;
    setSavingToken(true);
    setError('');
    setNotice('');
    try {
      await app.api.putForgeToken(host.host, token, host.kind);
      // Clear token immediately after saving; never retain or display it.
      setTokenDraft('');
      setPasteHost(null);
      await load();
      setNotice(`Saved token for ${host.host}.`);
    } catch (e) {
      setError(e instanceof Error ? e.message : 'Could not save token');
    } finally {
      setSavingToken(false);
    }
  }

  function askRemove(host: string): void {
    setError('');
    setNotice('');
    cancelPaste();
    setConfirmRemoveHost(confirmRemoveHost() === host ? null : host);
  }

  async function confirmRemove(host: string): Promise<void> {
    if (removingHost()) return;
    setRemovingHost(host);
    setError('');
    setNotice('');
    try {
      await app.api.deleteForgeToken(host);
      setConfirmRemoveHost(null);
      await load();
      setNotice(`Removed stored token for ${host}.`);
    } catch (e) {
      setError(e instanceof Error ? e.message : 'Could not remove token');
    } finally {
      setRemovingHost(null);
    }
  }

  async function startDevice(host: ForgeHost): Promise<void> {
    if (!host.device_flow_available || startingDeviceHost()) return;
    stopPolling();
    cancelPaste();
    setConfirmRemoveHost(null);
    setStartingDeviceHost(host.host);
    setError('');
    setNotice('');
    try {
      const started: ForgeDeviceStart = await app.api.startForgeDevice(host.host, host.kind);
      setDeviceFlow({
        id: started.id,
        host: started.host,
        kind: started.kind,
        userCode: started.user_code,
        verificationUri: started.verification_uri,
        verificationUriComplete: started.verification_uri_complete,
        intervalSec: Math.max(1, started.interval || 5),
        status: 'pending',
      });
      schedulePoll();
    } catch (e) {
      setError(e instanceof Error ? e.message : 'Could not start device sign-in');
    } finally {
      setStartingDeviceHost(null);
    }
  }

  function cancelDevice(): void {
    stopPolling();
    setDeviceFlow(null);
  }

  async function copyDeviceCode(code: string): Promise<void> {
    try {
      await navigator.clipboard.writeText(code);
      setCopiedCode(true);
      if (copyTimer) clearTimeout(copyTimer);
      copyTimer = setTimeout(() => {
        copyTimer = null;
        setCopiedCode(false);
      }, 1800);
    } catch {
      // Clipboard may be unavailable in non-secure contexts; user can still select the code.
    }
  }

  onSettled(() => {
    void load();
    return () => {
      stopPolling();
      setTokenDraft('');
      if (copyTimer) {
        clearTimeout(copyTimer);
        copyTimer = null;
      }
    };
  });

  return (
    <section
      id="settings-forges"
      class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-3 fs-12"
      data-testid="settings-forges"
      aria-labelledby="sy-forges-title"
    >
      <div class="flex items-baseline justify-between gap-2">
        <div
          id="sy-forges-title"
          class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]"
        >
          Forges
        </div>
        <Show when={forges().length > 0}>
          <span class="fs-10.5 text-[var(--sy-text-muted)]">
            {forges().length} {forges().length === 1 ? 'host' : 'hosts'}
          </span>
        </Show>
      </div>

      <p class="m-0 fs-11.5 text-[var(--sy-text-secondary)]">
        Used to open and merge PRs/MRs when you approve work (delivery modes).
      </p>

      <Switch>
        <Match when={loading()}>
          <p class="m-0 text-[var(--sy-text-muted)]">Loading forges…</p>
        </Match>
        <Match when={forges().length === 0}>
          <p
            class="m-0 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] px-3 py-2.5 fs-11.5 text-[var(--sy-text-muted)]"
            data-testid="forges-empty"
          >
            No forge hosts seen yet. Add a host below, or connect a repo with a git remote.
          </p>
        </Match>
        <Match when={true}>
          <ul class="m-0 p-0 list-none space-y-2" data-testid="forges-list">
            <For each={forges()} keyed={(f) => f.host}>
              {(f) => (
                <li
                  class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] border border-[var(--sy-hairline)] p-3 space-y-2.5"
                  data-forge-host={f().host}
                >
                  <div class="flex flex-wrap items-center justify-between gap-x-3 gap-y-1">
                    <div class="flex items-center gap-2 min-w-0">
                      <span
                        class={[
                          'h-2 w-2 shrink-0 rounded-full',
                          {
                            'bg-[var(--sy-green)]': f().credential_source !== 'none',
                            'bg-[var(--sy-text-muted)]': f().credential_source === 'none',
                          },
                        ]}
                        aria-hidden="true"
                      />
                      <span
                        class="font-mono-ide fs-12.5 font-medium text-[var(--sy-text)] break-all"
                        data-testid="forge-host"
                      >
                        {f().host}
                      </span>
                      <span
                        class="shrink-0 rounded-[var(--sy-radius-sm)] bg-[var(--sy-raised)] px-1.5 py-0.5 fs-10.5 font-medium text-[var(--sy-text-secondary)]"
                        data-testid="forge-kind"
                      >
                        {forgeKindLabel(f().kind)}
                      </span>
                    </div>
                    <span
                      class={[
                        'fs-11.5',
                        {
                          'text-[var(--sy-green)]': f().credential_source !== 'none',
                          'text-[var(--sy-text-muted)]': f().credential_source === 'none',
                        },
                      ]}
                      data-testid="forge-source"
                    >
                      {credentialSourceLabel(f().credential_source, f().kind)}
                    </span>
                  </div>

                  <div class="flex flex-wrap items-center gap-2">
                    <Tooltip
                      text={
                        hasStoredToken(f().credential_source)
                          ? 'Replace the token stored on the hub'
                          : 'Store an encrypted personal access token on the hub'
                      }
                    >
                      <button
                        type="button"
                        class="sy-btn sy-btn-sm"
                        data-testid="forge-paste-btn"
                        onClick={() => openPaste(f().host)}
                      >
                        <Icon name="key" size={12} />
                        <span>
                          {hasStoredToken(f().credential_source) ? 'Replace token' : 'Paste token'}
                        </span>
                      </button>
                    </Tooltip>

                    <Show when={hasStoredToken(f().credential_source)}>
                      <Tooltip text="Delete the stored token from the hub">
                        <button
                          type="button"
                          class="sy-btn sy-btn-sm text-[var(--sy-red)]"
                          data-testid="forge-remove-btn"
                          onClick={() => askRemove(f().host)}
                        >
                          <Icon name="trash" size={12} />
                          <span>Remove token</span>
                        </button>
                      </Tooltip>
                    </Show>

                    <Show
                      when={f().device_flow_available}
                      fallback={
                        <Tooltip text={deviceUnavailableTooltip(f().kind)}>
                          <span
                            class="fs-11 text-[var(--sy-text-muted)]"
                            data-testid="forge-device-unavailable"
                          >
                            {deviceUnavailableText(f().kind)}
                          </span>
                        </Tooltip>
                      }
                    >
                      <Tooltip
                        text={`Sign in with ${forgeKindLabel(f().kind)} using a one-time device code`}
                      >
                        <button
                          type="button"
                          class="sy-btn sy-btn-sm sy-btn-primary"
                          data-testid="forge-connect-btn"
                          disabled={startingDeviceHost() === f().host}
                          onClick={() => void startDevice(f())}
                        >
                          {startingDeviceHost() === f().host ? 'Starting…' : 'Connect'}
                        </button>
                      </Tooltip>
                    </Show>
                  </div>

                  <Show when={pasteHost() === f().host}>
                    <div
                      class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] border border-[var(--sy-hairline)] p-2.5 space-y-2"
                      data-testid="forge-paste-panel"
                    >
                      <label
                        for={`sy-forge-tok-${f().host}`}
                        class="block fs-11 text-[var(--sy-text-secondary)]"
                      >
                        Personal access token for{' '}
                        <span class="font-mono-ide text-[var(--sy-text)]">{f().host}</span>
                      </label>
                      <input
                        id={`sy-forge-tok-${f().host}`}
                        type="password"
                        autocomplete="off"
                        spellcheck="false"
                        data-testid="forge-token-input"
                        placeholder="Paste token…"
                        class="sy-field sy-field-sm w-full font-mono-ide"
                        value={tokenDraft()}
                        onInput={(e) => setTokenDraft(e.currentTarget.value)}
                        onKeyDown={(e) => {
                          if (e.key === 'Enter') {
                            e.preventDefault();
                            void saveToken(f());
                          }
                        }}
                      />
                      <div class="flex flex-wrap items-center justify-between gap-2">
                        <span class="fs-10.5 text-[var(--sy-text-muted)]">
                          Encrypted at rest on the hub; never shown again.
                        </span>
                        <div class="flex items-center gap-1.5">
                          <button type="button" class="sy-btn sy-btn-sm" onClick={cancelPaste}>
                            Cancel
                          </button>
                          <button
                            type="button"
                            class="sy-btn sy-btn-sm sy-btn-primary"
                            data-testid="forge-token-save"
                            disabled={savingToken() || !tokenDraft().trim()}
                            onClick={() => void saveToken(f())}
                          >
                            {savingToken() ? 'Saving…' : 'Save token'}
                          </button>
                        </div>
                      </div>
                    </div>
                  </Show>

                  <Show when={confirmRemoveHost() === f().host}>
                    <div
                      class="flex flex-wrap items-center justify-between gap-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-red-soft)] border border-[#e86b6b]/25 px-3 py-2"
                      data-testid="forge-remove-confirm-panel"
                      role="alert"
                    >
                      <span class="fs-11.5 text-[var(--sy-red)]">
                        Remove the stored token for <span class="font-mono-ide">{f().host}</span>?
                      </span>
                      <div class="flex items-center gap-1.5">
                        <button
                          type="button"
                          class="sy-btn sy-btn-sm"
                          onClick={() => setConfirmRemoveHost(null)}
                        >
                          Cancel
                        </button>
                        <button
                          type="button"
                          class="sy-btn sy-btn-sm bg-[#e86b6b]/20 text-[#f8b4b4] hover:bg-[#e86b6b]/30"
                          data-testid="forge-remove-confirm"
                          disabled={removingHost() === f().host}
                          onClick={() => void confirmRemove(f().host)}
                        >
                          {removingHost() === f().host ? 'Removing…' : 'Remove'}
                        </button>
                      </div>
                    </div>
                  </Show>

                  <Show when={deviceFlow()?.host === f().host ? deviceFlow() : null}>
                    {(flow) => (
                      <div
                        class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] border border-[var(--sy-hairline)] p-3 space-y-2.5"
                        data-testid="forge-device-panel"
                      >
                        <Switch>
                          <Match when={flow().status === 'pending'}>
                            <div class="flex flex-wrap items-center justify-between gap-2">
                              <div>
                                <div class="fs-10.5 text-[var(--sy-text-muted)]">
                                  Enter this code on {forgeKindLabel(flow().kind)}
                                </div>
                                <div
                                  class="font-mono-ide fs-16 font-semibold tracking-widest text-[var(--sy-text)]"
                                  data-testid="forge-device-code"
                                >
                                  {flow().userCode}
                                </div>
                              </div>
                              <Tooltip text="Copy device code">
                                <button
                                  type="button"
                                  class="sy-btn sy-btn-sm"
                                  data-testid="forge-device-copy"
                                  onClick={() => void copyDeviceCode(flow().userCode)}
                                >
                                  <Icon name="copy" size={12} />
                                  <span>{copiedCode() ? 'Copied' : 'Copy'}</span>
                                </button>
                              </Tooltip>
                            </div>
                            <div class="flex flex-wrap items-center justify-between gap-2">
                              <a
                                href={safeHttpUrl(flow().verificationUriComplete || flow().verificationUri)}
                                target="_blank"
                                rel="noopener noreferrer"
                                class="fs-11.5 text-[var(--sy-blue)] hover:underline break-all"
                                data-testid="forge-device-link"
                              >
                                Open {flow().verificationUri} ↗
                              </a>
                              <button type="button" class="sy-btn sy-btn-sm" onClick={cancelDevice}>
                                Cancel
                              </button>
                            </div>
                            <p
                              class="m-0 fs-11 text-[var(--sy-text-secondary)]"
                              role="status"
                              data-testid="forge-device-status"
                            >
                              Waiting for you to finish signing in…
                            </p>
                          </Match>
                          <Match when={flow().status === 'authorized'}>
                            <div class="flex items-center justify-between gap-2">
                              <span
                                class="fs-11.5 text-[var(--sy-green)]"
                                role="status"
                                data-testid="forge-device-status"
                              >
                                Signed in to {flow().host}.
                              </span>
                              <button type="button" class="sy-btn sy-btn-sm" onClick={cancelDevice}>
                                Done
                              </button>
                            </div>
                          </Match>
                          <Match when={true}>
                            <div class="flex flex-wrap items-center justify-between gap-2">
                              <span
                                class={[
                                  'fs-11.5',
                                  {
                                    'text-[var(--sy-amber)]': flow().status === 'expired',
                                    'text-[#f3a5a5]': flow().status !== 'expired',
                                  },
                                ]}
                                role="alert"
                                data-testid="forge-device-status"
                              >
                                {flow().message}
                              </span>
                              <div class="flex items-center gap-1.5">
                                <button
                                  type="button"
                                  class="sy-btn sy-btn-sm"
                                  onClick={cancelDevice}
                                >
                                  Close
                                </button>
                                <button
                                  type="button"
                                  class="sy-btn sy-btn-sm sy-btn-primary"
                                  onClick={() => void startDevice(f())}
                                >
                                  Try again
                                </button>
                              </div>
                            </div>
                          </Match>
                        </Switch>
                      </div>
                    )}
                  </Show>
                </li>
              )}
            </For>
          </ul>
        </Match>
      </Switch>

      {/* Add a forge */}
      <div class="pt-1 space-y-1.5" data-testid="forge-add-form">
        <label for="sy-forge-add-input" class="block fs-11 text-[var(--sy-text-secondary)]">
          Add a forge
        </label>
        <div class="flex flex-col sm:flex-row gap-2">
          <input
            id="sy-forge-add-input"
            type="text"
            autocomplete="off"
            spellcheck="false"
            data-testid="forge-add-input"
            placeholder="github.com or https://git.example.com/org/repo"
            class="sy-field sy-field-sm flex-1 min-w-0 font-mono-ide"
            value={addInput()}
            onInput={(e) => setAddInput(e.currentTarget.value)}
            onKeyDown={(e) => {
              if (e.key === 'Enter') {
                e.preventDefault();
                void addForge();
              }
            }}
          />
          <Tooltip text="Detect the forge kind from a git remote URL or hostname">
            <button
              type="button"
              class="sy-btn sy-btn-sm shrink-0"
              data-testid="forge-add-submit"
              disabled={detecting() || !addInput().trim()}
              onClick={() => void addForge()}
            >
              {detecting() ? 'Detecting…' : 'Detect & add'}
            </button>
          </Tooltip>
        </div>
      </div>

      <Show when={notice()}>
        {(msg) => (
          <p class="m-0 fs-11.5 text-[var(--sy-green)]" role="status" data-testid="forge-notice">
            {msg()}
          </p>
        )}
      </Show>
      <Show when={error()}>
        {(err) => (
          <p class="m-0 fs-11.5 text-[var(--sy-red)]" role="alert" data-testid="forge-error">
            {err()}
          </p>
        )}
      </Show>
    </section>
  );
}

export default ForgeSettings;
