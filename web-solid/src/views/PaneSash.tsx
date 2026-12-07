import { createSignal, onSettled } from 'solid-js';
import type { PanelSide } from './view-ui.store';

export interface PaneSashProps {
  side: PanelSide;
  label: string;
  width: number;
  minWidth: number;
  maxWidth: number;
  onResize: (width: number) => void;
  onResizeEnd?: () => void;
  onReset?: () => void;
  class?: string;
}

/**
 * VS Code-style resize handle placed along the inward-facing edge of a side panel.
 * Renders an 8px pointer hit target straddling the panel border with a subtle centered
 * pill grip at rest and a full-height accent line on hover, focus, or drag.
 */
export function PaneSash(props: PaneSashProps) {
  const [dragging, setDragging] = createSignal(false);

  let activePointerId: number | null = null;
  let startX = 0;
  let startWidth = 0;

  const clamp = (width: number): number => {
    const min = props.minWidth;
    const max = Math.max(min, props.maxWidth);
    return Math.round(Math.max(min, Math.min(max, width)));
  };

  const clearDrag = () => {
    activePointerId = null;
    setDragging(false);
    if (typeof document !== 'undefined') {
      document.body.classList.remove('sy-resizing-col');
    }
  };

  onSettled(() => () => clearDrag());

  const onPointerDown = (ev: PointerEvent & { currentTarget: HTMLDivElement }) => {
    if (ev.pointerType === 'mouse' && ev.button !== 0) return;
    ev.preventDefault();
    ev.currentTarget.setPointerCapture?.(ev.pointerId);
    activePointerId = ev.pointerId;
    startX = ev.clientX;
    startWidth = props.width;
    setDragging(true);
    if (typeof document !== 'undefined') {
      document.body.classList.add('sy-resizing-col');
    }
  };

  const onPointerMove = (ev: PointerEvent) => {
    if (activePointerId === null || ev.pointerId !== activePointerId) return;
    const dx = ev.clientX - startX;
    const delta = props.side === 'left' ? dx : -dx;
    props.onResize(clamp(startWidth + delta));
  };

  const onPointerEnd = (ev: PointerEvent & { currentTarget: HTMLDivElement }) => {
    if (activePointerId === null || ev.pointerId !== activePointerId) return;
    if (ev.currentTarget.hasPointerCapture?.(ev.pointerId)) {
      ev.currentTarget.releasePointerCapture(ev.pointerId);
    }
    clearDrag();
    props.onResizeEnd?.();
  };

  const onKeyDown = (ev: KeyboardEvent) => {
    if (ev.key === 'Home') {
      ev.preventDefault();
      props.onReset?.();
      return;
    }
    if (ev.key !== 'ArrowLeft' && ev.key !== 'ArrowRight') return;
    ev.preventDefault();
    const step = ev.shiftKey ? 48 : 16;
    const widen = props.side === 'left' ? ev.key === 'ArrowRight' : ev.key === 'ArrowLeft';
    const next = clamp(props.width + (widen ? step : -step));
    if (next !== props.width) {
      props.onResize(next);
      props.onResizeEnd?.();
    }
  };

  return (
    <div
      role="separator"
      aria-orientation="vertical"
      tabindex={0}
      aria-label={`Resize ${props.label} panel`}
      aria-valuenow={props.width}
      aria-valuemin={props.minWidth}
      aria-valuemax={props.maxWidth}
      data-sash={props.side}
      class={[
        'sy-pane-sash group absolute top-0 bottom-0 w-[8px] z-20 cursor-col-resize touch-none outline-none',
        {
          'sy-sash-left right-[-4px]': props.side === 'left',
          'sy-sash-right left-[-4px]': props.side === 'right',
          'sy-sash-active': dragging(),
        },
        props.class,
      ]}
      onPointerDown={onPointerDown}
      onPointerMove={onPointerMove}
      onPointerUp={onPointerEnd}
      onPointerCancel={onPointerEnd}
      onDblClick={() => props.onReset?.()}
      onKeyDown={onKeyDown}
    >
      <span
        aria-hidden="true"
        class={[
          'sy-sash-line absolute top-0 bottom-0 left-[3px] w-[2px] pointer-events-none transition-[background-color] duration-[var(--sy-dur-fast)] ease-[var(--sy-ease-out)] motion-reduce:transition-none',
          {
            'bg-[var(--sy-accent-tab)] delay-0': dragging(),
            'bg-transparent group-hover:bg-[var(--sy-accent-tab)] group-hover:delay-[120ms] group-focus-visible:bg-[var(--sy-accent-tab)] group-focus-visible:delay-0':
              !dragging(),
          },
        ]}
      />
      <span
        aria-hidden="true"
        class={[
          'sy-sash-grip absolute top-1/2 left-1/2 w-[3px] -translate-x-1/2 -translate-y-1/2 rounded-full pointer-events-none transition-[opacity,height,background-color] duration-[var(--sy-dur-fast)] ease-[var(--sy-ease-out)] motion-reduce:transition-none',
          {
            'h-[40px] bg-[var(--sy-accent-tab)] opacity-100 delay-0': dragging(),
            'h-[32px] bg-[var(--sy-text-muted)] opacity-[0.28] group-hover:bg-[var(--sy-accent-tab)] group-hover:opacity-95 group-hover:h-[40px] group-hover:delay-[120ms] group-focus-visible:bg-[var(--sy-accent-tab)] group-focus-visible:opacity-100 group-focus-visible:h-[40px] group-focus-visible:delay-0':
              !dragging(),
          },
        ]}
      />
    </div>
  );
}

export default PaneSash;
