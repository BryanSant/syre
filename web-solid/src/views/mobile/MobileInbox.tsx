import { For, Loading, Show, createMemo, createSignal, lazy } from 'solid-js';
import { toast } from 'solid-sonner';
import { useApp } from '../../core/app-context';
import type { SupportedLang } from '../../components/ui/shiki-highlight';

const LazyCodeSheet = lazy(() => import('../../components/ui/CodeSheet'));

const SAMPLE_DIFF = `// Solid 2.0 draft-first store update (zero map clone)
setState((draft) => {
  const current = ensureDraft(draft, chatId, 'working');
  const last = current.items[current.items.length - 1];
  if (last?.kind === 'assistant' && last.streaming) {
    last.text += delta;
  }
});`;

/**
 * Phase 0 mobile-first Inbox view (idiomatic Solid 2.0 + Tailwind v4 + Kobalte 2 + solid-sonner).
 * Demonstrates fine-grained streaming state, lazy Shiki code preview sheet, and swipeable toasts.
 */
export default function MobileInbox() {
  const app = useApp();
  const [sheetOpen, setSheetOpen] = createSignal(false);
  const [sheetFile, setSheetFile] = createSignal<{ title: string; code: string; lang: SupportedLang }>({
    title: 'chat.store.ts',
    code: SAMPLE_DIFF,
    lang: 'ts',
  });

  const pending = createMemo(() => app.inbox.pendingDecisions());
  const workingCount = createMemo(() => app.inbox.workingCount());
  const fleetLabel = createMemo(() => {
    if (app.inbox.state.fleetPaused) return 'FLEET: PAUSED';
    if (app.socket.state() === 'connected') return 'FLEET: RUNNING';
    return `FLEET: ${app.socket.state().toUpperCase()}`;
  });

  function decide(id: string, choice: string) {
    app.inbox.answerDecision(id, choice);
    toast.success(`Decision recorded: ${choice}`);
  }

  function openCodePreview(title: string, code: string, lang: SupportedLang) {
    setSheetFile({ title, code, lang });
    setSheetOpen(true);
  }

  return (
    <div class="flex h-dvh flex-col overflow-y-auto bg-[var(--sy-bg-canvas)] text-[var(--sy-text)]">
      <header class="flex shrink-0 items-center justify-between px-4 pt-4 pb-2.5">
        <h1 class="m-0 text-[16px] font-semibold tracking-tight">syre</h1>
        <span
          class={[
            'font-mono-ide text-[11px]',
            {
              'text-[var(--sy-violet)]': app.inbox.state.fleetPaused,
              'text-[var(--sy-text-muted)]': !app.inbox.state.fleetPaused,
            },
          ]}
          data-testid="mobile-fleet-state"
        >
          {fleetLabel()}
        </span>
      </header>

      <div
        class={[
          'mx-4 mt-1 rounded-[var(--sy-radius-md)] px-3 py-2.5 text-[14px]',
          {
            'bg-[var(--sy-amber-soft)]': pending().length > 0,
            'bg-[var(--sy-surface-1)]': pending().length === 0,
          },
        ]}
        role="status"
        data-testid="mobile-banner"
      >
        <Show
          when={pending().length > 0}
          fallback={<span class="text-[var(--sy-text-secondary)]">No pending decisions</span>}
        >
          <b>
            ▲ {pending().length} decision{pending().length === 1 ? '' : 's'}
          </b>
        </Show>
        <span> · {workingCount()} working</span>
      </div>

      <main class="flex-1 px-4 pb-4">
        <h2
          class="mt-4 mb-2 text-[12px] font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]"
          id="sy-inbox-decisions"
        >
          Decisions
        </h2>
        <ul class="m-0 list-none space-y-2 p-0" aria-labelledby="sy-inbox-decisions" data-testid="mobile-decisions">
          <For
            each={pending()}
            fallback={
              <li class="py-3 text-[13px] text-[var(--sy-text-muted)]">
                When an agent needs a decision, it shows up here.
              </li>
            }
          >
            {(item) => (
              <li class="rounded-[var(--sy-radius-lg)] border border-[var(--sy-border)] bg-[var(--sy-surface-1)] p-3.5">
                <div class="flex items-center justify-between gap-2 text-[12px] text-[var(--sy-text-secondary)]">
                  <span class="font-mono-ide">{item.sid}</span>
                  <span>
                    {item.agent} · {item.machine}
                  </span>
                </div>
                <p class="mt-1.5 mb-3 text-[13.5px] leading-snug text-[var(--sy-text)]">{item.prompt}</p>
                <div class="flex flex-wrap gap-2">
                  <For each={item.options}>
                    {(opt) => (
                      <button
                        type="button"
                        class="sy-btn sy-btn-soft h-[40px] flex-1"
                        onClick={() => decide(item.id, opt)}
                      >
                        {opt}
                      </button>
                    )}
                  </For>
                </div>
              </li>
            )}
          </For>
        </ul>

        <h2 class="mt-5 mb-2 text-[12px] font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]">
          Active Sessions
        </h2>
        <ul class="m-0 list-none space-y-2 p-0" data-testid="mobile-sessions">
          <For
            each={app.inbox.state.sessions}
            fallback={<li class="py-2 text-[13px] text-[var(--sy-text-muted)]">No active sessions.</li>}
          >
            {(session) => {
              const latestText = createMemo(() => {
                const t = app.chat.state.transcripts[session.id];
                const last = t?.items[t.items.length - 1];
                return last && last.type === 'assistant' ? last.text : session.now;
              });
              return (
                <li class="rounded-[var(--sy-radius-lg)] border border-[var(--sy-hairline)] bg-[var(--sy-surface-1)] p-3">
                  <div class="flex items-center justify-between gap-2">
                    <span class="truncate text-[13.5px] font-medium">{session.title}</span>
                    <span class="shrink-0 font-mono-ide text-[11px] text-[var(--sy-text-muted)]">
                      {session.sid}
                    </span>
                  </div>
                  <div class="mt-0.5 text-[12px] text-[var(--sy-text-secondary)]">
                    {session.agent} · {session.machine}
                  </div>
                  <p
                    class="mt-1.5 mb-0 truncate font-mono-ide text-[12px] text-[var(--sy-text-code)]"
                    data-testid={`session-stream-${session.id}`}
                  >
                    {latestText()}
                  </p>
                </li>
              );
            }}
          </For>
        </ul>

        <div class="mt-5 flex gap-2">
          <button
            type="button"
            class="sy-btn sy-btn-soft h-[44px] flex-1"
            data-testid="open-code-preview"
            onClick={() => openCodePreview('chat.store.ts', SAMPLE_DIFF, 'ts')}
          >
            Inspect Diff (Lazy Shiki)
          </button>
          <button
            type="button"
            class="sy-btn sy-btn-soft h-[44px]"
            data-testid="toggle-fleet-pause"
            onClick={() => {
              app.inbox.toggleFleetPause();
              toast(app.inbox.state.fleetPaused ? 'Fleet resumed' : 'Fleet paused');
            }}
          >
            {app.inbox.state.fleetPaused ? 'Resume' : 'Pause'}
          </button>
        </div>
      </main>

      <Show when={sheetOpen()}>
        <Loading fallback={null}>
          <LazyCodeSheet
            open={sheetOpen()}
            onOpenChange={(next) => setSheetOpen(next)}
            title={sheetFile().title}
            code={sheetFile().code}
            lang={sheetFile().lang}
          />
        </Loading>
      </Show>
    </div>
  );
}
