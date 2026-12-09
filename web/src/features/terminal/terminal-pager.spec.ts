import { Terminal } from '@xterm/xterm';
import { flush } from 'solid-js';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { TerminalScrollback } from '../../core/models/syre.models';
import { ansiSegments, ansiText } from './ansi-line';
import {
  HISTORY_CHUNK_LINES,
  HISTORY_MAX_CHUNKS,
  HistoryCache,
  ScrollbackFinder,
  TERMINAL_SCROLLBACK_BUDGET,
  TerminalPager,
  alignLines,
  chunksIn,
  countNewlines,
  posFromThumb,
  thumbGeometry,
} from './terminal-pager';

describe('HistoryCache', () => {
  it('keeps chunks by line, knows what it covers and evicts the least recently used', () => {
    const c = new HistoryCache(10, 3);
    c.put(0, Array.from({ length: 10 }, (_, i) => `l${i}`));
    c.put(10, ['l10', 'l11']); // a chunk cut short at the end of history
    expect(c.get(3)).toBe('l3');
    expect(c.get(11)).toBe('l11');
    expect(c.get(12)).toBeUndefined();
    expect(c.covers(0, 0, 100)).toBe(true);
    expect(c.covers(1, 0, 12)).toBe(true);
    expect(c.covers(1, 0, 15)).toBe(false); // history grew past what was fetched
    c.put(20, ['l20']);
    c.put(30, ['l30']);
    c.touch([0]);
    c.evict(new Set([3]));
    expect(c.size).toBe(3);
    expect(c.get(11)).toBeUndefined(); // least recently used
    expect(c.get(3)).toBe('l3');
    expect(c.lineCount).toBe(12);
  });

  it('counts chunks and newlines like the worker numbers lines', () => {
    expect(chunksIn(250, 520, 256)).toEqual([0, 1, 2]);
    expect(chunksIn(5, 5)).toEqual([]);
    expect(countNewlines(new TextEncoder().encode('a\r\nb\nc'))).toBe(2);
  });
});

describe('scrollbar geometry', () => {
  it('sizes the thumb by the whole history and maps a drag back to a line', () => {
    const t = thumbGeometry(100_000, 40, 0, 800);
    expect(t.height).toBe(24); // the minimum: 40 of 100k lines
    expect(t.top).toBe(0);
    const bottom = thumbGeometry(100_000, 40, 100_000 - 40, 800);
    expect(bottom.top).toBe(800 - 24);
    expect(posFromThumb(bottom.top, 100_000, 40, 800, 24)).toBe(100_000 - 40);
    expect(posFromThumb(-50, 100_000, 40, 800, 24)).toBe(0);
    const mid = posFromThumb((800 - 24) / 2, 100_000, 40, 800, 24);
    expect(Math.abs(mid - 49_980)).toBeLessThanOrEqual(1);
    expect(thumbGeometry(10, 40, 0, 800)).toEqual({ top: 0, height: 800 });
  });
});

describe('alignLines', () => {
  it('finds the run of lines nearest the guess, never on blanks alone', () => {
    const w = ['a', 'b', 'x', 'y', 'b', 'x', 'y', 'z'];
    expect(alignLines(w, 100, ['x', 'y'], 101)).toBe(102);
    expect(alignLines(w, 100, ['x', 'y'], 106)).toBe(105);
    expect(alignLines(w, 100, ['q'], 100)).toBeNull();
    expect(alignLines(['', '', ''], 0, ['', ''], 0)).toBeNull();
  });
});

describe('ansiSegments', () => {
  it('keeps SGR styles, drops other escapes and applies \\r, tabs and backspace', () => {
    const segs = ansiSegments('\x1b[1;31mred\x1b[0m plain \x1b]0;title\x07\x1b[38;5;196mx\x1b[K');
    expect(segs.map((s) => s.text)).toEqual(['red', ' plain ', 'x']);
    expect(segs[0].style).toContain('color:#e05d5d');
    expect(segs[0].style).toContain('font-weight:600');
    expect(segs[1].style).toBe('');
    expect(segs[2].style).toContain('rgb(255,0,0)');
    expect(ansiText('50%\r100%\r')).toBe('100%');
    expect(ansiText('a\tb')).toBe('a       b');
    expect(ansiText('ab\bc')).toBe('ac');
  });
});

/** A worker's scrollback of "line N" lines, answering like GET /api/tasks/{id}/scrollback. */
function fakeWorker(total: () => number, first = 0) {
  const calls: Array<{ line?: number; count?: number; endLine?: number; q?: string }> = [];
  const fetch = vi.fn(async (q: { line?: number; count?: number; endLine?: number; q?: string }): Promise<TerminalScrollback> => {
    calls.push(q);
    const end = total();
    if (q.q) {
      const matches: number[] = [];
      for (let n = first; n < end; n++) if (`line ${n}`.includes(q.q)) matches.push(n);
      return { first_line: first, end_line: end, bytes: 0, line: 0, matches };
    }
    const start = Math.max(first, q.line ?? 0);
    const stop = Math.min(q.endLine && q.endLine < end ? q.endLine : end, start + (q.count ?? 200));
    const lines: string[] = [];
    for (let n = start; n < stop; n++) lines.push(n === end - 1 ? '' : `line ${n}`); // the last is the line being written
    return { first_line: first, end_line: end, bytes: 0, line: start, lines };
  });
  return { fetch, calls };
}

function write(term: Terminal, pager: TerminalPager, text: string): Promise<void> {
  const data = new TextEncoder().encode(text);
  return new Promise((resolve) =>
    term.write(data, () => {
      pager.written(data)();
      resolve();
    }),
  );
}

function lines(from: number, to: number): string {
  let s = '';
  for (let n = from; n < to; n++) s += `line ${n}\r\n`;
  return s;
}

/** The pager's view now (Solid defers signal reads until the queue flushes). */
function viewOf(p: TerminalPager) {
  flush();
  return p.state();
}

describe('TerminalPager', () => {
  let term: Terminal;

  beforeEach(() => {
    vi.stubGlobal(
      'matchMedia',
      vi.fn(() => ({ matches: false, addListener: vi.fn(), removeListener: vi.fn(), addEventListener: vi.fn(), removeEventListener: vi.fn() })),
    );
    term = new Terminal({ rows: 20, cols: 60, allowProposedApi: true });
  });

  afterEach(() => {
    term.dispose();
    vi.unstubAllGlobals();
  });

  async function setup(total: number, snapshotFrom: number, startLineSaid = snapshotFrom) {
    let written = total;
    const w = fakeWorker(() => written + 1);
    const pager = new TerminalPager(term, w.fetch);
    pager.onSnapshot(startLineSaid, 0);
    await write(term, pager, lines(snapshotFrom, total));
    pager.refresh();
    return {
      pager,
      w,
      more: async (n: number) => {
        await write(term, pager, lines(written, written + n));
        written += n;
        pager.refresh();
      },
    };
  }

  it('keeps xterm under its budget and counts the rest as history', async () => {
    const { pager } = await setup(100_000, 95_000);
    const s = viewOf(pager);
    expect(s.enabled).toBe(true);
    expect(term.options.scrollback).toBe(TERMINAL_SCROLLBACK_BUDGET);
    expect(s.bufferLines).toBeLessThanOrEqual(TERMINAL_SCROLLBACK_BUDGET + term.rows);
    // xterm's first row is the line right after the last line of history.
    const top = term.buffer.normal.getLine(0)!.translateToString(true);
    expect(top).toBe(`line ${s.history}`);
    expect(s.total).toBe(s.history + s.bufferLines);
    expect(s.pos).toBe(s.total - s.rows); // at the live bottom
  });

  it('pages the start in, anchors it while output streams, and evicts as it moves', async () => {
    const { pager, w, more } = await setup(100_000, 95_000);
    pager.jumpToStart();
    expect(viewOf(pager).mode).toBe('history');
    expect(viewOf(pager).view[0].loading).toBe(true); // a placeholder until the chunk lands
    await pager.ensure(0, 100);
    pager.refresh();
    let v = viewOf(pager).view;
    expect(v[0]).toMatchObject({ line: 0, loading: false });
    expect(v[0].segments[0].text).toBe('line 0');
    expect(v[19].segments[0].text).toBe('line 19');
    // Only the chunks around the viewport were asked for, never all 100k lines.
    expect(w.calls.every((c) => (c.count ?? 0) <= 2 * HISTORY_CHUNK_LINES + 16)).toBe(true);

    // Live output keeps streaming into xterm; the history view stays on the same lines.
    await more(500);
    v = viewOf(pager).view;
    expect(v[0].line).toBe(0);
    expect(v[0].segments[0].text).toBe('line 0');

    // Walking back toward the present keeps memory bounded.
    for (let pos = 0; pos < 20_000; pos += 1000) {
      pager.scrollTo(pos);
      await pager.ensure(pos, pos + 40);
    }
    expect(viewOf(pager).cachedLines).toBeLessThanOrEqual(HISTORY_MAX_CHUNKS * HISTORY_CHUNK_LINES);
  });

  it('hands out the same row objects while the history view shows the same lines', async () => {
    const { pager, more } = await setup(100_000, 95_000);
    pager.jumpToStart();
    await pager.ensure(0, 100);
    pager.refresh();
    const before = viewOf(pager).view;
    // The agent prints: the view refreshes, but the rows on screen did not change, so the
    // view must not rebuild (and remount) them, or a selection in history is lost.
    await more(50);
    const after = viewOf(pager).view;
    expect(after).not.toBe(before);
    expect(after[0]).toBe(before[0]);
    expect(after[19]).toBe(before[19]);
    expect(new Set(after.map((r) => r.key)).size).toBe(after.length);
  });

  it('scrolls from xterm into history and back without a jump', async () => {
    const { pager } = await setup(10_000, 5_000);
    const h = viewOf(pager).history;
    term.scrollToTop();
    pager.refresh();
    expect(viewOf(pager).pos).toBe(h);
    pager.scrollBy(-3);
    await pager.ensure(h - 40, h);
    pager.refresh();
    const s = viewOf(pager);
    expect(s.mode).toBe('history');
    expect(s.pos).toBe(h - 3);
    expect(s.view[0].segments[0].text).toBe(`line ${h - 3}`);
    // The rows below history are xterm's own first rows: the seam is continuous.
    expect(s.view[3].line).toBe(-1);
    expect(s.view[3].segments[0].text).toBe(`line ${h}`);
    pager.scrollBy(3);
    expect(viewOf(pager).mode).toBe('live');
    expect(term.buffer.normal.viewportY).toBe(0);
  });

  it('lines the seam up by text when the newline count is off', async () => {
    // The snapshot claims to start 7 lines early (e.g. a clear moved the cursor up).
    const { pager } = await setup(10_000, 5_000, 4_993);
    const before = viewOf(pager).history;
    await pager.align();
    pager.refresh();
    const after = viewOf(pager).history;
    expect(after - before).toBe(7);
    const top = term.buffer.normal.getLine(0)!.translateToString(true);
    expect(top).toBe(`line ${after}`);
  });

  it('searches the whole history on the worker and shows a match in history', async () => {
    const { pager } = await setup(10_000, 5_000);
    expect(await pager.search('line 42')).toBeGreaterThan(0);
    await pager.showMatch(0); // "line 42"
    const s = viewOf(pager);
    expect(s.mode).toBe('history');
    expect(s.highlight).toBe(42);
    expect(s.view.some((r) => r.line === 42)).toBe(true);
  });

  it('copies the whole retained history in ranges', async () => {
    const { pager } = await setup(12_000, 11_000);
    const text = await pager.allText();
    expect(text.startsWith('line 0\nline 1\n')).toBe(true);
    expect(text.endsWith('line 11999')).toBe(true);
  });

  it('falls back to xterm alone when the snapshot has no line numbers', async () => {
    const w = fakeWorker(() => 0);
    const pager = new TerminalPager(term, w.fetch);
    pager.onSnapshot();
    pager.refresh();
    expect(viewOf(pager).enabled).toBe(false);
    expect(term.options.scrollback).toBe(10_000);
    pager.jumpToStart();
    expect(viewOf(pager).mode).toBe('live');
    expect(w.fetch).not.toHaveBeenCalled();
  });
});

describe('ScrollbackFinder', () => {
  it('retries a query whose search failed instead of going dead, and steps through matches', async () => {
    let fail = true;
    let matches = 0;
    const shown: number[] = [];
    const target = {
      search: vi.fn(async () => {
        if (fail) throw new Error('worker gone');
        matches = 3;
        return matches;
      }),
      get matchCount() {
        return matches;
      },
      showMatch: vi.fn(async (i: number) => {
        shown.push(i);
      }),
    };
    const f = new ScrollbackFinder(target);
    expect(await f.step('err', false)).toBe('Failed');
    fail = false;
    expect(await f.step('err', false)).toBe('1/3'); // searched again, newest match first
    expect(target.search).toHaveBeenCalledTimes(2);
    expect(await f.step('err', false)).toBe('2/3');
    expect(await f.step('err', true)).toBe('1/3');
    expect(shown).toEqual([2, 1, 2]);
  });
});
