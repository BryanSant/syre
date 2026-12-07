import { For, Match, Show, Switch, createEffect, createMemo, createSignal } from 'solid-js';
import { useApp } from '../../../core/app-context';
import { stripTerminal } from '../../../core/state/agent-text';
import { isPromotedItem, summarizeTurnActivity } from '../../../core/state/chat-activity';
import type { TranscriptItem } from '../../../core/state/chat-transcript';
import type { TurnBlock } from '../../../core/state/chat-turns';
import { useTranscriptHost } from '../../../shared/file-viewer/transcript-source';
import { Icon } from '../../../shared/Icon';
import { MarkdownView } from '../../../shared/MarkdownView';
import { Tooltip } from '../../../shared/Tooltip';
import { ToolCallCard } from './ToolCallCard';

export interface TurnTraceDrawerProps {
  turn: TurnBlock;
  active?: boolean;
  subtitle?: string;
  isThinking?: boolean;
  overlay?: boolean;
  onClose?: () => void;
  class?: string;
}

/**
 * Chronological Trace Inspector Drawer for a turn's work (tool calls with diffs &
 * outputs, thinking prose, plans, intermediate narration, and notices).
 */
export function TurnTraceDrawer(props: TurnTraceDrawerProps) {
  const app = useApp();
  const prefs = app.chatActivityPref;
  const host = useTranscriptHost();

  let bodyEl: HTMLDivElement | undefined;
  const [thoughtOverrides, setThoughtOverrides] = createSignal<ReadonlyMap<string, boolean>>(
    new Map(),
  );

  const roots = createMemo(() => app.pathRoots.peek(host?.source()));
  const traceItems = createMemo<TranscriptItem[]>(() =>
    props.turn.work.filter((i) => !isPromotedItem(i)),
  );
  const summary = createMemo(() => summarizeTurnActivity(props.turn));
  const hasRunningItem = createMemo(() =>
    traceItems().some(
      (i) =>
        (i.type === 'tool' && (i.call.status === 'running' || i.call.status === 'pending')) ||
        (i.type === 'thought' && i.streaming),
    ),
  );

  createEffect(
    () => ({ isActive: !!props.active, count: traceItems().length }),
    ({ isActive }) => {
      if (!isActive || !bodyEl) return;
      queueMicrotask(() => {
        if (bodyEl) bodyEl.scrollTop = bodyEl.scrollHeight;
      });
    },
  );

  const isThoughtOpen = (key: string, streaming: boolean): boolean => {
    const override = thoughtOverrides().get(key);
    return override !== undefined ? override : streaming;
  };

  const toggleThought = (key: string, streaming: boolean) => {
    const cur = isThoughtOpen(key, streaming);
    setThoughtOverrides((m) => {
      const next = new Map(m);
      next.set(key, !cur);
      return next;
    });
  };

  const openFile = (path: string, line?: number) => {
    app.fileViewer.open({
      source: host?.source() ?? null,
      path,
      mode: 'file',
      line,
    });
  };

  return (
    <div
      class={[
        'flex flex-col min-h-0 bg-[var(--sy-surface-0)] border-l border-[var(--sy-hairline)]',
        {
          'w-[min(420px,42%)] shrink-0': !props.overlay,
          'absolute inset-y-0 right-0 z-30 w-[min(92vw,420px)] shadow-[var(--sy-shadow-popover)]':
            !!props.overlay,
        },
        props.class,
      ]}
      onKeyDown={(ev) => {
        if (ev.key === 'Escape') {
          ev.stopPropagation();
          props.onClose?.();
        }
      }}
    >
      <aside
        class="flex flex-col h-full min-h-0"
        role="complementary"
        aria-label="Turn work trace"
        data-testid="trace-drawer"
      >
        <header class="flex items-center gap-2 px-3 py-2 shrink-0 border-b border-[var(--sy-hairline)] bg-[var(--sy-surface-1)]">
          <div class="min-w-0 flex-1">
            <div class="flex items-center gap-1.5">
              <Show
                when={props.active}
                fallback={
                  <Icon
                    name="list-todo"
                    size={14}
                    class="text-[var(--sy-text-muted)] shrink-0"
                  />
                }
              >
                <span
                  class="h-1.5 w-1.5 rounded-full bg-[var(--sy-blue)] sy-pulse shrink-0"
                  aria-hidden="true"
                />
              </Show>
              <h3 class="m-0 fs-12.5 font-semibold text-[var(--sy-text)] truncate">
                {props.active ? 'Live trace' : 'Work trace'}
              </h3>
            </div>
            <Show when={summary()}>
              {(s) => (
                <p
                  class="m-0 mt-0.5 fs-11 text-[var(--sy-text-muted)] truncate"
                  data-testid="trace-drawer-summary"
                >
                  {s()}
                </p>
              )}
            </Show>
          </div>

          <div
            class="inline-flex items-center rounded-[var(--sy-radius-sm)] bg-[var(--sy-surface-well)] p-0.5 shrink-0"
            role="group"
            aria-label="Inline chat activity mode"
            data-testid="trace-drawer-mode-group"
          >
            <Tooltip text="Show capped 3-line rolling preview while working">
              <button
                type="button"
                class={[
                  'rounded-[var(--sy-radius-xs,3px)] px-1.5 py-0.5 fs-10.5 font-medium cursor-pointer transition-colors sy-focusable',
                  prefs.isPreview()
                    ? 'bg-[var(--sy-surface-2)] text-[var(--sy-text)]'
                    : 'text-[var(--sy-text-muted)] hover:text-[var(--sy-text)]',
                ]}
                aria-pressed={prefs.isPreview() ? 'true' : 'false'}
                data-testid="trace-mode-preview"
                onClick={() => prefs.setMode('preview')}
              >
                Preview
              </button>
            </Tooltip>
            <Tooltip text="Show single-line status ticker (zero vertical shift)">
              <button
                type="button"
                class={[
                  'rounded-[var(--sy-radius-xs,3px)] px-1.5 py-0.5 fs-10.5 font-medium cursor-pointer transition-colors sy-focusable',
                  prefs.isCompact()
                    ? 'bg-[var(--sy-surface-2)] text-[var(--sy-text)]'
                    : 'text-[var(--sy-text-muted)] hover:text-[var(--sy-text)]',
                ]}
                aria-pressed={prefs.isCompact() ? 'true' : 'false'}
                data-testid="trace-mode-compact"
                onClick={() => prefs.setMode('compact')}
              >
                Compact
              </button>
            </Tooltip>
          </div>

          <Show when={!props.overlay}>
            <Tooltip
              text={
                prefs.tracePinned()
                  ? 'Pinned — follows active turn live'
                  : 'Pin open to follow turns live'
              }
            >
              <button
                type="button"
                class={[
                  'sy-icon-btn sy-icon-btn-sm shrink-0',
                  {
                    'bg-[var(--sy-raised)] text-[var(--sy-blue)]': prefs.tracePinned(),
                  },
                ]}
                data-testid="trace-drawer-pin"
                aria-pressed={prefs.tracePinned() ? 'true' : 'false'}
                aria-label={prefs.tracePinned() ? 'Unpin trace drawer' : 'Pin trace drawer'}
                onClick={() => prefs.toggleTracePinned()}
              >
                <Icon name="bookmark" size={14} filled={prefs.tracePinned()} />
              </button>
            </Tooltip>
          </Show>

          <Tooltip text="Close (Esc)">
            <button
              type="button"
              class="sy-icon-btn sy-icon-btn-sm shrink-0"
              data-testid="trace-drawer-close"
              aria-label="Close trace drawer"
              onClick={() => props.onClose?.()}
            >
              <Icon name="close" size={14} />
            </button>
          </Tooltip>
        </header>

        <div
          ref={(el) => {
            bodyEl = el;
          }}
          class="flex-1 min-h-0 overflow-y-auto overflow-x-hidden p-3 space-y-2.5"
          data-testid="trace-drawer-body"
        >
          <Show
            when={traceItems().length > 0}
            fallback={
              <p class="m-0 py-6 text-center fs-12 text-[var(--sy-text-muted)]">
                {props.active
                  ? props.subtitle || 'Waiting for agent activity…'
                  : 'No work steps recorded for this turn.'}
              </p>
            }
          >
            <For each={traceItems()} keyed={(it) => it.key}>
              {(it) => (
                <div class="min-w-0" data-trace-key={it().key}>
                  <Switch>
                    <Match
                      when={
                        it().type === 'tool'
                          ? (it() as Extract<TranscriptItem, { type: 'tool' }>)
                          : undefined
                      }
                    >
                      {(t) => (
                        <ToolCallCard call={t().call} children={t().children ?? []} />
                      )}
                    </Match>
                    <Match
                      when={
                        it().type === 'thought'
                          ? (it() as Extract<TranscriptItem, { type: 'thought' }>)
                          : undefined
                      }
                    >
                      {(th) => (
                        <div class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] px-3 py-2 fs-12">
                          <button
                            type="button"
                            class="flex w-full items-center gap-1.5 text-left text-[var(--sy-text-muted)] hover:text-[var(--sy-text)] cursor-pointer sy-focusable"
                            aria-expanded={
                              isThoughtOpen(th().key, th().streaming) ? 'true' : 'false'
                            }
                            onClick={() => toggleThought(th().key, th().streaming)}
                          >
                            <Icon name="brain" size={14} class="shrink-0" />
                            <span class="flex-1 font-medium">
                              {th().streaming ? 'Thinking…' : 'Thought'}
                            </span>
                            <span
                              class={[
                                'transition-transform',
                                { 'rotate-90': isThoughtOpen(th().key, th().streaming) },
                              ]}
                            >
                              <Icon name="chevron-right" size={12} />
                            </span>
                          </button>
                          <Show when={isThoughtOpen(th().key, th().streaming)}>
                            <div class="mt-1.5 border-l-2 border-[var(--sy-hairline)] pl-2.5 fs-12 leading-relaxed text-[var(--sy-text-secondary)] whitespace-pre-wrap break-words">
                              {stripTerminal(th().text)}
                            </div>
                          </Show>
                        </div>
                      )}
                    </Match>
                    <Match
                      when={
                        it().type === 'plan'
                          ? (it() as Extract<TranscriptItem, { type: 'plan' }>)
                          : undefined
                      }
                    >
                      {(pl) => (
                        <div class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] px-3 py-2.5">
                          <div class="mb-1.5 flex items-center gap-1.5 fs-11 font-semibold uppercase tracking-wide text-[var(--sy-text-muted)]">
                            <Icon name="list-todo" size={14} />
                            Plan
                          </div>
                          <ul class="m-0 p-0 list-none space-y-1">
                            <For each={pl().items} keyed={false}>
                              {(p) => (
                                <li class="flex items-start gap-2 fs-12">
                                  <span class="mt-0.5 shrink-0">
                                    <Switch
                                      fallback={
                                        <span class="mt-[3px] block h-2 w-2 rounded-full border border-[var(--sy-text-muted)]" />
                                      }
                                    >
                                      <Match when={p().status === 'completed'}>
                                        <span class="text-[var(--sy-green)]">
                                          <Icon name="check-circle" size={14} />
                                        </span>
                                      </Match>
                                      <Match when={p().status === 'in_progress'}>
                                        <span
                                          class="sy-spinner text-[var(--sy-blue)] mt-0.5"
                                          style={{ width: '10px', height: '10px' }}
                                        />
                                      </Match>
                                    </Switch>
                                  </span>
                                  <span
                                    class={[
                                      'min-w-0 break-words',
                                      {
                                        'text-[var(--sy-text-muted)] line-through':
                                          p().status === 'completed',
                                      },
                                    ]}
                                  >
                                    {p().text}
                                  </span>
                                </li>
                              )}
                            </For>
                          </ul>
                        </div>
                      )}
                    </Match>
                    <Match
                      when={
                        it().type === 'assistant'
                          ? (it() as Extract<TranscriptItem, { type: 'assistant' }>)
                          : undefined
                      }
                    >
                      {(a) => (
                        <div class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] px-3 py-2 fs-12.5 leading-relaxed text-[var(--sy-text-secondary)]">
                          <MarkdownView
                            content={a().text}
                            streaming={!!a().streaming}
                            roots={roots()}
                            onOpenFile={openFile}
                          />
                        </div>
                      )}
                    </Match>
                    <Match
                      when={
                        it().type === 'notice'
                          ? (it() as Extract<TranscriptItem, { type: 'notice' }>)
                          : undefined
                      }
                    >
                      {(n) => (
                        <div
                          class="flex min-w-0 items-start gap-1.5 px-1 fs-11.5 text-[var(--sy-text-muted)]"
                          role="note"
                        >
                          <Icon name="info" size={14} class="mt-[2px] shrink-0" />
                          <span class="min-w-0 break-words">{n().text}</span>
                        </div>
                      )}
                    </Match>
                  </Switch>
                </div>
              )}
            </For>
          </Show>

          <Show when={props.active && !hasRunningItem()}>
            <div class="flex items-center gap-1.5 px-1 pt-1 fs-11.5 text-[var(--sy-text-muted)]">
              <span class="h-1.5 w-1.5 rounded-full bg-[var(--sy-blue)] sy-pulse shrink-0" />
              <span class="truncate">
                {props.isThinking ? 'Thinking…' : props.subtitle || 'Working…'}
              </span>
            </div>
          </Show>
        </div>
      </aside>
    </div>
  );
}

export default TurnTraceDrawer;
