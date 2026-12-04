import { ChangeDetectionStrategy, Component, ElementRef, computed, inject, input, signal } from '@angular/core';
import { QuestionOption, QuestionRef, QuestionView, isPending } from '../../core/models/question.models';
import { QuestionsStore } from '../../core/state/questions.store';
import {
  answerLabel,
  formatSince,
  graceCountdown,
  graceCountdownLabel,
  hasProposalReview,
  isAutoPermissionDelegation,
  isOrchestratorEscalated,
  isSnoozed,
  orchestratorEscalationReason,
  proposalChoiceLabel,
  questionEscalationReason,
  sentMessage,
} from '../../core/state/questions-logic';
import { IconComponent } from '../../shared/icon.component';
import { MarkdownViewComponent } from '../../shared/markdown-view.component';
import { PopoverComponent, PopoverTriggerDirective } from '../../shared/popover.component';
import { TooltipDirective } from '../../shared/tooltip.directive';
import { DisplayIdPipe } from '../../shared/display-id.pipe';

/**
 * One question (PRD §5.8b): who asks and what is waiting, the question, its CONTEXT · WHY
 * NOW, reference cards, the options with what each one does (the recommendation marked),
 * Other… free text, Ask about this, Let the orchestrator decide and Snooze. Answering
 * shows the receipt; nothing is dismissed until it is answered. Used in the Questions
 * panel and inline in the asking chat (`compact`).
 */
@Component({
  selector: 'sy-question-card',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [DisplayIdPipe, IconComponent, MarkdownViewComponent, TooltipDirective, PopoverComponent, PopoverTriggerDirective],
  host: { class: 'block' },
  template: `
    @let q = question();
    <article
      class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-2)] p-4 space-y-3.5"
      [class.ring-1]="pending()"
      [class.ring-[var(--sy-amber-border)]]="pending()"
      [class.sy-dec-arrived]="arrived() && !escalated()"
      [class.sy-dec-escalated]="escalated()"
      [attr.data-attention]="escalated() ? 'escalated' : arrived() ? 'arrived' : null"
      data-testid="question-card"
      [attr.data-question]="q.sid"
      [attr.data-status]="q.status"
      [attr.aria-labelledby]="titleId"
    >
      @if (!compact()) {
        <header class="flex flex-wrap items-center gap-x-2 gap-y-1 fs-11.5 text-[var(--sy-text-muted)]">
          <span class="inline-flex items-center gap-1.5 text-[var(--sy-text-secondary)]">
            <app-icon [name]="q.orchestrator ? 'orchestrator' : q.agent || 'question'" [size]="13" />
            <span class="font-medium">{{ q.orchestrator ? 'Orchestrator' : agentName() }}</span>
          </span>
          @if (q.chat_title) {
            <span>·</span><span class="truncate max-w-[220px]" [syTooltip]="q.chat_sid || ''">{{ q.chat_title }}</span>
          }
          @if (q.machine_name) {
            <span>·</span><span>{{ q.machine_name }}</span>
          }
          @if (q.account_label && q.account_label !== q.agent) {
            <span>·</span><span>{{ q.account_label }}</span>
          }
          <span class="flex-1"></span>
          @if (pending()) {
            <span class="inline-flex items-center gap-1 text-[var(--sy-amber)]" data-testid="question-blocked">
              <app-icon name="clock" [size]="11" />
              blocked {{ blockedFor() }}
            </span>
          }
        </header>
      }

      <div class="space-y-1">
        <div class="flex items-center gap-1.5 fs-10.5 font-semibold uppercase tracking-wide text-[var(--sy-amber)]">
          <app-icon [name]="q.kind === 'permission' ? 'hand' : 'question'" [size]="12" />
          {{ q.kind === 'permission' ? 'Permission needed' : q.source === 'prose' ? 'Replied with a question' : 'Question' }}
          <span class="font-mono-ide normal-case tracking-normal text-[var(--sy-text-muted)]">{{ q.sid | displayId }}</span>
          @if (q.ask_count > 1) {
            <span class="normal-case tracking-normal font-normal text-[var(--sy-text-muted)]" syTooltip="The agent asked this again; it's the same question">asked {{ q.ask_count }}×</span>
          }
          @if (snoozed()) {
            <span class="normal-case tracking-normal font-normal text-[var(--sy-text-muted)]">· snoozed</span>
          }
        </div>
        <h2 [id]="titleId" class="fs-15 font-semibold leading-snug text-[var(--sy-text)]" data-testid="question-title">{{ q.prompt }}</h2>
        @if (isHighImpact() || isHardToReverse() || waiting().length) {
          <div class="flex flex-wrap items-center gap-1.5 pt-0.5" data-testid="question-metadata-pills">
            @if (isHighImpact()) {
              <span class="inline-flex items-center rounded-full bg-[var(--sy-amber-soft)] px-2 py-0.5 fs-10.5 font-medium text-[var(--sy-amber)]" data-testid="question-impact-badge">High impact</span>
            }
            @if (isHardToReverse()) {
              <span class="inline-flex items-center rounded-full bg-[var(--sy-red-soft)] px-2 py-0.5 fs-10.5 font-medium text-[var(--sy-red)]" data-testid="question-reversibility-badge">Hard to reverse</span>
            }
            @if (waiting().length) {
              <span class="inline-flex items-center rounded-full bg-[var(--sy-raised)] px-2 py-0.5 fs-10.5 font-medium text-[var(--sy-text-secondary)]" data-testid="question-blocks-badge">Blocks {{ waiting().length }}</span>
            }
          </div>
        }
        @if (waiting().length) {
          <p class="fs-11.5 text-[var(--sy-text-muted)]" data-testid="question-waiting">Waiting: {{ waiting().join(' · ') }}</p>
        }
      </div>

      @if (q.context || q.why_now) {
        <section class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] px-3 py-2.5 space-y-2 fs-12.5 text-[var(--sy-text-secondary)]" data-testid="question-context">
          <div class="fs-10 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">Context · Why now</div>
          @if (q.context) {
            <app-markdown-view [content]="q.context" />
          }
          @if (q.why_now) {
            <div class="flex gap-1.5"><span class="shrink-0 font-medium text-[var(--sy-text)]">Why now:</span><app-markdown-view [content]="q.why_now" /></div>
          }
        </section>
      }

      @if (refs().length) {
        <ul class="flex flex-wrap gap-1.5" data-testid="question-refs" aria-label="References">
          @for (r of refs(); track r.kind + r.ref) {
            <li class="max-w-full">
              <button
                type="button"
                class="sy-btn sy-btn-sm max-w-full !h-auto min-h-[max(26px,var(--sy-hit))] py-1 text-left"
                [class.sy-btn-soft]="r.resolved"
                [attr.aria-expanded]="openRef() === r.ref"
                [attr.data-ref]="r.ref"
                (click)="openRef.set(openRef() === r.ref ? '' : r.ref)"
              >
                <app-icon [name]="refIcon(r)" [size]="11" />
                <span class="font-mono-ide">{{ r.ref }}</span>
                @if (r.title && r.title !== r.ref) {
                  <span class="truncate max-w-[240px]">{{ r.title }}</span>
                }
                @if (r.status) {
                  <span class="fs-10 text-[var(--sy-text-secondary)]">{{ r.status }}</span>
                }
              </button>
              @if (openRef() === r.ref && (r.excerpt || r.url)) {
                <div class="mt-1 max-w-[440px] rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-3)] px-2.5 py-2 fs-11.5 text-[var(--sy-text-secondary)]" data-testid="question-ref-detail">
                  {{ r.excerpt }}
                  @if (r.url) {
                    <a class="block mt-1 text-[var(--sy-blue)] underline" [href]="r.url" target="_blank" rel="noopener">Open</a>
                  }
                </div>
              }
            </li>
          }
        </ul>
      }

      @if (q.hard_stop && pending()) {
        <div
          class="flex items-start gap-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-raised)] px-3 py-2 fs-12 text-[var(--sy-text-secondary)]"
          data-testid="question-hard-stop"
          role="status"
        >
          <span class="mt-0.5 shrink-0 text-[var(--sy-text-muted)]"><app-icon name="lock" [size]="13" /></span>
          <span class="min-w-0">
            <span class="font-medium text-[var(--sy-text)]">Manual approval required</span>
            @if (q.hard_stop_reason) {
              <span> · {{ q.hard_stop_reason }}</span>
            }
          </span>
        </div>
      }

      @if (orchestratorEscalated()) {
        <div
          class="sy-escalated-banner flex items-start gap-2 rounded-[var(--sy-radius-md)] px-3 py-2.5 fs-12 text-[var(--sy-text)]"
          data-testid="question-escalated-banner"
          role="status"
        >
          <span class="mt-0.5 shrink-0 text-[var(--sy-violet)]"><app-icon name="orchestrator" [size]="14" /></span>
          <span class="min-w-0 leading-relaxed">
            <span class="font-semibold text-[var(--sy-violet)]">Orchestrator escalated to you</span>
            @if (orchestratorEscalationReason(); as reason) {
              <span>: {{ reason }}</span>
            }
          </span>
        </div>
      }

      @if (hasProposal()) {
        @let d = q.delegation!;
        <section
          class="sy-proposal-card rounded-[var(--sy-radius-md)] px-3.5 py-3 space-y-3"
          data-testid="question-proposal-card"
          role="region"
          [attr.aria-label]="proposalHeading()"
        >
          <header class="flex flex-wrap items-center justify-between gap-2">
            <span class="inline-flex items-center gap-1.5 fs-11 font-semibold uppercase tracking-wider text-[var(--sy-violet)]" data-testid="question-proposal-heading">
              <app-icon name="orchestrator" [size]="13" />
              {{ proposalHeading() }}
            </span>
            @if (graceHeld()) {
              <span class="rounded-full bg-[var(--sy-violet-soft)] px-2 py-0.5 fs-10 font-semibold text-[var(--sy-violet)]" data-testid="question-proposal-held-pill">
                Held
              </span>
            }
          </header>

          <div class="rounded-[var(--sy-radius-sm)] bg-[var(--sy-surface-card)] px-3 py-2.5 space-y-1.5">
            @if (proposalChoice(); as choice) {
              <div class="fs-13.5 font-semibold text-[var(--sy-text)] leading-snug" data-testid="question-proposal-choice">
                {{ choice }}
              </div>
            }
            @if (d.rationale) {
              <div class="space-y-0.5" data-testid="question-proposal-rationale">
                <div class="fs-10 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">Rationale</div>
                <p class="m-0 fs-12.5 leading-relaxed text-[var(--sy-text-secondary)] whitespace-pre-wrap">{{ d.rationale }}</p>
              </div>
            }
          </div>

          @if (grace(); as g) {
            <div class="space-y-1.5" data-testid="question-grace-countdown">
              <div class="flex items-center justify-between gap-2 fs-11.5">
                <span
                  class="font-mono-ide font-medium"
                  [class.text-[var(--sy-red)]]="g.urgent && !graceHeld()"
                  [class.text-[var(--sy-violet)]]="graceHeld()"
                  [class.text-[var(--sy-amber)]]="!g.urgent && !graceHeld()"
                  data-testid="question-grace-label"
                >
                  {{ graceLabel() }}
                </span>
              </div>
              <div
                class="sy-grace-bar"
                [class.sy-grace-bar-track-held]="graceHeld()"
                role="progressbar"
                aria-label="Time remaining before auto-answer"
                aria-valuemin="0"
                aria-valuemax="100"
                [attr.aria-valuenow]="gracePercentRounded()"
                data-testid="question-grace-bar"
              >
                <div
                  class="sy-grace-bar-fill"
                  [class.sy-grace-bar-urgent]="g.urgent && !graceHeld()"
                  [class.sy-grace-bar-held]="graceHeld()"
                  [style.width.%]="g.percent"
                ></div>
              </div>
            </div>
          }

          <div class="flex flex-wrap items-center gap-1.5" data-testid="question-proposal-actions">
            <button
              type="button"
              class="sy-btn sy-btn-sm sy-btn-primary"
              data-testid="question-accept-now"
              [disabled]="store.isBusy(q.id)"
              (click)="acceptProposal()"
              syTooltip="Commit this proposed answer immediately"
            >
              <app-icon name="check" [size]="12" />
              Accept now
            </button>
            @if (grace()) {
              <button
                type="button"
                class="sy-btn sy-btn-sm sy-btn-soft"
                data-testid="question-hold"
                [disabled]="store.isBusy(q.id)"
                [attr.aria-pressed]="graceHeld()"
                (click)="store.toggleGraceHold(q.id)"
                syTooltip="Pause or resume the auto-answer countdown while you review"
              >
                {{ graceHeld() ? 'Resume' : 'Hold' }}
              </button>
            }
            <button
              type="button"
              class="sy-btn sy-btn-sm"
              data-testid="question-veto-toggle"
              [attr.aria-expanded]="vetoOpen()"
              [disabled]="store.isBusy(q.id)"
              (click)="toggleVeto()"
              syTooltip="Pick another option or write a custom answer to override this proposal"
            >
              {{ vetoOpen() ? 'Hide options' : 'Veto / Choose differently' }}
            </button>
          </div>
        </section>
      } @else if (delegationText(); as d) {
        <div
          class="rounded-[var(--sy-radius-md)] px-3 py-2 space-y-2 fs-12 text-[var(--sy-text)]"
          [class.bg-[var(--sy-amber-soft)]]="isAutoPermission() && !graceHeld()"
          [class.bg-[var(--sy-violet-soft)]]="!isAutoPermission() || graceHeld()"
          data-testid="question-delegation"
          role="status"
        >
          <p class="m-0 flex items-start gap-1.5">
            <app-icon [name]="isAutoPermission() ? 'clock' : 'orchestrator'" [size]="13" />
            <span>{{ d }}</span>
          </p>
          @if (grace(); as g) {
            <div class="space-y-1.5" data-testid="question-grace-countdown">
              <div class="flex items-center justify-between gap-2 fs-11.5">
                <span
                  class="font-mono-ide font-medium"
                  [class.text-[var(--sy-red)]]="g.urgent && !graceHeld()"
                  [class.text-[var(--sy-violet)]]="graceHeld()"
                  [class.text-[var(--sy-amber)]]="!g.urgent && !graceHeld()"
                  data-testid="question-grace-label"
                >
                  {{ graceLabel() }}
                </span>
                <button
                  type="button"
                  class="sy-btn sy-btn-sm sy-btn-soft"
                  data-testid="question-hold"
                  [disabled]="store.isBusy(q.id)"
                  [attr.aria-pressed]="graceHeld()"
                  (click)="store.toggleGraceHold(q.id)"
                  [syTooltip]="isAutoPermission() ? 'Pause or resume the auto-approval countdown while you review' : 'Pause or resume the auto-answer countdown while you review'"
                >
                  {{ graceHeld() ? 'Resume' : 'Hold' }}
                </button>
              </div>
              <div
                class="sy-grace-bar"
                [class.sy-grace-bar-track-held]="graceHeld()"
                role="progressbar"
                [attr.aria-label]="isAutoPermission() ? 'Time remaining before auto-approval' : 'Time remaining before auto-answer'"
                aria-valuemin="0"
                aria-valuemax="100"
                [attr.aria-valuenow]="gracePercentRounded()"
                data-testid="question-grace-bar"
              >
                <div
                  class="sy-grace-bar-fill"
                  [class.sy-grace-bar-urgent]="g.urgent && !graceHeld()"
                  [class.sy-grace-bar-held]="graceHeld()"
                  [style.width.%]="g.percent"
                ></div>
              </div>
            </div>
          }
        </div>
      }

      @if (showOptionsSection()) {
        @if (hasProposal() && vetoOpen()) {
          <div class="fs-11.5 font-medium text-[var(--sy-text-secondary)]" data-testid="question-veto-picker">
            Choose a different option or type a custom answer to veto the proposal:
          </div>
        }

        @if (q.options?.length) {
          <div class="space-y-1.5" role="group" [attr.aria-label]="'Answer: ' + q.prompt">
            @for (o of q.options; track o.id; let i = $index) {
              <button
                type="button"
                class="sy-focusable sy-hit w-full text-left rounded-[var(--sy-radius-md)] px-3 py-2 transition-colors duration-100 hover:bg-[var(--sy-raised-strong)] disabled:opacity-50 disabled:hover:bg-transparent"
                [class.bg-[var(--sy-violet-soft)]]="proposedOption(o)"
                [class.bg-[var(--sy-green-soft)]]="o.recommended && !proposedOption(o)"
                [class.bg-[var(--sy-raised)]]="!o.recommended && !proposedOption(o)"
                [class.ring-1]="proposedOption(o) && !chosen(o)"
                [class.ring-[var(--sy-violet)]]="proposedOption(o) && !chosen(o)"
                [class.ring-2]="chosen(o)"
                [class.ring-[var(--sy-blue)]]="chosen(o)"
                [disabled]="!canAnswer() || store.isBusy(q.id)"
                [attr.data-option]="o.id"
                [attr.data-proposed]="proposedOption(o) ? 'true' : null"
                [attr.data-testid]="'question-option-' + o.id"
                (click)="choose(o)"
              >
                <span class="flex flex-wrap items-center gap-2">
                  @if (i < 9 && !compact()) {
                    <span class="sy-kbd">{{ i + 1 }}</span>
                  }
                  <span class="fs-13 font-medium text-[var(--sy-text)]">{{ o.label }}</span>
                  @if (proposedOption(o)) {
                    <span class="rounded-full bg-[var(--sy-violet-soft)] px-1.5 py-px fs-10 font-semibold text-[var(--sy-violet)]" data-testid="question-option-proposed-badge">{{ proposalOptionBadge() }}</span>
                  }
                  @if (o.recommended) {
                    <span class="rounded-full bg-[var(--sy-green-soft)] px-1.5 py-px fs-10 font-semibold text-[var(--sy-green)]">Recommended</span>
                  }
                </span>
                @if (o.consequence) {
                  <span class="mt-0.5 block fs-11.5 text-[var(--sy-text-secondary)]">{{ o.consequence }}</span>
                }
                @if (o.recommended && q.rationale) {
                  <span class="mt-0.5 block fs-11.5 text-[var(--sy-green)]/90">Why: {{ q.rationale }}</span>
                }
              </button>
            }
          </div>
        }

        @if (q.allow_text || !q.options?.length) {
          @if (otherOpen() || !q.options?.length || (hasProposal() && vetoOpen())) {
            <form class="flex items-center gap-1.5" (submit)="$event.preventDefault(); sendText()">
              <label class="sy-sr-only" [attr.for]="textId">Your answer</label>
              <input
                [id]="textId"
                type="text"
                data-testid="question-other-input"
                class="sy-field flex-1 min-w-0 h-8 fs-12.5"
                placeholder="Type your own answer…"
                [value]="text()"
                (input)="text.set($any($event.target).value)"
                [disabled]="!canAnswer() || store.isBusy(q.id)"
              />
              <button type="submit" class="sy-btn sy-btn-sm sy-btn-soft" data-testid="question-other-send" [disabled]="!text().trim() || !canAnswer() || store.isBusy(q.id)">Send</button>
            </form>
          }
        }
      }

      @if (pending() || canAnswer()) {
        <div class="flex flex-wrap items-center gap-1" data-testid="question-actions">
          @if (q.allow_text && q.options?.length && !otherOpen() && !hasProposal()) {
            <button type="button" class="sy-btn sy-btn-sm" data-testid="question-other" (click)="otherOpen.set(true)">Other…</button>
          }
          <button type="button" class="sy-btn sy-btn-sm" data-testid="question-ask" (click)="askAbout()" syTooltip="Ask the agent (a read-only copy of it) about this first (?)">
            <app-icon name="question" [size]="12" />
            Ask about this
          </button>
          @if (q.status === 'open') {
            <button type="button" class="sy-btn sy-btn-sm" data-testid="question-delegate" [disabled]="store.isBusy(q.id)" (click)="store.delegate(q)" syTooltip="The orchestrator decides and tells you why; you can override it (o)">
              <app-icon name="orchestrator" [size]="12" />
              Let the orchestrator decide
            </button>
          }
          @if (pending()) {
            <sy-popover label="Snooze" placement="bottom-start" [(open)]="snoozeOpen">
              <button syPopoverTrigger type="button" class="sy-btn sy-btn-sm" data-testid="question-snooze">
                <app-icon name="clock" [size]="12" />
                {{ snoozed() ? 'Snoozed' : 'Snooze' }}
              </button>
              @for (s of snoozeChoices; track s.minutes) {
                <button role="menuitem" type="button" class="sy-menu-item" [attr.data-snooze]="s.minutes" (click)="store.snooze(q, s.minutes)">{{ s.label }}</button>
              }
            </sy-popover>
          }
          @if ((q.source === 'prose' || (q.source === 'ask_user' && q.abandoned)) && pending()) {
            <button
              type="button"
              class="sy-btn sy-btn-sm"
              data-testid="question-dismiss"
              [disabled]="store.isBusy(q.id)"
              (click)="store.dismiss(q)"
              syTooltip="Clear this from Decisions without sending a message to the agent"
            >
              {{ q.source === 'prose' ? 'Not waiting on me' : 'Dismiss' }}
            </button>
          }
          @if (compact()) {
            <span class="flex-1"></span>
            <button type="button" class="sy-btn sy-btn-sm" data-testid="question-open-queue" (click)="store.open(q.id)">Open in Decisions</button>
          }
        </div>
      }

      @if (canRevert()) {
        <div class="rounded-[var(--sy-radius-md)] bg-[var(--sy-raised)] px-3 py-2 space-y-2 fs-12" data-testid="question-checkpoint-bar">
          <div class="flex flex-wrap items-center justify-between gap-2">
            <span class="text-[var(--sy-text-secondary)]">
              <span class="font-medium text-[var(--sy-text)]">Override (roll forward)</span>
              <span> · pick an option above to send a correction note</span>
              @if (checkpointShortSha()) {
                <span class="font-mono-ide fs-11 text-[var(--sy-text-muted)]"> · checkpoint {{ checkpointShortSha() }}</span>
              }
            </span>
            @if (!revertConfirmOpen()) {
              <button
                type="button"
                class="sy-btn sy-btn-sm"
                data-testid="question-revert-open"
                [disabled]="store.isBusy(q.id)"
                (click)="revertConfirmOpen.set(true)"
                syTooltip="Reset the worktree to the pre-decision git snapshot and re-run with your answer"
              >
                <app-icon name="refresh" [size]="12" />
                Revert to checkpoint &amp; re-run
              </button>
            }
          </div>
          @if (revertConfirmOpen()) {
            <div class="rounded-[var(--sy-radius-sm)] bg-[var(--sy-surface-card)] px-2.5 py-2 space-y-2" data-testid="question-revert-confirm" role="alertdialog" aria-label="Confirm revert to checkpoint">
              <p class="m-0 fs-11.5 text-[var(--sy-text-secondary)]">
                Reset worktree to pre-decision checkpoint
                @if (checkpointShortSha()) {
                  <span class="font-mono-ide text-[var(--sy-text)]">{{ checkpointShortSha() }}</span>
                }
                (discards post-decision changes) and re-run with:
              </p>
              @if (q.options?.length) {
                <div class="flex flex-wrap gap-1.5">
                  @for (o of q.options; track o.id) {
                    <button
                      type="button"
                      class="sy-btn sy-btn-sm sy-btn-soft"
                      [attr.data-testid]="'question-revert-option-' + o.id"
                      [disabled]="store.isBusy(q.id)"
                      (click)="revertWithOption(o)"
                    >
                      Revert &amp; pick “{{ o.label }}”
                    </button>
                  }
                </div>
              }
              @if (q.allow_text || !q.options?.length) {
                <form class="flex items-center gap-1.5" (submit)="$event.preventDefault(); revertWithText()">
                  <input
                    type="text"
                    class="sy-field flex-1 min-w-0 h-7 fs-12"
                    data-testid="question-revert-input"
                    placeholder="Type replacement answer to revert &amp; re-run…"
                    [value]="revertText()"
                    (input)="revertText.set($any($event.target).value)"
                    [disabled]="store.isBusy(q.id)"
                  />
                  <button
                    type="submit"
                    class="sy-btn sy-btn-sm sy-btn-soft"
                    data-testid="question-revert-send"
                    [disabled]="!revertText().trim() || store.isBusy(q.id)"
                  >
                    Revert &amp; re-run
                  </button>
                </form>
              }
              <div class="flex justify-end">
                <button type="button" class="sy-btn sy-btn-sm" data-testid="question-revert-cancel" (click)="revertConfirmOpen.set(false)">Cancel</button>
              </div>
            </div>
          }
        </div>
      }

      @if (q.answer && !pending()) {
        <p class="flex items-start gap-1.5 fs-12 text-[var(--sy-green)]" data-testid="question-receipt" role="status">
          <app-icon name="check" [size]="13" />
          <span>{{ receipt() }}</span>
        </p>
      } @else if (!pending()) {
        <p class="fs-12 text-[var(--sy-text-muted)]" data-testid="question-receipt">{{ closedText() }}</p>
      }
    </article>
  `,
  styles: `
    .sy-proposal-card {
      background: color-mix(in srgb, var(--sy-violet-soft) 72%, var(--sy-surface-2));
      border: 1px solid color-mix(in srgb, var(--sy-violet) 42%, transparent);
    }
    .sy-escalated-banner {
      background: color-mix(in srgb, var(--sy-violet-soft) 65%, var(--sy-surface-2));
      border: 1px solid color-mix(in srgb, var(--sy-violet) 32%, transparent);
    }
  `,
})
export class QuestionCardComponent {
  private readonly host: ElementRef<HTMLElement> = inject(ElementRef);
  readonly store = inject(QuestionsStore);
  readonly question = input.required<QuestionView>();
  /** Inline in the asking chat: no asker header, no key hints. */
  readonly compact = input(false);

  readonly text = signal('');
  readonly otherOpen = signal(false);
  private readonly vetoQuestionId = signal<string | null>(null);
  readonly revertConfirmOpen = signal(false);
  readonly revertText = signal('');
  readonly openRef = signal('');
  snoozeOpen = false;
  readonly snoozeChoices = [
    { minutes: 15, label: 'For 15 minutes' },
    { minutes: 60, label: 'For 1 hour' },
    { minutes: 240, label: 'For 4 hours' },
    { minutes: 0, label: 'Unsnooze' },
  ];

  private static n = 0;
  private readonly uid = ++QuestionCardComponent.n;
  readonly titleId = `sy-question-title-${this.uid}`;
  readonly textId = `sy-question-text-${this.uid}`;

  readonly pending = computed(() => isPending(this.question()));
  readonly canAnswer = computed(() => this.store.canAnswer(this.question()));
  readonly canRevert = computed(() => !this.pending() && this.canAnswer() && !!this.question().checkpoint_ref);
  readonly checkpointShortSha = computed(() => {
    const sha = this.question().checkpoint_sha?.trim() ?? '';
    return sha.length > 10 ? sha.slice(0, 10) : sha;
  });
  readonly snoozed = computed(() => isSnoozed(this.question(), this.store.now()));
  readonly blockedFor = computed(() => formatSince(this.question().blocked_since, this.store.now()));
  readonly arrived = computed(() => this.store.isRecentlyArrived(this.question().id));
  readonly graceHeld = computed(() => !!this.question().delegation?.held_at);
  readonly grace = computed(() => graceCountdown(this.question(), this.store.now()));
  readonly isAutoPermission = computed(() => isAutoPermissionDelegation(this.question()));
  readonly hasProposal = computed(() => hasProposalReview(this.question()));
  readonly vetoOpen = computed(() => this.vetoQuestionId() === this.question().id);
  readonly showOptionsSection = computed(() => !this.hasProposal() || this.vetoOpen());
  readonly proposalChoice = computed(() => proposalChoiceLabel(this.question().delegation));
  readonly proposalSource = computed<'orchestrator' | 'recommendation'>(() =>
    this.question().delegation?.source === 'recommendation' ? 'recommendation' : 'orchestrator',
  );
  readonly proposalHeading = computed(() =>
    this.proposalSource() === 'recommendation' ? "Autopilot's Proposed Answer" : "Orchestrator's Proposed Answer",
  );
  readonly proposalOptionBadge = computed(() =>
    this.proposalSource() === 'recommendation' ? 'Proposed' : "Orchestrator's choice",
  );
  readonly orchestratorEscalated = computed(() => isOrchestratorEscalated(this.question()));
  readonly orchestratorEscalationReason = computed(() => orchestratorEscalationReason(this.question()));
  readonly graceLabel = computed(() => {
    const g = this.grace();
    return g ? graceCountdownLabel(this.question(), g) : '';
  });
  readonly gracePercentRounded = computed(() => Math.round(this.grace()?.percent ?? 0));
  readonly escalated = computed(
    () => questionEscalationReason(this.question(), this.store.now(), this.graceHeld()) !== null,
  );
  readonly refs = computed(() => this.question().refs ?? []);
  readonly agentName = computed(() => {
    const a = this.question().agent || 'agent';
    return a.charAt(0).toUpperCase() + a.slice(1);
  });
  readonly waiting = computed(() => this.question().blocks ?? []);
  readonly isHighImpact = computed(() => (this.question().impact ?? '').trim().toLowerCase() === 'high');
  readonly isHardToReverse = computed(() => (this.question().reversibility ?? '').trim().toLowerCase() === 'hard_to_reverse');
  readonly receipt = computed(() => {
    const q = this.question();
    const base = sentMessage(q);
    if ((q.answer?.by?.actor === 'orchestrator' || q.answer?.by?.actor === 'system') && q.delegation?.rationale) {
      return `${base}. Reason: ${q.delegation.rationale}`;
    }
    return base;
  });
  readonly closedText = computed(() => {
    switch (this.question().status) {
      case 'cancelled':
        return 'Cancelled: the turn was stopped.';
      case 'expired':
        return 'No longer needed: the agent moved on.';
      case 'dismissed':
        return 'Dismissed: not waiting on you.';
    }
    return '';
  });
  readonly delegationText = computed(() => {
    const q = this.question();
    const d = q.delegation;
    if (!d) return '';
    const choice = d.label || d.text;
    switch (d.state) {
      case 'pending':
        return d.sent_at ? 'The orchestrator is deciding…' : 'Waiting for the orchestrator to finish its current turn…';
      case 'decided': {
        const g = this.grace();
        const secs = g ? g.remainingSeconds : 0;
        const who =
          d.source === 'auto_permission'
            ? 'Auto mode will approve'
            : d.source === 'recommendation'
              ? 'Autopilot picked the recommended option'
              : 'The orchestrator chose';
        if (d.held_at) {
          return `${who} “${choice}” (timer held with ${secs}s left); pick another option or Resume.`;
        }
        return `${who} “${choice}”${d.rationale ? `: ${d.rationale}` : ''} It goes to the agent${secs ? ` in about ${secs}s` : ' shortly'}; pick another option to override.`;
      }
      case 'failed':
        return d.note || 'The orchestrator could not decide; the question is back with you.';
      case 'overridden': {
        const whose =
          d.source === 'auto_permission'
            ? 'the auto-approval'
            : d.source === 'recommendation'
              ? 'the auto-selected choice'
              : "the orchestrator's choice";
        return `You overrode ${whose}${choice ? ` (“${choice}”)` : ''}.`;
      }
    }
    return '';
  });

  chosen(o: QuestionOption): boolean {
    const a = this.question().answer;
    return !!a && a.option_id === o.id && !isPending(this.question());
  }

  proposedOption(o: QuestionOption): boolean {
    const d = this.question().delegation;
    if (!this.hasProposal() || !d) return false;
    if (d.option_id && d.option_id === o.id) return true;
    return !d.option_id && !!d.label && d.label.toLowerCase() === o.label.toLowerCase();
  }

  acceptProposal(): void {
    void this.store.accept(this.question());
  }

  toggleVeto(): void {
    const q = this.question();
    if (this.vetoOpen()) {
      this.vetoQuestionId.set(null);
      return;
    }
    this.vetoQuestionId.set(q.id);
    if (q.allow_text) this.otherOpen.set(true);
    queueMicrotask(() => {
      const el = this.host.nativeElement;
      const altOption = el.querySelector<HTMLButtonElement>(
        '[data-testid^="question-option-"]:not([data-proposed="true"]):not(:disabled)',
      );
      if (altOption) {
        altOption.focus();
        return;
      }
      const input = el.querySelector<HTMLInputElement>('[data-testid="question-other-input"]:not(:disabled)');
      if (input) {
        input.focus();
        return;
      }
      const anyOption = el.querySelector<HTMLButtonElement>('[data-testid^="question-option-"]:not(:disabled)');
      anyOption?.focus();
    });
  }

  refIcon(r: QuestionRef): string {
    switch (r.kind) {
      case 'ticket':
        return 'list-todo';
      case 'pr':
        return 'git-branch';
      case 'file':
        return 'file';
      case 'machine':
        return 'server';
      case 'question':
        return 'question';
      default:
        return 'tasks';
    }
  }

  choose(o: QuestionOption): void {
    void this.store.answer(this.question(), { option_id: o.id });
  }

  sendText(): void {
    const t = this.text().trim();
    if (!t) return;
    void this.store.answer(this.question(), { text: t }).then((ok) => {
      if (ok) this.text.set('');
    });
  }

  revertWithOption(o: QuestionOption): void {
    void this.store.revert(this.question(), { option_id: o.id }).then((ok) => {
      if (ok) this.revertConfirmOpen.set(false);
    });
  }

  revertWithText(): void {
    const t = this.revertText().trim();
    if (!t) return;
    void this.store.revert(this.question(), { text: t }).then((ok) => {
      if (ok) {
        this.revertText.set('');
        this.revertConfirmOpen.set(false);
      }
    });
  }

  askAbout(): void {
    const q = this.question();
    if (!this.store.panelOpen() || this.store.selectedId() !== q.id) this.store.open(q.id);
    this.store.threadOpen.set(true);
  }

  protected readonly answerLabel = answerLabel;
}
