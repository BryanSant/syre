import { ChangeDetectionStrategy, Component, DestroyRef, OnInit, computed, inject, signal } from '@angular/core';
import { CompactionRun, RetentionDays, StorageResponse } from '../core/models/syre.models';
import { ApiClientService } from '../core/services/api-client.service';
import { TooltipDirective } from '../shared/tooltip.directive';
import { formatBytes } from '../shared/machines/machine-specs';
import { BlobCollection, RegistryCounts } from '../features/registry/registry.models';


/** Bar colors of the breakdown kinds (others fall back to grey). */
const KIND_COLORS: Record<string, string> = {
  conversations: '#7aa2f7',
  session_detail: '#bb9af7',
  task_events: '#e0af68',
  fleet_timeline: '#9ece6a',
  usage: '#7dcfff',
  machine_history: '#f7768e',
  pipeline_runs: '#73daca',
  deploys: '#ff9e64',
  incidents: '#db4b4b',
  registry: '#2ac3de',
  other: '#6b6f7a',
};

/** What each breakdown kind holds (the line's tooltip). */
export const KIND_HINTS: Record<string, string> = {
  conversations:
    'Agent chat conversations (your prompts, the agent’s replies, questions and errors) plus orchestrator transcripts. Compaction keeps these.',
  session_detail:
    'Tool calls with their output, reasoning, plans and other streamed events of agent chats. Compaction drops these from finished work after the detail period.',
  task_events: 'Events of tasks: tool calls and file edits (dropped by compaction), milestones and outcomes (kept).',
  fleet_timeline: 'The fleet timeline and the audit log.',
  usage: 'Token usage per call, and daily totals.',
  machine_history: 'Machine vitals samples and their roll-ups.',
  pipeline_runs: 'Pipeline runs, their steps and output tails, and their artifact records (the artifacts themselves are in the blob store).',
  deploys: 'Environments with their targets and sealed secret sets, releases, and deploys with their outcome on each machine.',
  incidents: 'Incidents of deployed services: their failing checks, the machines that reported them, their timelines and the fixes that landed for them.',
  registry: 'The OCI registry’s repositories, tags, manifests and uploads in progress (the images’ layers are in the blob store).',
  other: 'Everything else: tasks, chats, settings, machines, indexes and free pages.',
};

const STEP_LABELS: Record<string, string> = {
  tasks: 'Tasks',
  chats: 'Chats',
  fleet: 'Fleet timeline',
  usage: 'Usage',
  pipeline: 'Pipeline runs and artifacts',
  deploys: 'Releases and deploys',
  incidents: 'Incidents',
  registry: 'Registry images',
  blobs: 'Unused blobs',
  vacuum: 'Reclaiming space',
};

interface PeriodField {
  key: keyof RetentionDays;
  label: string;
  /** What the number counts (days unless said). */
  unit?: string;
}

/**
 * Settings → Storage (SYR-CSCWP): the database file size, what each kind of history
 * uses, the blob store's size (pipeline artifacts), the retention policy in plain words
 * and as editable periods, and Compact now (a full pass in the background, with
 * progress).
 */
@Component({
  selector: 'sy-storage-settings',
  imports: [TooltipDirective],
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <section class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-3 fs-12" data-testid="settings-storage" aria-labelledby="sy-storage-title">
      <div class="flex items-baseline justify-between gap-2">
        <div id="sy-storage-title" class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">Storage</div>
        @if (data(); as d) {
          <span class="fs-10.5 text-[var(--sy-text-muted)]" [title]="d.stats.path">{{ d.stats.method === 'dbstat' ? 'Measured' : 'Estimated' }} {{ measuredAgo() }}</span>
        }
      </div>

      @if (data(); as d) {
        <div class="flex flex-wrap items-baseline gap-x-5 gap-y-1" data-testid="storage-size">
          <div>
            <span class="fs-18 font-semibold text-[var(--sy-text)]" data-testid="storage-total">{{ fmt(d.stats.file_bytes + d.stats.wal_bytes) }}</span>
            <span class="ml-1 text-[var(--sy-text-muted)]">database</span>
          </div>
          <span class="text-[var(--sy-text-secondary)]">file {{ fmt(d.stats.file_bytes) }} · WAL {{ fmt(d.stats.wal_bytes) }} · free inside {{ fmt(d.stats.free_bytes) }}</span>
          @if (d.blobs?.available) {
            <div data-testid="storage-blobs" [title]="d.blobs.dir ?? ''">
              <span class="fs-14 font-semibold text-[var(--sy-text)]">{{ fmt(d.blobs.bytes) }}</span>
              <span class="ml-1 text-[var(--sy-text-muted)]">blob store · {{ d.blobs.blobs }} {{ d.blobs.blobs === 1 ? 'blob' : 'blobs' }} (pipeline artifacts, images), each at most {{ fmt(d.blobs.max_blob_bytes) }}</span>
            </div>
          }
          @if (d.registry; as r) {
            <div data-testid="storage-registry">
              <span class="fs-14 font-semibold text-[var(--sy-text)]">{{ fmt(r.bytes) }}</span>
              <span class="ml-1 text-[var(--sy-text-muted)]">registry · {{ registryText(r) }}</span>
            </div>
          }
        </div>
        @if (d.blobs?.available) {
          <p class="m-0 fs-11.5 text-[var(--sy-text-muted)]" data-testid="storage-blob-gc">{{ gcText(d.blob_gc) }}</p>
        }

        <div class="flex h-2.5 w-full overflow-hidden rounded-full bg-[var(--sy-surface-2)]" role="img" [attr.aria-label]="barLabel()">
          @for (k of bar(); track k.kind) {
            <span class="h-full" [style.width.%]="k.pct" [style.background]="k.color"></span>
          }
        </div>
        <ul class="grid grid-cols-1 sm:grid-cols-2 gap-x-6 gap-y-1 m-0 p-0 list-none" data-testid="storage-breakdown">
          @for (k of d.stats.breakdown; track k.kind) {
            <li class="flex items-center gap-2" [attr.data-kind]="k.kind" [syTooltip]="hint(k.kind)">
              <span class="inline-block h-2 w-2 shrink-0 rounded-full" [style.background]="color(k.kind)"></span>
              <span class="flex-1 text-[var(--sy-text)]">{{ k.label }}</span>
              <span class="font-mono-ide fs-11 text-[var(--sy-text)]">{{ fmt(k.bytes) }}</span>
            </li>
          }
        </ul>

        <div class="pt-1" data-testid="storage-retention-text">
          <div class="mb-1 fs-11 text-[var(--sy-text-muted)]">What is kept</div>
          <ul class="m-0 space-y-1 pl-4 list-disc marker:text-[#5b5e66]">
            @for (line of d.retention_text; track $index) {
              <li class="fs-12 leading-relaxed text-[var(--sy-text)]">{{ line }}</li>
            }
          </ul>
          <p class="m-0 mt-1 fs-11 text-[var(--sy-text-muted)]">Deleting a chat, task, project or machine deletes its history.</p>
        </div>

        <details class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)]" data-testid="storage-retention-edit">
          <summary class="cursor-pointer list-none px-3 py-2 fs-12 text-[var(--sy-text-secondary)] hover:text-[var(--sy-text)]">Change retention periods</summary>
          <div class="px-3 pb-3 space-y-2">
            @for (f of fields; track f.key) {
              <label class="flex items-center gap-2">
                <span class="flex-1 text-[var(--sy-text)]">{{ f.label }}</span>
                <input
                  type="number"
                  class="sy-field sy-field-sm w-20 font-mono-ide"
                  [attr.data-testid]="'retention-' + f.key"
                  [min]="d.bounds[f.key].Min"
                  [max]="d.bounds[f.key].Max"
                  [value]="draft()[f.key]"
                  (input)="setDraft(f.key, $any($event.target).value)"
                />
                <span class="w-24 fs-10.5 text-[var(--sy-text-muted)]">{{ f.unit ?? 'days' }} ({{ d.bounds[f.key].Min }}–{{ d.bounds[f.key].Max }})</span>
              </label>
            }
            <div class="flex items-center gap-2 pt-1">
              <button type="button" class="sy-btn sy-btn-sm sy-btn-primary" data-testid="retention-save" [disabled]="saving()" (click)="saveRetention()">Save retention</button>
              <button type="button" class="sy-btn sy-btn-sm" (click)="resetDraft(d.defaults)">Defaults</button>
              @if (savedNote()) {
                <span class="fs-11 text-[#9ece6a]" role="status">{{ savedNote() }}</span>
              }
            </div>
          </div>
        </details>
      } @else if (!error()) {
        <p class="m-0 text-[var(--sy-text-muted)]">Measuring…</p>
      }

      <div class="flex flex-wrap items-center gap-2 pt-1">
        <button type="button" class="sy-btn sy-btn-sm" data-testid="compact-now" [disabled]="running()" (click)="compactNow()">
          {{ running() ? 'Compacting…' : 'Compact now' }}
        </button>
        <span class="fs-11 text-[var(--sy-text-secondary)]" aria-live="polite" data-testid="compact-status">{{ runText() }}</span>
      </div>
      @if (error()) {
        <p class="m-0 fs-11.5 text-[var(--sy-red)]" role="alert">{{ error() }}</p>
      }
    </section>
  `,
})
export class StorageSettingsComponent implements OnInit {
  private readonly api = inject(ApiClientService);
  private readonly destroyRef = inject(DestroyRef);

  readonly data = signal<StorageResponse | null>(null);
  readonly run = signal<CompactionRun | null>(null);
  readonly draft = signal<RetentionDays>({
    detail_days: 30,
    fleet_days: 90,
    fleet_summary_days: 365,
    usage_days: 30,
    usage_daily_days: 365,
    metrics_days: 2,
    metrics_hourly_days: 30,
    artifact_runs: 10,
    pipeline_days: 90,
  });
  readonly error = signal('');
  readonly saving = signal(false);
  readonly savedNote = signal('');
  private poll: ReturnType<typeof setTimeout> | null = null;

  readonly fields: PeriodField[] = [
    { key: 'detail_days', label: 'Finished work keeps every detail for' },
    { key: 'fleet_days', label: 'Fleet timeline kept in full for' },
    { key: 'fleet_summary_days', label: 'Actions and failures kept for' },
    { key: 'usage_days', label: 'Per-call token usage kept for' },
    { key: 'usage_daily_days', label: 'Daily usage totals kept for' },
    { key: 'metrics_days', label: 'Load per minute kept for' },
    { key: 'metrics_hourly_days', label: 'Hourly load history kept for' },
    { key: 'artifact_runs', label: 'Each repo keeps the artifacts of its last', unit: 'passed runs' },
    { key: 'pipeline_days', label: 'Other pipeline runs kept for' },
  ];

  readonly running = computed(() => !!this.run()?.running);

  readonly bar = computed(() => {
    const d = this.data();
    if (!d) return [];
    const total = d.stats.breakdown.reduce((a, k) => a + k.bytes, 0) || 1;
    return d.stats.breakdown.filter((k) => k.bytes > 0).map((k) => ({ kind: k.kind, pct: (100 * k.bytes) / total, color: this.color(k.kind) }));
  });

  readonly barLabel = computed(() =>
    (this.data()?.stats.breakdown ?? []).map((k) => `${k.label} ${formatBytes(k.bytes)}`).join(', '),
  );

  readonly measuredAgo = computed(() => {
    const at = this.data()?.stats.measured_at;
    if (!at) return '';
    const s = Math.max(0, Math.round((Date.now() - new Date(at).getTime()) / 1000));
    return s < 60 ? 'just now' : `${Math.round(s / 60)} min ago`;
  });

  /** The registry's size in words. */
  registryText(r: RegistryCounts): string {
    const n = (v: number, one: string, many: string) => `${v} ${v === 1 ? one : many}`;
    return `${n(r.repositories, 'repository', 'repositories')}, ${n(r.tags, 'tag', 'tags')}, ${n(r.manifests, 'manifest', 'manifests')}`;
  }

  /** The blob collector's last run in words. */
  gcText(c: BlobCollection | undefined): string {
    if (!c) return 'Unused blobs are collected after each compaction pass; none has run since the hub started.';
    const when = new Date(c.at).toLocaleString();
    if (c.error) return `Blob collection ${when} deleted nothing: ${c.error}`;
    return `Blob collection ${when}: ${c.marked} in use, ${c.swept} unused ${c.swept === 1 ? 'blob' : 'blobs'} deleted (${formatBytes(c.freed_bytes)}).`;
  }

  readonly runText = computed(() => {
    const r = this.run();
    if (!r || !r.started_at) return 'Compaction runs in the background every hour.';
    if (r.running) {
      const step = STEP_LABELS[r.step ?? ''] ?? (r.step || 'Starting');
      return `${step}: ${r.rows ?? 0} rows compacted so far${r.freed_bytes ? `, ${formatBytes(r.freed_bytes)} returned to disk` : ''}…`;
    }
    if (r.error) return `Last pass failed: ${r.error}`;
    const when = r.finished_at ? new Date(r.finished_at).toLocaleString() : '';
    const secs = ((r.duration_ms ?? 0) / 1000).toFixed(1);
    const blobs = r.freed_blob_bytes ? `, ${formatBytes(r.freed_blob_bytes)} of unused blobs deleted` : '';
    return `Last pass (${r.trigger === 'manual' ? 'Compact now' : 'scheduled'}) ${when}: ${r.rows ?? 0} rows compacted, ${formatBytes(r.freed_bytes ?? 0)} returned to disk${blobs} in ${secs}s.`;
  });

  constructor() {
    this.destroyRef.onDestroy(() => this.stopPolling());
  }

  async ngOnInit(): Promise<void> {
    await this.load(false);
    if (this.running()) this.schedulePoll();
  }

  fmt(n: number): string {
    return formatBytes(n);
  }

  color(kind: string): string {
    return KIND_COLORS[kind] ?? '#6b6f7a';
  }

  hint(kind: string): string {
    return KIND_HINTS[kind] ?? '';
  }

  setDraft(key: keyof RetentionDays, value: string): void {
    this.draft.update((d) => ({ ...d, [key]: Number(value) }));
  }

  resetDraft(defaults: RetentionDays): void {
    this.draft.set({ ...defaults });
  }

  async saveRetention(): Promise<void> {
    this.saving.set(true);
    this.error.set('');
    this.savedNote.set('');
    try {
      const res = await this.api.setRetention(this.draft());
      this.apply(res);
      this.savedNote.set('Saved');
    } catch (e) {
      this.error.set(e instanceof Error ? e.message : 'Could not save retention');
    } finally {
      this.saving.set(false);
    }
  }

  async compactNow(): Promise<void> {
    this.error.set('');
    try {
      const res = await this.api.compactNow();
      this.run.set(res.compaction);
    } catch (e) {
      this.error.set(e instanceof Error ? e.message : 'Could not start compaction');
    }
    this.schedulePoll();
  }

  private async load(fresh: boolean): Promise<void> {
    try {
      this.apply(await this.api.getStorage(fresh));
    } catch (e) {
      this.error.set(e instanceof Error ? e.message : 'Could not load storage');
    }
  }

  private apply(res: StorageResponse): void {
    this.data.set(res);
    this.run.set(res.compaction);
    this.draft.set({ ...res.retention });
  }

  private schedulePoll(): void {
    this.stopPolling();
    this.poll = setTimeout(async () => {
      try {
        const res = await this.api.getCompaction();
        this.run.set(res.compaction);
        if (res.compaction.running) {
          this.schedulePoll();
        } else {
          await this.load(true);
        }
      } catch {
        this.schedulePoll();
      }
    }, 1000);
  }

  private stopPolling(): void {
    if (this.poll) clearTimeout(this.poll);
    this.poll = null;
  }
}
