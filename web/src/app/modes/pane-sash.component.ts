import { DOCUMENT } from '@angular/common';
import { ChangeDetectionStrategy, Component, DestroyRef, inject, input, output, signal } from '@angular/core';
import { PanelSide } from './mode-ui.store';

/**
 * VS Code-style resize handle placed along the inward-facing edge of a side panel.
 * Renders an 8px pointer hit target straddling the panel border with a subtle centered
 * pill grip at rest and a full-height accent line on hover, focus, or drag.
 */
@Component({
  selector: 'sy-pane-sash',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  host: {
    class: 'sy-pane-sash',
    role: 'separator',
    'aria-orientation': 'vertical',
    tabindex: '0',
    '[class.sy-sash-left]': "side() === 'left'",
    '[class.sy-sash-right]': "side() === 'right'",
    '[class.sy-sash-active]': 'dragging()',
    '[attr.aria-label]': "'Resize ' + label() + ' panel'",
    '[attr.aria-valuenow]': 'width()',
    '[attr.aria-valuemin]': 'minWidth()',
    '[attr.aria-valuemax]': 'maxWidth()',
    '[attr.data-sash]': 'side()',
    '(pointerdown)': 'onPointerDown($event)',
    '(pointermove)': 'onPointerMove($event)',
    '(pointerup)': 'onPointerEnd($event)',
    '(pointercancel)': 'onPointerEnd($event)',
    '(dblclick)': 'onDoubleClick()',
    '(keydown)': 'onKeyDown($event)',
  },
  template: `
    <span class="sy-sash-line" aria-hidden="true"></span>
    <span class="sy-sash-grip" aria-hidden="true"></span>
  `,
  styles: `
    :host {
      position: absolute;
      top: 0;
      bottom: 0;
      width: 8px;
      z-index: 20;
      cursor: col-resize;
      touch-action: none;
      outline: none;
    }
    :host(.sy-sash-left) {
      right: -4px;
    }
    :host(.sy-sash-right) {
      left: -4px;
    }
    .sy-sash-line {
      position: absolute;
      top: 0;
      bottom: 0;
      left: 3px;
      width: 2px;
      background: transparent;
      pointer-events: none;
      transition: background-color var(--sy-dur-fast) var(--sy-ease-out);
    }
    .sy-sash-grip {
      position: absolute;
      top: 50%;
      left: 50%;
      width: 3px;
      height: 32px;
      transform: translate(-50%, -50%);
      border-radius: 9999px;
      background: var(--sy-text-muted);
      opacity: 0.28;
      pointer-events: none;
      transition:
        opacity var(--sy-dur-fast) var(--sy-ease-out),
        height var(--sy-dur-fast) var(--sy-ease-out),
        background-color var(--sy-dur-fast) var(--sy-ease-out);
    }
    :host(:hover) .sy-sash-line {
      background: var(--sy-accent-tab);
      transition-delay: 120ms;
    }
    :host(:hover) .sy-sash-grip {
      background: var(--sy-accent-tab);
      opacity: 0.95;
      height: 40px;
      transition-delay: 120ms;
    }
    :host(:focus-visible) .sy-sash-line,
    :host(.sy-sash-active) .sy-sash-line {
      background: var(--sy-accent-tab);
      transition-delay: 0ms;
    }
    :host(:focus-visible) .sy-sash-grip,
    :host(.sy-sash-active) .sy-sash-grip {
      background: var(--sy-accent-tab);
      opacity: 1;
      height: 40px;
      transition-delay: 0ms;
    }
    @media (prefers-reduced-motion: reduce) {
      .sy-sash-line,
      .sy-sash-grip {
        transition: none;
      }
    }
  `,
})
export class PaneSashComponent {
  private readonly doc = inject(DOCUMENT);

  readonly side = input.required<PanelSide>();
  readonly label = input.required<string>();
  readonly width = input.required<number>();
  readonly minWidth = input.required<number>();
  readonly maxWidth = input.required<number>();

  readonly resize = output<number>();
  readonly resizeEnd = output<void>();
  readonly reset = output<void>();

  readonly dragging = signal(false);

  private activePointerId: number | null = null;
  private startX = 0;
  private startWidth = 0;

  constructor() {
    inject(DestroyRef).onDestroy(() => this.clearDrag());
  }

  onPointerDown(ev: PointerEvent): void {
    if (ev.pointerType === 'mouse' && ev.button !== 0) return;
    ev.preventDefault();
    const el = ev.currentTarget as HTMLElement | null;
    el?.setPointerCapture?.(ev.pointerId);
    this.activePointerId = ev.pointerId;
    this.startX = ev.clientX;
    this.startWidth = this.width();
    this.dragging.set(true);
    this.doc.body.classList.add('sy-resizing-col');
  }

  onPointerMove(ev: PointerEvent): void {
    if (this.activePointerId === null || ev.pointerId !== this.activePointerId) return;
    const dx = ev.clientX - this.startX;
    const delta = this.side() === 'left' ? dx : -dx;
    this.resize.emit(this.clamp(this.startWidth + delta));
  }

  onPointerEnd(ev: PointerEvent): void {
    if (this.activePointerId === null || ev.pointerId !== this.activePointerId) return;
    const el = ev.currentTarget as HTMLElement | null;
    if (el?.hasPointerCapture?.(ev.pointerId)) {
      el.releasePointerCapture(ev.pointerId);
    }
    this.clearDrag();
    this.resizeEnd.emit();
  }

  onDoubleClick(): void {
    this.reset.emit();
  }

  onKeyDown(ev: KeyboardEvent): void {
    if (ev.key === 'Home') {
      ev.preventDefault();
      this.reset.emit();
      return;
    }
    if (ev.key !== 'ArrowLeft' && ev.key !== 'ArrowRight') return;
    ev.preventDefault();
    const step = ev.shiftKey ? 48 : 16;
    const widen = this.side() === 'left' ? ev.key === 'ArrowRight' : ev.key === 'ArrowLeft';
    const next = this.clamp(this.width() + (widen ? step : -step));
    if (next !== this.width()) {
      this.resize.emit(next);
      this.resizeEnd.emit();
    }
  }

  private clamp(width: number): number {
    const min = this.minWidth();
    const max = Math.max(min, this.maxWidth());
    return Math.round(Math.max(min, Math.min(max, width)));
  }

  private clearDrag(): void {
    this.activePointerId = null;
    this.dragging.set(false);
    this.doc.body.classList.remove('sy-resizing-col');
  }
}
