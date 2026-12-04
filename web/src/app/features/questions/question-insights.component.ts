import { ChangeDetectionStrategy, Component, OnInit, inject, signal } from '@angular/core';
import {
  AUTO_PERMISSION_TIMEOUT_OPTIONS,
  DELEGATABLE_CATEGORIES,
  QUESTION_ANSWER_SOURCE_OPTIONS,
  QUESTION_AUTONOMY_OPTIONS,
  QuestionAnswerSource,
  QuestionAutonomyLevel,
  QuestionMetrics,
  QuestionSettings,
  SAFETY_VALVE_CATEGORIES,
} from '../../core/models/question.models';
import { Project } from '../../core/models/syre.models';
import { ApiClientService } from '../../core/services/api-client.service';
import { FleetStore } from '../../core/state/fleet.store';
import { formatDuration } from '../../core/state/questions-logic';
import { ViewUiStore } from '../../views/view-ui.store';

/**
 * Settings → Questions (PRD §5.8b): question quality over the last week, 3-level
 * Question Autonomy (global default + per-project overrides), recommendation-first vs
 * orchestrator answer source, safety-valve categories, grace period, and link to the
 * Decisions Audit Log. Rules save as they change.
 */
@Component({
  selector: 'sy-question-insights',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <section class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-4 fs-12" data-testid="question-insights" aria-labelledby="sy-q-insights">
      <div class="flex items-center justify-between gap-2">
        <div id="sy-q-insights" class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">Questions · last 7 days</div>
        <button
          type="button"
          class="sy-btn sy-btn-sm sy-btn-soft"
          data-testid="open-decisions-from-settings"
          (click)="openDecisions()"
        >
          Decisions audit log
        </button>
      </div>
      @if (metrics(); as m) {
        <dl class="grid grid-cols-3 gap-2" data-testid="question-metrics">
          <div><dt class="fs-10.5 text-[var(--sy-text-muted)]">Asked</dt><dd class="fs-15 font-semibold text-[var(--sy-text)]" data-metric="asked">{{ m.asked }}</dd></div>
          <div><dt class="fs-10.5 text-[var(--sy-text-muted)]">Answered</dt><dd class="fs-15 font-semibold text-[var(--sy-text)]" data-metric="answered">{{ m.answered }}</dd></div>
          <div><dt class="fs-10.5 text-[var(--sy-text-muted)]">Open now</dt><dd class="fs-15 font-semibold text-[var(--sy-text)]">{{ m.open }}</dd></div>
          <div><dt class="fs-10.5 text-[var(--sy-text-muted)]">Needed a side conversation</dt><dd class="fs-13 text-[var(--sy-text)]" data-metric="clarified">{{ m.answered_with_clarification }} of {{ m.answered }}</dd></div>
          <div><dt class="fs-10.5 text-[var(--sy-text-muted)]">Blocked (median / p90)</dt><dd class="fs-13 text-[var(--sy-text)]">{{ dur(m.median_blocked_seconds) }} / {{ dur(m.p90_blocked_seconds) }}</dd></div>
          <div><dt class="fs-10.5 text-[var(--sy-text-muted)]">Delegated (overridden)</dt><dd class="fs-13 text-[var(--sy-text)]" data-metric="delegated">{{ m.delegated }} ({{ m.delegation_overrides }})</dd></div>
          <div class="col-span-3"><dt class="fs-10.5 text-[var(--sy-text-muted)]">Sent back as under-specified</dt><dd class="fs-13 text-[var(--sy-text)]" data-metric="rejected">{{ m.rejected }}</dd></div>
        </dl>
        @if (m.agents.length) {
          <table class="w-full text-left fs-11.5" data-testid="question-agents">
            <caption class="sy-sr-only">Question clarity per agent</caption>
            <thead class="fs-10.5 text-[var(--sy-text-muted)]">
              <tr><th class="font-normal py-1">Agent</th><th class="font-normal">Asked</th><th class="font-normal">Unclear</th><th class="font-normal">Sent back</th><th class="font-normal">Delegated</th></tr>
            </thead>
            <tbody>
              @for (a of m.agents; track a.agent) {
                <tr class="text-[var(--sy-text-secondary)]" [attr.data-agent]="a.agent">
                  <td class="py-0.5 text-[var(--sy-text)]">{{ a.agent }}</td>
                  <td>{{ a.asked }}</td>
                  <td [class.text-[var(--sy-amber)]]="a.unclear_rate >= 50">{{ a.unclear_rate }}%</td>
                  <td>{{ a.rejected }}</td>
                  <td>{{ a.delegated }}</td>
                </tr>
              }
            </tbody>
          </table>
          <p class="fs-10.5 text-[var(--sy-text-muted)]">Unclear: the question needed a side conversation or was sent back for missing context first.</p>
        }
      } @else if (error()) {
        <p class="text-[var(--sy-text-muted)]">{{ error() }}</p>
      }

      <fieldset class="space-y-2 pt-2 border-t border-[var(--sy-hairline)]" data-testid="auto-permission-timeout">
        <legend class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)] mb-1">Auto permission countdown</legend>
        <p class="fs-11 text-[var(--sy-text-muted)] m-0">
          In <span class="text-[var(--sy-text)] font-medium">Auto</span> mode, routine permission prompts auto-approve with <span class="font-mono-ide">allow_once</span> when the countdown reaches 0 (unless denied, held, or a hard-stop). Set to <span class="text-[var(--sy-text)] font-medium">Off</span> to wait forever.
        </p>
        <div class="space-y-2 pt-1">
          <div class="flex items-center gap-3">
            <input
              type="range"
              min="0"
              [max]="autoPermTimeoutOptions.length - 1"
              step="1"
              class="flex-1 accent-[var(--sy-blue)] cursor-pointer"
              aria-label="Auto permission countdown timeout"
              data-testid="auto-perm-timeout-slider"
              [value]="autoPermTimeoutIndex()"
              (change)="setAutoPermTimeoutByIndex($any($event.target).value)"
            />
            <span class="min-w-[84px] text-right font-mono-ide fs-11.5 font-medium text-[var(--sy-text)]" data-testid="auto-perm-timeout-label">
              {{ autoPermTimeoutLabel() }}
            </span>
          </div>
          <div class="flex flex-wrap gap-1" role="group" aria-label="Auto permission countdown presets">
            @for (opt of autoPermTimeoutOptions; track opt.value) {
              <button
                type="button"
                class="sy-btn sy-btn-sm"
                [class.sy-btn-soft]="settings().auto_permission_timeout_seconds === opt.value"
                [class.ring-1]="settings().auto_permission_timeout_seconds === opt.value"
                [class.ring-[var(--sy-blue)]]="settings().auto_permission_timeout_seconds === opt.value"
                [attr.aria-pressed]="settings().auto_permission_timeout_seconds === opt.value"
                [attr.data-testid]="'auto-perm-preset-' + opt.value"
                (click)="setAutoPermTimeout(opt.value)"
              >
                {{ opt.label }}
              </button>
            }
          </div>
        </div>
      </fieldset>

      <fieldset class="space-y-2 pt-2 border-t border-[var(--sy-hairline)]">
        <legend class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)] mb-1">Question Autopilot (fleet default)</legend>
        <p class="fs-11 text-[var(--sy-text-muted)] m-0">
          Applies to non-permission questions only. Tool permission prompts follow each session's <span class="text-[var(--sy-text)] font-medium">Plan / Ask / Auto / Full Access</span> mode above.
        </p>
        <div class="space-y-1.5">
          @for (opt of autonomyOptions; track opt.value) {
            <label class="flex items-start gap-2 cursor-pointer">
              <input
                type="radio"
                name="question-autonomy-level"
                class="mt-0.5"
                [attr.data-testid]="'autonomy-level-' + opt.value"
                [checked]="settings().autonomy_level === opt.value"
                (change)="setAutonomyLevel(opt.value)"
              />
              <span>
                <span class="text-[var(--sy-text)] font-medium">{{ opt.label }}</span>
                <span class="block fs-11 text-[var(--sy-text-muted)]">{{ opt.hint }}</span>
              </span>
            </label>
          }
        </div>
      </fieldset>

      <fieldset class="space-y-1.5 pt-2 border-t border-[var(--sy-hairline)]">
        <legend class="fs-11 text-[var(--sy-text-muted)] mb-1">Answer source (when auto-answering)</legend>
        @for (src of answerSourceOptions; track src.value) {
          <label class="flex items-start gap-2 cursor-pointer">
            <input
              type="radio"
              name="question-answer-source"
              class="mt-0.5"
              [attr.data-testid]="'answer-source-' + src.value"
              [checked]="settings().answer_source === src.value"
              (change)="setAnswerSource(src.value)"
            />
            <span>
              <span class="text-[var(--sy-text)]">{{ src.label }}</span>
              <span class="block fs-11 text-[var(--sy-text-muted)]">{{ src.hint }}</span>
            </span>
          </label>
        }
        <label class="flex items-center gap-2 pt-1">
          <span class="text-[var(--sy-text-secondary)]">Hold Auto-override / delegated decisions for</span>
          <input type="number" min="0" max="3600" placeholder="600" class="sy-field sy-field-sm w-20" data-testid="delegation-grace" [value]="settings().delegation_grace_seconds" (change)="setGrace($any($event.target).value)" />
          <span class="text-[var(--sy-text-secondary)]">seconds (default 600s / 10m) so you can override</span>
        </label>
      </fieldset>

      <fieldset class="space-y-1.5 pt-2 border-t border-[var(--sy-hairline)]">
        <legend class="fs-11 text-[var(--sy-text-muted)] mb-1">Safety-valve categories (always halt and ask you, even in Level 2)</legend>
        @for (c of safetyValveCategories; track c.id) {
          <label class="flex items-start gap-2 cursor-pointer">
            <input
              type="checkbox"
              class="mt-0.5"
              [attr.data-testid]="'safety-valve-' + c.id"
              [checked]="isSafetyValve(c.id)"
              (change)="toggleSafetyValve(c.id, $any($event.target).checked)"
            />
            <span><span class="text-[var(--sy-text)]">{{ c.label }}</span> <span class="text-[var(--sy-text-muted)]">— {{ c.hint }}</span></span>
          </label>
        }
      </fieldset>

      @if (fleet.projects().length) {
        <fieldset class="space-y-1.5 pt-2 border-t border-[var(--sy-hairline)]" data-testid="project-autonomy-overrides">
          <legend class="fs-11 text-[var(--sy-text-muted)] mb-1">Per-project overrides</legend>
          @for (p of fleet.projects(); track p.id) {
            <div class="flex items-center justify-between gap-2">
              <span class="truncate text-[var(--sy-text)]">{{ p.name }}</span>
              <select
                class="sy-field sy-field-sm fs-11 py-0.5"
                [attr.aria-label]="'Question autonomy for project ' + p.name"
                [attr.data-testid]="'project-autonomy-' + p.sid"
                [value]="p.autonomy?.question_autonomy || ''"
                (change)="setProjectAutonomy(p, $any($event.target).value)"
              >
                <option value="">Inherit global</option>
                @for (opt of autonomyOptions; track opt.value) {
                  <option [value]="opt.value">{{ opt.shortLabel }}</option>
                }
              </select>
            </div>
          }
        </fieldset>
      }

      <fieldset class="space-y-1.5 pt-2 border-t border-[var(--sy-hairline)]">
        <legend class="fs-11 text-[var(--sy-text-muted)] mb-1">Per-category auto-delegate (when Level 0 Manual)</legend>
        @for (c of categories; track c.id) {
          <label class="flex items-start gap-2 cursor-pointer">
            <input type="checkbox" class="mt-0.5" [attr.data-testid]="'auto-delegate-' + c.id" [checked]="isAuto(c.id)" (change)="toggle(c.id, $any($event.target).checked)" />
            <span><span class="text-[var(--sy-text)]">{{ c.label }}</span> <span class="text-[var(--sy-text-muted)]">— {{ c.hint }}</span></span>
          </label>
        }
      </fieldset>
    </section>
  `,
})
export class QuestionInsightsComponent implements OnInit {
  private readonly api = inject(ApiClientService);
  readonly fleet = inject(FleetStore);
  private readonly ui = inject(ViewUiStore);

  readonly metrics = signal<QuestionMetrics | null>(null);
  readonly settings = signal<QuestionSettings>({
    autonomy_level: 'manual',
    answer_source: 'recommendation',
    safety_valve_categories: ['risk', 'policy'],
    auto_delegate: [],
    delegation_grace_seconds: 600,
    auto_permission_timeout_seconds: 90,
  });
  readonly error = signal('');
  readonly categories = DELEGATABLE_CATEGORIES;
  readonly autonomyOptions = QUESTION_AUTONOMY_OPTIONS;
  readonly answerSourceOptions = QUESTION_ANSWER_SOURCE_OPTIONS;
  readonly safetyValveCategories = SAFETY_VALVE_CATEGORIES;
  readonly autoPermTimeoutOptions = AUTO_PERMISSION_TIMEOUT_OPTIONS;

  async ngOnInit(): Promise<void> {
    try {
      const [m, s] = await Promise.all([this.api.questionMetrics(7), this.api.getQuestionSettings()]);
      this.metrics.set(m);
      this.settings.set({
        autonomy_level: s.autonomy_level ?? 'manual',
        answer_source: s.answer_source ?? 'recommendation',
        safety_valve_categories: s.safety_valve_categories ?? ['risk', 'policy'],
        auto_delegate: s.auto_delegate ?? [],
        delegation_grace_seconds: s.delegation_grace_seconds ?? 600,
        auto_permission_timeout_seconds: s.auto_permission_timeout_seconds ?? 90,
      });
    } catch {
      this.error.set('Question metrics are not available.');
    }
  }

  dur(s: number): string {
    return formatDuration(s);
  }

  openDecisions(): void {
    this.ui.closeSettings();
    this.ui.decisionsOpen.set(true);
  }

  setAutonomyLevel(level: QuestionAutonomyLevel): void {
    void this.save({ ...this.settings(), autonomy_level: level });
  }

  setAnswerSource(source: QuestionAnswerSource): void {
    void this.save({ ...this.settings(), answer_source: source });
  }

  isSafetyValve(id: string): boolean {
    return this.settings().safety_valve_categories.includes(id);
  }

  toggleSafetyValve(id: string, on: boolean): void {
    const cur = this.settings().safety_valve_categories.filter((c) => c !== id);
    void this.save({ ...this.settings(), safety_valve_categories: on ? [...cur, id] : cur });
  }

  isAuto(id: string): boolean {
    return this.settings().auto_delegate.includes(id);
  }

  toggle(id: string, on: boolean): void {
    const cur = this.settings().auto_delegate.filter((c) => c !== id);
    void this.save({ ...this.settings(), auto_delegate: on ? [...cur, id] : cur });
  }

  setGrace(v: string): void {
    const n = Math.max(0, Math.min(3600, Math.round(Number(v) || 0)));
    void this.save({ ...this.settings(), delegation_grace_seconds: n });
  }

  autoPermTimeoutIndex(): number {
    const cur = this.settings().auto_permission_timeout_seconds;
    const idx = this.autoPermTimeoutOptions.findIndex((o) => o.value === cur);
    return idx >= 0 ? idx : this.autoPermTimeoutOptions.findIndex((o) => o.value === 90);
  }

  autoPermTimeoutLabel(): string {
    const opt = this.autoPermTimeoutOptions[this.autoPermTimeoutIndex()];
    return opt ? opt.label : '90s (default)';
  }

  setAutoPermTimeout(seconds: number): void {
    void this.save({ ...this.settings(), auto_permission_timeout_seconds: seconds });
  }

  setAutoPermTimeoutByIndex(raw: string): void {
    const idx = Math.max(0, Math.min(this.autoPermTimeoutOptions.length - 1, Math.round(Number(raw) || 0)));
    const opt = this.autoPermTimeoutOptions[idx];
    if (opt) this.setAutoPermTimeout(opt.value);
  }

  async setProjectAutonomy(p: Project, raw: string): Promise<void> {
    const question_autonomy = (raw || '') as '' | QuestionAutonomyLevel;
    try {
      const updated = await this.api.updateProject(p.id, {
        autonomy: { ...(p.autonomy ?? {}), question_autonomy },
      });
      this.fleet.upsertProject(updated);
    } catch {
      this.error.set('Could not save the project autonomy override.');
    }
  }

  private async save(s: QuestionSettings): Promise<void> {
    this.settings.set(s);
    try {
      this.settings.set(await this.api.putQuestionSettings(s));
    } catch {
      this.error.set('Could not save the question settings.');
    }
  }
}
