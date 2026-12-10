import { fireEvent, render, screen } from '@solidjs/testing-library';
import { flush } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer } from '../core/app-context';
import type { MachineMeters as Meters, ResourceMeter } from '../core/models/syre.models';
import { RETRY_DELAYS_MS } from './Contained';
import { MachineMeters } from './MachineMeters';
import {
  METER_CELLS,
  formatGB,
  limitPercent,
  meterBrief,
  meterCard,
  meterCells,
  metersSummary,
  roomText,
  sumMeters,
  usedPercent,
} from './machine-meters';

/** The mockup's machine: 24 threads, 32 GB, 1.8 TB on the Generous share. */
const cpu: ResourceMeter = {
  state: 'ok',
  unit: 'threads',
  total: 24,
  agents: 9.1,
  other: 2.9,
  held_back: 0,
  limit: 16.8,
  rule: 'hold_band',
  room: 4.8,
};
const memory: ResourceMeter = {
  state: 'ok',
  unit: 'mb',
  total: 32768,
  agents: 9626,
  other: 7270,
  held_back: 8192,
  limit: 24576,
  rule: 'launch_reserve',
  room: 7680,
};
const disk: ResourceMeter = {
  state: 'unsplit',
  unit: 'mb',
  total: 1843200,
  agents: 0,
  other: 718848,
  held_back: 5120,
  limit: 1838080,
  rule: 'disk_reserve',
  room: 1119232,
};
const meters: Meters = { cpu, memory, disk };

/** Renders ui inside an app, which the meters' error boundary reads. */
function inApp(ui: () => JSX.Element) {
  const app = createAppContainer({ hostWindow: null });
  return render(() => <AppContext value={app}>{ui()}</AppContext>);
}

describe('machine meter logic', () => {
  it('splits 20 cells in order: agents, other, free, held back', () => {
    const cells = meterCells(memory);
    expect(cells).toHaveLength(METER_CELLS);
    expect(cells.slice(0, 6)).toEqual(Array(6).fill('agents'));
    expect(cells.filter((c) => c === 'other')).toHaveLength(4);
    expect(cells.filter((c) => c === 'held')).toHaveLength(5);
    expect(cells.at(-1)).toBe('held');
    expect(cells.indexOf('free')).toBeGreaterThan(cells.lastIndexOf('other'));
  });

  it('keeps a small part visible and shows unsplit usage as used', () => {
    const cells = meterCells(disk);
    expect(cells).toHaveLength(METER_CELLS);
    expect(cells.filter((c) => c === 'held')).toHaveLength(1); // 5G of 1.8T still shows
    expect(cells).not.toContain('agents');
    expect(cells.filter((c) => c === 'used').length).toBeGreaterThan(0);
  });

  it('places the admission limit and says the room left', () => {
    expect(limitPercent(memory)).toBeCloseTo(75, 5);
    expect(limitPercent({ ...memory, limit: undefined })).toBeNull();
    expect(roomText(cpu)).toBe('4.8 threads free for work');
    expect(roomText(memory)).toBe('7.5G free for work');
    expect(roomText({ ...memory, full: true, room: 0 })).toBe('Full: new work waits');
    expect(usedPercent(cpu)).toBe(50);
    expect(usedPercent(memory)).toBe(52);
    expect(meterBrief('cpu', cpu)).toBe('CPU 50% used, 4.8 threads free for work');
  });

  it('draws exactly its cells whatever the numbers: a negative, oversized or missing part', () => {
    // Agents sampled above the machine's usage made "other" negative, and the page threw
    // "Invalid array length".
    const cases: Partial<ResourceMeter>[] = [
      { agents: 6, other: -2 },
      { agents: 40, other: 10 },
      { agents: 2, other: 2, held_back: 99 },
      { agents: Number.NaN, other: 3 },
      { agents: 0, other: 0, held_back: -5 },
    ];
    for (const c of cases) {
      expect(meterCells({ ...cpu, ...c }), JSON.stringify(c)).toHaveLength(METER_CELLS);
    }
    expect(meterCells({ ...cpu, agents: 6, other: -2 }).filter((c) => c === 'other')).toHaveLength(0);
  });

  it('says what is not known, never zeros', () => {
    const none: ResourceMeter = { state: 'no_data', unit: 'mb', total: 0, agents: 0, other: 0, held_back: 0, room: 0 };
    expect(meterCells(none)).toEqual([]);
    expect(roomText(none)).toBe('No data yet');
    expect(meterCard('memory', none)).toBe('Memory: no data yet.');
    expect(meterBrief('memory', none)).toBe('Memory: no data yet');
    expect(usedPercent(undefined)).toBeNull();
    expect(meterCard('disk', disk)).toContain("Syre's share not measured yet");
    expect(meterCard('disk', { ...disk, state: 'ok', agents: 40960, other: 677888, agents_partial: true })).toContain(
      'agents at least 40G',
    );
  });

  it('writes the short card', () => {
    expect(meterCard('memory', memory)).toBe(
      'Memory: agents 9.4G · other 7.1G · held back 8G · free 7.5G. Room for new work: 7.5G.',
    );
  });

  it('adds machines up for the fleet pool', () => {
    const fleet = sumMeters([meters, { ...meters, memory: { ...memory, limit: undefined, room: 7680 } }, undefined]);
    expect(fleet!.memory.total).toBe(65536);
    expect(fleet!.memory.room).toBe(15360);
    // The unlimited machine adds its free part: usage + room.
    expect(fleet!.memory.limit).toBe(24576 + 9626 + 7270 + 7680);
    expect(fleet!.disk.state).toBe('unsplit');
    expect(sumMeters([undefined])).toBeNull();
    expect(metersSummary(meters)).toBe('CPU 50% · Mem 52% · Disk 39%');
  });

  it('formats sizes in G and T', () => {
    expect(formatGB(1536)).toBe('1.5G');
    expect(formatGB(32768)).toBe('32G');
    expect(formatGB(1843200)).toBe('1.8T');
  });
});

describe('MachineMeters', () => {
  it('draws full meters with labels, room, the limit tick and a visible legend', () => {
    const { unmount } = inApp(() => <MachineMeters variant="full" meters={meters} />);
    const mem = screen.getByTestId('meter-memory');
    expect(mem).toHaveAttribute('role', 'img');
    expect(mem).toHaveAttribute('aria-label', meterCard('memory', memory));
    expect(mem.querySelectorAll('.sy-meter-cell')).toHaveLength(20);
    expect(screen.getByTestId('meter-memory-limit').style.left).toBe('75%');
    expect(screen.getByTestId('meter-cpu-room')).toHaveTextContent('4.8 threads free for work');
    expect(screen.getByTestId('meter-legend')).toHaveTextContent('Held back for you');
    // Cells, not a growing bar: nothing has a width set.
    for (const el of screen.getByTestId('machine-meters').querySelectorAll<HTMLElement>('*')) {
      expect(el.style.width).toBe('');
    }
    unmount();
  });

  it('names unsplit usage in the legend only while a meter shows it', () => {
    const first = inApp(() => <MachineMeters variant="full" meters={meters} />);
    expect(screen.getByTestId('meter-legend-unsplit')).toHaveTextContent("Syre's share not measured yet");
    first.unmount();
    const split = inApp(() => (
      <MachineMeters variant="full" meters={{ ...meters, disk: { ...disk, state: 'ok', agents: 1024 } }} />
    ));
    expect(screen.queryByTestId('meter-legend-unsplit')).toBeNull();
    split.unmount();
  });

  it('opens the card on tap', () => {
    const { unmount } = inApp(() => <MachineMeters variant="full" meters={meters} />);
    fireEvent.click(screen.getByTestId('meter-cpu-trigger'));
    flush();
    expect(screen.getByTestId('meter-cpu-card')).toHaveTextContent('Room for new work: 4.8 threads.');
    unmount();
  });

  it('draws compact meters with short labels, and no-data meters', () => {
    const { unmount } = inApp(() => (
      <MachineMeters variant="compact" interactive={false} meters={{ ...meters, cpu: { ...cpu, state: 'no_data' } }} />
    ));
    const root = screen.getByTestId('machine-meters');
    expect(root).toHaveTextContent('Mem52%');
    expect(root).toHaveTextContent('CPU–');
    expect(screen.getByTestId('meter-cpu').querySelectorAll('[data-cell="none"]')).toHaveLength(20);
    expect(screen.queryByTestId('meter-cpu-limit')).toBeNull();
    unmount();
  });

  it('a meter that cannot be drawn says so in its place and leaves the rest of the page', () => {
    vi.spyOn(console, 'error').mockImplementation(() => undefined);
    vi.useFakeTimers();
    const app = createAppContainer({ hostWindow: null });
    app.clientErrors.report = vi.fn();
    // A resource that is not an object at all: reading it throws inside the meter.
    const broken = { cpu, memory, disk: { ...disk, state: { toString: null } } } as unknown as Meters;
    Object.defineProperty(broken, 'memory', {
      get: () => {
        throw new Error('bad meter');
      },
    });
    const { unmount } = render(() => (
      <AppContext value={app}>
        <MachineMeters meters={broken} variant="full" />
        <p>the rest of the row</p>
      </AppContext>
    ));
    vi.advanceTimersByTime(RETRY_DELAYS_MS[0]);
    flush();
    expect(screen.getByTestId('contained-error')).toHaveTextContent("These meters hit an error and can't be shown.");
    expect(screen.getByText('the rest of the row')).toBeInTheDocument();
    unmount();
    vi.useRealTimers();
    vi.restoreAllMocks();
  });
});
