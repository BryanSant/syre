/** A path's last part, for either separator and ignoring trailing ones: "C:\\src\\syre\\" is "syre"; "~" stays "~". */
export function basename(p: string | undefined): string {
  if (!p) return '';
  const clean = p.replace(/[\\/]+$/, '');
  if (!clean) return p;
  const i = Math.max(clean.lastIndexOf('/'), clean.lastIndexOf('\\'));
  return clean.slice(i + 1);
}

/** An uploaded file's own name: its basename without the upload's "<unix>-<rand>-" prefix. */
export function uploadName(p: string): string {
  const base = basename(p);
  const parts = base.split('-');
  if (parts.length >= 3 && /^\d{9,}$/.test(parts[0])) return parts.slice(2).join('-');
  return base;
}
