import { DOCUMENT } from '@angular/common';
import {
  ChangeDetectionStrategy,
  Component,
  ElementRef,
  OnDestroy,
  afterRenderEffect,
  effect,
  inject,
  signal,
  untracked,
  viewChild,
} from '@angular/core';
import { IconComponent } from '../icon.component';
import { ContextMenuAction, ContextMenuEntry } from './context-menu.models';
import { ContextMenuService } from './context-menu.service';

const EDGE_MARGIN = 8;

/**
 * Root overlay host for Syre's custom right-click context menu.
 * Mount once at the application root (`App`).
 */
@Component({
  selector: 'sy-context-menu-host',
  standalone: true,
  imports: [IconComponent],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    @if (menu.state(); as state) {
      <div
        #panel
        role="menu"
        aria-orientation="vertical"
        [attr.aria-label]="state.label"
        class="sy-menu fixed z-[950] min-w-[196px] max-w-[280px] outline-none select-none"
        [style.left.px]="pos().x"
        [style.top.px]="pos().y"
        (mousedown)="$event.preventDefault()"
        (contextmenu)="$event.preventDefault(); $event.stopPropagation()"
      >
        @for (entry of state.items; track $index) {
          @if (entry.type === 'separator') {
            <div role="separator" class="sy-menu-sep"></div>
          } @else if (entry.type === 'heading') {
            <div class="sy-menu-heading">{{ entry.label }}</div>
          } @else {
            <button
              type="button"
              role="menuitem"
              class="sy-menu-item items-center justify-between gap-3 py-1.5"
              [class.sy-active]="activeIndex() === $index"
              [class.sy-btn-danger]="entry.danger && !entry.disabled"
              [attr.aria-disabled]="entry.disabled ? 'true' : null"
              [disabled]="entry.disabled"
              (mouseenter)="onHover($index, entry)"
              (mouseleave)="onLeave($index)"
              (click)="activate(entry)"
            >
              <span class="flex min-w-0 items-center gap-2">
                @if (entry.icon) {
                  <app-icon [name]="entry.icon" [size]="13" class="shrink-0 opacity-80" />
                }
                <span class="sy-menu-label truncate font-normal">{{ entry.label }}</span>
              </span>
              @if (entry.shortcut) {
                <span class="shrink-0 fs-11 font-mono-ide text-[#7c7e88]">{{ entry.shortcut }}</span>
              }
            </button>
          }
        }
      </div>
    }
  `,
})
export class ContextMenuHostComponent implements OnDestroy {
  readonly menu = inject(ContextMenuService);
  private readonly doc = inject(DOCUMENT);
  private readonly panel = viewChild<ElementRef<HTMLElement>>('panel');

  /** Clamped viewport coordinates of the menu panel. */
  readonly pos = signal<{ x: number; y: number }>({ x: 0, y: 0 });
  /** Highlighted item index in `state.items`, or -1 when none. */
  readonly activeIndex = signal(-1);

  private readonly onContextMenu = (ev: MouseEvent) => {
    this.menu.handleContextMenu(ev);
  };

  private readonly onPointerDown = (ev: Event) => {
    if (!this.menu.state()) return;
    const panel = this.panel()?.nativeElement;
    const target = ev.target as Node | null;
    if (panel && target && panel.contains(target)) return;
    this.menu.close();
  };

  private readonly onKeyDown = (ev: KeyboardEvent) => {
    const state = this.menu.state();
    if (!state) return;

    if (ev.key === 'Escape') {
      ev.preventDefault();
      ev.stopPropagation();
      this.menu.close();
      return;
    }

    const enabledIndices = this.enabledIndices(state.items);
    if (enabledIndices.length === 0) return;

    const curPos = enabledIndices.indexOf(this.activeIndex());
    switch (ev.key) {
      case 'ArrowDown':
        ev.preventDefault();
        ev.stopPropagation();
        this.activeIndex.set(enabledIndices[curPos < 0 ? 0 : (curPos + 1) % enabledIndices.length]);
        return;
      case 'ArrowUp':
        ev.preventDefault();
        ev.stopPropagation();
        this.activeIndex.set(
          enabledIndices[curPos < 0 ? enabledIndices.length - 1 : (curPos - 1 + enabledIndices.length) % enabledIndices.length],
        );
        return;
      case 'Home':
        ev.preventDefault();
        ev.stopPropagation();
        this.activeIndex.set(enabledIndices[0]);
        return;
      case 'End':
        ev.preventDefault();
        ev.stopPropagation();
        this.activeIndex.set(enabledIndices[enabledIndices.length - 1]);
        return;
      case 'Enter':
      case ' ': {
        const idx = this.activeIndex();
        if (idx >= 0) {
          const entry = state.items[idx];
          if (entry && entry.type !== 'separator' && entry.type !== 'heading' && !entry.disabled) {
            ev.preventDefault();
            ev.stopPropagation();
            this.activate(entry);
          }
        }
        return;
      }
      case 'Tab':
        this.menu.close();
        return;
    }
  };

  private readonly onWindowDismiss = () => {
    this.menu.close();
  };

  private readonly onScroll = (ev: Event) => {
    if (!this.menu.state()) return;
    const panel = this.panel()?.nativeElement;
    const target = ev.target as Node | null;
    if (panel && target && panel.contains(target)) return;
    this.menu.close();
  };

  constructor() {
    this.doc.addEventListener('contextmenu', this.onContextMenu);

    effect(() => {
      const state = this.menu.state();
      const win = this.doc.defaultView;
      if (state) {
        this.activeIndex.set(-1);
        this.pos.set({ x: state.x, y: state.y });
        this.doc.addEventListener('pointerdown', this.onPointerDown, true);
        this.doc.addEventListener('keydown', this.onKeyDown, true);
        this.doc.addEventListener('scroll', this.onScroll, true);
        win?.addEventListener('blur', this.onWindowDismiss);
        win?.addEventListener('resize', this.onWindowDismiss);
      } else {
        this.removeDismissListeners();
      }
    });

    // Clamp / flip the panel inside the viewport after it renders.
    afterRenderEffect(() => {
      const state = this.menu.state();
      const panel = this.panel()?.nativeElement;
      const win = this.doc.defaultView;
      if (!state || !panel || !win) return;
      const rect = panel.getBoundingClientRect();
      const vw = win.innerWidth;
      const vh = win.innerHeight;
      let x = state.x;
      let y = state.y;
      if (x + rect.width + EDGE_MARGIN > vw) {
        x = Math.max(EDGE_MARGIN, state.x - rect.width);
      }
      if (y + rect.height + EDGE_MARGIN > vh) {
        y = Math.max(EDGE_MARGIN, state.y - rect.height);
      }
      x = Math.min(Math.max(EDGE_MARGIN, x), Math.max(EDGE_MARGIN, vw - rect.width - EDGE_MARGIN));
      y = Math.min(Math.max(EDGE_MARGIN, y), Math.max(EDGE_MARGIN, vh - rect.height - EDGE_MARGIN));
      untracked(() => {
        const cur = this.pos();
        if (cur.x !== x || cur.y !== y) {
          this.pos.set({ x, y });
        }
      });
    });
  }

  onHover(index: number, entry: ContextMenuAction): void {
    if (!entry.disabled) this.activeIndex.set(index);
  }

  onLeave(index: number): void {
    if (this.activeIndex() === index) this.activeIndex.set(-1);
  }

  activate(entry: ContextMenuAction): void {
    if (entry.disabled) return;
    this.menu.close();
    void entry.action();
  }

  private enabledIndices(items: readonly ContextMenuEntry[]): number[] {
    const out: number[] = [];
    for (let i = 0; i < items.length; i++) {
      const e = items[i];
      if (e.type !== 'separator' && e.type !== 'heading' && !e.disabled) {
        out.push(i);
      }
    }
    return out;
  }

  private removeDismissListeners(): void {
    const win = this.doc.defaultView;
    this.doc.removeEventListener('pointerdown', this.onPointerDown, true);
    this.doc.removeEventListener('keydown', this.onKeyDown, true);
    this.doc.removeEventListener('scroll', this.onScroll, true);
    win?.removeEventListener('blur', this.onWindowDismiss);
    win?.removeEventListener('resize', this.onWindowDismiss);
  }

  ngOnDestroy(): void {
    this.doc.removeEventListener('contextmenu', this.onContextMenu);
    this.removeDismissListeners();
  }
}
