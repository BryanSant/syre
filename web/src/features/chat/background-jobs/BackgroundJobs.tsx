import {
  For,
  Show,
  createEffect,
  createMemo,
  createSignal,
  createUniqueId,
  untrack,
} from 'solid-js';
import { useApp } from '../../../core/app-context';
import type { NodeDetail, SessionActivity } from '../../../core/models/activity.models';
import { Icon } from '../../../shared/Icon';
import { Collapse } from '../../../shared/motion/Collapse';
import { PresenceList } from '../../../shared/motion/PresenceList';
import { spinnerStateOf } from '../../../shared/spinner-logic';
import { Tooltip } from '../../../shared/Tooltip';
import { askAvailability } from '../../../views/fleet/fleet-logic';
import {
  JOB_DETAIL_REFRESH_MS,
  JOB_STEPS_SHOWN,
  type JobRow,
  type JobStep,
  elapsedText,
  isAgentRow,
  jobRows,
  jobSteps,
  jobsSummary,
  mergeJobs,
  procOf,
  visibleJobs,
} from './background-jobs-logic';
import './BackgroundJobs.css';

export interface BackgroundJobsProps {
  /** The session's live activity (ActivityStore.forChat / forTask). */
  activity?: SessionActivity | null;
  /** The session, for Ask to stop, Kill and the node detail; without an id the dock is read-only. */
  sessionKind?: 'task' | 'chat';
  sessionId?: string;
  /** Currently focused sub-agent job id (when the parent chat pane supports switching). */
  focusedJobId?: string | null;
  /** True when the host supports opening a sub-agent's full transcript view. */
  canInspectTranscript?: boolean;
  /** Emits the sub-agent job id to inspect (or null to return to main). */
  onOpenSubagent?: (jobId: string | null) => void;
  class?: string;
}

/**
 * The background-jobs dock (SYR-SWDVX): the shells and sub-agents a session runs beside
 * its main loop, as rows just above the composer.
 */
/** The banner over the jobs while background sub-agents run, or '' when none do. */
function waitingBanner(rows: readonly JobRow[]): string {
  const liveAgents = rows.filter((r) => isAgentRow(r) && r.state !== 'ended');
  if (!liveAgents.length) return '';
  return liveAgents.length === 1
    ? 'Waiting for 1 background sub-agent to finish'
    : `Waiting for ${liveAgents.length} background sub-agents to finish`;
}

export function BackgroundJobs(props: BackgroundJobsProps) {
  const app = useApp();
  const uid = createUniqueId();

  const sessionKind = () => props.sessionKind ?? 'chat';
  const sessionId = () => props.sessionId ?? '';

  const [now, setNow] = createSignal(Date.now());
  const [rows, setRows] = createSignal<JobRow[]>([]);
  const [open, setOpen] = createSignal<string | null>(null);
  const [showAll, setShowAll] = createSignal(false);
  const [pending, setPending] = createSignal(false);
  const [note, setNote] = createSignal<{ text: string; error: boolean } | null>(null);
  const [details, setDetails] = createSignal<Record<string, { data?: NodeDetail; error?: string }>>(
    {},
  );


  const ask = createMemo(() => {
    const a = props.activity;
    const state = spinnerStateOf(a ?? undefined);
    return askAvailability({ kind: sessionKind(), done: !a || a.state === 'done', state });
  });

  const ticking = createMemo(() => rows().length > 0);

  const canRead = (r: JobRow): boolean => {
    if (!sessionId()) return false;
    return !!r.job.has_output || isAgentRow(r);
  };

  const loadDetail = async (r: JobRow) => {
    const kind = sessionKind();
    const sid = sessionId();
    if (!sid) return;
    try {
      const data = await app.api.nodeDetail(kind, sid, r.job.id);
      setDetails((d) => ({ ...d, [r.key]: { data } }));
    } catch (e) {
      const error = e instanceof Error ? e.message : String(e);
      setDetails((d) => (d[r.key]?.data ? d : { ...d, [r.key]: { error } }));
    }
  };

  createEffect(
    () => ({ activity: props.activity, tick: now() }),
    ({ activity, tick }) => {
      const current = jobRows(activity, tick);
      setRows((prev) => mergeJobs(prev, current, tick));
    },
  );

  createEffect(
    () => ticking(),
    (active) => {
      if (!active) return;
      const t = setInterval(() => setNow(Date.now()), 1000);
      return () => clearInterval(t);
    },
  );

  // Refresh open job detail every few seconds while it runs.
  createEffect(
    () => ({ key: open(), sid: sessionId(), kind: sessionKind() }),
    ({ key }) => {
      if (!key) return;
      const row = untrack(() => rows().find((r) => r.key === key));
      if (!row || !canRead(row)) return;
      void loadDetail(row);
      const t = setInterval(() => {
        const cur = untrack(() => rows().find((r) => r.key === key));
        if (cur && cur.state !== 'ended') void loadDetail(cur);
      }, JOB_DETAIL_REFRESH_MS);
      return () => clearInterval(t);
    },
  );

  // Close open detail if its row vanished; reset showAll when dock empties.
  createEffect(
    () => rows(),
    (list) => {
      const keys = new Set(list.map((r) => r.key));
      const curOpen = untrack(() => open());
      if (curOpen && !keys.has(curOpen)) setOpen(null);
      if (list.length === 0) setShowAll(false);
    },
  );

  const toggle = (key: string) => {
    setNote(null);
    setOpen((cur) => (cur === key ? null : key));
  };

  const detailId = (r: JobRow): string =>
    `sy-job-${uid}-${r.key.replace(/[^a-zA-Z0-9_-]/g, '-')}`;

  const age = (r: JobRow): string => elapsedText((r.endedAt ?? now()) - r.startedAt);
  const since = (iso: string): string => elapsedText(now() - (Date.parse(iso) || now()));
  const clockTime = (ms: number): string =>
    new Date(ms).toLocaleTimeString([], { hour: 'numeric', minute: '2-digit', second: '2-digit' });

  const inspectAgent = (jobId: string) => {
    props.onOpenSubagent?.(props.focusedJobId === jobId ? null : jobId);
  };

  const kindLabel = (r: JobRow): string => {
    switch (r.kind) {
      case 'shell':
        return 'Shell';
      case 'server':
        return 'Server';
      case 'subagent':
        return 'Sub-agent';
      case 'agent':
        return 'Agent';
    }
  };

  /** A process's row (a shell or a server): its command, output, Ask to stop and Kill. */
  const isProcRow = (r: JobRow): boolean => r.kind === 'shell' || r.kind === 'server';

  const stepsOf = (d: NodeDetail): { steps: JobStep[]; hidden: boolean } =>
    jobSteps(d.events ?? [], JOB_STEPS_SHOWN, !!d.events_truncated);

  const act = async (action: 'ask' | 'kill', r: JobRow) => {
    const p = procOf(r);
    const sid = sessionId();
    if (!p || !sid) return null;
    setPending(true);
    try {
      return await app.api.shellAction(sessionKind(), sid, action, [
        { pid: p.pid, started_at: p.startedAt },
      ]);
    } catch (e) {
      setNote({ text: e instanceof Error ? e.message : String(e), error: true });
      return null;
    } finally {
      setPending(false);
    }
  };

  const askStop = async (r: JobRow) => {
    const res = await act('ask', r);
    if (res) {
      setNote({
        text:
          res.delivery === 'after_turn'
            ? 'The agent will be asked to stop it when its turn ends.'
            : 'Asked the agent to stop it.',
        error: false,
      });
    }
  };

  const kill = async (r: JobRow) => {
    const p = procOf(r);
    if (!p) return;
    const confirmed = await app.confirmDialog.confirm({
      title: 'Kill process?',
      message: `Kill “${p.command}” (pid ${p.pid}) and every process it started?`,
      confirmLabel: 'Kill',
      danger: true,
    });
    if (!confirmed) return;
    if (await act('kill', r)) setNote({ text: 'Killing it…', error: false });
  };

  return (
    // The panel shuts with the rows it last had, so its last job shrinks out with it.
    <Collapse when={rows().length > 0 && rows()} class="shrink-0">
      {(shown) => {
        const view = createMemo(() => visibleJobs(shown(), showAll()));
        const summary = createMemo(() => jobsSummary(shown()));
        return (
          <section
            class={['sy-jobs', props.class]}
            aria-label={`Running in the background: ${summary()}`}
            data-testid="background-jobs"
          >
            <Collapse when={waitingBanner(shown())}>
              {(text) => (
                <div class="sy-jobs-banner" role="status" data-testid="background-agents-waiting">
                  <span class="sy-job-ind" data-state="working" aria-hidden="true" />
                  <span class="truncate">{text()}</span>
                </div>
              )}
            </Collapse>

            <ul class="m-0 p-0 list-none">
              <PresenceList each={view().shown} keyOf={(r) => r.key}>
                {(r) => (
                  <div
                    class={['sy-job', { 'sy-job-focused': props.focusedJobId === r().job.id }]}
                    data-kind={r().kind}
                    data-depth={r().depth}
                    style={{ 'margin-left': `${r().depth * 0.9}rem` }}
                    data-state={r().state}
                    data-failed={r().failed ? 'true' : undefined}
                    data-testid="background-job"
                    data-key={r().key}
                  >
                    <div class="sy-job-row-wrap">
                      <button
                        type="button"
                        class="sy-job-head"
                        aria-expanded={open() === r().key ? 'true' : 'false'}
                        aria-controls={detailId(r())}
                        onClick={() => toggle(r().key)}
                      >
                        <span
                          class="sy-job-ind"
                          data-state={r().state}
                          data-failed={r().failed ? 'true' : undefined}
                          aria-hidden="true"
                        >
                          <Show when={r().state === 'ended'}>
                            <Icon name={r().failed ? 'x' : 'check'} size={9} />
                          </Show>
                        </span>
                        <Icon
                          class="sy-job-icon"
                          name={isAgentRow(r()) ? 'sparkle' : 'shell'}
                          size={12}
                        />
                        <span class="sy-sr-only">{kindLabel(r())}:</span>
                        <span
                          class={[
                            'sy-job-title',
                            { 'sy-job-grow': !r().line, 'sy-job-mono': !!r().titleMono },
                          ]}
                        >
                          {r().title}
                        </span>
                        <Show when={r().line}>
                          {(line) => <span class="sy-job-line">{line()}</span>}
                        </Show>
                        <span class="sy-job-word" data-testid="background-job-state">
                          {r().word}
                        </span>
                        <Show when={r().startKnown}>
                          <span class="sy-job-age" aria-label={`for ${age(r())}`}>
                            {age(r())}
                          </span>
                        </Show>
                        <Icon class="sy-job-chev" name="chevron-right" size={11} />
                      </button>

                      <Show when={isAgentRow(r()) && sessionId() && props.canInspectTranscript}>
                        <Tooltip
                          text={
                            props.focusedJobId === r().job.id
                              ? 'Back to main conversation'
                              : 'Open sub-agent transcript'
                          }
                        >
                          <button
                            type="button"
                            class={[
                              'sy-job-open-btn',
                              { 'sy-job-open-active': props.focusedJobId === r().job.id },
                            ]}
                            data-testid="background-job-open-transcript"
                            onClick={() => inspectAgent(r().job.id)}
                          >
                            {props.focusedJobId === r().job.id ? 'Main' : 'Inspect'}
                          </button>
                        </Tooltip>
                      </Show>
                    </div>

                    <Collapse when={open() === r().key}>
                      <div
                        class="sy-job-detail"
                        id={detailId(r())}
                        data-testid="background-job-detail"
                      >
                        <Show when={isProcRow(r()) && r().job.command}>
                          {(cmd) => <pre class="sy-job-cmd">{cmd()}</pre>}
                        </Show>
                        <dl class="sy-job-facts">
                          <Show
                            when={
                              isProcRow(r()) &&
                              r().job.summary &&
                              r().job.summary !== r().job.command &&
                              r().job.summary !== r().title
                            }
                          >
                            <dt>Doing</dt>
                            <dd>{r().job.summary}</dd>
                          </Show>
                          <Show when={isAgentRow(r()) && r().job.label}>
                            <dt>Doing</dt>
                            <dd class="sy-job-mono">{r().job.label}</dd>
                          </Show>
                          <Show when={r().job.agent_type}>
                            {(at) => (
                              <>
                                <dt>Type</dt>
                                <dd>{at()}</dd>
                              </>
                            )}
                          </Show>
                          <dt>State</dt>
                          <dd>
                            {r().word}
                            {r().state !== 'ended' && r().job.since ? ` for ${since(r().job.since ?? '')}` : ''}
                          </dd>
                          <Show when={r().startKnown}>
                            <dt>Started</dt>
                            <dd>
                              {clockTime(r().startedAt)} ({age(r())} ago)
                            </dd>
                          </Show>
                          <Show when={r().job.pid}>
                            {(pid) => (
                              <>
                                <dt>Process</dt>
                                <dd>
                                  pid {pid()}
                                  {r().job.dangling ? ', still running after the session ended' : ''}
                                </dd>
                              </>
                            )}
                          </Show>
                        </dl>

                        <Show when={canRead(r())}>
                          <Show
                            when={details()[r().key]}
                            fallback={
                              <p class="m-0 fs-11.5 text-[var(--sy-text-muted)]" role="status">
                                Reading it on its machine…
                              </p>
                            }
                          >
                            {(d) => (
                              <Show
                                when={d().data}
                                fallback={
                                  <Show
                                    when={d().error}
                                    fallback={
                                      <p class="m-0 fs-11.5 text-[var(--sy-text-muted)]" role="status">
                                        Reading it on its machine…
                                      </p>
                                    }
                                  >
                                    {(err) => (
                                      <p class="m-0 fs-11.5 text-[var(--sy-red)]" role="alert">
                                        {err()}
                                      </p>
                                    )}
                                  </Show>
                                }
                              >
                                {(dd) => (
                                  <Show
                                    when={dd().available}
                                    fallback={
                                      <p
                                        class="m-0 fs-11.5 text-[var(--sy-text-muted)]"
                                        data-testid="background-job-unavailable"
                                      >
                                        {dd().reason}
                                      </p>
                                    }
                                  >
                                    <Show
                                      when={isProcRow(r())}
                                      fallback={
                                        <>
                                          <Show when={dd().prompt}>
                                            {(pr) => (
                                              <details class="sy-job-prompt">
                                                <summary>Prompt</summary>
                                                <pre>{pr()}</pre>
                                              </details>
                                            )}
                                          </Show>
                                          <div class="sy-job-sub">
                                            Steps
                                            {stepsOf(dd()).hidden
                                              ? ` (latest ${stepsOf(dd()).steps.length})`
                                              : ''}
                                          </div>
                                          <ol class="sy-job-steps" data-testid="background-job-steps">
                                            <For
                                              each={stepsOf(dd()).steps}
                                              keyed={(x) => x.key}
                                              fallback={
                                                <li class="text-[var(--sy-text-muted)]">
                                                  No steps yet.
                                                </li>
                                              }
                                            >
                                              {(x) => (
                                                <li data-status={x().status}>
                                                  <span class="sy-job-step-mark" aria-hidden="true">
                                                    {x().mark}
                                                  </span>
                                                  <span class="sy-sr-only">{x().words}:</span>
                                                  <span
                                                    class={[
                                                      'sy-job-step-text',
                                                      { 'sy-job-mono': x().tool },
                                                    ]}
                                                  >
                                                    {x().text}
                                                  </span>
                                                </li>
                                              )}
                                            </For>
                                          </ol>
                                        </>
                                      }
                                    >
                                      <div class="sy-job-sub">
                                        Output{dd().output_truncated ? ' (latest part)' : ''}
                                      </div>
                                      <div
                                        class="sy-job-out"
                                        tabindex={0}
                                        aria-label={`Output of ${r().title}`}
                                      >
                                        <pre data-testid="background-job-output">
                                          {dd().output || 'Nothing yet.'}
                                        </pre>
                                      </div>
                                    </Show>
                                  </Show>
                                )}
                              </Show>
                            )}
                          </Show>
                        </Show>

                        <Show
                          when={
                            isProcRow(r()) &&
                            r().job.pid &&
                            r().state !== 'ended' &&
                            sessionId()
                          }
                        >
                          <div class="flex flex-wrap gap-1.5">
                            <Tooltip text={ask().why}>
                              <button
                                type="button"
                                class="sy-btn sy-btn-sm"
                                data-testid="background-job-ask"
                                disabled={!ask().ok || pending()}
                                onClick={() => void askStop(r())}
                              >
                                Ask to stop
                              </button>
                            </Tooltip>
                            <Tooltip text={`Kill pid ${r().job.pid} and everything it started`}>
                              <button
                                type="button"
                                class="sy-btn sy-btn-sm sy-job-kill"
                                data-testid="background-job-kill"
                                disabled={pending()}
                                onClick={() => void kill(r())}
                              >
                                Kill
                              </button>
                            </Tooltip>
                          </div>
                        </Show>

                        <Show when={note()}>
                          {(n) => (
                            <p
                              class={[
                                'm-0 fs-11.5',
                                n().error
                                  ? 'text-[var(--sy-red)]'
                                  : 'text-[var(--sy-text-secondary)]',
                              ]}
                              role="status"
                            >
                              {n().text}
                            </p>
                          )}
                        </Show>
                      </div>
                    </Collapse>
                  </div>
                )}
              </PresenceList>
            </ul>

            <Show when={view().hidden > 0 || showAll()}>
              <button
                type="button"
                class="sy-jobs-more"
                data-testid="background-jobs-more"
                aria-expanded={showAll() ? 'true' : 'false'}
                onClick={() => setShowAll((v) => !v)}
              >
                {showAll() ? 'Show fewer' : `+${view().hidden} more`}
              </button>
            </Show>
          </section>
        );
      }}
    </Collapse>
  );
}

export default BackgroundJobs;
