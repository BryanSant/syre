import { ChangeDetectionStrategy, Component, DestroyRef, inject } from '@angular/core';
import { ControlStore } from '../../core/state/control.store';
import { DecisionsStore } from '../../core/state/decisions.store';
import { ActionsTimelineComponent } from '../../features/control/actions-timeline.component';
import { DecisionGroupComponent } from '../../features/decisions/decision-group.component';
import { DecisionItemComponent } from '../../features/decisions/decision-item.component';
import { IconComponent } from '../../shared/icon.component';
import { SyMotionReadyDirective } from '../../shared/motion/motion-ready.directive';
import { TooltipDirective } from '../../shared/tooltip.directive';
import { ViewUiStore } from '../view-ui.store';

/**
 * Work's right rail, the unified Decisions queue on the page: every question, permission prompt,
 * agent request, override request, veto awaiting acknowledgement, and review segmented by
 * ownership (Auto-deciding / Auto-approving, Waiting on you, and recent Decided receipts), each
 * opening the Decisions dialog. Below: the holds the user placed and Actions.
 */
@Component({
  selector: 'sy-decisions-rail',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [IconComponent, TooltipDirective, DecisionGroupComponent, DecisionItemComponent, ActionsTimelineComponent, SyMotionReadyDirective],
  host: { class: 'flex flex-col min-h-0' },
  template: `
    <div class="flex items-center justify-between gap-2 px-4 pt-3 pb-1 shrink-0">
      <h2
        id="sy-decisions-heading"
        class="m-0 fs-11.5 font-semibold uppercase tracking-wider"
        [class.text-[var(--sy-amber)]]="store.count() > 0"
        [class.text-[var(--sy-text-secondary)]]="store.count() === 0"
        data-testid="rail-heading"
      >
        Decisions@if (!ui.firstRun()) { · {{ store.count() }} }
      </h2>
      @if (store.count() > 0) {
        <button type="button" class="sy-btn sy-btn-sm text-[var(--sy-blue)]" data-testid="rail-open-all" (click)="store.open()">Go through all</button>
      }
    </div>

    <div class="flex-1 min-h-0 overflow-y-auto px-3 pt-1.5 pb-4" role="region" aria-labelledby="sy-decisions-heading" data-testid="decisions-rail" syMotionReady>
      @if (ui.firstRun()) {
        <p class="px-1 fs-13 leading-relaxed text-[var(--sy-text-secondary)]">
          When an agent is blocked on a decision, its question lands here with its options and an “Ask about this” button, so you can find out what
          you're agreeing to before you answer.
        </p>
      } @else {
        @if (store.empty()) {
          <p class="px-1 fs-12.5 leading-relaxed text-[var(--sy-text-muted)]" data-testid="rail-empty">
            No pending decisions. Questions, requests and override requests from agents, vetoes and finished work to review land here.
          </p>
        }

        @if (store.autoDecidingEntries().length) {
          <section class="mb-3" data-testid="decisions-segment-auto">
            <h3 class="m-0 pt-1 pb-1.5 px-1 fs-10.5 font-semibold uppercase tracking-wider text-[var(--sy-amber)]">
              {{ store.autoSegmentLabel() }} · {{ store.autoDecidingCount() }}
            </h3>
            <ul class="m-0 p-0 list-none space-y-1.5">
              @for (item of store.autoDecidingEntries(); track item.key) {
                <li class="sy-row" animate.enter="sy-row-enter" animate.leave="sy-row-leave">
                  <div class="sy-row-inner">
                    @if (item.kind === 'group') {
                      <sy-decision-group [group]="item" />
                    } @else {
                      <sy-decision-item [entry]="item.entry" />
                    }
                  </div>
                </li>
              }
            </ul>
          </section>
        }

        @if (store.waitingEntries().length) {
          <section class="mb-2" data-testid="decisions-segment-waiting">
            <h3 class="m-0 pt-1 pb-1.5 px-1 fs-10.5 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
              Waiting on you · {{ store.waitingCount() }}
            </h3>
            <ul class="m-0 p-0 list-none space-y-1.5">
              @for (item of store.waitingEntries(); track item.key) {
                <li class="sy-row" animate.enter="sy-row-enter" animate.leave="sy-row-leave">
                  <div class="sy-row-inner">
                    @if (item.kind === 'group') {
                      <sy-decision-group [group]="item" />
                    } @else {
                      <sy-decision-item [entry]="item.entry" />
                    }
                  </div>
                </li>
              }
            </ul>
          </section>
        }

        @if (store.recentDecided().length) {
          <section class="pt-2" data-testid="decisions-segment-decided">
            <h3 class="m-0 pt-2 pb-1.5 px-1 fs-10.5 font-semibold uppercase tracking-wider text-[var(--sy-green)]">
              Decided · {{ store.recentDecided().length }}
            </h3>
            <ul class="m-0 p-0 list-none space-y-1.5">
              @for (entry of store.recentDecided(); track entry.key) {
                <li class="sy-row" animate.enter="sy-row-enter" animate.leave="sy-row-leave">
                  <div class="sy-row-inner">
                    <sy-decision-item [entry]="entry" />
                  </div>
                </li>
              }
            </ul>
          </section>
        }

        @if (store.holds().length) {
          <h3 class="m-0 pt-4 pb-1.5 px-1 fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">Your holds · {{ store.holds().length }}</h3>
          <ul class="m-0 p-0 list-none space-y-1.5">
            @for (h of store.holds(); track h.id) {
              <li class="sy-row" animate.enter="sy-row-enter" animate.leave="sy-row-leave" [attr.data-hold]="h.sid">
                <div class="sy-row-inner">
                  <div class="flex items-start gap-2 rounded-[var(--sy-radius-md)] px-2.5 py-2 fs-12 bg-[var(--sy-raised)]">
                    <app-icon name="lock" [size]="12" />
                    <span class="flex-1 min-w-0 break-words text-[var(--sy-text-secondary)]">{{ h.summary }}</span>
                    <button type="button" class="sy-btn sy-btn-sm shrink-0" [attr.data-testid]="'hold-release-' + h.sid" [disabled]="control.isBusy(h.id)" (click)="control.releaseHold(h)" syTooltip="Allow automatic actions here again">Release</button>
                  </div>
                </div>
              </li>
            }
          </ul>
        }

        <div class="pt-4 px-1">
          <sy-actions-timeline [limit]="6" />
          <div class="flex flex-wrap items-center gap-2 mt-1">
            <button type="button" class="sy-btn sy-btn-sm text-[var(--sy-blue)]" data-testid="open-decisions" (click)="ui.decisionsOpen.set(true)">Decisions log</button>
            <button type="button" class="sy-btn sy-btn-sm text-[var(--sy-blue)]" data-testid="open-audit" (click)="ui.auditOpen.set(true)">Full audit log</button>
          </div>
        </div>
      }
    </div>
  `,
})
export class DecisionsRailComponent {
  readonly store = inject(DecisionsStore);
  readonly control = inject(ControlStore);
  readonly ui = inject(ViewUiStore);

  constructor() {
    // Keep "blocked 12m", grace countdown bars, and escalation current while the rail is on screen.
    const timer = setInterval(() => {
      if (this.store.count() > 0) this.store.now.set(Date.now());
    }, 1_000);
    inject(DestroyRef).onDestroy(() => clearInterval(timer));
  }
}
