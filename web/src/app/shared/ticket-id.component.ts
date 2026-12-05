import { ChangeDetectionStrategy, Component, computed, input } from '@angular/core';
import { LabeledTicket, ticketInternalNote, ticketLabel } from '../core/models/ticket-label';

/**
 * Renders an issue's canonical `ID-slug` (e.g. `I7QK3M-auth-retry` or `PLAT-1043-auth-retry`)
 * inside a non-wrapping `<span>` so it never breaks across lines anywhere in the UI.
 */
@Component({
  selector: 'sy-ticket-id',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  host: { class: 'inline-flex items-center shrink-0' },
  template: `<span class="sy-ticket-id font-mono-ide whitespace-nowrap shrink-0" [attr.title]="resolvedNote() || null">{{ resolvedLabel() }}</span>`,
  styles: `
    .sy-ticket-id {
      white-space: nowrap;
    }
  `,
})
export class TicketIdComponent {
  readonly ticket = input<LabeledTicket | null | undefined>(null);
  readonly label = input<string | null | undefined>(null);
  readonly note = input<string | null | undefined>(null);

  readonly resolvedLabel = computed(() => {
    const explicit = this.label();
    if (explicit) return explicit;
    return ticketLabel(this.ticket());
  });

  readonly resolvedNote = computed(() => {
    const explicit = this.note();
    if (explicit) return explicit;
    return ticketInternalNote(this.ticket());
  });
}
