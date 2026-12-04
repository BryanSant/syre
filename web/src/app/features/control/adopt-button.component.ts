import { ChangeDetectionStrategy, Component, computed, inject, input, signal } from '@angular/core';
import { Router } from '@angular/router';
import { AdoptObservedResult } from '../../core/models/control.models';
import { SessionHandoffStore, isAdoptEligibleAgent } from '../../core/state/session-handoff.store';
import { IconComponent } from '../../shared/icon.component';
import { PopoverComponent, PopoverTriggerDirective } from '../../shared/popover.component';
import { TooltipDirective } from '../../shared/tooltip.directive';

/**
 * Adopt button for observed (external) CLI sessions (SYR-JN03G):
 *  - Exited (no live PID/lock): auto-adopts immediately without a popover.
 *  - Live idle PID: inline popover asking to close the CLI process and resume in Syre.
 *  - Live working/awaiting_decision PID: inline popover offering "Adopt when idle" (default)
 *    and "Interrupt & adopt" (red danger button with tooltip warning).
 *  - Live lock without stoppable PID / IDE host: inline hint to close it in its app first.
 *  - Armed "Adopt when idle": shows cancellable "Waiting to adopt… ×".
 */
@Component({
  selector: 'sy-adopt-button',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [IconComponent, PopoverComponent, PopoverTriggerDirective, TooltipDirective],
  host: { class: 'inline-flex items-center shrink-0' },
  template: `
    @if (eligible()) {
      @if (waiting()) {
        <button
          type="button"
          class="sy-btn sy-btn-sm text-[#a9c9f7]"
          data-testid="adopt-waiting"
          [disabled]="busy()"
          (click)="cancelWaiting()"
          syTooltip="Armed: will adopt automatically once this session becomes idle. Click to cancel."
          aria-label="Cancel waiting to adopt"
        >
          <span class="sy-spinner shrink-0" style="width: 9px; height: 9px" aria-hidden="true"></span>
          <span>{{ compact() ? 'Waiting…' : 'Waiting to adopt…' }}</span>
          <app-icon name="x" [size]="10" />
        </button>
      } @else {
        <sy-popover
          label="Adopt session"
          role="dialog"
          placement="bottom-end"
          panelClass="w-[310px] p-3"
          [closeOnSelect]="false"
          [manualToggle]="true"
          [(open)]="popoverOpen"
        >
          <button
            type="button"
            syPopoverTrigger
            class="sy-btn sy-btn-sm"
            data-testid="session-adopt"
            [disabled]="busy()"
            (click)="onAdoptClick($event)"
            syTooltip="Bring this observed session under Syre's management so you can reply here"
            aria-label="Adopt"
          >
            <app-icon name="adopt" [size]="11" />
            @if (!compact()) {
              <span>Adopt</span>
            }
          </button>

          @if (conflict(); as c) {
            <div class="space-y-2.5" data-testid="adopt-popover">
              @if (c.state === 'cannot_stop') {
                <div class="fs-12 font-semibold text-[var(--sy-text)]">Close in its app first</div>
                <p class="m-0 fs-12 leading-relaxed text-[var(--sy-text-secondary)]">
                  {{ c.reason || 'Close this session in its app or terminal first, then click Adopt.' }}
                </p>
                <div class="flex justify-end">
                  <button type="button" class="sy-btn sy-btn-sm" (click)="closePopover()">OK</button>
                </div>
              } @else if (isConflictBusy(c)) {
                <div class="fs-12 font-semibold text-[var(--sy-text)]">Session is still working</div>
                <p class="m-0 fs-12 leading-relaxed text-[var(--sy-text-secondary)]">
                  A turn is in progress in PID {{ c.pid }}@if (c.active_jobs) { ({{ c.active_jobs }} active background job{{ c.active_jobs === 1 ? '' : 's' }})}.
                  Adopting now will terminate that CLI process and may lose in-flight work.
                </p>
                <p class="m-0 fs-11 text-[var(--sy-text-muted)]">
                  Custom shell environment variables or CLI flags from the original terminal won't carry over.
                </p>
                @if (error()) {
                  <p class="m-0 fs-11.5 text-[var(--sy-red)]" role="alert">{{ error() }}</p>
                }
                <div class="flex flex-wrap items-center justify-end gap-1.5 pt-0.5">
                  <button type="button" class="sy-btn sy-btn-sm" (click)="closePopover()">Cancel</button>
                  <button
                    type="button"
                    class="sy-btn sy-btn-sm sy-btn-danger"
                    data-testid="adopt-interrupt"
                    [disabled]="busy()"
                    (click)="confirmInterrupt()"
                    [syTooltip]="'Stops the running CLI process (PID ' + c.pid + ') immediately — in-flight work in the current turn may be lost — and resumes the session in Syre.'"
                  >
                    Interrupt &amp; adopt
                  </button>
                  <button
                    type="button"
                    class="sy-btn sy-btn-sm sy-btn-primary"
                    data-testid="adopt-when-idle"
                    [disabled]="busy()"
                    (click)="confirmWhenIdle()"
                    syTooltip="Waits for the current turn to finish (or the CLI to exit), then adopts automatically"
                  >
                    Adopt when idle
                  </button>
                </div>
              } @else {
                <div class="fs-12 font-semibold text-[var(--sy-text)]">Adopt running session?</div>
                <p class="m-0 fs-12 leading-relaxed text-[var(--sy-text-secondary)]">
                  This session is open in an idle CLI process (PID {{ c.pid }}). Adopting will close that process so Syre can resume the session exclusively.
                </p>
                <p class="m-0 fs-11 text-[var(--sy-text-muted)]">
                  Custom shell environment variables or CLI flags from the original terminal won't carry over.
                </p>
                @if (error()) {
                  <p class="m-0 fs-11.5 text-[var(--sy-red)]" role="alert">{{ error() }}</p>
                }
                <div class="flex justify-end gap-1.5 pt-0.5">
                  <button type="button" class="sy-btn sy-btn-sm" (click)="closePopover()">Cancel</button>
                  <button
                    type="button"
                    class="sy-btn sy-btn-sm sy-btn-primary"
                    data-testid="adopt-confirm-idle"
                    [disabled]="busy()"
                    (click)="confirmInterrupt()"
                  >
                    Adopt
                  </button>
                </div>
              }
            </div>
          } @else if (error()) {
            <div class="space-y-2">
              <p class="m-0 fs-12 text-[var(--sy-red)]" role="alert">{{ error() }}</p>
              <div class="flex justify-end">
                <button type="button" class="sy-btn sy-btn-sm" (click)="closePopover()">Close</button>
              </div>
            </div>
          }
        </sy-popover>
      }
    }
  `,
})
export class AdoptButtonComponent {
  readonly taskId = input.required<string>();
  readonly agent = input('');
  readonly status = input('');
  readonly compact = input(false);

  private readonly handoff = inject(SessionHandoffStore);
  private readonly router = inject(Router);

  readonly eligible = computed(() => isAdoptEligibleAgent(this.agent()) && this.status() !== 'canceled');
  readonly waiting = computed(() => this.handoff.isWaitingAdopt(this.taskId()));
  readonly busy = signal(false);
  readonly popoverOpen = signal(false);
  readonly conflict = signal<AdoptObservedResult | null>(null);
  readonly error = signal('');

  isConflictBusy(c: AdoptObservedResult): boolean {
    return c.status === 'working' || c.status === 'awaiting_decision' || (c.active_jobs ?? 0) > 0;
  }

  closePopover(): void {
    this.popoverOpen.set(false);
    this.conflict.set(null);
    this.error.set('');
  }

  async onAdoptClick(ev: MouseEvent): Promise<void> {
    // Prevent syPopoverTrigger from toggling open before we know whether auto-adopt succeeds.
    ev.stopPropagation();
    if (this.busy()) return;
    this.busy.set(true);
    this.error.set('');
    this.conflict.set(null);
    try {
      const res = await this.handoff.adopt(this.taskId(), 'auto');
      if (res.state === 'adopted') {
        this.popoverOpen.set(false);
        this.openAdopted(res);
      } else {
        this.conflict.set(res);
        this.popoverOpen.set(true);
      }
    } catch (err) {
      this.error.set(err instanceof Error ? err.message : 'Could not adopt session');
      this.popoverOpen.set(true);
    } finally {
      this.busy.set(false);
    }
  }

  async confirmWhenIdle(): Promise<void> {
    if (this.busy()) return;
    this.busy.set(true);
    this.error.set('');
    try {
      const res = await this.handoff.adopt(this.taskId(), 'when_idle');
      if (res.state === 'adopted') {
        this.closePopover();
        this.openAdopted(res);
      } else if (res.state === 'waiting') {
        this.closePopover();
      } else {
        this.conflict.set(res);
      }
    } catch (err) {
      this.error.set(err instanceof Error ? err.message : 'Could not schedule adopt');
    } finally {
      this.busy.set(false);
    }
  }

  async confirmInterrupt(): Promise<void> {
    if (this.busy()) return;
    this.busy.set(true);
    this.error.set('');
    try {
      const res = await this.handoff.adopt(this.taskId(), 'interrupt');
      if (res.state === 'adopted') {
        this.closePopover();
        this.openAdopted(res);
      } else {
        this.conflict.set(res);
        if (res.reason) this.error.set(res.reason);
      }
    } catch (err) {
      this.error.set(err instanceof Error ? err.message : 'Could not adopt session');
    } finally {
      this.busy.set(false);
    }
  }

  async cancelWaiting(): Promise<void> {
    if (this.busy()) return;
    this.busy.set(true);
    try {
      await this.handoff.cancelPendingAdopt(this.taskId());
    } finally {
      this.busy.set(false);
    }
  }

  private openAdopted(res: AdoptObservedResult): void {
    const target = res.chat_sid || res.chat_id;
    if (target) {
      void this.router.navigate(['/work', target]);
    }
  }
}
