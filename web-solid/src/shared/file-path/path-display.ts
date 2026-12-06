/**
 * How a file path is shown (SYR-AGZBX): from the session's repo root as
 * `<repo>/<path>`, else from the worker user's home as `~/...`, else absolute; and,
 * when it doesn't fit, shortened so the file name survives: the first segment and the
 * name stay, the directories between give way to one `…`, and only then is the name
 * itself shortened in its middle, keeping its extension. Pure; no Angular.
 */

export interface PathRoot {
  /** The repo's top-level folder on the worker. */
  path: string;
  /** What the path is shown from: the repo's name (a worktree's main repo). */
  name: string;
}

/** What the worker reports for a session (GET /api/{scope}/{id}/path-roots). */
export interface PathRoots {
  home: string;
  cwd?: string;
  roots: PathRoot[];
}

/** A path split for display: first segment, the directories after it, the file name. */
export interface PathParts {
  /** `syre`, `~`, `/private`, `C:\Users`, or '' when the path is a bare name. */
  first: string;
  dirs: string[];
  name: string;
  sep: '/' | '\\';
  /** The absolute path, for the hover and the accessible label. */
  absolute: string;
}

export const ELLIPSIS = '…';

const WIN_ABS = /^[A-Za-z]:[\\/]/;
const UNC = /^\\\\[^\\]+\\[^\\]+/;

/** A path's style: Windows (drive or UNC, or backslashes only) or POSIX. */
export function isWindowsPath(p: string): boolean {
  return WIN_ABS.test(p) || UNC.test(p) || (p.includes('\\') && !p.includes('/'));
}

/** Splits into segments ('/'-separated after normalising), dropping '.' and resolving '..'. */
function segmentsOf(p: string): string[] {
  const out: string[] = [];
  for (const s of p.replace(/\\/g, '/').split('/')) {
    if (!s || s === '.') continue;
    if (s === '..') {
      if (out.length) out.pop();
      continue;
    }
    out.push(s);
  }
  return out;
}

/** The leading part a path is absolute from: '/', 'C:', '\\\\server\\share', or '' when relative. */
function anchorOf(p: string): string {
  const unc = p.match(UNC);
  if (unc) return unc[0];
  if (WIN_ABS.test(p)) return p.slice(0, 2).toUpperCase();
  if (p.startsWith('/')) return '/';
  return '';
}

interface Norm {
  anchor: string;
  segs: string[];
  win: boolean;
}

function norm(p: string, win: boolean): Norm {
  const anchor = anchorOf(p);
  const rest = anchor && anchor !== '/' ? p.slice(anchor.length) : p;
  return { anchor, segs: segmentsOf(rest), win };
}

function same(a: string, b: string, win: boolean): boolean {
  return win ? a.toLowerCase() === b.toLowerCase() : a === b;
}

/** The segments of child after base, or null when child is not inside base (segment-wise). */
function under(child: Norm, base: Norm): string[] | null {
  if (!same(child.anchor, base.anchor, child.win)) return null;
  if (base.segs.length > child.segs.length) return null;
  for (let i = 0; i < base.segs.length; i++) {
    if (!same(child.segs[i], base.segs[i], child.win)) return null;
  }
  return child.segs.slice(base.segs.length);
}

function join(n: Norm, sep: string): string {
  if (n.anchor === '/') return '/' + n.segs.join('/');
  if (n.anchor) return n.anchor + sep + n.segs.join(sep);
  return n.segs.join(sep);
}

/**
 * The display parts of path for a session with these roots. A relative path is taken
 * from the session's cwd when known; a `~/` path from its home.
 */
export function pathParts(path: string, roots: PathRoots | null | undefined): PathParts {
  const raw = (path || '').trim();
  const home = roots?.home || '';
  const win = isWindowsPath(raw) || (!anchorOf(raw) && isWindowsPath(home || roots?.cwd || ''));
  const sep: '/' | '\\' = win ? '\\' : '/';

  let n: Norm;
  if ((raw === '~' || raw.startsWith('~/') || raw.startsWith('~\\')) && home) {
    const h = norm(home, win);
    n = { ...h, segs: [...h.segs, ...segmentsOf(raw.slice(1))] };
  } else if (!anchorOf(raw) && !raw.startsWith('~') && roots?.cwd) {
    const c = norm(roots.cwd, win);
    n = { ...c, segs: [...c.segs, ...segmentsOf(raw)] };
  } else {
    n = norm(raw, win);
  }
  const absolute = n.anchor ? join(n, sep) : raw;
  const split = (first: string, rest: string[]): PathParts => {
    if (!rest.length) return { first: '', dirs: [], name: first || raw, sep, absolute };
    return { first, dirs: rest.slice(0, -1), name: rest[rest.length - 1], sep, absolute };
  };

  if (!n.anchor) {
    // Relative with nothing to resolve it against, or a bare name.
    return {
      first: '',
      dirs: n.segs.slice(0, -1),
      name: n.segs[n.segs.length - 1] ?? raw,
      sep,
      absolute,
    };
  }

  // 1. The repo it is in (the deepest matching root).
  let best: { rest: string[]; name: string; depth: number } | null = null;
  for (const r of roots?.roots ?? []) {
    if (!r.path) continue;
    const base = norm(r.path, win);
    const rest = under(n, base);
    if (rest && (!best || base.segs.length > best.depth))
      best = {
        rest,
        name: r.name || base.segs[base.segs.length - 1] || r.path,
        depth: base.segs.length,
      };
  }
  if (best) return split(best.name, best.rest);

  // 2. The home it is in.
  if (home) {
    const rest = under(n, norm(home, win));
    if (rest)
      return rest.length ? split('~', rest) : { first: '', dirs: [], name: '~', sep, absolute };
  }

  // 3. Absolute: the anchor and first directory lead.
  if (!n.segs.length) return { first: '', dirs: [], name: absolute, sep, absolute };
  if (n.segs.length === 1) {
    return {
      first: n.anchor === '/' ? '' : n.anchor,
      dirs: [],
      name: n.anchor === '/' ? '/' + n.segs[0] : n.segs[0],
      sep,
      absolute,
    };
  }
  const lead = n.anchor === '/' ? '/' + n.segs[0] : n.anchor + sep + n.segs[0];
  return split(lead, n.segs.slice(1));
}

/** The whole display text, unshortened. */
export function fullText(p: PathParts): string {
  return [p.first, ...p.dirs, p.name].filter((s) => s !== '').join(p.sep);
}

/** Splits a file name into stem and extension (`.ts`, `.component.ts` keeps `.ts`); dotfiles have none. */
function splitExt(name: string): [string, string] {
  const i = name.lastIndexOf('.');
  if (i <= 0 || i === name.length - 1 || name.length - i > 12) return [name, ''];
  return [name.slice(0, i), name.slice(i)];
}

/** The name shortened to at most keep characters of its stem, kept from both ends. */
function shortName(name: string, keep: number): string {
  const [stem, ext] = splitExt(name);
  if (keep >= stem.length) return name;
  const k = Math.max(1, keep);
  const head = Math.ceil(k / 2);
  const tail = k - head;
  return stem.slice(0, head) + ELLIPSIS + (tail > 0 ? stem.slice(stem.length - tail) : '') + ext;
}

/**
 * The text for p within width, as measured by measure: full; else the first segment,
 * `…` and as many trailing directories as fit, then the name; else first/…/name with
 * the name shortened in its middle (its extension kept) until it fits or one character
 * of its stem is left.
 */
export function fitPath(p: PathParts, measure: (s: string) => number, width: number): string {
  const full = fullText(p);
  if (!(width > 0) || measure(full) <= width) return full;
  const sep = p.sep;
  const lead = p.first ? p.first + sep : '';
  // Directories after the first, dropped from the left.
  for (let keep = p.dirs.length - 1; keep >= 0; keep--) {
    const tail = p.dirs.slice(p.dirs.length - keep);
    const s = lead + ELLIPSIS + sep + [...tail, p.name].join(sep);
    if (measure(s) <= width) return s;
  }
  const prefix = p.dirs.length ? lead + ELLIPSIS + sep : lead;
  const [stem] = splitExt(p.name);
  // Longest stem kept that fits (binary search on the kept length).
  let lo = 1;
  let hi = stem.length - 1;
  let best = prefix + shortName(p.name, 1);
  while (lo <= hi) {
    const mid = (lo + hi) >> 1;
    const s = prefix + shortName(p.name, mid);
    if (measure(s) <= width) {
      best = s;
      lo = mid + 1;
    } else {
      hi = mid - 1;
    }
  }
  return best;
}

/** fitPath with a character budget instead of a pixel width. */
export function fitPathChars(p: PathParts, chars: number): string {
  return fitPath(p, (s) => s.length, chars);
}
