import { ChangeDetectionStrategy, Component, computed, effect, inject, signal, untracked } from '@angular/core';
import { Router } from '@angular/router';
import { WorkItem, isManagedChatItem } from '../../core/state/work-logic';
import { WorkStore } from '../../core/state/work.store';
import { DecisionsStore } from '../../core/state/decisions.store';
import { SessionChatComponent } from '../../features/chat/session-chat.component';
import { AdoptButtonComponent } from '../../features/control/adopt-button.component';
import { SessionControlsComponent } from '../../features/control/session-controls.component';
import { XtermPaneComponent } from '../../features/terminal/xterm-pane.component';
import { ObservedTranscriptComponent } from '../work/observed-transcript.component';
import { IconComponent } from '../../shared/icon.component';
import { PopoverComponent, PopoverTriggerDirective } from '../../shared/popover.component';
import { TooltipDirective } from '../../shared/tooltip.directive';
import { ControlLabelComponent } from '../control-label.component';
import { ViewUiStore } from '../view-ui.store';
import { TakeControlService } from '../take-control.service';
import { ItemSpinnerComponent } from '../item-spinner.component';
import { phoneSignal } from '../media';
import { OBSERVE_LAYOUTS, OBSERVE_SOFT_CAP, ObserveStore, pageCount, pageOf, tilesPerPage } from './observe.store';
import { DisplayIdPipe } from '../../shared/display-id.pipe';

interface Tile {
  item: WorkItem;
  pinned: boolean;
}

/** Suggestions to fill an empty Observe view: what needs watching first (asking, stale), then pipeline work. */
export function suggestTiles(items: readonly WorkItem[], pinned: readonly string[], n: number): string[] {
  if (n <= 0) return [];
  const rank = (i: WorkItem) => (i.control === 'ASKING' ? 0 : i.control === 'STALE' ? 1 : i.column === 'running' ? 2 : 3);
  return items
    .filter((i) => i.live && !i.observed && !pinned.includes(i.id) && i.column !== 'queued')
    .sort((a, b) => rank(a) - rank(b))
    .slice(0, n)
    .map((i) => i.id);
}

/**
 * 4 Observe: live sessions watched on purpose. Pinned tiles in the user's order (they never
 * move on their own) plus suggestions to fill an empty view; up to 9 per page, paged
 * sideways; only the tiles on screen stream. Every tile is interactive: chat tiles have
 * a reply box, terminal tiles are typeable after Take control.
 */
@Component({
  selector: 'sy-observe-view',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [DisplayIdPipe, ItemSpinnerComponent, 
    IconComponent,
    TooltipDirective,
    PopoverComponent,
    PopoverTriggerDirective,
    ControlLabelComponent,
    SessionControlsComponent,
    AdoptButtonComponent,
    SessionChatComponent,
    ObservedTranscriptComponent,
    XtermPaneComponent,
  ],
  host: { class: 'flex flex-col h-full min-h-0' },
  styles: `
    .sy-tile-you {
      box-shadow: inset 0 0 0 2px #2f6fd6;
    }
  `,
  template: `
    <div class="flex flex-wrap items-center gap-2 px-4 pt-3 pb-2 fs-12.5 shrink-0">
      <span class="text-[var(--sy-text-secondary)]" id="sy-observe-layout-label">Layout</span>
      <div class="inline-flex gap-1" role="group" aria-labelledby="sy-observe-layout-label">
        @for (l of layouts; track l.id) {
          <button type="button" class="sy-btn sy-btn-sm sy-btn-soft" [attr.aria-pressed]="observe.layout() === l.id" [attr.data-layout]="l.id" (click)="observe.setLayout(l.id)">{{ l.label }}</button>
        }
      </div>
      <sy-popover label="Add a tile" placement="bottom-start" panelClass="w-[320px] max-h-[360px] overflow-y-auto">
        <button type="button" syPopoverTrigger class="sy-btn sy-btn-sm" data-testid="observe-add">
          <app-icon name="plus" [size]="12" />
          Add tile
        </button>
        @if (addable().length === 0) {
          <p class="px-3 py-2 fs-12 text-[var(--sy-text-muted)]">Every session is already on Observe.</p>
        }
        @for (it of addable(); track it.id) {
          <button type="button" role="menuitem" class="sy-menu-item items-center" (click)="observe.pin(it.id)">
            <app-icon [name]="it.sessionKind === 'terminal' ? 'shell' : it.agent" [size]="13" />
            <span class="flex-1 min-w-0">
              <span class="sy-menu-label block truncate">{{ it.title }}</span>
              <span class="sy-menu-desc block truncate">{{ it.sid | displayId }} · {{ it.machine }} · {{ it.status }}</span>
            </span>
          </button>
        }
      </sy-popover>
      <span class="text-[var(--sy-text-muted)] hidden xl:inline">fill: pinned + suggested (asking, not reporting, running)</span>
      <span class="ml-auto text-[var(--sy-text-muted)]" data-testid="observe-summary">
        {{ perPage() }} per page · pinned {{ observe.pinned().length }}@if (observe.overSoftCap()) {<span class="text-[var(--sy-amber)]"> (over {{ softCap }}: hard to watch)</span>} · only visible tiles stream
      </span>
      <button type="button" class="sy-icon-btn sy-icon-btn-sm" aria-label="Previous page" [disabled]="observe.page() === 0" (click)="go(-1)">
        <span class="inline-flex rotate-180"><app-icon name="chevron-right" [size]="13" /></span>
      </button>
      <span class="font-mono-ide fs-11.5 text-[var(--sy-text-secondary)]" aria-live="polite" data-testid="observe-page">page {{ observe.page() + 1 }} / {{ pages() }}</span>
      <button type="button" class="sy-icon-btn sy-icon-btn-sm" aria-label="Next page" [disabled]="observe.page() >= pages() - 1" (click)="go(1)">
        <app-icon name="chevron-right" [size]="13" />
      </button>
    </div>

    @if (tiles().length === 0) {
      <div class="flex-1 flex flex-col items-center justify-center gap-3 text-center px-6" data-testid="observe-empty">
        <p class="max-w-md fs-13 text-[var(--sy-text-secondary)]">
          Nothing to observe yet. Pin sessions from Work or Plan (or Add tile) to watch them side by side; tiles stay where you put them.
        </p>
      </div>
    } @else {
      <!-- On a phone the tiles stack in one column, each tall enough to watch, and scroll. -->
      <main class="flex-1 min-h-0 grid gap-3 px-4 pb-4 max-md:overflow-y-auto" [style.grid-template-columns]="'repeat(' + gridCols() + ', minmax(0, 1fr))'" [style.grid-template-rows]="phone() ? null : 'repeat(' + rows() + ', minmax(0, 1fr))'" [style.grid-auto-rows]="phone() ? 'minmax(24rem, 1fr)' : null" aria-label="Observe" data-testid="observe-grid">
        @for (t of visible(); track t.item.id; let i = $index) {
          <section
            class="flex flex-col min-h-0 min-w-0 rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-1)] overflow-hidden"
            [class.ring-1]="t.item.control === 'ASKING' || t.item.stale"
            [class.ring-[var(--sy-amber)]/50]="t.item.control === 'ASKING' || t.item.stale"
            [class.sy-tile-you]="takeControl.has(t.item.id)"
            [attr.aria-label]="t.item.sid + ' ' + t.item.title"
            [attr.data-tile]="t.item.sid"
          >
            <header class="flex items-center gap-2 px-3 h-9 max-md:h-auto max-md:flex-wrap max-md:gap-y-0 shrink-0 border-b border-[var(--sy-hairline)] fs-12.5">
              <sy-item-spinner [item]="t.item" [size]="22" [wordless]="true" class="shrink-0" />
              <sy-control-label [label]="t.item.control" />
              <span class="font-mono-ide fs-11 max-md:order-11 text-[var(--sy-text-muted)]">{{ t.item.sid | displayId }}</span>
              <span class="truncate min-w-0 max-md:order-11">{{ t.item.sessionKind === 'terminal' ? 'terminal' : t.item.agent }} · {{ t.item.machine }}</span>
              <span class="flex-1"></span>
              <!-- On a phone: the actions on the first line, the details on a second. -->
              <span class="hidden max-md:block basis-full h-0 order-10" aria-hidden="true"></span>
              @if (decisions.entryFor(t.item.id); as e) {
                <button type="button" class="sy-chip sy-chip-amber !h-[max(1.5rem,var(--sy-hit))] shrink-0" [attr.data-testid]="'tile-decision-' + t.item.sid" (click)="decisions.open(e.key)">
                  <app-icon name="bell" [size]="11" />
                  Decision
                </button>
              }
              @if (t.item.stale) {
                <span class="text-[var(--sy-amber)] fs-11.5 shrink-0 max-md:order-11">not reporting</span>
              } @else if (t.item.observed) {
                <span class="fs-11.5 text-[var(--sy-text-muted)] shrink-0 max-md:order-11" [syTooltip]="t.item.observedClient ? 'Started in ' + t.item.observedClient : 'Started outside Syre'">observed{{ t.item.observedClient ? ' · ' + t.item.observedClient : '' }}</span>
              } @else if (!t.pinned) {
                <span class="fs-11.5 text-[var(--sy-text-muted)] shrink-0 max-md:order-11">suggested</span>
              }
              @if (t.pinned) {
                <button type="button" class="sy-icon-btn sy-icon-btn-sm" [attr.aria-label]="'Move ' + t.item.sid + ' earlier'" [disabled]="pinIndex(t.item.id) === 0" (click)="observe.move(t.item.id, -1)">
                  <span class="inline-flex rotate-180"><app-icon name="chevron-right" [size]="11" /></span>
                </button>
                <button type="button" class="sy-icon-btn sy-icon-btn-sm" [attr.aria-label]="'Move ' + t.item.sid + ' later'" [disabled]="pinIndex(t.item.id) === observe.pinned().length - 1" (click)="observe.move(t.item.id, 1)">
                  <app-icon name="chevron-right" [size]="11" />
                </button>
              } @else {
                <button type="button" class="sy-btn sy-btn-sm !h-[max(1.5rem,var(--sy-hit))]" [attr.data-testid]="'pin-' + t.item.sid" (click)="observe.pin(t.item.id)">Pin</button>
              }
              <button type="button" class="sy-icon-btn sy-icon-btn-sm" [attr.aria-label]="'Open ' + t.item.sid + ' in Work'" syTooltip="Open in Work" (click)="open(t.item)">
                <app-icon name="orchestrator" [size]="12" />
              </button>
              <button type="button" class="sy-icon-btn sy-icon-btn-sm" [attr.aria-label]="'Remove ' + t.item.sid + ' from Observe'" [attr.data-testid]="'remove-' + t.item.sid" (click)="remove(t)">
                <app-icon name="close" [size]="11" />
              </button>
            </header>
            <div class="flex-1 min-h-0">
              @if (t.item.kind === 'chat') {
                <sy-session-chat
                  class="h-full"
                  [chatId]="t.item.id"
                  [compact]="true"
                  [readOnly]="isManagedChat(t.item) && !takeControl.has(t.item.id)"
                  (takeControl)="takeControl.set(t.item.id, true, 'chat')"
                />
              } @else if (t.item.observed && t.item.sessionKind !== 'terminal') {
                <sy-observed-transcript class="block h-full" [taskId]="t.item.id" [agent]="t.item.agent" />
              } @else {
                @defer (on immediate) {
                  <app-xterm-pane class="block h-full" [taskId]="t.item.id" [visible]="true" [bare]="true" />
                } @placeholder {
                  <div class="h-full flex items-center justify-center fs-12 text-[var(--sy-text-muted)]" role="status">Loading terminal…</div>
                }
              }
            </div>
            <footer class="flex flex-wrap items-center gap-1 px-2.5 py-1.5 shrink-0 border-t border-[var(--sy-hairline)]">
              @if (!t.item.observed) {
                <sy-session-controls [kind]="t.item.kind" [sessionId]="t.item.id" [status]="t.item.status" [showHold]="t.item.live" [compact]="compactControls()" />
              } @else if (t.item.sessionKind !== 'terminal') {
                <sy-adopt-button [taskId]="t.item.id" [agent]="t.item.agent" [status]="t.item.status" [compact]="compactControls()" />
              }
              @if ((t.item.kind === 'task' && t.item.live && !t.item.observed) || isManagedChat(t.item)) {
                <button type="button" class="sy-btn sy-btn-sm" [attr.aria-pressed]="takeControl.has(t.item.id)" [attr.data-testid]="'take-control-' + t.item.sid" (click)="takeControl.toggle(t.item.id, t.item.kind)">
                  <app-icon [name]="takeControl.has(t.item.id) ? 'unlock' : 'hand'" [size]="11" />
                  {{ takeControl.has(t.item.id) ? 'Hand back' : 'Take control' }}
                </button>
              }
              <span class="flex-1"></span>
              <span class="truncate max-w-[50%] fs-11 text-[var(--sy-text-muted)]">{{ t.item.now }}</span>
            </footer>
          </section>
        }
      </main>
    }
  `,
})
export class ObserveViewComponent {
  readonly observe = inject(ObserveStore);
  readonly takeControl = inject(TakeControlService);
  readonly decisions = inject(DecisionsStore);
  private readonly work = inject(WorkStore);
  private readonly ui = inject(ViewUiStore);
  private readonly router = inject(Router);
  readonly layouts = OBSERVE_LAYOUTS;
  readonly softCap = OBSERVE_SOFT_CAP;

  /** Suggestions are picked once when Observe opens, so tiles never rearrange on their own. */
  private readonly suggested = signal<string[] | null>(null);

  readonly perPage = computed(() => tilesPerPage(this.observe.layout()));
  readonly cols = computed(() => OBSERVE_LAYOUTS.find((l) => l.id === this.observe.layout())!.cols);
  readonly rows = computed(() => OBSERVE_LAYOUTS.find((l) => l.id === this.observe.layout())!.rows);
  readonly phone = phoneSignal();
  readonly gridCols = computed(() => (this.phone() ? 1 : this.cols()));
  /** Icon-only controls when tiles are narrow. */
  readonly compactControls = computed(() => this.gridCols() >= 3);

  readonly tiles = computed<Tile[]>(() => {
    const byId = this.work.byId();
    const pinned = this.observe.pinned();
    const out: Tile[] = pinned.filter((id) => byId[id]).map((id) => ({ item: byId[id], pinned: true }));
    for (const id of this.suggested() ?? []) {
      if (byId[id] && !pinned.includes(id)) out.push({ item: byId[id], pinned: false });
    }
    return out;
  });
  readonly pages = computed(() => pageCount(this.tiles().length, this.observe.layout()));
  readonly visible = computed(() => pageOf(this.tiles(), this.observe.layout(), this.observe.page()));
  readonly addable = computed(() => {
    const on = new Set(this.tiles().map((t) => t.item.id));
    return this.work.items().filter((i) => !on.has(i.id) && (i.live || i.column === 'review')).slice(0, 40);
  });

  constructor() {
    // Pick suggestions once the work list has loaded.
    effect(() => {
      if (!this.ui.fleetLoaded() || this.suggested() !== null) return;
      const items = this.work.items();
      untracked(() => {
        const pinned = this.observe.pinned();
        this.suggested.set(suggestTiles(items, pinned, this.perPage() - pinned.length));
      });
    });
    // Forget pins whose session is gone; keep the page in range.
    effect(() => {
      if (!this.ui.fleetLoaded()) return;
      const byId = this.work.byId();
      if (Object.keys(byId).length === 0) return;
      untracked(() => this.observe.prune((id) => !!byId[id]));
    });
    effect(() => {
      const n = this.pages();
      untracked(() => {
        if (this.observe.page() > n - 1) this.observe.page.set(n - 1);
      });
    });
  }

  pinIndex(id: string): number {
    return this.observe.pinned().indexOf(id);
  }

  isManagedChat(it: WorkItem): boolean {
    return isManagedChatItem(it);
  }

  go(delta: number): void {
    this.observe.page.set(Math.min(this.pages() - 1, Math.max(0, this.observe.page() + delta)));
  }

  remove(t: Tile): void {
    if (t.pinned) this.observe.unpin(t.item.id);
    else this.suggested.update((l) => (l ?? []).filter((id) => id !== t.item.id));
  }

  open(it: WorkItem): void {
    void this.router.navigate(['/work', it.sid]);
  }

}
