import {
  For,
  Match,
  Show,
  Switch,
  createEffect,
  createMemo,
  createSignal,
  onSettled,
} from 'solid-js';
import { useApp } from '../../../core/app-context';
import type { ActivityDisplayMode } from '../../../core/services/chat-activity-preference.service';
import {
  type ActivityStep,
  activityCountLabel,
  activitySteps,
  summarizeTurnActivity,
  toolToneClass,
} from '../../../core/state/chat-activity';
import type { TurnBlock } from '../../../core/state/chat-turns';
import { Icon } from '../../../shared/Icon';
import { Tooltip } from '../../../shared/Tooltip';
import './TurnActivity.css';

/** Minimum time (ms) an active step label stays visible before swapping to avoid strobing on rapid tool bursts. */
export const LABEL_DWELL_MS = 350;
/** Show elapsed seconds only once active work reaches this threshold so quick turns feel snappy. */
export const ELAPSED_SHOW_AFTER_S = 3;
/** Maximum number of recent steps shown inside the capped live-preview viewport. */
const PREVIEW_MAX_ROWS = 4;

function stepIconTone(step: ActivityStep): string | undefined {
  if (step.kind === 'thinking') return toolToneClass('think');
  return step.category ? toolToneClass(step.category) : undefined;
}

export interface TurnActivityProps {
  turn: TurnBlock;
  /** True while this turn is actively running before final answer prose begins streaming. */
  active?: boolean;
  subtitle?: string;
  isThinking?: boolean;
  /** True when the full trace for this turn is currently visible (drawer or inline). */
  expanded?: boolean;
  /** Automatically drops inline display to Compact (1 line) when the side Trace Drawer is open. */
  deduplicatePreview?: boolean;
  onInspect?: () => void;
  /** Called when expanding Live preview while the side Trace Drawer is open. */
  onExpandPreview?: () => void;
  class?: string;
}

/**
 * Unified per-turn activity bar supporting Compact and Live preview modes:
 * - Compact: constant-height 1-line live ticker -> 1-line settled summary (zero vertical shift).
 * - Live preview: same 1-line header + capped (~3-line) top-faded rolling viewport while working,
 *   collapsing smoothly the instant answer tokens begin streaming.
 */
export function TurnActivity(props: TurnActivityProps) {
  const app = useApp();
  const prefs = app.chatActivityPref;

  const active = () => !!props.active;
  const expanded = () => !!props.expanded;
  const subtitle = () => props.subtitle ?? '';

  const effectiveMode = createMemo<ActivityDisplayMode>(() =>
    props.deduplicatePreview ? 'compact' : prefs.mode(),
  );

  const steps = createMemo<ActivityStep[]>(() =>
    activitySteps(props.turn.work, {
      active: active(),
      subtitle: subtitle(),
      isThinking: !!props.isThinking,
    }),
  );

  const activeStep = createMemo<ActivityStep | null>(() => {
    const list = steps();
    for (let i = list.length - 1; i >= 0; i--) {
      if (list[i].status === 'running') return list[i];
    }
    return list[list.length - 1] ?? null;
  });

  const previewRows = createMemo<ActivityStep[]>(() => steps().slice(-PREVIEW_MAX_ROWS));

  const previewOpen = createMemo(
    () =>
      active() &&
      !props.turn.answerStarted &&
      effectiveMode() === 'preview' &&
      previewRows().length > 0,
  );

  const [previewMounted, setPreviewMounted] = createSignal(false);
  let collapseUnmountTimer: ReturnType<typeof setTimeout> | null = null;

  const stepCountLabel = createMemo(() => activityCountLabel(props.turn.work));
  const settledSummary = createMemo(() => summarizeTurnActivity(props.turn));

  // Dwell-throttled active header label
  const [displayedLabel, setDisplayedLabel] = createSignal('Thinking…');
  let lastLabelSwapAt = 0;
  let dwellTimer: ReturnType<typeof setTimeout> | null = null;
  let pendingLabel = '';
  let currentLabel = 'Thinking…';

  const clearDwellTimer = () => {
    if (dwellTimer) {
      clearTimeout(dwellTimer);
      dwellTimer = null;
    }
  };

  // Elapsed active seconds
  const [elapsedSeconds, setElapsedSeconds] = createSignal(0);
  const elapsedLabel = createMemo(() => {
    const s = elapsedSeconds();
    if (s < ELAPSED_SHOW_AFTER_S) return '';
    if (s < 60) return `${s}s`;
    const m = Math.floor(s / 60);
    return `${m}m ${String(s % 60).padStart(2, '0')}s`;
  });

  const toggleAriaLabel = createMemo(() => {
    if (active()) {
      return expanded()
        ? `Hide work trace: ${displayedLabel()}`
        : `Show work trace: ${displayedLabel()}`;
    }
    const summary = settledSummary();
    return expanded()
      ? `Hide work trace${summary ? ` (${summary})` : ''}`
      : `Show work trace${summary ? ` (${summary})` : ''}`;
  });

  const previewToggleAriaLabel = createMemo(() =>
    previewOpen() ? 'Collapse live preview to compact view' : 'Expand live preview',
  );

  const togglePreviewMode = () => {
    if (props.deduplicatePreview) {
      prefs.setMode('preview');
      props.onExpandPreview?.();
      return;
    }
    prefs.toggleMode();
  };

  createEffect(
    () => ({
      isActive: active(),
      raw: activeStep()?.label || subtitle() || 'Thinking…',
    }),
    ({ isActive, raw }) => {
      if (!isActive) {
        clearDwellTimer();
        currentLabel = raw;
        setDisplayedLabel(raw);
        lastLabelSwapAt = 0;
        return;
      }
      const now = Date.now();
      if (lastLabelSwapAt === 0 || now - lastLabelSwapAt >= LABEL_DWELL_MS) {
        clearDwellTimer();
        currentLabel = raw;
        setDisplayedLabel(raw);
        lastLabelSwapAt = now;
        return;
      }
      if (raw === currentLabel) {
        clearDwellTimer();
        return;
      }
      pendingLabel = raw;
      if (!dwellTimer) {
        const wait = Math.max(16, LABEL_DWELL_MS - (now - lastLabelSwapAt));
        dwellTimer = setTimeout(() => {
          dwellTimer = null;
          currentLabel = pendingLabel;
          setDisplayedLabel(pendingLabel);
          lastLabelSwapAt = Date.now();
        }, wait);
      }
    },
  );

  createEffect(
    () => ({ isActive: active(), startedAt: props.turn.startedAt }),
    ({ isActive, startedAt }) => {
      if (!isActive) {
        setElapsedSeconds(0);
        return;
      }
      const parsed = Date.parse(startedAt);
      const origin = Number.isFinite(parsed) ? parsed : Date.now();
      const update = () => {
        setElapsedSeconds(Math.max(0, Math.floor((Date.now() - origin) / 1000)));
      };
      update();
      const timer = setInterval(update, 1000);
      return () => clearInterval(timer);
    },
  );

  createEffect(
    () => ({ open: previewOpen(), isPreview: effectiveMode() === 'preview' }),
    ({ open, isPreview }) => {
      if (collapseUnmountTimer) {
        clearTimeout(collapseUnmountTimer);
        collapseUnmountTimer = null;
      }
      if (open) {
        setPreviewMounted(true);
      } else if (!isPreview) {
        setPreviewMounted(false);
      } else {
        collapseUnmountTimer = setTimeout(() => {
          collapseUnmountTimer = null;
          if (!previewOpen()) setPreviewMounted(false);
        }, 220);
      }
    },
  );

  onSettled(() => () => {
    clearDwellTimer();
    if (collapseUnmountTimer) {
      clearTimeout(collapseUnmountTimer);
      collapseUnmountTimer = null;
    }
  });

  return (
    <div
      class={['block min-w-0', props.class]}
      data-activity-mode={effectiveMode()}
      data-activity-active={active() ? 'true' : 'false'}
    >
      <div
        class={[
          'group/activity min-w-0 rounded-[var(--sy-radius-lg)] transition-colors',
          {
            'bg-[var(--sy-surface-1)] border border-[var(--sy-hairline)] px-2.5 py-1.5':
              previewOpen(),
          },
        ]}
        data-testid="turn-activity"
      >
        <div class="flex items-center gap-1.5 min-w-0">
          <Show
            when={active()}
            fallback={
              <button
                type="button"
                class="sy-btn sy-btn-sm min-w-0 flex-1 justify-start gap-1.5 -ml-2 fs-12 text-[var(--sy-text-muted)] hover:text-[var(--sy-text)]"
                data-testid="turn-work-summary"
                aria-expanded={expanded() ? 'true' : 'false'}
                aria-label={toggleAriaLabel()}
                onClick={() => props.onInspect?.()}
              >
                <span class="shrink-0">Worked</span>
                <Show when={settledSummary()}>
                  {(summary) => (
                    <Tooltip text={summary()} wrap whenTruncated triggerClass="min-w-0">
                      <span
                        class="min-w-0 truncate text-[var(--sy-text-muted)]"
                        data-testid="activity-summary"
                      >
                        · {summary()}
                      </span>
                    </Tooltip>
                  )}
                </Show>
              </button>
            }
          >
            <button
              type="button"
              class={[
                'sy-btn sy-btn-sm min-w-0 flex-1 justify-start gap-1.5 fs-12 text-[var(--sy-text-muted)] hover:text-[var(--sy-text)]',
                { '-ml-2': !previewOpen() },
              ]}
              data-testid="activity-mode-toggle"
              aria-expanded={previewOpen() ? 'true' : 'false'}
              aria-label={previewToggleAriaLabel()}
              onClick={togglePreviewMode}
            >
              <span
                class={['shrink-0 inline-flex transition-transform', { 'rotate-90': previewOpen() }]}
                aria-hidden="true"
              >
                <Icon name="chevron-right" size={13} />
              </span>
              <Switch
                fallback={
                  <span class="sy-working-wrench shrink-0" data-testid="working-wrench">
                    <Icon name={activeStep()?.icon || 'wrench'} size={14} />
                  </span>
                }
              >
                <Match when={activeStep()?.kind === 'thinking'}>
                  <span class="sy-thinking-brain shrink-0" data-testid="thinking-brain">
                    <Icon name="brain" size={15} />
                  </span>
                </Match>
                <Match when={subtitle() === 'Waiting on sub-agents'}>
                  <span class="sy-spinner shrink-0" style={{ width: '10px', height: '10px' }} />
                </Match>
              </Switch>
              <Tooltip text={displayedLabel()} wrap whenTruncated triggerClass="min-w-0">
                <span
                  class="min-w-0 truncate font-medium sy-activity-shimmer"
                  data-testid="activity-active-label"
                >
                  {displayedLabel()}
                </span>
              </Tooltip>
              <Show when={stepCountLabel()}>
                {(sc) => (
                  <span
                    class="shrink-0 text-[var(--sy-text-muted)] tabular-nums"
                    data-testid="activity-step-count"
                  >
                    · {sc()}
                  </span>
                )}
              </Show>
              <Show when={elapsedLabel()}>
                {(el) => (
                  <span
                    class="shrink-0 font-mono-ide fs-11 text-[var(--sy-text-muted)] tabular-nums"
                    data-testid="activity-elapsed"
                  >
                    · {el()}
                  </span>
                )}
              </Show>
            </button>
          </Show>

          <Tooltip text={expanded() ? 'Hide work trace' : 'Show work trace'}>
            <button
              type="button"
              class={[
                'sy-icon-btn sy-icon-btn-sm shrink-0',
                { 'bg-[var(--sy-raised)] text-[var(--sy-blue)]': expanded() },
              ]}
              data-testid="turn-work-toggle"
              aria-pressed={expanded() ? 'true' : 'false'}
              aria-label={toggleAriaLabel()}
              onClick={() => props.onInspect?.()}
            >
              <Icon name="list-todo" size={14} />
            </button>
          </Tooltip>
        </div>

        <Show when={effectiveMode() === 'preview' && previewMounted()}>
          <div
            class={['sy-activity-collapse', { 'sy-activity-collapse-open': previewOpen() }]}
            aria-hidden={!previewOpen() ? 'true' : 'false'}
            data-testid="activity-preview-shell"
          >
            <div>
              <Show when={previewRows().length > 0}>
                <div
                  class="sy-activity-preview-mask mt-1 pt-1 border-t border-[var(--sy-hairline)] space-y-0.5"
                  data-testid="activity-preview"
                >
                  <For each={previewRows()} keyed={(step) => step.key}>
                    {(step) => (
                      <div
                        class={[
                          'flex items-center gap-1.5 h-[20px] leading-[20px] min-w-0 fs-11.5',
                          {
                            'text-[var(--sy-text-secondary)]': step().status === 'running',
                            'text-[var(--sy-text-muted)]': step().status !== 'running',
                            italic: step().kind === 'thinking',
                          },
                        ]}
                        data-testid="activity-preview-row"
                        data-step-kind={step().kind}
                      >
                        <span class={['shrink-0 inline-flex items-center opacity-85', stepIconTone(step())]}>
                          <Icon name={step().icon} size={12} />
                        </span>
                        <span class="min-w-0 flex-1 truncate">{step().label}</span>
                        <Switch>
                          <Match when={step().status === 'running'}>
                            <span
                              class="h-1.5 w-1.5 rounded-full bg-[var(--sy-blue)] sy-pulse shrink-0"
                              aria-hidden="true"
                            />
                          </Match>
                          <Match when={step().status === 'failed'}>
                            <span class="text-[var(--sy-red)] shrink-0">
                              <Icon name="x-circle" size={11} />
                            </span>
                          </Match>
                          <Match when={step().status === 'nonzero'}>
                            <span class="text-[var(--sy-amber-fg)] shrink-0">
                              <Icon name="alert" size={11} />
                            </span>
                          </Match>
                          <Match when={step().status === 'completed'}>
                            <span class="text-[var(--sy-green)] opacity-75 shrink-0">
                              <Icon name="check" size={11} />
                            </span>
                          </Match>
                        </Switch>
                      </div>
                    )}
                  </For>
                </div>
              </Show>
            </div>
          </div>
        </Show>
      </div>
    </div>
  );
}

export default TurnActivity;
