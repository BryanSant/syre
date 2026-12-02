import { Directive, ElementRef, afterRenderEffect, inject, input } from '@angular/core';

interface FlipMove {
  el: HTMLElement;
  dx: number;
  dy: number;
}

const EASE_OUT = 'cubic-bezier(0.16, 1, 0.3, 1)';
const UNSET = Symbol('unset');

function reducedMotion(): boolean {
  return typeof window !== 'undefined' && typeof window.matchMedia === 'function'
    ? window.matchMedia('(prefers-reduced-motion: reduce)').matches
    : false;
}

/**
 * Lightweight cross-container FLIP (First-Last-Invert-Play) directive using the native
 * Web Animations API. Any descendant with `[data-flip-id]` glides smoothly when its
 * position changes (e.g. Work board cards crossing lanes, or Live Work rows reordering).
 *
 * Initial mount and `[syFlipReset]` changes are instant.
 */
@Directive({
  selector: '[syFlipGroup]',
  standalone: true,
})
export class SyFlipGroupDirective {
  /** Signal/value whose change triggers a FLIP measurement pass (e.g. `board()`). */
  readonly syFlipTrigger = input<unknown>(undefined);
  /** Changing this value clears cached rects so view/grouping switches stay instant. */
  readonly syFlipReset = input<unknown>(undefined);
  /** Fade in newly appearing `[data-flip-id]` items that were not present on the prior render. */
  readonly syFlipFadeNew = input<boolean>(true);
  /** Duration of the glide in ms. */
  readonly syFlipDuration = input<number>(210);

  private readonly el = inject<ElementRef<HTMLElement>>(ElementRef);
  private prevRects = new Map<string, DOMRect>();
  private activeAnims = new WeakMap<HTMLElement, Animation>();
  private lastReset: unknown = UNSET;
  private initialized = false;

  constructor() {
    afterRenderEffect(() => {
      this.syFlipTrigger();
      const reset = this.syFlipReset();
      if (this.lastReset !== UNSET && reset !== this.lastReset) {
        this.prevRects.clear();
        this.initialized = false;
      }
      this.lastReset = reset;

      const host = this.el.nativeElement;
      const nodes = host.querySelectorAll<HTMLElement>('[data-flip-id]');
      const nextRects = new Map<string, DOMRect>();
      const moves: FlipMove[] = [];
      const entered: HTMLElement[] = [];

      const shouldAnimate = this.initialized && !reducedMotion();

      // Phase 1: measure all final rects before starting any animations.
      for (const node of nodes) {
        const id = node.dataset['flipId'];
        if (!id) continue;

        const running = this.activeAnims.get(node);
        const visualRect = running ? node.getBoundingClientRect() : null;
        if (running) {
          running.cancel();
          this.activeAnims.delete(node);
        }

        const rect = node.getBoundingClientRect();
        if (rect.width === 0 && rect.height === 0) continue;

        nextRects.set(id, rect);

        if (!shouldAnimate) continue;

        const prev = visualRect ?? this.prevRects.get(id);
        if (prev) {
          const dx = prev.left - rect.left;
          const dy = prev.top - rect.top;
          if (Math.abs(dx) > 1 || Math.abs(dy) > 1) {
            moves.push({ el: node, dx, dy });
          }
        } else if (this.syFlipFadeNew()) {
          entered.push(node);
        }
      }

      this.prevRects = nextRects;
      this.initialized = true;

      // Phase 2: play FLIP animations on the compositor.
      const dur = this.syFlipDuration();
      for (const { el, dx, dy } of moves) {
        if (typeof el.animate !== 'function') continue;
        const anim = el.animate(
          [
            { transform: `translate3d(${dx}px, ${dy}px, 0)` },
            { transform: 'translate3d(0, 0, 0)' },
          ],
          { duration: dur, easing: EASE_OUT },
        );
        this.activeAnims.set(el, anim);
        anim.onfinish = () => {
          if (this.activeAnims.get(el) === anim) this.activeAnims.delete(el);
        };
      }
      for (const el of entered) {
        if (typeof el.animate !== 'function') continue;
        const anim = el.animate(
          [
            { opacity: 0, transform: 'scale(0.98)' },
            { opacity: 1, transform: 'scale(1)' },
          ],
          { duration: 160, easing: EASE_OUT },
        );
        this.activeAnims.set(el, anim);
        anim.onfinish = () => {
          if (this.activeAnims.get(el) === anim) this.activeAnims.delete(el);
        };
      }
    });
  }
}
