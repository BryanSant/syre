import { For, Match, Show, Switch, createEffect, createMemo, createSignal, createUniqueId, onSettled } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { chunkTokenizer, type HighlightToken } from '../../components/ui/shiki-highlight';
import { createVirtualizer } from '../../components/ui/virtual-list';
import { Icon } from '../Icon';
import { LazyHighlighter, highlightable } from './lazy-highlight';
import {
  type DisplayRow,
  type IntraLine,
  type LineEdit,
  type SplitPair,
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
import './CodeView.css';

/** Every line row's height (px); the CSS's --cv-row. */
export const ROW_PX = 20;
const FOLD_PX = 24;
const WIDGET_PX = 96;
/** Past these the view shows no text at all, only how big it is. */
export const VIEW_MAX_BYTES = 8 * 1024 * 1024;
export const VIEW_MAX_LINES = 200_000;
/** Past this many lines on both sides together a diff is not computed. */
export const DIFF_MAX_LINES = 120_000;
/** Below this width side-by-side shows as unified. */
export const SPLIT_MIN_PX = 760;
/** Widest line (in characters) the horizontal extent allows for. */
const MAX_COLS = 2000;

export type CodeSide = 'old' | 'new';

/** Lines picked for a line action (a comment): 1-based, inclusive, on one side. */
export interface LineSelection {
  side: CodeSide;
  start: number;
  end: number;
}

/** Something shown under a line (a comment thread, a composer), virtualized with it. */
export interface CodeWidget {
  key: string;
  side: CodeSide;
  /** 1-based line of that side the widget is under. */
  line: number;
  render: () => JSX.Element;
}

/** What the gutter slot (blame) draws for one row. */
export interface GutterCell {
  /** The row's line on the new side (the file's line in file mode), 1-based; null for none. */
  line: number | null;
  /** The row is the first line row rendered (a label of a range started above shows here). */
  firstVisible: boolean;
}

export interface CodeViewHandle {
  /** Scrolls to a line of a side (expanding a fold that hides it) and puts the cursor there. */
  revealLine: (side: CodeSide, line: number) => boolean;
  nextChange: () => void;
  prevChange: () => void;
  focus: () => void;
}

export interface CodeViewProps {
  /** The file's text (file mode). Ignored when `before` is given. */
  text?: string;
  /** Diff mode: the old side's text ('' for an added file). */
  before?: string;
  /** Diff mode: the new side's text ('' for a deleted file). */
  after?: string;
  lang: string;
  theme?: 'dark' | 'light';
  /** Diff mode: side by side (shown unified when narrow). */
  split?: boolean;
  /** Diff mode: fold long unchanged runs. */
  foldUnchanged?: boolean;
  /** File mode: the number of the first line (a partial read). */
  firstLine?: number;
  /** 1-based line (new side) to highlight and scroll to; with endLine a range. */
  line?: number;
  endLine?: number;
  /** Accessible name of the scroll region. */
  label?: string;
  testId?: string;
  class?: string;
  /** A column before the line numbers (blame), as wide as `width` px. */
  gutter?: { width: number; cell: (c: GutterCell) => JSX.Element };
  /** Things shown under lines. */
  widgets?: readonly CodeWidget[];
  /** Makes lines pickable (the + button, `c`, Enter): called with the picked lines. */
  onLineAction?: (sel: LineSelection) => void;
  lineActionLabel?: string;
  /** Lines that carry a mark in the action column (lines with comments). */
  marked?: (side: CodeSide, line: number) => boolean;
  handleRef?: (h: CodeViewHandle) => void;
}

interface RowLines {
  old: number;
  new: number;
  oldOp: 'equal' | 'remove' | 'empty';
  newOp: 'equal' | 'add' | 'empty';
  /** Unified/file op of the row. */
  op: 'equal' | 'remove' | 'add';
}

type Item = DisplayRow | { kind: 'widget'; key: string; widget: CodeWidget };

function maxCols(lines: readonly string[]): number {
  let max = 0;
  for (const l of lines) {
    if (l.length > max) {
      max = l.length;
      if (max >= MAX_COLS) return MAX_COLS;
    }
  }
  return max;
}

function formatBytes(n: number): string {
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
  return `${(n / (1024 * 1024)).toFixed(1)} MB`;
}

function CodeText(props: { text: string; tokens?: HighlightToken[]; spans?: IntraLine['old']; side: CodeSide }) {
  const pieces = createMemo(() => markTokens(props.tokens ?? [{ content: props.text }], props.spans ?? []));
  return (
    <span class="sy-cv-code">
      <Show when={props.text.length > 0} fallback={' '}>
        <For each={pieces()} keyed={false}>
          {(p) => (
            <span
              style={{ color: p().color }}
              class={{ 'sy-cv-x': p().changed }}
              data-side={p().changed ? props.side : undefined}
            >
              {p().text}
            </span>
          )}
        </For>
      </Show>
    </span>
  );
}

/**
 * The one read-only code and diff view: virtualized (only the rows in view are in the
 * DOM, @tanstack/virtual-core), syntax colors tokenized lazily for the visible lines only
 * (Shiki, with a size cap past which the text is plain), unified and side-by-side diffs
 * (side-by-side collapses to unified when narrow), intra-line change marks, long lines
 * scrolling sideways, folds of unchanged runs, a gutter slot (blame), widgets under lines
 * (comments), and keyboard navigation: arrows/j/k move, Shift extends, PageUp/PageDown,
 * Home/End, n/p next and previous change, Enter/c the line action, Enter on a fold opens it.
 */
export function CodeView(props: CodeViewProps) {
  const uid = createUniqueId();
  let viewportEl: HTMLDivElement | undefined;
  let rootEl: HTMLDivElement | undefined;

  const [width, setWidth] = createSignal(0);
  const [expanded, setExpanded] = createSignal<ReadonlySet<number>>(new Set());
  const [cursor, setCursor] = createSignal(-1);
  const [anchor, setAnchor] = createSignal(-1);

  const isDiff = createMemo(() => props.before !== undefined);
  const firstLine = createMemo(() => Math.max(1, props.firstLine ?? 1));
  const split = createMemo(() => isDiff() && !!props.split && width() > 0 && width() >= SPLIT_MIN_PX);
  const mode = createMemo(() => (isDiff() ? (split() ? 'diff-split' : 'diff-unified') : 'file'));

  const newText = createMemo(() => (isDiff() ? (props.after ?? '') : (props.text ?? '')));
  const oldText = createMemo(() => (isDiff() ? (props.before ?? '') : ''));
  const bytes = createMemo(() => newText().length + oldText().length);
  const newLines = createMemo(() => (bytes() > VIEW_MAX_BYTES ? [] : splitLines(newText())));
  const oldLines = createMemo(() => (bytes() > VIEW_MAX_BYTES ? [] : splitLines(oldText())));

  /** Why nothing is shown, or '' when the text is. */
  const tooLarge = createMemo(() => {
    if (bytes() > VIEW_MAX_BYTES) return `This ${isDiff() ? 'change' : 'file'} is too large to show here (${formatBytes(bytes())}).`;
    if (newLines().length + oldLines().length > (isDiff() ? DIFF_MAX_LINES : VIEW_MAX_LINES)) {
      return `This ${isDiff() ? 'change' : 'file'} is too large to show here (${(newLines().length + oldLines().length).toLocaleString()} lines).`;
    }
    return '';
  });

  const diff = createMemo(() => (isDiff() && !tooLarge() ? diffLines(oldLines(), newLines()) : null));
  const edits = createMemo<LineEdit[]>(() => diff()?.edits ?? []);
  const pairs = createMemo<SplitPair[]>(() => (split() ? pairEdits(edits()) : []));
  const partners = createMemo(() => (isDiff() && !split() ? partnerEdits(edits()) : new Map<number, number>()));

  /** The underlying row count and each row's lines. */
  const rowCount = createMemo(() => {
    if (tooLarge()) return 0;
    if (!isDiff()) return newLines().length;
    return split() ? pairs().length : edits().length;
  });
  const rowLines = (i: number): RowLines => {
    if (!isDiff()) return { old: -1, new: i, oldOp: 'empty', newOp: 'equal', op: 'equal' };
    if (split()) {
      const p = pairs()[i];
      return { ...p, op: p.oldOp === 'remove' ? 'remove' : p.newOp === 'add' ? 'add' : 'equal' };
    }
    const e = edits()[i];
    return {
      old: e.old,
      new: e.new,
      oldOp: e.op === 'add' ? 'empty' : e.op === 'remove' ? 'remove' : 'equal',
      newOp: e.op === 'remove' ? 'empty' : e.op === 'add' ? 'add' : 'equal',
      op: e.op,
    };
  };
  const changed = (i: number) => {
    const r = rowLines(i);
    return r.oldOp !== 'equal' || r.newOp !== 'equal';
  };

  const widgetsAt = createMemo(() => {
    const m = new Map<string, CodeWidget[]>();
    for (const w of props.widgets ?? []) {
      const k = `${w.side}:${w.line}`;
      const list = m.get(k);
      if (list) list.push(w);
      else m.set(k, [w]);
    }
    return m;
  });

  /** Rows a widget hangs from never fold away. */
  const pinned = createMemo(() => {
    const set = new Set<number>();
    if (widgetsAt().size === 0) return set;
    const n = rowCount();
    for (let i = 0; i < n; i++) {
      const r = rowLines(i);
      if ((r.old >= 0 && widgetsAt().has(`old:${r.old + 1}`)) || (r.new >= 0 && widgetsAt().has(`new:${r.new + 1}`))) set.add(i);
    }
    return set;
  });

  const display = createMemo(() =>
    foldRows(rowCount(), (i) => changed(i) || pinned().has(i), isDiff() && !!props.foldUnchanged, expanded()),
  );

  const items = createMemo<Item[]>(() => {
    const rows = display();
    if (widgetsAt().size === 0) return rows;
    const out: Item[] = [];
    for (const r of rows) {
      out.push(r);
      if (r.kind !== 'line') continue;
      const l = rowLines(r.row);
      const ws = [
        ...(l.old >= 0 ? (widgetsAt().get(`old:${l.old + 1}`) ?? []) : []),
        ...(l.new >= 0 ? (widgetsAt().get(`new:${l.new + 1}`) ?? []) : []),
      ];
      for (const w of ws) out.push({ kind: 'widget', key: `w:${w.key}`, widget: w });
    }
    return out;
  });

  const hunks = createMemo(() => hunkStarts(display(), changed));

  // Intra-line spans, computed for the rows shown and kept until the diff changes.
  let intraCache = new Map<string, IntraLine | null>();
  createEffect(
    () => [edits(), split()] as const,
    () => {
      intraCache = new Map();
    },
  );
  const intraOf = (oldIdx: number, newIdx: number): IntraLine | null => {
    if (oldIdx < 0 || newIdx < 0) return null;
    const k = `${oldIdx}:${newIdx}`;
    let v = intraCache.get(k);
    if (v === undefined) {
      v = intraLine(oldLines()[oldIdx] ?? '', newLines()[newIdx] ?? '');
      intraCache.set(k, v);
    }
    return v;
  };
  /** The changed spans of a row's side, from the line it pairs with. */
  const spansOf = (row: number, side: CodeSide) => {
    const r = rowLines(row);
    if (split()) {
      if (r.oldOp !== 'remove' || r.newOp !== 'add') return undefined;
      return intraOf(r.old, r.new)?.[side];
    }
    if (r.op === 'equal') return undefined;
    const partner = partners().get(row);
    if (partner === undefined) return undefined;
    const p = edits()[partner];
    return r.op === 'remove' ? intraOf(r.old, p.new)?.old : intraOf(p.old, r.new)?.new;
  };

  // Lazy syntax colors: one highlighter per side, made once the grammar is loaded.
  const [newHl, setNewHl] = createSignal<LazyHighlighter | null>(null);
  const [oldHl, setOldHl] = createSignal<LazyHighlighter | null>(null);
  const highlightOff = createMemo(
    () => !tooLarge() && !highlightable(bytes(), newLines().length + oldLines().length),
  );
  createEffect(
    () => ({ lang: props.lang, theme: props.theme ?? 'dark', nl: newLines(), ol: oldLines(), off: highlightOff() || !!tooLarge() }),
    ({ lang, theme, nl, ol, off }) => {
      setNewHl(null);
      setOldHl(null);
      if (off) return;
      let live = true;
      let made: LazyHighlighter[] = [];
      void chunkTokenizer(lang, theme).then((tok) => {
        if (!live || !tok) return;
        const n = new LazyHighlighter(nl, tok);
        const o = new LazyHighlighter(ol, tok);
        made = [n, o];
        setNewHl(n);
        setOldHl(o);
      });
      return () => {
        live = false;
        for (const h of made) h.dispose();
      };
    },
  );

  // The scroll element once it is in the document (the virtualizer reads its window then).
  const [scrollEl, setScrollEl] = createSignal<HTMLDivElement | null>(null);
  createEffect(
    () => !!tooLarge(),
    () => {
      queueMicrotask(() => setScrollEl(viewportEl?.isConnected ? viewportEl : null));
    },
  );

  // Every change of the rows hands the virtualizer new options, so these closures read the
  // rows of their own recompute.
  const virt = createVirtualizer<HTMLDivElement, HTMLDivElement>(() => {
    const staticRows = items();
    const staticEl = scrollEl();
    return {
      count: staticRows.length,
      getScrollElement: () => staticEl,
      estimateSize: (i: number) => {
        const it = staticRows[i];
        return it?.kind === 'fold' ? FOLD_PX : it?.kind === 'widget' ? WIDGET_PX : ROW_PX;
      },
      getItemKey: (i: number) => staticRows[i]?.key ?? i,
      overscan: 24,
      initialRect: { width: 800, height: 600 },
    };
  });

  // Ask for the colors of the lines in view.
  createEffect(
    () => {
      const vis = virt.virtualItems();
      const list = items();
      let oMin = Infinity;
      let oMax = -1;
      let nMin = Infinity;
      let nMax = -1;
      for (const v of vis) {
        const it = list[v.index];
        if (it?.kind !== 'line') continue;
        const r = rowLines(it.row);
        if (r.old >= 0) {
          oMin = Math.min(oMin, r.old);
          oMax = Math.max(oMax, r.old);
        }
        if (r.new >= 0) {
          nMin = Math.min(nMin, r.new);
          nMax = Math.max(nMax, r.new);
        }
      }
      return { oMin, oMax, nMin, nMax, n: newHl(), o: oldHl() };
    },
    ({ oMin, oMax, nMin, nMax, n, o }) => {
      if (n && nMax >= 0) n.want(nMin, nMax);
      if (o && oMax >= 0) o.want(oMin, oMax);
    },
  );

  const [scrollTop, setScrollTop] = createSignal(0);
  const firstVisibleLine = createMemo(() => {
    const list = items();
    const top = scrollTop();
    for (const v of virt.virtualItems()) {
      if (v.end <= top) continue;
      if (list[v.index]?.kind === 'line') return v.index;
    }
    return -1;
  });

  const cols = createMemo(() => Math.max(maxCols(newLines()), maxCols(oldLines())));
  const gutterPx = () => props.gutter?.width ?? 0;
  const actionable = () => !!props.onLineAction;
  const innerMinWidth = createMemo(() => {
    const code = `${cols() + 2}ch`;
    switch (mode()) {
      case 'diff-split':
        return `calc(2 * (5.5rem + ${code}) + ${gutterPx()}px)`;
      case 'diff-unified':
        return `calc(${gutterPx()}px + 9rem + ${code})`;
      case 'file':
        return `calc(${gutterPx()}px + 4.5rem + ${code})`;
    }
  });

  const hlRange = createMemo(() => {
    const start = props.line;
    if (!start || start < 1) return null;
    const end = props.endLine && props.endLine >= start ? props.endLine : start;
    return { start, end };
  });
  /** A row's new-side line as the gutter and highlights count it (file mode: from firstLine). */
  const shownNew = (r: RowLines) => (r.new < 0 ? null : r.new + (isDiff() ? 1 : firstLine()));
  const shownOld = (r: RowLines) => (r.old < 0 ? null : r.old + 1);
  const isHl = (r: RowLines) => {
    const h = hlRange();
    const n = shownNew(r);
    return !!h && n !== null && n >= h.start && n <= h.end;
  };

  // --- cursor, selection, keyboard ---------------------------------------------------

  const selection = createMemo(() => {
    const c = cursor();
    const a = anchor() >= 0 ? anchor() : c;
    if (c < 0) return null;
    return { from: Math.min(a, c), to: Math.max(a, c) };
  });
  const inSelection = (index: number) => {
    const s = selection();
    return !!s && anchor() >= 0 && s.from !== s.to && index >= s.from && index <= s.to;
  };

  /** The lines of the rows from..to on the side the anchor row is on. */
  const pick = (from: number, to: number, preferSide?: CodeSide): LineSelection | null => {
    const list = items();
    const lines: { side: CodeSide; line: number }[] = [];
    for (let i = from; i <= to; i++) {
      const it = list[i];
      if (it?.kind !== 'line') continue;
      const r = rowLines(it.row);
      if (r.new >= 0) lines.push({ side: 'new', line: r.new + 1 });
      if (r.old >= 0 && r.oldOp === 'remove') lines.push({ side: 'old', line: r.old + 1 });
    }
    if (lines.length === 0) return null;
    const side = preferSide && lines.some((l) => l.side === preferSide) ? preferSide : lines[0].side;
    const nums = lines.filter((l) => l.side === side).map((l) => l.line);
    return { side, start: Math.min(...nums), end: Math.max(...nums) };
  };

  const act = (preferSide?: CodeSide) => {
    const s = selection();
    if (!s || !props.onLineAction) return;
    const sel = pick(anchor() >= 0 ? s.from : s.to, s.to, preferSide);
    if (sel) props.onLineAction(sel);
  };

  const moveTo = (index: number, extend: boolean) => {
    const n = items().length;
    if (n === 0) return;
    const next = Math.max(0, Math.min(n - 1, index));
    if (extend) {
      if (anchor() < 0) setAnchor(cursor() >= 0 ? cursor() : next);
    } else {
      setAnchor(-1);
    }
    setCursor(next);
    virt.scrollToIndex(next, { align: 'auto' });
  };

  const expandFold = (id: number) => {
    setExpanded((prev) => new Set([...prev, id]));
  };

  const pageRows = () => Math.max(1, Math.floor((viewportEl?.clientHeight ?? 400) / ROW_PX) - 2);

  const stepChange = (dir: 1 | -1) => {
    const hs = hunks();
    if (hs.length === 0) return;
    const c = cursor();
    const target = dir > 0 ? (hs.find((h) => h > c) ?? hs[0]) : ([...hs].reverse().find((h) => h < c) ?? hs[hs.length - 1]);
    setAnchor(-1);
    setCursor(target);
    virt.scrollToIndex(target, { align: 'center' });
  };

  const onKeyDown = (e: KeyboardEvent) => {
    if (e.target !== viewportEl) return;
    const c = cursor() < 0 ? Math.max(0, firstVisibleLine()) : cursor();
    const ctrl = e.ctrlKey || e.metaKey;
    switch (e.key) {
      case 'ArrowDown':
      case 'j':
        if (ctrl) moveTo(items().length - 1, e.shiftKey);
        else moveTo(cursor() < 0 ? c : c + 1, e.shiftKey);
        break;
      case 'ArrowUp':
      case 'k':
        if (ctrl) moveTo(0, e.shiftKey);
        else moveTo(cursor() < 0 ? c : c - 1, e.shiftKey);
        break;
      case 'PageDown':
        moveTo(c + pageRows(), e.shiftKey);
        break;
      case 'PageUp':
        moveTo(c - pageRows(), e.shiftKey);
        break;
      case 'Home':
        moveTo(0, e.shiftKey);
        break;
      case 'End':
        moveTo(items().length - 1, e.shiftKey);
        break;
      case 'n':
      case ']':
        if (ctrl || e.altKey) return;
        stepChange(1);
        break;
      case 'p':
      case '[':
        if (ctrl || e.altKey) return;
        stepChange(-1);
        break;
      case 'Escape':
        // Only a picked range is the view's to drop; else Escape is the dialog's.
        if (anchor() < 0) return;
        setAnchor(-1);
        break;
      case 'Enter':
      case ' ':
      case 'c': {
        const it = items()[c];
        if (it?.kind === 'fold' && e.key !== 'c') {
          expandFold(it.id);
          break;
        }
        if (!actionable() || (e.key === ' ' && !e.shiftKey)) return;
        if (cursor() < 0) setCursor(c);
        act();
        break;
      }
      default:
        return;
    }
    e.preventDefault();
  };

  /** Scrolls to a side's line; a fold hiding it opens first. */
  const revealLine = (side: CodeSide, line: number): boolean => {
    const n = rowCount();
    let target = -1;
    for (let i = 0; i < n; i++) {
      const r = rowLines(i);
      const v = side === 'new' ? shownNew(r) : shownOld(r);
      if (v === line) {
        target = i;
        break;
      }
    }
    if (target < 0) return false;
    const where = locateRow(display(), target);
    if (!where) return false;
    if ('fold' in where) expandFold(where.fold);
    queueMicrotask(() => landOn(target));
    return true;
  };

  /** Puts the cursor on the display row of underlying row `target` (after a fold opened). */
  function landOn(target: number) {
    const idx = items().findIndex((it) => it.kind === 'line' && it.row === target);
    if (idx < 0) return;
    setAnchor(-1);
    setCursor(idx);
    virt.scrollToIndex(idx, { align: 'center' });
  }

  onSettled(() => {
    props.handleRef?.({
      revealLine,
      nextChange: () => stepChange(1),
      prevChange: () => stepChange(-1),
      focus: () => viewportEl?.focus({ preventScroll: true }),
    });
    if (typeof ResizeObserver === 'undefined' || !rootEl) return;
    const ro = new ResizeObserver((entries) => {
      for (const en of entries) setWidth(en.contentRect.width);
    });
    ro.observe(rootEl);
    setWidth(rootEl.clientWidth);
    return () => ro.disconnect();
  });

  // Reset folds, cursor and selection when the text changes.
  createEffect(
    () => [newText(), oldText()] as const,
    () => {
      setExpanded(new Set<number>());
      setCursor(-1);
      setAnchor(-1);
    },
  );

  // Scroll the asked-for line into view once it is shown.
  createEffect(
    () => ({ h: hlRange(), n: rowCount() }),
    ({ h, n }) => {
      if (!h || n === 0) return;
      queueMicrotask(() => revealLine('new', h.start));
    },
  );

  /** What the cursor is on, for screen readers. */
  const cursorLabel = createMemo(() => {
    const it = items()[cursor()];
    if (!it) return '';
    if (it.kind === 'fold') return `${it.to - it.from} unchanged lines folded; Enter shows them`;
    if (it.kind === 'widget') return 'Comment';
    const r = rowLines(it.row);
    const n = shownNew(r);
    const o = shownOld(r);
    const what = r.op === 'add' ? 'added' : r.op === 'remove' ? 'removed' : '';
    return [n !== null ? `line ${n}` : `old line ${o}`, what].filter(Boolean).join(', ');
  });

  // --- rendering ---------------------------------------------------------------------

  const lineAction = (row: number, side: CodeSide, line: number | null, index: number) => (
    <span class="sy-cv-act">
      <Show
        when={actionable() && line !== null}
        fallback={<Show when={line !== null && props.marked?.(side, line)}><span class="sy-cv-mark" aria-hidden="true" /></Show>}
      >
        <button
          type="button"
          tabindex={-1}
          aria-label={`${props.lineActionLabel ?? 'Comment on'} ${side === 'old' ? 'old ' : ''}line ${line}`}
          data-testid="code-line-action"
          data-side={side}
          data-line={line ?? undefined}
          onClick={(e) => {
            e.stopPropagation();
            if (e.shiftKey && cursor() >= 0) {
              if (anchor() < 0) setAnchor(cursor());
              setCursor(index);
              const s = selection();
              if (s && props.onLineAction) {
                const sel = pick(s.from, s.to, side);
                if (sel) props.onLineAction(sel);
              }
              return;
            }
            setAnchor(-1);
            setCursor(index);
            if (line !== null) props.onLineAction?.({ side, start: line, end: line });
          }}
        >
          <Show when={props.marked?.(side, line ?? 0)} fallback={<Icon name="plus" size={10} />}>
            <Icon name="edit" size={10} />
          </Show>
        </button>
      </Show>
    </span>
  );

  const tokensOf = (side: CodeSide, idx: number) => {
    const h = side === 'new' ? newHl() : oldHl();
    if (!h) return undefined;
    h.version();
    return h.tokens(idx);
  };

  const gutterCell = (r: RowLines, index: number) => (
    <Show when={props.gutter}>
      {(g) => (
        <span class="shrink-0 overflow-hidden" style={{ width: `${g().width}px` }}>
          {g().cell({ line: shownNew(r), firstVisible: index === firstVisibleLine() })}
        </span>
      )}
    </Show>
  );

  const renderLine = (row: number, index: number) => {
    const r = () => rowLines(row);
    return (
      <Switch>
        <Match when={split()}>
          <div class="sy-cv-split" data-row={row}>
            <div class="sy-cv-half" data-op={r().oldOp === 'remove' ? 'remove' : r().oldOp === 'empty' ? 'empty' : undefined}>
              <span class="sy-cv-no">{shownOld(r()) ?? ''}</span>
              {lineAction(row, 'old', r().oldOp === 'remove' ? shownOld(r()) : null, index)}
              <span class="sy-cv-sign" aria-hidden="true">{r().oldOp === 'remove' ? '-' : ' '}</span>
              <Show when={r().old >= 0}>
                <CodeText
                  text={oldLines()[r().old] ?? ''}
                  tokens={tokensOf('old', r().old)}
                  spans={spansOf(row, 'old')}
                  side="old"
                />
              </Show>
            </div>
            <div class="sy-cv-half" data-op={r().newOp === 'add' ? 'add' : r().newOp === 'empty' ? 'empty' : undefined}>
              {gutterCell(r(), index)}
              <span class="sy-cv-no">{shownNew(r()) ?? ''}</span>
              {lineAction(row, 'new', shownNew(r()), index)}
              <span class="sy-cv-sign" aria-hidden="true">{r().newOp === 'add' ? '+' : ' '}</span>
              <Show when={r().new >= 0}>
                <CodeText
                  text={newLines()[r().new] ?? ''}
                  tokens={tokensOf('new', r().new)}
                  spans={spansOf(row, 'new')}
                  side="new"
                />
              </Show>
            </div>
          </div>
        </Match>
        <Match when={true}>
          <div class="sy-cv-row" data-op={r().op === 'equal' ? undefined : r().op} data-hl={isHl(r()) ? 'true' : undefined} data-line={shownNew(r()) ?? undefined}>
            <span class="sy-cv-sticky">
              {gutterCell(r(), index)}
              <Show when={isDiff()}>
                <span class="sy-cv-no">{shownOld(r()) ?? ''}</span>
              </Show>
              <span class="sy-cv-no">{shownNew(r()) ?? ''}</span>
            </span>
            {lineAction(row, r().op === 'remove' ? 'old' : 'new', r().op === 'remove' ? shownOld(r()) : shownNew(r()), index)}
            <Show when={isDiff()}>
              <span class="sy-cv-sign" aria-hidden="true">{r().op === 'add' ? '+' : r().op === 'remove' ? '-' : ' '}</span>
            </Show>
            <Show
              when={r().op === 'remove'}
              fallback={
                <CodeText
                  text={newLines()[r().new] ?? ''}
                  tokens={tokensOf('new', r().new)}
                  spans={spansOf(row, 'new')}
                  side="new"
                />
              }
            >
              <CodeText
                text={oldLines()[r().old] ?? ''}
                tokens={tokensOf('old', r().old)}
                spans={spansOf(row, 'old')}
                side="old"
              />
            </Show>
          </div>
        </Match>
      </Switch>
    );
  };

  return (
    <div
      ref={(el) => {
        rootEl = el;
      }}
      class={['sy-cv relative flex h-full w-full flex-col bg-[var(--sy-bg-canvas)] font-mono-ide fs-12 text-[var(--sy-text)]', props.class]}
      data-testid={props.testId ?? (isDiff() ? 'shiki-diff-view' : 'shiki-code-view')}
      data-shiki-mode={mode()}
    >
      <Show
        when={!tooLarge()}
        fallback={
          <div class="flex h-full items-center justify-center p-6 text-center fs-12.5 text-[var(--sy-text-secondary)]" role="status" data-testid="code-view-too-large">
            {tooLarge()}
          </div>
        }
      >
        <Show when={highlightOff() || diff()?.approximate}>
          <div class="flex shrink-0 items-center gap-1.5 border-b border-[var(--sy-hairline)] bg-[var(--sy-surface-1)] px-3 py-1 fs-11 text-[var(--sy-amber)]" role="note" data-testid="code-view-note">
            <Icon name="info" size={11} />
            <Show when={highlightOff()}>
              <span>Too large to highlight: shown as plain text.</span>
            </Show>
            <Show when={diff()?.approximate}>
              <span>Too many changes to align line by line: the changed middle is shown as replaced.</span>
            </Show>
          </div>
        </Show>
        <div
          ref={(el) => {
            viewportEl = el;
          }}
          class="sy-cv-viewport min-h-0 w-full flex-1 overflow-auto select-text outline-none"
          tabindex={0}
          role="region"
          aria-label={props.label ?? (isDiff() ? 'Diff' : 'Source code')}
          aria-describedby={`${uid}-help`}
          data-testid="code-view-viewport"
          onKeyDown={onKeyDown}
          onScroll={(e) => setScrollTop(e.currentTarget.scrollTop)}
        >
          <div class="relative py-1" style={{ height: `${virt.totalSize() + 8}px`, 'min-width': innerMinWidth() }}>
            <For each={virt.virtualItems()} keyed={(v) => v.key}>
              {(v) => {
                const it = () => items()[v().index];
                return (
                  <div
                    data-index={v().index}
                    ref={(el) => queueMicrotask(() => virt.measureElement(el))}
                    class="absolute left-0 w-full"
                    style={{ transform: `translateY(${v().start}px)` }}
                    data-cursor={cursor() === v().index ? 'true' : undefined}
                    data-selected={inSelection(v().index) ? 'true' : undefined}
                  >
                    <Switch>
                      <Match when={(() => { const x = it(); return x?.kind === 'line' ? x : undefined; })()}>
                        {(line) => (
                          <div
                            class="contents"
                            onClick={(e) => {
                              if (e.shiftKey && cursor() >= 0) {
                                if (anchor() < 0) setAnchor(cursor());
                              } else {
                                setAnchor(-1);
                              }
                              setCursor(v().index);
                            }}
                          >
                            <div
                              class={{
                                'outline outline-1 -outline-offset-1 outline-[var(--sy-blue)]': cursor() === v().index,
                                'bg-[var(--sy-blue-soft)]': inSelection(v().index),
                              }}
                            >
                              {renderLine(line().row, v().index)}
                            </div>
                          </div>
                        )}
                      </Match>
                      <Match when={(() => { const x = it(); return x?.kind === 'fold' ? x : undefined; })()}>
                        {(f) => (
                          <button
                            type="button"
                            tabindex={-1}
                            class="sy-cv-fold flex w-full items-center justify-center gap-2 border-y border-[var(--sy-hairline)] bg-[var(--sy-surface-1)] px-3 fs-11 text-[var(--sy-text-muted)] hover:bg-[var(--sy-raised)] hover:text-[var(--sy-text)] cursor-pointer"
                            data-testid="code-view-fold"
                            onClick={() => expandFold(f().id)}
                          >
                            <Icon name="chevron-down" size={11} />
                            Show {f().to - f().from} unchanged lines
                          </button>
                        )}
                      </Match>
                      <Match when={(() => { const x = it(); return x?.kind === 'widget' ? x : undefined; })()}>
                        {(w) => (
                          <div class="sticky left-0 font-sans" style={{ width: rootEl ? `${Math.max(320, width())}px` : '100%' }}>
                            {w().widget.render()}
                          </div>
                        )}
                      </Match>
                    </Switch>
                  </div>
                );
              }}
            </For>
          </div>
        </div>
        <span id={`${uid}-help`} class="sy-sr-only">
          Arrow keys move between lines, n and p go to the next and previous change
          {actionable() ? ', c or Enter comments on the line, Shift with arrows picks several lines' : ''}.
        </span>
        <span class="sy-sr-only" aria-live="polite" data-testid="code-view-cursor">
          {cursorLabel()}
        </span>
      </Show>
    </div>
  );
}

export default CodeView;
