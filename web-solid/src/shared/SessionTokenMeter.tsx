import { Show, createMemo } from 'solid-js';
import { type SessionTokenTotals, sessionTokenSummary } from './token-format';
import { Tooltip } from './Tooltip';

export interface SessionTokenMeterProps {
  totals?: SessionTokenTotals | null;
  class?: string;
}

/** Compact cumulative input/output token meter for session headers. Hidden when zero. */
export function SessionTokenMeter(props: SessionTokenMeterProps) {
  const summary = createMemo(() => sessionTokenSummary(props.totals));

  return (
    <Show when={summary()}>
      {(s) => (
        <Tooltip text={s().tooltip}>
          <span
            class={[
              'font-mono-ide fs-11 text-[var(--sy-text-muted)] tabular-nums whitespace-nowrap shrink-0',
              props.class,
            ]}
            data-testid="session-token-meter"
          >
            {s().label}
          </span>
        </Tooltip>
      )}
    </Show>
  );
}

export default SessionTokenMeter;
