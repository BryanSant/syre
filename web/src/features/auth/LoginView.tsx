import { Show, createMemo, createSignal, onSettled } from 'solid-js';
import { useApp } from '../../core/app-context';
import { LAUNCHER_URL, isLoopbackHost, normalizeCode, thisMachine } from './device-name';

/** The "Nothing opened?" hint shows this long after the click. */
export const HINT_AFTER_MS = 4000;
const POLL_EVERY_MS = 1500;
const POLL_FOR_MS = 2 * 60_000;

export interface LoginViewProps {
  /** Called with a normalized pairing code when the user enters a code. */
  onPairCode?: (code: string) => void;
  /** Optional hostname override for testing loopback vs LAN detection. */
  hostname?: string;
  /** Optional URL launcher override for testing `syre://open`. */
  navigate?: (url: string) => void;
}

/**
 * Signed out. Signing in is pairing: open a one-time link from `syre serve`,
 * `syre pair`, or a signed-in device (or type its code here). The recovery key is
 * a fallback for emergencies.
 *
 * On this machine's own hub (a loopback origin) the page offers one button instead
 * (SYR-RAA5X): it opens `syre://open`, whose handler (registered by `syre setup`) runs
 * `syre open`, and that signs this window in with a launcher link. The code and the
 * recovery key stay one click away. Off loopback (the LAN, a phone) nothing changes.
 */
export function LoginView(props: LoginViewProps) {
  const app = useApp();

  const [code, setCode] = createSignal('');
  const [token, setToken] = createSignal('');
  const [submitting, setSubmitting] = createSignal(false);
  const [showRecovery, setShowRecovery] = createSignal(false);
  const [showCodeOverride, setShowCodeOverride] = createSignal<boolean | null>(null);
  const [nothingOpened, setNothingOpened] = createSignal(false);

  const approving = createMemo(
    () => typeof location !== 'undefined' && location.pathname.startsWith('/approve/'),
  );
  const local = createMemo(() => {
    const host = props.hostname ?? (typeof location === 'undefined' ? '' : location.hostname);
    return isLoopbackHost(host);
  });
  const machine = thisMachine();
  const showCode = createMemo(() => showCodeOverride() ?? !local());
  const validCode = createMemo(() => normalizeCode(code()) !== '');

  let hintTimer: ReturnType<typeof setTimeout> | undefined;
  let pollTimer: ReturnType<typeof setInterval> | undefined;

  function stopWaiting(): void {
    if (pollTimer !== undefined) clearInterval(pollTimer);
    if (hintTimer !== undefined) clearTimeout(hintTimer);
    pollTimer = undefined;
    hintTimer = undefined;
  }

  onSettled(() => () => stopWaiting());

  /**
   * Asks the launcher to sign this window in. Only ever on a click: a page that opened
   * the launcher by itself would sign straight back in after Sign out, and a sign-in
   * that fails would bring it back here to try again.
   */
  function signInHere(): void {
    stopWaiting();
    setNothingOpened(false);
    if (props.navigate) {
      props.navigate(LAUNCHER_URL);
    } else if (typeof location !== 'undefined') {
      location.assign(LAUNCHER_URL);
    }
    // Without a handler for the scheme the browser does nothing at all.
    hintTimer = setTimeout(() => setNothingOpened(true), HINT_AFTER_MS);
    // The launcher's link may land in a browser tab rather than this window: they share
    // the cookie, so this window watches for the session.
    const until = Date.now() + POLL_FOR_MS;
    pollTimer = setInterval(() => {
      if (Date.now() > until) {
        if (pollTimer !== undefined) clearInterval(pollTimer);
        pollTimer = undefined;
        return;
      }
      void app.auth.refreshSignedIn().then((ok) => {
        if (ok) stopWaiting();
      });
    }, POLL_EVERY_MS);
  }

  function useCode(event: SubmitEvent): void {
    event.preventDefault();
    const c = normalizeCode(code());
    if (c) props.onPairCode?.(c);
  }

  async function submitRecovery(event: SubmitEvent): Promise<void> {
    event.preventDefault();
    const trimmed = token().trim();
    if (!trimmed) return;
    setSubmitting(true);
    try {
      await app.auth.login(trimmed);
    } finally {
      setSubmitting(false);
    }
  }

  return (
    <main class="min-h-dvh w-screen flex items-center justify-center bg-[var(--sy-bg-canvas)] px-4 py-8">
      <div class="w-full max-w-sm rounded-xl border border-[var(--sy-border)] bg-[var(--sy-surface-2)] p-6 shadow-2xl">
        <div class="flex items-center gap-3 mb-5">
          <img src="/logo.svg" alt="" class="h-9 w-9 rounded-lg" />
          <div>
            <h1 class="fs-15 font-semibold tracking-tight text-[var(--sy-text)]">Syre</h1>
            <p class="fs-12 text-[var(--sy-text-muted)]">Sign in this device</p>
          </div>
        </div>

        <Show when={approving()}>
          <p
            class="mb-4 rounded-lg border border-[var(--sy-blue)]/40 bg-[var(--sy-blue-soft)] px-3 py-2 fs-12 text-[var(--sy-text)]"
            data-testid="approve-hint"
          >
            A CLI is asking to sign in. Sign this browser in first, then approve it.
          </p>
        </Show>

        <Show
          when={showCode()}
          fallback={
            <>
              <button
                type="button"
                onClick={signInHere}
                data-testid="sign-in-here"
                class="w-full rounded-lg bg-[var(--sy-primary-bg)] hover:bg-[var(--sy-primary-bg-hover)] px-4 py-2.5 fs-13.5 font-medium text-[var(--sy-primary-fg)] cursor-pointer"
              >
                Sign in on {machine}
              </button>
              <p class="mt-2.5 fs-12 leading-relaxed text-[var(--sy-text-muted)]">
                Syre&apos;s launcher signs this window in. Nothing to copy or type.
              </p>
              <Show when={nothingOpened()}>
                <p
                  role="status"
                  data-testid="launch-hint"
                  class="mt-3 rounded-lg border border-[var(--sy-border)] bg-[var(--sy-bg-canvas)] px-3 py-2 fs-12 leading-relaxed text-[var(--sy-text-secondary)]"
                >
                  Nothing opened? Run{' '}
                  <code class="font-mono-ide fs-11.5 text-[var(--sy-text)]">syre open</code> in a
                  terminal.{' '}
                  <code class="font-mono-ide fs-11.5 text-[var(--sy-text)]">syre setup</code>{' '}
                  installs the launcher. The Syre app opened instead? Use it, or sign this browser
                  in with{' '}
                  <code class="font-mono-ide fs-11.5 text-[var(--sy-text)]">
                    syre open --browser
                  </code>
                  .
                </p>
              </Show>
            </>
          }
        >
          <ol class="space-y-2.5 fs-12.5 leading-relaxed text-[var(--sy-text-secondary)] list-none p-0 m-0">
            <li class="flex gap-2.5">
              <span class="text-[var(--sy-text-muted)] font-mono-ide">1</span>
              <span>
                Open the <b class="text-[var(--sy-text)] font-medium">Sign in</b> link that{' '}
                <code class="font-mono-ide fs-11.5 text-[var(--sy-text)]">syre serve</code>{' '}
                printed, or scan its QR code.
              </span>
            </li>
            <li class="flex gap-2.5">
              <span class="text-[var(--sy-text-muted)] font-mono-ide">2</span>
              <span>
                Need a new one? Run{' '}
                <code class="font-mono-ide fs-11.5 text-[var(--sy-text)]">syre pair</code> on the
                hub, or use <b class="text-[var(--sy-text)] font-medium">Add a device</b> on a
                signed-in device.
              </span>
            </li>
          </ol>

          <form onSubmit={useCode} class="mt-5 space-y-2" aria-label="Sign in with a code">
            <label for="pair-code" class="block fs-11 font-medium text-[var(--sy-text-muted)]">
              Have a code?
            </label>
            <div class="flex gap-2">
              <input
                id="pair-code"
                name="code"
                value={code()}
                onInput={(e) => setCode(e.currentTarget.value)}
                placeholder="XXXX-XXXX"
                autocomplete="one-time-code"
                autocapitalize="characters"
                spellcheck="false"
                maxlength={12}
                class="min-w-0 flex-1 rounded-lg border border-[var(--sy-border)] bg-[var(--sy-bg-canvas)] px-3 py-2 fs-14 tracking-[0.2em] uppercase text-[var(--sy-text)] placeholder-[var(--sy-field-placeholder)] font-mono-ide focus:bg-[var(--sy-field-bg-focus)] focus:outline-none"
              />
              <button
                type="submit"
                disabled={!validCode()}
                class="rounded-lg bg-[var(--sy-primary-bg)] hover:bg-[var(--sy-primary-bg-hover)] disabled:opacity-40 px-4 py-2 fs-13 font-medium text-[var(--sy-primary-fg)] cursor-pointer"
              >
                Continue
              </button>
            </div>
          </form>
        </Show>

        <Show when={app.auth.error()}>
          {(err) => (
            <div
              role="alert"
              class="mt-4 rounded-lg border border-[var(--sy-red)]/30 bg-[var(--sy-red-soft)] px-3 py-2 fs-12 text-[var(--sy-red)]"
            >
              {err()}
            </div>
          )}
        </Show>

        <div class="mt-5 border-t border-[var(--sy-border)] pt-4">
          <Show when={!showCode()}>
            <button
              type="button"
              onClick={() => setShowCodeOverride(true)}
              data-testid="use-code"
              class="fs-12 text-[var(--sy-text-muted)] hover:text-[var(--sy-text)] underline-offset-2 hover:underline cursor-pointer"
            >
              Use a code
            </button>
            <span class="mx-1.5 fs-12 text-[var(--sy-text-muted)]" aria-hidden="true">
              ·
            </span>
          </Show>
          <Show
            when={showRecovery()}
            fallback={
              <button
                type="button"
                onClick={() => {
                  setShowCodeOverride(true);
                  setShowRecovery(true);
                }}
                class="fs-12 text-[var(--sy-text-muted)] hover:text-[var(--sy-text)] underline-offset-2 hover:underline cursor-pointer"
              >
                Use recovery key
              </button>
            }
          >
            <form
              onSubmit={(e) => void submitRecovery(e)}
              class="space-y-3"
              aria-label="Sign in with the recovery key"
            >
              <div>
                <label
                  for="token"
                  class="block fs-11 font-medium text-[var(--sy-text-muted)] mb-1.5"
                >
                  Recovery key
                </label>
                <input
                  id="token"
                  type="password"
                  name="token"
                  value={token()}
                  onInput={(e) => setToken(e.currentTarget.value)}
                  autocomplete="current-password"
                  class="w-full rounded-lg border border-[var(--sy-border)] bg-[var(--sy-bg-canvas)] px-3 py-2 fs-13 text-[var(--sy-text)] placeholder-[var(--sy-field-placeholder)] font-mono-ide focus:bg-[var(--sy-field-bg-focus)] focus:outline-none"
                />
                <p class="mt-1.5 fs-11 leading-snug text-[var(--sy-text-muted)]">
                  For emergencies. It is <code class="font-mono-ide">recovery_key</code> in the
                  hub&apos;s <code class="font-mono-ide">syre-tokens.json</code>.
                </p>
              </div>
              <button
                type="submit"
                disabled={submitting() || !token().trim()}
                class="w-full rounded-lg border border-[var(--sy-border)] hover:border-[var(--sy-text-muted)] disabled:opacity-40 px-4 py-2 fs-13 font-medium text-[var(--sy-text)] transition cursor-pointer"
              >
                {submitting() ? 'Signing in...' : 'Sign In'}
              </button>
            </form>
          </Show>
        </div>
      </div>
    </main>
  );
}

export default LoginView;
