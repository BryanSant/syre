import { For, Match, Show, Switch, createMemo, createSignal, onSettled } from 'solid-js';
import { useApp } from '../core/app-context';
import type { BlobStoreStats, CompactionRun, RetentionDays, StorageResponse } from '../core/models/syre.models';
import { Tooltip } from '../shared/Tooltip';
import { formatBytes } from '../shared/machines/machine-specs';
import type { BlobCollection, RegistryCounts } from '../features/registry/registry.models';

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
  runbooks: '#c0caf5',
  maintenance: '#b4f9f8',
  alerts: '#ff007c',
  other: '#6b6f7a',
};

/** What each breakdown kind holds (the line's tooltip). */
export const KIND_HINTS: Record<string, string> = {
  conversations:
    'Agent chat conversations (your prompts, the agent’s replies, questions and errors) plus orchestrator transcripts. Compaction keeps these.',
  session_detail:
    'Tool calls with their output, reasoning, plans and other streamed events of agent chats. Compaction drops these from finished work after the detail period.',
  task_events:
    'Events of tasks: tool calls and file edits (dropped by compaction), milestones and outcomes (kept).',
  fleet_timeline: 'The fleet timeline and the audit log.',
  usage: 'Token usage per call, and daily totals.',
  machine_history: 'Machine vitals samples and their roll-ups.',
  pipeline_runs:
    'Pipeline runs, their steps and output tails, and their artifact records (the artifacts themselves are in the blob store).',
  deploys:
    'Environments with their targets and sealed secret sets, releases, and deploys with their outcome on each machine.',
  incidents:
    'Incidents of deployed services: their failing checks, the machines that reported them, their timelines and the fixes that landed for them.',
  registry:
    'The OCI registry’s repositories, tags, manifests and uploads in progress (the images’ layers are in the blob store).',
  runbooks:
    'Runbook revisions (each repo’s host.toml and scripts at a reviewed commit), their proofs on disposable guests, and their applications to environments with every step’s outcome.',
  maintenance: 'Maintenance schedules and their recent results (each schedule keeps its newest 100).',
  alerts: 'Alert sources (their sealed credentials) and the alerts each has firing now.',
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

/** The registry's size in words. */
export function registryText(r: RegistryCounts): string {
  const n = (v: number, one: string, many: string) => `${v} ${v === 1 ? one : many}`;
  return `${n(r.repositories, 'repository', 'repositories')}, ${n(r.tags, 'tag', 'tags')}, ${n(r.manifests, 'manifest', 'manifests')}`;
}

/** Where the blob store keeps blobs, in words ("On disk at …", "In S3: s3://bucket/prefix/"). */
export function blobBackendText(b: Pick<BlobStoreStats, 'backend' | 'location' | 'dir'>): string {
  const where = b.location || b.dir || '';
  switch (b.backend ?? 'disk') {
    case 'disk':
      return `Blobs on the hub's disk${where ? ` at ${where}` : ''}`;
    case 's3':
      return `Blobs in an S3 bucket${where ? `: ${where}` : ''}`;
    case 'gcs':
      return `Blobs in a Google Cloud Storage bucket${where ? `: ${where}` : ''}`;
  }
}

/** The blob collector's last run in words. */
export function gcText(c: BlobCollection | undefined): string {
  if (!c) return 'Unused blobs are collected after each compaction pass; none has run since the hub started.';
  const when = new Date(c.at).toLocaleString();
  if (c.error) return `Blob collection ${when} deleted nothing: ${c.error}`;
  return `Blob collection ${when}: ${c.marked} in use, ${c.swept} unused ${c.swept === 1 ? 'blob' : 'blobs'} deleted (${formatBytes(c.freed_bytes)}).`;
}

interface PeriodField {
  key: keyof RetentionDays;
  label: string;
  /** What the number counts (days unless said). */
  unit?: string;
}

const PERIOD_FIELDS: readonly PeriodField[] = [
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

function kindColor(kind: string): string {
  return KIND_COLORS[kind] ?? '#6b6f7a';
}

function kindHint(kind: string): string {
  return KIND_HINTS[kind] ?? '';
}

/**
 * Settings → Storage (SYR-CSCWP): the database file size, what each kind of history
 * uses, the blob store's size (pipeline artifacts), the retention policy in plain words
 * and as editable periods, and Compact now (a full pass in the background, with
 * progress).
 */
export function StorageSettings() {
  const app = useApp();

  const [data, setData] = createSignal<StorageResponse | null>(null);
  const [run, setRun] = createSignal<CompactionRun | null>(null);
  const [draft, setDraft] = createSignal<RetentionDays>({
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
  const [error, setError] = createSignal('');
  const [saving, setSaving] = createSignal(false);
  const [savedNote, setSavedNote] = createSignal('');

  let poll: ReturnType<typeof setTimeout> | null = null;
  let disposed = false;

  const running = createMemo(() => !!run()?.running);

  const bar = createMemo(() => {
    const d = data();
    if (!d) return [];
    const total = d.stats.breakdown.reduce((a, k) => a + k.bytes, 0) || 1;
    return d.stats.breakdown
      .filter((k) => k.bytes > 0)
      .map((k) => ({ kind: k.kind, pct: (100 * k.bytes) / total, color: kindColor(k.kind) }));
  });

  const barLabel = createMemo(() =>
    (data()?.stats.breakdown ?? []).map((k) => `${k.label} ${formatBytes(k.bytes)}`).join(', '),
  );

  const measuredAgo = createMemo(() => {
    const at = data()?.stats.measured_at;
    if (!at) return '';
    const s = Math.max(0, Math.round((Date.now() - new Date(at).getTime()) / 1000));
    return s < 60 ? 'just now' : `${Math.round(s / 60)} min ago`;
  });

  const runText = createMemo(() => {
    const r = run();
    if (!r || !r.started_at) return 'Compaction runs in the background every hour.';
    if (r.running) {
      const step = STEP_LABELS[r.step ?? ''] ?? (r.step || 'Starting');
      return `${step}: ${r.rows ?? 0} rows compacted so far${r.freed_bytes ? `, ${formatBytes(r.freed_bytes)} returned to disk` : ''}…`;
    }
    if (r.error) return `Last pass failed: ${r.error}`;
    const when = r.finished_at ? new Date(r.finished_at).toLocaleString() : '';
    const secs = ((r.duration_ms ?? 0) / 1000).toFixed(1);
    const blobs = r.freed_blob_bytes
      ? `, ${formatBytes(r.freed_blob_bytes)} of unused blobs deleted`
      : '';
    return `Last pass (${r.trigger === 'manual' ? 'Compact now' : 'scheduled'}) ${when}: ${r.rows ?? 0} rows compacted, ${formatBytes(r.freed_bytes ?? 0)} returned to disk${blobs} in ${secs}s.`;
  });

  function stopPolling(): void {
    if (poll) clearTimeout(poll);
    poll = null;
  }

  function apply(res: StorageResponse): void {
    setData(res);
    setRun(res.compaction);
    setDraft({ ...res.retention });
  }

  async function load(fresh: boolean): Promise<void> {
    try {
      const res = await app.api.getStorage(fresh);
      if (!disposed) apply(res);
    } catch (e) {
      if (!disposed) setError(e instanceof Error ? e.message : 'Could not load storage');
    }
  }

  function schedulePoll(): void {
    stopPolling();
    if (disposed) return;
    poll = setTimeout(async () => {
      if (disposed) return;
      try {
        const res = await app.api.getCompaction();
        if (disposed) return;
        setRun(res.compaction);
        if (res.compaction.running) {
          schedulePoll();
        } else {
          await load(true);
        }
      } catch {
        if (!disposed) schedulePoll();
      }
    }, 1000);
  }

  onSettled(() => {
    disposed = false;
    void load(false).then(() => {
      if (!disposed && running()) schedulePoll();
    });
    return () => {
      disposed = true;
      stopPolling();
    };
  });

  function updateDraft(key: keyof RetentionDays, value: string): void {
    setDraft((d) => ({ ...d, [key]: Number(value) }));
  }

  function resetDraft(defaults: RetentionDays): void {
    setDraft({ ...defaults });
  }

  async function saveRetention(): Promise<void> {
    setSaving(true);
    setError('');
    setSavedNote('');
    try {
      const res = await app.api.setRetention(draft());
      apply(res);
      setSavedNote('Saved');
    } catch (e) {
      setError(e instanceof Error ? e.message : 'Could not save retention');
    } finally {
      setSaving(false);
    }
  }

  async function compactNow(): Promise<void> {
    setError('');
    try {
      const res = await app.api.compactNow();
      setRun(res.compaction);
    } catch (e) {
      setError(e instanceof Error ? e.message : 'Could not start compaction');
    }
    schedulePoll();
  }

  return (
    <section
      class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-3 fs-12"
      data-testid="settings-storage"
      aria-labelledby="sy-storage-title"
    >
      <div class="flex items-baseline justify-between gap-2">
        <div
          id="sy-storage-title"
          class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]"
        >
          Storage
        </div>
        <Show when={data()}>
          {(d) => (
            <span class="fs-10.5 text-[var(--sy-text-muted)]" title={d().stats.path}>
              {d().stats.method === 'dbstat' ? 'Measured' : 'Estimated'} {measuredAgo()}
            </span>
          )}
        </Show>
      </div>

      <Switch>
        <Match when={data()}>
          {(d) => (
            <>
              <div class="flex flex-wrap items-baseline gap-x-5 gap-y-1" data-testid="storage-size">
                <div>
                  <span
                    class="fs-18 font-semibold text-[var(--sy-text)]"
                    data-testid="storage-total"
                  >
                    {formatBytes(d().stats.file_bytes + d().stats.wal_bytes)}
                  </span>
                  <span class="ml-1 text-[var(--sy-text-muted)]">database</span>
                </div>
                <span class="text-[var(--sy-text-secondary)]">
                  file {formatBytes(d().stats.file_bytes)} · WAL {formatBytes(d().stats.wal_bytes)}{' '}
                  · free inside {formatBytes(d().stats.free_bytes)}
                </span>
                <Show when={d().blobs?.available ? d().blobs : null}>
                  {(blobs) => (
                    <div data-testid="storage-blobs" title={blobs().location || blobs().dir || ''}>
                      <span class="fs-14 font-semibold text-[var(--sy-text)]">
                        {formatBytes(blobs().bytes)}
                      </span>
                      <span class="ml-1 text-[var(--sy-text-muted)]">
                        blob store · {blobs().blobs} {blobs().blobs === 1 ? 'blob' : 'blobs'}{' '}
                        (pipeline artifacts, images), each at most {formatBytes(blobs().max_blob_bytes)}
                      </span>
                    </div>
                  )}
                </Show>
                <Show when={d().registry}>
                  {(r) => (
                    <div data-testid="storage-registry">
                      <span class="fs-14 font-semibold text-[var(--sy-text)]">{formatBytes(r().bytes)}</span>
                      <span class="ml-1 text-[var(--sy-text-muted)]">registry · {registryText(r())}</span>
                    </div>
                  )}
                </Show>
              </div>
              <Show when={d().blobs?.available ? d().blobs : null}>
                {(blobs) => (
                  <p class="m-0 fs-11.5 text-[var(--sy-text-secondary)] break-all" data-testid="storage-blob-backend">
                    {blobBackendText(blobs())}
                    <span class="text-[var(--sy-text-muted)]"> (set in hub.toml [blobs])</span>
                    <Show when={blobs().error}>
                      {(e) => (
                        <span class="block text-[var(--sy-red)]" role="alert">
                          {e()}
                        </span>
                      )}
                    </Show>
                  </p>
                )}
              </Show>
              <Show when={d().blobs?.available}>
                <p class="m-0 fs-11.5 text-[var(--sy-text-muted)]" data-testid="storage-blob-gc">
                  {gcText(d().blob_gc)}
                </p>
              </Show>

              <div
                class="flex h-2.5 w-full overflow-hidden rounded-full bg-[var(--sy-surface-2)]"
                role="img"
                aria-label={barLabel()}
              >
                <For each={bar()}>
                  {(k) => (
                    <span class="h-full" style={{ width: `${k.pct}%`, background: k.color }} />
                  )}
                </For>
              </div>

              <ul
                class="grid grid-cols-1 sm:grid-cols-2 gap-x-6 gap-y-1 m-0 p-0 list-none"
                data-testid="storage-breakdown"
              >
                <For each={d().stats.breakdown} keyed={(k) => k.kind}>
                  {(k) => {
                    const tip = createMemo(() => kindHint(k().kind));
                    const tipId = () => (tip() ? `sy-storage-hint-${k().kind}` : undefined);
                    return (
                      <li
                        class="flex items-center gap-2"
                        data-kind={k().kind}
                        aria-describedby={tipId()}
                      >
                        <Tooltip text={tip()} triggerClass="flex flex-1 items-center gap-2 min-w-0">
                          <span
                            class="inline-block h-2 w-2 shrink-0 rounded-full"
                            style={{ background: kindColor(k().kind) }}
                          />
                          <span class="flex-1 text-[var(--sy-text)]">{k().label}</span>
                          <span class="font-mono-ide fs-11 text-[var(--sy-text)]">
                            {formatBytes(k().bytes)}
                          </span>
                        </Tooltip>
                        <Show when={tip()}>
                          <span id={tipId()} class="sy-sr-only">
                            {tip()}
                          </span>
                        </Show>
                      </li>
                    );
                  }}
                </For>
              </ul>

              <div class="pt-1" data-testid="storage-retention-text">
                <div class="mb-1 fs-11 text-[var(--sy-text-muted)]">What is kept</div>
                <ul class="m-0 space-y-1 pl-4 list-disc marker:text-[#5b5e66]">
                  <For each={d().retention_text}>
                    {(line) => <li class="fs-12 leading-relaxed text-[var(--sy-text)]">{line}</li>}
                  </For>
                </ul>
                <p class="m-0 mt-1 fs-11 text-[var(--sy-text-muted)]">
                  Deleting a chat, task, project or machine deletes its history.
                </p>
              </div>

              <details
                class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)]"
                data-testid="storage-retention-edit"
              >
                <summary class="cursor-pointer list-none px-3 py-2 fs-12 text-[var(--sy-text-secondary)] hover:text-[var(--sy-text)]">
                  Change retention periods
                </summary>
                <div class="px-3 pb-3 space-y-2">
                  <For each={PERIOD_FIELDS}>
                    {(f) => (
                      <label class="flex items-center gap-2">
                        <span class="flex-1 text-[var(--sy-text)]">{f.label}</span>
                        <input
                          type="number"
                          class="sy-field sy-field-sm w-20 font-mono-ide"
                          data-testid={`retention-${f.key}`}
                          min={d().bounds[f.key].Min}
                          max={d().bounds[f.key].Max}
                          value={draft()[f.key]}
                          onInput={(e) => updateDraft(f.key, e.currentTarget.value)}
                        />
                        <span class="w-24 fs-10.5 text-[var(--sy-text-muted)]">
                          {f.unit ?? 'days'} ({d().bounds[f.key].Min}–{d().bounds[f.key].Max})
                        </span>
                      </label>
                    )}
                  </For>
                  <div class="flex items-center gap-2 pt-1">
                    <button
                      type="button"
                      class="sy-btn sy-btn-sm sy-btn-primary"
                      data-testid="retention-save"
                      disabled={saving()}
                      onClick={() => void saveRetention()}
                    >
                      Save retention
                    </button>
                    <button
                      type="button"
                      class="sy-btn sy-btn-sm"
                      onClick={() => resetDraft(d().defaults)}
                    >
                      Defaults
                    </button>
                    <Show when={savedNote()}>
                      {(msg) => (
                        <span class="fs-11 text-[#9ece6a]" role="status">
                          {msg()}
                        </span>
                      )}
                    </Show>
                  </div>
                </div>
              </details>
            </>
          )}
        </Match>
        <Match when={!error()}>
          <p class="m-0 text-[var(--sy-text-muted)]">Measuring…</p>
        </Match>
      </Switch>

      <div class="flex flex-wrap items-center gap-2 pt-1">
        <button
          type="button"
          class="sy-btn sy-btn-sm"
          data-testid="compact-now"
          disabled={running()}
          onClick={() => void compactNow()}
        >
          {running() ? 'Compacting…' : 'Compact now'}
        </button>
        <span
          class="fs-11 text-[var(--sy-text-secondary)]"
          aria-live="polite"
          data-testid="compact-status"
        >
          {runText()}
        </span>
      </div>

      <Show when={error()}>
        {(err) => (
          <p class="m-0 fs-11.5 text-[var(--sy-red)]" role="alert">
            {err()}
          </p>
        )}
      </Show>
    </section>
  );
}

export default StorageSettings;
