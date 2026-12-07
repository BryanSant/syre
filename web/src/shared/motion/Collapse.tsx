import { Show, createEffect, createSignal, onSettled, untrack } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { LEAVE_MS, animationsEnabled, disarm, rearm } from './motion';

export interface CollapseProps {
  /** Whether the collapsible region is open. */
  open: boolean;
  /** Extra classes on the outer grid wrapper (e.g. layout/shrink classes). */
  class?: string;
  /** Extra classes on the inner overflow-hidden clip container. */
  innerClass?: string;
  children?: JSX.Element;
}

const EXIT_BUFFER_MS = 60;

/**
 * Interruptible height + opacity reveal/collapse built on CSS `grid-template-rows: 0fr <-> 1fr`.
 *
 * - Keeps children mounted during exit so they collapse smoothly, then unmounts them.
 * - Re-opening mid-collapse reverses smoothly in-place without flashing or jumping.
 * - Disarms closing content (`aria-hidden`, `inert`, stripped test ids) immediately so focus
 *   and tests see the closed state right away.
 * - Mounts/unmounts synchronously when animations are disabled (`prefers-reduced-motion` or jsdom).
 */
export function Collapse(props: CollapseProps) {
  const initialOpen = untrack(() => props.open);
  const [mounted, setMounted] = createSignal(initialOpen);
  const [shown, setShown] = createSignal(initialOpen);
  let el: HTMLDivElement | undefined;
  let raf1 = 0;
  let raf2 = 0;
  let timer: ReturnType<typeof setTimeout> | undefined;

  const clearTimers = () => {
    if (raf1 && typeof cancelAnimationFrame === 'function') cancelAnimationFrame(raf1);
    if (raf2 && typeof cancelAnimationFrame === 'function') cancelAnimationFrame(raf2);
    raf1 = 0;
    raf2 = 0;
    if (timer !== undefined) {
      clearTimeout(timer);
      timer = undefined;
    }
  };

  onSettled(() => () => clearTimers());

  createEffect(
    () => props.open,
    (isOpen) => {
      clearTimers();
      if (!animationsEnabled()) {
        setMounted(isOpen);
        setShown(isOpen);
        return;
      }

      if (isOpen) {
        const wasMounted = untrack(() => mounted());
        if (!wasMounted) {
          setMounted(true);
          setShown(false);
          if (typeof requestAnimationFrame === 'function') {
            raf1 = requestAnimationFrame(() => {
              raf2 = requestAnimationFrame(() => {
                if (el) rearm(el);
                setShown(true);
              });
            });
          } else {
            setShown(true);
          }
        } else {
          if (el) rearm(el);
          setShown(true);
        }
      } else {
        if (!untrack(() => mounted())) return;
        if (el) disarm(el);
        setShown(false);
        timer = setTimeout(() => {
          timer = undefined;
          setMounted(false);
        }, LEAVE_MS + EXIT_BUFFER_MS);
      }
    },
  );

  const onTransitionEnd = (ev: TransitionEvent) => {
    if (ev.target !== el || ev.propertyName !== 'grid-template-rows') return;
    if (!props.open) {
      clearTimers();
      setMounted(false);
    }
  };

  return (
    <Show when={mounted()}>
      <div
        ref={(node) => {
          el = node;
        }}
        class={['sy-collapse', props.class]}
        data-open={shown() ? 'true' : 'false'}
        onTransitionEnd={onTransitionEnd}
      >
        <div class={['sy-collapse-inner', props.innerClass]}>{props.children}</div>
      </div>
    </Show>
  );
}
