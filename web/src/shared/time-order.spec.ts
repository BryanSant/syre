import { describe, expect, it } from 'vitest';
import { compareTimes, timeMs } from './time-order';

describe('time order', () => {
  it('orders Go timestamps by time, not as strings', () => {
    // As strings "…:05Z" sorts after "…:05.3Z", though it is earlier.
    expect('2026-12-06T10:00:05Z' > '2026-12-06T10:00:05.3Z').toBe(true);
    expect(compareTimes('2026-12-06T10:00:05Z', '2026-12-06T10:00:05.3Z')).toBeLessThan(0);
    expect(compareTimes('2026-12-06T10:00:05.25Z', '2026-12-06T10:00:05.3Z')).toBeLessThan(0);
    expect(compareTimes('2026-12-06T10:00:06+01:00', '2026-12-06T10:00:05Z')).toBeLessThan(0);
    expect(compareTimes('', '2026-12-06T10:00:05Z')).toBeLessThan(0);
    expect(timeMs(undefined)).toBe(0);
    expect(timeMs('not a time')).toBe(0);
  });
});
