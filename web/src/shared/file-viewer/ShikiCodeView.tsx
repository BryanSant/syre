import { For, Loading, Match, Show, Switch, createEffect, createMemo, createSignal } from 'solid-js';
import {
  highlightCodeLines,
  type HighlightToken,
  type SupportedLang,
} from '../../components/ui/shiki-highlight';

export interface ShikiCodeViewProps {
  /** Primary file contents (or modified side when `original` is provided). */
  code: string;
  /** When provided, renders a line-level diff of `original` → `code`. */
  original?: string;
  /** Language ID or alias (mapped by `normalizeShikiLang`). */
  lang: SupportedLang;
  /** In diff mode: render side-by-side columns instead of unified diff. */
  split?: boolean;
  /** 1-based line number to highlight and scroll into view. */
  line?: number;
  /** Optional 1-based inclusive end line for range highlighting. */
  endLine?: number;
  /** 1-based starting line number (for partial file reads). Default: 1. */
  firstLine?: number;
  /** Collapse long unchanged regions in diffs into expandable hunks. */
  foldUnchanged?: boolean;
  /** Syntax theme. Default: `'dark'`. */
  theme?: 'dark' | 'light';
  /** Optional `data-testid` on the root scroll viewport. */
  testId?: string;
  class?: string;
}

type DiffOp = 'equal' | 'remove' | 'add';

interface DiffRow {
  op: DiffOp;
  oldLine: number | null;
  newLine: number | null;
  tokens: HighlightToken[];
}

interface SplitRow {
  kind: 'pair';
  leftLine: number | null;
  leftTokens: HighlightToken[] | null;
  leftOp: 'equal' | 'remove' | 'empty';
  rightLine: number | null;
  rightTokens: HighlightToken[] | null;
  rightOp: 'equal' | 'add' | 'empty';
}

type DisplayDiffItem =
  | { kind: 'row'; row: DiffRow }
  | { kind: 'fold'; id: number; count: number; rows: DiffRow[] };

type DisplaySplitItem =
  | { kind: 'pair'; row: SplitRow }
  | { kind: 'fold'; id: number; count: number; rows: SplitRow[] };

const MAX_LCS_CELLS = 2_000_000;
const DIFF_CONTEXT_LINES = 3;
const MIN_FOLD_LINES = 8;

function splitLines(text: string): string[] {
  if (text === '') return [];
  return text.split(/\r?\n/);
}

/**
 * Computes a clean line-level diff (`equal`, `remove`, `add`) between `oldLines` and `newLines`.
 * Trims common prefix/suffix first, uses exact DP LCS within a bounded cell budget, and
 * falls back to a linear resynchronizing hunk diff for very large files.
 */
function computeLineDiff(
  oldLines: readonly string[],
  newLines: readonly string[],
  oldTokens: readonly HighlightToken[][],
  newTokens: readonly HighlightToken[][],
): DiffRow[] {
  let prefix = 0;
  const minLen = Math.min(oldLines.length, newLines.length);
  while (prefix < minLen && oldLines[prefix] === newLines[prefix]) {
    prefix++;
  }

  let suffix = 0;
  while (
    suffix < minLen - prefix &&
    oldLines[oldLines.length - 1 - suffix] === newLines[newLines.length - 1 - suffix]
  ) {
    suffix++;
  }

  const rows: DiffRow[] = [];
  const tokOf = (arr: readonly HighlightToken[][], idx: number, fallback: string): HighlightToken[] =>
    arr[idx] ?? [{ content: fallback }];

  for (let i = 0; i < prefix; i++) {
    rows.push({
      op: 'equal',
      oldLine: i + 1,
      newLine: i + 1,
      tokens: tokOf(newTokens, i, newLines[i]),
    });
  }

  const aStart = prefix;
  const aEnd = oldLines.length - suffix;
  const bStart = prefix;
  const bEnd = newLines.length - suffix;
  const m = aEnd - aStart;
  const n = bEnd - bStart;

  if (m === 0) {
    for (let j = bStart; j < bEnd; j++) {
      rows.push({
        op: 'add',
        oldLine: null,
        newLine: j + 1,
        tokens: tokOf(newTokens, j, newLines[j]),
      });
    }
  } else if (n === 0) {
    for (let i = aStart; i < aEnd; i++) {
      rows.push({
        op: 'remove',
        oldLine: i + 1,
        newLine: null,
        tokens: tokOf(oldTokens, i, oldLines[i]),
      });
    }
  } else if (m * n <= MAX_LCS_CELLS) {
    // Bottom-up LCS table over the trimmed middle slice.
    const cols = n + 1;
    const dp = new Int32Array((m + 1) * cols);
    for (let i = m - 1; i >= 0; i--) {
      const aLine = oldLines[aStart + i];
      const rowOff = i * cols;
      const nextOff = (i + 1) * cols;
      for (let j = n - 1; j >= 0; j--) {
        if (aLine === newLines[bStart + j]) {
          dp[rowOff + j] = dp[nextOff + j + 1] + 1;
        } else {
          const down = dp[nextOff + j];
          const right = dp[rowOff + j + 1];
          dp[rowOff + j] = down >= right ? down : right;
        }
      }
    }
    let i = 0;
    let j = 0;
    while (i < m && j < n) {
      if (oldLines[aStart + i] === newLines[bStart + j]) {
        rows.push({
          op: 'equal',
          oldLine: aStart + i + 1,
          newLine: bStart + j + 1,
          tokens: tokOf(newTokens, bStart + j, newLines[bStart + j]),
        });
        i++;
        j++;
      } else if (dp[(i + 1) * cols + j] >= dp[i * cols + j + 1]) {
        rows.push({
          op: 'remove',
          oldLine: aStart + i + 1,
          newLine: null,
          tokens: tokOf(oldTokens, aStart + i, oldLines[aStart + i]),
        });
        i++;
      } else {
        rows.push({
          op: 'add',
          oldLine: null,
          newLine: bStart + j + 1,
          tokens: tokOf(newTokens, bStart + j, newLines[bStart + j]),
        });
        j++;
      }
    }
    while (i < m) {
      rows.push({
        op: 'remove',
        oldLine: aStart + i + 1,
        newLine: null,
        tokens: tokOf(oldTokens, aStart + i, oldLines[aStart + i]),
      });
      i++;
    }
    while (j < n) {
      rows.push({
        op: 'add',
        oldLine: null,
        newLine: bStart + j + 1,
        tokens: tokOf(newTokens, bStart + j, newLines[bStart + j]),
      });
      j++;
    }
  } else {
    // Large-file bounded lookahead fallback so huge files stay responsive.
    let i = aStart;
    let j = bStart;
    const lookahead = 64;
    while (i < aEnd && j < bEnd) {
      if (oldLines[i] === newLines[j]) {
        rows.push({
          op: 'equal',
          oldLine: i + 1,
          newLine: j + 1,
          tokens: tokOf(newTokens, j, newLines[j]),
        });
        i++;
        j++;
        continue;
      }
      let foundA = -1;
      let foundB = -1;
      for (let d = 1; d <= lookahead; d++) {
        if (i + d < aEnd && oldLines[i + d] === newLines[j]) {
          foundA = i + d;
          break;
        }
        if (j + d < bEnd && oldLines[i] === newLines[j + d]) {
          foundB = j + d;
          break;
        }
      }
      if (foundA !== -1) {
        while (i < foundA) {
          rows.push({
            op: 'remove',
            oldLine: i + 1,
            newLine: null,
            tokens: tokOf(oldTokens, i, oldLines[i]),
          });
          i++;
        }
      } else if (foundB !== -1) {
        while (j < foundB) {
          rows.push({
            op: 'add',
            oldLine: null,
            newLine: j + 1,
            tokens: tokOf(newTokens, j, newLines[j]),
          });
          j++;
        }
      } else {
        rows.push({
          op: 'remove',
          oldLine: i + 1,
          newLine: null,
          tokens: tokOf(oldTokens, i, oldLines[i]),
        });
        rows.push({
          op: 'add',
          oldLine: null,
          newLine: j + 1,
          tokens: tokOf(newTokens, j, newLines[j]),
        });
        i++;
        j++;
      }
    }
    while (i < aEnd) {
      rows.push({
        op: 'remove',
        oldLine: i + 1,
        newLine: null,
        tokens: tokOf(oldTokens, i, oldLines[i]),
      });
      i++;
    }
    while (j < bEnd) {
      rows.push({
        op: 'add',
        oldLine: null,
        newLine: j + 1,
        tokens: tokOf(newTokens, j, newLines[j]),
      });
      j++;
    }
  }

  for (let k = 0; k < suffix; k++) {
    const oi = oldLines.length - suffix + k;
    const ni = newLines.length - suffix + k;
    rows.push({
      op: 'equal',
      oldLine: oi + 1,
      newLine: ni + 1,
      tokens: tokOf(newTokens, ni, newLines[ni]),
    });
  }

  return rows;
}

function toSplitRows(diffRows: readonly DiffRow[]): SplitRow[] {
  const out: SplitRow[] = [];
  let i = 0;
  while (i < diffRows.length) {
    const cur = diffRows[i];
    if (cur.op === 'equal') {
      out.push({
        kind: 'pair',
        leftLine: cur.oldLine,
        leftTokens: cur.tokens,
        leftOp: 'equal',
        rightLine: cur.newLine,
        rightTokens: cur.tokens,
        rightOp: 'equal',
      });
      i++;
      continue;
    }
    const removes: DiffRow[] = [];
    const adds: DiffRow[] = [];
    while (i < diffRows.length && diffRows[i].op !== 'equal') {
      if (diffRows[i].op === 'remove') removes.push(diffRows[i]);
      else adds.push(diffRows[i]);
      i++;
    }
    const len = Math.max(removes.length, adds.length);
    for (let k = 0; k < len; k++) {
      const rem = removes[k];
      const add = adds[k];
      out.push({
        kind: 'pair',
        leftLine: rem ? rem.oldLine : null,
        leftTokens: rem ? rem.tokens : null,
        leftOp: rem ? 'remove' : 'empty',
        rightLine: add ? add.newLine : null,
        rightTokens: add ? add.tokens : null,
        rightOp: add ? 'add' : 'empty',
      });
    }
  }
  return out;
}

function foldUnified(
  rows: readonly DiffRow[],
  fold: boolean,
  expanded: ReadonlySet<number>,
): DisplayDiffItem[] {
  if (!fold || rows.length === 0) {
    return rows.map((row) => ({ kind: 'row', row }));
  }
  const hasChange = rows.some((r) => r.op !== 'equal');
  if (!hasChange) {
    return rows.map((row) => ({ kind: 'row', row }));
  }

  const out: DisplayDiffItem[] = [];
  let foldId = 0;
  let i = 0;
  while (i < rows.length) {
    if (rows[i].op !== 'equal') {
      out.push({ kind: 'row', row: rows[i] });
      i++;
      continue;
    }
    const start = i;
    while (i < rows.length && rows[i].op === 'equal') i++;
    const end = i;
    const isStart = start === 0;
    const isEnd = end === rows.length;
    const keepHead = isStart ? 0 : DIFF_CONTEXT_LINES;
    const keepTail = isEnd ? 0 : DIFF_CONTEXT_LINES;
    const hiddenCount = end - start - keepHead - keepTail;

    if (hiddenCount < MIN_FOLD_LINES) {
      for (let k = start; k < end; k++) out.push({ kind: 'row', row: rows[k] });
      continue;
    }

    for (let k = start; k < start + keepHead; k++) out.push({ kind: 'row', row: rows[k] });
    const id = foldId++;
    const hidden = rows.slice(start + keepHead, end - keepTail);
    if (expanded.has(id)) {
      for (const r of hidden) out.push({ kind: 'row', row: r });
    } else {
      out.push({ kind: 'fold', id, count: hidden.length, rows: hidden });
    }
    for (let k = end - keepTail; k < end; k++) out.push({ kind: 'row', row: rows[k] });
  }
  return out;
}

function foldSplit(
  rows: readonly SplitRow[],
  fold: boolean,
  expanded: ReadonlySet<number>,
): DisplaySplitItem[] {
  if (!fold || rows.length === 0) {
    return rows.map((row) => ({ kind: 'pair', row }));
  }
  const hasChange = rows.some((r) => r.leftOp !== 'equal' || r.rightOp !== 'equal');
  if (!hasChange) {
    return rows.map((row) => ({ kind: 'pair', row }));
  }

  const out: DisplaySplitItem[] = [];
  let foldId = 0;
  let i = 0;
  while (i < rows.length) {
    const isEq = rows[i].leftOp === 'equal' && rows[i].rightOp === 'equal';
    if (!isEq) {
      out.push({ kind: 'pair', row: rows[i] });
      i++;
      continue;
    }
    const start = i;
    while (i < rows.length && rows[i].leftOp === 'equal' && rows[i].rightOp === 'equal') i++;
    const end = i;
    const isStart = start === 0;
    const isEnd = end === rows.length;
    const keepHead = isStart ? 0 : DIFF_CONTEXT_LINES;
    const keepTail = isEnd ? 0 : DIFF_CONTEXT_LINES;
    const hiddenCount = end - start - keepHead - keepTail;

    if (hiddenCount < MIN_FOLD_LINES) {
      for (let k = start; k < end; k++) out.push({ kind: 'pair', row: rows[k] });
      continue;
    }

    for (let k = start; k < start + keepHead; k++) out.push({ kind: 'pair', row: rows[k] });
    const id = foldId++;
    const hidden = rows.slice(start + keepHead, end - keepTail);
    if (expanded.has(id)) {
      for (const r of hidden) out.push({ kind: 'pair', row: r });
    } else {
      out.push({ kind: 'fold', id, count: hidden.length, rows: hidden });
    }
    for (let k = end - keepTail; k < end; k++) out.push({ kind: 'pair', row: rows[k] });
  }
  return out;
}

function TokenSpanList(props: { tokens: readonly HighlightToken[] }) {
  return (
    <Show when={props.tokens.length > 0} fallback={'\u00a0'}>
      <For each={props.tokens}>
        {(tok) => <span style={{ color: tok.color }}>{tok.content}</span>}
      </For>
    </Show>
  );
}

/**
 * Read-only syntax-highlighted code and diff viewer powered by lazy Shiki (JS engine, zero Monaco).
 * Supports single-file view with line-range highlighting + scroll-to-line, plus unified and
 * side-by-side diffs with optional unchanged-hunk folding.
 */
export function ShikiCodeView(props: ShikiCodeViewProps) {
  let containerEl: HTMLDivElement | undefined;
  const [expandedFolds, setExpandedFolds] = createSignal<ReadonlySet<number>>(new Set());

  const theme = createMemo<'dark' | 'light'>(() => props.theme ?? 'dark');
  const isDiff = createMemo(() => props.original !== undefined);
  const firstLine = createMemo(() => Math.max(1, props.firstLine ?? 1));

  // Reset expanded folds when the diff inputs change.
  createEffect(
    () => ({ code: props.code, original: props.original }),
    () => {
      setExpandedFolds(new Set<number>());
    },
  );

  // Lazy async Shiki tokenization inside Solid 2.0 createMemo (consumed under <Loading>).
  const highlighted = createMemo(async () => {
    const lang = props.lang;
    const t = theme();
    const code = props.code;
    const original = props.original;
    if (original !== undefined) {
      const [origTokens, modTokens] = await Promise.all([
        highlightCodeLines(original, lang, t),
        highlightCodeLines(code, lang, t),
      ]);
      const diffRows = computeLineDiff(splitLines(original), splitLines(code), origTokens, modTokens);
      return { kind: 'diff' as const, diffRows, splitRows: toSplitRows(diffRows) };
    }
    const lines = await highlightCodeLines(code, lang, t);
    return { kind: 'file' as const, lines };
  });

  const expandFold = (id: number) => {
    setExpandedFolds((prev) => {
      const next = new Set(prev);
      next.add(id);
      return next;
    });
  };

  const isHighlightedLine = (lineNum: number): boolean => {
    const start = props.line;
    if (!start || start < 1) return false;
    const end = props.endLine && props.endLine >= start ? props.endLine : start;
    return lineNum >= start && lineNum <= end;
  };

  // Scroll the requested target line into view once rendered.
  createEffect(
    () => ({ line: props.line, code: props.code, diff: isDiff() }),
    ({ line, diff }) => {
      if (!line || line < 1 || diff) return;
      const scroll = () => {
        const el = containerEl?.querySelector<HTMLElement>(`[data-line="${line}"]`);
        if (el && typeof el.scrollIntoView === 'function') {
          el.scrollIntoView({ block: 'center' });
        }
      };
      const raf = typeof requestAnimationFrame === 'function' ? requestAnimationFrame(scroll) : null;
      if (raf === null) queueMicrotask(scroll);
      return () => {
        if (raf !== null && typeof cancelAnimationFrame === 'function') cancelAnimationFrame(raf);
      };
    },
  );

  return (
    <div
      ref={(el) => {
        containerEl = el;
      }}
      data-testid={props.testId ?? (isDiff() ? 'shiki-diff-view' : 'shiki-code-view')}
      data-shiki-mode={isDiff() ? (props.split ? 'diff-split' : 'diff-unified') : 'file'}
      class={[
        'h-full w-full overflow-auto bg-[var(--sy-bg-canvas)] font-mono-ide fs-12 leading-[1.55] text-[var(--sy-text)] select-text',
        props.class,
      ]}
    >
      <Loading
        fallback={
          <div class="flex h-full items-center justify-center p-6 fs-12 text-[var(--sy-text-muted)]" role="status">
            Highlighting…
          </div>
        }
      >
        <Switch>
          <Match when={(() => { const h = highlighted(); return h.kind === 'file' ? h : undefined; })()}>
            {(res) => (
              <div class="min-w-fit py-2" role="region" aria-label="Source code">
                <For each={res().lines}>
                  {(lineTokens, idx) => {
                    const lineNum = () => firstLine() + idx();
                    return (
                      <div
                        data-line={lineNum()}
                        class={[
                          'flex items-baseline px-3 hover:bg-white/[0.025]',
                          {
                            'bg-[var(--sy-blue-soft)]': isHighlightedLine(lineNum()),
                          },
                        ]}
                      >
                        <span
                          aria-hidden="true"
                          class="w-12 shrink-0 select-none pr-4 text-right text-[var(--sy-text-muted)] tabular-nums"
                        >
                          {lineNum()}
                        </span>
                        <span class="min-w-0 flex-1 whitespace-pre">
                          <TokenSpanList tokens={lineTokens} />
                        </span>
                      </div>
                    );
                  }}
                </For>
              </div>
            )}
          </Match>

          <Match when={(() => { const h = highlighted(); return h.kind === 'diff' && props.split ? h : undefined; })()}>
            {(res) => {
              const items = createMemo(() =>
                foldSplit(
                  res().splitRows,
                  !!props.foldUnchanged,
                  expandedFolds(),
                ),
              );
              return (
                <div class="min-w-fit py-1" role="region" aria-label="Side-by-side diff">
                  <For each={items()}>
                    {(item) => (
                      <Show
                        when={item.kind === 'pair' ? item.row : undefined}
                        fallback={
                          <Show when={item.kind === 'fold' ? item : undefined}>
                            {(f) => (
                              <button
                                type="button"
                                class="flex w-full items-center justify-center gap-2 border-y border-[var(--sy-hairline)] bg-[var(--sy-surface-1)] px-3 py-1 fs-11 text-[var(--sy-text-muted)] hover:bg-[var(--sy-raised)] hover:text-[var(--sy-text)] cursor-pointer"
                                onClick={() => expandFold(f().id)}
                              >
                                Show {f().count} unchanged lines
                              </button>
                            )}
                          </Show>
                        }
                      >
                        {(pair) => (
                          <div class="grid grid-cols-2 divide-x divide-[var(--sy-hairline)]">
                            <div
                              class={[
                                'flex min-w-0 items-baseline px-2',
                                {
                                  'bg-[var(--sy-red-soft)]': pair().leftOp === 'remove',
                                  'bg-white/[0.015]': pair().leftOp === 'empty',
                                },
                              ]}
                            >
                              <span
                                aria-hidden="true"
                                class="w-10 shrink-0 select-none pr-2 text-right text-[var(--sy-text-muted)] tabular-nums"
                              >
                                {pair().leftLine ?? ''}
                              </span>
                              <span
                                aria-hidden="true"
                                class={[
                                  'w-4 shrink-0 select-none text-center',
                                  { 'text-[var(--sy-red)]': pair().leftOp === 'remove' },
                                ]}
                              >
                                {pair().leftOp === 'remove' ? '-' : ' '}
                              </span>
                              <span class="min-w-0 flex-1 whitespace-pre overflow-x-clip">
                                <Show when={pair().leftTokens} fallback={'\u00a0'}>
                                  {(toks) => <TokenSpanList tokens={toks()} />}
                                </Show>
                              </span>
                            </div>

                            <div
                              class={[
                                'flex min-w-0 items-baseline px-2',
                                {
                                  'bg-[var(--sy-green-soft)]': pair().rightOp === 'add',
                                  'bg-white/[0.015]': pair().rightOp === 'empty',
                                },
                              ]}
                            >
                              <span
                                aria-hidden="true"
                                class="w-10 shrink-0 select-none pr-2 text-right text-[var(--sy-text-muted)] tabular-nums"
                              >
                                {pair().rightLine ?? ''}
                              </span>
                              <span
                                aria-hidden="true"
                                class={[
                                  'w-4 shrink-0 select-none text-center',
                                  { 'text-[var(--sy-green)]': pair().rightOp === 'add' },
                                ]}
                              >
                                {pair().rightOp === 'add' ? '+' : ' '}
                              </span>
                              <span class="min-w-0 flex-1 whitespace-pre overflow-x-clip">
                                <Show when={pair().rightTokens} fallback={'\u00a0'}>
                                  {(toks) => <TokenSpanList tokens={toks()} />}
                                </Show>
                              </span>
                            </div>
                          </div>
                        )}
                      </Show>
                    )}
                  </For>
                </div>
              );
            }}
          </Match>

          <Match when={(() => { const h = highlighted(); return h.kind === 'diff' ? h : undefined; })()}>
            {(res) => {
              const items = createMemo(() =>
                foldUnified(
                  res().diffRows,
                  !!props.foldUnchanged,
                  expandedFolds(),
                ),
              );
              return (
                <div class="min-w-fit py-1" role="region" aria-label="Unified diff">
                  <For each={items()}>
                    {(item) => (
                      <Show
                        when={item.kind === 'row' ? item.row : undefined}
                        fallback={
                          <Show when={item.kind === 'fold' ? item : undefined}>
                            {(f) => (
                              <button
                                type="button"
                                class="flex w-full items-center justify-center gap-2 border-y border-[var(--sy-hairline)] bg-[var(--sy-surface-1)] px-3 py-1 fs-11 text-[var(--sy-text-muted)] hover:bg-[var(--sy-raised)] hover:text-[var(--sy-text)] cursor-pointer"
                                onClick={() => expandFold(f().id)}
                              >
                                Show {f().count} unchanged lines
                              </button>
                            )}
                          </Show>
                        }
                      >
                        {(row) => (
                          <div
                            data-diff-op={row().op}
                            class={[
                              'flex items-baseline px-2',
                              {
                                'bg-[var(--sy-green-soft)]': row().op === 'add',
                                'bg-[var(--sy-red-soft)]': row().op === 'remove',
                                'hover:bg-white/[0.025]': row().op === 'equal',
                              },
                            ]}
                          >
                            <span
                              aria-hidden="true"
                              class="w-10 shrink-0 select-none pr-2 text-right text-[var(--sy-text-muted)] tabular-nums"
                            >
                              {row().oldLine ?? ''}
                            </span>
                            <span
                              aria-hidden="true"
                              class="w-10 shrink-0 select-none pr-2 text-right text-[var(--sy-text-muted)] tabular-nums"
                            >
                              {row().newLine ?? ''}
                            </span>
                            <span
                              aria-hidden="true"
                              class={[
                                'w-4 shrink-0 select-none text-center',
                                {
                                  'text-[var(--sy-green)]': row().op === 'add',
                                  'text-[var(--sy-red)]': row().op === 'remove',
                                  'text-[var(--sy-text-muted)]': row().op === 'equal',
                                },
                              ]}
                            >
                              {row().op === 'add' ? '+' : row().op === 'remove' ? '-' : ' '}
                            </span>
                            <span class="min-w-0 flex-1 whitespace-pre">
                              <TokenSpanList tokens={row().tokens} />
                            </span>
                          </div>
                        )}
                      </Show>
                    )}
                  </For>
                </div>
              );
            }}
          </Match>
        </Switch>
      </Loading>
    </div>
  );
}

export default ShikiCodeView;
