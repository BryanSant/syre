import { describe, expect, it } from 'vitest';
import {
  FOLD_CONTEXT,
  diffLines,
  foldRows,
  hunkStarts,
  intraLine,
  locateRow,
  markTokens,
  pairEdits,
  partnerEdits,
  splitLines,
} from './line-diff';

/** Applies a diff to the old lines: must give the new ones. */
function apply(oldL: string[], newL: string[], edits: ReturnType<typeof diffLines>['edits']): string[] {
  const out: string[] = [];
  for (const e of edits) {
    if (e.op === 'equal') {
      expect(oldL[e.old]).toBe(newL[e.new]);
      out.push(oldL[e.old]);
    } else if (e.op === 'add') out.push(newL[e.new]);
  }
  return out;
}

describe('splitLines', () => {
  it('drops the empty line a trailing newline makes', () => {
    expect(splitLines('')).toEqual([]);
    expect(splitLines('a\nb\n')).toEqual(['a', 'b']);
    expect(splitLines('a\r\nb')).toEqual(['a', 'b']);
  });
});

describe('diffLines', () => {
  it('finds the shortest script and replays to the new text', () => {
    const a = ['a', 'b', 'c', 'a', 'b', 'b', 'a'];
    const b = ['c', 'b', 'a', 'b', 'a', 'c'];
    const { edits, approximate } = diffLines(a, b);
    expect(approximate).toBe(false);
    expect(apply(a, b, edits)).toEqual(b);
    // Myers' example: 5 edits.
    expect(edits.filter((e) => e.op !== 'equal')).toHaveLength(5);
    // Every old and new line appears exactly once, in order.
    expect(edits.filter((e) => e.old >= 0).map((e) => e.old)).toEqual(a.map((_, i) => i));
    expect(edits.filter((e) => e.new >= 0).map((e) => e.new)).toEqual(b.map((_, i) => i));
  });

  it('handles added and deleted files and identical ones', () => {
    expect(diffLines([], ['x', 'y']).edits.map((e) => e.op)).toEqual(['add', 'add']);
    expect(diffLines(['x'], []).edits.map((e) => e.op)).toEqual(['remove']);
    expect(diffLines(['x', 'y'], ['x', 'y']).edits.every((e) => e.op === 'equal')).toBe(true);
  });

  it('keeps a changed line in place between common lines', () => {
    const { edits } = diffLines(['one', 'two', 'three'], ['one', 'TWO', 'three']);
    expect(edits.map((e) => e.op)).toEqual(['equal', 'remove', 'add', 'equal']);
  });

  it('shows a replaced block past the edit bound, still correct', () => {
    const a = Array.from({ length: 50 }, (_, i) => `a${i}`);
    const b = Array.from({ length: 50 }, (_, i) => `b${i}`);
    const d = diffLines(['same', ...a, 'end'], ['same', ...b, 'end'], 10);
    expect(d.approximate).toBe(true);
    expect(apply(['same', ...a, 'end'], ['same', ...b, 'end'], d.edits)).toEqual(['same', ...b, 'end']);
    expect(d.edits[0].op).toBe('equal');
    expect(d.edits.at(-1)!.op).toBe('equal');
  });
});

describe('pairing', () => {
  const { edits } = diffLines(['k', 'a', 'b', 'k2'], ['k', 'A', 'k2']);

  it('pairs removed and added lines side by side', () => {
    expect(pairEdits(edits)).toEqual([
      { old: 0, new: 0, oldOp: 'equal', newOp: 'equal' },
      { old: 1, new: 1, oldOp: 'remove', newOp: 'add' },
      { old: 2, new: -1, oldOp: 'remove', newOp: 'empty' },
      { old: 3, new: 2, oldOp: 'equal', newOp: 'equal' },
    ]);
  });

  it('gives each changed unified line its partner', () => {
    const p = partnerEdits(edits);
    const rm = edits.findIndex((e) => e.op === 'remove' && e.old === 1);
    const add = edits.findIndex((e) => e.op === 'add');
    expect(p.get(rm)).toBe(add);
    expect(p.get(add)).toBe(rm);
    expect(p.has(edits.findIndex((e) => e.op === 'remove' && e.old === 2))).toBe(false);
  });
});

describe('foldRows', () => {
  const changedAt = (set: number[]) => (i: number) => set.includes(i);

  it('folds long unchanged runs, keeping context around changes', () => {
    const rows = foldRows(40, changedAt([20]), true, new Set());
    const fold = rows.filter((r) => r.kind === 'fold');
    expect(fold).toHaveLength(2);
    // Head run 0..19 keeps the 3 lines before the change; tail 21..39 the 3 after.
    expect(fold[0]).toMatchObject({ from: 0, to: 20 - FOLD_CONTEXT });
    expect(fold[1]).toMatchObject({ from: 21 + FOLD_CONTEXT, to: 40 });
    expect(rows.filter((r) => r.kind === 'line')).toHaveLength(1 + 2 * FOLD_CONTEXT);
  });

  it('opens an expanded fold and leaves short runs alone', () => {
    const rows = foldRows(40, changedAt([20]), true, new Set([0]));
    expect(rows.filter((r) => r.kind === 'fold')).toHaveLength(1);
    expect(foldRows(10, changedAt([5]), true, new Set()).every((r) => r.kind === 'line')).toBe(true);
    expect(foldRows(40, changedAt([]), true, new Set())).toHaveLength(40);
  });

  it('finds hunks and where a row is shown', () => {
    const rows = foldRows(60, changedAt([20, 21, 40]), true, new Set());
    const starts = hunkStarts(rows, changedAt([20, 21, 40]));
    expect(starts.map((i) => (rows[i].kind === 'line' ? rows[i].row : -1))).toEqual([20, 40]);
    expect(locateRow(rows, 21)).toEqual({ index: starts[0] + 1 });
    expect(locateRow(rows, 2)).toEqual({ fold: 0 });
    expect(locateRow(rows, 99)).toBeNull();
  });
});

describe('intra-line changes', () => {
  it('marks the words that changed on each side', () => {
    const d = intraLine('const total = count + 1;', 'const total = count + 2;')!;
    expect(d.old).toEqual([[22, 23]]);
    expect(d.new).toEqual([[22, 23]]);
  });

  it('gives no spans for unrelated or very long lines', () => {
    expect(intraLine('alpha beta gamma', 'zzz yyy xxx')).toBeNull();
    expect(intraLine('x'.repeat(2000), 'y')).toBeNull();
    expect(intraLine('same', 'same')).toEqual({ old: [], new: [] });
  });

  it('cuts tokens at span edges', () => {
    const pieces = markTokens([{ content: 'return 1;', color: '#f00' }], [[7, 8]]);
    expect(pieces).toEqual([
      { text: 'return ', color: '#f00', changed: false },
      { text: '1', color: '#f00', changed: true },
      { text: ';', color: '#f00', changed: false },
    ]);
    const across = markTokens([{ content: 'ab' }, { content: 'cd' }], [[1, 3]]);
    expect(across.map((p) => [p.text, p.changed])).toEqual([
      ['a', false],
      ['b', true],
      ['c', true],
      ['d', false],
    ]);
  });
});
