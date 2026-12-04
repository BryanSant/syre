import { ChangeDetectionStrategy, Component, OnInit, computed, inject, signal } from '@angular/core';
import {
  AutopilotPolicyBundle,
  AutopilotPolicyUpdate,
  DECISION_ROUTE_CATEGORIES,
  DECISION_ROUTE_OPTIONS,
  DISPATCH_UNIT_OPTIONS,
  DispatchUnit,
  RECOVERY_ACTION_OPTIONS,
  RECOVERY_CATEGORIES,
  ROUTING_EXHAUSTION_OPTIONS,
  ROUTING_STAGES,
  ROUTING_STRATEGY_OPTIONS,
  RecoveryAction,
  RecoveryCategory,
  RecoveryPolicy,
  RecoveryStep,
  RoutingEntry,
  RoutingOnExhaustion,
  RoutingPolicy,
  RoutingRule,
  RoutingStage,
  RoutingStrategy,
} from '../../core/models/autopilot-policy.models';
import {
  AUTO_PERMISSION_TIMEOUT_OPTIONS,
  DecisionRouteTarget,
  QUESTION_AUTONOMY_OPTIONS,
  QuestionAutonomyLevel,
  QuestionSettings,
  SAFETY_VALVE_CATEGORIES,
} from '../../core/models/question.models';
import { ApiClientService } from '../../core/services/api-client.service';
import { FleetStore } from '../../core/state/fleet.store';

type PolicyTab = 'track1' | 'track2';

const DEFAULT_QUESTION_SETTINGS: QuestionSettings = {
  autonomy_level: 'manual',
  answer_source: 'recommendation',
  safety_valve_categories: ['risk', 'policy'],
  category_routes: {
    implementation: 'local_recommendation',
    tooling: 'local_recommendation',
    testing: 'local_recommendation',
    routine: 'local_recommendation',
    architecture: 'orchestrator',
    product: 'human_only',
    risk: 'human_only',
    policy: 'human_only',
  },
  auto_answer_hard_to_reverse: false,
  auto_delegate: [],
  delegation_grace_seconds: 600,
  auto_permission_timeout_seconds: 90,
};

/**
 * Two-Track Autopilot Policy Settings UI (SYR-8D5WZ):
 * - Track 1 · Pipeline & Routing: dispatch_unit, epic_affinity, per-stage routing_policy, recovery_policy ladders.
 * - Track 2 · Decisions: autonomy_level, delegation_grace_seconds, auto_permission_timeout_seconds,
 *   category_routes, auto_answer_hard_to_reverse, safety_valve_categories.
 * Supports fleet default and per-project scopes plus declarative JSON Export / Import.
 */
@Component({
  selector: 'sy-autopilot-policy-settings',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <section
      class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-4 fs-12"
      data-testid="autopilot-policy-settings"
      aria-labelledby="sy-ap-policy-title"
    >
      <div class="flex flex-wrap items-center justify-between gap-2">
        <div>
          <div id="sy-ap-policy-title" class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
            Autopilot Policy
          </div>
          <p class="m-0 mt-0.5 fs-11.5 text-[var(--sy-text-secondary)]">
            Declarative two-track fleet &amp; project policy for Pipeline execution and Decisions judgment.
          </p>
        </div>

        <div class="flex flex-wrap items-center gap-1.5">
          @if (fleet.projects().length > 0) {
            <select
              class="sy-field sy-field-sm fs-11 py-1"
              aria-label="Autopilot policy scope"
              data-testid="policy-scope-select"
              [value]="selectedProjectId()"
              (change)="selectScope($any($event.target).value)"
            >
              <option value="">Fleet default</option>
              @for (p of fleet.projects(); track p.id) {
                <option [value]="p.id">Project: {{ p.name }}</option>
              }
            </select>
          }

          <button
            type="button"
            class="sy-btn sy-btn-sm"
            data-testid="policy-export-btn"
            (click)="openExport()"
          >
            Export JSON
          </button>
          <button
            type="button"
            class="sy-btn sy-btn-sm"
            data-testid="policy-import-btn"
            (click)="openImport()"
          >
            Import JSON
          </button>
          <button
            type="button"
            class="sy-btn sy-btn-sm sy-btn-primary"
            data-testid="policy-save-btn"
            [disabled]="saving() || loading()"
            (click)="savePolicy()"
          >
            {{ saving() ? 'Saving…' : 'Save Policy' }}
          </button>
        </div>
      </div>

      @if (error()) {
        <div class="rounded-md bg-[#e05d5d]/10 px-3 py-2 text-[var(--sy-red)]" data-testid="policy-error">
          {{ error() }}
        </div>
      }
      @if (notice()) {
        <div class="rounded-md bg-[#69b879]/10 px-3 py-2 text-[var(--sy-green)]" data-testid="policy-notice">
          {{ notice() }}
        </div>
      }

      <!-- Declarative JSON Export / Import drawer -->
      @if (jsonMode()) {
        <div class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-3 space-y-2" data-testid="policy-json-panel">
          <div class="flex items-center justify-between gap-2">
            <span class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
              {{ jsonMode() === 'export' ? 'Declarative Policy JSON (Export)' : 'Import Declarative Policy JSON' }}
            </span>
            <div class="flex items-center gap-1.5">
              @if (jsonMode() === 'export') {
                <button type="button" class="sy-btn sy-btn-sm" data-testid="policy-copy-json-btn" (click)="copyExportJson()">
                  Copy JSON
                </button>
              } @else {
                <button
                  type="button"
                  class="sy-btn sy-btn-sm sy-btn-primary"
                  data-testid="policy-apply-import-btn"
                  [disabled]="saving()"
                  (click)="applyImportJson()"
                >
                  Validate &amp; Import
                </button>
              }
              <button type="button" class="sy-btn sy-btn-sm" (click)="jsonMode.set(null)">Close</button>
            </div>
          </div>
          <textarea
            rows="10"
            class="sy-field w-full font-mono-ide fs-11"
            data-testid="policy-json-textarea"
            [readOnly]="jsonMode() === 'export'"
            [value]="jsonBuffer()"
            (input)="jsonBuffer.set($any($event.target).value)"
            placeholder="Paste exported Autopilot policy JSON here..."
          ></textarea>
        </div>
      }

      <!-- Two-Track Tab Bar -->
      <div
        role="tablist"
        aria-label="Autopilot Policy Tracks"
        class="inline-flex items-center gap-1 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-1"
      >
        <button
          type="button"
          role="tab"
          data-testid="tab-track1"
          class="sy-hit rounded-[var(--sy-radius-sm)] px-3 py-1.5 fs-12 font-medium cursor-pointer transition-colors"
          [class]="activeTab() === 'track1'
            ? 'bg-[var(--sy-surface-2)] text-[var(--sy-text)] shadow-[var(--sy-shadow-raised)]'
            : 'text-[var(--sy-text-secondary)] hover:text-[var(--sy-text)]'"
          [attr.aria-selected]="activeTab() === 'track1'"
          (click)="activeTab.set('track1')"
        >
          Track 1 · Pipeline &amp; Routing
        </button>
        <button
          type="button"
          role="tab"
          data-testid="tab-track2"
          class="sy-hit rounded-[var(--sy-radius-sm)] px-3 py-1.5 fs-12 font-medium cursor-pointer transition-colors"
          [class]="activeTab() === 'track2'
            ? 'bg-[var(--sy-surface-2)] text-[var(--sy-text)] shadow-[var(--sy-shadow-raised)]'
            : 'text-[var(--sy-text-secondary)] hover:text-[var(--sy-text)]'"
          [attr.aria-selected]="activeTab() === 'track2'"
          (click)="activeTab.set('track2')"
        >
          Track 2 · Decisions
        </button>
      </div>

      @if (loading()) {
        <p class="text-[var(--sy-text-muted)]">Loading Autopilot policy…</p>
      } @else if (activeTab() === 'track1') {
        <!-- TRACK 1: Pipeline & Routing -->
        <div class="space-y-4" data-testid="track1-panel">
          <!-- Block A: Scheduling Granularity & Affinity -->
          <fieldset class="space-y-2.5 pt-1">
            <legend class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
              Scheduling &amp; Affinity
            </legend>
            <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
              <div>
                <label for="ap-dispatch-unit" class="block fs-11 text-[var(--sy-text-muted)] mb-1">Dispatch unit</label>
                <select
                  id="ap-dispatch-unit"
                  class="sy-field w-full"
                  data-testid="policy-dispatch-unit"
                  [value]="dispatchUnit()"
                  (change)="dispatchUnit.set($any($event.target).value)"
                >
                  @for (opt of dispatchUnitOptions; track opt.value) {
                    <option [value]="opt.value" [selected]="opt.value === dispatchUnit()">{{ opt.label }}</option>
                  }
                </select>
              </div>
              <div class="flex items-end pb-1">
                <label class="inline-flex items-center gap-2 cursor-pointer text-[var(--sy-text)]">
                  <input
                    type="checkbox"
                    data-testid="policy-epic-affinity"
                    [checked]="epicAffinity()"
                    (change)="epicAffinity.set($any($event.target).checked)"
                  />
                  <span>Epic machine affinity (keep sibling tickets on the same machine)</span>
                </label>
              </div>
            </div>
          </fieldset>

          <!-- Block B: Per-Stage Model & Subscription Routing -->
          <fieldset class="space-y-2.5 pt-3 border-t border-[var(--sy-hairline)]" data-testid="routing-policy-editor">
            <div class="flex flex-wrap items-center justify-between gap-2">
              <legend class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
                Per-Stage Routing Policy
              </legend>
              <button
                type="button"
                class="sy-btn sy-btn-sm"
                data-testid="add-routing-rule-btn"
                (click)="addRoutingRule(selectedStage())"
              >
                + Add rule
              </button>
            </div>

            <div class="flex flex-wrap gap-1" role="group" aria-label="Routing stages">
              @for (st of routingStages; track st.id) {
                <button
                  type="button"
                  class="sy-btn sy-btn-sm"
                  [class.sy-btn-soft]="selectedStage() === st.id"
                  [class.ring-1]="selectedStage() === st.id"
                  [class.ring-[var(--sy-blue)]]="selectedStage() === st.id"
                  [attr.data-testid]="'routing-stage-' + st.id"
                  (click)="selectedStage.set(st.id)"
                >
                  {{ st.label }}
                  @if (stageRulesCount(st.id) > 0) {
                    <span class="ml-1 opacity-75">({{ stageRulesCount(st.id) }})</span>
                  }
                </button>
              }
            </div>

            @if (activeStageRules().length === 0) {
              <p class="fs-11 text-[var(--sy-text-muted)] m-0">
                No routing rules configured for <span class="font-mono-ide text-[var(--sy-text)]">{{ selectedStage() }}</span>. Uses default agent/model selection.
              </p>
            } @else {
              <div class="space-y-2">
                @for (rule of activeStageRules(); track $index; let rIdx = $index) {
                  <div class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-3 space-y-2" [attr.data-testid]="'routing-rule-' + rIdx">
                    <div class="grid grid-cols-1 sm:grid-cols-3 gap-2">
                      <input
                        type="text"
                        class="sy-field sy-field-sm"
                        placeholder="Rule name"
                        [attr.data-testid]="'routing-rule-name-' + rIdx"
                        [value]="rule.name || ''"
                        (input)="updateRoutingRule(selectedStage(), rIdx, { name: $any($event.target).value })"
                      />
                      <select
                        class="sy-field sy-field-sm"
                        aria-label="Routing strategy"
                        [attr.data-testid]="'routing-rule-strategy-' + rIdx"
                        [value]="rule.strategy || 'priority_order'"
                        (change)="updateRoutingRule(selectedStage(), rIdx, { strategy: $any($event.target).value })"
                      >
                        @for (opt of routingStrategyOptions; track opt.value) {
                          <option [value]="opt.value" [selected]="opt.value === (rule.strategy || 'priority_order')">{{ opt.label }}</option>
                        }
                      </select>
                      <div class="flex items-center gap-1.5">
                        <select
                          class="sy-field sy-field-sm flex-1"
                          aria-label="On exhaustion behavior"
                          [attr.data-testid]="'routing-rule-exhaustion-' + rIdx"
                          [value]="rule.on_exhaustion || 'fallback_to_next'"
                          (change)="updateRoutingRule(selectedStage(), rIdx, { on_exhaustion: $any($event.target).value })"
                        >
                          @for (opt of routingExhaustionOptions; track opt.value) {
                            <option [value]="opt.value" [selected]="opt.value === (rule.on_exhaustion || 'fallback_to_next')">{{ opt.label }}</option>
                          }
                        </select>
                        <button
                          type="button"
                          class="sy-btn sy-btn-sm"
                          aria-label="Remove routing rule"
                          (click)="removeRoutingRule(selectedStage(), rIdx)"
                        >
                          ×
                        </button>
                      </div>
                    </div>

                    <div class="space-y-1.5">
                      @for (entry of rule.pool; track $index; let eIdx = $index) {
                        <div class="grid grid-cols-1 sm:grid-cols-4 gap-1.5 items-center">
                          <input
                            type="text"
                            class="sy-field sy-field-sm font-mono-ide"
                            placeholder="agent (e.g. claude)"
                            [attr.data-testid]="'routing-pool-agent-' + rIdx + '-' + eIdx"
                            [value]="entry.agent || ''"
                            (input)="updateRoutingEntry(selectedStage(), rIdx, eIdx, { agent: $any($event.target).value })"
                          />
                          <input
                            type="text"
                            class="sy-field sy-field-sm font-mono-ide"
                            placeholder="model (optional)"
                            [value]="entry.model || ''"
                            (input)="updateRoutingEntry(selectedStage(), rIdx, eIdx, { model: $any($event.target).value })"
                          />
                          <input
                            type="text"
                            class="sy-field sy-field-sm font-mono-ide"
                            placeholder="effort (low/med/high)"
                            [value]="entry.effort || ''"
                            (input)="updateRoutingEntry(selectedStage(), rIdx, eIdx, { effort: $any($event.target).value })"
                          />
                          <div class="flex items-center gap-1">
                            <input
                              type="text"
                              class="sy-field sy-field-sm font-mono-ide flex-1"
                              placeholder="account_id (opt)"
                              [value]="entry.account_id || ''"
                              (input)="updateRoutingEntry(selectedStage(), rIdx, eIdx, { account_id: $any($event.target).value })"
                            />
                            @if (rule.pool.length > 1) {
                              <button
                                type="button"
                                class="sy-btn sy-btn-sm"
                                aria-label="Remove pool entry"
                                (click)="removeRoutingEntry(selectedStage(), rIdx, eIdx)"
                              >
                                ×
                              </button>
                            }
                          </div>
                        </div>
                      }
                      <button
                        type="button"
                        class="sy-btn sy-btn-sm"
                        (click)="addRoutingEntry(selectedStage(), rIdx)"
                      >
                        + Pool entry
                      </button>
                    </div>
                  </div>
                }
              </div>
            }
          </fieldset>

          <!-- Block D: Failure Recovery Ladders -->
          <fieldset class="space-y-2.5 pt-3 border-t border-[var(--sy-hairline)]" data-testid="recovery-policy-editor">
            <legend class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
              Failure Recovery Ladders
            </legend>
            <p class="m-0 fs-11 text-[var(--sy-text-muted)]">
              Ordered deterministic steps executed when a ticket run fails in each category.
            </p>
            <div class="space-y-2">
              @for (cat of recoveryCategories; track cat.id) {
                <div
                  class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-2.5 space-y-1.5"
                  [attr.data-testid]="'recovery-category-' + cat.id"
                >
                  <div class="flex items-center justify-between gap-2">
                    <div>
                      <span class="font-medium text-[var(--sy-text)]">{{ cat.label }}</span>
                      <span class="ml-1.5 font-mono-ide fs-10.5 text-[var(--sy-text-muted)]">{{ cat.id }}</span>
                    </div>
                    <button
                      type="button"
                      class="sy-btn sy-btn-sm"
                      [attr.data-testid]="'recovery-add-step-' + cat.id"
                      (click)="addRecoveryStep(cat.id)"
                    >
                      + Step
                    </button>
                  </div>
                  <div class="flex flex-wrap items-center gap-1.5">
                    @for (step of ladderFor(cat.id); track $index; let sIdx = $index) {
                      <div class="inline-flex items-center gap-1 rounded-[var(--sy-radius-sm)] bg-[var(--sy-surface-card)] px-2 py-1 border border-[var(--sy-hairline)]">
                        <span class="fs-10.5 text-[var(--sy-text-muted)]">{{ sIdx + 1 }}.</span>
                        <select
                          class="sy-field sy-field-sm fs-11 py-0.5"
                          [attr.aria-label]="cat.label + ' step ' + (sIdx + 1) + ' action'"
                          [attr.data-testid]="'recovery-step-action-' + cat.id + '-' + sIdx"
                          [value]="step.action"
                          (change)="updateRecoveryStepAction(cat.id, sIdx, $any($event.target).value)"
                        >
                          @for (act of recoveryActionOptions; track act.value) {
                            <option [value]="act.value" [selected]="act.value === step.action">{{ act.label }}</option>
                          }
                        </select>
                        @if (step.action === 'retry_same') {
                          <input
                            type="number"
                            min="1"
                            max="10"
                            class="sy-field sy-field-sm w-14 fs-11 py-0.5 font-mono-ide"
                            [attr.aria-label]="cat.label + ' step ' + (sIdx + 1) + ' max attempts'"
                            [attr.data-testid]="'recovery-step-attempts-' + cat.id + '-' + sIdx"
                            [value]="step.max_attempts || 1"
                            (change)="updateRecoveryStepAttempts(cat.id, sIdx, +$any($event.target).value)"
                          />
                        }
                        @if (ladderFor(cat.id).length > 1) {
                          <button
                            type="button"
                            class="text-[var(--sy-text-muted)] hover:text-[var(--sy-red)] px-1 cursor-pointer"
                            [attr.aria-label]="'Remove step ' + (sIdx + 1)"
                            [attr.data-testid]="'recovery-remove-step-' + cat.id + '-' + sIdx"
                            (click)="removeRecoveryStep(cat.id, sIdx)"
                          >
                            ×
                          </button>
                        }
                      </div>
                      @if (sIdx < ladderFor(cat.id).length - 1) {
                        <span class="text-[var(--sy-text-muted)]">→</span>
                      }
                    }
                  </div>
                </div>
              }
            </div>
          </fieldset>
        </div>
      } @else {
        <!-- TRACK 2: Decisions -->
        <div class="space-y-4" data-testid="track2-panel">
          <!-- Autonomy Level -->
          <fieldset class="space-y-2 pt-1">
            <legend class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
              Decision Autonomy Level
            </legend>
            @if (selectedProjectId()) {
              <select
                class="sy-field w-full max-w-sm"
                data-testid="project-question-autonomy"
                [value]="projectQuestionAutonomy()"
                (change)="projectQuestionAutonomy.set($any($event.target).value)"
              >
                <option value="" [selected]="projectQuestionAutonomy() === ''">Inherit fleet default ({{ questionSettings().autonomy_level }})</option>
                @for (opt of autonomyOptions; track opt.value) {
                  <option [value]="opt.value" [selected]="opt.value === projectQuestionAutonomy()">{{ opt.label }}</option>
                }
              </select>
            } @else {
              <div class="space-y-1.5">
                @for (opt of autonomyOptions; track opt.value) {
                  <label class="flex items-start gap-2 cursor-pointer">
                    <input
                      type="radio"
                      name="ap-autonomy-level"
                      class="mt-0.5"
                      [attr.data-testid]="'ap-autonomy-' + opt.value"
                      [checked]="questionSettings().autonomy_level === opt.value"
                      (change)="patchQuestionSettings({ autonomy_level: opt.value })"
                    />
                    <span>
                      <span class="text-[var(--sy-text)] font-medium">{{ opt.label }}</span>
                      <span class="block fs-11 text-[var(--sy-text-muted)]">{{ opt.hint }}</span>
                    </span>
                  </label>
                }
              </div>
            }
          </fieldset>

          <!-- Grace & Auto Permission Timeouts -->
          <fieldset class="space-y-3 pt-3 border-t border-[var(--sy-hairline)]">
            <legend class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
              Countdowns &amp; Timers
            </legend>
            <label class="flex flex-wrap items-center gap-2">
              <span class="text-[var(--sy-text-secondary)]">Decision grace window (Auto-override / Orchestrator):</span>
              <input
                type="number"
                min="0"
                max="3600"
                class="sy-field sy-field-sm w-24 font-mono-ide"
                data-testid="ap-delegation-grace"
                [value]="questionSettings().delegation_grace_seconds"
                (change)="patchQuestionSettings({ delegation_grace_seconds: +$any($event.target).value })"
              />
              <span class="text-[var(--sy-text-muted)]">seconds (default 600s / 10m)</span>
            </label>

            <div class="space-y-1.5">
              <div class="fs-11 text-[var(--sy-text-secondary)]">Auto-mode permission countdown</div>
              <div class="flex flex-wrap gap-1" role="group" aria-label="Auto permission timeout presets">
                @for (opt of autoPermTimeoutOptions; track opt.value) {
                  <button
                    type="button"
                    class="sy-btn sy-btn-sm"
                    [class.sy-btn-soft]="questionSettings().auto_permission_timeout_seconds === opt.value"
                    [class.ring-1]="questionSettings().auto_permission_timeout_seconds === opt.value"
                    [class.ring-[var(--sy-blue)]]="questionSettings().auto_permission_timeout_seconds === opt.value"
                    [attr.aria-pressed]="questionSettings().auto_permission_timeout_seconds === opt.value"
                    [attr.data-testid]="'ap-perm-timeout-' + opt.value"
                    (click)="patchQuestionSettings({ auto_permission_timeout_seconds: opt.value })"
                  >
                    {{ opt.shortLabel }}
                  </button>
                }
              </div>
            </div>
          </fieldset>

          <!-- Tiered Category Routing -->
          <fieldset class="space-y-2 pt-3 border-t border-[var(--sy-hairline)]" data-testid="ap-category-routes">
            <legend class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
              Tiered Category Routing
            </legend>
            <div class="grid grid-cols-1 sm:grid-cols-2 gap-2">
              @for (cat of decisionRouteCategories; track cat.id) {
                <div class="flex items-center justify-between gap-2 rounded-[var(--sy-radius-sm)] bg-[var(--sy-surface-well)] px-2.5 py-1.5">
                  <span class="text-[var(--sy-text)]">{{ cat.label }}</span>
                  <select
                    class="sy-field sy-field-sm fs-11 py-0.5"
                    [attr.aria-label]="'Decision route for ' + cat.label"
                    [attr.data-testid]="'ap-route-' + cat.id"
                    [value]="categoryRouteFor(cat.id)"
                    (change)="setCategoryRoute(cat.id, $any($event.target).value)"
                  >
                    @for (opt of decisionRouteOptions; track opt.value) {
                      <option [value]="opt.value" [selected]="opt.value === categoryRouteFor(cat.id)">{{ opt.label }}</option>
                    }
                  </select>
                </div>
              }
            </div>
          </fieldset>

          <!-- Reversibility & Safety Valves -->
          <fieldset class="space-y-2.5 pt-3 border-t border-[var(--sy-hairline)]">
            <legend class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
              Escalation &amp; Safety Gates
            </legend>
            <label class="flex items-start gap-2 cursor-pointer">
              <input
                type="checkbox"
                class="mt-0.5"
                data-testid="ap-auto-answer-hard-to-reverse"
                [checked]="!!questionSettings().auto_answer_hard_to_reverse"
                (change)="patchQuestionSettings({ auto_answer_hard_to_reverse: $any($event.target).checked })"
              />
              <span>
                <span class="text-[var(--sy-text)] font-medium">Allow auto-answering hard-to-reverse questions</span>
                <span class="block fs-11 text-[var(--sy-text-muted)]">Off by default: questions marked hard_to_reverse always halt for human review.</span>
              </span>
            </label>

            <div class="space-y-1.5 pt-1">
              <div class="fs-11 text-[var(--sy-text-muted)]">Safety-valve categories (always halt for human review)</div>
              <div class="grid grid-cols-1 sm:grid-cols-2 gap-1.5">
                @for (c of safetyValveCategories; track c.id) {
                  <label class="flex items-start gap-2 cursor-pointer">
                    <input
                      type="checkbox"
                      class="mt-0.5"
                      [attr.data-testid]="'ap-safety-valve-' + c.id"
                      [checked]="isSafetyValve(c.id)"
                      (change)="toggleSafetyValve(c.id, $any($event.target).checked)"
                    />
                    <span>
                      <span class="text-[var(--sy-text)]">{{ c.label }}</span>
                      <span class="block fs-10.5 text-[var(--sy-text-muted)]">{{ c.hint }}</span>
                    </span>
                  </label>
                }
              </div>
            </div>
          </fieldset>
        </div>
      }
    </section>
  `,
})
export class AutopilotPolicySettingsComponent implements OnInit {
  private readonly api = inject(ApiClientService);
  readonly fleet = inject(FleetStore);

  readonly activeTab = signal<PolicyTab>('track1');
  readonly selectedProjectId = signal<string>('');
  readonly selectedStage = signal<RoutingStage>('implement');

  readonly loading = signal(false);
  readonly saving = signal(false);
  readonly error = signal('');
  readonly notice = signal('');

  // Track 1 state
  readonly dispatchUnit = signal<DispatchUnit>('epic');
  readonly epicAffinity = signal<boolean>(true);
  readonly routingPolicy = signal<RoutingPolicy>({ stages: {} });
  readonly recoveryPolicy = signal<RecoveryPolicy>({ ladders: {} });

  // Track 2 state
  readonly questionSettings = signal<QuestionSettings>({ ...DEFAULT_QUESTION_SETTINGS });
  readonly projectQuestionAutonomy = signal<string>('');

  // Export / Import JSON drawer
  readonly jsonMode = signal<'export' | 'import' | null>(null);
  readonly jsonBuffer = signal('');

  readonly dispatchUnitOptions = DISPATCH_UNIT_OPTIONS;
  readonly routingStages = ROUTING_STAGES;
  readonly routingStrategyOptions = ROUTING_STRATEGY_OPTIONS;
  readonly routingExhaustionOptions = ROUTING_EXHAUSTION_OPTIONS;
  readonly recoveryCategories = RECOVERY_CATEGORIES;
  readonly recoveryActionOptions = RECOVERY_ACTION_OPTIONS;
  readonly autonomyOptions = QUESTION_AUTONOMY_OPTIONS;
  readonly autoPermTimeoutOptions = AUTO_PERMISSION_TIMEOUT_OPTIONS;
  readonly decisionRouteCategories = DECISION_ROUTE_CATEGORIES;
  readonly decisionRouteOptions = DECISION_ROUTE_OPTIONS;
  readonly safetyValveCategories = SAFETY_VALVE_CATEGORIES;

  readonly activeStageRules = computed<RoutingRule[]>(() => {
    const stages = this.routingPolicy().stages;
    return stages?.[this.selectedStage()] ?? [];
  });

  async ngOnInit(): Promise<void> {
    await this.loadPolicy();
  }

  async selectScope(projectId: string): Promise<void> {
    this.selectedProjectId.set(projectId);
    this.jsonMode.set(null);
    await this.loadPolicy();
  }

  async loadPolicy(): Promise<void> {
    this.loading.set(true);
    this.error.set('');
    this.notice.set('');
    try {
      const pid = this.selectedProjectId() || undefined;
      const bundle = await this.api.getAutopilotPolicy(pid);
      this.applyBundle(bundle);
    } catch (e: unknown) {
      this.error.set(e instanceof Error ? e.message : 'Failed to load Autopilot policy.');
    } finally {
      this.loading.set(false);
    }
  }

  private applyBundle(bundle: AutopilotPolicyBundle): void {
    this.dispatchUnit.set(bundle.dispatch_unit ?? 'epic');
    this.epicAffinity.set(bundle.epic_affinity ?? true);
    this.routingPolicy.set({
      stages: bundle.routing_policy?.stages ? structuredClone(bundle.routing_policy.stages) : {},
    });
    this.recoveryPolicy.set({
      ladders: bundle.recovery_policy?.ladders ? structuredClone(bundle.recovery_policy.ladders) : {},
    });
    this.questionSettings.set({
      ...DEFAULT_QUESTION_SETTINGS,
      ...(bundle.question_settings ?? {}),
      category_routes: {
        ...(DEFAULT_QUESTION_SETTINGS.category_routes ?? {}),
        ...(bundle.question_settings?.category_routes ?? {}),
      },
      safety_valve_categories: [...(bundle.question_settings?.safety_valve_categories ?? ['risk', 'policy'])],
      auto_delegate: [...(bundle.question_settings?.auto_delegate ?? [])],
    });
    this.projectQuestionAutonomy.set(bundle.project_question_autonomy ?? '');
  }

  private buildUpdatePayload(): AutopilotPolicyUpdate {
    const stages = this.routingPolicy().stages ?? {};
    const nonEmptyStages: Partial<Record<RoutingStage, RoutingRule[]>> = {};
    for (const [k, v] of Object.entries(stages) as Array<[RoutingStage, RoutingRule[] | undefined]>) {
      if (v && v.length > 0) {
        nonEmptyStages[k] = v;
      }
    }
    const hasRouting = Object.keys(nonEmptyStages).length > 0;
    const update: AutopilotPolicyUpdate = {
      dispatch_unit: this.dispatchUnit(),
      epic_affinity: this.epicAffinity(),
      routing_policy: hasRouting ? { stages: nonEmptyStages } : undefined,
      clear_routing_policy: !hasRouting,
      recovery_policy: this.recoveryPolicy(),
    };
    if (this.selectedProjectId()) {
      update.project_question_autonomy = this.projectQuestionAutonomy();
    } else {
      update.question_settings = this.questionSettings();
    }
    return update;
  }

  async savePolicy(): Promise<void> {
    this.saving.set(true);
    this.error.set('');
    this.notice.set('');
    try {
      const pid = this.selectedProjectId() || undefined;
      const saved = await this.api.putAutopilotPolicy(this.buildUpdatePayload(), pid);
      this.applyBundle(saved);
      this.notice.set('Autopilot policy saved.');
    } catch (e: unknown) {
      this.error.set(e instanceof Error ? e.message : 'Failed to save Autopilot policy.');
    } finally {
      this.saving.set(false);
    }
  }

  // --- Routing policy editor helpers ---

  stageRulesCount(stage: RoutingStage): number {
    return this.routingPolicy().stages?.[stage]?.length ?? 0;
  }

  addRoutingRule(stage: RoutingStage): void {
    const next = structuredClone(this.routingPolicy().stages ?? {});
    const rules = next[stage] ?? [];
    rules.push({
      name: `${stage}-rule-${rules.length + 1}`,
      strategy: 'priority_order',
      on_exhaustion: 'fallback_to_next',
      pool: [{ agent: 'claude' }],
    });
    next[stage] = rules;
    this.routingPolicy.set({ stages: next });
  }

  removeRoutingRule(stage: RoutingStage, idx: number): void {
    const next = structuredClone(this.routingPolicy().stages ?? {});
    const rules = (next[stage] ?? []).filter((_, i) => i !== idx);
    if (rules.length === 0) {
      delete next[stage];
    } else {
      next[stage] = rules;
    }
    this.routingPolicy.set({ stages: next });
  }

  updateRoutingRule(stage: RoutingStage, idx: number, patch: Partial<RoutingRule>): void {
    const next = structuredClone(this.routingPolicy().stages ?? {});
    const rules = next[stage] ?? [];
    if (!rules[idx]) return;
    rules[idx] = { ...rules[idx], ...patch };
    next[stage] = rules;
    this.routingPolicy.set({ stages: next });
  }

  addRoutingEntry(stage: RoutingStage, ruleIdx: number): void {
    const next = structuredClone(this.routingPolicy().stages ?? {});
    const rule = next[stage]?.[ruleIdx];
    if (!rule) return;
    rule.pool = [...rule.pool, { agent: '' }];
    this.routingPolicy.set({ stages: next });
  }

  removeRoutingEntry(stage: RoutingStage, ruleIdx: number, entryIdx: number): void {
    const next = structuredClone(this.routingPolicy().stages ?? {});
    const rule = next[stage]?.[ruleIdx];
    if (!rule || rule.pool.length <= 1) return;
    rule.pool = rule.pool.filter((_, i) => i !== entryIdx);
    this.routingPolicy.set({ stages: next });
  }

  updateRoutingEntry(stage: RoutingStage, ruleIdx: number, entryIdx: number, patch: Partial<RoutingEntry>): void {
    const next = structuredClone(this.routingPolicy().stages ?? {});
    const rule = next[stage]?.[ruleIdx];
    if (!rule || !rule.pool[entryIdx]) return;
    rule.pool[entryIdx] = { ...rule.pool[entryIdx], ...patch };
    this.routingPolicy.set({ stages: next });
  }

  // --- Recovery ladder helpers ---

  ladderFor(cat: RecoveryCategory): RecoveryStep[] {
    return this.recoveryPolicy().ladders?.[cat] ?? [{ action: 'escalate_to_decisions' }];
  }

  addRecoveryStep(cat: RecoveryCategory): void {
    const next = structuredClone(this.recoveryPolicy().ladders ?? {});
    const cur = [...this.ladderFor(cat)];
    cur.push({ action: 'escalate_to_decisions' });
    next[cat] = cur;
    this.recoveryPolicy.set({ ladders: next });
  }

  removeRecoveryStep(cat: RecoveryCategory, idx: number): void {
    const next = structuredClone(this.recoveryPolicy().ladders ?? {});
    const cur = this.ladderFor(cat).filter((_, i) => i !== idx);
    if (cur.length === 0) return;
    next[cat] = cur;
    this.recoveryPolicy.set({ ladders: next });
  }

  updateRecoveryStepAction(cat: RecoveryCategory, idx: number, action: RecoveryAction): void {
    const next = structuredClone(this.recoveryPolicy().ladders ?? {});
    const cur = [...this.ladderFor(cat)];
    if (!cur[idx]) return;
    cur[idx] = action === 'retry_same' ? { action, max_attempts: cur[idx].max_attempts || 1 } : { action };
    next[cat] = cur;
    this.recoveryPolicy.set({ ladders: next });
  }

  updateRecoveryStepAttempts(cat: RecoveryCategory, idx: number, maxAttempts: number): void {
    const next = structuredClone(this.recoveryPolicy().ladders ?? {});
    const cur = [...this.ladderFor(cat)];
    if (!cur[idx]) return;
    const clamped = Math.max(1, Math.min(10, Math.round(maxAttempts || 1)));
    cur[idx] = { ...cur[idx], max_attempts: clamped };
    next[cat] = cur;
    this.recoveryPolicy.set({ ladders: next });
  }

  // --- Track 2 Decisions helpers ---

  patchQuestionSettings(patch: Partial<QuestionSettings>): void {
    this.questionSettings.set({ ...this.questionSettings(), ...patch });
  }

  categoryRouteFor(cat: string): DecisionRouteTarget {
    return this.questionSettings().category_routes?.[cat] ?? 'local_recommendation';
  }

  setCategoryRoute(cat: string, target: DecisionRouteTarget): void {
    const cur = { ...(this.questionSettings().category_routes ?? {}) };
    cur[cat] = target;
    this.patchQuestionSettings({ category_routes: cur });
  }

  isSafetyValve(cat: string): boolean {
    return this.questionSettings().safety_valve_categories.includes(cat);
  }

  toggleSafetyValve(cat: string, checked: boolean): void {
    const set = new Set(this.questionSettings().safety_valve_categories);
    if (checked) set.add(cat);
    else set.delete(cat);
    this.patchQuestionSettings({ safety_valve_categories: Array.from(set) });
  }

  // --- Declarative JSON Export / Import ---

  openExport(): void {
    this.error.set('');
    this.notice.set('');
    const exportObj = {
      scope: this.selectedProjectId() ? 'project' : 'fleet',
      ...(this.selectedProjectId() ? { project_id: this.selectedProjectId() } : {}),
      ...this.buildUpdatePayload(),
    };
    this.jsonBuffer.set(JSON.stringify(exportObj, null, 2));
    this.jsonMode.set('export');
  }

  openImport(): void {
    this.error.set('');
    this.notice.set('');
    this.jsonBuffer.set('');
    this.jsonMode.set('import');
  }

  async copyExportJson(): Promise<void> {
    try {
      await navigator.clipboard?.writeText(this.jsonBuffer());
      this.notice.set('Copied declarative policy JSON to clipboard.');
    } catch {
      this.notice.set('Select and copy the JSON above.');
    }
  }

  async applyImportJson(): Promise<void> {
    this.error.set('');
    this.notice.set('');
    let parsed: AutopilotPolicyUpdate;
    try {
      parsed = JSON.parse(this.jsonBuffer()) as AutopilotPolicyUpdate;
      if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
        throw new Error('Policy JSON must be an object.');
      }
    } catch (e: unknown) {
      this.error.set(e instanceof Error ? `Invalid JSON: ${e.message}` : 'Invalid JSON.');
      return;
    }

    this.saving.set(true);
    try {
      const pid = this.selectedProjectId() || undefined;
      const saved = await this.api.putAutopilotPolicy(parsed, pid);
      this.applyBundle(saved);
      this.jsonMode.set(null);
      this.notice.set('Declarative Autopilot policy imported and applied.');
    } catch (e: unknown) {
      this.error.set(e instanceof Error ? e.message : 'Import failed validation.');
    } finally {
      this.saving.set(false);
    }
  }
}
