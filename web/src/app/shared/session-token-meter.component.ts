import { ChangeDetectionStrategy, Component, computed, input } from '@angular/core';
import { TooltipDirective } from './tooltip.directive';
import { SessionTokenTotals, sessionTokenSummary } from './token-format';

/** Compact cumulative input/output token meter for session headers. Hidden when zero. */
@Component({
  selector: 'sy-session-token-meter',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [TooltipDirective],
  template: `
    @if (summary(); as s) {
      <span
        class="font-mono-ide fs-11 text-[var(--sy-text-muted)] tabular-nums whitespace-nowrap shrink-0"
        data-testid="session-token-meter"
        [syTooltip]="s.tooltip"
      >{{ s.label }}</span>
    }
  `,
})
export class SessionTokenMeterComponent {
  readonly totals = input<SessionTokenTotals | null | undefined>(null);
  readonly summary = computed(() => sessionTokenSummary(this.totals()));
}
