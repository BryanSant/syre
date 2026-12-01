import { ChangeDetectionStrategy, Component, computed, inject } from '@angular/core';
import { UpdateStore, busyLine, clock } from '../../core/state/update.store';
import { ModeUiStore } from '../../modes/mode-ui.store';
import { IconComponent } from '../../shared/icon.component';

/**
 * The one-line update banner (SYR-JT1GV): shown while the hub restarts on a new version,
 * and while machines are closed to new work for an update, with the countdown to the
 * deadline and Update now.
 */
@Component({
  selector: 'sy-update-banner',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [IconComponent],
  template: `
    @if (line(); as l) {
      <div role="status" data-testid="update-banner" class="flex items-center gap-2 px-3.5 py-1.5 bg-[var(--sy-blue-soft)] fs-12 text-[var(--sy-blue)] shrink-0">
        <app-icon name="release" [size]="12" />
        <span class="flex-1 min-w-0 truncate">{{ l }}</span>
        <button type="button" class="sy-btn sy-btn-sm sy-btn-soft" data-testid="update-banner-details" (click)="ui.updatesOpen.set(true)">Details</button>
        @if (canForce()) {
          <button type="button" class="sy-btn sy-btn-sm sy-btn-soft" data-testid="update-banner-now" [disabled]="store.busy()" (click)="store.updateNow()">Update now</button>
        }
      </div>
    }
  `,
})
export class UpdateBannerComponent {
  readonly store = inject(UpdateStore);
  readonly ui = inject(ModeUiStore);

  readonly canForce = computed(() => this.store.closed().some((m) => m.state === 'waiting'));

  readonly line = computed(() => {
    const st = this.store.status();
    if (!st) return '';
    if (st.phase === 'restarting') return `Syre is restarting on ${st.latest || 'the new version'}; this page reconnects by itself.`;
    const closed = this.store.closed();
    if (!closed.length) return '';
    const version = st.current;
    if (closed.length === 1) {
      const m = closed[0];
      if (m.state !== 'waiting') return `Updating Syre on ${m.name} to ${version}. New work for it waits until it is back.`;
      const busy = busyLine(m);
      const when = this.store.secondsLeft() > 0 ? ` in ${clock(this.store.secondsLeft())}` : ' now';
      return busy ? `Syre ${version} updates ${m.name}${when} (${busy}).` : `Updating Syre on ${m.name} to ${version}.`;
    }
    const waiting = closed.filter((m) => m.state === 'waiting').length;
    const when = waiting && this.store.secondsLeft() > 0 ? `; busy ones at the latest in ${clock(this.store.secondsLeft())}` : '';
    return `Updating Syre on ${closed.length} machines to ${version}${when}. New work for them waits until they are back.`;
  });
}
