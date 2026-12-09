import { describe, expect, it } from 'vitest';
import { absoluteTime, elapsedSince, formatDuration, timeAgo } from './duration';

describe('formatDuration', () => {
  it('reads 90 seconds as 1m 30s, in at most two units', () => {
    expect(formatDuration(90_000)).toBe('1m 30s');
    expect(formatDuration(14_000)).toBe('14s');
    expect(formatDuration(120_000)).toBe('2m');
    expect(formatDuration(3_840_000)).toBe('1h 4m');
    expect(formatDuration(7_200_000)).toBe('2h');
    expect(formatDuration((2 * 86_400 + 3 * 3600) * 1000)).toBe('2d 3h');
  });

  it('shows under a second only when asked, and nothing for an unknown duration', () => {
    expect(formatDuration(500)).toBe('');
    expect(formatDuration(500, { subsecond: true })).toBe('0.5s');
    expect(formatDuration(50, { subsecond: true })).toBe('<0.1s');
    expect(formatDuration(undefined)).toBe('');
    expect(formatDuration(-1)).toBe('');
    expect(formatDuration(Number.NaN)).toBe('');
  });

  it('leaves out seconds past a minute when coarse', () => {
    expect(formatDuration(42_000, { coarse: true })).toBe('42s');
    expect(formatDuration(270_000, { coarse: true })).toBe('4m');
    expect(formatDuration(3_900_000, { coarse: true })).toBe('1h 5m');
  });
});

describe('timeAgo', () => {
  const now = Date.parse('2026-12-06T12:00:00Z');
  it('says how long ago, and nothing for an unknown time', () => {
    expect(timeAgo('2026-12-06T11:59:30Z', now)).toBe('just now');
    expect(timeAgo('2026-12-06T11:45:00Z', now)).toBe('15 min ago');
    expect(timeAgo('2026-12-06T09:00:00Z', now)).toBe('3 h ago');
    expect(timeAgo('2026-12-05T11:00:00Z', now)).toBe('yesterday');
    expect(timeAgo('2026-12-02T11:00:00Z', now)).toBe('4 days ago');
    expect(timeAgo(undefined, now)).toBe('');
    expect(timeAgo('garbage', now)).toBe('');
    expect(absoluteTime(undefined)).toBe('');
  });

  it('takes an epoch ms as well as a wire time', () => {
    expect(timeAgo(now - 15 * 60_000, now)).toBe('15 min ago');
    expect(timeAgo(0, now)).toBe('');
  });
});

describe('elapsedSince', () => {
  const now = Date.parse('2026-12-06T12:00:00Z');
  it('says how long it has gone on, coarse, and nothing for an unknown start', () => {
    expect(elapsedSince('2026-12-06T12:00:00Z', now)).toBe('0s');
    expect(elapsedSince('2026-12-06T11:59:15Z', now)).toBe('45s');
    expect(elapsedSince(now - 125 * 60_000, now)).toBe('2h 5m');
    expect(elapsedSince('2026-12-06T12:00:05Z', now)).toBe('0s');
    expect(elapsedSince(undefined, now)).toBe('');
    expect(elapsedSince('garbage', now)).toBe('');
  });
});
