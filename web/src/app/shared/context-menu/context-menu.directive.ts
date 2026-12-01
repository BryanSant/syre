import { DestroyRef, Directive, ElementRef, inject, input } from '@angular/core';
import { ContextMenuEntry, ContextMenuProvider } from './context-menu.models';
import { ContextMenuService } from './context-menu.service';

/**
 * Attaches a custom Syre context menu to an element. Accepts either a static
 * list of menu entries or a callback `(event: MouseEvent) => ContextMenuEntry[]`.
 */
@Directive({
  selector: '[syContextMenu]',
  standalone: true,
})
export class ContextMenuDirective {
  readonly syContextMenu = input.required<readonly ContextMenuEntry[] | ContextMenuProvider>();

  private readonly el = inject<ElementRef<HTMLElement>>(ElementRef);
  private readonly menu = inject(ContextMenuService);
  private readonly destroyRef = inject(DestroyRef);

  constructor() {
    const unregister = this.menu.register(this.el.nativeElement, (ev) => {
      const src = this.syContextMenu();
      return typeof src === 'function' ? src(ev) : [...src];
    });
    this.destroyRef.onDestroy(unregister);
  }
}
