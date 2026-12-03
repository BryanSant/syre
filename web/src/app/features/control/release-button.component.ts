import { ChangeDetectionStrategy, Component, computed, inject, input, signal } from '@angular/core';
import { SessionHandoffStore } from '../../core/state/session-handoff.store';
import { IconComponent } from '../../shared/icon.component';
import { PopoverComponent, PopoverTriggerDirective } from '../../shared/popover.component';
import { TooltipDirective } from '../../shared/tooltip.directive';

/**
 * Release button for managed Agent Chats (SYR-HY0DX): closes Syre's headless engine
 * so another client (CLI, IDE, desktop app) can safely open/resume the session.
 * Immediate when idle; inline confirmation popover when a turn is in progress.
 */
@Component({
  selector: 'sy-release-button',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [IconComponent, PopoverComponent, PopoverTriggerDirective, TooltipDirective],
  host: { class: 'inline-flex items-center shrink-0' },
  template: `
    @if (eligible()) {
      <sy-popover
        label="Release session"
        role="dialog"
        placement="bottom-end"
        panelClass="w-[280px] p-3"
        [closeOnSelect]="false"
        [manualToggle]="true"
        [(open)]="popoverOpen"
      >
        <button
          type="button"
          syPopoverTrigger
          [class]="compact() ? 'sy-icon-btn' : 'sy-btn sy-btn-sm'"
          data-testid="session-release-chat"
          [disabled]="busy()"
          (click)="onReleaseClick($event)"
          syTooltip="Close Syre's engine so another tool (CLI, IDE, desktop app) can open this session"
          aria-label="Release session"
        >
          <app-icon name="release" [size]="compact() ? 18 : 14" />
          @if (!compact()) {
            <span>Release</span>
          }
        </button>

        <div class="space-y-2.5" data-testid="release-popover">
          @if (confirmBusy()) {
            <div class="fs-12 font-semibold text-[var(--sy-text)]">Stop turn and release?</div>
            <p class="m-0 fs-12 leading-relaxed text-[var(--sy-text-secondary)]">
              A turn is still in progress. Releasing now will stop it and close Syre's engine so another tool can open this session.
            </p>
            @if (error()) {
              <p class="m-0 fs-11.5 text-[var(--sy-red)]" role="alert">{{ error() }}</p>
            }
            <div class="flex justify-end gap-1.5 pt-0.5">
              <button type="button" class="sy-btn sy-btn-sm" (click)="closePopover()">Cancel</button>
              <button
                type="button"
                class="sy-btn sy-btn-sm sy-btn-danger"
                data-testid="release-force-confirm"
                [disabled]="busy()"
                (click)="confirmForceRelease()"
              >
                Stop &amp; release
              </button>
            </div>
          } @else if (error()) {
            <p class="m-0 fs-12 text-[var(--sy-red)]" role="alert">{{ error() }}</p>
            <div class="flex justify-end">
              <button type="button" class="sy-btn sy-btn-sm" (click)="closePopover()">Close</button>
            </div>
          }
        </div>
      </sy-popover>
    }
  `,
})
export class ReleaseButtonComponent {
  readonly chatId = input.required<string>();
  readonly status = input('');
  readonly hasAgentSession = input(false);
  readonly compact = input(false);

  private readonly handoff = inject(SessionHandoffStore);

  readonly eligible = computed(() => this.hasAgentSession() && this.status() !== 'released');
  readonly busy = signal(false);
  readonly popoverOpen = signal(false);
  readonly confirmBusy = signal(false);
  readonly error = signal('');

  closePopover(): void {
    this.popoverOpen.set(false);
    this.confirmBusy.set(false);
    this.error.set('');
  }

  async onReleaseClick(ev: MouseEvent): Promise<void> {
    ev.stopPropagation();
    if (this.busy()) return;
    this.busy.set(true);
    this.error.set('');
    this.confirmBusy.set(false);
    try {
      const res = await this.handoff.release(this.chatId(), false);
      if (res.conflict) {
        this.confirmBusy.set(true);
        this.popoverOpen.set(true);
      } else {
        this.closePopover();
      }
    } catch (err) {
      this.error.set(err instanceof Error ? err.message : 'Could not release session');
      this.popoverOpen.set(true);
    } finally {
      this.busy.set(false);
    }
  }

  async confirmForceRelease(): Promise<void> {
    if (this.busy()) return;
    this.busy.set(true);
    this.error.set('');
    try {
      await this.handoff.release(this.chatId(), true);
      this.closePopover();
    } catch (err) {
      this.error.set(err instanceof Error ? err.message : 'Could not release session');
    } finally {
      this.busy.set(false);
    }
  }
}
