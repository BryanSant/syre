import { Show, createEffect, createSignal } from 'solid-js';
import { useApp } from '../../core/app-context';
import { defaultDeviceName } from './device-name';

export interface PairViewProps {
  code: string;
  /** A local launcher link (`syre open`): sign in right away with the default name. */
  launch?: boolean;
  onPaired?: () => void;
  onCancel?: () => void;
}

/**
 * `/pair/:code`: name this device and sign in with a one-time pairing code. On success
 * the hub sets this browser's own session cookie and the app opens.
 */
export function PairView(props: PairViewProps) {
  const app = useApp();

  const [name, setName] = createSignal(defaultDeviceName());
  const [submitting, setSubmitting] = createSignal(false);
  let autoSubmitted = false;

  async function submit(): Promise<void> {
    const trimmed = name().trim();
    if (!trimmed) return;
    setSubmitting(true);
    try {
      if (await app.auth.pair(props.code, trimmed)) {
        props.onPaired?.();
      }
    } finally {
      setSubmitting(false);
    }
  }

  createEffect(
    () => ({ launch: !!props.launch, code: props.code }),
    ({ launch, code }) => {
      if (launch && code && !autoSubmitted) {
        autoSubmitted = true;
        void submit();
      }
    },
  );

  function handleSubmit(event: SubmitEvent): void {
    event.preventDefault();
    void submit();
  }

  return (
    <main class="min-h-dvh w-screen flex items-center justify-center bg-[var(--sy-bg-canvas)] px-4 py-8">
      <form
        onSubmit={handleSubmit}
        class="w-full max-w-sm rounded-xl border border-[var(--sy-border)] bg-[var(--sy-surface-2)] p-6 shadow-2xl space-y-5"
        aria-labelledby="pair-title"
      >
        <div class="flex items-center gap-3">
          <img src="/logo.svg" alt="" class="h-9 w-9 rounded-lg" />
          <div>
            <h1 id="pair-title" class="fs-15 font-semibold tracking-tight text-[var(--sy-text)]">
              Sign in to Syre
            </h1>
            <p class="fs-12 text-[var(--sy-text-muted)]">
              Code{' '}
              <span
                class="font-mono-ide tracking-[0.15em] text-[var(--sy-text)]"
                data-testid="pair-code"
              >
                {props.code}
              </span>
            </p>
          </div>
        </div>

        <div>
          <label
            for="device-name"
            class="block fs-11 font-medium text-[var(--sy-text-muted)] mb-1.5"
          >
            Name this device
          </label>
          <input
            id="device-name"
            name="name"
            value={name()}
            onInput={(e) => setName(e.currentTarget.value)}
            maxlength={60}
            autocomplete="off"
            class="w-full rounded-lg border border-[var(--sy-border)] bg-[var(--sy-bg-canvas)] px-3 py-2 fs-14 text-[var(--sy-text)] focus:bg-[var(--sy-field-bg-focus)] focus:outline-none"
          />
          <p class="mt-1.5 fs-11 leading-snug text-[var(--sy-text-muted)]">
            Shown in Settings → Devices, where you can revoke it. It stays signed in while you use
            it at least every few months.
          </p>
        </div>

        <Show when={app.auth.error()}>
          {(err) => (
            <div
              role="alert"
              class="rounded-lg border border-[var(--sy-red)]/30 bg-[var(--sy-red-soft)] px-3 py-2 fs-12 text-[var(--sy-red)]"
            >
              {err()}
            </div>
          )}
        </Show>

        <div class="flex items-center gap-3">
          <button
            type="submit"
            disabled={submitting() || !name().trim()}
            class="flex-1 rounded-lg bg-[var(--sy-primary-bg)] hover:bg-[var(--sy-primary-bg-hover)] disabled:opacity-40 px-4 py-2 fs-13 font-medium text-[var(--sy-primary-fg)] transition cursor-pointer"
          >
            {submitting() ? 'Signing in...' : 'Sign in'}
          </button>
          <button
            type="button"
            onClick={() => props.onCancel?.()}
            class="fs-12 text-[var(--sy-text-muted)] hover:text-[var(--sy-text)] cursor-pointer"
          >
            Cancel
          </button>
        </div>
      </form>
    </main>
  );
}

export default PairView;
