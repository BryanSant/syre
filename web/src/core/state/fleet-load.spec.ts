import { describe, expect, it } from 'vitest';
import type { LoadCause } from '../models/activity.models';
import type { FleetLoad, Worker } from '../models/syre.models';
import { fleetLoad, fleetLoadOf } from './fleet-load';
import vectors from './fleet-load.vectors.json';

interface Vector {
  name: string;
  blocked: boolean;
  machines: { score: number | null; cause: string; ram_mb: number; paused: boolean }[];
  want: FleetLoad | null;
}

describe('fleetLoad (the hub computes it from the same vectors)', () => {
  for (const v of vectors as Vector[]) {
    it(v.name, () => {
      const machines = v.machines.map((m) => ({
        load: m.score === null ? null : { score: m.score, cause: (m.cause || undefined) as LoadCause | undefined },
        ramMB: m.ram_mb,
        paused: m.paused,
      }));
      expect(fleetLoad(machines, v.blocked) ?? null).toEqual(v.want);
    });
  }
});

function worker(over: Partial<Worker>): Worker {
  return {
    id: 'w1',
    sid: 'mw1',
    name: 'desk',
    host_group: 'desk',
    os: 'linux',
    arch: 'amd64',
    isolation: 'host',
    permission_mode: 'full_access',
    agents: ['claude'],
    tags: {},
    status: 'online',
    active_tasks: 0,
    last_seen_at: '2026-12-06T18:30:00Z',
    transport: 'outbound',
    drained: false,
    agents_use_git_bash: false,
    ...over,
  };
}

describe('fleetLoadOf', () => {
  const load = (score: number, cause: LoadCause) => ({ score, raw: score, level: 'light' as const, cause, updated_at: '' });

  it('weighs online machines by RAM and leaves offline ones out', () => {
    const workers = [
      worker({ id: 'a', load: load(0.2, 'cpu'), metrics: { mem_total_mb: 32768 } as Worker['metrics'] }),
      worker({ id: 'b', load: load(0.9, 'mem'), facts: { ram_total_mb: 8192 } as Worker['facts'] }),
      worker({ id: 'c', status: 'offline', load: load(1, 'disk') }),
    ];
    expect(fleetLoadOf(workers, { accepting: 2, offline: 1 }, 2)).toEqual({ score: 0.34, level: 'light', cause: 'mem' });
  });

  it('a drained machine counts as paused, and no accepting machine floors the load to heavy', () => {
    const workers = [
      worker({ id: 'a', load: load(0.3, 'cpu'), drained: true }),
      worker({ id: 'b', load: load(0.2, 'mem'), admission: { state: 'holding' } }),
    ];
    expect(fleetLoadOf(workers, { paused: 1, holding: 1 }, 2)).toEqual({ score: 0.76, level: 'heavy', cause: 'mem' });
  });

  it('a fleet that is all paused is not floored', () => {
    const workers = [worker({ load: load(0.3, 'cpu'), drained: true })];
    expect(fleetLoadOf(workers, { paused: 1 }, 1)).toEqual({ score: 0.3, level: 'light', cause: 'cpu' });
  });
});
