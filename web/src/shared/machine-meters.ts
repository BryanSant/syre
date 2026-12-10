import type { MachineMeters, MeterState, ResourceMeter } from '../core/models/syre.models';

/**
 * Presentation of the machine meters (MachineMeters.tsx). Every amount, the held-back
 * part and the admission limit come from the hub (Go machine_meters.go, computed from
 * the admission gate's own inputs); this file only turns them into cells and words.
 */

/** Cells per meter: separate cells, so the meter reads as a gauge, not a progress bar. */
export const METER_CELLS = 20;

/** The three resources, in the order the meters show them. */
export const METER_RESOURCES = ['cpu', 'memory', 'disk'] as const;
export type MeterResource = (typeof METER_RESOURCES)[number];

/** What one cell shows. `used` is usage whose agents' share is not reported yet. */
type MeterCell = 'agents' | 'other' | 'used' | 'free' | 'held';

export const METER_LABEL: Record<MeterResource, string> = { cpu: 'CPU', memory: 'Memory', disk: 'Disk' };
export const METER_SHORT: Record<MeterResource, string> = { cpu: 'CPU', memory: 'Mem', disk: 'Disk' };

/** 1536 MB → "1.5G", 32768 → "32G", 1.9 TB → "1.9T". */
export function formatGB(mb: number): string {
  const gb = mb / 1024;
  if (Math.abs(gb) >= 1000) {
    const tb = gb / 1024;
    return `${Math.abs(tb) >= 10 ? Math.round(tb) : Math.round(tb * 10) / 10}T`;
  }
  if (Math.abs(gb) >= 10) return `${Math.round(gb)}G`;
  return `${Math.round(gb * 10) / 10}G`;
}

/** An amount in the meter's unit: "4.8 threads", "7.5G". */
function formatAmount(m: ResourceMeter, v: number): string {
  if (m.unit === 'threads') {
    const t = Math.round(v * 10) / 10;
    return `${t} thread${t === 1 ? '' : 's'}`;
  }
  return formatGB(v);
}

function hasData(m: ResourceMeter | undefined): m is ResourceMeter {
  return !!m && m.state !== 'no_data' && m.total > 0;
}

/** The share of the resource in use, 0–100 (null without data). */
export function usedPercent(m: ResourceMeter | undefined): number | null {
  if (!hasData(m)) return null;
  return Math.min(100, Math.round(((m.agents + m.other) / m.total) * 100));
}

/** A meter part's amount: v within 0..room (0 when it is not a number). */
function part(v: number, room: number): number {
  return Number.isFinite(v) ? Math.min(Math.max(0, v), Math.max(0, room)) : 0;
}

/** The free part: what is left after the usage and what is held back. */
function freeAmount(m: ResourceMeter): number {
  return Math.max(0, m.total - m.agents - m.other - m.held_back);
}

/**
 * The cells, left to right: agents, other (or used, unsplit), free, held back. Each part
 * gets its share of the 20 cells by largest remainder, and a part that is not zero always
 * gets at least one cell, so a small share stays visible.
 */
export function meterCells(m: ResourceMeter | undefined): MeterCell[] {
  if (!hasData(m)) return [];
  // The parts never add up to more than the total, and none is negative: whatever the
  // numbers, the meter draws exactly its cells.
  const agents = part(m.agents, m.total);
  const other = part(m.other, m.total - agents);
  const used = agents + other;
  const held = part(m.held_back, m.total - used);
  const parts: { kind: MeterCell; v: number }[] =
    m.state === 'unsplit'
      ? [{ kind: 'used', v: used }]
      : [
          { kind: 'agents', v: agents },
          { kind: 'other', v: other },
        ];
  parts.push({ kind: 'free', v: m.total - used - held }, { kind: 'held', v: held });
  const exact = parts.map((p) => (p.v / m.total) * METER_CELLS);
  const counts = exact.map((x) => Math.floor(x));
  let left = METER_CELLS - counts.reduce((a, b) => a + b, 0);
  const order = exact.map((x, i) => ({ i, r: x - Math.floor(x) })).sort((a, b) => b.r - a.r);
  for (const { i } of order) {
    if (left <= 0) break;
    counts[i]++;
    left--;
  }
  // Every part that is not zero shows: take its cell from the largest part.
  for (let i = 0; i < parts.length; i++) {
    if (parts[i].v > 0 && counts[i] === 0) {
      let big = 0;
      for (let j = 1; j < counts.length; j++) if (counts[j] > counts[big]) big = j;
      if (counts[big] > 1) {
        counts[big]--;
        counts[i]++;
      }
    }
  }
  return parts.flatMap((p, i) => Array<MeterCell>(counts[i]).fill(p.kind));
}

/** Where the admission limit sits, 0–100 % of the meter (null: no rule limits it). */
export function limitPercent(m: ResourceMeter | undefined): number | null {
  if (!hasData(m) || m.limit === undefined || m.limit === null) return null;
  return Math.min(100, Math.max(0, (m.limit / m.total) * 100));
}

/** The words beside a meter: the room new work has left. */
export function roomText(m: ResourceMeter | undefined): string {
  if (!hasData(m)) return 'No data yet';
  if (m.full) return 'Full: new work waits';
  return `${formatAmount(m, m.room)} free for work`;
}

/**
 * The short card for one resource (hover, tap, and the meter's accessible name):
 * "Memory: agents 9.4G · other 7.1G · held back 8G · free 7.5G. Room for new work: 7.5G."
 */
export function meterCard(resource: MeterResource, m: ResourceMeter | undefined): string {
  const label = METER_LABEL[resource];
  if (!hasData(m)) return `${label}: no data yet.`;
  const f = (v: number) => formatAmount(m, v);
  const usage =
    m.state === 'unsplit'
      ? `used ${f(m.agents + m.other)} (Syre's share not measured yet)`
      : `agents ${m.agents_partial ? 'at least ' : ''}${f(m.agents)} · other ${f(m.other)}`;
  const room = m.full ? 'none, new work waits' : f(m.room);
  return `${label}: ${usage} · held back ${f(m.held_back)} · free ${f(freeAmount(m))}. Room for new work: ${room}.`;
}

/** A meter's short name, for a meter inside a link: "CPU 50% used, 4.8 threads free for work". */
export function meterBrief(resource: MeterResource, m: ResourceMeter | undefined): string {
  const pct = usedPercent(m);
  if (pct === null) return `${METER_LABEL[resource]}: no data yet`;
  return `${METER_LABEL[resource]} ${pct}% used, ${roomText(m)}`;
}

/** Sums meters of one resource across machines (the fleet pool). */
function sumResource(list: ResourceMeter[]): ResourceMeter | undefined {
  const known = list.filter((m) => hasData(m));
  if (known.length === 0) return list[0];
  const state: MeterState = known.some((m) => m.state === 'unsplit') ? 'unsplit' : 'ok';
  const limited = known.some((m) => m.limit !== undefined && m.limit !== null);
  const out: ResourceMeter = {
    state,
    unit: known[0].unit,
    total: 0,
    agents: 0,
    other: 0,
    agents_partial: known.some((m) => m.agents_partial),
    held_back: 0,
    room: 0,
    full: known.every((m) => m.full),
  };
  let limit = 0;
  for (const m of known) {
    out.total += m.total;
    out.held_back += m.held_back;
    out.room += m.room;
    if (state === 'unsplit') {
      out.other += m.agents + m.other;
    } else {
      out.agents += m.agents;
      out.other += m.other;
    }
    // A machine whose resource no rule limits adds its free part (its room) to the pool.
    limit += m.limit ?? m.agents + m.other + m.room;
  }
  if (limited) {
    out.limit = limit;
  }
  return out;
}

/**
 * The fleet pool's meters: each machine's hub-computed meters added up (amounts, held-back
 * parts and rooms; the pool's limit is the usage plus the summed room). Null without
 * any machine's meters.
 */
export function sumMeters(list: (MachineMeters | undefined)[]): MachineMeters | null {
  const ms = list.filter((m): m is MachineMeters => !!m);
  if (ms.length === 0) return null;
  const noData: ResourceMeter = { state: 'no_data', unit: 'mb', total: 0, agents: 0, other: 0, held_back: 0, room: 0 };
  return {
    cpu: sumResource(ms.map((m) => m.cpu)) ?? { ...noData, unit: 'threads' },
    memory: sumResource(ms.map((m) => m.memory)) ?? noData,
    disk: sumResource(ms.map((m) => m.disk)) ?? noData,
  };
}

/** One line per resource: "CPU 50% · Mem 52% · Disk 39%" (glance text for tight links). */
export function metersSummary(mm: MachineMeters | null | undefined): string {
  if (!mm) return '';
  return METER_RESOURCES.map((r) => {
    const pct = usedPercent(mm[r]);
    return `${METER_SHORT[r]} ${pct === null ? '–' : `${pct}%`}`;
  }).join(' · ');
}
