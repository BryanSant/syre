import { ChangeDetectionStrategy, Component, computed, input, linkedSignal, output } from '@angular/core';
import { AGENT_MARKS } from '../../shared/agent-marks';
import { DisplayIdPipe } from '../../shared/display-id.pipe';
import { IconComponent } from '../../shared/icon.component';
import { ModalDialogComponent } from '../../shared/modal-dialog.component';
import { agentDisplayName, osMarkIcon } from '../../shared/spinner-logic';
import {
  SCOREBOARD_CATEGORIES,
  ScoreboardCategory,
  ScoreboardItem,
  StoryGroup,
  formatRelativeAge,
} from './queue-logic';

/**
 * 24-hour sliding-window Scoreboard modal opened from a Queue project/machine
 * category badge. Lists every session in each state with details and relative timestamps.
 */
@Component({
  selector: 'sy-scoreboard-dialog',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ModalDialogComponent, IconComponent, DisplayIdPipe],
  template: `
    <app-modal-dialog
      labelledBy="sy-scoreboard-title"
      panelClass="w-[min(640px,94vw)] max-h-[82vh] flex flex-col overflow-hidden"
      (close)="close.emit()"
    >
      <header data-dialog-header class="flex items-center justify-between gap-3 px-4 py-3 border-b border-[var(--sy-hairline)] shrink-0">
        <div class="flex items-center gap-2 min-w-0">
          <h2 id="sy-scoreboard-title" class="m-0 fs-14 font-semibold text-[var(--sy-text)] truncate">
            {{ group().name }} · Scoreboard
          </h2>
          <span class="sy-sb-window shrink-0" data-testid="scoreboard-window">Last 24 hours</span>
        </div>
        <button
          type="button"
          class="sy-focusable sy-icon-btn sy-icon-btn-sm shrink-0"
          aria-label="Close scoreboard"
          data-testid="scoreboard-close"
          (click)="close.emit()"
        >
          <app-icon name="x" [size]="14" />
        </button>
      </header>

      <div class="px-4 pt-3 pb-2 border-b border-[var(--sy-hairline)] shrink-0" role="tablist" aria-label="Scoreboard categories" data-testid="scoreboard-tabs">
        <div class="grid grid-cols-5 gap-1.5">
          @for (cat of categories; track cat.id) {
            @let count = countFor(cat.id);
            <button
              type="button"
              role="tab"
              class="sy-focusable sy-sb-tab"
              [class]="'sy-focusable sy-sb-tab sy-sb-cat-' + cat.id"
              [class.sy-sb-tab-active]="activeCategory() === cat.id"
              [class.sy-sb-tab-zero]="count === 0"
              [attr.aria-selected]="activeCategory() === cat.id"
              [attr.data-scoreboard-tab]="cat.id"
              (click)="activeCategory.set(cat.id)"
            >
              <span class="truncate">{{ cat.label }}</span>
              <span class="sy-sb-tab-count font-mono-ide">{{ formatCount(count) }}</span>
            </button>
          }
        </div>
      </div>

      <div class="flex-1 min-h-0 overflow-y-auto px-4 py-3" role="tabpanel" data-testid="scoreboard-list">
        @if (items().length === 0) {
          <p class="m-0 py-8 text-center fs-12.5 text-[var(--sy-text-muted)]" data-testid="scoreboard-empty">
            No {{ activeLabel().toLowerCase() }} items in the last 24 hours.
          </p>
        } @else {
          <ul class="m-0 p-0 list-none flex flex-col gap-1.5">
            @for (it of items(); track it.key) {
              <li>
                <button
                  type="button"
                  class="sy-focusable sy-sb-row"
                  [disabled]="!it.item"
                  [attr.data-scoreboard-item]="it.id"
                  (click)="onSelect(it)"
                >
                  <span class="sy-sb-dot" [class]="'sy-sb-dot sy-sb-dot-' + it.category" aria-hidden="true"></span>
                  <span class="flex-1 min-w-0 flex flex-col gap-0.5">
                    <span class="flex items-baseline justify-between gap-2 min-w-0">
                      <span class="fs-13 font-medium text-[var(--sy-text)] truncate" [class.italic]="it.untitled">{{ it.title }}</span>
                      <span class="fs-11 text-[var(--sy-text-muted)] shrink-0 font-mono-ide" data-testid="scoreboard-age">
                        {{ relativeAge(it.atMs) }}
                      </span>
                    </span>
                    <span class="flex items-center gap-1.5 fs-11 text-[var(--sy-text-muted)] min-w-0 truncate">
                      @if (osIcon(it); as os) {
                        <app-icon [name]="os" [size]="12" class="shrink-0 opacity-80" />
                      }
                      @if (agentLabel(it); as ag) {
                        <span>{{ ag }}</span>
                      }
                      @if (it.machine) {
                        <span>· {{ it.machine }}</span>
                      }
                      @if (it.sid) {
                        <span class="font-mono-ide">· {{ it.sid | displayId }}</span>
                      }
                    </span>
                    @if (it.detail) {
                      <span class="fs-11.5 text-[var(--sy-text-secondary)] sy-sb-detail">{{ it.detail }}</span>
                    }
                  </span>
                </button>
              </li>
            }
          </ul>
        }
      </div>
    </app-modal-dialog>
  `,
  styles: `
    .sy-sb-window {
      padding: 2px 7px;
      border-radius: 999px;
      background: var(--sy-raised);
      color: var(--sy-text-muted);
      font-size: calc(var(--sy-fs) * 10.5);
      font-weight: 500;
    }
    .sy-sb-tab {
      display: inline-flex;
      align-items: center;
      justify-content: center;
      gap: 5px;
      min-width: 0;
      padding: 6px 6px;
      border: 1px solid var(--sy-hairline);
      border-radius: var(--sy-radius-md);
      background: transparent;
      color: var(--sy-text-secondary);
      font-size: calc(var(--sy-fs) * 11);
      font-weight: 500;
      white-space: nowrap;
      cursor: pointer;
      transition: background 120ms ease, border-color 120ms ease, color 120ms ease;
    }
    .sy-sb-tab:hover {
      background: var(--sy-raised);
      color: var(--sy-text);
    }
    .sy-sb-tab-zero:not(.sy-sb-tab-active) {
      opacity: 0.6;
    }
    .sy-sb-tab-count {
      font-size: calc(var(--sy-fs) * 10);
      opacity: 0.85;
    }
    .sy-sb-tab-active.sy-sb-cat-needsYou {
      background: var(--sy-amber-soft);
      border-color: var(--sy-amber);
      color: var(--sy-amber);
    }
    .sy-sb-tab-active.sy-sb-cat-active {
      background: var(--sy-blue-soft);
      border-color: var(--sy-blue);
      color: var(--sy-blue);
    }
    .sy-sb-tab-active.sy-sb-cat-queued {
      background: var(--sy-raised-strong);
      border-color: var(--sy-text-muted);
      color: var(--sy-text);
    }
    .sy-sb-tab-active.sy-sb-cat-idle {
      background: var(--sy-raised-strong);
      border-color: var(--sy-text-secondary);
      color: var(--sy-text);
    }
    .sy-sb-tab-active.sy-sb-cat-done {
      background: var(--sy-green-soft);
      border-color: var(--sy-green);
      color: var(--sy-green);
    }
    .sy-sb-row {
      width: 100%;
      display: flex;
      align-items: flex-start;
      gap: 10px;
      padding: 9px 10px;
      border: 1px solid transparent;
      border-radius: var(--sy-radius-md);
      background: rgba(255, 255, 255, 0.025);
      text-align: left;
      cursor: pointer;
    }
    :host-context([data-theme='light']) .sy-sb-row {
      background: rgba(0, 0, 0, 0.025);
    }
    .sy-sb-row:hover:not(:disabled) {
      background: var(--sy-raised);
      border-color: var(--sy-hairline);
    }
    .sy-sb-row:disabled {
      cursor: default;
      opacity: 0.75;
    }
    .sy-sb-dot {
      width: 8px;
      height: 8px;
      margin-top: 5px;
      border-radius: 999px;
      flex: none;
    }
    .sy-sb-dot-needsYou {
      background: var(--sy-amber);
    }
    .sy-sb-dot-active {
      background: var(--sy-blue);
    }
    .sy-sb-dot-queued {
      background: var(--sy-text-muted);
    }
    .sy-sb-dot-idle {
      border: 1.5px solid var(--sy-text-secondary);
      background: transparent;
    }
    .sy-sb-dot-done {
      background: var(--sy-green);
    }
    .sy-sb-detail {
      display: -webkit-box;
      -webkit-line-clamp: 2;
      -webkit-box-orient: vertical;
      overflow: hidden;
      line-height: 1.35;
    }
  `,
})
export class ScoreboardDialogComponent {
  readonly group = input.required<StoryGroup>();
  readonly initialCategory = input<ScoreboardCategory>('done');
  readonly now = input.required<number>();
  readonly close = output<void>();
  readonly selectItem = output<ScoreboardItem>();

  readonly categories = SCOREBOARD_CATEGORIES;
  readonly activeCategory = linkedSignal<ScoreboardCategory>(() => this.initialCategory());

  readonly items = computed<ScoreboardItem[]>(() => this.group().scoreboard[this.activeCategory()] ?? []);
  readonly activeLabel = computed(() => this.categories.find((c) => c.id === this.activeCategory())?.label ?? '');

  countFor(cat: ScoreboardCategory): number {
    return this.group().counts[cat] ?? 0;
  }

  formatCount(n: number): string {
    return n.toLocaleString('en-US');
  }

  relativeAge(atMs: number): string {
    return formatRelativeAge(atMs, this.now());
  }

  osIcon(it: ScoreboardItem): string {
    return osMarkIcon(it.os);
  }

  agentLabel(it: ScoreboardItem): string {
    if (!it.agent) return '';
    return AGENT_MARKS[it.agent] ? agentDisplayName(it.agent) : it.agent;
  }

  onSelect(it: ScoreboardItem): void {
    if (!it.item) return;
    this.selectItem.emit(it);
  }
}
