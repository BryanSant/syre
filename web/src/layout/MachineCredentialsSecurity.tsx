import { For, Show, createSignal } from 'solid-js';
import { useApp } from '../core/app-context';
import type { RotationResponse } from '../core/models/syre.models';
import { displayId } from '../shared/DisplayId';

/**
 * Settings → Security: "Rotate machine credentials" (SYR-W1YRP). Machines that joined by
 * hand lose their credential at once and are listed as needing a new join code;
 * machines the hub installs itself are not affected.
 */
export function MachineCredentialsSecurity() {
  const app = useApp();

  const [confirming, setConfirming] = createSignal(false);
  const [busy, setBusy] = createSignal(false);
  const [error, setError] = createSignal('');
  const [result, setResult] = createSignal<RotationResponse | null>(null);

  async function rotate(): Promise<void> {
    setBusy(true);
    setError('');
    try {
      setResult(await app.api.rotateMachineCredentials());
      setConfirming(false);
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Rotation failed');
    } finally {
      setBusy(false);
    }
  }

  return (
    <div
      class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-3"
      data-testid="security-machine-credentials"
    >
      <div class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
        Security
      </div>
      <div class="flex items-start justify-between gap-3">
        <div>
          <div class="fs-12.5 text-[var(--sy-text)]">Rotate machine credentials</div>
          <p class="m-0 fs-11.5 text-[var(--sy-text-muted)] leading-relaxed mt-0.5">
            Machines that joined with a code are disconnected and need a new code. Machines the hub
            installs itself are not affected.
          </p>
        </div>
        <Show when={!confirming()}>
          <button
            type="button"
            class="sy-btn sy-btn-sm sy-btn-danger shrink-0"
            onClick={() => setConfirming(true)}
            data-testid="rotate-machine-credentials"
          >
            Rotate
          </button>
        </Show>
      </div>

      <Show when={confirming()}>
        <div
          class="rounded-md bg-[var(--sy-red-soft)] p-2.5 space-y-2"
          role="alertdialog"
          aria-label="Confirm rotating machine credentials"
        >
          <p class="m-0 fs-11.5 text-[var(--sy-danger-fg)]">
            Disconnect every machine that joined with a code until it joins again?
          </p>
          <div class="flex justify-end gap-2">
            <button
              type="button"
              class="sy-btn sy-btn-sm sy-btn-soft"
              onClick={() => setConfirming(false)}
              disabled={busy()}
            >
              Cancel
            </button>
            <button
              type="button"
              class="rounded-md bg-[var(--sy-red)] hover:bg-[var(--sy-red)]/85 disabled:opacity-50 px-3 py-1 fs-11 font-medium text-white cursor-pointer"
              onClick={() => void rotate()}
              disabled={busy()}
              data-testid="confirm-rotate-machine-credentials"
            >
              {busy() ? 'Rotating...' : 'Yes, rotate'}
            </button>
          </div>
        </div>
      </Show>

      <Show when={error()}>
        {(err) => (
          <div role="alert" class="rounded-md bg-[var(--sy-red-soft)] px-3 py-2 fs-11.5 text-[var(--sy-red)]">
            {err()}
          </div>
        )}
      </Show>

      <Show when={result()}>
        {(r) => (
          <div class="space-y-1.5 fs-11.5" role="status" data-testid="rotation-result">
            <Show
              when={r().results.length > 0}
              fallback={
                <div class="text-[var(--sy-green)]">
                  No machines joined with a code; nothing to rotate.
                </div>
              }
            >
              <div class="text-[var(--sy-text)]">
                {r().needs_join} machine(s) need a new join code (Add machine → Manual)
                {r().failed ? `, ${r().failed} failed` : ''}:
              </div>
              <ul class="space-y-1 m-0 p-0 list-none">
                <For each={r().results}>
                  {(m) => (
                    <li class="flex items-center justify-between gap-2 rounded bg-[var(--sy-surface-1)] px-2.5 py-1.5">
                      <span class="text-[var(--sy-text)] truncate">
                        {m.name}{' '}
                        <span class="font-mono-ide text-[var(--sy-text-muted)]">
                          {displayId(m.worker_sid)}
                        </span>
                      </span>
                      <span
                        class={{
                          'text-[var(--sy-danger-fg)]': m.action === 'failed',
                          'text-[var(--sy-amber)]': m.action !== 'failed',
                        }}
                      >
                        {m.action === 'failed' ? `failed: ${m.error}` : 'needs a new join code'}
                      </span>
                    </li>
                  )}
                </For>
              </ul>
            </Show>
          </div>
        )}
      </Show>
    </div>
  );
}

export default MachineCredentialsSecurity;
