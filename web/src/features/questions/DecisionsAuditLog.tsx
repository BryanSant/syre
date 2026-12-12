import { useInRouter, useNavigate } from '@solidjs/router';
import { For, Show, createMemo, createSignal, onSettled } from 'solid-js';
import {
  type QuestionOption,
  type QuestionView,
  isAutoDecision,
} from '../../core/models/question.models';
import { routeSid } from '../../core/routing/sid-links';
import { answerLabel, autopilotRuleBadge, autopilotRuleLabel } from '../../core/state/questions-logic';
import { timeAgo } from '../../shared/duration';
import { useApp } from '../../core/app-context';
import { displayId } from '../../shared/DisplayId';
import { Icon } from '../../shared/Icon';
import { IssueId } from '../../shared/IssueId';
import { errorText } from '../../shared/error-text';

export type DecisionStateFilter = 'all' | 'committed' | 'pending' | 'overridden';

const STATE_FILTERS: ReadonlyArray<{ id: DecisionStateFilter; label: string }> = [
  { id: 'all', label: 'All' },
  { id: 'committed', label: 'Committed' },
  { id: 'pending', label: 'Pending grace' },
  { id: 'overridden', label: 'Overridden' },
];

function decisionState(q: QuestionView): 'committed' | 'pending' | 'overridden' {
  if (q.delegation?.state === 'overridden' || q.answer?.correction) return 'overridden';
  if (q.status === 'delegated' && q.delegation?.state === 'decided') return 'pending';
  return 'committed';
}

function stateLabel(q: QuestionView): string {
  switch (decisionState(q)) {
    case 'overridden':
      return 'Overridden';
    case 'pending':
      return 'Pending grace';
    default:
      return 'Committed';
  }
}

function autonomyBadge(q: QuestionView): string {
  switch (q.delegation?.autonomy_level) {
    case 'full_autopilot':
      return 'Full autopilot';
    case 'auto_override':
      return 'Auto + grace';
    default:
      return '';
  }
}

function sourceLabel(q: QuestionView): string {
  if (q.delegation?.source === 'recommendation' || q.answer?.by?.actor === 'system') {
    return 'Recommendation';
  }
  return 'Orchestrator';
}

function chosenText(q: QuestionView): string {
  const d = q.delegation;
  if (d && (d.label || d.text)) {
    return d.label && d.text ? `${d.label} — ${d.text}` : d.label || d.text || '';
  }
  return answerLabel(q.answer);
}

function overriddenChoice(q: QuestionView): string {
  if (decisionState(q) !== 'overridden' || !q.answer) return '';
  return answerLabel(q.answer);
}

function rationale(q: QuestionView): string {
  return q.delegation?.rationale || q.rationale || '';
}

function timestamp(q: QuestionView): string {
  return q.delegation?.decided_at || q.answer?.at || q.updated_at;
}

function formatTime(iso: string): string {
  return timeAgo(iso);
}

function issueSid(q: QuestionView): string {
  if (q.issue_sid) return q.issue_sid;
  const ref = q.refs?.find((r) => r.kind === 'issue');
  return ref?.ref || '';
}

function alternativeOptions(q: QuestionView): QuestionOption[] {
  const chosenId = q.delegation?.option_id || q.answer?.option_id;
  return (q.options ?? []).filter((o) => o.id !== chosenId);
}

export interface DecisionsAuditLogProps {
  /** Called when the user follows a session or issue link so a host modal can close. */
  onNavigated?: () => void;
  class?: string;
}

/**
 * Decisions / Autopilot Audit Log: shows every auto-decided or orchestrator-delegated
 * question with its prompt, chosen option/text, rationale, timestamp, session/issue
 * links, and a one-click "Override / Send Correction" action.
 */
export function DecisionsAuditLog(props: DecisionsAuditLogProps) {
  const app = useApp();
  const navigate = useInRouter() ? useNavigate() : null;

  const [items, setItems] = createSignal<QuestionView[]>([]);
  const [loading, setLoading] = createSignal(false);
  const [error, setError] = createSignal('');
  const [stateFilter, setStateFilter] = createSignal<DecisionStateFilter>('all');
  const [search, setSearch] = createSignal('');
  const [days, setDays] = createSignal(30);
  const [overrideOpenId, setOverrideOpenId] = createSignal<string | null>(null);
  const [overrideText, setOverrideText] = createSignal('');

  const reload = async (windowDays = days()) => {
    setLoading(true);
    setError('');
    try {
      const res = await app.api.listQuestionDecisions({ days: windowDays });
      setItems(res.questions ?? []);
    } catch (err) {
      setError(errorText(err, 'Could not load decisions'));
    } finally {
      setLoading(false);
    }
  };

  onSettled(() => {
    void reload(days());
  });

  /** Merges fetched history with live question updates from QuestionsStore. */
  const merged = createMemo<QuestionView[]>(() => {
    const byId = new Map<string, QuestionView>();
    for (const q of items()) byId.set(q.id, q);
    for (const live of Object.values(app.questions.byId())) {
      if (isAutoDecision(live)) {
        const cur = byId.get(live.id);
        if (!cur || Date.parse(live.updated_at) >= Date.parse(cur.updated_at)) {
          byId.set(live.id, live);
        }
      }
    }
    return [...byId.values()].sort(
      (a, b) => Date.parse(timestamp(b)) - Date.parse(timestamp(a)),
    );
  });

  const filtered = createMemo<QuestionView[]>(() => {
    const st = stateFilter();
    const term = search().trim().toLowerCase();
    return merged().filter((q) => {
      if (st !== 'all' && decisionState(q) !== st) return false;
      if (!term) return true;
      const hay = [
        q.sid,
        q.prompt,
        chosenText(q),
        rationale(q),
        q.chat_sid,
        q.chat_title,
        q.task_sid,
        q.task_title,
        issueSid(q),
        q.project_name,
        q.category,
      ]
        .filter(Boolean)
        .join(' ')
        .toLowerCase();
      return hay.includes(term);
    });
  });

  const canOverride = (q: QuestionView): boolean => {
    if (decisionState(q) === 'overridden') return false;
    return app.questions.canAnswer(q);
  };

  const toggleOverride = (id: string) => {
    if (overrideOpenId() === id) {
      setOverrideOpenId(null);
      setOverrideText('');
    } else {
      setOverrideOpenId(id);
      setOverrideText('');
    }
  };

  const syncUpdated = (id: string) => {
    const latest = app.questions.question(id);
    if (!latest) return;
    setItems((list) => {
      const idx = list.findIndex((x) => x.id === id);
      if (idx < 0) return [latest, ...list];
      const next = [...list];
      next[idx] = latest;
      return next;
    });
  };

  const sendOverrideOption = async (q: QuestionView, opt: QuestionOption) => {
    const ok = await app.questions.answer(q, { option_id: opt.id });
    if (ok) {
      syncUpdated(q.id);
      setOverrideOpenId(null);
      setOverrideText('');
    }
  };

  const sendOverrideText = async (q: QuestionView) => {
    const text = overrideText().trim();
    if (!text) return;
    const ok = await app.questions.answer(q, { text });
    if (ok) {
      syncUpdated(q.id);
      setOverrideOpenId(null);
      setOverrideText('');
    }
  };

  const openSession = (chatSid: string) => {
    if (navigate) navigate(`/work/${encodeURIComponent(chatSid)}`);
    else app.ui.openInWork(chatSid);
    props.onNavigated?.();
  };

  const openIssue = (sid: string) => {
    const target = app.issues.bySid(sid)?.sid ?? routeSid(sid);
    const path = `/plan/${encodeURIComponent(target)}`;
    if (navigate) {
      navigate(path);
    } else if (typeof window !== 'undefined') {
      window.history.pushState({}, '', path);
      window.dispatchEvent(new PopStateEvent('popstate'));
    }
    props.onNavigated?.();
  };

  const onDaysChange = (next: number) => {
    setDays(next);
    void reload(next);
  };

  return (
    <div class={['flex flex-col min-h-0 h-full', props.class]}>
      <div class="shrink-0 flex flex-wrap items-center gap-2 px-4 py-2.5 border-b border-[var(--sy-hairline)] fs-11.5">
        <div class="flex items-center gap-1" role="group" aria-label="Filter by state">
          <For each={STATE_FILTERS}>
            {(f) => (
              <button
                type="button"
                class={['sy-btn sy-btn-sm', { 'sy-btn-soft': stateFilter() === f.id }]}
                data-testid={`decisions-filter-${f.id}`}
                aria-pressed={stateFilter() === f.id ? 'true' : 'false'}
                onClick={() => setStateFilter(f.id)}
              >
                {f.label}
              </button>
            )}
          </For>
        </div>
        <input
          type="search"
          class="sy-field sy-field-sm flex-1 min-w-[160px]"
          placeholder="Filter prompt, answer, rationale, issue…"
          aria-label="Filter decisions"
          data-testid="decisions-search"
          value={search()}
          onInput={(ev) => setSearch(ev.currentTarget.value)}
        />
        <select
          class="sy-field sy-field-sm"
          aria-label="Time window"
          data-testid="decisions-days"
          value={String(days())}
          onChange={(ev) => onDaysChange(Number(ev.currentTarget.value))}
        >
          <option value="7">Last 7 days</option>
          <option value="30">Last 30 days</option>
          <option value="90">Last 90 days</option>
        </select>
        <button
          type="button"
          class="sy-btn sy-btn-sm"
          data-testid="decisions-refresh"
          disabled={loading()}
          onClick={() => void reload()}
        >
          Refresh
        </button>
      </div>

      <div
        class="flex-1 min-h-0 overflow-y-auto px-4 py-3 space-y-2.5"
        data-testid="decisions-list"
      >
        <Show when={error()}>
          {(err) => (
            <p
              role="alert"
              class="m-0 rounded-[var(--sy-radius-md)] bg-[var(--sy-red-soft)] px-3 py-2 fs-12 text-[var(--sy-red)]"
            >
              {err()}
            </p>
          )}
        </Show>

        <Show
          when={!(loading() && filtered().length === 0)}
          fallback={
            <p class="m-0 fs-12 text-[var(--sy-text-muted)]" data-testid="decisions-loading">
              Loading auto-decisions…
            </p>
          }
        >
          <For
            each={filtered()}
            fallback={
              <p class="m-0 fs-12.5 text-[var(--sy-text-muted)]" data-testid="decisions-empty">
                No auto-decided questions in this window. Questions answered automatically by Level
                1/Level 2 autonomy or delegated to the orchestrator appear here.
              </p>
            }
          >
            {(q) => {
              const st = decisionState(q);
              const lvl = autonomyBadge(q);
              const ts = timestamp(q);
              const userAns = overriddenChoice(q);
              const rat = rationale(q);
              const tsid = issueSid(q);
              const alts = alternativeOptions(q);

              return (
                <article
                  class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-3.5 space-y-2 fs-12"
                  data-testid="decision-row"
                  data-question={q.sid}
                  data-decision-state={st}
                >
                  <header class="flex flex-wrap items-center gap-1.5 fs-11 text-[var(--sy-text-muted)]">
                    <span class="font-mono-ide text-[var(--sy-text-secondary)]">
                      {displayId(q.sid)}
                    </span>
                    <span
                      class={[
                        'rounded-full px-1.5 py-px fs-10 font-semibold',
                        {
                          'bg-[var(--sy-green-soft)] text-[var(--sy-green)]': st === 'committed',
                          'bg-[var(--sy-amber-soft)] text-[var(--sy-amber)]': st === 'pending',
                          'bg-[var(--sy-violet-soft)] text-[var(--sy-violet)]': st === 'overridden',
                        },
                      ]}
                      data-testid="decision-state-badge"
                    >
                      {stateLabel(q)}
                    </span>
                    <Show when={lvl}>
                      <span class="rounded-full bg-[var(--sy-raised)] px-1.5 py-px fs-10 text-[var(--sy-text-secondary)]">
                        {lvl}
                      </span>
                    </Show>
                    <span
                      class="rounded-full bg-[var(--sy-raised)] px-1.5 py-px fs-10 text-[var(--sy-text-secondary)]"
                      data-testid="decision-source"
                    >
                      {sourceLabel(q)}
                    </span>
                    <Show when={autopilotRuleBadge(q.delegation?.rule)}>
                      {(badge) => (
                        <span
                          class="rounded-full bg-[var(--sy-raised)] px-1.5 py-px fs-10 text-[var(--sy-text-secondary)]"
                          data-testid="decision-rule"
                          data-rule={q.delegation?.rule}
                          title={`Rule: ${autopilotRuleLabel(q.delegation?.rule)}`}
                        >
                          {badge()}
                        </span>
                      )}
                    </Show>
                    <Show when={q.category}>
                      {(cat) => (
                        <span class="rounded-full bg-[var(--sy-raised)] px-1.5 py-px fs-10 text-[var(--sy-text-muted)]">
                          {cat()}
                        </span>
                      )}
                    </Show>
                    <span class="flex-1" />
                    <time datetime={ts} title={ts} data-testid="decision-time">
                      {formatTime(ts)}
                    </time>
                  </header>

                  <h3
                    class="m-0 fs-13 font-semibold leading-snug text-[var(--sy-text)]"
                    data-testid="decision-prompt"
                  >
                    {q.prompt}
                  </h3>

                  <div class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] px-2.5 py-2 space-y-1">
                    <div class="flex flex-wrap items-baseline gap-1.5">
                      <span class="fs-11 font-medium text-[var(--sy-text-muted)]">Chosen:</span>
                      <span
                        class="fs-12.5 font-medium text-[var(--sy-text)]"
                        data-testid="decision-choice"
                      >
                        {chosenText(q)}
                      </span>
                      <Show when={userAns}>
                        <span
                          class="fs-11 text-[var(--sy-violet)]"
                          data-testid="decision-overridden-to"
                        >
                          → Overridden to “{userAns}”
                        </span>
                      </Show>
                    </div>
                    <Show when={rat}>
                      <p
                        class="m-0 fs-11.5 text-[var(--sy-text-secondary)]"
                        data-testid="decision-rationale"
                      >
                        <span class="text-[var(--sy-text-muted)]">Rationale:</span> {rat}
                      </p>
                    </Show>
                  </div>

                  <footer class="flex flex-wrap items-center gap-2 pt-0.5 fs-11">
                    <Show when={q.chat_sid || q.task_sid}>
                      {(csid) => (
                        <button
                          type="button"
                          class="sy-btn sy-btn-sm"
                          data-testid="decision-session-link"
                          onClick={() => openSession(csid())}
                        >
                          <Icon name="chat" size={11} />
                          <span class="font-mono-ide">{displayId(csid())}</span>
                          <Show when={q.chat_title || q.task_title}>
                            {(ct) => <span class="truncate max-w-[160px]">{ct()}</span>}
                          </Show>
                        </button>
                      )}
                    </Show>
                    <Show when={tsid}>
                      <button
                        type="button"
                        class="sy-btn sy-btn-sm"
                        data-testid="decision-issue-link"
                        onClick={() => openIssue(tsid)}
                      >
                        <Icon name="list-todo" size={11} />
                        <span data-testid="decision-issue-id">
                          <IssueId
                            issue={app.issues.bySid(tsid)}
                            label={app.issues.bySid(tsid) ? null : displayId(tsid)}
                          />
                        </span>
                      </button>
                    </Show>
                    <Show when={q.project_name}>
                      {(pname) => <span class="text-[var(--sy-text-muted)]">{pname()}</span>}
                    </Show>
                    <span class="flex-1" />
                    <Show when={canOverride(q)}>
                      <button
                        type="button"
                        class="sy-btn sy-btn-sm sy-btn-soft"
                        data-testid="decision-override-btn"
                        disabled={app.questions.busy.has(q.id)}
                        onClick={() => toggleOverride(q.id)}
                      >
                        {overrideOpenId() === q.id ? 'Cancel' : 'Override / Send Correction'}
                      </button>
                    </Show>
                  </footer>

                  <Show when={overrideOpenId() === q.id}>
                    <div
                      class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-2)] p-2.5 space-y-2 border border-[var(--sy-hairline)]"
                      data-testid="decision-override-panel"
                    >
                      <Show when={alts.length > 0}>
                        <div class="flex flex-wrap items-center gap-1.5">
                          <span class="fs-11 text-[var(--sy-text-muted)]">Pick correction:</span>
                          <For each={alts}>
                            {(opt) => (
                              <button
                                type="button"
                                class="sy-btn sy-btn-sm sy-btn-primary"
                                data-testid={`decision-override-option-${opt.id}`}
                                disabled={app.questions.busy.has(q.id)}
                                onClick={() => void sendOverrideOption(q, opt)}
                              >
                                {opt.label}
                              </button>
                            )}
                          </For>
                        </div>
                      </Show>
                      <form
                        class="flex items-center gap-1.5"
                        onSubmit={(ev) => {
                          ev.preventDefault();
                          void sendOverrideText(q);
                        }}
                      >
                        <input
                          type="text"
                          class="sy-field sy-field-sm flex-1 min-w-0"
                          placeholder="Or type a correction note to send to the agent…"
                          aria-label="Correction message"
                          data-testid="decision-override-input"
                          value={overrideText()}
                          onInput={(ev) => setOverrideText(ev.currentTarget.value)}
                          name="overrideText"
                          disabled={app.questions.busy.has(q.id)}
                        />
                        <button
                          type="submit"
                          class="sy-btn sy-btn-sm sy-btn-primary"
                          data-testid="decision-override-send"
                          disabled={!overrideText().trim() || app.questions.busy.has(q.id)}
                        >
                          Send correction
                        </button>
                      </form>
                    </div>
                  </Show>
                </article>
              );
            }}
          </For>
        </Show>
      </div>
    </div>
  );
}

export default DecisionsAuditLog;
