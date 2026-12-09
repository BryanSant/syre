import type { ShareResolution } from '../core/models/syre.models';

/** A Syre Share preset (ShareDial, the policy editor). */
export interface SharePreset {
  id: string;
  label: string;
  pct: number;
  hint: string;
}

export const SHARE_PRESETS: readonly SharePreset[] = [
  { id: 'dedicated', label: 'Dedicated', pct: 100, hint: 'Full machine (only OS survival reserve kept)' },
  { id: 'generous', label: 'Generous', pct: 75, hint: '25% RAM & CPU reserved for host' },
  { id: 'shared', label: 'Shared', pct: 50, hint: '50% RAM & CPU kept for your desktop' },
  { id: 'light', label: 'Light', pct: 25, hint: '75% reserved; light background helper' },
  { id: 'paused', label: 'Paused', pct: 0, hint: 'Admits no new work' },
];

export function sharePresetName(pct: number): string {
  if (pct <= 0) return 'Paused';
  if (pct <= 30) return 'Light';
  if (pct <= 60) return 'Shared';
  if (pct <= 85) return 'Generous';
  return 'Dedicated';
}

export function sharePillLabel(share: ShareResolution | undefined): string {
  const base = share?.share_pct ?? 100;
  if (share?.boost_active) {
    return `Boosted ${share.effective_share_pct}%`;
  }
  const name = sharePresetName(base);
  if (share?.boost_when_away && base < (share.away_share_pct || 100)) {
    return `${name} ${base}% · Boost`;
  }
  return `${name} ${base}%`;
}

/** One-line Syre Share summary for machine tooltips ("Dedicated 100%", "Shared 50% · Boosts to 100% after 5m idle", etc.). */
export function shareDetailText(
  share: ShareResolution | undefined,
  policySharePct?: number,
): string {
  const base = share?.share_pct ?? policySharePct ?? 100;
  if (share?.boost_active) {
    const mins = Math.max(1, Math.round((share.user_idle_s ?? 0) / 60));
    return `Boosted ${share.effective_share_pct}% (away ${mins}m; normal ${share.share_pct}%)`;
  }
  const name = sharePresetName(base);
  if (share?.boost_when_away && base < (share.away_share_pct || 100)) {
    return `${name} ${share.share_pct}% · Boosts to ${share.away_share_pct}% after ${Math.round(share.away_after_s / 60)}m idle`;
  }
  return `${name} ${base}%`;
}
