import { DestroyRef, Directive, ElementRef, effect, inject, input } from '@angular/core';

/**
 * Gates enter/leave animations on a container until after its initial paint by toggling
 * the `.sy-motion-ready` class. Prevents initial view loads and mode/grouping switches
 * from cascading every existing item in, while allowing live diffs to animate smoothly.
 */
@Directive({
  selector: '[syMotionReady]',
  standalone: true,
})
export class SyMotionReadyDirective {
  /** Set to false to temporarily disable animations (e.g. while paging chat history). */
  readonly syMotionEnabled = input<boolean>(true);
  /** Changing this value suppresses motion for the current render (e.g. switching grouping). */
  readonly syMotionReset = input<unknown>(undefined);

  private readonly el = inject<ElementRef<HTMLElement>>(ElementRef);
  private readonly destroyRef = inject(DestroyRef);
  private raf1: number | null = null;
  private raf2: number | null = null;

  constructor() {
    effect(() => {
      const enabled = this.syMotionEnabled();
      // Track reset key so changes suppress motion during the view swap.
      this.syMotionReset();

      this.cancelPending();
      const host = this.el.nativeElement;
      host.classList.remove('sy-motion-ready');

      if (!enabled) return;

      this.raf1 = requestAnimationFrame(() => {
        this.raf1 = null;
        this.raf2 = requestAnimationFrame(() => {
          this.raf2 = null;
          host.classList.add('sy-motion-ready');
        });
      });
    });

    this.destroyRef.onDestroy(() => {
      this.cancelPending();
    });
  }

  private cancelPending(): void {
    if (this.raf1 !== null) {
      cancelAnimationFrame(this.raf1);
      this.raf1 = null;
    }
    if (this.raf2 !== null) {
      cancelAnimationFrame(this.raf2);
      this.raf2 = null;
    }
  }
}
