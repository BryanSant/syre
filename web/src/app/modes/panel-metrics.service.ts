import { DOCUMENT } from '@angular/common';
import { DestroyRef, Injectable, computed, inject, signal } from '@angular/core';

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
 * Live Work row should fit cleanly before CSS `truncate` clips longer titles.
 */
export const LIVE_WORK_MAX_TITLE_SAMPLE = 'Our ticketing system is backed by sqlite rather…';

/**
 * Minimum readable card title sample (~32 chars) used as the readability floor for the
 * resizable Needs You panel.
 */
export const NEEDS_YOU_MIN_CARD_SAMPLE = 'Review the proposed schema diff…';

/** Non-text horizontal chrome of a Live Work row (px):
 *  nav px-2 (16) + scrollbar gutter (6) + .sy-lw-open padding (18) +
 *  .sy-lw-os (16) + sy-spinner (30) + 2×10px gaps (20) + aside border-r (1) = 107px.
 */
export const LIVE_WORK_CHROME_PX = 16 + 6 + 18 + 16 + 30 + 20 + 1;

/** Non-text horizontal chrome of a Needs You rail header (px):
 *  px-4 (32) + gap-2 (8) + .sy-btn-sm padding (18) + aside border-l (1) = 59px.
 */
export const NEEDS_YOU_HEADER_CHROME_PX = 32 + 8 + 18 + 1;

/** Non-text horizontal chrome of a Needs You card row (px, excluding scaled icon/tag text):
 *  scroll px-3 (24) + scrollbar gutter (6) + .sy-ny-item padding (20) +
 *  .sy-ny-tag padding (12) + 2×10px gaps (20) + aside border-l (1) = 83px.
 */
export const NEEDS_YOU_CARD_CHROME_PX = 24 + 6 + 20 + 12 + 20 + 1;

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
@Injectable({ providedIn: 'root' })
export class PanelMetricsService {
  private readonly doc = inject(DOCUMENT);
  private readonly destroyRef = inject(DestroyRef);

  private canvasCtx: CanvasRenderingContext2D | null | undefined;
  private readonly revision = signal(0);

  /** Active `--sy-fs` scale factor (1 on standard desktop, ~1.23 on touch/coarse). */
  readonly fsScale = computed(() => {
    this.revision();
    const win = this.doc.defaultView;
    const root = this.doc.documentElement;
    if (!win?.getComputedStyle || !root) return 1;
    return resolveFsScale(win.getComputedStyle(root));
  });

  /** Active devicePixelRatio (defaults to 1 in headless/test environments). */
  readonly dpr = computed(() => {
    this.revision();
    const raw = this.doc.defaultView?.devicePixelRatio;
    return typeof raw === 'number' && Number.isFinite(raw) && raw > 0 ? raw : 1;
  });

  /** Active sans-serif font stack from the rendered document. */
  readonly sansFont = computed(() => {
    this.revision();
    const win = this.doc.defaultView;
    const target = this.doc.body ?? this.doc.documentElement;
    const computedFamily = win?.getComputedStyle && target ? win.getComputedStyle(target).fontFamily?.trim() : '';
    return computedFamily || DEFAULT_SANS_FONT;
  });

  /**
   * Fixed width (CSS px) for Command's non-resizable Live Work panel, sized for the row's
   * fixed chrome plus a full `LIVE_WORK_MAX_TITLE_SAMPLE` title in the active platform font.
   */
  readonly liveWorkWidth = computed(() => {
    const titlePx = this.measureText(LIVE_WORK_MAX_TITLE_SAMPLE, { size: 12.5 });
    return ceilPanelPx(LIVE_WORK_CHROME_PX + titlePx, this.dpr());
  });

  /**
   * Minimum width (CSS px) for Command's resizable Needs You panel, derived from the
   * widest non-wrapping horizontal invariant (rail header vs card readability floor).
   */
  readonly needsYouMinWidth = computed(() => {
    const scale = this.fsScale();
    const dpr = this.dpr();

    const headingPx = this.measureText('Needs you · 99', {
      size: 11.5,
      weight: 600,
      letterSpacingEm: 0.05,
      uppercase: true,
    });
    const actionBtnPx = this.measureText('Go through all', { size: 11.5 });
    const headerMin = NEEDS_YOU_HEADER_CHROME_PX + headingPx + actionBtnPx;

    const tagPx = this.measureText('P2', { size: 10, weight: 500, family: 'mono' });
    const chevronPx = 13 * scale;
    const cardTitlePx = this.measureText(NEEDS_YOU_MIN_CARD_SAMPLE, { size: 12.5 });
    const cardMin = NEEDS_YOU_CARD_CHROME_PX + tagPx + chevronPx + cardTitlePx;

    return ceilPanelPx(Math.max(headerMin, cardMin), dpr);
  });

  constructor() {
    const win = this.doc.defaultView;
    if (!win) return;

    const cleanups: Array<() => void> = [];
    const bump = () => this.refresh();

    // Re-measure once webfonts finish loading.
    const fonts = this.doc.fonts;
    if (fonts) {
      void fonts.ready?.then(bump);
      if (typeof fonts.addEventListener === 'function') {
        fonts.addEventListener('loadingdone', bump);
        cleanups.push(() => fonts.removeEventListener('loadingdone', bump));
      }
    }

    // Re-measure when responsive/touch media queries flip `--sy-fs-base`.
    if (typeof win.matchMedia === 'function') {
      for (const query of ['(pointer: coarse)', '(max-width: 767px)']) {
        const mql = win.matchMedia(query);
        if (typeof mql.addEventListener === 'function') {
          mql.addEventListener('change', bump);
          cleanups.push(() => mql.removeEventListener('change', bump));
        }
      }

      // Track DPR / browser zoom changes by re-arming a resolution media query.
      let removeDprListener: (() => void) | null = null;
      const watchDpr = () => {
        removeDprListener?.();
        removeDprListener = null;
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
      cleanups.push(() => removeDprListener?.());
    }

    this.destroyRef.onDestroy(() => {
      for (const fn of cleanups) fn();
    });
  }

  /** Triggers a synchronous re-read of computed font/scale/DPR metrics. */
  refresh(): void {
    this.revision.update((n) => n + 1);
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
      const canvas = this.doc.createElement('canvas');
      this.canvasCtx = typeof canvas.getContext === 'function' ? canvas.getContext('2d') : null;
    } catch {
      this.canvasCtx = null;
    }
    return this.canvasCtx;
  }
}
