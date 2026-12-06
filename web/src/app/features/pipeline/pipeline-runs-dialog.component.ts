import { ChangeDetectionStrategy, Component, OnInit, computed, effect, inject, input, output, signal } from '@angular/core';
import { FormsModule } from '@angular/forms';
import {
  PipelineArtifact,
  PipelineRun,
  PipelineRunState,
  PipelineStep,
  PipelineStepState,
  artifactDownloadUrl,
  formatPipelineDuration,
  pipelineAt,
  pipelineFailingStep,
  pipelineRunDuration,
  pipelineRunLive,
  shortDigest,
} from '../../core/models/pipeline.models';
import { Project, Repo } from '../../core/models/syre.models';
import { PipelineStore } from '../../core/state/pipeline.store';
import { IconComponent } from '../../shared/icon.component';
import { ModalDialogComponent } from '../../shared/modal-dialog.component';
import { formatBytes } from '../../shared/machines/machine-specs';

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

/**
 * A project's (or one repo's) pipeline runs at a commit (docs/design/factory.md): the runs
 * newest first, and the selected run's steps with their states, durations and output
 * tails, live as the hub pushes them, and a passed run's artifacts with download links.
 * With a repo, a person can run its pipeline at a ref or commit, and cancel a run that has
 * not ended.
 */
@Component({
  selector: 'sy-pipeline-runs-dialog',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [FormsModule, ModalDialogComponent, IconComponent],
  template: `
    <app-modal-dialog labelledBy="sy-pipeline-title" panelClass="w-full max-w-3xl rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-2)] p-5 max-h-[86vh] overflow-y-auto" (close)="close.emit()">
      <div data-dialog-header class="flex items-start gap-3 mb-3">
        <div class="flex-1 min-w-0">
          <h2 id="sy-pipeline-title" class="m-0 fs-15 font-semibold">Pipeline runs</h2>
          <p class="m-0 mt-1 fs-12 text-[var(--sy-text-secondary)] truncate">{{ project().name }}@if (repo(); as r) { / {{ r.name }}}</p>
        </div>
        <button type="button" class="sy-icon-btn" aria-label="Close" (click)="close.emit()"><app-icon name="close" [size]="15" /></button>
      </div>

      @if (repo(); as r) {
        <form class="mb-3 flex flex-wrap items-center gap-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] p-2.5" (ngSubmit)="start()">
          <label class="fs-11.5 text-[var(--sy-text-muted)]" for="sy-pipeline-at">Run at</label>
          <input
            id="sy-pipeline-at"
            name="at"
            class="sy-field sy-field-sm font-mono-ide flex-1 min-w-[140px]"
            data-testid="pipeline-run-at"
            [placeholder]="r.default_branch || 'branch, tag or commit'"
            [ngModel]="at()"
            (ngModelChange)="at.set($event)"
          />
          <button type="submit" class="sy-btn sy-btn-sm sy-btn-primary" data-testid="pipeline-run-start" [disabled]="busy()">Run pipeline</button>
        </form>
      }

      @if (error() || pipelines.error()) {
        <p role="alert" class="m-0 mb-3 rounded-[var(--sy-radius-md)] bg-[var(--sy-red-soft)] px-3 py-2 fs-12 text-[var(--sy-red)]">{{ error() || pipelines.error() }}</p>
      }

      @if (runs().length === 0) {
        <p class="m-0 fs-12.5 text-[var(--sy-text-muted)]" data-testid="pipeline-runs-empty">
          No pipeline runs yet. A merge into the default branch runs the repo's pipeline.
        </p>
      } @else {
        <div class="grid grid-cols-1 md:grid-cols-[minmax(0,1fr)_minmax(0,1.5fr)] gap-3">
          <ul class="m-0 p-0 list-none flex flex-col gap-1" data-testid="pipeline-runs-list" aria-label="Pipeline runs">
            @for (run of runs(); track run.id) {
              <li>
                <button
                  type="button"
                  class="w-full text-left rounded-[var(--sy-radius-md)] px-2.5 py-1.5 hover:bg-[var(--sy-raised)]"
                  [style.background]="run.id === selected()?.id ? 'var(--sy-raised)' : null"
                  [attr.aria-pressed]="run.id === selected()?.id"
                  [attr.data-run]="run.sid"
                  (click)="select(run.id)"
                >
                  <div class="flex items-center gap-2 fs-12">
                    <span class="inline-block w-2 h-2 rounded-full shrink-0" [style.background]="tone(run.state)" aria-hidden="true"></span>
                    <span class="font-medium" [style.color]="tone(run.state)">{{ run.state }}</span>
                    @if (!repo()) {
                      <span class="truncate">{{ run.repo }}</span>
                    }
                    <span class="font-mono-ide fs-11 text-[var(--sy-text-muted)] truncate">{{ at$(run) }}</span>
                  </div>
                  <div class="flex items-center gap-2 fs-11 text-[var(--sy-text-muted)]">
                    <span class="font-mono-ide">{{ run.sid }}</span>
                    @if (failingStep(run); as f) {
                      <span class="text-[var(--sy-red)] truncate">{{ f.name }}</span>
                    }
                    @if (run.machine) {
                      <span class="truncate">{{ run.machine }}</span>
                    }
                    <span class="flex-1"></span>
                    <span>{{ when(run.created_at) }}</span>
                  </div>
                </button>
              </li>
            }
          </ul>

          @if (selected(); as run) {
            <section class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-1)] p-3 min-w-0" data-testid="pipeline-run-detail" [attr.aria-label]="'Run ' + run.sid">
              <div class="flex flex-wrap items-center gap-2">
                <span class="font-mono-ide fs-12">{{ run.sid }}</span>
                <span class="fs-12 font-medium" [style.color]="tone(run.state)" data-testid="pipeline-run-state">{{ run.state }}</span>
                <span class="fs-11.5 text-[var(--sy-text-muted)]">{{ run.repo }} · <span class="font-mono-ide">{{ at$(run) }}</span></span>
                <span class="flex-1"></span>
                @if (live(run)) {
                  <button type="button" class="sy-btn sy-btn-sm" data-testid="pipeline-run-cancel" [disabled]="busy()" (click)="cancel(run)">Cancel</button>
                }
              </div>
              <p class="m-0 mt-1 fs-11 text-[var(--sy-text-muted)]">
                {{ run.trigger === 'merge' ? 'After a merge' : 'Started by hand' }}@if (run.machine) { · on {{ run.machine }}}@if (duration(run)) { · {{ duration(run) }}}
              </p>
              @if (run.error) {
                <p class="m-0 mt-2 fs-11.5 text-[var(--sy-text-secondary)]" data-testid="pipeline-run-error">{{ run.error }}</p>
              }
              <ol class="m-0 mt-2 p-0 list-none flex flex-col gap-1" aria-label="Steps">
                @for (step of run.steps ?? []; track step.index) {
                  <li [attr.data-step]="step.name">
                    <button
                      type="button"
                      class="w-full flex items-center gap-2 rounded-[var(--sy-radius-md)] px-2 py-1 fs-12 text-left hover:bg-[var(--sy-raised)]"
                      [attr.aria-expanded]="isOpen(run, step)"
                      [disabled]="step.state === 'pending'"
                      (click)="toggleStep(run, step)"
                    >
                      <span class="inline-block w-2 h-2 rounded-full shrink-0" [style.background]="tone(step.state)" aria-hidden="true"></span>
                      <span class="font-medium">{{ step.name }}</span>
                      @if (step.release) {
                        <span class="rounded px-1.5 fs-10 bg-[var(--sy-raised)] text-[var(--sy-text-muted)]">release</span>
                      }
                      <span class="fs-11" [style.color]="tone(step.state)">{{ step.state }}@if (step.state === 'failed') { (exit {{ step.exit ?? 0 }})}</span>
                      <span class="flex-1"></span>
                      <span class="fs-11 text-[var(--sy-text-muted)]">{{ stepDuration(step) }}</span>
                    </button>
                    @if (isOpen(run, step)) {
                      <pre class="m-0 mt-1 ml-4 max-h-64 overflow-auto rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] p-2 font-mono-ide fs-10.5 whitespace-pre-wrap break-words" [attr.data-testid]="'pipeline-step-tail-' + step.index">{{ tailOf(run, step) }}</pre>
                    }
                  </li>
                } @empty {
                  <li class="fs-11.5 text-[var(--sy-text-muted)]">{{ live(run) ? 'Waiting for the machine to read the pipeline…' : 'No steps ran.' }}</li>
                }
              </ol>
              @if (run.artifacts?.length) {
                <div class="mt-2" data-testid="pipeline-run-artifacts">
                  <div class="mb-1 fs-11 text-[var(--sy-text-muted)]">Artifacts</div>
                  <ul class="m-0 p-0 list-none flex flex-col gap-1" aria-label="Artifacts">
                    @for (a of run.artifacts; track a.name) {
                      <li class="flex items-center gap-2 px-2 fs-12 min-w-0" [attr.data-artifact]="a.name">
                        <a
                          class="font-medium text-[var(--sy-blue)] hover:underline truncate"
                          [href]="downloadUrl(a)"
                          [attr.download]="a.name"
                          [attr.data-testid]="'pipeline-artifact-' + a.name"
                          [title]="'Download ' + a.path"
                          >{{ a.name }}</a
                        >
                        <span class="fs-11 text-[var(--sy-text-muted)] shrink-0">{{ size(a.size) }}</span>
                        <span class="font-mono-ide fs-10.5 text-[var(--sy-text-muted)] truncate" [title]="a.digest">{{ short(a.digest) }}</span>
                        <span class="flex-1"></span>
                        <span class="fs-11 text-[var(--sy-text-muted)] shrink-0">{{ a.step }}</span>
                      </li>
                    }
                  </ul>
                </div>
              }
              @if (run.digest_text) {
                <details class="mt-2 fs-11.5" open>
                  <summary class="cursor-pointer text-[var(--sy-text-secondary)]">Digest (what the Orchestrator reads)</summary>
                  <pre class="m-0 mt-1 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] p-2 font-mono-ide fs-10.5 whitespace-pre-wrap break-words" data-testid="pipeline-run-digest">{{ run.digest_text }}</pre>
                </details>
              }
            </section>
          }
        </div>
      }
    </app-modal-dialog>
  `,
})
export class PipelineRunsDialogComponent implements OnInit {
  readonly project = input.required<Project>();
  /** One repo's runs (and running its pipeline); null for the whole project. */
  readonly repo = input<Repo | null>(null);
  readonly close = output<void>();

  readonly pipelines = inject(PipelineStore);
  readonly at = signal('');
  readonly busy = signal(false);
  readonly error = signal('');
  private readonly selectedId = signal('');
  /** Open steps ("runId:index") with their fetched tail and the step state it was read at. */
  private readonly tails = signal<Record<string, { text: string; state: PipelineStepState }>>({});
  private readonly open = signal<Record<string, boolean>>({});

  readonly runs = computed(() => this.pipelines.runsFor(this.project().id, this.repo()?.id));
  readonly selected = computed(() => {
    const runs = this.runs();
    return runs.find((r) => r.id === this.selectedId()) ?? runs[0];
  });

  constructor() {
    // An open step's tail is read again when its state changes (running → failed).
    effect(() => {
      const run = this.selected();
      if (!run) return;
      const open = this.open();
      const tails = this.tails();
      for (const step of run.steps ?? []) {
        const key = `${run.id}:${step.index}`;
        if (open[key] && tails[key]?.state !== step.state) void this.loadTail(run.id, step);
      }
    });
  }

  ngOnInit(): void {
    void this.pipelines.load(this.project().id, this.repo()?.id);
  }

  readonly at$ = pipelineAt;
  readonly live = pipelineRunLive;
  readonly failingStep = pipelineFailingStep;
  readonly short = shortDigest;
  readonly size = formatBytes;

  downloadUrl(a: PipelineArtifact): string {
    return artifactDownloadUrl(a);
  }

  tone(state: PipelineRunState | PipelineStepState): string {
    return STATE_TONE[state] ?? 'var(--sy-text-muted)';
  }

  duration(run: PipelineRun): string {
    return formatPipelineDuration(pipelineRunDuration(run));
  }

  stepDuration(step: PipelineStep): string {
    return formatPipelineDuration(step.duration_ms);
  }

  when(iso: string): string {
    const d = new Date(iso);
    return Number.isNaN(d.getTime()) ? '' : d.toLocaleString(undefined, { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit' });
  }

  select(id: string): void {
    this.selectedId.set(id);
  }

  isOpen(run: PipelineRun, step: PipelineStep): boolean {
    return !!this.open()[`${run.id}:${step.index}`];
  }

  tailOf(run: PipelineRun, step: PipelineStep): string {
    const t = this.tails()[`${run.id}:${step.index}`];
    if (!t) return 'Loading…';
    return t.text || (step.state === 'running' ? 'No output yet.' : 'No output.');
  }

  toggleStep(run: PipelineRun, step: PipelineStep): void {
    const key = `${run.id}:${step.index}`;
    this.open.update((m) => ({ ...m, [key]: !m[key] }));
  }

  private async loadTail(runId: string, step: PipelineStep): Promise<void> {
    const key = `${runId}:${step.index}`;
    // Mark the state first so the effect does not fetch twice while this one is in flight.
    this.tails.update((m) => ({ ...m, [key]: { text: m[key]?.text ?? '', state: step.state } }));
    try {
      const t = await this.pipelines.stepTail(runId, step.index);
      this.tails.update((m) => ({ ...m, [key]: { text: t.tail, state: step.state } }));
    } catch (err) {
      this.tails.update((m) => ({ ...m, [key]: { text: err instanceof Error ? err.message : 'Could not read the output.', state: step.state } }));
    }
  }

  async start(): Promise<void> {
    const r = this.repo();
    if (!r || this.busy()) return;
    const v = this.at().trim();
    const at = /^[0-9a-f]{7,64}$/i.test(v) ? { sha: v } : v ? { ref: v } : {};
    await this.act(async () => {
      const run = await this.pipelines.start(this.project().id, r.id, at);
      this.selectedId.set(run.id);
      this.at.set('');
    });
  }

  async cancel(run: PipelineRun): Promise<void> {
    await this.act(() => this.pipelines.cancel(run.id));
  }

  private async act(fn: () => Promise<void>): Promise<void> {
    this.busy.set(true);
    this.error.set('');
    try {
      await fn();
    } catch (err) {
      this.error.set(err instanceof Error ? err.message : 'Something went wrong');
    } finally {
      this.busy.set(false);
    }
  }
}
