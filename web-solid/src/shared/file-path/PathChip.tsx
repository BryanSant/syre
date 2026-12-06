import { createEffect, createMemo, createSignal } from 'solid-js';
import { type PathRoots, fitPath, fitPathChars, fullText, pathParts } from './path-display';

let sharedCanvas: HTMLCanvasElement | null = null;

/** Width of s in font (px), by a shared offscreen canvas; length fallback in jsdom/tests. */
function measurer(font: string): (s: string) => number {
  if (typeof document === 'undefined') return (s) => s.length;
  sharedCanvas ??= document.createElement('canvas');
  const ctx = sharedCanvas.getContext('2d');
  if (!ctx) return (s) => s.length * 7;
  ctx.font = font;
  return (s) => ctx.measureText(s).width;
}

export interface PathChipProps {
  path: string;
  roots?: PathRoots | null;
  /** A character budget instead of measuring the element's rendered width. */
  chars?: number | null;
  /** Render inline-block (e.g. inside file chips in markdown prose). Default: false (block). */
  inline?: boolean;
  class?: string;
}

/**
 * A file path shown from its repo, home or root, shortened to its box so the file name
 * survives (`path-display.ts`). Hover and assistive tech always receive the absolute path.
 */
export function PathChip(props: PathChipProps) {
  let hostEl: HTMLSpanElement | undefined;
  const [width, setWidth] = createSignal(0);
  const [font, setFont] = createSignal('');

  const parts = createMemo(() => pathParts(props.path, props.roots));

  const text = createMemo(() => {
    const p = parts();
    const chars = props.chars;
    if (chars) return fitPathChars(p, chars);
    const w = width();
    if (!w) return fullText(p);
    return fitPath(p, measurer(font()), w);
  });

  createEffect(
    () => props.chars,
    (chars) => {
      if (chars || !hostEl || typeof ResizeObserver === 'undefined') return;
      const el = hostEl;
      const read = () => {
        const cs = getComputedStyle(el);
        setFont(cs.font || `${cs.fontSize} ${cs.fontFamily}`);
        // A hair under the box so subpixel rounding never clips the last glyph.
        setWidth(Math.max(0, el.clientWidth - 1));
      };
      const ro = new ResizeObserver(read);
      ro.observe(el);
      read();
      return () => ro.disconnect();
    },
  );

  return (
    <span
      ref={(el) => {
        hostEl = el;
      }}
      class={[
        'sy-path min-w-0 overflow-hidden whitespace-nowrap',
        {
          'inline-block align-bottom max-w-full': !!props.inline,
          block: !props.inline,
        },
        props.class,
      ]}
      data-path={parts().absolute}
    >
      <span class="sy-sr-only">{parts().absolute}</span>
      <span aria-hidden="true" title={parts().absolute} data-testid="path-text">
        {text()}
      </span>
    </span>
  );
}

export default PathChip;
