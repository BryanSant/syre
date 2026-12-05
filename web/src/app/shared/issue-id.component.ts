import { ChangeDetectionStrategy, Component, computed, input } from '@angular/core';
import { LabeledIssue, issueInternalNote, issueLabel } from '../core/models/issue-label';

/**
 * Renders an issue's canonical `ID-slug` (e.g. `I7QK3M-auth-retry` or `PLAT-1043-auth-retry`)
 * inside a non-wrapping `<span>` so it never breaks across lines anywhere in the UI.
 */
@Component({
  selector: 'sy-issue-id',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  host: { class: 'inline-flex items-center shrink-0' },
  template: `<span class="sy-issue-id font-mono-ide whitespace-nowrap shrink-0" [attr.title]="resolvedNote() || null">{{ resolvedLabel() }}</span>`,
  styles: `
    .sy-issue-id {
      white-space: nowrap;
    }
  `,
})
export class IssueIdComponent {
  readonly issue = input<LabeledIssue | null | undefined>(null);
  readonly label = input<string | null | undefined>(null);
  readonly note = input<string | null | undefined>(null);

  readonly resolvedLabel = computed(() => {
    const explicit = this.label();
    if (explicit) return explicit;
    return issueLabel(this.issue());
  });

  readonly resolvedNote = computed(() => {
    const explicit = this.note();
    if (explicit) return explicit;
    return issueInternalNote(this.issue());
  });
}
