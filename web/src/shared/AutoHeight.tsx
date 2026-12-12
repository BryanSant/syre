import { onSettled } from 'solid-js';
import type { JSX } from '@solidjs/web';

/** How long the height glides, and on what curve. */
export const AUTO_HEIGHT_MS = 220;
const AUTO_HEIGHT_EASE = 'cubic-bezier(0.2, 0.8, 0.2, 1)';
/** When overflow comes back if the transition's end never arrives (a hidden tab). */
const SETTLE_SLACK_MS = 60;

function reducedMotion(): boolean {
  return (
    typeof window !== 'undefined' &&
    typeof window.matchMedia === 'function' &&
    window.matchMedia('(prefers-reduced-motion: reduce)').matches
  );
}

interface AutoHeightProps {
  /** Classes on the outer (height-animated) element. */
  class?: string;
  /** Classes on the inner (measured) element: padding and layout belong here. */
  innerClass?: string;
  children?: JSX.Element;
}

/**
 * A box whose height glides to its content's height whenever the content grows or shrinks.
 *
 * It does not transition to `height: auto` (`interpolate-size` is missing from the desktop
 * app's WebKit): a ResizeObserver measures the inner element and writes its height in pixels
 * on the outer one, which transitions `height`. The first measure is written without a
 * transition, so the box opens at its size. While a change animates the outer element clips
 * (`overflow: hidden`); it unclips once the transition ends, so focus rings are not cut.
 * Under prefers-reduced-motion the height follows at once. Without ResizeObserver (old
 * engines) the box simply stays `auto`.
 */
export function AutoHeight(props: AutoHeightProps) {
  let outer: HTMLDivElement | undefined;
  let inner: HTMLDivElement | undefined;

  onSettled(() => {
    const box = outer;
    const content = inner;
    if (!box || !content || typeof ResizeObserver === 'undefined') return;
    let measured = -1;
    let settleTimer: ReturnType<typeof setTimeout> | undefined;

    const settle = () => {
      clearTimeout(settleTimer);
      settleTimer = undefined;
      box.style.overflow = '';
    };
    // Only the end of a transition: a cancel means a newer change took over mid-way and is
    // still running, so the box stays clipped until that one ends (or its timer fires).
    const onEnd = (ev: TransitionEvent) => {
      if (ev.target === box && ev.propertyName === 'height') settle();
    };

    const apply = () => {
      const next = content.getBoundingClientRect().height;
      if (next === measured) return;
      const first = measured < 0;
      measured = next;
      if (first || reducedMotion()) {
        box.style.transition = 'none';
        box.style.height = `${next}px`;
        settle();
        return;
      }
      box.style.transition = `height ${AUTO_HEIGHT_MS}ms ${AUTO_HEIGHT_EASE}`;
      box.style.overflow = 'hidden';
      box.style.height = `${next}px`;
      clearTimeout(settleTimer);
      settleTimer = setTimeout(settle, AUTO_HEIGHT_MS + SETTLE_SLACK_MS);
    };

    const ro = new ResizeObserver(apply);
    ro.observe(content);
    box.addEventListener('transitionend', onEnd);
    return () => {
      ro.disconnect();
      clearTimeout(settleTimer);
      box.removeEventListener('transitionend', onEnd);
    };
  });

  return (
    <div
      ref={(el) => {
        outer = el;
      }}
      class={props.class}
      data-auto-height=""
    >
      <div
        ref={(el) => {
          inner = el;
        }}
        class={['flow-root', props.innerClass]}
      >
        {props.children}
      </div>
    </div>
  );
}

export default AutoHeight;
