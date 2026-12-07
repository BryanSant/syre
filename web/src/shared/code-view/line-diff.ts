/**
 * The code view's diff model, pure (no DOM, no Solid): a line diff of two texts (Myers'
 * O(ND), bounded), the rows a unified or side-by-side view shows, folds of unchanged runs,
 * intra-line change spans, hunk starts and where a line of either side is shown.
 */

/** What a diff row is. */
export type LineOp = 'equal' | 'remove' | 'add';

/** One line of a line diff: 0-based indexes into the old and new lines, -1 when absent. */
export interface LineEdit {
  op: LineOp;
  old: number;
  new: number;
}

export interface LineDiff {
  edits: LineEdit[];
  /** The edit distance passed the bound: the middle is shown as removed then added. */
  approximate: boolean;
}

/** Edits past which a diff stops searching for the shortest script. */
export const MAX_DIFF_EDITS = 1000;

/** Splits text into lines; a trailing newline makes no extra empty line. */
export function splitLines(text: string): string[] {
  if (text === '') return [];
  const lines = text.split(/\r?\n/);
  if (lines.length > 1 && lines[lines.length - 1] === '') lines.pop();
  return lines;
}

/**
 * The shortest edit script between a[aStart..aEnd) and b[bStart..bEnd) (Myers), or null
 * when it needs more than maxD edits. Generic over the element (lines, or a line's words).
 */
function myers<T>(a: readonly T[], b: readonly T[], aStart: number, aEnd: number, bStart: number, bEnd: number, maxD: number): LineEdit[] | null {
  const n = aEnd - aStart;
  const m = bEnd - bStart;
  const limit = Math.min(n + m, maxD);
  const offset = limit + 1;
  const v = new Int32Array(2 * limit + 3);
  // trace[d] holds v[-d..d] after step d.
  const trace: Int32Array[] = [];
  let found = -1;
  outer: for (let d = 0; d <= limit; d++) {
    for (let k = -d; k <= d; k += 2) {
      let x: number;
      if (k === -d || (k !== d && v[offset + k - 1] < v[offset + k + 1])) x = v[offset + k + 1];
      else x = v[offset + k - 1] + 1;
      let y = x - k;
      while (x < n && y < m && a[aStart + x] === b[bStart + y]) {
        x++;
        y++;
      }
      v[offset + k] = x;
      if (x >= n && y >= m) {
        trace.push(v.slice(offset - d, offset + d + 1));
        found = d;
        break outer;
      }
    }
    trace.push(v.slice(offset - d, offset + d + 1));
  }
  if (found < 0) return null;
  const at = (d: number, k: number) => trace[d][k + d];
  const out: LineEdit[] = [];
  let x = n;
  let y = m;
  for (let d = found; d > 0; d--) {
    const k = x - y;
    const prevK = k === -d || (k !== d && at(d - 1, k - 1) < at(d - 1, k + 1)) ? k + 1 : k - 1;
    const prevX = at(d - 1, prevK);
    const prevY = prevX - prevK;
    while (x > prevX && y > prevY) {
      x--;
      y--;
      out.push({ op: 'equal', old: aStart + x, new: bStart + y });
    }
    if (x === prevX) {
      y--;
      out.push({ op: 'add', old: -1, new: bStart + y });
    } else {
      x--;
      out.push({ op: 'remove', old: aStart + x, new: -1 });
    }
    x = prevX;
    y = prevY;
  }
  while (x > 0 && y > 0) {
    x--;
    y--;
    out.push({ op: 'equal', old: aStart + x, new: bStart + y });
  }
  out.reverse();
  return out;
}

/**
 * A line diff: common prefix and suffix trimmed, then the shortest edit script of the
 * middle within MAX_DIFF_EDITS edits; past that the middle is a replaced block
 * (`approximate`), which is correct but not minimal.
 */
export function diffLines(oldLines: readonly string[], newLines: readonly string[], maxEdits = MAX_DIFF_EDITS): LineDiff {
  const min = Math.min(oldLines.length, newLines.length);
  let prefix = 0;
  while (prefix < min && oldLines[prefix] === newLines[prefix]) prefix++;
  let suffix = 0;
  while (suffix < min - prefix && oldLines[oldLines.length - 1 - suffix] === newLines[newLines.length - 1 - suffix]) suffix++;
  const edits: LineEdit[] = [];
  for (let i = 0; i < prefix; i++) edits.push({ op: 'equal', old: i, new: i });
  const aEnd = oldLines.length - suffix;
  const bEnd = newLines.length - suffix;
  let approximate = false;
  const mid = myers(oldLines, newLines, prefix, aEnd, prefix, bEnd, maxEdits);
  if (mid) {
    edits.push(...mid);
  } else {
    approximate = true;
    for (let i = prefix; i < aEnd; i++) edits.push({ op: 'remove', old: i, new: -1 });
    for (let j = prefix; j < bEnd; j++) edits.push({ op: 'add', old: -1, new: j });
  }
  for (let k = 0; k < suffix; k++) {
    edits.push({ op: 'equal', old: aEnd + k, new: bEnd + k });
  }
  return { edits, approximate };
}

/** A row of the side-by-side view: a line on either side, -1 for none. */
export interface SplitPair {
  old: number;
  new: number;
  oldOp: 'equal' | 'remove' | 'empty';
  newOp: 'equal' | 'add' | 'empty';
}

/**
 * Pairs a diff for the side-by-side view: equal lines side by side, and in each change
 * block the k-th removed line beside the k-th added line.
 */
export function pairEdits(edits: readonly LineEdit[]): SplitPair[] {
  const out: SplitPair[] = [];
  let i = 0;
  while (i < edits.length) {
    const e = edits[i];
    if (e.op === 'equal') {
      out.push({ old: e.old, new: e.new, oldOp: 'equal', newOp: 'equal' });
      i++;
      continue;
    }
    const removes: number[] = [];
    const adds: number[] = [];
    while (i < edits.length && edits[i].op !== 'equal') {
      if (edits[i].op === 'remove') removes.push(edits[i].old);
      else adds.push(edits[i].new);
      i++;
    }
    for (let k = 0; k < Math.max(removes.length, adds.length); k++) {
      const r = k < removes.length ? removes[k] : -1;
      const a = k < adds.length ? adds[k] : -1;
      out.push({ old: r, new: a, oldOp: r >= 0 ? 'remove' : 'empty', newOp: a >= 0 ? 'add' : 'empty' });
    }
  }
  return out;
}

/**
 * The partner of each changed line in a unified diff: in a change block the k-th removed
 * line pairs with the k-th added line (and back), so intra-line spans can be computed for
 * either. Keys and values are edit indexes.
 */
export function partnerEdits(edits: readonly LineEdit[]): Map<number, number> {
  const out = new Map<number, number>();
  let i = 0;
  while (i < edits.length) {
    if (edits[i].op === 'equal') {
      i++;
      continue;
    }
    const removes: number[] = [];
    const adds: number[] = [];
    while (i < edits.length && edits[i].op !== 'equal') {
      (edits[i].op === 'remove' ? removes : adds).push(i);
      i++;
    }
    for (let k = 0; k < Math.min(removes.length, adds.length); k++) {
      out.set(removes[k], adds[k]);
      out.set(adds[k], removes[k]);
    }
  }
  return out;
}

/** A row the view shows: a line (or a pair of lines) or a fold of unchanged ones. */
export type DisplayRow =
  | { kind: 'line'; key: string; row: number }
  | { kind: 'fold'; key: string; id: number; from: number; to: number };

/** Unchanged lines kept around a change when the rest folds. */
export const FOLD_CONTEXT = 3;
/** Shortest run of unchanged lines that folds. */
export const MIN_FOLD = 8;

/**
 * The rows to show over `count` underlying rows (`changed(i)`: row i is a change):
 * unchanged runs longer than the context fold into one row each, unless their fold is
 * expanded. Fold ids count from 0 in order and are stable for the same input.
 */
export function foldRows(count: number, changed: (i: number) => boolean, fold: boolean, expanded: ReadonlySet<number>): DisplayRow[] {
  const out: DisplayRow[] = [];
  const line = (i: number) => out.push({ kind: 'line', key: `r${i}`, row: i });
  let anyChange = false;
  if (fold) {
    for (let i = 0; i < count && !anyChange; i++) anyChange = changed(i);
  }
  if (!fold || !anyChange) {
    for (let i = 0; i < count; i++) line(i);
    return out;
  }
  let id = 0;
  let i = 0;
  while (i < count) {
    if (changed(i)) {
      line(i++);
      continue;
    }
    const start = i;
    while (i < count && !changed(i)) i++;
    const end = i;
    const head = start === 0 ? 0 : FOLD_CONTEXT;
    const tail = end === count ? 0 : FOLD_CONTEXT;
    const hidden = end - start - head - tail;
    if (hidden < MIN_FOLD) {
      for (let k = start; k < end; k++) line(k);
      continue;
    }
    for (let k = start; k < start + head; k++) line(k);
    const foldId = id++;
    if (expanded.has(foldId)) {
      for (let k = start + head; k < end - tail; k++) line(k);
    } else {
      out.push({ kind: 'fold', key: `f${foldId}`, id: foldId, from: start + head, to: end - tail });
    }
    for (let k = end - tail; k < end; k++) line(k);
  }
  return out;
}

/** The display indexes where a change block starts (for next/previous change). */
export function hunkStarts(rows: readonly DisplayRow[], changed: (row: number) => boolean): number[] {
  const out: number[] = [];
  let prev = false;
  rows.forEach((r, i) => {
    const c = r.kind === 'line' && changed(r.row);
    if (c && !prev) out.push(i);
    prev = c;
  });
  return out;
}

/** Where a line is in the display: its index, or the fold that hides it. */
export type Located = { index: number } | { fold: number } | null;

/**
 * Finds the display row of the underlying row `target` (a line's row): its display index,
 * the id of the fold hiding it, or null when no row shows it.
 */
export function locateRow(rows: readonly DisplayRow[], target: number): Located {
  for (let i = 0; i < rows.length; i++) {
    const r = rows[i];
    if (r.kind === 'line' && r.row === target) return { index: i };
    if (r.kind === 'fold' && target >= r.from && target < r.to) return { fold: r.id };
  }
  return null;
}

/** A changed span of a line: [start, end) in UTF-16 code units. */
export type Span = readonly [number, number];

export interface IntraLine {
  old: Span[];
  new: Span[];
}

/** Lines longer than this get no intra-line spans. */
export const INTRA_MAX_CHARS = 1000;

const WORD = /[\p{L}\p{N}_]+|\s+|[^\p{L}\p{N}_\s]/gu;

function words(s: string): string[] {
  return s.match(WORD) ?? [];
}

/**
 * The parts of a changed line pair that differ, by word: what was removed from the old
 * line and added to the new. Null when the lines are too long, or so unlike each other
 * that marking every word would say nothing (more than 60% changed on both sides).
 */
export function intraLine(oldText: string, newText: string): IntraLine | null {
  if (oldText.length > INTRA_MAX_CHARS || newText.length > INTRA_MAX_CHARS) return null;
  if (oldText === newText) return { old: [], new: [] };
  const a = words(oldText);
  const b = words(newText);
  const script = myers(a, b, 0, a.length, 0, b.length, 200);
  if (!script) return null;
  const out: IntraLine = { old: [], new: [] };
  let oi = 0;
  let ni = 0;
  let oldChanged = 0;
  let newChanged = 0;
  const push = (spans: Span[], start: number, end: number) => {
    const last = spans[spans.length - 1];
    if (last && last[1] === start) spans[spans.length - 1] = [last[0], end];
    else spans.push([start, end]);
  };
  for (const e of script) {
    if (e.op === 'equal') {
      oi += a[e.old].length;
      ni += b[e.new].length;
    } else if (e.op === 'remove') {
      const w = a[e.old];
      push(out.old, oi, oi + w.length);
      oldChanged += w.trim() ? w.length : 0;
      oi += w.length;
    } else {
      const w = b[e.new];
      push(out.new, ni, ni + w.length);
      newChanged += w.trim() ? w.length : 0;
      ni += w.length;
    }
  }
  const oldSolid = oldText.replace(/\s/g, '').length;
  const newSolid = newText.replace(/\s/g, '').length;
  if (oldSolid > 0 && newSolid > 0 && oldChanged / oldSolid > 0.6 && newChanged / newSolid > 0.6) return null;
  return out;
}

/** A piece of a line's text, marked when it is inside a changed span. */
export interface MarkedPiece {
  text: string;
  color?: string;
  changed: boolean;
}

/**
 * Cuts a line's tokens at the edges of its changed spans, so each piece is either inside a
 * span or outside every span.
 */
export function markTokens(tokens: readonly { content: string; color?: string }[], spans: readonly Span[]): MarkedPiece[] {
  if (spans.length === 0) return tokens.map((t) => ({ text: t.content, color: t.color, changed: false }));
  const out: MarkedPiece[] = [];
  let pos = 0;
  let si = 0;
  for (const t of tokens) {
    let off = 0;
    const len = t.content.length;
    while (off < len) {
      while (si < spans.length && spans[si][1] <= pos + off) si++;
      const span = spans[si];
      let end: number;
      let changed: boolean;
      if (!span || pos + off < span[0]) {
        changed = false;
        end = span ? Math.min(len, span[0] - pos) : len;
      } else {
        changed = true;
        end = Math.min(len, span[1] - pos);
      }
      out.push({ text: t.content.slice(off, end), color: t.color, changed });
      off = end;
    }
    pos += len;
  }
  return out;
}
