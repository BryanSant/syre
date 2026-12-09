import { Show, createMemo } from 'solid-js';
import { durationMsBetween, formatLocalTime, formatSpanTooltip } from '../../../shared/activity-time';
import { formatDuration } from '../../../shared/duration';
import { Tooltip } from '../../../shared/Tooltip';

export interface ActivityStampProps {
  /** UTC RFC 3339 start timestamp. */
  at?: string;
  /** UTC RFC 3339 end timestamp for spanned activities. */
  endedAt?: string;
  /** Optional worker-computed monotonic duration in ms. */
  durationMs?: number;
  /** Optional waiting-on-user duration in ms. */
  waitDurationMs?: number;
  /** Show the local wall-clock timestamp (e.g. when the chat timestamps toggle is on). */
  showTime?: boolean;
  /** Show the duration alongside the timestamp (or by itself when showTime is false). */
  showDuration?: boolean;
  /** Show sub-second durations (<1s) when showDuration is true. */
  showSubsecond?: boolean;
  class?: string;
}

/**
 * Compact monospace local wall-clock timestamp and/or elapsed duration with a rich
 * local + UTC tooltip on hover.
 */
export function ActivityStamp(props: ActivityStampProps) {
  const timeText = createMemo(() => (props.showTime ? formatLocalTime(props.at, true) : ''));
  const durMs = createMemo(() =>
    props.durationMs !== undefined ? props.durationMs : durationMsBetween(props.at, props.endedAt),
  );
  const durText = createMemo(() =>
    props.showDuration
      ? formatDuration(durMs(), { subsecond: !!props.showSubsecond })
      : '',
  );
  const tooltip = createMemo(() =>
    formatSpanTooltip({
      startedAt: props.at,
      endedAt: props.endedAt,
      durationMs: durMs(),
      waitDurationMs: props.waitDurationMs,
    }),
  );
  const hasContent = createMemo(() => !!(timeText() || durText()));

  return (
    <Show when={hasContent()}>
      <Tooltip text={tooltip()} wrap>
        <time
          class={[
            'inline-flex items-center gap-1 shrink-0 font-mono-ide fs-10.5 tabular-nums text-[var(--sy-text-muted)]',
            props.class,
          ]}
          datetime={props.at || props.endedAt}
          data-testid="activity-stamp"
        >
          <Show when={timeText()}>
            {(t) => <span data-testid="activity-time">{t()}</span>}
          </Show>
          <Show when={timeText() && durText()}>
            <span aria-hidden="true">·</span>
          </Show>
          <Show when={durText()}>
            {(d) => <span data-testid="activity-duration">{d()}</span>}
          </Show>
        </time>
      </Tooltip>
    </Show>
  );
}
