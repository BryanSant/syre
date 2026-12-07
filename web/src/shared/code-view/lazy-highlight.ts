import { createSignal, type Accessor } from 'solid-js';
import type { ChunkState, ChunkTokenizer, HighlightToken } from '../../components/ui/shiki-highlight';

/** Lines per tokenized chunk. */
export const CHUNK_LINES = 200;
/** Lines of context a chunk whose predecessor is not tokenized guesses its state from. */
const CONTEXT_LINES = 40;
/** Past these a file is shown as plain text ("too large to highlight"). */
export const HIGHLIGHT_MAX_BYTES = 768 * 1024;
export const HIGHLIGHT_MAX_LINES = 30_000;

/** Whether text of this size is highlighted at all. */
export function highlightable(bytes: number, lines: number): boolean {
  return bytes <= HIGHLIGHT_MAX_BYTES && lines <= HIGHLIGHT_MAX_LINES;
}

/** The chunks covering lines [from, to] (inclusive, 0-based), clamped to the file. */
export function chunksFor(from: number, to: number, lineCount: number): number[] {
  if (lineCount <= 0 || to < 0) return [];
  const first = Math.max(0, Math.floor(from / CHUNK_LINES));
  const last = Math.min(Math.ceil(lineCount / CHUNK_LINES) - 1, Math.floor(Math.max(from, to) / CHUNK_LINES));
  const out: number[] = [];
  for (let c = first; c <= last; c++) out.push(c);
  return out;
}

/**
 * Syntax colors for a file's lines, tokenized a chunk at a time and only for the chunks
 * asked for (the ones the view shows), one chunk per task so the main thread stays free.
 * A chunk continues from its predecessor's grammar state when that one is done, else it
 * guesses the state from the lines above it. `version` changes whenever a chunk lands.
 */
export class LazyHighlighter {
  readonly version: Accessor<number>;
  private readonly bump: () => void;
  private readonly done = new Map<number, HighlightToken[][]>();
  private readonly states = new Map<number, ChunkState>();
  private readonly queued = new Set<number>();
  private queue: number[] = [];
  private timer: ReturnType<typeof setTimeout> | null = null;
  private disposed = false;

  constructor(
    private readonly lines: readonly string[],
    private readonly tokenize: ChunkTokenizer | null,
  ) {
    const [version, setVersion] = createSignal(0, { ownedWrite: true });
    this.version = version;
    this.bump = () => setVersion((v) => v + 1);
  }

  /** Whether this file is highlighted at all. */
  get active(): boolean {
    return this.tokenize !== null;
  }

  /** The tokens of line i once its chunk is tokenized (read `version` to track). */
  tokens(i: number): HighlightToken[] | undefined {
    return this.done.get(Math.floor(i / CHUNK_LINES))?.[i % CHUNK_LINES];
  }

  /** Asks for lines [from, to] (0-based, inclusive): their chunks are tokenized soon. */
  want(from: number, to: number): void {
    if (!this.tokenize || this.disposed) return;
    const chunks = chunksFor(from, to, this.lines.length).filter((c) => !this.done.has(c) && !this.queued.has(c));
    if (chunks.length === 0) return;
    for (const c of chunks) this.queued.add(c);
    // Newest asks first: the view's current window beats one scrolled past.
    this.queue = [...chunks, ...this.queue];
    this.schedule();
  }

  dispose(): void {
    this.disposed = true;
    if (this.timer) clearTimeout(this.timer);
    this.timer = null;
    this.queue = [];
  }

  private schedule(): void {
    if (this.timer || this.disposed) return;
    this.timer = setTimeout(() => {
      this.timer = null;
      this.step();
    }, 0);
  }

  private step(): void {
    const c = this.queue.shift();
    if (c === undefined || this.disposed || !this.tokenize) return;
    this.queued.delete(c);
    if (!this.done.has(c)) {
      const start = c * CHUNK_LINES;
      const code = this.lines.slice(start, start + CHUNK_LINES).join('\n');
      const prev = this.states.get(c - 1);
      const context = prev === undefined && c > 0 ? this.lines.slice(Math.max(0, start - CONTEXT_LINES), start).join('\n') : undefined;
      try {
        const res = this.tokenize(code, { state: prev, context });
        this.done.set(c, res.lines);
        this.states.set(c, res.state);
      } catch {
        this.done.set(c, this.lines.slice(start, start + CHUNK_LINES).map((l) => [{ content: l }]));
      }
      this.bump();
    }
    if (this.queue.length > 0) this.schedule();
  }
}
