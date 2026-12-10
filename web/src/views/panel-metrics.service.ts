import { createMemo, createSignal, getOwner, onCleanup, type Accessor } from 'solid-js';

export interface TextMeasureSpec {
  /** Base font size in desktop px (multiplied by the active `--sy-fs` scale). */
  size: number;
  weight?: number | string;
  /** `'sans'` uses the computed document font; `'mono'` uses the IDE monospace stack. */
  family?: 'sans' | 'mono' | string;
  /** Letter-spacing in `em` (e.g. `0.05` for Tailwind `tracking-wider`). */
  letterSpacingEm?: number;
  uppercase?: boolean;
}

export const DEFAULT_SANS_FONT =
  '-apple-system, BlinkMacSystemFont, "Inter", "SF Pro Text", "Segoe UI", Roboto, sans-serif';
export const DEFAULT_MONO_FONT =
  '"JetBrainsMono Nerd Font Mono", "JetBrainsMono Nerd Font", "JetBrains Mono", ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace';

/**
 * Representative max title string (48 chars including ellipsis) that a fixed-width
 * Queue row should fit cleanly before CSS `truncate` clips longer titles.
 */
export const QUEUE_MAX_TITLE_SAMPLE = 'Our issue tracker is backed by sqlite rather…';

/**
 * Minimum readable card title sample (~32 chars) used as the readability floor for the
 * resizable Decisions panel.
 */
export const DECISIONS_MIN_CARD_SAMPLE = 'Review the proposed schema diff…';

/** Non-text horizontal chrome of a Queue row (px):
 *  nav px-2 (16) + scrollbar gutter (6) + .sy-pipeline-open padding (18) +
 *  .sy-pipeline-os (16) + sy-spinner (30) + 2×10px gaps (20) + aside border-r (1) = 107px.
 */
export const QUEUE_CHROME_PX = 16 + 6 + 18 + 16 + 30 + 20 + 1;

/** Non-text horizontal chrome of a Decisions rail header (px):
 *  px-4 (32) + gap-2 (8) + .sy-btn-sm padding (18) + aside border-l (1) = 59px.
 */
export const DECISIONS_HEADER_CHROME_PX = 32 + 8 + 18 + 1;

/** Non-text horizontal chrome of a Decisions card row (px, excluding scaled icon/tag text):
 *  scroll px-3 (24) + scrollbar gutter (6) + .sy-dec-item padding (20) +
 *  .sy-dec-tag padding (12) + 2×10px gaps (20) + aside border-l (1) = 83px.
 */
export const DECISIONS_CARD_CHROME_PX = 24 + 6 + 20 + 12 + 20 + 1;

/** Parse a CSS `<number>px` value, or return null if absent/non-px. */
export function parsePx(raw: string | null | undefined): number | null {
  if (!raw) return null;
  const trimmed = raw.trim();
  const match = /^(-?\d+(?:\.\d+)?)px$/i.exec(trimmed);
  if (!match) return null;
  const value = Number(match[1]);
  return Number.isFinite(value) ? value : null;
}

/**
 * Resolves the active `--sy-fs` desktop-px scale factor from the root element's computed
 * style. Handles direct `px` values (e.g. `1px`) and `calc(...)` expressions (e.g.
 * `calc(16px / 13)` on coarse/touch viewports) by falling back to `html`'s computed
 * `font-size / 13` when `--sy-fs` is defined.
 */
export function resolveFsScale(rootStyle: CSSStyleDeclaration | null): number {
  if (!rootStyle) return 1;
  const raw = rootStyle.getPropertyValue('--sy-fs').trim();
  const direct = parsePx(raw);
  if (direct !== null && direct > 0) return direct;
  if (raw) {
    const htmlPx = parsePx(rootStyle.fontSize);
    if (htmlPx !== null && htmlPx > 0) return htmlPx / 13;
  }
  return 1;
}

/**
 * Rounds a CSS pixel width up to the next whole integer, ensuring at least whole
 * device-pixel clearance on fractional DPI displays (125%, 150%, etc.).
 */
export function ceilPanelPx(width: number, dpr = 1): number {
  const safeDpr = Number.isFinite(dpr) && dpr > 0 ? dpr : 1;
  const snapped = Math.ceil(width * safeDpr) / safeDpr;
  return Math.ceil(snapped);
}

/**
 * Deterministic fallback text-width estimate when Canvas 2D is unavailable (e.g. jsdom).
 */
export function estimateTextWidth(text: string, px: number, spec: TextMeasureSpec): number {
  const isMono = spec.family === 'mono';
  const weight = typeof spec.weight === 'number' ? spec.weight : spec.weight === 'bold' ? 700 : 400;
  const weightBoost = weight >= 600 ? 1.05 : 1;
  const perChar = isMono ? 0.6 : spec.uppercase ? 0.6 : 0.46;
  const base = text.length * px * perChar * weightBoost;
  const tracking = spec.letterSpacingEm ? Math.max(0, text.length - 1) * spec.letterSpacingEm * px : 0;
  return base + tracking;
}

/**
 * Measures UI text and computes platform-, font-size-, and DPI-aware side panel bounds
 * using Canvas 2D `measureText()` against the live computed document styles.
 */
export class PanelMetricsService {
  private canvasCtx: CanvasRenderingContext2D | null | undefined;
  private readonly revision: Accessor<number>;
  private readonly setRevision: (fn: (n: number) => number) => void;
  private readonly cleanups: Array<() => void> = [];

  /** Active `--sy-fs` scale factor (1 on standard desktop, ~1.23 on touch/coarse). */
  readonly fsScale: Accessor<number>;
  /** Active devicePixelRatio (defaults to 1 in headless/test environments). */
  readonly dpr: Accessor<number>;
  /** Active sans-serif font stack from the rendered document. */
  readonly sansFont: Accessor<string>;

  /**
   * Fixed width (CSS px) for Work's non-resizable Queue panel, sized for the row's
   * fixed chrome plus a full `QUEUE_MAX_TITLE_SAMPLE` title in the active platform font.
   */
  readonly queueWidth: Accessor<number>;

  /**
   * Minimum width (CSS px) for Work's resizable Decisions panel, derived from the
   * widest non-wrapping horizontal invariant (rail header vs card readability floor).
   */
  readonly decisionsMinWidth: Accessor<number>;

  constructor(private readonly doc: Document | null = typeof document !== 'undefined' ? document : null) {
    const [revision, setRevision] = createSignal(0);
    this.revision = revision;
    this.setRevision = setRevision;

    this.fsScale = createMemo(() => {
      this.revision();
      const win = this.doc?.defaultView;
      const root = this.doc?.documentElement;
      if (!win?.getComputedStyle || !root) return 1;
      return resolveFsScale(win.getComputedStyle(root));
    });

    this.dpr = createMemo(() => {
      this.revision();
      const raw = this.doc?.defaultView?.devicePixelRatio;
      return typeof raw === 'number' && Number.isFinite(raw) && raw > 0 ? raw : 1;
    });

    this.sansFont = createMemo(() => {
      this.revision();
      const win = this.doc?.defaultView;
      const target = this.doc?.body ?? this.doc?.documentElement;
      const computedFamily = win?.getComputedStyle && target ? win.getComputedStyle(target).fontFamily?.trim() : '';
      return computedFamily || DEFAULT_SANS_FONT;
    });

    this.queueWidth = createMemo(() => {
      const titlePx = this.measureText(QUEUE_MAX_TITLE_SAMPLE, { size: 12.5 });
      return ceilPanelPx(QUEUE_CHROME_PX + titlePx, this.dpr());
    });

    this.decisionsMinWidth = createMemo(() => {
      const scale = this.fsScale();
      const dpr = this.dpr();

      const headingPx = this.measureText('Decisions · 99', {
        size: 11.5,
        weight: 600,
        letterSpacingEm: 0.05,
        uppercase: true,
      });
      const actionBtnPx = this.measureText('Go through all', { size: 11.5 });
      const headerMin = DECISIONS_HEADER_CHROME_PX + headingPx + actionBtnPx;

      const tagPx = this.measureText('P2', { size: 10, weight: 500, family: 'mono' });
      const chevronPx = 13 * scale;
      const cardTitlePx = this.measureText(DECISIONS_MIN_CARD_SAMPLE, { size: 12.5 });
      const cardMin = DECISIONS_CARD_CHROME_PX + tagPx + chevronPx + cardTitlePx;

      return ceilPanelPx(Math.max(headerMin, cardMin), dpr);
    });

    const win = this.doc?.defaultView;
    if (!win) return;

    let disposed = false;
    const bump = () => {
      if (!disposed) this.refresh();
    };
    this.cleanups.push(() => {
      disposed = true;
    });

    // Re-measure once webfonts finish loading.
    const fonts = this.doc?.fonts;
    if (fonts) {
      void fonts.ready?.then(bump);
      if (typeof fonts.addEventListener === 'function') {
        fonts.addEventListener('loadingdone', bump);
        this.cleanups.push(() => fonts.removeEventListener('loadingdone', bump));
      }
    }

    // Re-measure when responsive/touch media queries flip `--sy-fs-base`.
    if (typeof win.matchMedia === 'function') {
      for (const query of ['(pointer: coarse)', '(max-width: 767px)']) {
        const mql = win.matchMedia(query);
        if (typeof mql.addEventListener === 'function') {
          mql.addEventListener('change', bump);
          this.cleanups.push(() => mql.removeEventListener('change', bump));
        }
      }

      // Track DPR / browser zoom changes by re-arming a resolution media query.
      let removeDprListener: (() => void) | null = null;
      const watchDpr = () => {
        removeDprListener?.();
        removeDprListener = null;
        if (disposed) return;
        const currentDpr = win.devicePixelRatio || 1;
        const mql = win.matchMedia(`(resolution: ${currentDpr}dppx)`);
        if (typeof mql.addEventListener !== 'function') return;
        const onChange = () => {
          bump();
          watchDpr();
        };
        mql.addEventListener('change', onChange, { once: true });
        removeDprListener = () => mql.removeEventListener('change', onChange);
      };
      watchDpr();
      this.cleanups.push(() => removeDprListener?.());
    }

    if (getOwner()) {
      onCleanup(() => this.dispose());
    }
  }

  dispose(): void {
    for (const fn of this.cleanups) fn();
    this.cleanups.length = 0;
  }

  /** Triggers a synchronous re-read of computed font/scale/DPR metrics. */
  refresh(): void {
    this.setRevision((n) => n + 1);
  }

  /** Measures `text` in CSS pixels using the active platform font and `--sy-fs` scale. */
  measureText(text: string, spec: TextMeasureSpec): number {
    const px = spec.size * this.fsScale();
    const content = spec.uppercase ? text.toUpperCase() : text;
    const ctx = this.getMeasureContext();
    if (!ctx) {
      return estimateTextWidth(content, px, spec);
    }
    const family =
      spec.family === 'mono'
        ? DEFAULT_MONO_FONT
        : !spec.family || spec.family === 'sans'
          ? this.sansFont()
          : spec.family;
    const weight = spec.weight ?? 400;
    ctx.font = `${weight} ${px}px ${family}`;
    const base = ctx.measureText(content).width;
    const tracking = spec.letterSpacingEm ? Math.max(0, content.length - 1) * spec.letterSpacingEm * px : 0;
    return base + tracking;
  }

  private getMeasureContext(): CanvasRenderingContext2D | null {
    if (this.canvasCtx !== undefined) return this.canvasCtx;
    try {
      if (!this.doc) {
        this.canvasCtx = null;
        return null;
      }
      const canvas = this.doc.createElement('canvas');
      this.canvasCtx = typeof canvas.getContext === 'function' ? canvas.getContext('2d') : null;
    } catch {
      this.canvasCtx = null;
    }
    return this.canvasCtx;
  }
}
