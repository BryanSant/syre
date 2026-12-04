import { ChangeDetectionStrategy, Component, computed, inject, input, output, signal } from '@angular/core';
import { isPending } from '../../../core/models/question.models';
import { QuestionsStore } from '../../../core/state/questions.store';
import { PermissionCardComponent } from '../../questions/permission-card.component';
import { QuestionCardComponent } from '../../questions/question-card.component';
import { AgentElicitationOption, AgentRelogin } from '../../../core/models/agent-chat.models';
import { ElicitationItem } from '../../../core/state/chat-transcript';
import { IconComponent } from '../../../shared/icon.component';
import { MarkdownViewComponent } from '../../../shared/markdown-view.component';
import { TooltipDirective } from '../../../shared/tooltip.directive';
import { ReloginHelpComponent } from '../relogin-help.component';
import { ToolCallCardComponent } from './tool-call-card.component';

export interface ElicitationAnswer {
  elicitationId: string;
  optionId?: string;
  text?: string;
  label: string;
}

/** Inline "the agent needs you" card: permission, question or sign-in. */
@Component({
  selector: 'sy-elicitation-card',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [IconComponent, ToolCallCardComponent, ReloginHelpComponent, MarkdownViewComponent, PermissionCardComponent, QuestionCardComponent, TooltipDirective],
  host: { class: 'block min-w-0' },
  styles: `
    .sy-perm-cmd {
      background: #0d0e11;
      color: #e4e4e7;
    }
  `,
  template: `
    @let el = item().elicitation;
    @if (linked(); as q) {
      @if (q.kind === 'permission') {
        <div [attr.data-elicitation-kind]="el.kind" [attr.data-elicitation-state]="item().state">
          <sy-permission-card [question]="q" [compact]="true" />
        </div>
      } @else {
        <!-- A Syre question: the same card as the Questions panel (stays until answered). -->
        <div [attr.data-elicitation-kind]="el.kind" [attr.data-elicitation-state]="item().state" class="space-y-2">
          @if (el.tool_call) {
            <!-- Open: deciding needs the command or diff in view. -->
            <sy-tool-call-card [call]="el.tool_call" [open]="true" />
          }
          <sy-question-card [question]="q" [compact]="true" />
        </div>
      }
    } @else if (item().state === 'resolved' || item().state === 'expired') {
      @let statusText = item().state === 'expired' ? 'No longer needed' : item().answer || 'Answered';
      <div class="flex min-w-0 items-center gap-2 px-1 fs-11.5 text-[var(--sy-text-muted)]" [attr.data-elicitation-state]="item().state">
        <app-icon [name]="icon()" [size]="14" class="shrink-0" />
        <span class="min-w-0 truncate" [syTooltip]="el.title" [syTooltipWrap]="true" [syTooltipWhenTruncated]="true">{{ el.title }}</span>
        <span class="shrink-0">·</span>
        <span class="shrink-0 max-w-[40%] truncate" [syTooltip]="statusText" [syTooltipWrap]="true" [syTooltipWhenTruncated]="true">{{ statusText }}</span>
      </div>
    } @else if (el.kind === 'permission') {
      @let p = el.permission;
      <section
        class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-2)] ring-1 ring-inset ring-[var(--sy-amber-border)] px-3.5 py-3 space-y-2.5"
        [attr.aria-labelledby]="titleId"
        [attr.data-elicitation-kind]="el.kind"
        [attr.data-elicitation-state]="item().state"
      >
        <div class="flex flex-wrap items-center gap-x-2 gap-y-1 min-w-0">
          <span class="inline-flex items-center gap-1.5 fs-12 font-semibold text-[var(--sy-amber)] shrink-0">
            <app-icon [name]="permissionIcon()" [size]="13" />
            <span [id]="titleId">{{ permissionActionLabel() }}</span>
          </span>
          @if (p?.summary) {
            <span class="text-[var(--sy-text-muted)]">·</span>
            <span class="fs-12 text-[var(--sy-text-secondary)] truncate min-w-0 flex-1" [syTooltip]="p!.summary!" [syTooltipWhenTruncated]="true">{{ p!.summary }}</span>
          } @else {
            <span class="flex-1"></span>
          }
          @if (p?.note) {
            <span class="rounded-full bg-[var(--sy-amber-soft)] px-2 py-0.5 fs-10.5 font-medium text-[var(--sy-amber)] shrink-0">{{ p!.note }}</span>
          }
        </div>

        @if (p?.command) {
          <div class="sy-perm-cmd rounded-[var(--sy-radius-md)] px-3 py-2 font-mono-ide fs-12 leading-relaxed overflow-x-auto select-text">
            <span class="select-none text-[#7a7d87]">$ </span><span class="whitespace-pre-wrap break-all">{{ p!.command }}</span>
            @if (p?.cwd) {
              <div class="mt-1 fs-10.5 text-[#8f9199] truncate" [syTooltip]="p!.cwd!">{{ p!.cwd }}</div>
            }
          </div>
        } @else if (p?.paths?.length) {
          <div class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] px-3 py-2 space-y-0.5 font-mono-ide fs-12 text-[var(--sy-text)] select-text">
            @for (path of p!.paths; track path) {
              <div class="break-all">{{ path }}</div>
            }
          </div>
        } @else if (p?.url) {
          <div class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] px-3 py-2 font-mono-ide fs-12 text-[var(--sy-text)] break-all select-text">
            {{ p!.url }}
          </div>
        } @else {
          <div class="fs-13 font-medium text-[var(--sy-text)] break-words">{{ el.title }}</div>
        }

        @if (el.options?.length) {
          <div class="flex flex-wrap gap-1.5 pt-0.5" role="group" [attr.aria-label]="'Permission: ' + el.title">
            @for (o of el.options; track o.id) {
              <button
                type="button"
                class="sy-btn sy-btn-sm"
                [class.sy-btn-primary]="o.kind === 'allow_once'"
                [class.sy-btn-soft]="o.kind !== 'allow_once' && !isReject(o)"
                [class.sy-btn-danger]="isReject(o)"
                [disabled]="item().state === 'answering'"
                [attr.data-option]="o.id"
                (click)="choose(o)"
              >
                {{ o.label }}
              </button>
            }
          </div>
        }

        @if (item().state === 'answering') {
          <div class="flex min-w-0 items-center gap-2 fs-11.5 text-[var(--sy-text-secondary)]" role="status">
            <span class="sy-spinner shrink-0" style="width: 10px; height: 10px"></span>
            <span class="min-w-0 truncate" [syTooltip]="item().answer" [syTooltipWrap]="true" [syTooltipWhenTruncated]="true">Sending "{{ item().answer }}"…</span>
          </div>
        }
      </section>
    } @else {
      <section
        class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-amber-soft)] ring-1 ring-inset ring-[var(--sy-amber-border)] p-3.5 space-y-3"
        [attr.aria-labelledby]="titleId"
        [attr.data-elicitation-kind]="el.kind"
        [attr.data-elicitation-state]="item().state"
      >
        <div class="flex items-start gap-2.5">
          <span class="mt-0.5 text-[var(--sy-amber)] shrink-0"><app-icon [name]="icon()" [size]="16" /></span>
          <div class="flex-1 min-w-0">
            <div class="fs-10.5 font-semibold uppercase tracking-wide text-[var(--sy-amber)]">{{ kicker() }}</div>
            <h2 [id]="titleId" class="fs-13 font-semibold text-[var(--sy-text)] leading-snug break-words">{{ headline() }}</h2>
            @if (el.detail) {
              <div class="mt-1 fs-12 text-[var(--sy-text-secondary)]">
                <app-markdown-view [content]="el.detail" />
              </div>
            }
          </div>
        </div>

        @if (el.tool_call) {
          <!-- Open: deciding needs the command or diff in view. -->
          <sy-tool-call-card [call]="el.tool_call" [open]="true" />
        }

        @if (el.kind === 'auth') {
          <sy-relogin-help [relogin]="relogin()" [workerId]="workerId()" [accountId]="accountId()" />
        }

        @if (el.options?.length) {
          <div class="flex flex-wrap gap-1.5" role="group" [attr.aria-label]="'Answer: ' + el.title">
            @for (o of el.options; track o.id) {
              <button
                type="button"
                class="sy-btn sy-btn-sm"
                [class.sy-btn-primary]="o.kind === 'allow_once' || (el.kind === 'question' && $first)"
                [class.sy-btn-soft]="o.kind !== 'allow_once' && !isReject(o) && !(el.kind === 'question' && $first)"
                [class.sy-btn-danger]="isReject(o)"
                [disabled]="item().state === 'answering'"
                [attr.data-option]="o.id"
                (click)="choose(o)"
              >
                {{ o.label }}
              </button>
            }
          </div>
        }

        @if (el.allow_text) {
          <form class="flex items-center gap-1.5" (submit)="$event.preventDefault(); sendText()">
            <label class="sy-sr-only" [attr.for]="textId">Your answer</label>
            <input
              [id]="textId"
              type="text"
              data-testid="elicitation-text"
              class="flex-1 min-w-0 h-8 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] px-3 fs-12.5 text-[var(--sy-text)] placeholder-[var(--sy-field-placeholder)] outline-none focus-visible:bg-[var(--sy-focus-bg)]"
              placeholder="Type an answer…"
              [value]="text()"
              (input)="text.set($any($event.target).value)"
              [disabled]="item().state === 'answering'"
            />
            <button type="submit" class="sy-btn sy-btn-sm sy-btn-soft" [disabled]="!text().trim() || item().state === 'answering'">Send</button>
          </form>
        }

        @if (item().state === 'answering') {
          <div class="flex min-w-0 items-center gap-2 fs-11.5 text-[var(--sy-text-secondary)]" role="status">
            <span class="sy-spinner shrink-0" style="width: 10px; height: 10px"></span>
            <span class="min-w-0 truncate" [syTooltip]="item().answer" [syTooltipWrap]="true" [syTooltipWhenTruncated]="true">Sending "{{ item().answer }}"…</span>
          </div>
        }
      </section>
    }
  `,
})
export class ElicitationCardComponent {
  readonly item = input.required<ElicitationItem>();
  /** For auth elicitations: who and where. */
  readonly accountLabel = input('');
  readonly relogin = input<AgentRelogin | undefined>(undefined);
  readonly workerId = input('');
  readonly accountId = input('');
  readonly answer = output<ElicitationAnswer>();

  readonly text = signal('');
  private readonly questions = inject(QuestionsStore);
  /** The hub question this card shows, while it is pending (or just answered here). */
  readonly linked = computed(() => {
    const q = this.questions.question(this.item().elicitation.question_id);
    if (!q) return null;
    return isPending(q) || this.item().state === 'pending' || this.item().state === 'answering' ? q : null;
  });
  private static n = 0;
  private readonly uid = ++ElicitationCardComponent.n;
  readonly titleId = `sy-elicit-title-${this.uid}`;
  readonly textId = `sy-elicit-text-${this.uid}`;

  readonly icon = computed(() => {
    switch (this.item().elicitation.kind) {
      case 'permission':
        return 'hand';
      case 'auth':
        return 'key';
      default:
        return 'question';
    }
  });
  readonly kicker = computed(() => {
    switch (this.item().elicitation.kind) {
      case 'permission':
        return 'Permission needed';
      case 'auth':
        return 'Sign-in needed';
      default:
        return 'Question';
    }
  });
  readonly headline = computed(() => {
    const el = this.item().elicitation;
    if (el.kind === 'auth') return `${this.accountLabel() || 'This account'} needs you to sign in again`;
    return el.title;
  });

  readonly permissionIcon = computed(() => {
    switch (this.item().elicitation.permission?.action) {
      case 'run':
        return 'shell';
      case 'edit':
        return 'file-edit';
      case 'read':
        return 'file';
      case 'fetch':
        return 'globe';
      default:
        return 'hand';
    }
  });
  readonly permissionActionLabel = computed(() => {
    switch (this.item().elicitation.permission?.action) {
      case 'run':
        return 'Allow command';
      case 'edit':
        return 'Allow file edit';
      case 'read':
        return 'Allow file read';
      case 'fetch':
        return 'Allow request';
      default:
        return 'Allow tool';
    }
  });

  isReject(o: AgentElicitationOption): boolean {
    return (o.kind ?? '').startsWith('reject') || /^(deny|reject)/i.test(o.label);
  }

  choose(o: AgentElicitationOption): void {
    this.answer.emit({ elicitationId: this.item().elicitation.id, optionId: o.id, label: o.label });
  }

  sendText(): void {
    const t = this.text().trim();
    if (!t) return;
    this.answer.emit({ elicitationId: this.item().elicitation.id, text: t, label: t });
    this.text.set('');
  }
}
