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
