import { For, Show, createMemo, createSignal, onSettled } from 'solid-js';
import { useApp } from '../../core/app-context';
import { localHostSummary } from '../../layout/AddMachinePanel';
import { Icon } from '../../shared/Icon';

export const FIRST_RUN_SUGGESTIONS = [
  "Summarize what's running on my machines",
  'Fix the failing tests in this repo',
  'Review my open PRs',
  'Add my desktop over SSH',
] as const;

export interface FirstRunProps {
  /** The user is ready to chat (a suggestion or their own first message). */
  onStart: (text: string) => void;
  class?: string;
}

/**
 * Work on a fresh hub: what Syre is, and "Add this machine" (the hub starts this
 * machine's syred, as the Add Machine dialog does). The orchestrator needs a machine
 * to run on, so the composer stays disabled until one is online.
 */
export function FirstRun(props: FirstRunProps) {
  const app = useApp();

  const [busy, setBusy] = createSignal(false);
  const [error, setError] = createSignal('');
  const [draft, setDraft] = createSignal('');
  const [addingId, setAddingId] = createSignal('');

  let timer: ReturnType<typeof setTimeout> | null = null;

  const local = () => app.setup.local();
  const online = createMemo(
    () => app.fleet.workers().find((w) => w.status === 'online') ?? null,
  );
  const starting = createMemo(() => {
    const id = addingId();
    if (!id) return false;
    const w = app.fleet.workersById()[id];
    return w?.status !== 'online' && w?.launch_state !== 'failed';
  });
  const canAdd = createMemo(() => {
    const lh = local();
    return !lh || lh.connected || lh.syred_found || !!lh.worker_id;
  });
  const localLine = createMemo(() => {
    const lh = local();
    if (!lh) {
      return app.setup.loading()
        ? 'Checking this machine…'
        : app.setup.error() || 'syred not found yet';
    }
    const id = addingId();
    const w = id ? app.fleet.workersById()[id] : undefined;
    if (w?.launch_state === 'failed') {
      return `Could not start syred: ${w.launch_error || 'unknown error'}`;
    }
    return localHostSummary(lh);
  });

  onSettled(() => {
    if (!app.setup.status()) void app.setup.load();
    return () => {
      if (timer) {
        clearTimeout(timer);
        timer = null;
      }
    };
  });

  /** The socket usually reports the machine first; poll as a fallback. */
  const follow = () => {
    if (!starting()) {
      void app.setup.load();
      return;
    }
    timer = setTimeout(() => {
      void app.fleet.refresh().then(() => follow());
    }, 2000);
  };

  const addLocal = async () => {
    if (busy()) return;
    setBusy(true);
    setError('');
    try {
      const res = await app.api.addLocalWorker();
      app.setup.markCompleted();
      setAddingId(res.worker_id);
      await app.fleet.refresh();
      follow();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Could not add this machine');
    } finally {
      setBusy(false);
    }
  };

  const submit = () => {
    const t = draft().trim();
    if (!t || !online()) return;
    props.onStart(t);
  };

  const onKeyDown = (ev: KeyboardEvent) => {
    if (ev.key !== 'Enter' || ev.shiftKey || ev.isComposing) return;
    ev.preventDefault();
    submit();
  };

  return (
    <div class={['flex flex-col min-h-0 h-full overflow-y-auto', props.class]}>
      <div class="flex-1 sy-chat-band pt-10 pb-4 flex flex-col gap-5" data-testid="first-run">
        <h1 class="m-0 fs-26 font-semibold tracking-tight text-[var(--sy-text)]">
          Welcome to Syre
        </h1>
        <p class="m-0 fs-15 leading-relaxed text-[var(--sy-text-secondary)]">
          Syre runs coding agents on your own machines with the subscriptions you already have. You
          chat with the orchestrator here; it sends work to agents across your machines, and you can
          watch, answer their questions, or take over at any time.
        </p>

        <Show
          when={online()}
          fallback={
            <section
              class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-1)] px-5 py-4 flex flex-col gap-3"
              aria-labelledby="sy-first-run-step"
            >
              <h2
                id="sy-first-run-step"
                class="m-0 fs-13 font-normal text-[var(--sy-text-secondary)]"
              >
                Step 1 · The orchestrator needs a machine to run on
              </h2>
              <div class="flex flex-wrap items-center gap-3">
                <div class="flex-1 min-w-[220px]">
                  <div class="font-semibold text-[var(--sy-text)]">
                    This machine{local()?.hostname ? ` (${local()!.hostname})` : ''}
                  </div>
                  <div
                    class="mt-0.5 fs-12.5 text-[var(--sy-text-secondary)]"
                    data-testid="first-run-local"
                  >
                    {localLine()}
                  </div>
                </div>
                <button
                  type="button"
                  class="sy-btn sy-btn-primary h-10 px-4"
                  data-testid="first-run-add-local"
                  disabled={busy() || starting() || !canAdd()}
                  onClick={() => void addLocal()}
                >
                  <Show
                    when={busy() || starting()}
                    fallback="Add this machine"
                  >
                    <span class="sy-spinner" style={{ width: '12px', height: '12px' }} />
                    Starting syred…
                  </Show>
                </button>
              </div>
              <Show when={error()}>
                <p role="alert" class="m-0 fs-12.5 text-[var(--sy-red)]">
                  {error()}
                </p>
              </Show>
              <p class="m-0 fs-12.5 text-[var(--sy-text-muted)]">
                or{' '}
                <button
                  type="button"
                  class="underline text-[var(--sy-blue)] hover:text-[#cfe2ff]"
                  data-testid="first-run-ssh"
                  onClick={() => app.ui.openMachines('add')}
                >
                  add another machine over SSH
                </button>
              </p>
            </section>
          }
        >
          {(w) => (
            <div
              class="flex items-center gap-2 whitespace-nowrap rounded-[var(--sy-radius-lg)] bg-[var(--sy-green-soft)] px-4 py-3.5 fs-13.5 text-[var(--sy-green)]"
              role="status"
              data-testid="first-run-online"
            >
              <Icon name="check" size={13} />
              <span class="min-w-0 truncate">
                {w().name} is online. Ask the orchestrator for anything below.
              </span>
            </div>
          )}
        </Show>

        <div class="flex flex-wrap gap-2">
          <For each={FIRST_RUN_SUGGESTIONS}>
            {(s) => (
              <button
                type="button"
                class="sy-btn sy-btn-soft"
                disabled={!online()}
                onClick={() => props.onStart(s)}
              >
                {s}
              </button>
            )}
          </For>
        </div>
      </div>

      <form
        class="sy-chat-band pb-5 shrink-0"
        onSubmit={(ev) => {
          ev.preventDefault();
          submit();
        }}
      >
        <div
          class={[
            'rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-2)] px-4 py-3 shadow-[var(--sy-shadow-composer)]',
            { 'opacity-60': !online() },
          ]}
        >
          <label class="sy-sr-only" for="sy-first-run-composer">
            Message the orchestrator
          </label>
          <textarea
            id="sy-first-run-composer"
            rows={2}
            class="w-full resize-none bg-transparent fs-14 text-[var(--sy-text)] placeholder:text-[var(--sy-text-muted)] outline-none"
            data-testid="first-run-composer"
            disabled={!online()}
            placeholder={
              online()
                ? 'Ask anything, queue new work, @ a machine or file…'
                : 'Add a machine to start chatting with the orchestrator'
            }
            value={draft()}
            onInput={(ev) => setDraft(ev.currentTarget.value)}
            onKeyDown={onKeyDown}
          />
        </div>
      </form>
    </div>
  );
}

export default FirstRun;
