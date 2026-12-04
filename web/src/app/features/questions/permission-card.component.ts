import { ChangeDetectionStrategy, Component, computed, inject, input, signal } from '@angular/core';
import { QuestionOption, QuestionView, isPending } from '../../core/models/question.models';
import { QuestionsStore } from '../../core/state/questions.store';
import {
  formatSince,
  graceCountdown,
  graceCountdownLabel,
  isAutoPermissionDelegation,
  isSnoozed,
  questionEscalationReason,
  sentMessage,
} from '../../core/state/questions-logic';
import { IconComponent } from '../../shared/icon.component';
import { PopoverComponent, PopoverTriggerDirective } from '../../shared/popover.component';
import { TooltipDirective } from '../../shared/tooltip.directive';

/**
 * Compact, consistent permission approval card used both inline in chat (`compact`)
 * and in the Decisions dialog. Shows only what the user needs to decide: what action
 * the agent wants to take (command, file path, or URL), an optional short note, an
 * Auto-mode shrinking countdown (or calm HardStop manual-approval badge), and
 * a single horizontal Allow / Always allow / Deny bar. Secondary actions and raw
 * payload inspection live in the overflow menu.
 */
@Component({
  selector: 'sy-permission-card',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [IconComponent, TooltipDirective, PopoverComponent, PopoverTriggerDirective],
  host: { class: 'block' },
  styles: `
    .sy-perm-cmd {
      background: #0d0e11;
      color: #e4e4e7;
    }
  `,
  template: `
    @let q = question();
    @let p = q.permission;
    <article
      class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-2)] px-3.5 py-3 space-y-2.5"
      [class.ring-1]="pending()"
      [class.ring-[var(--sy-amber-border)]]="pending()"
      [class.sy-dec-arrived]="arrived() && !escalated()"
      [class.sy-dec-escalated]="escalated()"
      [attr.data-attention]="escalated() ? 'escalated' : arrived() ? 'arrived' : null"
      data-testid="permission-card"
      [attr.data-question]="q.sid"
      [attr.data-status]="q.status"
      [attr.aria-labelledby]="titleId"
    >
      @if (!compact()) {
        <header class="flex flex-wrap items-center gap-x-2 gap-y-1 fs-11.5 text-[var(--sy-text-muted)]">
          <span class="inline-flex items-center gap-1.5 text-[var(--sy-text-secondary)]">
            <app-icon [name]="q.orchestrator ? 'orchestrator' : q.agent || 'hand'" [size]="13" />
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

      <div class="flex flex-wrap items-center gap-x-2 gap-y-1 min-w-0">
        <span class="inline-flex items-center gap-1.5 fs-12 font-semibold text-[var(--sy-amber)] shrink-0">
          <app-icon [name]="actionIcon()" [size]="13" />
          <span [id]="titleId" data-testid="permission-action">{{ actionLabel() }}</span>
        </span>
        @if (p?.summary) {
          <span class="text-[var(--sy-text-muted)]">·</span>
          <span class="fs-12 text-[var(--sy-text-secondary)] truncate min-w-0 flex-1" data-testid="permission-summary" [syTooltip]="p!.summary!" [syTooltipWhenTruncated]="true">{{ p!.summary }}</span>
        } @else {
          <span class="flex-1"></span>
        }
        @if (p?.note) {
          <span class="rounded-full bg-[var(--sy-amber-soft)] px-2 py-0.5 fs-10.5 font-medium text-[var(--sy-amber)] shrink-0" data-testid="permission-note">{{ p!.note }}</span>
        }
        @if (snoozed()) {
          <span class="fs-10.5 text-[var(--sy-text-muted)] shrink-0">snoozed</span>
        }
      </div>

      @if (p?.command) {
        <div class="sy-perm-cmd rounded-[var(--sy-radius-md)] px-3 py-2 font-mono-ide fs-12 leading-relaxed overflow-x-auto select-text" data-testid="permission-command">
          <span class="select-none text-[#7a7d87]">$ </span><span class="whitespace-pre-wrap break-all">{{ p!.command }}</span>
          @if (p?.cwd) {
            <div class="mt-1 fs-10.5 text-[#8f9199] truncate" data-testid="permission-cwd" [syTooltip]="p!.cwd!">{{ p!.cwd }}</div>
          }
        </div>
      } @else if (p?.paths?.length) {
        <div class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] px-3 py-2 space-y-0.5 font-mono-ide fs-12 text-[var(--sy-text)] select-text" data-testid="permission-paths">
          @for (path of p!.paths; track path) {
            <div class="break-all">{{ path }}</div>
          }
        </div>
      } @else if (p?.url) {
        <div class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] px-3 py-2 font-mono-ide fs-12 text-[var(--sy-text)] break-all select-text" data-testid="permission-url">
          {{ p!.url }}
        </div>
      } @else {
        <div class="fs-13 font-medium text-[var(--sy-text)] break-words" data-testid="question-title">{{ q.prompt }}</div>
      }

      @if (q.hard_stop && pending()) {
        <div
          class="sy-hard-stop-badge rounded-[var(--sy-radius-md)] px-3 py-2 flex items-start gap-2 fs-12"
          data-testid="question-hard-stop"
          role="status"
        >
          <app-icon name="shield" [size]="13" class="shrink-0 mt-0.5" />
          <span>
            <strong class="font-medium">Manual approval required</strong>@if (q.hard_stop_reason) {<span> · {{ q.hard_stop_reason }}</span>}
          </span>
        </div>
      }

      @if (delegationText(); as d) {
        <div
          class="rounded-[var(--sy-radius-md)] px-3 py-2 space-y-1.5 fs-12 text-[var(--sy-text)]"
          [class.bg-[var(--sy-amber-soft)]]="isAutoPerm()"
          [class.bg-[var(--sy-violet-soft)]]="!isAutoPerm()"
          data-testid="question-delegation"
          role="status"
        >
          <p class="m-0 flex items-start gap-1.5">
            <app-icon [name]="isAutoPerm() ? 'clock' : 'orchestrator'" [size]="13" />
            <span>{{ d }}</span>
          </p>
          @if (grace(); as g) {
            <div class="space-y-1" data-testid="question-grace-countdown">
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
                <div class="flex items-center gap-1.5">
                  <button
                    type="button"
                    class="sy-btn sy-btn-sm sy-btn-soft"
                    data-testid="question-hold"
                    [attr.aria-pressed]="graceHeld()"
                    [disabled]="store.isBusy(q.id)"
                    (click)="store.toggleGraceHold(q.id)"
                    [syTooltip]="isAutoPerm() ? 'Pause or resume the auto-approval countdown while you review' : 'Pause or resume the auto-answer countdown while you review'"
                  >
                    {{ graceHeld() ? 'Resume' : 'Hold' }}
                  </button>
                </div>
              </div>
              <div
                class="sy-grace-bar"
                [class.sy-grace-bar-track-held]="graceHeld()"
                role="progressbar"
                [attr.aria-label]="isAutoPerm() ? 'Time remaining before auto-approval' : 'Time remaining before auto-answer'"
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

      @if (pending() || canAnswer()) {
        <div class="flex flex-wrap items-center gap-1.5 pt-0.5" data-testid="permission-actions">
          @if (q.options?.length) {
            <div class="flex flex-wrap items-center gap-1.5" role="group" [attr.aria-label]="'Permission: ' + q.prompt">
              @for (o of q.options; track o.id; let i = $index) {
                <button
                  type="button"
                  class="sy-btn sy-btn-sm"
                  [class.sy-btn-primary]="isAllowOnce(o)"
                  [class.sy-btn-soft]="!isAllowOnce(o) && !isReject(o)"
                  [class.sy-btn-danger]="isReject(o)"
                  [disabled]="!canAnswer() || store.isBusy(q.id)"
                  [attr.data-option]="o.id"
                  [attr.data-testid]="'question-option-' + o.id"
                  (click)="choose(o)"
                >
                  @if (!compact() && i < 9) {
                    <span class="sy-kbd opacity-75">{{ i + 1 }}</span>
                  }
                  {{ o.label }}
                </button>
              }
            </div>
          }

          <span class="flex-1"></span>

          <sy-popover label="More actions" placement="bottom-end" [(open)]="menuOpen">
            <button
              syPopoverTrigger
              type="button"
              class="sy-btn sy-btn-sm px-2 text-[var(--sy-text-muted)]"
              aria-label="More actions"
              data-testid="permission-more"
            >
              ···
            </button>
            <button role="menuitem" type="button" class="sy-menu-item" data-testid="question-ask" (click)="askAbout()">
              <app-icon name="question" [size]="12" />
              Ask about this
            </button>
            @if (q.status === 'open') {
              <button role="menuitem" type="button" class="sy-menu-item" data-testid="question-delegate" [disabled]="store.isBusy(q.id)" (click)="delegate()">
                <app-icon name="orchestrator" [size]="12" />
                Let the Orchestrator decide
              </button>
            }
            @if (compact()) {
              <button role="menuitem" type="button" class="sy-menu-item" data-testid="question-open-queue" (click)="openQueue()">
                Open in Decisions
              </button>
            }
            @if (pending()) {
              <div class="my-1 border-t border-[var(--sy-hairline)]"></div>
              @for (s of snoozeChoices; track s.minutes) {
                <button role="menuitem" type="button" class="sy-menu-item" [attr.data-snooze]="s.minutes" (click)="snooze(s.minutes)">
                  <app-icon name="clock" [size]="12" />
                  {{ s.minutes ? 'Snooze ' + s.label.toLowerCase() : s.label }}
                </button>
              }
            }
            @if (p?.raw) {
              <div class="my-1 border-t border-[var(--sy-hairline)]"></div>
              <button role="menuitem" type="button" class="sy-menu-item" data-testid="permission-toggle-raw" (click)="toggleRaw()">
                {{ showRaw() ? 'Hide raw details' : 'Show raw details' }}
              </button>
            }
          </sy-popover>
        </div>
      }

      @if (showRaw() && p?.raw) {
        <pre class="m-0 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] px-2.5 py-2 font-mono-ide fs-11 text-[var(--sy-text-muted)] overflow-x-auto whitespace-pre-wrap break-all" data-testid="permission-raw">{{ p!.raw }}</pre>
      }

      @if (q.answer && !pending()) {
        <p class="m-0 flex items-center gap-1.5 fs-12 text-[var(--sy-green)]" data-testid="question-receipt" role="status">
          <app-icon name="check" [size]="13" />
          <span>{{ receipt() }}</span>
        </p>
        @if (canRevert()) {
          <div class="pt-1 flex flex-wrap items-center gap-2" data-testid="permission-checkpoint-actions">
            @if (!revertConfirm()) {
              <button
                type="button"
                class="sy-btn sy-btn-sm sy-btn-soft"
                data-testid="question-revert-open"
                [disabled]="store.isBusy(q.id)"
                (click)="revertConfirm.set(true)"
                syTooltip="Reset worktree to the pre-decision checkpoint and re-run with a different decision"
              >
                Revert to checkpoint &amp; re-run
              </button>
            } @else {
              <span class="fs-11.5 text-[var(--sy-amber)]">Reset worktree to pre-approval checkpoint?</span>
              <button
                type="button"
                class="sy-btn sy-btn-sm sy-btn-danger"
                data-testid="question-revert-confirm"
                [disabled]="store.isBusy(q.id)"
                (click)="confirmRevert()"
              >
                Confirm revert
              </button>
              <button type="button" class="sy-btn sy-btn-sm sy-btn-soft" (click)="revertConfirm.set(false)">Cancel</button>
            }
          </div>
        }
      } @else if (!pending()) {
        <p class="m-0 fs-12 text-[var(--sy-text-muted)]" data-testid="question-receipt">{{ closedText() }}</p>
      }
    </article>
  `,
})
export class PermissionCardComponent {
  readonly store = inject(QuestionsStore);
  readonly question = input.required<QuestionView>();
  /** Inline in the asking chat: no asker header, no key hints. */
  readonly compact = input(false);

  readonly showRaw = signal(false);
  readonly revertConfirm = signal(false);
  menuOpen = false;
  readonly snoozeChoices = [
    { minutes: 15, label: 'For 15 minutes' },
    { minutes: 60, label: 'For 1 hour' },
    { minutes: 240, label: 'For 4 hours' },
    { minutes: 0, label: 'Unsnooze' },
  ];

  private static n = 0;
  private readonly uid = ++PermissionCardComponent.n;
  readonly titleId = `sy-perm-title-${this.uid}`;

  readonly pending = computed(() => isPending(this.question()));
  readonly canAnswer = computed(() => this.store.canAnswer(this.question()));
  readonly snoozed = computed(() => isSnoozed(this.question(), this.store.now()));
  readonly blockedFor = computed(() => formatSince(this.question().blocked_since, this.store.now()));
  readonly arrived = computed(() => this.store.isRecentlyArrived(this.question().id));
  readonly isAutoPerm = computed(() => isAutoPermissionDelegation(this.question()));
  readonly graceHeld = computed(() => this.store.isGraceHeld(this.question().id));
  readonly grace = computed(() => graceCountdown(this.question(), this.store.now()));
  readonly graceLabel = computed(() => {
    const g = this.grace();
    return g ? graceCountdownLabel(this.question(), g) : '';
  });
  readonly gracePercentRounded = computed(() => Math.round(this.grace()?.percent ?? 0));
  readonly canRevert = computed(() => {
    const q = this.question();
    return !this.pending() && !!q.checkpoint_ref && !!q.answer && !q.answer.reverted;
  });
  readonly escalated = computed(
    () => questionEscalationReason(this.question(), this.store.now(), this.graceHeld()) !== null,
  );
  readonly agentName = computed(() => {
    const a = this.question().agent || 'agent';
    return a.charAt(0).toUpperCase() + a.slice(1);
  });

  readonly actionIcon = computed(() => {
    switch (this.question().permission?.action) {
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

  readonly actionLabel = computed(() => {
    switch (this.question().permission?.action) {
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
        return 'Dismissed.';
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
        if (isAutoPermissionDelegation(q)) {
          return this.graceHeld()
            ? `Auto-approval paused for “${choice}” (resume to continue or deny now).`
            : `Auto mode will approve “${choice}” when the timer expires (deny or hold to stop).`;
        }
        const secs = d.deliver_at ? Math.max(0, Math.round((Date.parse(d.deliver_at) - this.store.now()) / 1000)) : 0;
        const who = d.source === 'recommendation' ? 'Autopilot picked' : 'The orchestrator chose';
        return `${who} “${choice}”${d.rationale ? `: ${d.rationale}` : ''} (${secs ? `${secs}s` : 'shortly'}; click another option to override).`;
      }
      case 'failed':
        return d.note || 'The orchestrator could not decide; back with you.';
      case 'overridden':
        return `You overrode the choice${choice ? ` (“${choice}”)` : ''}.`;
    }
    return '';
  });

  isAllowOnce(o: QuestionOption): boolean {
    return o.kind === 'allow_once';
  }

  isReject(o: QuestionOption): boolean {
    return (o.kind ?? '').startsWith('reject') || /^(deny|reject)/i.test(o.label);
  }

  choose(o: QuestionOption): void {
    void this.store.answer(this.question(), { option_id: o.id });
  }

  askAbout(): void {
    this.menuOpen = false;
    const q = this.question();
    if (!this.store.panelOpen() || this.store.selectedId() !== q.id) this.store.open(q.id);
    this.store.threadOpen.set(true);
  }

  delegate(): void {
    this.menuOpen = false;
    void this.store.delegate(this.question());
  }

  openQueue(): void {
    this.menuOpen = false;
    this.store.open(this.question().id);
  }

  snooze(minutes: number): void {
    this.menuOpen = false;
    void this.store.snooze(this.question(), minutes);
  }

  confirmRevert(): void {
    const q = this.question();
    const reject = q.options?.find((o) => this.isReject(o));
    this.revertConfirm.set(false);
    void this.store.revert(q, reject ? { option_id: reject.id } : { text: 'Reverted auto-approval; do not run this action.' });
  }

  toggleRaw(): void {
    this.menuOpen = false;
    this.showRaw.update((v) => !v);
  }
}
