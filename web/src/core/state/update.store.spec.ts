import { describe, expect, it } from 'vitest';
import { busyLine, clock, secondsUntil } from './update.store';

describe('update store helpers', () => {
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
});
