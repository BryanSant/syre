import {  describe, expect, it } from 'vitest';
import {  busyLine, clock, secondsUntil } from './update.store';
import { machineLine } from '../../features/update/UpdateDialog';

describe('update helpers', () => {
  it('says what an update interrupts', () => {
    expect(busyLine({ chats: 2, tasks: 1, jobs: 0 })).toBe('2 chats will pause and resume, 1 terminal task will stop');
    expect(busyLine({ chats: 0, tasks: 0, jobs: 0 })).toBe('');
  });

  it('formats countdowns', () => {
    expect(clock(245)).toBe('4:05');
    expect(clock(3723)).toBe('1:02:03');
    expect(secondsUntil(new Date(1000 + 90_000).toISOString(), 1000)).toBe(90);
    expect(secondsUntil(undefined, 0)).toBe(0);
  });

  it('describes each machine state', () => {
    const base = { worker_id: 'w', name: 'box', version: '0.5.0', chats: 0, tasks: 0, jobs: 0 };
    expect(machineLine({ ...base, state: 'current' }, '0.6.0')).toBe('On 0.6.0');
    expect(machineLine({ ...base, state: 'waiting', chats: 1 }, '0.6.0')).toContain('1 chat will pause and resume');
    expect(machineLine({ ...base, state: 'updating', detail: 'Downloading', done: 50, total: 100 }, '0.6.0')).toBe('Downloading 50%');
    expect(machineLine({ ...base, state: 'failed', detail: 'boom' }, '0.6.0')).toBe('boom');
  });
});

