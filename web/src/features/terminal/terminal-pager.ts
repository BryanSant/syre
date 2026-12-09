import type { IBuffer, Terminal } from '@xterm/xterm';
import type { TerminalScrollback } from '../../core/models/syre.models';
import { writableSignal } from '../../core/state/orchestrator.store';
import { type AnsiSegment, ansiSegments, ansiText, normalizeForMatch } from './ansi-line';

/**
 * Infinite terminal scrollback: a tab keeps a bounded window of a terminal in memory
 * and pages older output in from the worker as the user scrolls back.
 */

/** Rows of xterm scrollback kept in memory beyond the screen when history can be paged. */
export const TERMINAL_SCROLLBACK_BUDGET = 2000;
/**
 * xterm scrollback for a terminal whose snapshot has no line numbers (an agent login
 * terminal, which keeps no numbered history to page): all a tab will have.
 */
export const UNPAGED_SCROLLBACK = 10000;
/** Lines per history chunk fetched from the worker. */
export const HISTORY_CHUNK_LINES = 256;
/** History chunks kept in memory; the least recently used beyond it are evicted. */
export const HISTORY_MAX_CHUNKS = 8;
/** Screens of history fetched ahead of the viewport. */
export const PREFETCH_SCREENS = 2;
/** Lines either side of the estimate searched when lining up history with xterm. */
export const ALIGN_WINDOW = 256;
/** xterm lines compared when lining up. */
export const ALIGN_LINES = 8;

/** Counts newline bytes, as the worker counts lines. */
export function countNewlines(data: Uint8Array): number {
  let n = 0;
  for (let i = 0; i < data.length; i++) {
    if (data[i] === 10) n++;
  }
  return n;
}

interface Chunk {
  start: number;
  lines: string[];
}

/** History chunks in memory, least recently used first. */
export class HistoryCache {
  private readonly chunks = new Map<number, Chunk>();

  constructor(
    readonly chunkLines = HISTORY_CHUNK_LINES,
    readonly maxChunks = HISTORY_MAX_CHUNKS,
  ) {}

  chunkOf(line: number): number {
    return Math.floor(line / this.chunkLines);
  }

  /** A line's raw text, or undefined when it is not in memory. */
  get(line: number): string | undefined {
    const c = this.chunks.get(this.chunkOf(line));
    if (!c) return undefined;
    const i = line - c.start;
    return i >= 0 && i < c.lines.length ? c.lines[i] : undefined;
  }

  /** Stores chunk lines starting at start (the chunk's first line, or the oldest retained). */
  put(start: number, lines: string[]): void {
    const id = this.chunkOf(start);
    this.chunks.delete(id);
    this.chunks.set(id, { start, lines: lines.slice(0, (id + 1) * this.chunkLines - start) });
  }

  /** Whether chunk id holds every line in [from, to) of it. */
  covers(id: number, from: number, to: number): boolean {
    const c = this.chunks.get(id);
    if (!c) return false;
    const lo = Math.max(from, id * this.chunkLines);
    const hi = Math.min(to, (id + 1) * this.chunkLines);
    return hi <= lo || (c.start <= lo && c.start + c.lines.length >= hi);
  }

  /** Marks chunks as just used, so eviction keeps them. */
  touch(ids: Iterable<number>): void {
    for (const id of ids) {
      const c = this.chunks.get(id);
      if (c) {
        this.chunks.delete(id);
        this.chunks.set(id, c);
      }
    }
  }

  /** Drops the least recently used chunks over the cap, never those in keep. */
  evict(keep: Set<number>): void {
    for (const id of [...this.chunks.keys()]) {
      if (this.chunks.size <= this.maxChunks) return;
      if (!keep.has(id)) this.chunks.delete(id);
    }
  }

  clear(): void {
    this.chunks.clear();
  }

  get size(): number {
    return this.chunks.size;
  }

  /** Lines held in memory. */
  get lineCount(): number {
    let n = 0;
    for (const c of this.chunks.values()) n += c.lines.length;
    return n;
  }
}

/** Chunk ids covering lines [from, to). */
export function chunksIn(from: number, to: number, chunkLines = HISTORY_CHUNK_LINES): number[] {
  const out: number[] = [];
  if (to <= from) return out;
  for (let c = Math.floor(from / chunkLines); c * chunkLines < to; c++) out.push(c);
  return out;
}

/** A scrollbar thumb for a viewport of rows at pos in total lines, on a track of trackPx. */
export function thumbGeometry(
  total: number,
  rows: number,
  pos: number,
  trackPx: number,
  minThumb = 24,
): { top: number; height: number } {
  if (total <= rows || trackPx <= 0) return { top: 0, height: trackPx };
  const height = Math.min(trackPx, Math.max(minThumb, (rows / total) * trackPx));
  const span = total - rows;
  const top = (Math.max(0, Math.min(pos, span)) / span) * (trackPx - height);
  return { top, height };
}

/** The viewport position for a thumb whose top is at thumbTop. */
export function posFromThumb(
  thumbTop: number,
  total: number,
  rows: number,
  trackPx: number,
  thumbHeight: number,
): number {
  const room = trackPx - thumbHeight;
  if (total <= rows || room <= 0) return 0;
  return Math.round((Math.max(0, Math.min(thumbTop, room)) / room) * (total - rows));
}

/**
 * Where xterm's first lines (normalized text) sit among the worker's lines (normalized,
 * the first numbered windowStart): the line number closest to guess at which they all
 * match, or null. Blank lines alone never match.
 */
export function alignLines(
  window: string[],
  windowStart: number,
  xtermLines: string[],
  guess: number,
): number | null {
  if (!xtermLines.some((l) => l !== '')) return null;
  let best: number | null = null;
  for (let o = 0; o + xtermLines.length <= window.length; o++) {
    let ok = true;
    for (let j = 0; j < xtermLines.length && ok; j++) ok = window[o + j] === xtermLines[j];
    if (!ok) continue;
    const line = windowStart + o;
    if (best === null || Math.abs(line - guess) < Math.abs(best - guess)) best = line;
  }
  return best;
}

/** Fetches a scrollback range or search from the worker. */
export type ScrollbackFetch = (q: {
  line?: number;
  count?: number;
  endLine?: number;
  q?: string;
}) => Promise<TerminalScrollback>;

/** One row of the history view. */
export interface HistoryRow {
  /** Stable across refreshes while the row shows the same line or buffer row: the view keys rows by it. */
  key: string;
  /** The row's line number (history) or -1 for a row of xterm's own buffer. */
  line: number;
  segments: AnsiSegment[];
  /** Not fetched yet: drawn as a placeholder. */
  loading: boolean;
}

/** What the scrollbar and the history view draw. */
export interface PagerView {
  enabled: boolean;
  mode: 'live' | 'history';
  /** Lines in the whole history: paged-out history plus xterm's buffer. */
  total: number;
  /** Lines of history before xterm's buffer. */
  history: number;
  /** The viewport's first line in [0, total). */
  pos: number;
  rows: number;
  firstLine: number;
  bufferLines: number;
  cachedLines: number;
  /** The rows of the history view (history mode only). */
  view: HistoryRow[];
  /** A search match being shown (a line number), or -1. */
  highlight: number;
  /** A full-screen app has the alternate screen: no scrollback to page. */
  alt: boolean;
}

/** The view before a terminal is attached. */
export const EMPTY_PAGER_VIEW: PagerView = {
  enabled: false,
  mode: 'live',
  total: 0,
  history: 0,
  pos: 0,
  rows: 0,
  firstLine: 0,
  bufferLines: 0,
  cachedLines: 0,
  view: [],
  highlight: -1,
  alt: false,
};

/** Pages a terminal's history in and out around a live xterm. */
export class TerminalPager {
  readonly state = writableSignal<PagerView>(EMPTY_PAGER_VIEW);
  private latestState: PagerView = EMPTY_PAGER_VIEW;

  private enabled = false;
  private mode: 'live' | 'history' = 'live';
  private startLine = 0;
  private newlines = 0;
  private firstLine = 0;
  /** Lines the newline count is off by, found by align. */
  private correction = 0;
  private alignedAt = 0;
  private aligning: Promise<void> | null = null;
  /** The history view's first line (history mode). */
  private histTop = 0;
  private highlight = -1;
  private readonly cache: HistoryCache;
  private readonly inflight = new Map<number, Promise<void>>();
  /** Bumped by each snapshot so answers for an older one are dropped. */
  private generation = 0;
  private refreshQueued = false;
  private matches: number[] = [];
  private query = '';
  private wheelRest = 0;
  /** The rows last drawn, by key, with the text they were made from: an unchanged row is handed out again as the same object, so the view keeps its DOM (and a selection in it). */
  private drawn = new Map<string, { src: string | undefined; row: HistoryRow }>();

  constructor(
    private readonly term: Terminal,
    private readonly fetch: ScrollbackFetch,
    cache?: HistoryCache,
  ) {
    this.cache = cache ?? new HistoryCache();
  }

  /** A snapshot arrived: start over; with line numbers history can be paged. */
  onSnapshot(startLine?: number, firstLine?: number): void {
    this.generation++;
    this.enabled = typeof startLine === 'number' && typeof firstLine === 'number';
    this.startLine = startLine ?? 0;
    this.firstLine = firstLine ?? 0;
    this.newlines = 0;
    this.correction = 0;
    this.alignedAt = 0;
    this.aligning = null;
    this.mode = 'live';
    this.highlight = -1;
    this.matches = [];
    this.cache.clear();
    this.inflight.clear();
    this.drawn.clear();
    this.term.options.scrollback = this.enabled ? TERMINAL_SCROLLBACK_BUDGET : UNPAGED_SCROLLBACK;
    this.refresh();
  }

  /** Live output written to xterm. */
  onData(data: Uint8Array): void {
    this.newlines += countNewlines(data);
  }

  /**
   * A term.write callback that counts data once xterm has parsed it, so the count and
   * the buffer agree; one from before the latest snapshot counts nothing.
   */
  written(data: Uint8Array): () => void {
    const gen = this.generation;
    return () => {
      if (gen !== this.generation) return;
      this.onData(data);
      this.queueRefresh();
    };
  }

  get isEnabled(): boolean {
    return this.enabled;
  }

  get inHistory(): boolean {
    return this.mode === 'history';
  }

  private get buffer(): IBuffer {
    return this.term.buffer.normal;
  }

  /** xterm's first full logical line: its buffer row and its estimated line number. */
  private xtermTop(): { row: number; line: number } {
    const b = this.buffer;
    const cursorRow = b.baseY + b.cursorY;
    let r0 = 0;
    while (r0 < cursorRow && b.getLine(r0)?.isWrapped) r0++;
    let starts = 0;
    for (let r = r0 + 1; r <= cursorRow; r++) {
      if (!b.getLine(r)?.isWrapped) starts++;
    }
    const line = Math.max(this.startLine, this.startLine + this.newlines - starts);
    return { row: r0, line };
  }

  /** One past the last line of history (the line at xterm's first row). */
  private historyEnd(top = this.xtermTop()): number {
    return Math.max(this.firstLine, top.line + this.correction);
  }

  private geometry() {
    const top = this.xtermTop();
    const end = this.historyEnd(top);
    const history = this.enabled ? end - this.firstLine : 0;
    const region = Math.max(0, this.buffer.length - top.row);
    return { top, end, history, total: history + region, rows: this.term.rows };
  }

  /** Recomputes the view; cheap enough to run every frame. */
  refresh(): void {
    const g = this.geometry();
    const b = this.buffer;
    let pos: number;
    let view: HistoryRow[] = [];
    if (this.mode === 'history') {
      pos = Math.max(0, Math.min(this.histTop - this.firstLine, Math.max(0, g.total - g.rows)));
      this.histTop = this.firstLine + pos;
      view = this.rowsAt(pos, g);
    } else {
      pos = g.history + Math.max(0, b.viewportY - g.top.row);
    }
    const next: PagerView = {
      enabled: this.enabled,
      mode: this.mode,
      total: g.total,
      history: g.history,
      pos,
      rows: g.rows,
      firstLine: this.firstLine,
      bufferLines: b.length,
      cachedLines: this.cache.lineCount,
      view,
      highlight: this.highlight,
      alt: this.term.buffer.active.type !== 'normal',
    };
    this.latestState = next;
    this.state.set(next);
  }

  /** Coalesces refreshes to one per frame. */
  queueRefresh(): void {
    if (this.refreshQueued) return;
    this.refreshQueued = true;
    const run = () => {
      this.refreshQueued = false;
      this.refresh();
    };
    if (typeof requestAnimationFrame === 'function') requestAnimationFrame(run);
    else setTimeout(run, 16);
  }

  private rowsAt(pos: number, g: ReturnType<TerminalPager['geometry']>): HistoryRow[] {
    const out: HistoryRow[] = [];
    const drawn = new Map<string, { src: string | undefined; row: HistoryRow }>();
    const reuse = (key: string, src: string | undefined, make: () => HistoryRow): HistoryRow => {
      const prev = this.drawn.get(key);
      const row = prev && prev.src === src ? prev.row : make();
      drawn.set(key, { src, row });
      return row;
    };
    for (let i = 0; i < g.rows; i++) {
      const at = pos + i;
      if (at < g.history) {
        const line = this.firstLine + at;
        const raw = this.cache.get(line);
        out.push(
          reuse(`h${line}`, raw, () => ({
            key: `h${line}`,
            line,
            segments: raw === undefined ? [] : ansiSegments(raw),
            loading: raw === undefined,
          })),
        );
      } else {
        const row = g.top.row + at - g.history;
        const text = this.buffer.getLine(row)?.translateToString(true) ?? '';
        out.push(
          reuse(`b${row}`, text, () => ({
            key: `b${row}`,
            line: -1,
            segments: text ? [{ text, style: '' }] : [],
            loading: false,
          })),
        );
      }
    }
    this.drawn = drawn;
    const lines = out.filter((r) => r.line >= 0).map((r) => r.line);
    if (lines.length) {
      this.cache.touch(chunksIn(lines[0], lines[lines.length - 1] + 1, this.cache.chunkLines));
    }
    return out;
  }

  /** Scrolls the viewport to pos in the whole history (history view above xterm's top). */
  scrollTo(pos: number): void {
    if (!this.enabled) return;
    const g = this.geometry();
    const p = Math.max(0, Math.min(Math.round(pos), Math.max(0, g.total - g.rows)));
    if (p >= g.history) {
      this.mode = 'live';
      this.term.scrollToLine(g.top.row + p - g.history);
    } else {
      this.mode = 'history';
      this.histTop = this.firstLine + p;
      void this.ensure(
        this.histTop - g.rows * PREFETCH_SCREENS,
        this.histTop + g.rows * (PREFETCH_SCREENS + 1),
        g.end,
      );
      if (Date.now() - this.alignedAt > 2000) void this.align();
    }
    this.refresh();
  }

  scrollBy(lines: number): void {
    this.refresh();
    this.scrollTo(this.latestState.pos + lines);
  }

  /** Scrolls by a wheel event, keeping the fraction of a row a trackpad's small deltas leave. */
  wheel(ev: Pick<WheelEvent, 'deltaY' | 'deltaMode'>): void {
    const lines = this.wheelRest + wheelLines(ev, this.rowHeight());
    const whole = Math.trunc(lines);
    this.wheelRest = lines - whole;
    if (whole !== 0) this.scrollBy(whole);
  }

  /** The first line retained. */
  jumpToStart(): void {
    if (!this.enabled) {
      this.term.scrollToTop();
      return;
    }
    this.scrollTo(0);
  }

  /** Back to xterm at its newest output. */
  toLive(): void {
    this.mode = 'live';
    this.highlight = -1;
    this.term.scrollToBottom();
    this.refresh();
  }

  /**
   * xterm's wheel events: past its top, the wheel scrolls into history (false: xterm
   * should not handle it). Near its top, history is fetched ahead.
   */
  onXtermWheel(ev: WheelEvent): boolean {
    if (!this.enabled || this.mode !== 'live' || this.term.buffer.active.type !== 'normal') {
      return true;
    }
    const g = this.geometry();
    const atTop = this.buffer.viewportY <= g.top.row;
    if (ev.deltaY < 0 && atTop && g.history > 0) {
      this.wheel(ev);
      return false;
    }
    this.prefetchNearTop();
    return true;
  }

  /** Starts lining up and fetching history once xterm is scrolled near its top. */
  prefetchNearTop(): void {
    if (!this.enabled || this.mode !== 'live') return;
    const b = this.buffer;
    const cursorRow = b.baseY + b.cursorY;
    let r0 = 0;
    while (r0 < cursorRow && b.getLine(r0)?.isWrapped) r0++;
    if (b.viewportY - r0 > this.term.rows * PREFETCH_SCREENS) return;
    const g = this.geometry();
    if (g.history <= 0 || b.viewportY - g.top.row > g.rows * PREFETCH_SCREENS) return;
    if (Date.now() - this.alignedAt > 2000) void this.align();
    void this.ensure(g.end - g.rows * (PREFETCH_SCREENS + 1), g.end, g.end);
  }

  /** Pixels per row, for wheel deltas. */
  rowHeight(): number {
    const screen = this.term.element?.querySelector('.xterm-screen') as HTMLElement | null;
    const h = screen?.clientHeight ?? 0;
    return h > 0 && this.term.rows > 0 ? h / this.term.rows : 16;
  }

  /** Fetches the chunks covering [from, to) not in memory, then evicts beyond the cap. */
  ensure(from: number, to: number, end = this.historyEnd()): Promise<void> {
    const lo = Math.max(this.firstLine, from);
    const hi = Math.min(end, to);
    const ids = chunksIn(lo, hi, this.cache.chunkLines);
    const gen = this.generation;
    const waits: Promise<void>[] = [];
    for (const id of ids) {
      if (this.cache.covers(id, lo, hi)) continue;
      let p = this.inflight.get(id);
      if (!p) {
        const start = Math.max(this.firstLine, id * this.cache.chunkLines);
        p = this.fetch({
          line: start,
          count: (id + 1) * this.cache.chunkLines - start,
          endLine: end,
        })
          .then((res) => {
            if (gen !== this.generation || res.error) return;
            this.firstLine = res.first_line;
            this.cache.put(res.line, res.lines ?? []);
          })
          .catch(() => undefined)
          .finally(() => {
            if (gen === this.generation) this.inflight.delete(id);
            this.cache.evict(new Set(this.keptChunks()));
            this.queueRefresh();
          });
        this.inflight.set(id, p);
      }
      waits.push(p);
    }
    this.cache.touch(ids);
    return Promise.all(waits).then(() => undefined);
  }

  /** Chunks the viewport and its prefetch margin need. */
  private keptChunks(): number[] {
    const s = this.latestState;
    const top = this.mode === 'history' ? this.histTop : this.firstLine + s.history;
    return chunksIn(
      top - s.rows * PREFETCH_SCREENS,
      top + s.rows * (PREFETCH_SCREENS + 1),
      this.cache.chunkLines,
    );
  }

  /** Lines up history's seam with xterm's first rows by their text. */
  align(): Promise<void> {
    if (!this.enabled) return Promise.resolve();
    if (this.aligning) return this.aligning;
    const top = this.xtermTop();
    const ours: string[] = [];
    const b = this.buffer;
    for (let r = top.row; r < b.length && ours.length < ALIGN_LINES; ) {
      let text = b.getLine(r)?.translateToString(true) ?? '';
      r++;
      while (r < b.length && b.getLine(r)?.isWrapped) {
        text += b.getLine(r)?.translateToString(true) ?? '';
        r++;
      }
      ours.push(normalizeForMatch(text));
    }
    if (ours.length > 1) ours.pop();
    const estimate = top.line;
    const guess = estimate + this.correction;
    const gen = this.generation;
    this.alignedAt = Date.now();
    this.aligning = this.fetch({
      line: Math.max(0, guess - ALIGN_WINDOW),
      count: 2 * ALIGN_WINDOW + ALIGN_LINES,
    })
      .then((res) => {
        if (gen !== this.generation || res.error) return;
        this.firstLine = res.first_line;
        const theirs = (res.lines ?? []).map((l) => normalizeForMatch(ansiText(l)));
        const at = alignLines(theirs, res.line, ours, guess);
        if (at !== null) this.correction = at - estimate;
      })
      .catch(() => undefined)
      .finally(() => {
        if (gen === this.generation) this.aligning = null;
        this.queueRefresh();
      });
    return this.aligning;
  }

  /** Searches the whole retained history on the worker; returns the number of matches. */
  async search(q: string): Promise<number> {
    this.query = q.trim();
    this.matches = [];
    if (!this.query || !this.enabled) return 0;
    const res = await this.fetch({ q: this.query });
    this.matches = res.matches ?? [];
    return this.matches.length;
  }

  get matchCount(): number {
    return this.matches.length;
  }

  /** Shows match i (0 is the oldest): in the history view or in xterm, centered. */
  async showMatch(i: number): Promise<void> {
    const line = this.matches[i];
    if (line === undefined) return;
    await this.align();
    const g = this.geometry();
    this.highlight = line;
    if (line < g.end) {
      this.scrollTo(line - this.firstLine - Math.floor(g.rows / 2));
      await this.ensure(this.histTop, this.histTop + g.rows);
      this.refresh();
      return;
    }
    const b = this.buffer;
    let n = g.end;
    let row = g.top.row;
    for (let r = g.top.row + 1; r < b.length && n < line; r++) {
      if (!b.getLine(r)?.isWrapped) {
        n++;
        row = r;
      }
    }
    this.mode = 'live';
    this.term.scrollToLine(Math.max(0, row - Math.floor(g.rows / 2)));
    const text = b.getLine(row)?.translateToString(true) ?? '';
    const col = text.toLowerCase().indexOf(this.query.toLowerCase());
    if (col >= 0) this.term.select(col, row, this.query.length);
    this.refresh();
  }

  /** The whole retained history as plain text, fetched in ranges. */
  async allText(): Promise<string> {
    if (!this.enabled) {
      this.term.selectAll();
      const s = this.term.getSelection();
      this.term.clearSelection();
      return s;
    }
    const out: string[] = [];
    let line = 0;
    for (let i = 0; i < 10_000; i++) {
      const res = await this.fetch({ line, count: 5000 });
      const lines = res.lines ?? [];
      if (res.error || lines.length === 0) break;
      for (const l of lines) out.push(ansiText(l));
      line = res.line + lines.length;
      if (line >= res.end_line) break;
    }
    return out.join('\n').replace(/\s+$/, '');
  }
}

/** What a scrollback find steps through: a pager's search and its matches. */
export type FindTarget = Pick<TerminalPager, 'search' | 'matchCount' | 'showMatch'>;

/**
 * Find in scrollback: Enter steps to the next older match (Shift+Enter newer). A query
 * counts as searched only once its search has answered, so a failed search is retried by
 * the next Enter instead of leaving find stuck on it.
 */
export class ScrollbackFinder {
  private searched = '';
  private index = -1;

  constructor(private readonly target: FindTarget) {}

  reset(): void {
    this.searched = '';
    this.index = -1;
  }

  /** Steps to the next match of q and returns the count label ('3/7', '0/0', or 'Failed'). */
  async step(q: string, newer: boolean): Promise<string> {
    try {
      if (q !== this.searched) {
        const n = await this.target.search(q);
        this.searched = q;
        this.index = n;
        if (n === 0) return '0/0';
      }
      const n = this.target.matchCount;
      if (n === 0) return '0/0';
      this.index = newer ? Math.min(n - 1, this.index + 1) : Math.max(0, this.index - 1);
      await this.target.showMatch(this.index);
      return `${n - this.index}/${n}`;
    } catch {
      this.reset();
      return 'Failed';
    }
  }
}

/** Rows a wheel event scrolls (fractional for pixel deltas). */
export function wheelLines(
  ev: Pick<WheelEvent, 'deltaY' | 'deltaMode'>,
  rowHeight: number,
): number {
  if (ev.deltaMode === 1) return ev.deltaY;
  if (ev.deltaMode === 2) return ev.deltaY * 24;
  return ev.deltaY / Math.max(1, rowHeight);
}
