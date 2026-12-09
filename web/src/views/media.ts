import { createSignal, onSettled, type Accessor } from 'solid-js';

export const PHONE_QUERY = '(max-width: 767px)';

/** Tailwind's `lg` breakpoint, where side panels sit beside the main column. */
export const WIDE_QUERY = '(min-width: 1024px)';

export function isPhoneWidth(): boolean {
  return typeof window !== 'undefined' && window.matchMedia?.(PHONE_QUERY).matches === true;
}

function createMediaQuerySignal(query: string): Accessor<boolean> {
  const initial = typeof window !== 'undefined' && window.matchMedia?.(query).matches === true;
  const [matches, setMatches] = createSignal(initial);

  onSettled(() => {
    if (typeof window === 'undefined' || !window.matchMedia) return;
    const mql = window.matchMedia(query);
    const onChange = () => setMatches(mql.matches);
    setMatches(mql.matches);
    mql.addEventListener?.('change', onChange);
    return () => mql.removeEventListener?.('change', onChange);
  });

  return matches;
}

export function usePhoneSignal(): Accessor<boolean> {
  return createMediaQuerySignal(PHONE_QUERY);
}

/** True at Tailwind's `lg` breakpoint and up. */
export function useWideSignal(): Accessor<boolean> {
  return createMediaQuerySignal(WIDE_QUERY);
}

export function useReducedMotionSignal(): Accessor<boolean> {
  return createMediaQuerySignal('(prefers-reduced-motion: reduce)');
}
