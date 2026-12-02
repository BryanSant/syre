import { ChangeDetectionStrategy, Component, computed, input, output } from '@angular/core';
import { WorkItem } from '../../core/state/work-logic';
import { XtermPaneComponent } from '../../features/terminal/xterm-pane.component';
import { IconComponent } from '../../shared/icon.component';
import { TooltipDirective } from '../../shared/tooltip.directive';

/**
 * Lightweight utility chrome for a manual shell tab (SYR-82KQ8): shows the target
 * machine, working folder, and a close action—no agent-session controls (GOAL/NOW,
 * Take control / Hand back, Hold, Placement why, Keep, Pin to Wall).
 */
@Component({
  selector: 'sy-terminal-tab',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [IconComponent, TooltipDirective, XtermPaneComponent],
  host: { class: 'flex flex-col min-h-0 h-full' },
  template: `
    @let it = item();
    <div class="flex items-center gap-2.5 px-4 py-2 shrink-0 bg-[var(--sy-bg-chrome)] border-b border-[var(--sy-hairline)] fs-12.5" data-testid="terminal-strip">
      <app-icon name="shell" [size]="14" class="text-[var(--sy-text-secondary)] shrink-0" />
      <span class="font-medium text-[var(--sy-text)] truncate" data-testid="terminal-machine">{{ it.machine || 'Terminal' }}</span>
      <span class="font-mono-ide fs-11.5 text-[var(--sy-text-muted)] truncate flex-1 min-w-0" [syTooltip]="cwd()" data-testid="terminal-cwd">{{ cwd() }}</span>
      @if (!it.live) {
        <span class="sy-badge" data-badge="IDLE" data-testid="terminal-exited">Exited</span>
      }
      <button
        type="button"
        class="sy-btn sy-btn-sm shrink-0"
        data-testid="terminal-close"
        syTooltip="Close terminal and end its shell"
        (click)="closeTab.emit()"
      >
        Close
      </button>
    </div>
    <div class="flex-1 min-h-0">
      @defer (on immediate) {
        <app-xterm-pane class="block h-full" [taskId]="it.id" [visible]="true" [bare]="true" />
      } @placeholder {
        <div class="h-full flex items-center justify-center fs-12 text-[var(--sy-text-muted)]" role="status">Loading terminal…</div>
      }
    </div>
  `,
})
export class TerminalTabComponent {
  readonly item = input.required<WorkItem>();
  readonly closeTab = output<void>();

  readonly cwd = computed(() => this.item().task?.workdir?.trim() || '~');
}
