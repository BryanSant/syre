/** Bytes as a short human size: "512 B", "1.2 MB", "3.0 GB", "120 GB". */
export function formatBytes(n: number | undefined | null): string {
  const v = Math.max(0, n ?? 0);
  if (v < 1024) return `${v} B`;
  const units = ['KB', 'MB', 'GB', 'TB'];
  let x = v / 1024;
  let i = 0;
  while (x >= 1024 && i < units.length - 1) {
    x /= 1024;
    i++;
  }
  return `${x >= 100 ? x.toFixed(0) : x.toFixed(1)} ${units[i]}`;
}
