import { ChangeDetectionStrategy, Component, computed, inject } from '@angular/core';
import { RouterLink } from '@angular/router';
import { SyreSocketService } from '../../core/services/syre-socket.service';
import { FleetStore } from '../../core/state/fleet.store';
import { WorkStore } from '../../core/state/work.store';
import { TooltipDirective } from '../../shared/tooltip.directive';
import { ModeUiStore } from '../mode-ui.store';
import { machineLoadLabel, occupiesSlot } from '../../core/state/work-logic';
import { FooterUsageComponent } from '../../layout/footer-usage.component';
import { HeatAvatarComponent } from '../../shared/activity-spinner.component';
import { heatTextColor, spinnerMachine } from '../../shared/spinner-logic';

/**
 * The status bar along the bottom of every mode: the connection dot, each machine's heat and load (its heat avatar, slots, heat %),
 * and each subscription's usage (the usage popover has the windows and sign-in). A
 * disabled agent or account says so in its usage entry's tooltip (SYR-H7Z9S).
 */
@Component({
  selector: 'sy-fleet-strip',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [RouterLink, HeatAvatarComponent, FooterUsageComponent, TooltipDirective],
  host: { class: 'hidden md:block shrink-0' },
  template: `
    <footer class="flex flex-wrap items-center gap-x-4 gap-y-1 px-4 py-1 fs-12 text-[var(--sy-text-secondary)] bg-[var(--sy-bg-chrome)] border-t border-[var(--sy-hairline)]" aria-label="Fleet and quota" data-testid="fleet-strip">
      <span
        class="inline-flex items-center justify-center w-3 h-4"
        role="img"
        [attr.aria-label]="connection().label"
        [syTooltip]="connection().label"
        data-testid="connection-dot"
        ><span class="h-2 w-2 rounded-full" [class.bg-[var(--sy-green)]]="connection().ok" [class.bg-[var(--sy-text-muted)]]="!connection().ok"></span
      ></span>
      @if (machines().length === 0) {
        <span class="text-[var(--sy-text-muted)]">No machines yet</span>
      }
      @for (m of machines(); track m.id) {
        <a
          [routerLink]="['/fleet', m.sid]"
          class="inline-flex items-center gap-1.5 no-underline hover:underline"
          [class.text-[var(--sy-amber)]]="m.tone === 'warn'"
          [class.text-[var(--sy-text-muted)]]="m.tone === 'stale'"
          [class.text-[var(--sy-text-secondary)]]="m.tone === 'muted'"
          ><span aria-hidden="true" class="inline-flex"><sy-heat-avatar [machine]="m.machine" [size]="14" /></span>{{ m.text }}@if (m.heatPct !== null) {<span class="font-mono-ide fs-11" [style.color]="m.heatColor">{{ m.heatPct }}%<span class="sy-sr-only"> load</span></span>}</a
        >
      }
      <span class="flex-1"></span>
      <sy-footer-usage />
    </footer>
  `,
})
export class FleetStripComponent {
  private readonly fleet = inject(FleetStore);
  private readonly work = inject(WorkStore);
  private readonly socket = inject(SyreSocketService);
  private readonly ui = inject(ModeUiStore);

  /** Green when the hub is connected and a machine is online. */
  readonly connection = computed(() => {
    const s = this.socket.state();
    if (s !== 'connected') return { ok: false, label: s === 'connecting' ? 'Connecting to the hub…' : 'Not connected to the hub' };
    const n = this.ui.onlineCount();
    if (n === 0) return { ok: false, label: 'Connected to the hub; no machine online' };
    return { ok: true, label: `Connected to the hub; ${n} machine${n === 1 ? '' : 's'} online` };
  });

  readonly machines = computed(() => {
    const running = new Map<string, number>();
    for (const t of this.fleet.tasks()) {
      if (occupiesSlot(t)) running.set(t.worker_id, (running.get(t.worker_id) ?? 0) + 1);
    }
    for (const it of this.work.items()) {
      if (it.kind === 'chat' && it.live && it.workerId) {
        running.set(it.workerId, (running.get(it.workerId) ?? 0) + 1);
      }
    }
    const heat = this.fleet.heatByWorker();
    return this.fleet.workers().map((w) => {
      const h = heat[w.id];
      return {
        id: w.id,
        sid: w.sid,
        ...machineLoadLabel(w, running.get(w.id) ?? 0),
        machine: spinnerMachine(w.name, h),
        heatPct: h ? Math.round(h.score * 100) : null,
        heatColor: heatTextColor(h ? h.score : null),
      };
    });
  });
}
