import { describe, expect, it } from 'vitest';
import { capacityBarSegments, formatGB, sharePillLabel, sharePresetName } from './capacity-logic';

describe('capacity bar & share dial helpers', () => {
  it('computes non-overlapping RAM segments summing to 100%', () => {
    const seg = capacityBarSegments(32768, 16384, 4096, 8192, 8192);
    expect(seg.syrePct).toBeCloseTo(12.5, 1);
    expect(seg.hostPct).toBeCloseTo(37.5, 1);
    expect(seg.freePct).toBeCloseTo(25.0, 1);
    expect(seg.reservedPct).toBeCloseTo(25.0, 1);
    expect(seg.tooltip).toContain('Syre 4G');
    expect(seg.tooltip).toContain('Free for Syre 8G');
  });

  it('handles zero total RAM gracefully', () => {
    const seg = capacityBarSegments(0, 0, 0, 0);
    expect(seg.syrePct).toBe(0);
    expect(seg.tooltip).toBe('No memory data yet');
  });

  it('formats GB values cleanly', () => {
    expect(formatGB(1536)).toBe('1.5G');
    expect(formatGB(32768)).toBe('32G');
  });

  it('labels Syre Share presets and Boost-when-away states', () => {
    expect(sharePresetName(100)).toBe('Dedicated');
    expect(sharePresetName(75)).toBe('Generous');
    expect(sharePresetName(50)).toBe('Shared');
    expect(sharePresetName(25)).toBe('Light');
    expect(sharePresetName(0)).toBe('Paused');

    expect(
      sharePillLabel({
        share_pct: 50,
        effective_share_pct: 50,
        boost_when_away: true,
        boost_active: false,
        away_share_pct: 100,
        away_after_s: 300,
        user_idle_s: 10,
      }),
    ).toBe('Shared 50% · Boost');

    expect(
      sharePillLabel({
        share_pct: 50,
        effective_share_pct: 100,
        boost_when_away: true,
        boost_active: true,
        away_share_pct: 100,
        away_after_s: 300,
        user_idle_s: 600,
      }),
    ).toBe('Boosted 100%');
  });
});
