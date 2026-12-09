import { useInRouter, useNavigate, useParams } from '@solidjs/router';
import { Match, Show, Switch, createEffect, createMemo, createSignal } from 'solid-js';
import { useApp } from '../../core/app-context';
import type { LoginRequest } from '../../core/models/device.models';
import { normalizeCode } from './device-name';
import { errorText } from '../../shared/error-text';

const KIND_LABEL: Record<string, string> = {
  cli: 'syre CLI',
  mcp: 'MCP client',
  browser: 'browser',
  phone: 'phone',
};

export interface ApproveLoginProps {
  /** Optional explicit code override (defaults to the `/approve/:code` route param). */
  code?: string;
}

/**
 * `/approve/:code`: `syre login` on another machine asks to sign in. A signed-in user
 * checks the name and code match the terminal and approves (or denies) it.
 */
export function ApproveLogin(props: ApproveLoginProps) {
  const app = useApp();
  const inRouter = useInRouter();
  const params = inRouter ? useParams<{ code?: string }>() : { code: '' };
  const navigate = inRouter ? useNavigate() : null;

  const rawCode = createMemo(() => props.code ?? params.code ?? '');
  const displayCode = createMemo(() => normalizeCode(rawCode()) || rawCode());

  const [req, setReq] = createSignal<LoginRequest | null>(null);
  const [error, setError] = createSignal('');
  const [busy, setBusy] = createSignal(false);

  const kindLabel = (kind: string) => KIND_LABEL[kind] ?? kind;

  createEffect(
    () => displayCode(),
    (code) => {
      if (!code) return;
      let cancelled = false;
      setError('');
      setReq(null);
      void app.api
        .getLoginRequest(code)
        .then((res) => {
          if (!cancelled) setReq(res);
        })
        .catch((err) => {
          if (!cancelled) {
            setError(errorText(err, 'Unknown sign-in request'));
          }
        });
      return () => {
        cancelled = true;
      };
    },
  );

  async function decide(approve: boolean): Promise<void> {
    setBusy(true);
    setError('');
    try {
      await app.api.decideLoginRequest(displayCode(), approve);
      setReq((r) => (r ? { ...r, status: approve ? 'approved' : 'denied' } : r));
    } catch (err) {
      setError(errorText(err, 'Could not record the decision'));
      try {
        setReq(await app.api.getLoginRequest(displayCode()));
      } catch {
        // keep the error
      }
    } finally {
      setBusy(false);
    }
  }

  function home(): void {
    if (navigate) {
      navigate('/');
    } else if (typeof location !== 'undefined') {
      location.assign('/');
    }
  }

  return (
    <div class="block min-h-dvh w-screen bg-[var(--sy-bg-canvas)]">
      <main class="min-h-dvh flex items-center justify-center px-4 py-8">
        <section
          class="w-full max-w-sm rounded-xl border border-[var(--sy-border)] bg-[var(--sy-surface-2)] p-6 shadow-2xl space-y-5"
          aria-labelledby="approve-title"
        >
          <div class="flex items-center gap-3">
            <img src="/logo.svg" alt="" class="h-9 w-9 rounded-lg" />
            <h1 id="approve-title" class="fs-15 font-semibold tracking-tight text-[var(--sy-text)]">
              Approve sign-in?
            </h1>
          </div>

          <Show when={error()}>
            {(err) => (
              <div
                role="alert"
                class="rounded-lg border border-[var(--sy-red)]/30 bg-[var(--sy-red-soft)] px-3 py-2 fs-12 text-[var(--sy-red)]"
              >
                {err()}
              </div>
            )}
          </Show>

          <Show
            when={req()}
            fallback={
              <Show when={!error()}>
                <p class="fs-12.5 text-[var(--sy-text-muted)]" role="status">
                  Loading…
                </p>
              </Show>
            }
          >
            {(r) => (
              <>
                <dl class="grid grid-cols-[auto_1fr] gap-x-4 gap-y-2 fs-12.5 m-0">
                  <dt class="text-[var(--sy-text-muted)]">Device</dt>
                  <dd class="m-0 text-[var(--sy-text)] font-medium" data-testid="approve-name">
                    {r().name}
                  </dd>
                  <dt class="text-[var(--sy-text-muted)]">Kind</dt>
                  <dd class="m-0 text-[var(--sy-text-secondary)]">{kindLabel(r().kind)}</dd>
                  <Show when={r().created_ip}>
                    {(ip) => (
                      <>
                        <dt class="text-[var(--sy-text-muted)]">From</dt>
                        <dd class="m-0 text-[var(--sy-text-secondary)] font-mono-ide">{ip()}</dd>
                      </>
                    )}
                  </Show>
                  <dt class="text-[var(--sy-text-muted)]">Code</dt>
                  <dd class="m-0 text-[var(--sy-text)] font-mono-ide tracking-[0.15em]">
                    {displayCode()}
                  </dd>
                </dl>

                <Switch
                  fallback={
                    <p role="status" class="fs-13 text-[var(--sy-amber-fg)]">
                      This request expired. Run <code class="font-mono-ide">syre login</code> again.
                    </p>
                  }
                >
                  <Match when={r().status === 'pending'}>
                    <p class="fs-12 leading-snug text-[var(--sy-text-secondary)]">
                      Approve only if you just ran <code class="font-mono-ide">syre login</code> and
                      the code above matches your terminal. The device gets its own credential,
                      which you can revoke in Settings → Devices.
                    </p>
                    <div class="flex gap-2">
                      <button
                        type="button"
                        class="flex-1 rounded-lg bg-[var(--sy-primary-bg)] hover:bg-[var(--sy-primary-bg-hover)] disabled:opacity-40 px-4 py-2 fs-13 font-medium text-[var(--sy-primary-fg)] cursor-pointer"
                        disabled={busy()}
                        onClick={() => void decide(true)}
                      >
                        Approve
                      </button>
                      <button
                        type="button"
                        class="rounded-lg border border-[var(--sy-border)] hover:border-[var(--sy-text-muted)] disabled:opacity-40 px-4 py-2 fs-13 text-[var(--sy-text)] cursor-pointer"
                        disabled={busy()}
                        onClick={() => void decide(false)}
                      >
                        Deny
                      </button>
                    </div>
                  </Match>
                  <Match when={r().status === 'approved' || r().status === 'redeemed'}>
                    <p role="status" class="fs-13 text-[var(--sy-green)]">
                      Approved. The CLI is signed in; you can close this tab.
                    </p>
                  </Match>
                  <Match when={r().status === 'denied'}>
                    <p role="status" class="fs-13 text-[var(--sy-red)]">
                      Denied. The CLI was not signed in.
                    </p>
                  </Match>
                </Switch>
              </>
            )}
          </Show>

          <button
            type="button"
            class="fs-12 text-[var(--sy-text-muted)] hover:text-[var(--sy-text)] cursor-pointer"
            onClick={home}
          >
            Continue to Syre
          </button>
        </section>
      </main>
    </div>
  );
}

export default ApproveLogin;
