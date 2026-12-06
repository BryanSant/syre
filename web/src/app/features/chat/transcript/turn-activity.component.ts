import {
  ChangeDetectionStrategy,
  Component,
  DestroyRef,
  computed,
  effect,
  inject,
  input,
  output,
  signal,
  untracked,
} from '@angular/core';
import { ActivityDisplayMode, ChatActivityPreferenceService } from '../../../core/services/chat-activity-preference.service';
import {
  ActivityStep,
  activityCountLabel,
  activitySteps,
  summarizeTurnActivity,
} from '../../../core/state/chat-activity';
import { TurnBlock } from '../../../core/state/chat-turns';
import { IconComponent } from '../../../shared/icon.component';
import { TooltipDirective } from '../../../shared/tooltip.directive';

/** Minimum time (ms) an active step label stays visible before swapping to avoid strobing on rapid tool bursts. */
export const LABEL_DWELL_MS = 350;
/** Show elapsed seconds only once active work reaches this threshold so quick turns feel snappy. */
export const ELAPSED_SHOW_AFTER_S = 3;
/** Maximum number of recent steps shown inside the capped live-preview viewport. */
const PREVIEW_MAX_ROWS = 4;

/**
 * Unified per-turn activity bar supporting both display modes from one component:
 * - Compact: constant-height 1-line live ticker -> 1-line settled summary (zero vertical shift).
 * - Live preview: same 1-line header + capped (~3-line) top-faded rolling viewport while working,
 *   collapsing smoothly the instant answer tokens begin streaming (not at turn end).
 */
@Component({
  selector: 'sy-turn-activity',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [IconComponent, TooltipDirective],
  host: {
    class: 'block min-w-0',
    '[attr.data-activity-mode]': 'effectiveMode()',
    '[attr.data-activity-active]': 'active() ? "true" : "false"',
  },
  styles: `
    .sy-activity-collapse {
      display: grid;
      grid-template-rows: 0fr;
      opacity: 0;
      transition: grid-template-rows 180ms cubic-bezier(0.2, 0.8, 0.2, 1), opacity 150ms ease-out;
    }
    .sy-activity-collapse-open {
      grid-template-rows: 1fr;
      opacity: 1;
    }
    .sy-activity-collapse > div {
      overflow: hidden;
      min-height: 0;
    }
    .sy-activity-preview-mask {
      max-height: 72px;
      overflow: hidden;
      display: flex;
      flex-direction: column;
      justify-content: flex-end;
      -webkit-mask-image: linear-gradient(to bottom, transparent 0%, rgba(0, 0, 0, 0.45) 26%, #000 62%, #000 100%);
      mask-image: linear-gradient(to bottom, transparent 0%, rgba(0, 0, 0, 0.45) 26%, #000 62%, #000 100%);
    }
    .sy-activity-shimmer {
      background: linear-gradient(
        90deg,
        var(--sy-text-secondary) 0%,
        var(--sy-text) 45%,
        var(--sy-text-secondary) 90%
      );
      background-size: 200% 100%;
      -webkit-background-clip: text;
      background-clip: text;
      color: transparent;
      animation: sy-activity-shimmer 2.2s linear infinite;
    }
    @keyframes sy-activity-shimmer {
      from {
        background-position: 100% 0;
      }
      to {
        background-position: -100% 0;
      }
    }
    @media (prefers-reduced-motion: reduce) {
      .sy-activity-collapse {
        transition: none;
      }
      .sy-activity-shimmer {
        animation: none;
        background: none;
        color: var(--sy-text-secondary);
      }
    }
  `,
  template: `
    <div
      class="group/activity min-w-0 rounded-[var(--sy-radius-lg)] transition-colors"
      [class.bg-[var(--sy-surface-1)]]="previewOpen()"
      [class.border]="previewOpen()"
      [class.border-[var(--sy-hairline)]]="previewOpen()"
      [class.px-2.5]="previewOpen()"
      [class.py-1.5]="previewOpen()"
      data-testid="turn-activity"
    >
      <!-- Constant-height 1-line header (shared by both Compact and Live Preview modes) -->
      <div class="flex items-center gap-1.5 min-w-0">
        <button
          type="button"
          class="sy-btn sy-btn-sm min-w-0 flex-1 justify-start gap-1.5 fs-12 text-[var(--sy-text-muted)] hover:text-[var(--sy-text)]"
          [class.-ml-2]="!previewOpen()"
          data-testid="turn-work-toggle"
          [attr.aria-expanded]="expanded()"
          [attr.aria-label]="toggleAriaLabel()"
          (click)="inspect.emit()"
        >
          @if (active()) {
            @if (activeStep()?.kind === 'thinking') {
              <span class="sy-thinking-brain shrink-0" data-testid="thinking-brain">
                <app-icon name="brain" [size]="15" />
              </span>
            } @else if (subtitle() === 'Waiting on sub-agents') {
              <span class="sy-spinner shrink-0" style="width: 10px; height: 10px"></span>
            } @else {
              <span class="sy-working-wrench shrink-0" data-testid="working-wrench">
                <app-icon [name]="activeStep()?.icon || 'wrench'" [size]="14" />
              </span>
            }
            <span
              class="min-w-0 truncate font-medium sy-activity-shimmer"
              data-testid="activity-active-label"
              [syTooltip]="displayedLabel()"
              [syTooltipWrap]="true"
              [syTooltipWhenTruncated]="true"
            >{{ displayedLabel() }}</span>
            @if (stepCountLabel(); as sc) {
              <span class="shrink-0 text-[var(--sy-text-muted)] tabular-nums" data-testid="activity-step-count">· {{ sc }}</span>
            }
            @if (elapsedLabel(); as el) {
              <span class="shrink-0 font-mono-ide fs-11 text-[var(--sy-text-muted)] tabular-nums" data-testid="activity-elapsed">· {{ el }}</span>
            }
          } @else {
            <app-icon name="list-todo" [size]="15" class="shrink-0" />
            <span class="shrink-0">{{ expanded() ? 'Hide work' : 'Worked' }}</span>
            @if (settledSummary(); as summary) {
              <span
                class="min-w-0 truncate text-[var(--sy-text-muted)]"
                data-testid="activity-summary"
                [syTooltip]="summary"
                [syTooltipWrap]="true"
                [syTooltipWhenTruncated]="true"
              >· {{ summary }}</span>
            }
          }
          <span class="shrink-0 transition-transform" [class.rotate-90]="expanded()">
            <app-icon name="chevron-right" [size]="13" />
          </span>
        </button>

        @if (!deduplicatePreview() && (active() || expanded())) {
          <button
            type="button"
            class="sy-icon-btn sy-icon-btn-sm shrink-0 opacity-0 group-hover/activity:opacity-100 focus-visible:opacity-100 transition-opacity"
            data-testid="activity-mode-toggle"
            [attr.aria-label]="prefs.isPreview() ? 'Switch to Compact activity display' : 'Switch to Live preview activity display'"
            [syTooltip]="prefs.isPreview() ? 'Compact mode (single line, zero jump)' : 'Live preview mode (show recent steps)'"
            (click)="prefs.toggleMode()"
          >
            <app-icon [name]="prefs.isPreview() ? 'activity' : 'list-todo'" [size]="13" />
          </button>
        }
      </div>

      <!-- Capped (~3-line) top-faded rolling viewport; mounted only while live or collapsing, never in Compact mode -->
      @if (effectiveMode() === 'preview' && previewMounted()) {
        <div
          class="sy-activity-collapse"
          [class.sy-activity-collapse-open]="previewOpen()"
          [attr.aria-hidden]="!previewOpen()"
          data-testid="activity-preview-shell"
        >
          <div>
            @if (previewRows().length) {
              <div class="sy-activity-preview-mask mt-1 pt-1 border-t border-[var(--sy-hairline)] space-y-0.5" data-testid="activity-preview">
                @for (step of previewRows(); track step.key) {
                  <div
                    class="flex items-center gap-1.5 h-[20px] leading-[20px] min-w-0 fs-11.5"
                    [class.text-[var(--sy-text-secondary)]]="step.status === 'running'"
                    [class.text-[var(--sy-text-muted)]]="step.status !== 'running'"
                    [class.italic]="step.kind === 'thinking'"
                    data-testid="activity-preview-row"
                    [attr.data-step-kind]="step.kind"
                  >
                    <app-icon [name]="step.icon" [size]="12" class="shrink-0 opacity-80" />
                    <span class="min-w-0 flex-1 truncate">{{ step.label }}</span>
                    @if (step.status === 'running') {
                      <span class="h-1.5 w-1.5 rounded-full bg-[var(--sy-blue)] sy-pulse shrink-0" aria-hidden="true"></span>
                    } @else if (step.status === 'failed') {
                      <span class="text-[var(--sy-red)] shrink-0"><app-icon name="x-circle" [size]="11" /></span>
                    } @else if (step.status === 'completed') {
                      <span class="text-[var(--sy-green)] opacity-75 shrink-0"><app-icon name="check" [size]="11" /></span>
                    }
                  </div>
                }
              </div>
            }
          </div>
        </div>
      }
    </div>
  `,
})
export class TurnActivityComponent {
  readonly prefs = inject(ChatActivityPreferenceService);
  private readonly destroyRef = inject(DestroyRef);

  readonly turn = input.required<TurnBlock>();
  /** True while this turn is actively running before final answer prose begins streaming. */
  readonly active = input(false);
  readonly subtitle = input('');
  readonly isThinking = input(false);
  /** True when the full trace for this turn is currently visible (drawer or inline). */
  readonly expanded = input(false);
  /** Automatically drops inline display to Compact (1 line) when the side Trace Drawer is open. */
  readonly deduplicatePreview = input(false);

  readonly inspect = output<void>();

  readonly effectiveMode = computed<ActivityDisplayMode>(() =>
    this.deduplicatePreview() ? 'compact' : this.prefs.mode(),
  );

  readonly steps = computed<ActivityStep[]>(() =>
    activitySteps(this.turn().work, {
      active: this.active(),
      subtitle: this.subtitle(),
      isThinking: this.isThinking(),
    }),
  );

  /** Latest active step (running step if any, else the most recent step). */
  readonly activeStep = computed<ActivityStep | null>(() => {
    const list = this.steps();
    for (let i = list.length - 1; i >= 0; i--) {
      if (list[i].status === 'running') return list[i];
    }
    return list[list.length - 1] ?? null;
  });

  /** Latest steps displayed inside the capped rolling preview viewport (oldest faded at top, newest crisp at bottom). */
  readonly previewRows = computed<ActivityStep[]>(() => {
    const list = this.steps();
    return list.slice(-PREVIEW_MAX_ROWS);
  });

  /** True while the capped live preview should be open; collapses smoothly as soon as answer starts. */
  readonly previewOpen = computed(
    () =>
      this.active() &&
      !this.turn().answerStarted &&
      this.effectiveMode() === 'preview' &&
      this.previewRows().length > 0,
  );
  /** Keeps the preview shell mounted only while open and during its 180ms collapse transition (never for settled history). */
  readonly previewMounted = signal(false);
  private collapseUnmountTimer: ReturnType<typeof setTimeout> | null = null;

  readonly stepCountLabel = computed(() => activityCountLabel(this.turn().work));
  readonly settledSummary = computed(() => summarizeTurnActivity(this.turn()));

  readonly toggleAriaLabel = computed(() => {
    if (this.active()) {
      return `Inspect active work: ${this.displayedLabel()}`;
    }
    const summary = this.settledSummary();
    return this.expanded()
      ? `Hide work details${summary ? ` (${summary})` : ''}`
      : `Show work details${summary ? ` (${summary})` : ''}`;
  });

  // --- 350ms minimum dwell throttle for the active header label ---
  readonly displayedLabel = signal('Thinking…');
  private lastLabelSwapAt = 0;
  private dwellTimer: ReturnType<typeof setTimeout> | null = null;
  private pendingLabel = '';

  // --- Elapsed active seconds (displayed once >= ELAPSED_SHOW_AFTER_S) ---
  readonly elapsedSeconds = signal(0);
  readonly elapsedLabel = computed(() => {
    const s = this.elapsedSeconds();
    if (s < ELAPSED_SHOW_AFTER_S) return '';
    if (s < 60) return `${s}s`;
    const m = Math.floor(s / 60);
    return `${m}m ${String(s % 60).padStart(2, '0')}s`;
  });

  constructor() {
    // Dwell-throttled active label updates so rapid consecutive tool calls don't strobe.
    effect(() => {
      const isActive = this.active();
      const raw = this.activeStep()?.label || this.subtitle() || 'Thinking…';
      untracked(() => {
        if (!isActive) {
          this.clearDwellTimer();
          this.displayedLabel.set(raw);
          this.lastLabelSwapAt = 0;
          return;
        }
        const now = Date.now();
        if (this.lastLabelSwapAt === 0 || now - this.lastLabelSwapAt >= LABEL_DWELL_MS) {
          this.clearDwellTimer();
          this.displayedLabel.set(raw);
          this.lastLabelSwapAt = now;
          return;
        }
        if (raw === this.displayedLabel()) {
          this.clearDwellTimer();
          return;
        }
        this.pendingLabel = raw;
        if (!this.dwellTimer) {
          const wait = Math.max(16, LABEL_DWELL_MS - (now - this.lastLabelSwapAt));
          this.dwellTimer = setTimeout(() => {
            this.dwellTimer = null;
            this.displayedLabel.set(this.pendingLabel);
            this.lastLabelSwapAt = Date.now();
          }, wait);
        }
      });
    });

    // Live elapsed timer while active; cleans up automatically when settled or destroyed.
    let tickTimer: ReturnType<typeof setInterval> | null = null;
    effect(() => {
      const isActive = this.active();
      const startedAt = this.turn().startedAt;
      untracked(() => {
        if (tickTimer) {
          clearInterval(tickTimer);
          tickTimer = null;
        }
        if (!isActive) {
          this.elapsedSeconds.set(0);
          return;
        }
        const parsed = Date.parse(startedAt);
        const origin = Number.isFinite(parsed) ? parsed : Date.now();
        const update = () => {
          const secs = Math.max(0, Math.floor((Date.now() - origin) / 1000));
          this.elapsedSeconds.set(secs);
        };
        update();
        tickTimer = setInterval(update, 1000);
      });
    });

    // Mount preview DOM only when live; unmount shortly after the 180ms collapse finishes so settled history stays lean.
    effect(() => {
      const open = this.previewOpen();
      const isPreview = this.effectiveMode() === 'preview';
      untracked(() => {
        if (this.collapseUnmountTimer) {
          clearTimeout(this.collapseUnmountTimer);
          this.collapseUnmountTimer = null;
        }
        if (open) {
          this.previewMounted.set(true);
        } else if (!isPreview) {
          this.previewMounted.set(false);
        } else if (this.previewMounted()) {
          this.collapseUnmountTimer = setTimeout(() => {
            this.collapseUnmountTimer = null;
            if (!this.previewOpen()) this.previewMounted.set(false);
          }, 220);
        }
      });
    });

    this.destroyRef.onDestroy(() => {
      this.clearDwellTimer();
      if (this.collapseUnmountTimer) clearTimeout(this.collapseUnmountTimer);
      if (tickTimer) clearInterval(tickTimer);
    });
  }

  private clearDwellTimer(): void {
    if (this.dwellTimer) {
      clearTimeout(this.dwellTimer);
      this.dwellTimer = null;
    }
  }
}
