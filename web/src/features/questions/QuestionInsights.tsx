import { For, Show, createMemo, createSignal, onSettled } from 'solid-js';
import {
  AUTO_PERMISSION_TIMEOUT_OPTIONS,
  DELEGATABLE_CATEGORIES,
  QUESTION_ANSWER_SOURCE_OPTIONS,
  QUESTION_AUTONOMY_OPTIONS,
  type QuestionAnswerSource,
  type QuestionAutonomyLevel,
  type QuestionMetrics,
  type QuestionSettings,
  SAFETY_VALVE_CATEGORIES,
} from '../../core/models/question.models';
import type { Project } from '../../core/models/syre.models';
import { useApp } from '../../core/app-context';
import { formatDuration } from '../../shared/duration';

export interface QuestionInsightsProps {
  class?: string;
}

/**
 * Settings -> Questions (PRD §5.8b): question quality over the last week, 3-level
 * Question Autonomy (global default + per-project overrides), recommendation-first vs
 * orchestrator answer source, safety-valve categories, grace period, and link to the
 * Decisions Audit Log. Rules save as they change.
 */
export function QuestionInsights(props: QuestionInsightsProps) {
  const app = useApp();

  const [metrics, setMetrics] = createSignal<QuestionMetrics | null>(null);
  const [settings, setSettings] = createSignal<QuestionSettings>({
    autonomy_level: 'manual',
    answer_source: 'recommendation',
    safety_valve_categories: ['risk', 'policy'],
    auto_delegate: [],
    delegation_grace_seconds: 600,
    auto_permission_timeout_seconds: 90,
  });
  const [error, setError] = createSignal('');

  onSettled(() => {
    let alive = true;
    void (async () => {
      try {
        const [m, s] = await Promise.all([
          app.api.questionMetrics(7),
          app.api.getQuestionSettings(),
        ]);
        if (!alive) return;
        setMetrics(m);
        setSettings({
          autonomy_level: s.autonomy_level ?? 'manual',
          answer_source: s.answer_source ?? 'recommendation',
          safety_valve_categories: s.safety_valve_categories ?? ['risk', 'policy'],
          auto_delegate: s.auto_delegate ?? [],
          delegation_grace_seconds: s.delegation_grace_seconds ?? 600,
          auto_permission_timeout_seconds: s.auto_permission_timeout_seconds ?? 90,
        });
      } catch {
        if (alive) setError('Question metrics are not available.');
      }
    })();
    return () => {
      alive = false;
    };
  });

  const save = async (next: QuestionSettings) => {
    setSettings(next);
    try {
      setSettings(await app.api.putQuestionSettings(next));
    } catch {
      setError('Could not save the question settings.');
    }
  };

  const openDecisions = () => {
    app.ui.closeSettings();
    app.ui.decisionsOpen.set(true);
  };

  const setAutonomyLevel = (level: QuestionAutonomyLevel) => {
    void save({ ...settings(), autonomy_level: level });
  };

  const setAnswerSource = (source: QuestionAnswerSource) => {
    void save({ ...settings(), answer_source: source });
  };

  const isSafetyValve = (id: string) => settings().safety_valve_categories.includes(id);

  const toggleSafetyValve = (id: string, on: boolean) => {
    const cur = settings().safety_valve_categories.filter((c) => c !== id);
    void save({ ...settings(), safety_valve_categories: on ? [...cur, id] : cur });
  };

  const isAuto = (id: string) => settings().auto_delegate.includes(id);

  const toggleAuto = (id: string, on: boolean) => {
    const cur = settings().auto_delegate.filter((c) => c !== id);
    void save({ ...settings(), auto_delegate: on ? [...cur, id] : cur });
  };

  const setGrace = (v: string) => {
    const n = Math.max(0, Math.min(3600, Math.round(Number(v) || 0)));
    void save({ ...settings(), delegation_grace_seconds: n });
  };

  const autoPermTimeoutIndex = createMemo(() => {
    const cur = settings().auto_permission_timeout_seconds;
    const idx = AUTO_PERMISSION_TIMEOUT_OPTIONS.findIndex((o) => o.value === cur);
    return idx >= 0 ? idx : AUTO_PERMISSION_TIMEOUT_OPTIONS.findIndex((o) => o.value === 90);
  });

  const autoPermTimeoutLabel = createMemo(() => {
    const opt = AUTO_PERMISSION_TIMEOUT_OPTIONS[autoPermTimeoutIndex()];
    return opt ? opt.label : '90s (default)';
  });

  const setAutoPermTimeout = (seconds: number) => {
    void save({ ...settings(), auto_permission_timeout_seconds: seconds });
  };

  const setAutoPermTimeoutByIndex = (raw: string) => {
    const idx = Math.max(
      0,
      Math.min(AUTO_PERMISSION_TIMEOUT_OPTIONS.length - 1, Math.round(Number(raw) || 0)),
    );
    const opt = AUTO_PERMISSION_TIMEOUT_OPTIONS[idx];
    if (opt) setAutoPermTimeout(opt.value);
  };

  const setProjectAutonomy = async (p: Project, raw: string) => {
    const question_autonomy = (raw || '') as '' | QuestionAutonomyLevel;
    try {
      const updated = await app.api.updateProject(p.id, {
        autonomy: { ...(p.autonomy ?? {}), question_autonomy },
      });
      app.fleet.upsertProject(updated);
    } catch {
      setError('Could not save the project autonomy override.');
    }
  };

  return (
    <section
      class={['rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-4 fs-12', props.class]}
      data-testid="question-insights"
      aria-labelledby="sy-q-insights"
    >
      <div class="flex items-center justify-between gap-2">
        <div
          id="sy-q-insights"
          class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]"
        >
          Questions · last 7 days
        </div>
        <button
          type="button"
          class="sy-btn sy-btn-sm sy-btn-soft"
          data-testid="open-decisions-from-settings"
          onClick={openDecisions}
        >
          Decisions audit log
        </button>
      </div>

      <Show
        when={metrics()}
        fallback={
          <Show when={error()}>
            {(err) => <p class="text-[var(--sy-text-muted)]">{err()}</p>}
          </Show>
        }
      >
        {(m) => (
          <>
            <dl class="grid grid-cols-3 gap-2" data-testid="question-metrics">
              <div>
                <dt class="fs-10.5 text-[var(--sy-text-muted)]">Asked</dt>
                <dd class="fs-15 font-semibold text-[var(--sy-text)]" data-metric="asked">
                  {m().asked}
                </dd>
              </div>
              <div>
                <dt class="fs-10.5 text-[var(--sy-text-muted)]">Answered</dt>
                <dd class="fs-15 font-semibold text-[var(--sy-text)]" data-metric="answered">
                  {m().answered}
                </dd>
              </div>
              <div>
                <dt class="fs-10.5 text-[var(--sy-text-muted)]">Open now</dt>
                <dd class="fs-15 font-semibold text-[var(--sy-text)]">{m().open}</dd>
              </div>
              <div>
                <dt class="fs-10.5 text-[var(--sy-text-muted)]">Needed a side conversation</dt>
                <dd class="fs-13 text-[var(--sy-text)]" data-metric="clarified">
                  {m().answered_with_clarification} of {m().answered}
                </dd>
              </div>
              <div>
                <dt class="fs-10.5 text-[var(--sy-text-muted)]">Blocked (median / p90)</dt>
                <dd class="fs-13 text-[var(--sy-text)]">
                  {formatDuration(m().median_blocked_seconds * 1000) || '0s'} /{' '}
                  {formatDuration(m().p90_blocked_seconds * 1000) || '0s'}
                </dd>
              </div>
              <div>
                <dt class="fs-10.5 text-[var(--sy-text-muted)]">Delegated (overridden)</dt>
                <dd class="fs-13 text-[var(--sy-text)]" data-metric="delegated">
                  {m().delegated} ({m().delegation_overrides})
                </dd>
              </div>
              <div class="col-span-3">
                <dt class="fs-10.5 text-[var(--sy-text-muted)]">Sent back as under-specified</dt>
                <dd class="fs-13 text-[var(--sy-text)]" data-metric="rejected">
                  {m().rejected}
                </dd>
              </div>
            </dl>
            <Show when={m().agents.length > 0}>
              <table class="w-full text-left fs-11.5" data-testid="question-agents">
                <caption class="sy-sr-only">Question clarity per agent</caption>
                <thead class="fs-10.5 text-[var(--sy-text-muted)]">
                  <tr>
                    <th class="font-normal py-1">Agent</th>
                    <th class="font-normal">Asked</th>
                    <th class="font-normal">Unclear</th>
                    <th class="font-normal">Sent back</th>
                    <th class="font-normal">Delegated</th>
                  </tr>
                </thead>
                <tbody>
                  <For each={m().agents}>
                    {(a) => (
                      <tr class="text-[var(--sy-text-secondary)]" data-agent={a.agent}>
                        <td class="py-0.5 text-[var(--sy-text)]">{a.agent}</td>
                        <td>{a.asked}</td>
                        <td class={{ 'text-[var(--sy-amber)]': a.unclear_rate >= 50 }}>
                          {a.unclear_rate}%
                        </td>
                        <td>{a.rejected}</td>
                        <td>{a.delegated}</td>
                      </tr>
                    )}
                  </For>
                </tbody>
              </table>
              <p class="fs-10.5 text-[var(--sy-text-muted)]">
                Unclear: the question needed a side conversation or was sent back for missing
                context first.
              </p>
            </Show>
          </>
        )}
      </Show>

      <fieldset
        class="space-y-2 pt-2 border-t border-[var(--sy-hairline)]"
        data-testid="auto-permission-timeout"
      >
        <legend class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)] mb-1">
          Auto permission countdown
        </legend>
        <p class="fs-11 text-[var(--sy-text-muted)] m-0">
          In <span class="text-[var(--sy-text)] font-medium">Auto</span> mode, routine permission
          prompts auto-approve with <span class="font-mono-ide">allow_once</span> when the countdown
          reaches 0 (unless denied, held, or a hard-stop). Set to{' '}
          <span class="text-[var(--sy-text)] font-medium">Off</span> to wait forever.
        </p>
        <div class="space-y-2 pt-1">
          <div class="flex items-center gap-3">
            <input
              type="range"
              min={0}
              max={AUTO_PERMISSION_TIMEOUT_OPTIONS.length - 1}
              step={1}
              class="flex-1 accent-[var(--sy-blue)] cursor-pointer"
              aria-label="Auto permission countdown timeout"
              data-testid="auto-perm-timeout-slider"
              value={autoPermTimeoutIndex()}
              onChange={(ev) => setAutoPermTimeoutByIndex(ev.currentTarget.value)}
            />
            <span
              class="min-w-[84px] text-right font-mono-ide fs-11.5 font-medium text-[var(--sy-text)]"
              data-testid="auto-perm-timeout-label"
            >
              {autoPermTimeoutLabel()}
            </span>
          </div>
          <div class="flex flex-wrap gap-1" role="group" aria-label="Auto permission countdown presets">
            <For each={AUTO_PERMISSION_TIMEOUT_OPTIONS}>
              {(opt) => {
                const active = () => settings().auto_permission_timeout_seconds === opt.value;
                return (
                  <button
                    type="button"
                    class={[
                      'sy-btn sy-btn-sm',
                      {
                        'sy-btn-soft ring-1 ring-[var(--sy-blue)]': active(),
                      },
                    ]}
                    aria-pressed={active() ? 'true' : 'false'}
                    data-testid={`auto-perm-preset-${opt.value}`}
                    onClick={() => setAutoPermTimeout(opt.value)}
                  >
                    {opt.label}
                  </button>
                );
              }}
            </For>
          </div>
        </div>
      </fieldset>

      <fieldset class="space-y-2 pt-2 border-t border-[var(--sy-hairline)]">
        <legend class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)] mb-1">
          Question Autopilot (fleet default)
        </legend>
        <p class="fs-11 text-[var(--sy-text-muted)] m-0">
          Applies to non-permission questions only. Tool permission prompts follow each
          session&apos;s{' '}
          <span class="text-[var(--sy-text)] font-medium">Plan / Ask / Auto / Full Access</span>{' '}
          mode above.
        </p>
        <div class="space-y-1.5">
          <For each={QUESTION_AUTONOMY_OPTIONS}>
            {(opt) => (
              <label class="flex items-start gap-2 cursor-pointer">
                <input
                  type="radio"
                  name="question-autonomy-level"
                  class="mt-0.5"
                  data-testid={`autonomy-level-${opt.value}`}
                  checked={settings().autonomy_level === opt.value}
                  onChange={() => setAutonomyLevel(opt.value)}
                />
                <span>
                  <span class="text-[var(--sy-text)] font-medium">{opt.label}</span>
                  <span class="block fs-11 text-[var(--sy-text-muted)]">{opt.hint}</span>
                </span>
              </label>
            )}
          </For>
        </div>
      </fieldset>

      <fieldset class="space-y-1.5 pt-2 border-t border-[var(--sy-hairline)]">
        <legend class="fs-11 text-[var(--sy-text-muted)] mb-1">
          Answer source (when auto-answering)
        </legend>
        <For each={QUESTION_ANSWER_SOURCE_OPTIONS}>
          {(src) => (
            <label class="flex items-start gap-2 cursor-pointer">
              <input
                type="radio"
                name="question-answer-source"
                class="mt-0.5"
                data-testid={`answer-source-${src.value}`}
                checked={settings().answer_source === src.value}
                onChange={() => setAnswerSource(src.value)}
              />
              <span>
                <span class="text-[var(--sy-text)]">{src.label}</span>
                <span class="block fs-11 text-[var(--sy-text-muted)]">{src.hint}</span>
              </span>
            </label>
          )}
        </For>
        <label class="flex items-center gap-2 pt-1">
          <span class="text-[var(--sy-text-secondary)]">
            Hold Auto-override / delegated decisions for
          </span>
          <input
            type="number"
            min={0}
            max={3600}
            placeholder="600"
            class="sy-field sy-field-sm w-20"
            data-testid="delegation-grace"
            value={settings().delegation_grace_seconds}
            onChange={(ev) => setGrace(ev.currentTarget.value)}
          />
          <span class="text-[var(--sy-text-secondary)]">
            seconds (default 600s / 10m) so you can override
          </span>
        </label>
      </fieldset>

      <fieldset class="space-y-1.5 pt-2 border-t border-[var(--sy-hairline)]">
        <legend class="fs-11 text-[var(--sy-text-muted)] mb-1">
          Safety-valve categories (always halt and ask you, even in Level 2)
        </legend>
        <For each={SAFETY_VALVE_CATEGORIES}>
          {(c) => (
            <label class="flex items-start gap-2 cursor-pointer">
              <input
                type="checkbox"
                class="mt-0.5"
                data-testid={`safety-valve-${c.id}`}
                checked={isSafetyValve(c.id)}
                onChange={(ev) => toggleSafetyValve(c.id, ev.currentTarget.checked)}
              />
              <span>
                <span class="text-[var(--sy-text)]">{c.label}</span>{' '}
                <span class="text-[var(--sy-text-muted)]">— {c.hint}</span>
              </span>
            </label>
          )}
        </For>
      </fieldset>

      <Show when={app.fleet.projects().length > 0}>
        <fieldset
          class="space-y-1.5 pt-2 border-t border-[var(--sy-hairline)]"
          data-testid="project-autonomy-overrides"
        >
          <legend class="fs-11 text-[var(--sy-text-muted)] mb-1">Per-project overrides</legend>
          <For each={app.fleet.projects()} keyed={(p) => p.id}>
            {(p) => (
              <div class="flex items-center justify-between gap-2">
                <span class="truncate text-[var(--sy-text)]">{p().name}</span>
                <select
                  class="sy-field sy-field-sm fs-11 py-0.5"
                  aria-label={`Question autonomy for project ${p().name}`}
                  data-testid={`project-autonomy-${p().sid}`}
                  value={p().autonomy?.question_autonomy || ''}
                  onChange={(ev) => void setProjectAutonomy(p(), ev.currentTarget.value)}
                >
                  <option value="">Inherit global</option>
                  <For each={QUESTION_AUTONOMY_OPTIONS}>
                    {(opt) => <option value={opt.value}>{opt.shortLabel}</option>}
                  </For>
                </select>
              </div>
            )}
          </For>
        </fieldset>
      </Show>

      <fieldset class="space-y-1.5 pt-2 border-t border-[var(--sy-hairline)]">
        <legend class="fs-11 text-[var(--sy-text-muted)] mb-1">
          Per-category auto-delegate (when Level 0 Manual)
        </legend>
        <For each={DELEGATABLE_CATEGORIES}>
          {(c) => (
            <label class="flex items-start gap-2 cursor-pointer">
              <input
                type="checkbox"
                class="mt-0.5"
                data-testid={`auto-delegate-${c.id}`}
                checked={isAuto(c.id)}
                onChange={(ev) => toggleAuto(c.id, ev.currentTarget.checked)}
              />
              <span>
                <span class="text-[var(--sy-text)]">{c.label}</span>{' '}
                <span class="text-[var(--sy-text-muted)]">— {c.hint}</span>
              </span>
            </label>
          )}
        </For>
      </fieldset>
    </section>
  );
}

export default QuestionInsights;
