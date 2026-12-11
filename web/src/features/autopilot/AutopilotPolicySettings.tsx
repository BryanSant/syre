import { For, Show, createMemo, createSignal, onSettled } from 'solid-js';
import { useApp } from '../../core/app-context';
import { onTabListKeyDown } from '../../shared/tablist-keys';
import {
  type AutopilotPolicyBundle,
  type AutopilotPolicyUpdate,
  DECISION_ROUTE_CATEGORIES,
  DECISION_ROUTE_OPTIONS,
  DISPATCH_UNIT_OPTIONS,
  type DispatchUnit,
  RECOVERY_ACTION_OPTIONS,
  RECOVERY_CATEGORIES,
  ROUTING_EXHAUSTION_OPTIONS,
  ROUTING_STAGES,
  ROUTING_STRATEGY_OPTIONS,
  type RecoveryAction,
  type RecoveryCategory,
  type RecoveryPolicy,
  type RecoveryStep,
  type RoutingEntry,
  type RoutingOnExhaustion,
  type RoutingPolicy,
  type RoutingRule,
  type RoutingStage,
  type RoutingStrategy,
} from '../../core/models/autopilot-policy.models';
import {
  AUTO_PERMISSION_TIMEOUT_OPTIONS,
  type DecisionRouteTarget,
  PROSE_CLASSIFIER_OPTIONS,
  type ProseClassifierMode,
  QUESTION_AUTONOMY_OPTIONS,
  type QuestionSettings,
  SAFETY_VALVE_CATEGORIES,
} from '../../core/models/question.models';
import { errorText } from '../../shared/error-text';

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
  prose_classifier: 'asking_agent',
  prose_classifier_agent: '',
};

/**
 * Two-Track Autopilot Policy Settings UI (SYR-8D5WZ):
 * - Track 1 · Queue & Routing: `dispatch_unit`, `epic_affinity`, per-stage `routing_policy`, `recovery_policy` ladders.
 * - Track 2 · Decisions: `autonomy_level`, `delegation_grace_seconds`, `auto_permission_timeout_seconds`,
 *   `category_routes`, `auto_answer_hard_to_reverse`, `safety_valve_categories`, and which agent reads
 *   the closing messages the question detector is unsure of (`prose_classifier`, `prose_classifier_agent`).
 * Supports fleet default and per-project scopes plus declarative JSON Export / Import.
 */
export function AutopilotPolicySettings() {
  const app = useApp();

  const [activeTab, setActiveTab] = createSignal<PolicyTab>('track1');
  const [selectedProjectId, setSelectedProjectId] = createSignal<string>('');
  const [selectedStage, setSelectedStage] = createSignal<RoutingStage>('implement');

  const [loading, setLoading] = createSignal(false);
  const [saving, setSaving] = createSignal(false);
  const [error, setError] = createSignal('');
  const [notice, setNotice] = createSignal('');

  // Track 1 state
  const [dispatchUnit, setDispatchUnit] = createSignal<DispatchUnit>('epic');
  const [epicAffinity, setEpicAffinity] = createSignal<boolean>(true);
  const [routingPolicy, setRoutingPolicy] = createSignal<RoutingPolicy>({ stages: {} });
  const [recoveryPolicy, setRecoveryPolicy] = createSignal<RecoveryPolicy>({ ladders: {} });

  // Track 2 state
  const [questionSettings, setQuestionSettings] = createSignal<QuestionSettings>({
    ...DEFAULT_QUESTION_SETTINGS,
  });
  const [projectQuestionAutonomy, setProjectQuestionAutonomy] = createSignal<string>('');

  // Export / Import JSON drawer
  const [jsonMode, setJsonMode] = createSignal<'export' | 'import' | null>(null);
  const [jsonBuffer, setJsonBuffer] = createSignal('');

  const activeStageRules = createMemo<RoutingRule[]>(() => {
    const stages = routingPolicy().stages;
    return stages?.[selectedStage()] ?? [];
  });

  function applyBundle(bundle: AutopilotPolicyBundle): void {
    setDispatchUnit(bundle.dispatch_unit ?? 'epic');
    setEpicAffinity(bundle.epic_affinity ?? true);
    setRoutingPolicy({
      stages: bundle.routing_policy?.stages ? structuredClone(bundle.routing_policy.stages) : {},
    });
    setRecoveryPolicy({
      ladders: bundle.recovery_policy?.ladders
        ? structuredClone(bundle.recovery_policy.ladders)
        : {},
    });
    setQuestionSettings({
      ...DEFAULT_QUESTION_SETTINGS,
      ...(bundle.question_settings ?? {}),
      category_routes: {
        ...(DEFAULT_QUESTION_SETTINGS.category_routes ?? {}),
        ...(bundle.question_settings?.category_routes ?? {}),
      },
      safety_valve_categories: [
        ...(bundle.question_settings?.safety_valve_categories ?? ['risk', 'policy']),
      ],
      auto_delegate: [...(bundle.question_settings?.auto_delegate ?? [])],
    });
    setProjectQuestionAutonomy(bundle.project_question_autonomy ?? '');
  }

  async function loadPolicy(): Promise<void> {
    setLoading(true);
    setError('');
    setNotice('');
    try {
      const pid = selectedProjectId() || undefined;
      const bundle = await app.api.getAutopilotPolicy(pid);
      applyBundle(bundle);
    } catch (e: unknown) {
      setError(errorText(e, 'Failed to load Autopilot policy.'));
    } finally {
      setLoading(false);
    }
  }

  onSettled(() => {
    void loadPolicy();
  });

  async function selectScope(projectId: string): Promise<void> {
    setSelectedProjectId(projectId);
    setJsonMode(null);
    await loadPolicy();
  }

  function buildUpdatePayload(): AutopilotPolicyUpdate {
    const stages = routingPolicy().stages ?? {};
    const nonEmptyStages: Partial<Record<RoutingStage, RoutingRule[]>> = {};
    for (const [k, v] of Object.entries(stages) as Array<
      [RoutingStage, RoutingRule[] | undefined]
    >) {
      if (v && v.length > 0) {
        nonEmptyStages[k] = v;
      }
    }
    const hasRouting = Object.keys(nonEmptyStages).length > 0;
    const update: AutopilotPolicyUpdate = {
      dispatch_unit: dispatchUnit(),
      epic_affinity: epicAffinity(),
      routing_policy: hasRouting ? { stages: nonEmptyStages } : undefined,
      clear_routing_policy: !hasRouting,
      recovery_policy: recoveryPolicy(),
    };
    if (selectedProjectId()) {
      update.project_question_autonomy = projectQuestionAutonomy();
    } else {
      update.question_settings = questionSettings();
    }
    return update;
  }

  async function savePolicy(): Promise<void> {
    setError('');
    setNotice('');
    const qs = questionSettings();
    if (!selectedProjectId() && qs.prose_classifier === 'named_agent' && !qs.prose_classifier_agent) {
      setError('Question reading: pick the agent that reads for all, or choose another option.');
      return;
    }
    setSaving(true);
    try {
      const pid = selectedProjectId() || undefined;
      const saved = await app.api.putAutopilotPolicy(buildUpdatePayload(), pid);
      applyBundle(saved);
      setNotice('Autopilot policy saved.');
    } catch (e: unknown) {
      setError(errorText(e, 'Failed to save Autopilot policy.'));
    } finally {
      setSaving(false);
    }
  }

  // --- Routing policy editor helpers ---

  function stageRulesCount(stage: RoutingStage): number {
    return routingPolicy().stages?.[stage]?.length ?? 0;
  }

  function addRoutingRule(stage: RoutingStage): void {
    const next = structuredClone(routingPolicy().stages ?? {});
    const rules = next[stage] ?? [];
    rules.push({
      name: `${stage}-rule-${rules.length + 1}`,
      strategy: 'priority_order',
      on_exhaustion: 'fallback_to_next',
      pool: [{ agent: 'claude' }],
    });
    next[stage] = rules;
    setRoutingPolicy({ stages: next });
  }

  function removeRoutingRule(stage: RoutingStage, idx: number): void {
    const next = structuredClone(routingPolicy().stages ?? {});
    const rules = (next[stage] ?? []).filter((_, i) => i !== idx);
    if (rules.length === 0) {
      delete next[stage];
    } else {
      next[stage] = rules;
    }
    setRoutingPolicy({ stages: next });
  }

  function updateRoutingRule(stage: RoutingStage, idx: number, patch: Partial<RoutingRule>): void {
    const next = structuredClone(routingPolicy().stages ?? {});
    const rules = next[stage] ?? [];
    if (!rules[idx]) return;
    rules[idx] = { ...rules[idx], ...patch };
    next[stage] = rules;
    setRoutingPolicy({ stages: next });
  }

  function addRoutingEntry(stage: RoutingStage, ruleIdx: number): void {
    const next = structuredClone(routingPolicy().stages ?? {});
    const rule = next[stage]?.[ruleIdx];
    if (!rule) return;
    rule.pool = [...rule.pool, { agent: '' }];
    setRoutingPolicy({ stages: next });
  }

  function removeRoutingEntry(stage: RoutingStage, ruleIdx: number, entryIdx: number): void {
    const next = structuredClone(routingPolicy().stages ?? {});
    const rule = next[stage]?.[ruleIdx];
    if (!rule || rule.pool.length <= 1) return;
    rule.pool = rule.pool.filter((_, i) => i !== entryIdx);
    setRoutingPolicy({ stages: next });
  }

  function updateRoutingEntry(
    stage: RoutingStage,
    ruleIdx: number,
    entryIdx: number,
    patch: Partial<RoutingEntry>,
  ): void {
    const next = structuredClone(routingPolicy().stages ?? {});
    const rule = next[stage]?.[ruleIdx];
    if (!rule || !rule.pool[entryIdx]) return;
    rule.pool[entryIdx] = { ...rule.pool[entryIdx], ...patch };
    setRoutingPolicy({ stages: next });
  }

  // --- Recovery ladder helpers ---

  function ladderFor(cat: RecoveryCategory): RecoveryStep[] {
    return recoveryPolicy().ladders?.[cat] ?? [{ action: 'escalate_to_decisions' }];
  }

  function addRecoveryStep(cat: RecoveryCategory): void {
    const next = structuredClone(recoveryPolicy().ladders ?? {});
    const cur = [...ladderFor(cat)];
    cur.push({ action: 'escalate_to_decisions' });
    next[cat] = cur;
    setRecoveryPolicy({ ladders: next });
  }

  function removeRecoveryStep(cat: RecoveryCategory, idx: number): void {
    const next = structuredClone(recoveryPolicy().ladders ?? {});
    const cur = ladderFor(cat).filter((_, i) => i !== idx);
    if (cur.length === 0) return;
    next[cat] = cur;
    setRecoveryPolicy({ ladders: next });
  }

  function updateRecoveryStepAction(
    cat: RecoveryCategory,
    idx: number,
    action: RecoveryAction,
  ): void {
    const next = structuredClone(recoveryPolicy().ladders ?? {});
    const cur = [...ladderFor(cat)];
    if (!cur[idx]) return;
    cur[idx] =
      action === 'retry_same'
        ? { action, max_attempts: cur[idx].max_attempts || 1 }
        : { action };
    next[cat] = cur;
    setRecoveryPolicy({ ladders: next });
  }

  function updateRecoveryStepAttempts(
    cat: RecoveryCategory,
    idx: number,
    maxAttempts: number,
  ): void {
    const next = structuredClone(recoveryPolicy().ladders ?? {});
    const cur = [...ladderFor(cat)];
    if (!cur[idx]) return;
    const clamped = Math.max(1, Math.min(10, Math.round(maxAttempts || 1)));
    cur[idx] = { ...cur[idx], max_attempts: clamped };
    next[cat] = cur;
    setRecoveryPolicy({ ladders: next });
  }

  // --- Track 2 Decisions helpers ---

  function patchQuestionSettings(patch: Partial<QuestionSettings>): void {
    setQuestionSettings((cur) => ({ ...cur, ...patch }));
  }

  /** The agents that can read questions: those the fleet has a chat account for. */
  const classifierAgents = createMemo<string[]>(() => {
    const agents = new Set<string>();
    for (const a of app.agentAccounts.accounts()) {
      if (a.chat_supported && a.agent) agents.add(a.agent);
    }
    return [...agents].sort();
  });

  /** The mode is saved with its agent: the one picked for `named_agent`, none otherwise. */
  function setProseClassifier(mode: ProseClassifierMode): void {
    patchQuestionSettings({ prose_classifier: mode, prose_classifier_agent: '' });
  }

  function categoryRouteFor(cat: string): DecisionRouteTarget {
    return questionSettings().category_routes?.[cat] ?? 'local_recommendation';
  }

  function setCategoryRoute(cat: string, target: DecisionRouteTarget): void {
    const cur = { ...(questionSettings().category_routes ?? {}) };
    cur[cat] = target;
    patchQuestionSettings({ category_routes: cur });
  }

  function isSafetyValve(cat: string): boolean {
    return questionSettings().safety_valve_categories.includes(cat);
  }

  function toggleSafetyValve(cat: string, checked: boolean): void {
    const set = new Set(questionSettings().safety_valve_categories);
    if (checked) set.add(cat);
    else set.delete(cat);
    patchQuestionSettings({ safety_valve_categories: Array.from(set) });
  }

  // --- Declarative JSON Export / Import ---

  function openExport(): void {
    setError('');
    setNotice('');
    const exportObj = {
      scope: selectedProjectId() ? 'project' : 'fleet',
      ...(selectedProjectId() ? { project_id: selectedProjectId() } : {}),
      ...buildUpdatePayload(),
    };
    setJsonBuffer(JSON.stringify(exportObj, null, 2));
    setJsonMode('export');
  }

  function openImport(): void {
    setError('');
    setNotice('');
    setJsonBuffer('');
    setJsonMode('import');
  }

  async function copyExportJson(): Promise<void> {
    try {
      await navigator.clipboard?.writeText(jsonBuffer());
      setNotice('Copied declarative policy JSON to clipboard.');
    } catch {
      setNotice('Select and copy the JSON above.');
    }
  }

  async function applyImportJson(): Promise<void> {
    setError('');
    setNotice('');
    let parsed: AutopilotPolicyUpdate;
    try {
      parsed = JSON.parse(jsonBuffer()) as AutopilotPolicyUpdate;
      if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
        throw new Error('Policy JSON must be an object.');
      }
    } catch (e: unknown) {
      setError(e instanceof Error ? `Invalid JSON: ${e.message}` : 'Invalid JSON.');
      return;
    }

    setSaving(true);
    try {
      const pid = selectedProjectId() || undefined;
      const saved = await app.api.putAutopilotPolicy(parsed, pid);
      applyBundle(saved);
      setJsonMode(null);
      setNotice('Declarative Autopilot policy imported and applied.');
    } catch (e: unknown) {
      setError(errorText(e, 'Import failed validation.'));
    } finally {
      setSaving(false);
    }
  }

  return (
    <section
      class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-4 fs-12"
      data-testid="autopilot-policy-settings"
      aria-labelledby="sy-ap-policy-title"
    >
      <div class="flex flex-wrap items-center justify-between gap-2">
        <div>
          <div
            id="sy-ap-policy-title"
            class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]"
          >
            Autopilot Policy
          </div>
          <p class="m-0 mt-0.5 fs-11.5 text-[var(--sy-text-secondary)]">
            Declarative two-track fleet &amp; project policy for Queue execution and Decisions
            judgment.
          </p>
        </div>

        <div class="flex flex-wrap items-center gap-1.5">
          <Show when={app.fleet.projects().length > 0}>
            <select
              class="sy-field sy-field-sm fs-11 py-1"
              aria-label="Autopilot policy scope"
              data-testid="policy-scope-select"
              value={selectedProjectId()}
              onChange={(e) => void selectScope(e.currentTarget.value)}
            >
              <option value="">Fleet default</option>
              <For each={app.fleet.projects()} keyed={(p) => p.id}>
                {(p) => <option value={p().id}>Project: {p().name}</option>}
              </For>
            </select>
          </Show>

          <button
            type="button"
            class="sy-btn sy-btn-sm"
            data-testid="policy-export-btn"
            onClick={openExport}
          >
            Export JSON
          </button>
          <button
            type="button"
            class="sy-btn sy-btn-sm"
            data-testid="policy-import-btn"
            onClick={openImport}
          >
            Import JSON
          </button>
          <button
            type="button"
            class="sy-btn sy-btn-sm sy-btn-primary"
            data-testid="policy-save-btn"
            disabled={saving() || loading()}
            onClick={() => void savePolicy()}
          >
            {saving() ? 'Saving…' : 'Save Policy'}
          </button>
        </div>
      </div>

      <Show when={error()}>
        {(err) => (
          <div
            class="rounded-md bg-[var(--sy-red-soft)] px-3 py-2 text-[var(--sy-red)]"
            data-testid="policy-error"
          >
            {err()}
          </div>
        )}
      </Show>

      <Show when={notice()}>
        {(msg) => (
          <div
            class="rounded-md bg-[var(--sy-green-soft)] px-3 py-2 text-[var(--sy-green)]"
            data-testid="policy-notice"
          >
            {msg()}
          </div>
        )}
      </Show>

      {/* Declarative JSON Export / Import drawer */}
      <Show when={jsonMode()}>
        {(mode) => (
          <div
            class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-3 space-y-2"
            data-testid="policy-json-panel"
          >
            <div class="flex items-center justify-between gap-2">
              <span class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
                {mode() === 'export'
                  ? 'Declarative Policy JSON (Export)'
                  : 'Import Declarative Policy JSON'}
              </span>
              <div class="flex items-center gap-1.5">
                <Show
                  when={mode() === 'export'}
                  fallback={
                    <button
                      type="button"
                      class="sy-btn sy-btn-sm sy-btn-primary"
                      data-testid="policy-apply-import-btn"
                      disabled={saving()}
                      onClick={() => void applyImportJson()}
                    >
                      Validate &amp; Import
                    </button>
                  }
                >
                  <button
                    type="button"
                    class="sy-btn sy-btn-sm"
                    data-testid="policy-copy-json-btn"
                    onClick={() => void copyExportJson()}
                  >
                    Copy JSON
                  </button>
                </Show>
                <button type="button" class="sy-btn sy-btn-sm" onClick={() => setJsonMode(null)}>
                  Close
                </button>
              </div>
            </div>
            <textarea
              rows={10}
              class="sy-field w-full font-mono-ide fs-11"
              data-testid="policy-json-textarea"
              aria-label="Autopilot policy JSON"
              readonly={mode() === 'export'}
              value={jsonBuffer()}
              onInput={(e) => setJsonBuffer(e.currentTarget.value)}
              placeholder="Paste exported Autopilot policy JSON here..."
            />
          </div>
        )}
      </Show>

      {/* Two-Track Tab Bar */}
      <div
        role="tablist"
        aria-label="Autopilot Policy Tracks"
        onKeyDown={onTabListKeyDown}
        class="inline-flex items-center gap-1 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-1"
      >
        <button
          type="button"
          role="tab"
          data-testid="tab-track1"
          class={[
            'sy-hit rounded-[var(--sy-radius-sm)] px-3 py-1.5 fs-12 font-medium cursor-pointer transition-colors',
            {
              'bg-[var(--sy-surface-2)] text-[var(--sy-text)] shadow-[var(--sy-shadow-raised)]':
                activeTab() === 'track1',
              'text-[var(--sy-text-secondary)] hover:text-[var(--sy-text)]':
                activeTab() !== 'track1',
            },
          ]}
          aria-selected={activeTab() === 'track1' ? 'true' : 'false'}
          tabindex={activeTab() === 'track1' ? 0 : -1}
          onClick={() => setActiveTab('track1')}
        >
          Track 1 · Queue &amp; Routing
        </button>
        <button
          type="button"
          role="tab"
          data-testid="tab-track2"
          class={[
            'sy-hit rounded-[var(--sy-radius-sm)] px-3 py-1.5 fs-12 font-medium cursor-pointer transition-colors',
            {
              'bg-[var(--sy-surface-2)] text-[var(--sy-text)] shadow-[var(--sy-shadow-raised)]':
                activeTab() === 'track2',
              'text-[var(--sy-text-secondary)] hover:text-[var(--sy-text)]':
                activeTab() !== 'track2',
            },
          ]}
          aria-selected={activeTab() === 'track2' ? 'true' : 'false'}
          tabindex={activeTab() === 'track2' ? 0 : -1}
          onClick={() => setActiveTab('track2')}
        >
          Track 2 · Decisions
        </button>
      </div>

      <Show
        when={!loading()}
        fallback={<p class="text-[var(--sy-text-muted)]">Loading Autopilot policy…</p>}
      >
        <Show
          when={activeTab() === 'track1'}
          fallback={
            /* TRACK 2: Decisions */
            <div class="space-y-4" data-testid="track2-panel">
              {/* Autonomy Level */}
              <fieldset class="space-y-2 pt-1">
                <legend class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
                  Decision Autonomy Level
                </legend>
                <Show
                  when={selectedProjectId()}
                  fallback={
                    <div class="space-y-1.5">
                      <For each={QUESTION_AUTONOMY_OPTIONS}>
                        {(opt) => (
                          <label class="flex items-start gap-2 cursor-pointer">
                            <input
                              type="radio"
                              name="ap-autonomy-level"
                              class="mt-0.5"
                              data-testid={`ap-autonomy-${opt.value}`}
                              checked={questionSettings().autonomy_level === opt.value}
                              onChange={() => patchQuestionSettings({ autonomy_level: opt.value })}
                            />
                            <span>
                              <span class="text-[var(--sy-text)] font-medium">{opt.label}</span>
                              <span class="block fs-11 text-[var(--sy-text-muted)]">
                                {opt.hint}
                              </span>
                            </span>
                          </label>
                        )}
                      </For>
                    </div>
                  }
                >
                  <select
                    class="sy-field w-full max-w-sm"
                    data-testid="project-question-autonomy"
                    aria-label="Decision autonomy level for this project"
                    value={projectQuestionAutonomy()}
                    onChange={(e) => setProjectQuestionAutonomy(e.currentTarget.value)}
                  >
                    <option value="" selected={projectQuestionAutonomy() === ''}>
                      Inherit fleet default ({questionSettings().autonomy_level})
                    </option>
                    <For each={QUESTION_AUTONOMY_OPTIONS}>
                      {(opt) => (
                        <option
                          value={opt.value}
                          selected={opt.value === projectQuestionAutonomy()}
                        >
                          {opt.label}
                        </option>
                      )}
                    </For>
                  </select>
                </Show>
              </fieldset>

              {/* Grace & Auto Permission Timeouts */}
              <fieldset class="space-y-3 pt-3 border-t border-[var(--sy-hairline)]">
                <legend class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
                  Countdowns &amp; Timers
                </legend>
                <label class="flex flex-wrap items-center gap-2">
                  <span class="text-[var(--sy-text-secondary)]">
                    Decision grace window (Auto-override / Orchestrator):
                  </span>
                  <input
                    type="number"
                    min="0"
                    max="3600"
                    class="sy-field sy-field-sm w-24 font-mono-ide"
                    data-testid="ap-delegation-grace"
                    value={questionSettings().delegation_grace_seconds}
                    onChange={(e) =>
                      patchQuestionSettings({
                        delegation_grace_seconds: Number(e.currentTarget.value),
                      })
                    }
                  />
                  <span class="text-[var(--sy-text-muted)]">seconds (default 600s / 10m)</span>
                </label>

                <div class="space-y-1.5">
                  <div class="fs-11 text-[var(--sy-text-secondary)]">
                    Auto-mode permission countdown
                  </div>
                  <div
                    class="flex flex-wrap gap-1"
                    role="group"
                    aria-label="Auto permission timeout presets"
                  >
                    <For each={AUTO_PERMISSION_TIMEOUT_OPTIONS}>
                      {(opt) => (
                        <button
                          type="button"
                          class={[
                            'sy-btn sy-btn-sm',
                            {
                              'sy-btn-soft ring-1 ring-[var(--sy-blue)]':
                                questionSettings().auto_permission_timeout_seconds === opt.value,
                            },
                          ]}
                          aria-pressed={
                            questionSettings().auto_permission_timeout_seconds === opt.value
                              ? 'true'
                              : 'false'
                          }
                          data-testid={`ap-perm-timeout-${opt.value}`}
                          onClick={() =>
                            patchQuestionSettings({ auto_permission_timeout_seconds: opt.value })
                          }
                        >
                          {opt.shortLabel}
                        </button>
                      )}
                    </For>
                  </div>
                </div>
              </fieldset>

              {/* Which agent reads the closing messages the detector is unsure of */}
              <Show when={!selectedProjectId()}>
                <fieldset
                  class="space-y-2 pt-3 border-t border-[var(--sy-hairline)]"
                  data-testid="ap-prose-classifier"
                >
                  <legend class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
                    Question reading
                  </legend>
                  <p class="fs-11 text-[var(--sy-text-muted)] m-0" id="ap-prose-classifier-hint">
                    When the built-in detector is unsure whether an agent's closing message asks you something,
                    an agent reads it. Syre uses that agent's cheapest model at its lowest effort; it runs only
                    then.
                  </p>
                  <div
                    class="flex flex-col gap-1.5"
                    role="radiogroup"
                    aria-label="Question reading"
                    aria-describedby="ap-prose-classifier-hint"
                  >
                    <For each={PROSE_CLASSIFIER_OPTIONS}>
                      {(opt) => (
                        <div class="flex flex-wrap items-center gap-2">
                          <label class="flex items-center gap-2 cursor-pointer">
                            <input
                              type="radio"
                              name="ap-prose-classifier"
                              value={opt.value}
                              data-testid={`ap-prose-classifier-${opt.value}`}
                              checked={questionSettings().prose_classifier === opt.value}
                              onChange={() => setProseClassifier(opt.value)}
                            />
                            <span class="text-[var(--sy-text)]">{opt.label}</span>
                          </label>
                          <Show when={opt.value === 'named_agent'}>
                            <select
                              class="sy-field sy-field-sm"
                              data-testid="ap-prose-classifier-agent"
                              aria-label="The agent that reads for all"
                              aria-invalid={
                                questionSettings().prose_classifier === 'named_agent' &&
                                !questionSettings().prose_classifier_agent
                                  ? 'true'
                                  : undefined
                              }
                              disabled={questionSettings().prose_classifier !== 'named_agent'}
                              onChange={(e) =>
                                patchQuestionSettings({ prose_classifier_agent: e.currentTarget.value })
                              }
                            >
                              <option value="" selected={!questionSettings().prose_classifier_agent}>
                                Pick an agent…
                              </option>
                              <For each={classifierAgents()}>
                                {(agent) => (
                                  <option
                                    value={agent}
                                    selected={agent === questionSettings().prose_classifier_agent}
                                  >
                                    {agent}
                                  </option>
                                )}
                              </For>
                              {/* The saved agent stays shown when its account is gone; the hub refuses it on save. */}
                              <Show
                                when={
                                  questionSettings().prose_classifier_agent &&
                                  !classifierAgents().includes(questionSettings().prose_classifier_agent)
                                }
                              >
                                <option value={questionSettings().prose_classifier_agent} selected>
                                  {questionSettings().prose_classifier_agent} (no chat account)
                                </option>
                              </Show>
                            </select>
                          </Show>
                        </div>
                      )}
                    </For>
                  </div>
                </fieldset>
              </Show>

              {/* Tiered Category Routing */}
              <fieldset
                class="space-y-2 pt-3 border-t border-[var(--sy-hairline)]"
                data-testid="ap-category-routes"
              >
                <legend class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
                  Tiered Category Routing
                </legend>
                <div class="grid grid-cols-1 sm:grid-cols-2 gap-2">
                  <For each={DECISION_ROUTE_CATEGORIES}>
                    {(cat) => (
                      <div class="flex items-center justify-between gap-2 rounded-[var(--sy-radius-sm)] bg-[var(--sy-surface-well)] px-2.5 py-1.5">
                        <span class="text-[var(--sy-text)]">{cat.label}</span>
                        <select
                          class="sy-field sy-field-sm fs-11 py-0.5"
                          aria-label={`Decision route for ${cat.label}`}
                          data-testid={`ap-route-${cat.id}`}
                          value={categoryRouteFor(cat.id)}
                          onChange={(e) =>
                            setCategoryRoute(cat.id, e.currentTarget.value as DecisionRouteTarget)
                          }
                        >
                          <For each={DECISION_ROUTE_OPTIONS}>
                            {(opt) => (
                              <option
                                value={opt.value}
                                selected={opt.value === categoryRouteFor(cat.id)}
                              >
                                {opt.label}
                              </option>
                            )}
                          </For>
                        </select>
                      </div>
                    )}
                  </For>
                </div>
              </fieldset>

              {/* Reversibility & Safety Valves */}
              <fieldset class="space-y-2.5 pt-3 border-t border-[var(--sy-hairline)]">
                <legend class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
                  Escalation &amp; Safety Gates
                </legend>
                <label class="flex items-start gap-2 cursor-pointer">
                  <input
                    type="checkbox"
                    class="mt-0.5"
                    data-testid="ap-auto-answer-hard-to-reverse"
                    checked={!!questionSettings().auto_answer_hard_to_reverse}
                    onChange={(e) =>
                      patchQuestionSettings({
                        auto_answer_hard_to_reverse: e.currentTarget.checked,
                      })
                    }
                  />
                  <span>
                    <span class="text-[var(--sy-text)] font-medium">
                      Allow auto-answering hard-to-reverse questions
                    </span>
                    <span class="block fs-11 text-[var(--sy-text-muted)]">
                      Off by default: questions marked hard_to_reverse always halt for human review.
                    </span>
                  </span>
                </label>

                <div class="space-y-1.5 pt-1">
                  <div class="fs-11 text-[var(--sy-text-muted)]">
                    Safety-valve categories (always halt for human review)
                  </div>
                  <div class="grid grid-cols-1 sm:grid-cols-2 gap-1.5">
                    <For each={SAFETY_VALVE_CATEGORIES}>
                      {(c) => (
                        <label class="flex items-start gap-2 cursor-pointer">
                          <input
                            type="checkbox"
                            class="mt-0.5"
                            data-testid={`ap-safety-valve-${c.id}`}
                            checked={isSafetyValve(c.id)}
                            onChange={(e) => toggleSafetyValve(c.id, e.currentTarget.checked)}
                          />
                          <span>
                            <span class="text-[var(--sy-text)]">{c.label}</span>
                            <span class="block fs-10.5 text-[var(--sy-text-muted)]">{c.hint}</span>
                          </span>
                        </label>
                      )}
                    </For>
                  </div>
                </div>
              </fieldset>
            </div>
          }
        >
          {/* TRACK 1: Queue & Routing */}
          <div class="space-y-4" data-testid="track1-panel">
            {/* Block A: Scheduling Granularity & Affinity */}
            <fieldset class="space-y-2.5 pt-1">
              <legend class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
                Scheduling &amp; Affinity
              </legend>
              <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
                <div>
                  <label
                    for="ap-dispatch-unit"
                    class="block fs-11 text-[var(--sy-text-muted)] mb-1"
                  >
                    Dispatch unit
                  </label>
                  <select
                    id="ap-dispatch-unit"
                    class="sy-field w-full"
                    data-testid="policy-dispatch-unit"
                    value={dispatchUnit()}
                    onChange={(e) => setDispatchUnit(e.currentTarget.value as DispatchUnit)}
                  >
                    <For each={DISPATCH_UNIT_OPTIONS}>
                      {(opt) => (
                        <option value={opt.value} selected={opt.value === dispatchUnit()}>
                          {opt.label}
                        </option>
                      )}
                    </For>
                  </select>
                </div>
                <div class="flex items-end pb-1">
                  <label class="inline-flex items-center gap-2 cursor-pointer text-[var(--sy-text)]">
                    <input
                      type="checkbox"
                      data-testid="policy-epic-affinity"
                      checked={epicAffinity()}
                      onChange={(e) => setEpicAffinity(e.currentTarget.checked)}
                    />
                    <span>Epic machine affinity (keep sibling issues on the same machine)</span>
                  </label>
                </div>
              </div>
            </fieldset>

            {/* Block B: Per-Stage Model & Subscription Routing */}
            <fieldset
              class="space-y-2.5 pt-3 border-t border-[var(--sy-hairline)]"
              data-testid="routing-policy-editor"
            >
              <div class="flex flex-wrap items-center justify-between gap-2">
                <legend class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
                  Per-Stage Routing Policy
                </legend>
                <button
                  type="button"
                  class="sy-btn sy-btn-sm"
                  data-testid="add-routing-rule-btn"
                  onClick={() => addRoutingRule(selectedStage())}
                >
                  + Add rule
                </button>
              </div>

              <div class="flex flex-wrap gap-1" role="group" aria-label="Routing stages">
                <For each={ROUTING_STAGES}>
                  {(st) => (
                    <button
                      type="button"
                      class={[
                        'sy-btn sy-btn-sm',
                        {
                          'sy-btn-soft ring-1 ring-[var(--sy-blue)]': selectedStage() === st.id,
                        },
                      ]}
                      data-testid={`routing-stage-${st.id}`}
                      onClick={() => setSelectedStage(st.id)}
                    >
                      {st.label}
                      <Show when={stageRulesCount(st.id) > 0}>
                        <span class="ml-1 opacity-75">({stageRulesCount(st.id)})</span>
                      </Show>
                    </button>
                  )}
                </For>
              </div>

              <Show
                when={activeStageRules().length > 0}
                fallback={
                  <p class="fs-11 text-[var(--sy-text-muted)] m-0">
                    No routing rules configured for{' '}
                    <span class="font-mono-ide text-[var(--sy-text)]">{selectedStage()}</span>. Uses
                    default agent/model selection.
                  </p>
                }
              >
                <div class="space-y-2">
                  <For each={activeStageRules()} keyed={false}>
                    {(rule, rIdx) => (
                      <div
                        class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-3 space-y-2"
                        data-testid={`routing-rule-${rIdx}`}
                      >
                        <div class="grid grid-cols-1 sm:grid-cols-3 gap-2">
                          <input
                            type="text"
                            class="sy-field sy-field-sm"
                            placeholder="Rule name"
                            aria-label="Rule name"
                            data-testid={`routing-rule-name-${rIdx}`}
                            value={rule().name || ''}
                            onInput={(e) =>
                              updateRoutingRule(selectedStage(), rIdx, {
                                name: e.currentTarget.value,
                              })
                            }
                          />
                          <select
                            class="sy-field sy-field-sm"
                            aria-label="Routing strategy"
                            data-testid={`routing-rule-strategy-${rIdx}`}
                            value={rule().strategy || 'priority_order'}
                            onChange={(e) =>
                              updateRoutingRule(selectedStage(), rIdx, {
                                strategy: e.currentTarget.value as RoutingStrategy,
                              })
                            }
                          >
                            <For each={ROUTING_STRATEGY_OPTIONS}>
                              {(opt) => (
                                <option
                                  value={opt.value}
                                  selected={opt.value === (rule().strategy || 'priority_order')}
                                >
                                  {opt.label}
                                </option>
                              )}
                            </For>
                          </select>
                          <div class="flex items-center gap-1.5">
                            <select
                              class="sy-field sy-field-sm flex-1"
                              aria-label="On exhaustion behavior"
                              data-testid={`routing-rule-exhaustion-${rIdx}`}
                              value={rule().on_exhaustion || 'fallback_to_next'}
                              onChange={(e) =>
                                updateRoutingRule(selectedStage(), rIdx, {
                                  on_exhaustion: e.currentTarget.value as RoutingOnExhaustion,
                                })
                              }
                            >
                              <For each={ROUTING_EXHAUSTION_OPTIONS}>
                                {(opt) => (
                                  <option
                                    value={opt.value}
                                    selected={
                                      opt.value === (rule().on_exhaustion || 'fallback_to_next')
                                    }
                                  >
                                    {opt.label}
                                  </option>
                                )}
                              </For>
                            </select>
                            <button
                              type="button"
                              class="sy-btn sy-btn-sm"
                              aria-label="Remove routing rule"
                              onClick={() => removeRoutingRule(selectedStage(), rIdx)}
                            >
                              ×
                            </button>
                          </div>
                        </div>

                        <div class="space-y-1.5">
                          <For each={rule().pool} keyed={false}>
                            {(entry, eIdx) => (
                              <div class="grid grid-cols-1 sm:grid-cols-4 gap-1.5 items-center">
                                <input
                                  type="text"
                                  class="sy-field sy-field-sm font-mono-ide"
                                  placeholder="agent (e.g. claude)"
                                  aria-label="Agent"
                                  data-testid={`routing-pool-agent-${rIdx}-${eIdx}`}
                                  value={entry().agent || ''}
                                  onInput={(e) =>
                                    updateRoutingEntry(selectedStage(), rIdx, eIdx, {
                                      agent: e.currentTarget.value,
                                    })
                                  }
                                />
                                <input
                                  type="text"
                                  class="sy-field sy-field-sm font-mono-ide"
                                  placeholder="model (optional)"
                                  aria-label="Model (optional)"
                                  value={entry().model || ''}
                                  onInput={(e) =>
                                    updateRoutingEntry(selectedStage(), rIdx, eIdx, {
                                      model: e.currentTarget.value,
                                    })
                                  }
                                />
                                <input
                                  type="text"
                                  class="sy-field sy-field-sm font-mono-ide"
                                  placeholder="effort (low/med/high)"
                                  aria-label="Effort (low, med or high)"
                                  value={entry().effort || ''}
                                  onInput={(e) =>
                                    updateRoutingEntry(selectedStage(), rIdx, eIdx, {
                                      effort: e.currentTarget.value,
                                    })
                                  }
                                />
                                <div class="flex items-center gap-1">
                                  <input
                                    type="text"
                                    class="sy-field sy-field-sm font-mono-ide flex-1"
                                    placeholder="account_id (opt)"
                                    aria-label="Account id (optional)"
                                    value={entry().account_id || ''}
                                    onInput={(e) =>
                                      updateRoutingEntry(selectedStage(), rIdx, eIdx, {
                                        account_id: e.currentTarget.value,
                                      })
                                    }
                                  />
                                  <Show when={rule().pool.length > 1}>
                                    <button
                                      type="button"
                                      class="sy-btn sy-btn-sm"
                                      aria-label="Remove pool entry"
                                      onClick={() =>
                                        removeRoutingEntry(selectedStage(), rIdx, eIdx)
                                      }
                                    >
                                      ×
                                    </button>
                                  </Show>
                                </div>
                              </div>
                            )}
                          </For>
                          <button
                            type="button"
                            class="sy-btn sy-btn-sm"
                            onClick={() => addRoutingEntry(selectedStage(), rIdx)}
                          >
                            + Pool entry
                          </button>
                        </div>
                      </div>
                    )}
                  </For>
                </div>
              </Show>
            </fieldset>

            {/* Block D: Failure Recovery Ladders */}
            <fieldset
              class="space-y-2.5 pt-3 border-t border-[var(--sy-hairline)]"
              data-testid="recovery-policy-editor"
            >
              <legend class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
                Failure Recovery Ladders
              </legend>
              <p class="m-0 fs-11 text-[var(--sy-text-muted)]">
                Ordered deterministic steps executed when an issue run fails in each category.
              </p>
              <div class="space-y-2">
                <For each={RECOVERY_CATEGORIES}>
                  {(cat) => {
                    const ladder = createMemo(() => ladderFor(cat.id));
                    return (
                      <div
                        class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-2.5 space-y-1.5"
                        data-testid={`recovery-category-${cat.id}`}
                      >
                        <div class="flex items-center justify-between gap-2">
                          <div>
                            <span class="font-medium text-[var(--sy-text)]">{cat.label}</span>
                            <span class="ml-1.5 font-mono-ide fs-10.5 text-[var(--sy-text-muted)]">
                              {cat.id}
                            </span>
                          </div>
                          <button
                            type="button"
                            class="sy-btn sy-btn-sm"
                            data-testid={`recovery-add-step-${cat.id}`}
                            onClick={() => addRecoveryStep(cat.id)}
                          >
                            + Step
                          </button>
                        </div>

                        <div class="flex flex-wrap items-center gap-1.5">
                          <For each={ladder()} keyed={false}>
                            {(step, sIdx) => (
                              <>
                                <div class="inline-flex items-center gap-1 rounded-[var(--sy-radius-sm)] bg-[var(--sy-surface-card)] px-2 py-1 border border-[var(--sy-hairline)]">
                                  <span class="fs-10.5 text-[var(--sy-text-muted)]">
                                    {sIdx + 1}.
                                  </span>
                                  <select
                                    class="sy-field sy-field-sm fs-11 py-0.5"
                                    aria-label={`${cat.label} step ${sIdx + 1} action`}
                                    data-testid={`recovery-step-action-${cat.id}-${sIdx}`}
                                    value={step().action}
                                    onChange={(e) =>
                                      updateRecoveryStepAction(
                                        cat.id,
                                        sIdx,
                                        e.currentTarget.value as RecoveryAction,
                                      )
                                    }
                                  >
                                    <For each={RECOVERY_ACTION_OPTIONS}>
                                      {(act) => (
                                        <option
                                          value={act.value}
                                          selected={act.value === step().action}
                                        >
                                          {act.label}
                                        </option>
                                      )}
                                    </For>
                                  </select>
                                  <Show when={step().action === 'retry_same'}>
                                    <input
                                      type="number"
                                      min="1"
                                      max="10"
                                      class="sy-field sy-field-sm w-14 fs-11 py-0.5 font-mono-ide"
                                      aria-label={`${cat.label} step ${sIdx + 1} max attempts`}
                                      data-testid={`recovery-step-attempts-${cat.id}-${sIdx}`}
                                      value={step().max_attempts || 1}
                                      onChange={(e) =>
                                        updateRecoveryStepAttempts(
                                          cat.id,
                                          sIdx,
                                          Number(e.currentTarget.value),
                                        )
                                      }
                                    />
                                  </Show>
                                  <Show when={ladder().length > 1}>
                                    <button
                                      type="button"
                                      class="text-[var(--sy-text-muted)] hover:text-[var(--sy-red)] px-1 cursor-pointer"
                                      aria-label={`Remove step ${sIdx + 1}`}
                                      data-testid={`recovery-remove-step-${cat.id}-${sIdx}`}
                                      onClick={() => removeRecoveryStep(cat.id, sIdx)}
                                    >
                                      ×
                                    </button>
                                  </Show>
                                </div>
                                <Show when={sIdx < ladder().length - 1}>
                                  <span class="text-[var(--sy-text-muted)]">→</span>
                                </Show>
                              </>
                            )}
                          </For>
                        </div>
                      </div>
                    );
                  }}
                </For>
              </div>
            </fieldset>
          </div>
        </Show>
      </Show>
    </section>
  );
}

export default AutopilotPolicySettings;
