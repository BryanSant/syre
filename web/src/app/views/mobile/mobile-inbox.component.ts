import { ChangeDetectionStrategy, Component, DestroyRef, computed, inject, signal } from '@angular/core';
import { RouterLink } from '@angular/router';
import { ControlStore } from '../../core/state/control.store';
import { DecisionsStore } from '../../core/state/decisions.store';
import { WorkItem } from '../../core/state/work-logic';
import { WorkStore } from '../../core/state/work.store';
import { PausedBannerComponent } from '../../features/control/pause-everything.component';
import { ActionsTimelineComponent } from '../../features/control/actions-timeline.component';
import { IconComponent } from '../../shared/icon.component';
import { ItemSpinnerComponent } from '../item-spinner.component';
import { ViewUiStore } from '../view-ui.store';
import { inboxContext } from '../session-entry';
import { MobilePauseComponent } from './mobile-pause.component';
import { DecisionGroupComponent } from '../../features/decisions/decision-group.component';
import { DecisionItemComponent } from '../../features/decisions/decision-item.component';

/**
 * The phone default: watch and answer. Pending decisions, a glance at the queue
 * and reviews, the orchestrator one tap away, and the quiet emergency brake at the bottom.
 * No board, wall or placement editing on a phone.
 */
@Component({
  selector: 'sy-mobile-inbox',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [RouterLink, IconComponent, ItemSpinnerComponent, MobilePauseComponent, PausedBannerComponent, ActionsTimelineComponent, DecisionGroupComponent, DecisionItemComponent],
  host: { class: 'flex flex-col h-full min-h-0 overflow-y-auto' },
  template: `
    <header class="flex items-center justify-between px-4 pt-4 pb-2.5 shrink-0">
      <h1 class="m-0 fs-16 font-semibold tracking-tight">syre</h1>
      <span class="font-mono-ide fs-11" data-testid="mobile-fleet-state" [class.text-[var(--sy-violet)]]="control.paused()" [class.text-[var(--sy-text-muted)]]="!control.paused()">
        {{ control.paused() ? 'FLEET: PAUSED' : ui.firstRun() ? 'FLEET: no machines' : 'FLEET: RUNNING' }}
      </span>
    </header>
    <sy-paused-banner />

    <div class="mx-4 mt-1 rounded-[var(--sy-radius-md)] px-3 py-2.5 fs-14" [class.bg-[var(--sy-amber-soft)]]="store.count() > 0" [class.bg-[var(--sy-surface-1)]]="store.count() === 0" role="status" data-testid="mobile-banner">
      @if (store.count() > 0) {
        <b>▲ {{ store.count() }} decision{{ store.count() === 1 ? '' : 's' }}</b>
      } @else {
        <span class="text-[var(--sy-text-secondary)]">No pending decisions</span>
      }
      · {{ work.counts().working }} working
    </div>

    <main class="flex-1 px-4 pb-2">
      @if (ui.firstRun()) {
        <div class="mt-4 rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-1)] p-4 fs-13.5 leading-relaxed text-[var(--sy-text-secondary)]">
          Syre runs coding agents on your own machines. Add a machine to get started; pending decisions land here.
          <button type="button" class="sy-btn sy-btn-primary w-full h-[44px] mt-3" (click)="ui.openMachines('add')">Add a machine</button>
        </div>
      }

      <h2 class="mt-4 mb-1 fs-12 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]" id="sy-inbox-decisions">Decisions</h2>
      <ul class="m-0 p-0 list-none space-y-1.5" aria-labelledby="sy-inbox-decisions" data-testid="mobile-decisions">
        @for (item of store.groupedEntries(); track item.key) {
          <li>
            @if (item.kind === 'group') {
              <sy-decision-group [group]="item" />
            } @else {
              <sy-decision-item [entry]="item.entry" />
            }
          </li>
        } @empty {
          <li class="py-3 fs-13 text-[var(--sy-text-muted)]">When an agent needs a decision, it shows up here.</li>
        }
      </ul>

      <div class="grid grid-cols-2 gap-2 mt-5" role="group" aria-label="More">
        <button type="button" class="sy-btn sy-btn-soft h-[44px]" [attr.aria-expanded]="open() === 'working'" data-testid="mobile-working" (click)="toggle('working')">Working {{ work.counts().working }}</button>
        <button type="button" class="sy-btn sy-btn-soft h-[44px]" [attr.aria-expanded]="open() === 'review'" (click)="toggle('review')">Review {{ work.counts().review }}</button>
        <a class="sy-btn sy-btn-soft h-[44px] no-underline" routerLink="/inbox/ship" data-testid="mobile-ship-link">Ship</a>
        <a class="sy-btn sy-btn-soft h-[44px] no-underline" routerLink="/inbox/fleet" data-testid="mobile-fleet-link">Fleet</a>
        <button type="button" class="sy-btn sy-btn-soft h-[44px] col-span-2" [attr.aria-expanded]="open() === 'actions'" (click)="toggle('actions')">Actions</button>
      </div>

      @if (open() === 'working' || open() === 'review') {
        <ul class="m-0 mt-3 p-0 list-none" [attr.aria-label]="open() === 'working' ? 'Working' : 'Review'">
          @for (it of openList(); track it.id) {
            <li>
              <a class="sy-inbox-row no-underline text-inherit" [routerLink]="['/inbox', it.sid]" [attr.data-work-item]="it.sid">
                <sy-item-spinner [item]="it" [size]="28" [wordless]="true" />
                <span class="flex-1 min-w-0">
                  <span class="block truncate">{{ it.title }}</span>
                  <span class="block truncate fs-12.5 text-[var(--sy-text-secondary)]">{{ work.spinnerById()[it.id]?.word }} · {{ it.agent }} · {{ it.machine }} · {{ it.now }}</span>
                </span>
                <app-icon name="chevron-right" [size]="14" />
              </a>
            </li>
          } @empty {
            <li class="py-3 fs-13 text-[var(--sy-text-muted)]">Nothing here.</li>
          }
        </ul>
      } @else if (open() === 'actions') {
        <div class="mt-3"><sy-actions-timeline [limit]="12" /></div>
      }
    </main>

    <div class="px-4 pt-3 pb-2 shrink-0 flex gap-2">
      @if (!ui.firstRun()) {
        <button type="button" class="sy-btn sy-btn-soft h-[44px] shrink-0" data-testid="mobile-new-session" (click)="newSession()">
          <app-icon name="plus" [size]="14" />New session
        </button>
      }
      <a class="sy-btn sy-btn-soft flex-1 min-w-0 h-[44px] no-underline" routerLink="/work" data-testid="mobile-orchestrator">Tell the orchestrator…</a>
    </div>
    <div class="px-4 pb-4 shrink-0 text-center">
      @if (!ui.firstRun()) {
        <sy-mobile-pause />
      }
    </div>
  `,
  styles: `
    .sy-inbox-row {
      display: flex;
      align-items: center;
      gap: 12px;
      width: 100%;
      min-height: 56px;
      padding: 10px 0;
      border: 0;
      border-bottom: 1px solid var(--sy-hairline);
      background: transparent;
      color: var(--sy-text);
      font: inherit;
      font-size: calc(var(--sy-fs) * 14);
      text-align: left;
      cursor: pointer;
    }
    .sy-inbox-row:focus-visible {
      outline: none;
      background-color: var(--sy-focus-bg);
      border-radius: var(--sy-radius-sm);
    }
    .sy-ptag {
      flex-shrink: 0;
      padding: 2px 7px;
      border-radius: 5px;
      font-family: 'JetBrains Mono', ui-monospace, monospace;
      font-size: calc(var(--sy-fs) * 11);
    }
  `,
})
export class MobileInboxComponent {
  readonly store = inject(DecisionsStore);
  readonly work = inject(WorkStore);
  readonly control = inject(ControlStore);
  readonly ui = inject(ViewUiStore);

  readonly open = signal<'working' | 'review' | 'actions' | ''>('');
  readonly openList = computed<WorkItem[]>(() => (this.open() === 'review' ? this.work.reviews() : this.work.live()));

  constructor() {
    const t = setInterval(() => this.store.now.set(Date.now()), 30_000);
    inject(DestroyRef).onDestroy(() => clearInterval(t));
  }

  toggle(which: 'working' | 'review' | 'actions'): void {
    this.open.set(this.open() === which ? '' : which);
  }

  /** New session: the inbox knows nothing, so the dialog asks one step per screen. */
  newSession(): void {
    this.ui.newSession('chat', null, inboxContext());
  }

}
