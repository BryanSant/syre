import { ChangeDetectionStrategy, Component, computed, inject, input, signal } from '@angular/core';
import { QuestionView } from '../../core/models/question.models';
import { NeedsYouGroup } from '../../core/state/needs-you.store';
import { QuestionsStore } from '../../core/state/questions.store';
import { TooltipDirective } from '../../shared/tooltip.directive';
import { NeedsYouItemComponent } from './needs-you-item.component';

/**
 * A compact cross-session group of 2+ open Needs-you cards that share a group_key or
 * referenced ticket SID, with bulk "Answer all" and "Dismiss all" actions.
 */
@Component({
  selector: 'sy-needs-you-group',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [NeedsYouItemComponent, TooltipDirective],
  host: { class: 'block' },
  template: `
    @let g = group();
    <section
      class="sy-ny-group rounded-[var(--sy-radius-md)] bg-[var(--sy-raised)] p-1.5 space-y-1.5"
      data-testid="needs-you-group"
      [attr.data-group-key]="g.groupKey"
      [attr.aria-label]="g.label + ' (' + g.entries.length + ')'"
    >
      <header class="flex flex-wrap items-center gap-x-1.5 gap-y-1 px-1.5 pt-0.5 min-w-0" data-testid="needs-you-group-header">
        <span class="font-mono-ide fs-11 font-medium text-[var(--sy-text-secondary)] truncate min-w-0" [syTooltip]="g.label">
          {{ g.label }}
        </span>
        <span
          class="shrink-0 px-1.5 py-0.5 rounded fs-10 font-mono-ide bg-[var(--sy-amber-soft)] text-[var(--sy-amber)]"
          data-testid="needs-you-group-count"
        >
          {{ g.entries.length }}
        </span>
        <span class="flex-1"></span>
        <button
          type="button"
          class="sy-btn sy-btn-sm shrink-0 text-[var(--sy-blue)]"
          data-testid="needs-you-group-answer-all"
          [disabled]="busy()"
          [attr.aria-expanded]="answering()"
          (click)="toggleAnswer()"
        >
          Answer all
        </button>
        @if (g.dismissibleCount > 0) {
          <button
            type="button"
            class="sy-btn sy-btn-sm shrink-0"
            data-testid="needs-you-group-dismiss-all"
            [disabled]="busy()"
            (click)="dismissAll()"
            syTooltip="Dismiss all dismissible cards in this group without messaging the agents"
          >
            Dismiss all
          </button>
        }
      </header>

      @if (answering()) {
        <form
          class="flex items-center gap-1.5 px-1"
          data-testid="needs-you-group-answer-form"
          (submit)="submitAnswer($event)"
        >
          <input
            type="text"
            class="sy-field flex-1 min-w-0 fs-12"
            data-testid="needs-you-group-answer-input"
            [placeholder]="'Reply to all ' + g.entries.length + '…'"
            [attr.aria-label]="'Reply to all ' + g.entries.length + ' questions in ' + g.label"
            [value]="replyText()"
            [disabled]="busy()"
            (input)="replyText.set($any($event.target).value)"
            (keydown.escape)="cancelAnswer($event)"
          />
          <button
            type="submit"
            class="sy-btn sy-btn-primary sy-btn-sm shrink-0"
            data-testid="needs-you-group-answer-send"
            [disabled]="busy() || !replyText().trim()"
          >
            Send
          </button>
          <button
            type="button"
            class="sy-btn sy-btn-sm shrink-0"
            data-testid="needs-you-group-answer-cancel"
            [disabled]="busy()"
            (click)="cancelAnswer()"
          >
            Cancel
          </button>
        </form>
      }

      <ul class="m-0 p-0 list-none space-y-1">
        @for (e of g.entries; track e.key) {
          <li><sy-needs-you-item [entry]="e" /></li>
        }
      </ul>
    </section>
  `,
  styles: `
    .sy-ny-group {
      border: 1px solid var(--sy-hairline);
    }
  `,
})
export class NeedsYouGroupComponent {
  readonly group = input.required<NeedsYouGroup>();
  private readonly questionsStore = inject(QuestionsStore);

  readonly answering = signal(false);
  readonly replyText = signal('');
  private readonly submitting = signal(false);

  private readonly groupQuestions = computed<QuestionView[]>(() =>
    this.group()
      .entries.map((e) => e.question)
      .filter((q): q is QuestionView => !!q),
  );

  readonly busy = computed(
    () => this.submitting() || this.groupQuestions().some((q) => this.questionsStore.isBusy(q.id)),
  );

  toggleAnswer(): void {
    this.answering.update((v) => !v);
    if (!this.answering()) this.replyText.set('');
  }

  cancelAnswer(ev?: Event): void {
    ev?.stopPropagation();
    this.answering.set(false);
    this.replyText.set('');
  }

  async submitAnswer(ev: Event): Promise<void> {
    ev.preventDefault();
    const text = this.replyText().trim();
    if (!text || this.busy()) return;
    this.submitting.set(true);
    try {
      const count = await this.questionsStore.answerMany(this.groupQuestions(), text);
      if (count > 0) {
        this.replyText.set('');
        this.answering.set(false);
      }
    } finally {
      this.submitting.set(false);
    }
  }

  async dismissAll(): Promise<void> {
    if (this.busy()) return;
    this.submitting.set(true);
    try {
      await this.questionsStore.dismissMany(this.groupQuestions());
    } finally {
      this.submitting.set(false);
    }
  }
}
