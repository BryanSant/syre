import { ChangeDetectionStrategy, Component, computed, inject } from '@angular/core';
import { RouterLink } from '@angular/router';
import { SyreSocketService } from '../../core/services/syre-socket.service';
import { FleetStore } from '../../core/state/fleet.store';
import { WorkStore } from '../../core/state/work.store';
import { TooltipDirective } from '../../shared/tooltip.directive';
import { ViewUiStore } from '../view-ui.store';
import { countWorkerSlots, machineLoadLabel } from '../../core/state/work-logic';
import { FooterUsageComponent } from '../../layout/footer-usage.component';
import { LoadAvatarComponent } from '../../shared/activity-spinner.component';
import { CapacityBarComponent, formatGB } from '../../shared/capacity-bar.component';
import { ShareDialComponent } from '../../shared/share-dial.component';
import { loadTextColor, spinnerMachine } from '../../shared/spinner-logic';

/**
 * The status bar along the bottom of every mode: connection dot, unified fleet capacity
 * readout, per-machine load + inline Syre Share / Boost control, and provider usage.
 */
@Component({
  selector: 'sy-fleet-strip',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [RouterLink, LoadAvatarComponent, FooterUsageComponent, TooltipDirective, CapacityBarComponent, ShareDialComponent],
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
      } @else {
        @let cap = fleetCap();
        <a
          routerLink="/fleet"
          class="inline-flex items-center gap-2 no-underline hover:underline text-[var(--sy-text)]"
          [syTooltip]="cap.bottleneck !== 'none' && cap.bottleneck_summary ? 'Fleet constrained: ' + cap.bottleneck_summary : 'Fleet pool: ' + formatGB(cap.ram_allocatable_free_mb) + ' / ' + formatGB(cap.ram_total_mb) + ' free'"
          data-testid="footer-fleet-capacity"
        >
          <span class="font-mono-ide fs-11.5">Fleet {{ cap.active_sessions }} active@if (cap.observed_sessions) { · {{ cap.observed_sessions }} observed } · ~{{ cap.admittable_now }} free</span>
          @if (cap.ram_total_mb > 0) {
            <sy-capacity-bar
              class="w-[64px]"
              [compact]="true"
              [totalMB]="cap.ram_total_mb"
              [usedMB]="cap.ram_used_mb"
              [syreMB]="cap.ram_syre_mb"
              [reservedMB]="cap.ram_reserved_mb"
              [freeMB]="cap.ram_allocatable_free_mb"
              [tone]="cap.bottleneck === 'ram' || cap.bottleneck === 'cooldown' ? 'danger' : cap.bottleneck !== 'none' ? 'warn' : 'normal'"
            />
          }
        </a>
        @for (m of machines(); track m.id) {
          <span class="inline-flex items-center gap-1.5">
            <a
              [routerLink]="['/fleet', m.sid]"
              class="inline-flex items-center gap-1.5 no-underline hover:underline"
              [class.text-[var(--sy-amber)]]="m.tone === 'warn'"
              [class.text-[var(--sy-text-muted)]]="m.tone === 'stale'"
              [class.text-[var(--sy-text-secondary)]]="m.tone === 'muted'"
              [syTooltip]="m.reason"
              data-testid="footer-machine"
              ><span aria-hidden="true" class="inline-flex"><sy-load-avatar [machine]="m.machine" [size]="14" /></span>{{ m.text }}@if (m.loadPct !== null) {<span class="font-mono-ide fs-11" [style.color]="m.loadColor">{{ m.loadPct }}%<span class="sy-sr-only"> load</span></span>}</a
            >
            @if (m.worker.status === 'online') {
              <sy-share-dial [worker]="m.worker" [dropUp]="true" />
            }
          </span>
        }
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
  private readonly ui = inject(ViewUiStore);

  readonly fleetCap = computed(() => this.fleet.fleetCapacity());
  readonly formatGB = formatGB;

  /** Green when the hub is connected and a machine is online. */
  readonly connection = computed(() => {
    const s = this.socket.state();
    if (s !== 'connected') return { ok: false, label: s === 'connecting' ? 'Connecting to the hub…' : 'Not connected to the hub' };
    const n = this.ui.onlineCount();
    if (n === 0) return { ok: false, label: 'Connected to the hub; no machine online' };
    return { ok: true, label: `Connected to the hub; ${n} machine${n === 1 ? '' : 's'} online` };
  });

  readonly machines = computed(() => {
    const running = countWorkerSlots(this.fleet.tasks(), this.work.items());
    const load = this.fleet.loadByWorker();
    return this.fleet.workers().map((w) => {
      const h = load[w.id];
      return {
        id: w.id,
        sid: w.sid,
        worker: w,
        ...machineLoadLabel(w, running.get(w.id) ?? 0),
        machine: spinnerMachine(w.name, h),
        loadPct: h ? Math.round(h.score * 100) : null,
        loadColor: loadTextColor(h ? h.score : null),
      };
    });
  });
}
