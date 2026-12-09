import { describe, expect, it } from 'vitest';
import { shareDetailText, sharePillLabel, sharePresetName } from './share-logic';

describe('share dial helpers', () => {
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

  it('formats multi-line tooltip share summaries', () => {
    expect(shareDetailText(undefined)).toBe('Dedicated 100%');
    expect(shareDetailText(undefined, 75)).toBe('Generous 75%');
    expect(
      shareDetailText({
        share_pct: 50,
        effective_share_pct: 50,
        boost_when_away: true,
        boost_active: false,
        away_share_pct: 100,
        away_after_s: 300,
        user_idle_s: 10,
      }),
    ).toBe('Shared 50% · Boosts to 100% after 5m idle');
    expect(
      shareDetailText({
        share_pct: 50,
        effective_share_pct: 100,
        boost_when_away: true,
        boost_active: true,
        away_share_pct: 100,
        away_after_s: 300,
        user_idle_s: 480,
      }),
    ).toBe('Boosted 100% (away 8m; normal 50%)');
  });
});
