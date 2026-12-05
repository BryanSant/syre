import { ChangeDetectionStrategy, Component, OnInit, computed, inject, output, signal } from '@angular/core';
import { FormsModule } from '@angular/forms';
import { Router } from '@angular/router';
import { QuestionOption, QuestionView, isAutoDecision } from '../../core/models/question.models';
import { ApiClientService } from '../../core/services/api-client.service';
import { QuestionsStore } from '../../core/state/questions.store';
import { answerLabel, formatSince } from '../../core/state/questions-logic';
import { DisplayIdPipe } from '../../shared/display-id.pipe';
import { IconComponent } from '../../shared/icon.component';
import { TicketIdComponent } from '../../shared/ticket-id.component';
import { TicketStore } from '../../core/state/ticket.store';
import { routeSid } from '../../core/routing/sid-links';

export type DecisionStateFilter = 'all' | 'committed' | 'pending' | 'overridden';

/**
 * Decisions / Autopilot Audit Log: shows every auto-decided or orchestrator-delegated
 * question with its prompt, chosen option/text, rationale, timestamp, session/ticket
 * links, and a one-click "Override / Send Correction" action.
 */
@Component({
  selector: 'sy-decisions-audit-log',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [FormsModule, DisplayIdPipe, IconComponent, TicketIdComponent],
  host: { class: 'flex flex-col min-h-0 h-full' },
  template: `
    <div class="shrink-0 flex flex-wrap items-center gap-2 px-4 py-2.5 border-b border-[var(--sy-hairline)] fs-11.5">
      <div class="flex items-center gap-1" role="group" aria-label="Filter by state">
        @for (f of stateFilters; track f.id) {
          <button
            type="button"
            class="sy-btn sy-btn-sm"
            [class.sy-btn-soft]="stateFilter() === f.id"
            [attr.data-testid]="'decisions-filter-' + f.id"
            [attr.aria-pressed]="stateFilter() === f.id"
            (click)="stateFilter.set(f.id)"
          >
            {{ f.label }}
          </button>
        }
      </div>
      <input
        type="search"
        class="sy-field sy-field-sm flex-1 min-w-[160px]"
        placeholder="Filter prompt, answer, rationale, ticket…"
        aria-label="Filter decisions"
        data-testid="decisions-search"
        [ngModel]="search()"
        (ngModelChange)="search.set($event)"
      />
      <select
        class="sy-field sy-field-sm"
        aria-label="Time window"
        data-testid="decisions-days"
        [ngModel]="days()"
        (ngModelChange)="setDays(+$event)"
      >
        <option [value]="7">Last 7 days</option>
        <option [value]="30">Last 30 days</option>
        <option [value]="90">Last 90 days</option>
      </select>
      <button type="button" class="sy-btn sy-btn-sm" data-testid="decisions-refresh" [disabled]="loading()" (click)="reload()">
        Refresh
      </button>
    </div>

    <div class="flex-1 min-h-0 overflow-y-auto px-4 py-3 space-y-2.5" data-testid="decisions-list">
      @if (error()) {
        <p role="alert" class="m-0 rounded-[var(--sy-radius-md)] bg-[var(--sy-red-soft)] px-3 py-2 fs-12 text-[var(--sy-red)]">
          {{ error() }}
        </p>
      }
      @if (loading() && filtered().length === 0) {
        <p class="m-0 fs-12 text-[var(--sy-text-muted)]" data-testid="decisions-loading">Loading auto-decisions…</p>
      } @else if (filtered().length === 0) {
        <p class="m-0 fs-12.5 text-[var(--sy-text-muted)]" data-testid="decisions-empty">
          No auto-decided questions in this window. Questions answered automatically by Level 1/Level 2 autonomy or delegated to the orchestrator appear here.
        </p>
      } @else {
        @for (q of filtered(); track q.id) {
          <article
            class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-3.5 space-y-2 fs-12"
            data-testid="decision-row"
            [attr.data-question]="q.sid"
            [attr.data-decision-state]="decisionState(q)"
          >
            <header class="flex flex-wrap items-center gap-1.5 fs-11 text-[var(--sy-text-muted)]">
              <span class="font-mono-ide text-[var(--sy-text-secondary)]">{{ q.sid | displayId }}</span>
              <span
                class="rounded-full px-1.5 py-px fs-10 font-semibold"
                [class.bg-[var(--sy-green-soft)]]="decisionState(q) === 'committed'"
                [class.text-[var(--sy-green)]]="decisionState(q) === 'committed'"
                [class.bg-[var(--sy-amber-soft)]]="decisionState(q) === 'pending'"
                [class.text-[var(--sy-amber)]]="decisionState(q) === 'pending'"
                [class.bg-[var(--sy-violet-soft)]]="decisionState(q) === 'overridden'"
                [class.text-[var(--sy-violet)]]="decisionState(q) === 'overridden'"
                data-testid="decision-state-badge"
              >
                {{ stateLabel(q) }}
              </span>
              @if (autonomyBadge(q); as lvl) {
                <span class="rounded-full bg-[var(--sy-raised)] px-1.5 py-px fs-10 text-[var(--sy-text-secondary)]">{{ lvl }}</span>
              }
              <span class="rounded-full bg-[var(--sy-raised)] px-1.5 py-px fs-10 text-[var(--sy-text-secondary)]" data-testid="decision-source">
                {{ sourceLabel(q) }}
              </span>
              @if (q.category) {
                <span class="rounded-full bg-[var(--sy-raised)] px-1.5 py-px fs-10 text-[var(--sy-text-muted)]">{{ q.category }}</span>
              }
              <span class="flex-1"></span>
              <time [attr.datetime]="timestamp(q)" [title]="timestamp(q)" data-testid="decision-time">
                {{ formatTime(timestamp(q)) }}
              </time>
            </header>

            <h3 class="m-0 fs-13 font-semibold leading-snug text-[var(--sy-text)]" data-testid="decision-prompt">
              {{ q.prompt }}
            </h3>

            <div class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] px-2.5 py-2 space-y-1">
              <div class="flex flex-wrap items-baseline gap-1.5">
                <span class="fs-11 font-medium text-[var(--sy-text-muted)]">Chosen:</span>
                <span class="fs-12.5 font-medium text-[var(--sy-text)]" data-testid="decision-choice">{{ chosenText(q) }}</span>
                @if (overriddenChoice(q); as userAns) {
                  <span class="fs-11 text-[var(--sy-violet)]" data-testid="decision-overridden-to">
                    → Overridden to “{{ userAns }}”
                  </span>
                }
              </div>
              @if (rationale(q); as rat) {
                <p class="m-0 fs-11.5 text-[var(--sy-text-secondary)]" data-testid="decision-rationale">
                  <span class="text-[var(--sy-text-muted)]">Rationale:</span> {{ rat }}
                </p>
              }
            </div>

            <footer class="flex flex-wrap items-center gap-2 pt-0.5 fs-11">
              @if (q.chat_sid) {
                <button
                  type="button"
                  class="sy-btn sy-btn-sm"
                  data-testid="decision-session-link"
                  (click)="openSession(q.chat_sid)"
                >
                  <app-icon name="chat" [size]="11" />
                  <span class="font-mono-ide">{{ q.chat_sid | displayId }}</span>
                  @if (q.chat_title) {
                    <span class="truncate max-w-[160px]">{{ q.chat_title }}</span>
                  }
                </button>
              }
              @if (ticketSid(q); as tsid) {
                <button
                  type="button"
                  class="sy-btn sy-btn-sm"
                  data-testid="decision-ticket-link"
                  (click)="openTicket(tsid)"
                >
                  <app-icon name="list-todo" [size]="11" />
                  <sy-ticket-id [ticket]="tickets.bySid(tsid)" [label]="tickets.bySid(tsid) ? null : (tsid | displayId)" data-testid="decision-ticket-id" />
                </button>
              }
              @if (q.project_name) {
                <span class="text-[var(--sy-text-muted)]">{{ q.project_name }}</span>
              }
              <span class="flex-1"></span>
              @if (canOverride(q)) {
                <button
                  type="button"
                  class="sy-btn sy-btn-sm sy-btn-soft"
                  data-testid="decision-override-btn"
                  [disabled]="questionsStore.isBusy(q.id)"
                  (click)="toggleOverride(q.id)"
                >
                  {{ overrideOpenId() === q.id ? 'Cancel' : 'Override / Send Correction' }}
                </button>
              }
            </footer>

            @if (overrideOpenId() === q.id) {
              <div
                class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-2)] p-2.5 space-y-2 border border-[var(--sy-hairline)]"
                data-testid="decision-override-panel"
              >
                @if (alternativeOptions(q).length) {
                  <div class="flex flex-wrap items-center gap-1.5">
                    <span class="fs-11 text-[var(--sy-text-muted)]">Pick correction:</span>
                    @for (opt of alternativeOptions(q); track opt.id) {
                      <button
                        type="button"
                        class="sy-btn sy-btn-sm sy-btn-primary"
                        [attr.data-testid]="'decision-override-option-' + opt.id"
                        [disabled]="questionsStore.isBusy(q.id)"
                        (click)="sendOverrideOption(q, opt)"
                      >
                        {{ opt.label }}
                      </button>
                    }
                  </div>
                }
                <form class="flex items-center gap-1.5" (submit)="$event.preventDefault(); sendOverrideText(q)">
                  <input
                    type="text"
                    class="sy-field sy-field-sm flex-1 min-w-0"
                    placeholder="Or type a correction note to send to the agent…"
                    aria-label="Correction message"
                    data-testid="decision-override-input"
                    [ngModel]="overrideText()"
                    (ngModelChange)="overrideText.set($event)"
                    name="overrideText"
                    [disabled]="questionsStore.isBusy(q.id)"
                  />
                  <button
                    type="submit"
                    class="sy-btn sy-btn-sm sy-btn-primary"
                    data-testid="decision-override-send"
                    [disabled]="!overrideText().trim() || questionsStore.isBusy(q.id)"
                  >
                    Send correction
                  </button>
                </form>
              </div>
            }
          </article>
        }
      }
    </div>
  `,
})
export class DecisionsAuditLogComponent implements OnInit {
  private readonly api = inject(ApiClientService);
  readonly questionsStore = inject(QuestionsStore);
  readonly tickets = inject(TicketStore);
  private readonly router = inject(Router);

  /** Emitted when the user follows a session or ticket link so a host modal can close. */
  readonly navigated = output<void>();

  readonly items = signal<QuestionView[]>([]);
  readonly loading = signal(false);
  readonly error = signal('');
  readonly stateFilter = signal<DecisionStateFilter>('all');
  readonly search = signal('');
  readonly days = signal(30);
  readonly overrideOpenId = signal<string | null>(null);
  readonly overrideText = signal('');

  readonly stateFilters: ReadonlyArray<{ id: DecisionStateFilter; label: string }> = [
    { id: 'all', label: 'All' },
    { id: 'committed', label: 'Committed' },
    { id: 'pending', label: 'Pending grace' },
    { id: 'overridden', label: 'Overridden' },
  ];

  /** Merges fetched history with live question updates from QuestionsStore. */
  readonly merged = computed<QuestionView[]>(() => {
    const byId = new Map<string, QuestionView>();
    for (const q of this.items()) byId.set(q.id, q);
    for (const live of Object.values(this.questionsStore.byId())) {
      if (isAutoDecision(live)) {
        const cur = byId.get(live.id);
        if (!cur || Date.parse(live.updated_at) >= Date.parse(cur.updated_at)) {
          byId.set(live.id, live);
        }
      }
    }
    return [...byId.values()].sort((a, b) => Date.parse(this.timestamp(b)) - Date.parse(this.timestamp(a)));
  });

  readonly filtered = computed<QuestionView[]>(() => {
    const st = this.stateFilter();
    const term = this.search().trim().toLowerCase();
    return this.merged().filter((q) => {
      if (st !== 'all' && this.decisionState(q) !== st) return false;
      if (!term) return true;
      const hay = [
        q.sid,
        q.prompt,
        this.chosenText(q),
        this.rationale(q),
        q.chat_sid,
        q.chat_title,
        this.ticketSid(q),
        q.project_name,
        q.category,
      ]
        .filter(Boolean)
        .join(' ')
        .toLowerCase();
      return hay.includes(term);
    });
  });

  ngOnInit(): void {
    void this.reload();
  }

  setDays(d: number): void {
    this.days.set(d);
    void this.reload();
  }

  async reload(): Promise<void> {
    this.loading.set(true);
    this.error.set('');
    try {
      const res = await this.api.listQuestionDecisions({ days: this.days() });
      this.items.set(res.questions ?? []);
    } catch (err) {
      this.error.set(err instanceof Error ? err.message : 'Could not load decisions');
    } finally {
      this.loading.set(false);
    }
  }

  decisionState(q: QuestionView): 'committed' | 'pending' | 'overridden' {
    if (q.delegation?.state === 'overridden' || q.answer?.correction) return 'overridden';
    if (q.status === 'delegated' && q.delegation?.state === 'decided') return 'pending';
    return 'committed';
  }

  stateLabel(q: QuestionView): string {
    switch (this.decisionState(q)) {
      case 'overridden':
        return 'Overridden';
      case 'pending':
        return 'Pending grace';
      default:
        return 'Committed';
    }
  }

  autonomyBadge(q: QuestionView): string {
    switch (q.delegation?.autonomy_level) {
      case 'full_autopilot':
        return 'Full autopilot';
      case 'auto_override':
        return 'Auto + grace';
      default:
        return '';
    }
  }

  sourceLabel(q: QuestionView): string {
    if (q.delegation?.source === 'recommendation' || q.answer?.by?.actor === 'system') {
      return 'Recommendation';
    }
    return 'Orchestrator';
  }

  chosenText(q: QuestionView): string {
    const d = q.delegation;
    if (d && (d.label || d.text)) {
      return d.label && d.text ? `${d.label} — ${d.text}` : d.label || d.text || '';
    }
    return answerLabel(q.answer);
  }

  overriddenChoice(q: QuestionView): string {
    if (this.decisionState(q) !== 'overridden' || !q.answer) return '';
    return answerLabel(q.answer);
  }

  rationale(q: QuestionView): string {
    return q.delegation?.rationale || q.rationale || '';
  }

  timestamp(q: QuestionView): string {
    return q.delegation?.decided_at || q.answer?.at || q.updated_at;
  }

  formatTime(iso: string): string {
    if (!iso) return '';
    return `${formatSince(iso)} ago`;
  }

  ticketSid(q: QuestionView): string {
    if (q.ticket_sid) return q.ticket_sid;
    const ref = q.refs?.find((r) => r.kind === 'ticket');
    return ref?.ref || '';
  }

  canOverride(q: QuestionView): boolean {
    if (this.decisionState(q) === 'overridden') return false;
    return this.questionsStore.canAnswer(q);
  }

  alternativeOptions(q: QuestionView): QuestionOption[] {
    const chosenId = q.delegation?.option_id || q.answer?.option_id;
    return (q.options ?? []).filter((o) => o.id !== chosenId);
  }

  toggleOverride(id: string): void {
    if (this.overrideOpenId() === id) {
      this.overrideOpenId.set(null);
      this.overrideText.set('');
    } else {
      this.overrideOpenId.set(id);
      this.overrideText.set('');
    }
  }

  async sendOverrideOption(q: QuestionView, opt: QuestionOption): Promise<void> {
    const ok = await this.questionsStore.answer(q, { option_id: opt.id });
    if (ok) {
      this.syncUpdated(q.id);
      this.overrideOpenId.set(null);
      this.overrideText.set('');
    }
  }

  async sendOverrideText(q: QuestionView): Promise<void> {
    const text = this.overrideText().trim();
    if (!text) return;
    const ok = await this.questionsStore.answer(q, { text });
    if (ok) {
      this.syncUpdated(q.id);
      this.overrideOpenId.set(null);
      this.overrideText.set('');
    }
  }

  openSession(chatSid: string): void {
    void this.router.navigate(['/work', chatSid]);
    this.navigated.emit();
  }

  openTicket(ticketSid: string): void {
    void this.router.navigate(['/plan', this.tickets.bySid(ticketSid)?.sid ?? routeSid(ticketSid)]);
    this.navigated.emit();
  }

  private syncUpdated(id: string): void {
    const latest = this.questionsStore.question(id);
    if (!latest) return;
    this.items.update((list) => {
      const idx = list.findIndex((x) => x.id === id);
      if (idx < 0) return [latest, ...list];
      const next = [...list];
      next[idx] = latest;
      return next;
    });
  }
}
