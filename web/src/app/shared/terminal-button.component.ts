import { ChangeDetectionStrategy, Component, input, output } from '@angular/core';
import { IconComponent } from './icon.component';
import { PopoverComponent, PopoverTriggerDirective } from './popover.component';
import { TooltipDirective } from './tooltip.directive';

/**
 * Terminal as a split button (docs/design/work-context.md, "Plain shell stays one
 * click"): a plain click asks for a shell at once (`shell`); ⌥-click, or "Terminal in a
 * project…" in the menu next to it, asks for the New session dialog (`ask`).
 */
@Component({
  selector: 'sy-terminal-button',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [IconComponent, PopoverComponent, PopoverTriggerDirective, TooltipDirective],
  host: { class: 'inline-flex items-stretch' },
  template: `
    <button
      type="button"
      [class]="btnClass() + ' rounded-r-none'"
      data-testid="terminal-shell"
      syTooltip="Shell in the home folder · ⌥-click to pick a project"
      (click)="onClick($event)"
    >
      <app-icon name="shell" [size]="12" />
      <span>{{ label() }}</span>
    </button>
    <sy-popover label="Terminal options" [placement]="placement()" panelClass="w-[220px]">
      <button
        type="button"
        syPopoverTrigger
        [class]="btnClass() + ' rounded-l-none !px-1.5 border-l border-[var(--sy-hairline)]'"
        aria-label="More terminal options"
        data-testid="terminal-menu"
      >
        <app-icon name="chevron-down" [size]="11" />
      </button>
      <button type="button" role="menuitem" class="sy-menu-item items-center" data-testid="terminal-shell-item" (click)="shell.emit()">
        <app-icon name="shell" [size]="14" />
        <span class="sy-menu-label">Shell in the home folder</span>
      </button>
      <button type="button" role="menuitem" class="sy-menu-item items-center" data-testid="terminal-in-project" (click)="ask.emit()">
        <app-icon name="project" [size]="14" />
        <span class="sy-menu-label">Terminal in a project…</span>
        <span class="sy-kbd ml-auto" aria-hidden="true">⌥</span>
      </button>
    </sy-popover>
  `,
})
export class TerminalButtonComponent {
  readonly label = input('Terminal');
  readonly btnClass = input('sy-btn sy-btn-sm sy-btn-soft');
  readonly placement = input<'top-start' | 'top-end' | 'bottom-start' | 'bottom-end'>('bottom-start');
  /** A plain click: open a shell in the home folder now. */
  readonly shell = output<void>();
  /** ⌥-click or "Terminal in a project…": open the New session dialog. */
  readonly ask = output<void>();

  onClick(ev: MouseEvent): void {
    if (ev.altKey) this.ask.emit();
    else this.shell.emit();
  }
}
