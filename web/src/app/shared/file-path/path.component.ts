import {
  ChangeDetectionStrategy,
  Component,
  DestroyRef,
  ElementRef,
  afterNextRender,
  computed,
  inject,
  input,
  signal,
} from '@angular/core';
import { PathRoots, fitPath, fitPathChars, fullText, pathParts } from './path-display';

let canvas: HTMLCanvasElement | null = null;

/** Width of s in font (px), by a shared offscreen canvas; length when there is none (tests). */
function measurer(font: string): (s: string) => number {
  if (typeof document === 'undefined') return (s) => s.length;
  canvas ??= document.createElement('canvas');
  const ctx = canvas.getContext('2d');
  if (!ctx) return (s) => s.length * 7;
  ctx.font = font;
  return (s) => ctx.measureText(s).width;
}

/**
 * A file path shown from its repo, home or root, shortened to its box so the file name
 * survives (path-display.ts, SYR-AGZBX). Hover and assistive tech get the absolute path.
 * Without `chars` it fits the element's own width, so give it one (flex-1 min-w-0, w-full,
 * a max width); with `chars` it fits that many characters.
 */
@Component({
  selector: 'sy-path',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  host: {
    class: 'sy-path',
    '[attr.data-path]': 'parts().absolute',
  },
  styles: `
    :host {
      display: block;
      min-width: 0;
      overflow: hidden;
      white-space: nowrap;
    }
    :host(.inline) {
      display: inline-block;
      vertical-align: bottom;
      max-width: 100%;
    }
  `,
  template: `<span class="sy-sr-only">{{ parts().absolute }}</span
    ><span aria-hidden="true" [attr.title]="parts().absolute" data-testid="path-text">{{
      text()
    }}</span>`,
})
export class PathComponent {
  readonly path = input.required<string>();
  readonly roots = input<PathRoots | null | undefined>(null);
  /** A character budget instead of the element's width. */
  readonly chars = input<number | null>(null);

  readonly parts = computed(() => pathParts(this.path(), this.roots()));
  private readonly width = signal(0);
  private readonly font = signal('');

  readonly text = computed(() => {
    const p = this.parts();
    const chars = this.chars();
    if (chars) return fitPathChars(p, chars);
    const w = this.width();
    if (!w) return fullText(p);
    return fitPath(p, measurer(this.font()), w);
  });

  constructor() {
    const el = inject<ElementRef<HTMLElement>>(ElementRef).nativeElement;
    const destroyRef = inject(DestroyRef);
    afterNextRender(() => {
      if (this.chars() || typeof ResizeObserver === 'undefined') return;
      const read = () => {
        const cs = getComputedStyle(el);
        this.font.set(cs.font || `${cs.fontSize} ${cs.fontFamily}`);
        // A hair under the box so subpixel rounding never clips the last glyph.
        this.width.set(Math.max(0, el.clientWidth - 1));
      };
      const ro = new ResizeObserver(read);
      ro.observe(el);
      read();
      destroyRef.onDestroy(() => ro.disconnect());
    });
  }
}
