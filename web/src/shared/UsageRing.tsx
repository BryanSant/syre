import { createMemo } from 'solid-js';

const CIRCUMFERENCE = 2 * Math.PI * 7.5;

export interface UsageRingProps {
  percent?: number;
  tone?: 'ok' | 'warning' | 'exhausted' | string;
  size?: number;
  class?: string;
}

/** A tiny circular usage gauge: blue, amber near the limit, red when exhausted. Decorative. */
export function UsageRing(props: UsageRingProps) {
  const size = () => props.size ?? 14;

  const dash = createMemo(() => {
    const p = Math.max(0, Math.min(100, props.percent ?? 0)) / 100;
    return `${(p * CIRCUMFERENCE).toFixed(2)} ${CIRCUMFERENCE.toFixed(2)}`;
  });

  const color = createMemo(() => {
    switch (props.tone) {
      case 'exhausted':
        return 'var(--sy-red)';
      case 'warning':
        return 'var(--sy-amber)';
      default:
        return 'var(--sy-blue)';
    }
  });

  return (
    <span aria-hidden="true" class={['inline-flex shrink-0', props.class]}>
      <svg width={size()} height={size()} viewBox="0 0 20 20">
        <circle
          cx="10"
          cy="10"
          r="7.5"
          fill="none"
          stroke="rgba(255,255,255,0.12)"
          stroke-width="2.5"
        />
        <circle
          cx="10"
          cy="10"
          r="7.5"
          fill="none"
          stroke={color()}
          stroke-width="2.5"
          stroke-linecap="round"
          stroke-dasharray={dash()}
          transform="rotate(-90 10 10)"
        />
      </svg>
    </span>
  );
}

export default UsageRing;
