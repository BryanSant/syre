import { LOAD_HEAVY_AT, type LoadCause, type LoadLevel } from '../models/activity.models';
import type { FleetLoad, Worker } from '../models/syre.models';
import { loadLevelOf } from './activity-logic';

/** A machine's share of the fleet's load (Go fleetLoadMachine). */
export interface FleetLoadMachine {
  /** Its smoothed load; null before its first heartbeat. */
  load: { score: number; cause?: LoadCause } | null;
  /** Its RAM, which weighs its load: a machine with more memory takes more of the work. */
  ramMB: number;
  /** Drained or paused: counts only when every online machine is. */
  paused: boolean;
}

/** Tie-break order of causes (Go loadCauses). */
const CAUSES: readonly LoadCause[] = ['cpu', 'mem', 'gpu', 'disk'];

/**
 * The fleet's load, as the hub computes it (Go fleetLoad, checked against the same
 * fleet-load.vectors.json): the RAM-weighted mean of the online machines' loads (with one
 * machine, exactly its load), its cause the component that weighs most. Paused machines
 * count only when all are. Never cooler than heavy while no online machine takes new work
 * for want of room (`blocked`). Undefined without load data.
 */
export function fleetLoad(machines: readonly FleetLoadMachine[], blocked: boolean): FleetLoad | undefined {
  let pool = machines.filter((m) => m.load && !m.paused);
  if (pool.length === 0) pool = machines.filter((m) => m.load);
  if (pool.length === 0) return undefined;
  let weightSum = 0;
  let scoreSum = 0;
  const causeWeight = new Map<LoadCause, number>();
  for (const m of pool) {
    if (!m.load) continue;
    const w = m.ramMB > 0 ? m.ramMB : 1;
    weightSum += w;
    scoreSum += w * m.load.score;
    const cause = m.load.cause;
    if (cause) causeWeight.set(cause, (causeWeight.get(cause) ?? 0) + w * m.load.score);
  }
  let score = scoreSum / weightSum;
  if (blocked && score <= LOAD_HEAVY_AT) score = LOAD_HEAVY_AT + 0.01;
  score = Math.round(Math.max(0, Math.min(1, score)) * 1000) / 1000;
  let cause: LoadCause | undefined;
  let best = -1;
  for (const c of CAUSES) {
    const cw = causeWeight.get(c);
    if (cw !== undefined && cw > best) {
      cause = c;
      best = cw;
    }
  }
  const level: LoadLevel = loadLevelOf(score);
  return cause ? { score, level, cause } : { score, level };
}

/** fleetLoad over the fleet's workers, with the count of each admission state online. */
export function fleetLoadOf(
  workers: readonly Worker[],
  states: Readonly<Record<string, number>>,
  onlineCount: number,
): FleetLoad | undefined {
  const machines = workers
    .filter((w) => w.status === 'online')
    .map((w) => ({
      load: w.load ?? null,
      ramMB: w.metrics?.mem_total_mb ?? w.headroom?.total_ram_mb ?? w.facts?.ram_total_mb ?? 0,
      paused: !!w.drained || w.admission?.state === 'paused',
    }));
  const blocked = onlineCount > 0 && (states['accepting'] ?? 0) === 0 && (states['paused'] ?? 0) < onlineCount;
  return fleetLoad(machines, blocked);
}
