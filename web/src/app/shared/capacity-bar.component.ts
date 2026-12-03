import { ChangeDetectionStrategy, Component, computed, input } from '@angular/core';
import { CapacitySegments, capacityBarSegments, formatGB } from './capacity-logic';
import { TooltipDirective } from './tooltip.directive';

export { capacityBarSegments, formatGB };
export type { CapacitySegments };

/**
 * Horizontal segmented capacity bar shared by Fleet header, Machine rows,
 * Command header, Footer bar, and Settings preview (SYR-330DM).
 */
@Component({
  selector: 'sy-capacity-bar',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [TooltipDirective],
  host: { class: 'inline-flex items-center' },
  styles: [
    `
      .sy-cap-track {
        display: flex;
        overflow: hidden;
        border-radius: 999px;
        background: var(--sy-surface-3, rgba(255, 255, 255, 0.08));
        border: 1px solid var(--sy-hairline);
        width: 100%;
      }
      .sy-cap-syre {
        background: var(--sy-blue, #60a5fa);
        transition: width 180ms ease;
      }
      .sy-cap-syre-boost {
        background: var(--sy-green, #34d399);
      }
      .sy-cap-syre-tight {
        background: var(--sy-amber, #f59e0b);
      }
      .sy-cap-syre-full {
        background: var(--sy-red, #ef4444);
      }
      .sy-cap-host {
        background: rgba(148, 163, 184, 0.35);
        transition: width 180ms ease;
      }
      .sy-cap-free {
        background: transparent;
        transition: width 180ms ease;
      }
      .sy-cap-reserved {
        background: repeating-linear-gradient(
          -45deg,
          rgba(148, 163, 184, 0.22),
          rgba(148, 163, 184, 0.22) 3px,
          rgba(15, 23, 42, 0.25) 3px,
          rgba(15, 23, 42, 0.25) 6px
        );
        border-left: 1px solid rgba(148, 163, 184, 0.35);
        transition: width 180ms ease;
      }
    `,
  ],
  template: `
    <span
      class="sy-cap-track"
      [style.height.px]="compact() ? 6 : 8"
      [style.minWidth.px]="compact() ? 56 : 120"
      role="img"
      [attr.aria-label]="seg().tooltip"
      [syTooltip]="seg().tooltip"
      data-testid="capacity-bar"
    >
      @if (seg().syrePct > 0) {
        <span
          class="sy-cap-syre h-full"
          [class.sy-cap-syre-boost]="boostActive() && tone() === 'normal'"
          [class.sy-cap-syre-tight]="tone() === 'warn'"
          [class.sy-cap-syre-full]="tone() === 'danger'"
          [style.width.%]="seg().syrePct"
        ></span>
      }
      @if (seg().hostPct > 0) {
        <span class="sy-cap-host h-full" [style.width.%]="seg().hostPct"></span>
      }
      @if (seg().freePct > 0) {
        <span class="sy-cap-free h-full" [style.width.%]="seg().freePct"></span>
      }
      @if (seg().reservedPct > 0) {
        <span class="sy-cap-reserved h-full" [style.width.%]="seg().reservedPct"></span>
      }
    </span>
  `,
})
export class CapacityBarComponent {
  readonly totalMB = input<number>(0);
  readonly usedMB = input<number>(0);
  readonly syreMB = input<number>(0);
  readonly reservedMB = input<number>(0);
  readonly freeMB = input<number | undefined>(undefined);
  readonly compact = input<boolean>(false);
  readonly boostActive = input<boolean>(false);
  readonly tone = input<'normal' | 'warn' | 'danger'>('normal');

  readonly seg = computed(() =>
    capacityBarSegments(this.totalMB(), this.usedMB(), this.syreMB(), this.reservedMB(), this.freeMB()),
  );
}
