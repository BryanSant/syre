import { Match, Show, Switch, createMemo, createSignal, onSettled } from 'solid-js';
import { useApp } from '../core/app-context';
import type { JoinCode, JoinCodeStatus } from '../core/models/syre.models';
import { displayId } from '../shared/DisplayId';
import { Icon } from '../shared/Icon';

/** How often the Manual tab checks whether its code was used. */
const POLL_MS = 2000;

/** The command a manual machine runs: `syred join <hub> <code>` plus any options. */
export function joinCommand(code: JoinCode, opts: { sandbox: boolean; enableMock: boolean }): string {
  const parts = [code.command];
  if (opts.sandbox) parts.push('--sandbox');
  if (opts.enableMock) parts.push('--enable-mock-driver');
  return parts.join(' ');
}

/** "14 min" / "45 s" until expiry; "" once expired. */
export function expiresIn(expiresAt: string, now: number): string {
  const ms = new Date(expiresAt).getTime() - now;
  if (!(ms > 0)) return '';
  const s = Math.ceil(ms / 1000);
  return s >= 60 ? `${Math.ceil(s / 60)} min` : `${s} s`;
}

/**
 * Add machine → Manual (SYR-RK9YD): one command with a short-lived, single-use join
 * code. The machine trades it for its own credential; this tab follows it until it is
 * online.
 */
export function ManualJoin() {
  const app = useApp();

  const [sandbox, setSandbox] = createSignal(false);
  const [enableMock, setEnableMock] = createSignal(false);
  const [code, setCode] = createSignal<JoinCode | null>(null);
  const [codeStatus, setCodeStatus] = createSignal<JoinCodeStatus | null>(null);
  const [busy, setBusy] = createSignal(false);
  const [error, setError] = createSignal('');
  const [copied, setCopied] = createSignal(false);
  const [now, setNow] = createSignal(Date.now());

  let copyTimer: ReturnType<typeof setTimeout> | null = null;

  const command = createMemo(() => {
    const c = code();
    return c ? joinCommand(c, { sandbox: sandbox(), enableMock: enableMock() }) : '';
  });

  const remaining = createMemo(() => {
    const c = code();
    return c ? expiresIn(c.expires_at, now()) : '';
  });

  const status = createMemo<'pending' | 'used' | 'expired'>(() => {
    const st = codeStatus()?.status;
    if (st === 'used') return 'used';
    if (st === 'expired' || (code() && !remaining())) return 'expired';
    return 'pending';
  });

  /** The machine that joined with the code, live from the fleet. */
  const joined = createMemo(() => {
    const st = codeStatus();
    if (st?.status !== 'used' || !st.worker_id) return null;
    const w = app.fleet.workersById()[st.worker_id];
    return {
      name: w?.name || st.worker_name || 'machine',
      sid: w?.sid || st.worker_sid || '',
      online: w?.status === 'online',
    };
  });

  async function newCode(): Promise<void> {
    if (busy()) return;
    setBusy(true);
    setError('');
    try {
      const jc = await app.api.createJoinCode();
      setCode(jc);
      setCodeStatus(null);
      setNow(Date.now());
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Could not create a join code');
    } finally {
      setBusy(false);
    }
  }

  async function tick(): Promise<void> {
    setNow(Date.now());
    const c = code();
    const st = codeStatus()?.status;
    if (!c) return;
    if (st === 'used') {
      // Follow the joined machine until it is online (the socket usually reports first).
      if (!joined()?.online) await app.fleet.refresh();
      return;
    }
    if (status() === 'expired') return;
    try {
      const next = await app.api.getJoinCode(c.id);
      if (code()?.id !== c.id) return;
      setCodeStatus(next);
      if (next.status === 'used') await app.fleet.refresh();
    } catch {
      // keep polling
    }
  }

  async function copy(): Promise<void> {
    try {
      await navigator.clipboard.writeText(command());
      setCopied(true);
      if (copyTimer) clearTimeout(copyTimer);
      copyTimer = setTimeout(() => {
        copyTimer = null;
        setCopied(false);
      }, 1800);
    } catch {
      // ignore
    }
  }

  onSettled(() => {
    void newCode();
    const timer = setInterval(() => void tick(), POLL_MS);
    return () => {
      clearInterval(timer);
      if (copyTimer) {
        clearTimeout(copyTimer);
        copyTimer = null;
      }
    };
  });

  return (
    <div class="space-y-3 fs-12" data-testid="manual-join">
      <p class="fs-11.5 text-[var(--sy-text-muted)] leading-relaxed">
        For containers, Windows, or machines the hub cannot reach over ssh. Run this on the machine;
        the code works once, for 15 minutes. It installs{' '}
        <code class="font-mono-ide text-[var(--sy-text-secondary)]">syred</code> to start at login
        (add <code class="font-mono-ide text-[var(--sy-text-secondary)]">--foreground</code> to run
        it in that terminal only).
      </p>

      <div class="flex items-center gap-3 fs-11">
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

      <Show when={error()}>
        {(err) => (
          <div
            role="alert"
            class="rounded-lg bg-[var(--sy-red-soft)] px-3 py-2.5 fs-11.5 text-[var(--sy-red)] break-words"
          >
            {err()}
          </div>
        )}
      </Show>

      <Switch>
        <Match when={code()}>
          <div class="rounded-lg bg-[var(--sy-bg-canvas)] p-3 space-y-2">
            <div class="flex items-center justify-between fs-11 text-[var(--sy-text-muted)]">
              <span>
                Join command ·{' '}
                <Switch>
                  <Match when={status() === 'expired'}>
                    <span class="text-[var(--sy-red)]" data-testid="join-expiry">
                      expired
                    </span>
                  </Match>
                  <Match when={status() === 'used'}>
                    <span data-testid="join-expiry">used</span>
                  </Match>
                  <Match when={status() === 'pending'}>
                    <span data-testid="join-expiry">expires in {remaining()}</span>
                  </Match>
                </Switch>
              </span>
              <button
                type="button"
                onClick={() => void copy()}
                disabled={status() !== 'pending'}
                class="inline-flex items-center gap-1 rounded px-2 py-0.5 bg-[var(--sy-raised)] hover:bg-[var(--sy-raised-strong)] active:scale-95 text-[var(--sy-text)] transition cursor-pointer disabled:opacity-50"
              >
                <Icon name="copy" size={11} />
                <span>{copied() ? 'Copied' : 'Copy'}</span>
              </button>
            </div>
            <pre
              class={[
                'font-mono-ide fs-11.5 text-[var(--sy-text)] whitespace-pre-wrap break-all m-0',
                { 'opacity-50': status() !== 'pending' },
              ]}
              data-testid="join-command"
            >
              {command()}
            </pre>
          </div>

          <Switch>
            <Match when={joined()}>
              {(m) => (
                <div
                  class="flex items-center justify-between gap-3 rounded-lg bg-[var(--sy-surface-1)] px-3 py-2.5"
                  data-testid="joined-machine"
                >
                  <div class="flex items-center gap-2 min-w-0">
                    <Icon name="server" size={14} class="text-[var(--sy-text-muted)]" />
                    <span class="fs-12.5 font-medium text-[var(--sy-text)] truncate">
                      {m().name}
                    </span>
                    <span class="font-mono-ide fs-11 text-[var(--sy-text-muted)]">
                      {displayId(m().sid)}
                    </span>
                  </div>
                  <Show
                    when={m().online}
                    fallback={
                      <span
                        class="inline-flex items-center gap-1.5 fs-11 text-[var(--sy-text)]"
                        data-testid="joined-state"
                      >
                        <span class="h-2.5 w-2.5 rounded-full border-[1.5px] border-[var(--sy-blue)] border-t-transparent sy-ring-spin" />
                        <span>Joined · connecting...</span>
                      </span>
                    }
                  >
                    <span
                      class="inline-flex items-center gap-1.5 fs-11 text-[var(--sy-green)]"
                      data-testid="joined-state"
                    >
                      <Icon name="check-circle" size={13} />
                      <span>Online</span>
                    </span>
                  </Show>
                </div>
              )}
            </Match>
            <Match when={status() === 'pending'}>
              <div class="flex items-center gap-2 fs-11.5 text-[var(--sy-text-muted)]">
                <span class="h-2.5 w-2.5 rounded-full border-[1.5px] border-[var(--sy-blue)] border-t-transparent sy-ring-spin" />
                <span>Waiting for the machine to join...</span>
              </div>
            </Match>
          </Switch>

          <Show when={status() !== 'pending'}>
            <button
              type="button"
              class="sy-btn sy-btn-sm sy-btn-soft"
              onClick={() => void newCode()}
              disabled={busy()}
              data-testid="new-join-code"
            >
              {status() === 'used' ? 'Add another machine' : 'New code'}
            </button>
          </Show>
        </Match>
        <Match when={busy()}>
          <div class="rounded-lg bg-[var(--sy-surface-card)] px-3 py-3 fs-12 text-[var(--sy-text-muted)]">
            Creating a join code...
          </div>
        </Match>
      </Switch>
    </div>
  );
}

export default ManualJoin;
