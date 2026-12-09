import { For, Show, createEffect, createMemo, createSignal } from 'solid-js';
import { useApp } from '../../core/app-context';
import type { Project, Repo } from '../../core/models/syre.models';
import { Icon } from '../../shared/Icon';
import { ModalDialog } from '../../shared/ModalDialog';
import { Contained } from '../../shared/Contained';
import { CommitChecks } from '../deploy/DeployOpsParts';
import {
  type PipelineArtifact,
  type PipelineRun,
  type PipelineRunState,
  type PipelineStep,
  type PipelineStepState,
  artifactDownloadUrl,
  pipelineAt,
  pipelineFailingStep,
  pipelineRunDuration,
  pipelineRunLive,
  pipelineTriggerLabel,
} from './pipeline.models';
import { errorText } from '../../shared/error-text';
import { formatBytes } from '../../shared/format-bytes';
import { formatDuration } from '../../shared/duration';
import { shortDigest } from '../../shared/digest';

const STATE_TONE: Record<PipelineRunState | PipelineStepState, string> = {
  queued: 'var(--sy-text-muted)',
  pending: 'var(--sy-text-muted)',
  running: 'var(--sy-amber)',
  passed: 'var(--sy-green)',
  failed: 'var(--sy-red)',
  error: 'var(--sy-red)',
  canceled: 'var(--sy-text-muted)',
  skipped: 'var(--sy-text-muted)',
};

export interface PipelineRunsDialogProps {
  /** Controlled open state; defaults to `true` when conditionally rendered. */
  open?: boolean;
  project: Project;
  /** One repo's runs (and running its pipeline); null/undefined for the whole project. */
  repo?: Repo | null;
  onClose: () => void;
}

/**
 * A project's (or one repo's) pipeline runs at a commit (docs/design/factory.md): the runs
 * newest first, and the selected run's steps with their states, durations and output
 * tails, live as the hub pushes them, and a passed run's artifacts with download links.
 * With a repo, a person can run its pipeline at a ref or commit, and cancel a run that has
 * not ended.
 */
export function PipelineRunsDialog(props: PipelineRunsDialogProps) {
  const app = useApp();

  const [at, setAt] = createSignal('');
  const [busy, setBusy] = createSignal(false);
  const [error, setError] = createSignal('');
  const [selectedId, setSelectedId] = createSignal('');
  /** Open steps ("runId:index") with their fetched tail and the step state it was read at. */
  const [tails, setTails] = createSignal<Record<string, { text: string; state: PipelineStepState }>>(
    {},
  );
  const [openSteps, setOpenSteps] = createSignal<Record<string, boolean>>({});

  const runs = createMemo(() => app.pipelines.runsFor(props.project.id, props.repo?.id));
  const selected = createMemo(() => {
    const list = runs();
    return list.find((r) => r.id === selectedId()) ?? list[0];
  });

  const loadKey = createMemo(() => `${props.project.id}\0${props.repo?.id ?? ''}`);
  createEffect(
    () => loadKey(),
    (key) => {
      const [projectId, repoId] = key.split('\0');
      void app.pipelines.load(projectId, repoId || undefined);
    },
  );

  async function loadTail(runId: string, step: PipelineStep): Promise<void> {
    const key = `${runId}:${step.index}`;
    // Mark the state first so the effect does not fetch twice while this one is in flight.
    setTails((m) => ({ ...m, [key]: { text: m[key]?.text ?? '', state: step.state } }));
    try {
      const t = await app.pipelines.stepTail(runId, step.index);
      setTails((m) => ({ ...m, [key]: { text: t.tail, state: step.state } }));
    } catch (err) {
      setTails((m) => ({
        ...m,
        [key]: {
          text: errorText(err, 'Could not read the output.'),
          state: step.state,
        },
      }));
    }
  }

  // An open step's tail is read again when its state changes (running → failed).
  createEffect(
    () => {
      const run = selected();
      if (!run) return [] as Array<{ runId: string; step: PipelineStep }>;
      const openMap = openSteps();
      const tailMap = tails();
      const due: Array<{ runId: string; step: PipelineStep }> = [];
      for (const step of run.steps ?? []) {
        const key = `${run.id}:${step.index}`;
        if (openMap[key] && tailMap[key]?.state !== step.state) {
          due.push({ runId: run.id, step });
        }
      }
      return due;
    },
    (due) => {
      for (const item of due) {
        void loadTail(item.runId, item.step);
      }
    },
  );

  function tone(state: PipelineRunState | PipelineStepState): string {
    return STATE_TONE[state] ?? 'var(--sy-text-muted)';
  }

  /** How long it took: '' before it started. */
  function took(ms: number | undefined): string {
    return ms ? formatDuration(ms, { subsecond: true }) : '';
  }

  function duration(run: PipelineRun): string {
    return took(pipelineRunDuration(run));
  }

  function stepDuration(step: PipelineStep): string {
    return took(step.duration_ms);
  }

  function when(iso: string): string {
    const d = new Date(iso);
    return Number.isNaN(d.getTime())
      ? ''
      : d.toLocaleString(undefined, {
          month: 'short',
          day: 'numeric',
          hour: '2-digit',
          minute: '2-digit',
        });
  }

  function isOpen(run: PipelineRun, step: PipelineStep): boolean {
    return !!openSteps()[`${run.id}:${step.index}`];
  }

  function tailOf(run: PipelineRun, step: PipelineStep): string {
    const t = tails()[`${run.id}:${step.index}`];
    if (!t) return 'Loading…';
    return t.text || (step.state === 'running' ? 'No output yet.' : 'No output.');
  }

  function toggleStep(run: PipelineRun, step: PipelineStep): void {
    const key = `${run.id}:${step.index}`;
    setOpenSteps((m) => ({ ...m, [key]: !m[key] }));
  }

  async function act(fn: () => Promise<void>): Promise<void> {
    setBusy(true);
    setError('');
    try {
      await fn();
    } catch (err) {
      setError(errorText(err, 'Something went wrong'));
    } finally {
      setBusy(false);
    }
  }

  async function start(event: SubmitEvent): Promise<void> {
    event.preventDefault();
    const r = props.repo;
    if (!r || busy()) return;
    const v = at().trim();
    const target = /^[0-9a-f]{7,64}$/i.test(v) ? { sha: v } : v ? { ref: v } : {};
    const projectId = props.project.id;
    await act(async () => {
      const run = await app.pipelines.start(projectId, r.id, target);
      setSelectedId(run.id);
      setAt('');
    });
  }

  async function cancel(run: PipelineRun): Promise<void> {
    await act(() => app.pipelines.cancel(run.id));
  }

  function downloadUrl(a: PipelineArtifact): string {
    return artifactDownloadUrl(a);
  }

  return (
    <ModalDialog
      open={props.open ?? true}
      onOpenChange={(next) => {
        if (!next) props.onClose();
      }}
      labelledBy="sy-pipeline-title"
      panelClass="w-full max-w-3xl rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-2)] p-5 max-h-[86vh] overflow-y-auto"
    >
      <div data-dialog-header="" class="flex items-start gap-3 mb-3">
        <div class="flex-1 min-w-0">
          <h2 id="sy-pipeline-title" class="m-0 fs-15 font-semibold">
            Pipeline runs
          </h2>
          <p class="m-0 mt-1 fs-12 text-[var(--sy-text-secondary)] truncate">
            {props.project.name}
            <Show when={props.repo}>{(r) => <> / {r().name}</>}</Show>
          </p>
        </div>
        <button type="button" class="sy-icon-btn" aria-label="Close" onClick={() => props.onClose()}>
          <Icon name="close" size={15} />
        </button>
      </div>

      <Show when={props.repo}>
        {(r) => (
          <form
            class="mb-3 flex flex-wrap items-center gap-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] p-2.5"
            onSubmit={(e) => void start(e)}
          >
            <label class="fs-11.5 text-[var(--sy-text-muted)]" for="sy-pipeline-at">
              Run at
            </label>
            <input
              id="sy-pipeline-at"
              name="at"
              class="sy-field sy-field-sm font-mono-ide flex-1 min-w-[140px]"
              data-testid="pipeline-run-at"
              placeholder={r().default_branch || 'branch, tag or commit'}
              value={at()}
              onInput={(e) => setAt(e.currentTarget.value)}
            />
            <button
              type="submit"
              class="sy-btn sy-btn-sm sy-btn-primary"
              data-testid="pipeline-run-start"
              disabled={busy()}
            >
              Run pipeline
            </button>
          </form>
        )}
      </Show>

      <Show when={error() || app.pipelines.error()}>
        {(msg) => (
          <p
            role="alert"
            class="m-0 mb-3 rounded-[var(--sy-radius-md)] bg-[var(--sy-red-soft)] px-3 py-2 fs-12 text-[var(--sy-red)]"
          >
            {msg()}
          </p>
        )}
      </Show>

      <Show
        when={runs().length > 0}
        fallback={
          <p class="m-0 fs-12.5 text-[var(--sy-text-muted)]" data-testid="pipeline-runs-empty">
            No pipeline runs yet. A merge into the default branch runs the repo&apos;s pipeline.
          </p>
        }
      >
        <div class="grid grid-cols-1 md:grid-cols-[minmax(0,1fr)_minmax(0,1.5fr)] gap-3">
          <ul
            class="m-0 p-0 list-none flex flex-col gap-1"
            data-testid="pipeline-runs-list"
            aria-label="Pipeline runs"
          >
            <For each={runs()} keyed={(r) => r.id}>
              {(run) => {
                const failing = createMemo(() => pipelineFailingStep(run()));
                const isSelected = createMemo(() => run().id === selected()?.id);
                return (
                  <li>
                    <button
                      type="button"
                      class="w-full text-left rounded-[var(--sy-radius-md)] px-2.5 py-1.5 hover:bg-[var(--sy-raised)]"
                      style={{ background: isSelected() ? 'var(--sy-raised)' : undefined }}
                      aria-pressed={isSelected() ? 'true' : 'false'}
                      data-run={run().sid}
                      onClick={() => setSelectedId(run().id)}
                    >
                      <div class="flex items-center gap-2 fs-12">
                        <span
                          class="inline-block w-2 h-2 rounded-full shrink-0"
                          style={{ background: tone(run().state) }}
                          aria-hidden="true"
                        />
                        <span class="font-medium" style={{ color: tone(run().state) }}>
                          {run().state}
                        </span>
                        <Show when={!props.repo}>
                          <span class="truncate">{run().repo}</span>
                        </Show>
                        <span class="font-mono-ide fs-11 text-[var(--sy-text-muted)] truncate">
                          {pipelineAt(run())}
                        </span>
                      </div>
                      <div class="flex items-center gap-2 fs-11 text-[var(--sy-text-muted)]">
                        <span class="font-mono-ide">{run().sid}</span>
                        <Show when={failing()}>
                          {(f) => <span class="text-[var(--sy-red)] truncate">{f().name}</span>}
                        </Show>
                        <Show when={run().machine}>
                          {(m) => <span class="truncate">{m()}</span>}
                        </Show>
                        <span class="flex-1" />
                        <span>{when(run().created_at)}</span>
                      </div>
                    </button>
                  </li>
                );
              }}
            </For>
          </ul>

          <Show when={selected()}>
            {(run) => {
              const dur = createMemo(() => duration(run()));
              return (
                <section
                  class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-1)] p-3 min-w-0"
                  data-testid="pipeline-run-detail"
                  aria-label={`Run ${run().sid}`}
                >
                  <div class="flex flex-wrap items-center gap-2">
                    <span class="font-mono-ide fs-12">{run().sid}</span>
                    <span
                      class="fs-12 font-medium"
                      style={{ color: tone(run().state) }}
                      data-testid="pipeline-run-state"
                    >
                      {run().state}
                    </span>
                    <span class="fs-11.5 text-[var(--sy-text-muted)]">
                      {run().repo} · <span class="font-mono-ide">{pipelineAt(run())}</span>
                    </span>
                    <span class="flex-1" />
                    <Show when={pipelineRunLive(run())}>
                      <button
                        type="button"
                        class="sy-btn sy-btn-sm"
                        data-testid="pipeline-run-cancel"
                        disabled={busy()}
                        onClick={() => void cancel(run())}
                      >
                        Cancel
                      </button>
                    </Show>
                  </div>

                  <p class="m-0 mt-1 fs-11 text-[var(--sy-text-muted)]">
                    {pipelineTriggerLabel(run().trigger)}
                    <Show when={run().machine}>{(m) => <> · on {m()}</>}</Show>
                    <Show when={dur()}>{(d) => <> · {d()}</>}</Show>
                  </p>

                  <Show when={run().sha && !pipelineRunLive(run()) ? run().sha : undefined}>
                    {(sha) => (
                      <div class="mt-2">
                        <Contained name="External CI" inline>
                          <CommitChecks projectId={run().project_id} repo={run().repo_id} sha={sha()} />
                        </Contained>
                      </div>
                    )}
                  </Show>

                  <Show when={run().error}>
                    {(err) => (
                      <p
                        class="m-0 mt-2 fs-11.5 text-[var(--sy-text-secondary)]"
                        data-testid="pipeline-run-error"
                      >
                        {err()}
                      </p>
                    )}
                  </Show>

                  <ol class="m-0 mt-2 p-0 list-none flex flex-col gap-1" aria-label="Steps">
                    <For
                      each={run().steps ?? []}
                      keyed={(s) => s.index}
                      fallback={
                        <li class="fs-11.5 text-[var(--sy-text-muted)]">
                          {pipelineRunLive(run())
                            ? 'Waiting for the machine to read the pipeline…'
                            : 'No steps ran.'}
                        </li>
                      }
                    >
                      {(step) => (
                        <li data-step={step().name}>
                          <button
                            type="button"
                            class="w-full flex items-center gap-2 rounded-[var(--sy-radius-md)] px-2 py-1 fs-12 text-left hover:bg-[var(--sy-raised)]"
                            aria-expanded={isOpen(run(), step()) ? 'true' : 'false'}
                            disabled={step().state === 'pending'}
                            onClick={() => toggleStep(run(), step())}
                          >
                            <span
                              class="inline-block w-2 h-2 rounded-full shrink-0"
                              style={{ background: tone(step().state) }}
                              aria-hidden="true"
                            />
                            <span class="font-medium">{step().name}</span>
                            <Show when={step().release}>
                              <span class="rounded px-1.5 fs-10 bg-[var(--sy-raised)] text-[var(--sy-text-muted)]">
                                release
                              </span>
                            </Show>
                            <span class="fs-11" style={{ color: tone(step().state) }}>
                              {step().state}
                              <Show when={step().state === 'failed'}>
                                {` (exit ${step().exit ?? 0})`}
                              </Show>
                            </span>
                            <span class="flex-1" />
                            <span class="fs-11 text-[var(--sy-text-muted)]">
                              {stepDuration(step())}
                            </span>
                          </button>
                          <Show when={isOpen(run(), step())}>
                            <pre
                              class="m-0 mt-1 ml-4 max-h-64 overflow-auto rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] p-2 font-mono-ide fs-10.5 whitespace-pre-wrap break-words"
                              data-testid={`pipeline-step-tail-${step().index}`}
                            >
                              {tailOf(run(), step())}
                            </pre>
                          </Show>
                        </li>
                      )}
                    </For>
                  </ol>

                  <Show when={run().artifacts?.length}>
                    <div class="mt-2" data-testid="pipeline-run-artifacts">
                      <div class="mb-1 fs-11 text-[var(--sy-text-muted)]">Artifacts</div>
                      <ul class="m-0 p-0 list-none flex flex-col gap-1" aria-label="Artifacts">
                        <For each={run().artifacts ?? []} keyed={(a) => a.name}>
                          {(a) => (
                            <li
                              class="flex items-center gap-2 px-2 fs-12 min-w-0"
                              data-artifact={a().name}
                            >
                              <a
                                class="font-medium text-[var(--sy-blue)] hover:underline truncate"
                                href={downloadUrl(a())}
                                download={a().name}
                                data-testid={`pipeline-artifact-${a().name}`}
                                title={`Download ${a().path}`}
                              >
                                {a().name}
                              </a>
                              <span class="fs-11 text-[var(--sy-text-muted)] shrink-0">
                                {formatBytes(a().size)}
                              </span>
                              <span
                                class="font-mono-ide fs-10.5 text-[var(--sy-text-muted)] truncate"
                                title={a().digest}
                              >
                                {shortDigest(a().digest)}
                              </span>
                              <span class="flex-1" />
                              <span class="fs-11 text-[var(--sy-text-muted)] shrink-0">
                                {a().step}
                              </span>
                            </li>
                          )}
                        </For>
                      </ul>
                    </div>
                  </Show>

                  <Show when={run().digest_text}>
                    {(digest) => (
                      <details class="mt-2 fs-11.5" open>
                        <summary class="text-[var(--sy-text-secondary)]">
                          Digest (what the Orchestrator reads)
                        </summary>
                        <pre
                          class="m-0 mt-1 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] p-2 font-mono-ide fs-10.5 whitespace-pre-wrap break-words"
                          data-testid="pipeline-run-digest"
                        >
                          {digest()}
                        </pre>
                      </details>
                    )}
                  </Show>
                </section>
              );
            }}
          </Show>
        </div>
      </Show>
    </ModalDialog>
  );
}

export default PipelineRunsDialog;
