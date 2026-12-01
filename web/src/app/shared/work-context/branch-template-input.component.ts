import { ChangeDetectionStrategy, Component, OnChanges, computed, input, output, signal } from '@angular/core';
import { BRANCH_VARS, branchTemplateError, renderBranch } from './branch-template';

/**
 * A branch-name template field with a live preview (SYR-3XZER), for the fleet default in
 * Settings and a project's own in Projects. Empty means "the default" (placeholder).
 */
@Component({
  selector: 'sy-branch-template-input',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <div class="space-y-1">
      <input
        type="text"
        class="sy-field sy-field-sm font-mono-ide w-full"
        spellcheck="false"
        autocomplete="off"
        [placeholder]="placeholder()"
        [attr.aria-label]="label()"
        [attr.aria-invalid]="error() ? 'true' : null"
        [attr.data-testid]="testId()"
        [value]="draft()"
        (input)="draft.set($any($event.target).value)"
        (change)="commit()"
        (keydown.enter)="commit()"
      />
      @if (error(); as e) {
        <p class="m-0 fs-11 text-[var(--sy-red)]" role="alert" [attr.data-testid]="testId() + '-error'">{{ e }}</p>
      } @else if (preview(); as p) {
        <p class="m-0 fs-11 text-[var(--sy-text-muted)]" [attr.data-testid]="testId() + '-preview'">
          e.g. <code class="font-mono-ide text-[var(--sy-text-secondary)]">{{ p }}</code>
        </p>
      }
      <p class="m-0 fs-10.5 text-[var(--sy-text-muted)]">{{ varsHint }}</p>
    </div>
  `,
})
export class BranchTemplateInputComponent implements OnChanges {
  readonly value = input('');
  readonly placeholder = input('{type}/{ref}-{slug}');
  readonly label = input('Branch name template');
  readonly testId = input('branch-template');
  /** What {user} means (the hub's user), for the preview. */
  readonly user = input('');
  readonly projectName = input('');
  /** Emitted with a valid template when the field is committed (Enter or blur). */
  readonly valueChange = output<string>();

  readonly draft = signal('');
  readonly varsHint = BRANCH_VARS.map((v) => `{${v}}`).join(' ');

  readonly error = computed(() => branchTemplateError(this.draft().trim()));
  /** The template (or the placeholder) filled in for a sample ticket. */
  readonly preview = computed(() =>
    renderBranch(this.draft().trim() || this.placeholder(), {
      type: 'feat',
      ref: 'SYR-A1B23',
      sid: 'tk-a1b2c',
      slug: 'fix-login-redirect',
      user: this.user(),
      project: this.projectName() ? slug(this.projectName()) : 'web',
      date: new Date().toISOString().slice(0, 10),
    }),
  );

  /** A saved value that changes (another save, a reload) replaces the draft. */
  ngOnChanges(): void {
    this.draft.set(this.value());
  }

  commit(): void {
    const v = this.draft().trim();
    if (this.error() || v === this.value()) return;
    this.valueChange.emit(v);
  }
}

function slug(s: string): string {
  return s
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, '-')
    .replace(/^-+|-+$/g, '');
}
