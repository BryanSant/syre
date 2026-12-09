import { describe, expect, it } from 'vitest';
import {
  durationMsBetween,
  formatDayDivider,
  formatLocalTime,
  formatSpanTooltip,
  formatTurnDuration,
  localDayKey,
} from './activity-time';

describe('activity-time', () => {
  it('computes non-negative durations between ISO timestamps', () => {
    expect(durationMsBetween('2026-12-08T18:00:00Z', '2026-12-08T18:01:05Z')).toBe(65_000);
    expect(durationMsBetween('2026-12-08T18:01:00Z', '2026-12-08T18:00:00Z')).toBeUndefined();
    expect(durationMsBetween('', '2026-12-08T18:00:00Z')).toBeUndefined();
  });

  it('splits working vs waiting time on turns with elicitations', () => {
    expect(formatTurnDuration(134_000, undefined)).toBe('2m 14s');
    expect(formatTurnDuration(134_000, 500)).toBe('2m 14s');
    expect(formatTurnDuration(134_000, 60_000)).toBe('1m 14s working · 1m waiting');
    expect(formatTurnDuration(10_000, 10_000)).toBe('10s waiting');
  });

  it('formats local wall-clock time and span tooltips with UTC reference', () => {
    expect(formatLocalTime('')).toBe('');
    expect(formatLocalTime('2026-12-08T18:00:05Z')).toBeTruthy();

    const tip = formatSpanTooltip({
      startedAt: '2026-12-08T18:00:00Z',
      endedAt: '2026-12-08T18:00:12Z',
      durationMs: 12_000,
    });
    expect(tip).toContain('Started:');
    expect(tip).toContain('Ended:');
    expect(tip).toContain('Duration: 12s');
    expect(tip).toContain('UTC: 2026-12-08T18:00:00.000Z');
  });

  it('produces local day keys and day divider labels', () => {
    const now = new Date(2026, 11, 8, 12, 0, 0);
    const todayIso = new Date(2026, 11, 8, 9, 30, 0).toISOString();
    const yesterdayIso = new Date(2026, 11, 7, 15, 0, 0).toISOString();
    const olderIso = new Date(2026, 10, 20, 10, 0, 0).toISOString();

    expect(localDayKey(todayIso)).toBe('2026-12-08');
    expect(formatDayDivider(todayIso, now)).toBe('Today');
    expect(formatDayDivider(yesterdayIso, now)).toBe('Yesterday');
    expect(formatDayDivider(olderIso, now)).toMatch(/Nov/);
  });
});
