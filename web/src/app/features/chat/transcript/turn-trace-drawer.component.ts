import {
  ChangeDetectionStrategy,
  Component,
  ElementRef,
  afterRenderEffect,
  computed,
  inject,
  input,
  output,
  signal,
  untracked,
  viewChild,
} from '@angular/core';
import { ChatActivityPreferenceService } from '../../../core/services/chat-activity-preference.service';
import { stripTerminal } from '../../../core/state/agent-text';
import { isPromotedItem, summarizeTurnActivity } from '../../../core/state/chat-activity';
import { TranscriptItem } from '../../../core/state/chat-transcript';
import { TurnBlock } from '../../../core/state/chat-turns';
import { IconComponent } from '../../../shared/icon.component';
import { MarkdownViewComponent } from '../../../shared/markdown-view.component';
import { TooltipDirective } from '../../../shared/tooltip.directive';
import { ToolCallCardComponent } from './tool-call-card.component';

/**
 * Chronological Trace Inspector Drawer for a turn's work (tool calls with full diffs &
 * outputs, thinking prose, plans, intermediate narration, and notices).
 *
 * On wide viewports it docks cleanly beside the chat transcript and supports Pin mode to
 * follow the active turn live like a flight recorder (while automatically dropping the
 * inline activity bar to 1-line Compact mode to avoid double animation). On narrow
 * viewports it renders as a dismissible slide-over panel.
 */
@Component({
  selector: 'sy-turn-trace-drawer',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [IconComponent, MarkdownViewComponent, ToolCallCardComponent, TooltipDirective],
  host: {
    class: 'flex flex-col min-h-0 bg-[var(--sy-surface-0)] border-l border-[var(--sy-hairline)]',
    '[class.w-[min(420px,42%)]]': '!overlay()',
    '[class.shrink-0]': '!overlay()',
    '[class.absolute]': 'overlay()',
    '[class.inset-y-0]': 'overlay()',
    '[class.right-0]': 'overlay()',
    '[class.z-30]': 'overlay()',
    '[class.w-[min(92vw,420px)]]': 'overlay()',
    '[class.shadow-[var(--sy-shadow-popover)]]': 'overlay()',
    '(keydown.escape)': 'onEscape($event)',
  },
  template: `
    <aside class="flex flex-col h-full min-h-0" role="complementary" aria-label="Turn work trace" data-testid="trace-drawer">
      <header class="flex items-center gap-2 px-3 py-2 shrink-0 border-b border-[var(--sy-hairline)] bg-[var(--sy-surface-1)]">
        <div class="min-w-0 flex-1">
          <div class="flex items-center gap-1.5">
            @if (active()) {
              <span class="h-1.5 w-1.5 rounded-full bg-[var(--sy-blue)] sy-pulse shrink-0" aria-hidden="true"></span>
            } @else {
              <app-icon name="list-todo" [size]="14" class="text-[var(--sy-text-muted)] shrink-0" />
            }
            <h3 class="m-0 fs-12.5 font-semibold text-[var(--sy-text)] truncate">
              {{ active() ? 'Live trace' : 'Work trace' }}
            </h3>
          </div>
          @if (summary(); as s) {
            <p class="m-0 mt-0.5 fs-11 text-[var(--sy-text-muted)] truncate" data-testid="trace-drawer-summary">{{ s }}</p>
          }
        </div>

        <!-- Quick in-drawer toggle between Live preview and Compact inline activity modes -->
        <div
          class="inline-flex items-center rounded-[var(--sy-radius-sm)] bg-[var(--sy-surface-well)] p-0.5 shrink-0"
          role="group"
          aria-label="Inline chat activity mode"
          data-testid="trace-drawer-mode-group"
        >
          <button
            type="button"
            class="rounded-[var(--sy-radius-xs,3px)] px-1.5 py-0.5 fs-10.5 font-medium cursor-pointer transition-colors sy-focusable"
            [class]="prefs.isPreview() ? 'bg-[var(--sy-surface-2)] text-[var(--sy-text)]' : 'text-[var(--sy-text-muted)] hover:text-[var(--sy-text)]'"
            [attr.aria-pressed]="prefs.isPreview()"
            data-testid="trace-mode-preview"
            syTooltip="Show capped 3-line rolling preview while working"
            (click)="prefs.setMode('preview')"
          >Preview</button>
          <button
            type="button"
            class="rounded-[var(--sy-radius-xs,3px)] px-1.5 py-0.5 fs-10.5 font-medium cursor-pointer transition-colors sy-focusable"
            [class]="prefs.isCompact() ? 'bg-[var(--sy-surface-2)] text-[var(--sy-text)]' : 'text-[var(--sy-text-muted)] hover:text-[var(--sy-text)]'"
            [attr.aria-pressed]="prefs.isCompact()"
            data-testid="trace-mode-compact"
            syTooltip="Show single-line status ticker (zero vertical shift)"
            (click)="prefs.setMode('compact')"
          >Compact</button>
        </div>

        @if (!overlay()) {
          <button
            type="button"
            class="sy-icon-btn sy-icon-btn-sm shrink-0"
            [class.bg-[var(--sy-raised)]]="prefs.tracePinned()"
            [class.text-[var(--sy-blue)]]="prefs.tracePinned()"
            data-testid="trace-drawer-pin"
            [attr.aria-pressed]="prefs.tracePinned()"
            [attr.aria-label]="prefs.tracePinned() ? 'Unpin trace drawer' : 'Pin trace drawer'"
            [syTooltip]="prefs.tracePinned() ? 'Pinned — follows active turn live' : 'Pin open to follow turns live'"
            (click)="prefs.toggleTracePinned()"
          >
            <app-icon name="bookmark" [size]="14" />
          </button>
        }

        <button
          type="button"
          class="sy-icon-btn sy-icon-btn-sm shrink-0"
          data-testid="trace-drawer-close"
          aria-label="Close trace drawer"
          syTooltip="Close (Esc)"
          (click)="close.emit()"
        >
          <app-icon name="close" [size]="14" />
        </button>
      </header>

      <div #body class="flex-1 min-h-0 overflow-y-auto overflow-x-hidden p-3 space-y-2.5" data-testid="trace-drawer-body">
        @if (!traceItems().length) {
          <p class="m-0 py-6 text-center fs-12 text-[var(--sy-text-muted)]">
            {{ active() ? (subtitle() || 'Waiting for agent activity…') : 'No work steps recorded for this turn.' }}
          </p>
        } @else {
          @for (it of traceItems(); track it.key) {
            <div class="min-w-0" [attr.data-trace-key]="it.key">
              @switch (it.type) {
                @case ('tool') {
                  <sy-tool-call-card [call]="it.call" [children]="it.children ?? []" />
                }
                @case ('thought') {
                  <div class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] px-3 py-2 fs-12">
                    <button
                      type="button"
                      class="flex w-full items-center gap-1.5 text-left text-[var(--sy-text-muted)] hover:text-[var(--sy-text)] cursor-pointer sy-focusable"
                      [attr.aria-expanded]="isThoughtOpen(it.key, it.streaming)"
                      (click)="toggleThought(it.key, it.streaming)"
                    >
                      <app-icon name="brain" [size]="14" class="shrink-0" />
                      <span class="flex-1 font-medium">{{ it.streaming ? 'Thinking…' : 'Thought' }}</span>
                      <span class="transition-transform" [class.rotate-90]="isThoughtOpen(it.key, it.streaming)">
                        <app-icon name="chevron-right" [size]="12" />
                      </span>
                    </button>
                    @if (isThoughtOpen(it.key, it.streaming)) {
                      <div class="mt-1.5 border-l-2 border-[var(--sy-hairline)] pl-2.5 fs-12 leading-relaxed text-[var(--sy-text-secondary)] whitespace-pre-wrap break-words">
                        {{ plain(it.text) }}
                      </div>
                    }
                  </div>
                }
                @case ('plan') {
                  <div class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] px-3 py-2.5">
                    <div class="mb-1.5 flex items-center gap-1.5 fs-11 font-semibold uppercase tracking-wide text-[var(--sy-text-muted)]">
                      <app-icon name="list-todo" [size]="14" />
                      Plan
                    </div>
                    <ul class="m-0 p-0 list-none space-y-1">
                      @for (p of it.items; track $index) {
                        <li class="flex items-start gap-2 fs-12">
                          <span class="mt-0.5 shrink-0">
                            @switch (p.status) {
                              @case ('completed') {
                                <span class="text-[var(--sy-green)]"><app-icon name="check-circle" [size]="14" /></span>
                              }
                              @case ('in_progress') {
                                <span class="sy-spinner text-[var(--sy-blue)] mt-0.5" style="width: 10px; height: 10px"></span>
                              }
                              @default {
                                <span class="mt-[3px] block h-2 w-2 rounded-full border border-[var(--sy-text-muted)]"></span>
                              }
                            }
                          </span>
                          <span class="min-w-0 break-words" [class.text-[var(--sy-text-muted)]]="p.status === 'completed'" [class.line-through]="p.status === 'completed'">
                            {{ p.text }}
                          </span>
                        </li>
                      }
                    </ul>
                  </div>
                }
                @case ('assistant') {
                  <div class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] px-3 py-2 fs-12.5 leading-relaxed text-[var(--sy-text-secondary)]">
                    <app-markdown-view [content]="it.text" [streaming]="!!it.streaming" />
                  </div>
                }
                @case ('notice') {
                  <div class="flex min-w-0 items-start gap-1.5 px-1 fs-11.5 text-[var(--sy-text-muted)]" role="note">
                    <app-icon name="info" [size]="14" class="mt-[2px] shrink-0" />
                    <span class="min-w-0 break-words">{{ it.text }}</span>
                  </div>
                }
              }
            </div>
          }
        }
        @if (active() && !hasRunningItem()) {
          <div class="flex items-center gap-1.5 px-1 pt-1 fs-11.5 text-[var(--sy-text-muted)]">
            <span class="h-1.5 w-1.5 rounded-full bg-[var(--sy-blue)] sy-pulse shrink-0"></span>
            <span class="truncate">{{ isThinking() ? 'Thinking…' : (subtitle() || 'Working…') }}</span>
          </div>
        }
      </div>
    </aside>
  `,
})
export class TurnTraceDrawerComponent {
  readonly prefs = inject(ChatActivityPreferenceService);

  readonly turn = input.required<TurnBlock>();
  readonly active = input(false);
  readonly subtitle = input('');
  readonly isThinking = input(false);
  readonly overlay = input(false);

  readonly close = output<void>();

  private readonly bodyRef = viewChild<ElementRef<HTMLElement>>('body');
  private readonly thoughtOverrides = signal<Map<string, boolean>>(new Map());

  readonly traceItems = computed<TranscriptItem[]>(() =>
    this.turn().work.filter((i) => !isPromotedItem(i)),
  );
  readonly summary = computed(() => summarizeTurnActivity(this.turn()));
  readonly hasRunningItem = computed(() =>
    this.traceItems().some(
      (i) =>
        (i.type === 'tool' && (i.call.status === 'running' || i.call.status === 'pending')) ||
        (i.type === 'thought' && i.streaming),
    ),
  );

  constructor() {
    afterRenderEffect(() => {
      const isActive = this.active();
      this.traceItems();
      if (!isActive) return;
      untracked(() => {
        const el = this.bodyRef()?.nativeElement;
        if (el) el.scrollTop = el.scrollHeight;
      });
    });
  }

  isThoughtOpen(key: string, streaming: boolean): boolean {
    const override = this.thoughtOverrides().get(key);
    return override !== undefined ? override : streaming;
  }

  toggleThought(key: string, streaming: boolean): void {
    const cur = this.isThoughtOpen(key, streaming);
    this.thoughtOverrides.update((m) => new Map(m).set(key, !cur));
  }

  plain(text: string): string {
    return stripTerminal(text);
  }

  onEscape(ev: Event): void {
    ev.stopPropagation();
    this.close.emit();
  }
}
