import { For, Match, Show, Switch, createEffect, createMemo, createSignal } from 'solid-js';
import { useApp } from '../core/app-context';
import { displayId } from '../core/models/issue-label';
import type {
  MachineLoad,
  MetricSeries,
  ProcessLoad,
  SessionLoad,
  Worker,
} from '../core/models/syre.models';

/** History ranges (GET /api/metrics). */
export const METRIC_RANGES = ['1h', '12h', '24h', '3d', '1w'] as const;
export type MetricRange = (typeof METRIC_RANGES)[number];

/** One point of a two-series chart: agent and other at time t. */
export interface ResourcePoint {
  t: number;
  agent: number;
  other: number;
}

/** Chart geometry (viewBox units). */
const W = 600;
const H = 132;
const PAD = { left: 40, right: 56, top: 8, bottom: 20 };

/** Joins the agent and other series by time (a missing side reads 0). */
export function joinSeries(
  series: MetricSeries[],
  workerId: string,
  field: 'cpu_avg' | 'rss_avg_mb',
): ResourcePoint[] {
  const byT = new Map<number, ResourcePoint>();
  for (const s of series) {
    const side =
      s.subject === `agent:${workerId}`
        ? 'agent'
        : s.subject === `other:${workerId}`
          ? 'other'
          : null;
    if (!side) continue;
    for (const p of s.points) {
      const t = new Date(p.t).getTime();
      const pt = byT.get(t) ?? { t, agent: 0, other: 0 };
      pt[side] = p[field];
      byT.set(t, pt);
    }
  }
  return [...byT.values()].sort((a, b) => a.t - b.t);
}

/** A "nice" axis maximum at or above v (1, 2, 2.5, 5 × 10^n). */
export function niceMax(v: number): number {
  if (v <= 0) return 1;
  const e = Math.pow(10, Math.floor(Math.log10(v)));
  for (const m of [1, 2, 2.5, 5, 10]) {
    if (m * e >= v) return m * e;
  }
  return 10 * e;
}

export function formatMB(mb: number): string {
  return mb >= 1024 ? `${(mb / 1024).toFixed(mb >= 10240 ? 0 : 1)} GB` : `${Math.round(mb)} MB`;
}

export function formatIdle(s: number | undefined, source?: string): string {
  if (s === undefined || s === null) return 'No one signed in at this machine';
  if (s < 60) return source === 'logind' ? 'In use (desktop not idle)' : 'In use right now';
  if (s < 3600) return `Idle ${Math.round(s / 60)} min`;
  if (s < 86400) return `Idle ${Math.round(s / 3600)} h`;
  return `Idle ${Math.round(s / 86400)} days`;
}

function formatCpuNum(v: number): string {
  return Number(v.toFixed(1)).toString();
}

interface Chart {
  title: string;
  unit: (v: number) => string;
  points: ResourcePoint[];
  max: number;
}

export interface MachineResourcesProps {
  worker: Worker;
  class?: string;
}

/**
 * Machine details → Resources (SYR-V2GGM): what is using the machine now, agent work
 * versus everything else, per session, the busiest other processes (which the user can
 * stop), and the history of agent and other load (CPU and memory, one chart each:
 * never two scales on one axis).
 */
export function MachineResources(props: MachineResourcesProps) {
  const app = useApp();

  const [range, setRange] = createSignal<MetricRange>('12h');
  const [series, setSeries] = createSignal<MetricSeries[]>([]);
  const [historyError, setHistoryError] = createSignal('');
  const [hoverAt, setHoverAt] = createSignal<{ chart: number; i: number } | null>(null);
  const [confirmPid, setConfirmPid] = createSignal<number | null>(null);
  const [killing, setKilling] = createSignal(false);
  const [killNote, setKillNote] = createSignal('');
  const [killFailed, setKillFailed] = createSignal(false);

  const load = createMemo<MachineLoad | undefined>(() => props.worker.metrics?.load);
  const cores = createMemo(() => Math.max(1, props.worker.facts?.cpu_cores ?? 1));
  const sessions = createMemo(() =>
    [...(load()?.sessions ?? [])].sort((a, b) => b.cpu_percent - a.cpu_percent),
  );
  const topOther = createMemo(() => load()?.top_other ?? []);
  const idleText = createMemo(() =>
    formatIdle(load()?.user_idle_s, load()?.user_idle_source),
  );

  const splits = createMemo(() => {
    const l = load();
    if (!l) return [];
    const c = cores();
    const totalCPU = c * 100;
    const totalMem = Math.max(
      1,
      props.worker.metrics?.mem_total_mb ?? l.agent_rss_mb + l.other_rss_mb,
    );
    const pct = (v: number, total: number) => Math.min(100, (100 * v) / total);
    return [
      {
        label: `CPU (${c} cores)`,
        agentPct: pct(l.agent_cpu_percent, totalCPU),
        otherPct: pct(l.other_cpu_percent, totalCPU),
        agentText: `${(l.agent_cpu_percent / 100).toFixed(1)} cores`,
        otherText: `${(l.other_cpu_percent / 100).toFixed(1)} cores`,
        aria: `CPU: agents ${(l.agent_cpu_percent / 100).toFixed(1)} cores, other ${(l.other_cpu_percent / 100).toFixed(1)} of ${c}`,
      },
      {
        label: `Memory (${formatMB(totalMem)})`,
        agentPct: pct(l.agent_rss_mb, totalMem),
        otherPct: pct(l.other_rss_mb, totalMem),
        agentText: formatMB(l.agent_rss_mb),
        otherText: formatMB(l.other_rss_mb),
        aria: `Memory: agents ${formatMB(l.agent_rss_mb)}, other ${formatMB(l.other_rss_mb)} of ${formatMB(totalMem)}`,
      },
    ];
  });

  const charts = createMemo<Chart[]>(() => {
    const id = props.worker.id;
    const c = cores();
    const cpu = joinSeries(series(), id, 'cpu_avg').map((p) => ({
      t: p.t,
      agent: p.agent / c,
      other: p.other / c,
    }));
    const mem = joinSeries(series(), id, 'rss_avg_mb');
    return [
      {
        title: 'CPU (% of machine)',
        unit: (v) => `${Math.round(v)}%`,
        points: cpu,
        max: niceMax(Math.max(0, ...cpu.flatMap((p) => [p.agent, p.other]))),
      },
      {
        title: 'Memory',
        unit: (v) => formatMB(v),
        points: mem,
        max: niceMax(Math.max(0, ...mem.flatMap((p) => [p.agent, p.other]))),
      },
    ];
  });

  const tableRows = createMemo(() => {
    const [cpu, mem] = charts();
    const memByT = new Map(mem.points.map((p) => [p.t, p]));
    return cpu.points.map((p) => ({
      t: p.t,
      agentCpu: `${Math.round(p.agent)}%`,
      otherCpu: `${Math.round(p.other)}%`,
      agentMem: formatMB(memByT.get(p.t)?.agent ?? 0),
      otherMem: formatMB(memByT.get(p.t)?.other ?? 0),
    }));
  });

  let historySeq = 0;

  // The id through a memo: the worker is replaced on every heartbeat, and each rerun of the
  // effect would read the history again.
  const workerId = createMemo(() => props.worker.id);
  createEffect(
    () => [workerId(), range()] as const,
    ([id, r]) => {
      const seq = ++historySeq;
      void app.api
        .getMetrics([`agent:${id}`, `other:${id}`], r)
        .then((res) => {
          if (seq !== historySeq) return;
          setSeries(res.series ?? []);
          setHistoryError('');
        })
        .catch((err) => {
          if (seq !== historySeq) return;
          setHistoryError(err instanceof Error ? err.message : 'Could not load the history');
        });
    },
  );

  function cpuPct(raw: number): number {
    return raw / cores();
  }

  function cpuTitle(raw: number): string {
    return `${(raw / 100).toFixed(2)} of ${cores()} cores (${Math.round(raw)}% of 1 core)`;
  }

  function sessionLabel(s: SessionLoad): string {
    if (s.task_id) {
      const t = app.fleet.tasksById()[s.task_id];
      return t?.title || t?.issue_title || displayId(t?.sid) || s.task_id;
    }
    if (s.chat_id) return `Chat ${s.chat_id.slice(0, 8)}`;
    return `Observed ${s.external_id?.slice(0, 8) ?? ''}`;
  }

  function xCoord(c: Chart, i: number): number {
    const n = c.points.length;
    if (n <= 1) return PAD.left;
    const t0 = c.points[0].t;
    const span = c.points[n - 1].t - t0 || 1;
    return PAD.left + ((c.points[i].t - t0) / span) * (W - PAD.left - PAD.right);
  }

  function yCoord(c: Chart, v: number): number {
    return H - PAD.bottom - (v / c.max) * (H - PAD.top - PAD.bottom);
  }

  function linePath(c: Chart, side: 'agent' | 'other'): string {
    return c.points
      .map((p, i) => `${i ? 'L' : 'M'}${xCoord(c, i).toFixed(1)},${yCoord(c, p[side]).toFixed(1)}`)
      .join('');
  }

  function gridLines(c: Chart): { y: number; label: string }[] {
    return [0, 0.5, 1].map((f) => ({ y: yCoord(c, f * c.max), label: c.unit(f * c.max) }));
  }

  function timeLabel(t: number, short = false): string {
    const d = new Date(t);
    const long = range() === '3d' || range() === '1w';
    if (short) {
      return long
        ? d.toLocaleDateString(undefined, { weekday: 'short', hour: '2-digit' })
        : d.toLocaleTimeString(undefined, { hour: '2-digit', minute: '2-digit' });
    }
    return d.toLocaleString(undefined, { weekday: 'short', hour: '2-digit', minute: '2-digit' });
  }

  function xTicks(c: Chart): { x: number; label: string }[] {
    const n = c.points.length;
    if (!n) return [];
    const idx = n === 1 ? [0] : [0, Math.floor((n - 1) / 2), n - 1];
    return idx.map((i) => ({ x: xCoord(c, i), label: timeLabel(c.points[i].t, true) }));
  }

  function endLabels(c: Chart): { y: number; text: string }[] {
    const last = c.points[c.points.length - 1];
    if (!last) return [];
    let ya = yCoord(c, last.agent);
    let yo = yCoord(c, last.other);
    if (Math.abs(ya - yo) < 11) {
      // Keep the two labels apart: the higher value goes on top.
      const mid = (ya + yo) / 2;
      [ya, yo] = last.agent >= last.other ? [mid - 6, mid + 6] : [mid + 6, mid - 6];
    }
    return [
      { y: ya, text: 'Agents' },
      { y: yo, text: 'Other' },
    ];
  }

  function hover(chart: number, e: PointerEvent): void {
    const c = charts()[chart];
    const svg = e.currentTarget as SVGSVGElement;
    const rect = svg.getBoundingClientRect();
    if (!c.points.length || !rect.width) return;
    const vx = ((e.clientX - rect.left) / rect.width) * W;
    let best = 0;
    for (let i = 1; i < c.points.length; i++) {
      if (Math.abs(xCoord(c, i) - vx) < Math.abs(xCoord(c, best) - vx)) best = i;
    }
    setHoverAt({ chart, i: best });
  }

  function tooltipLeft(c: Chart, i: number): number {
    const xp = (xCoord(c, i) / W) * 100;
    return xp < 62 ? xp + 2 : xp - 26;
  }

  async function killProcess(p: ProcessLoad): Promise<void> {
    setKilling(true);
    try {
      const res = await app.api.killProcess(props.worker.id, p.pid, p.started_at);
      setKillFailed(!res.killed);
      setKillNote(
        res.killed
          ? `${p.name} (pid ${p.pid}) ${res.forced ? 'was killed: it ignored the request to stop' : 'stopped'}.`
          : res.error || 'Not stopped',
      );
    } catch (err) {
      setKillFailed(true);
      setKillNote(err instanceof Error ? err.message : 'Not stopped');
    } finally {
      setKilling(false);
      setConfirmPid(null);
    }
  }

  return (
    <section
      class={['rounded-lg bg-[var(--sy-surface-1)] p-3 space-y-3 fs-11.5', props.class]}
      style={{
        '--series-agent': '#338ced',
        '--series-other': '#e76624',
        '--grid': 'rgba(255, 255, 255, 0.07)',
        '--axis-text': '#8a8c94',
      }}
      data-testid="machine-resources"
      aria-labelledby="machine-resources-title"
    >
      <div class="flex items-center justify-between gap-2">
        <span
          id="machine-resources-title"
          class="fs-10.5 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]"
        >
          Resources
        </span>
        <span class="fs-10.5 text-[var(--sy-text-muted)]" data-testid="machine-idle">
          {idleText()}
        </span>
      </div>

      <Show
        when={load()}
        fallback={
          <p class="m-0 text-[var(--sy-text-muted)]">
            No load sample yet: the machine reports one with its next heartbeat.
          </p>
        }
      >
        {(l) => (
          <>
            <div class="grid grid-cols-2 gap-2" data-testid="machine-split">
              <For each={splits()} keyed={(m) => m.label}>
                {(m) => (
                  <div class="space-y-1">
                    <div class="text-[var(--sy-text-secondary)]">{m().label}</div>
                    <div
                      class="flex h-2 w-full gap-[2px] overflow-hidden rounded-full bg-[var(--sy-raised)]"
                      role="img"
                      aria-label={m().aria}
                    >
                      <div
                        class="h-full rounded-l-full"
                        style={{ width: `${m().agentPct}%`, background: 'var(--series-agent)' }}
                      />
                      <div
                        class="h-full rounded-r-full"
                        style={{ width: `${m().otherPct}%`, background: 'var(--series-other)' }}
                      />
                    </div>
                    <div class="flex justify-between fs-10.5 text-[var(--sy-text)]">
                      <span>
                        <span
                          class="inline-block h-2 w-2 rounded-full align-middle"
                          style={{ background: 'var(--series-agent)' }}
                        />{' '}
                        Agents {m().agentText}
                      </span>
                      <span>
                        Other {m().otherText}{' '}
                        <span
                          class="inline-block h-2 w-2 rounded-full align-middle"
                          style={{ background: 'var(--series-other)' }}
                        />
                      </span>
                    </div>
                  </div>
                )}
              </For>
            </div>

            <Show when={l().unreported}>
              <p class="m-0 fs-10.5 text-[var(--sy-text-muted)]">
                {l().unreported} processes of other users aren&apos;t counted (macOS reports them
                only to root).
              </p>
            </Show>

            <Show when={sessions().length > 0}>
              <table class="w-full text-left fs-11" data-testid="machine-sessions">
                <caption class="sr-only">Sessions on this machine</caption>
                <thead class="fs-10 uppercase tracking-wider text-[var(--sy-text-muted)]">
                  <tr>
                    <th class="py-1 font-medium">Session</th>
                    <th class="py-1 text-right font-medium">CPU</th>
                    <th class="py-1 text-right font-medium">Memory</th>
                    <th class="py-1 text-right font-medium">Peak</th>
                    <th class="py-1 text-right font-medium">Procs</th>
                  </tr>
                </thead>
                <tbody>
                  <For each={sessions()} keyed={(s) => s.task_id || s.chat_id || s.external_id || ""}>
                    {(s) => (
                      <tr class="border-t border-white/5">
                        <td class="py-1 pr-2 text-[var(--sy-text)] truncate max-w-[180px]">
                          {sessionLabel(s())}
                        </td>
                        <td
                          class="py-1 text-right font-mono-ide text-[var(--sy-text)]"
                          title={cpuTitle(s().cpu_percent)}
                        >
                          {formatCpuNum(cpuPct(s().cpu_percent))}%
                        </td>
                        <td class="py-1 text-right font-mono-ide text-[var(--sy-text)]">
                          {formatMB(s().rss_mb)}
                        </td>
                        <td class="py-1 text-right font-mono-ide text-[var(--sy-text-secondary)]">
                          {formatMB(s().peak_rss_mb)}
                        </td>
                        <td class="py-1 text-right font-mono-ide text-[var(--sy-text-secondary)]">
                          {s().procs}
                          <Show when={s().orphans}>
                            <span title="Kept by lineage: they outlived their parent or session">
                              {' '}
                              ({s().orphans} left over)
                            </span>
                          </Show>
                        </td>
                      </tr>
                    )}
                  </For>
                </tbody>
              </table>
            </Show>

            <Show when={topOther().length > 0}>
              <div class="space-y-1" data-testid="machine-top-other">
                <div class="fs-10 uppercase tracking-wider text-[var(--sy-text-muted)]">
                  Busiest other processes
                </div>
                <ul class="m-0 list-none space-y-1 p-0">
                  <For each={topOther()}>
                    {(p) => (
                      <li class="flex items-center gap-2">
                        <span class="min-w-0 flex-1 truncate text-[var(--sy-text)]">
                          {p.name}{' '}
                          <span class="font-mono-ide text-[var(--sy-text-muted)]">{p.pid}</span>
                        </span>
                        <span
                          class="font-mono-ide text-[var(--sy-text)]"
                          title={cpuTitle(p.cpu_percent)}
                        >
                          {formatCpuNum(cpuPct(p.cpu_percent))}%
                        </span>
                        <span class="w-16 text-right font-mono-ide text-[var(--sy-text-secondary)]">
                          {formatMB(p.rss_mb)}
                        </span>
                        <Show
                          when={confirmPid() === p.pid}
                          fallback={
                            <button
                              type="button"
                              class="sy-btn sy-btn-sm"
                              data-testid="process-kill"
                              aria-label={`Stop ${p.name} (pid ${p.pid})`}
                              onClick={() => setConfirmPid(p.pid)}
                            >
                              Stop
                            </button>
                          }
                        >
                          <button
                            type="button"
                            class="sy-btn sy-btn-sm sy-btn-danger"
                            data-testid="process-kill-confirm"
                            disabled={killing()}
                            onClick={() => void killProcess(p)}
                          >
                            Stop {p.name}
                          </button>
                          <button
                            type="button"
                            class="sy-btn sy-btn-sm"
                            onClick={() => setConfirmPid(null)}
                          >
                            Cancel
                          </button>
                        </Show>
                      </li>
                    )}
                  </For>
                </ul>
                <Show when={killNote()}>
                  {(note) => (
                    <p
                      class={[
                        'm-0 fs-10.5',
                        {
                          'text-[#f09595]': killFailed(),
                          'text-[#a1a3ab]': !killFailed(),
                        },
                      ]}
                      role="status"
                      data-testid="process-kill-note"
                    >
                      {note()}
                    </p>
                  )}
                </Show>
              </div>
            </Show>
          </>
        )}
      </Show>

      <div class="space-y-2" data-testid="machine-history">
        <div class="flex items-center justify-between gap-2">
          <div class="flex items-center gap-3 fs-10.5 text-[var(--sy-text)]" aria-label="Legend">
            <span>
              <span
                class="mr-1 inline-block h-[2px] w-3 align-middle"
                style={{ background: 'var(--series-agent)' }}
              />
              Agents
            </span>
            <span>
              <span
                class="mr-1 inline-block h-[2px] w-3 align-middle"
                style={{ background: 'var(--series-other)' }}
              />
              Other
            </span>
          </div>
          <div class="flex gap-1" role="group" aria-label="History range">
            <For each={METRIC_RANGES}>
              {(r) => (
                <button
                  type="button"
                  class={['sy-btn sy-btn-sm', { 'sy-btn-primary': range() === r }]}
                  aria-pressed={range() === r ? 'true' : 'false'}
                  data-testid={`load-range-${r}`}
                  onClick={() => setRange(r)}
                >
                  {r}
                </button>
              )}
            </For>
          </div>
        </div>

        <Switch>
          <Match when={historyError()}>
            {(err) => (
              <p class="m-0 text-[var(--sy-red)]" role="alert">
                {err()}
              </p>
            )}
          </Match>
          <Match when={!charts()[0].points.length}>
            <p class="m-0 text-[var(--sy-text-muted)]" data-testid="machine-history-empty">
              No history for this range yet.
            </p>
          </Match>
          <Match when={true}>
            <For each={charts()} keyed={(c) => c.title}>
              {(c, ci) => (
                <figure class="m-0 space-y-1" data-testid={`load-chart-${ci()}`}>
                  <figcaption class="fs-10.5 text-[var(--sy-text-secondary)]">{c().title}</figcaption>
                  <div class="relative">
                    <svg
                      viewBox={`0 0 ${W} ${H}`}
                      class="block w-full"
                      role="img"
                      aria-label={`${c().title}, agents and other, ${range()}`}
                      onPointerMove={(e) => hover(ci(), e)}
                      onPointerLeave={() => setHoverAt(null)}
                    >
                      <For each={gridLines(c())}>
                        {(g) => (
                          <>
                            <line
                              x1={PAD.left}
                              x2={W - PAD.right}
                              y1={g.y}
                              y2={g.y}
                              stroke="var(--grid)"
                            />
                            <text
                              x={PAD.left - 6}
                              y={g.y + 3}
                              text-anchor="end"
                              font-size="9"
                              fill="var(--axis-text)"
                            >
                              {g.label}
                            </text>
                          </>
                        )}
                      </For>
                      <For each={xTicks(c())}>
                        {(tk) => (
                          <text
                            x={tk.x}
                            y={H - 5}
                            text-anchor="middle"
                            font-size="9"
                            fill="var(--axis-text)"
                          >
                            {tk.label}
                          </text>
                        )}
                      </For>
                      <path
                        d={linePath(c(), 'other')}
                        fill="none"
                        stroke="var(--series-other)"
                        stroke-width="2"
                        stroke-linejoin="round"
                        stroke-linecap="round"
                      />
                      <path
                        d={linePath(c(), 'agent')}
                        fill="none"
                        stroke="var(--series-agent)"
                        stroke-width="2"
                        stroke-linejoin="round"
                        stroke-linecap="round"
                      />
                      {/* Direct labels at the line ends */}
                      <For each={endLabels(c())}>
                        {(lbl) => (
                          <text
                            x={W - PAD.right + 6}
                            y={lbl.y + 3}
                            font-size="9.5"
                            fill="#d4d4d8"
                          >
                            {lbl.text}
                          </text>
                        )}
                      </For>
                      <Show when={hoverAt()?.chart === ci() ? hoverAt() : null}>
                        {(hv) => (
                          <>
                            <line
                              x1={xCoord(c(), hv().i)}
                              x2={xCoord(c(), hv().i)}
                              y1={PAD.top}
                              y2={H - PAD.bottom}
                              stroke="#d4d4d8"
                              stroke-opacity="0.5"
                            />
                            <circle
                              cx={xCoord(c(), hv().i)}
                              cy={yCoord(c(), c().points[hv().i].other)}
                              r="4"
                              fill="var(--series-other)"
                              stroke="#141518"
                              stroke-width="2"
                            />
                            <circle
                              cx={xCoord(c(), hv().i)}
                              cy={yCoord(c(), c().points[hv().i].agent)}
                              r="4"
                              fill="var(--series-agent)"
                              stroke="#141518"
                              stroke-width="2"
                            />
                          </>
                        )}
                      </Show>
                    </svg>
                    <Show when={hoverAt()?.chart === ci() ? hoverAt() : null}>
                      {(hv) => (
                        <div
                          class="pointer-events-none absolute top-0 rounded-md bg-black/80 px-2 py-1 fs-10.5 text-[var(--sy-text)] shadow"
                          data-testid="load-tooltip"
                          style={{ left: `${tooltipLeft(c(), hv().i)}%` }}
                        >
                          <div class="text-[var(--sy-text-secondary)]">
                            {timeLabel(c().points[hv().i].t)}
                          </div>
                          <div>
                            <strong>{c().unit(c().points[hv().i].agent)}</strong> agents
                          </div>
                          <div>
                            <strong>{c().unit(c().points[hv().i].other)}</strong> other
                          </div>
                        </div>
                      )}
                    </Show>
                  </div>
                </figure>
              )}
            </For>
            <details class="fs-10.5">
              <summary class="cursor-pointer text-[var(--sy-text-secondary)]">
                Show as a table
              </summary>
              <table class="mt-1 w-full text-left font-mono-ide" data-testid="load-table">
                <thead class="text-[var(--sy-text-muted)]">
                  <tr>
                    <th>Time</th>
                    <th class="text-right">Agent CPU</th>
                    <th class="text-right">Other CPU</th>
                    <th class="text-right">Agent mem</th>
                    <th class="text-right">Other mem</th>
                  </tr>
                </thead>
                <tbody>
                  <For each={tableRows()} keyed={(row) => row.t}>
                    {(row) => (
                      <tr class="text-[var(--sy-text)]">
                        <td>{timeLabel(row().t)}</td>
                        <td class="text-right">{row().agentCpu}</td>
                        <td class="text-right">{row().otherCpu}</td>
                        <td class="text-right">{row().agentMem}</td>
                        <td class="text-right">{row().otherMem}</td>
                      </tr>
                    )}
                  </For>
                </tbody>
              </table>
            </details>
          </Match>
        </Switch>
      </div>
    </section>
  );
}

export default MachineResources;
