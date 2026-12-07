import { ShareResolution } from '../core/models/syre.models';

export interface CapacitySegments {
  syrePct: number;
  hostPct: number;
  freePct: number;
  reservedPct: number;
  tooltip: string;
}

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

export function formatGB(mb: number): string {
  const gb = mb / 1024;
  if (Math.abs(gb) >= 10) return `${Math.round(gb)}G`;
  return `${Math.round(gb * 10) / 10}G`;
}

/**
 * Splits physical RAM into 4 non-overlapping percentages summing to <= 100%:
 * [ Syre work | Host baseline | Free for Syre | Reserved (you + OS) ].
 */
export function capacityBarSegments(
  totalMB: number,
  usedMB: number,
  syreMB: number,
  reservedMB: number,
  freeMB?: number,
): CapacitySegments {
  if (totalMB <= 0) {
    return { syrePct: 0, hostPct: 0, freePct: 0, reservedPct: 0, tooltip: 'No memory data yet' };
  }
  const syre = Math.max(0, Math.min(syreMB, usedMB, totalMB));
  const host = Math.max(0, Math.min(usedMB - syre, totalMB - syre));
  const reserved = Math.max(0, Math.min(reservedMB, totalMB - syre - host));
  const computedFree = freeMB != null ? Math.max(0, freeMB) : Math.max(0, totalMB - syre - host - reserved);
  const free = Math.max(0, Math.min(computedFree, totalMB - syre - host - reserved));

  const pct = (v: number) => Math.round((v / totalMB) * 1000) / 10;
  const syrePct = pct(syre);
  const hostPct = pct(host);
  const freePct = pct(free);
  const reservedPct = Math.max(0, Math.round((100 - syrePct - hostPct - freePct) * 10) / 10);

  const parts = [
    `Syre ${formatGB(syre)}`,
    `Host ${formatGB(host)}`,
    `Free for Syre ${formatGB(computedFree)}`,
    `Reserved ${formatGB(reservedMB)}`,
    `Total ${formatGB(totalMB)}`,
  ];
  return { syrePct, hostPct, freePct, reservedPct, tooltip: parts.join(' · ') };
}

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
