import { For, createMemo } from 'solid-js';
import {
  AUTOPILOT_LOOP_CAP_DEFAULT,
  AUTOPILOT_LOOP_CAP_MAX,
  AUTOPILOT_LOOP_CAP_MIN,
  NOT_REVERSIBLE_TIMEOUT_STOPS,
  type NotReversibleTimeout,
} from '../../core/models/question.models';

export interface AutopilotBrakesProps {
  timeout: NotReversibleTimeout;
  loopCap: number;
  onTimeout: (value: NotReversibleTimeout) => void;
  onLoopCap: (value: number) => void;
  /** Prefix of the controls' test ids, for the panels that show them. */
  testid: string;
}

/** The loop cap a field's text stands for, or null when it is not a whole number in range. */
export function parseLoopCap(text: string): number | null {
  const n = Number(text.trim());
  if (!Number.isInteger(n) || n < AUTOPILOT_LOOP_CAP_MIN || n > AUTOPILOT_LOOP_CAP_MAX) return null;
  return n;
}

/**
 * Autopilot's two brakes: how long a question that is not reversible waits for the user
 * (a slider over the seven values the hub takes, "Never" first), and how many answers
 * in a row autopilot gives in one session before it checks in.
 */
export function AutopilotBrakes(props: AutopilotBrakesProps) {
  const index = createMemo(() => {
    const i = NOT_REVERSIBLE_TIMEOUT_STOPS.findIndex((s) => s.value === props.timeout);
    return i >= 0 ? i : 0;
  });
  const stop = () => NOT_REVERSIBLE_TIMEOUT_STOPS[index()];
  const pickStop = (raw: string) => {
    const next = NOT_REVERSIBLE_TIMEOUT_STOPS[Number(raw)];
    if (next && next.value !== props.timeout) props.onTimeout(next.value);
  };
  const pickLoopCap = (field: HTMLInputElement) => {
    const n = parseLoopCap(field.value);
    if (n === null) {
      // Not a count the hub takes: the field shows the saved one again.
      field.value = String(props.loopCap);
      return;
    }
    if (n !== props.loopCap) props.onLoopCap(n);
  };

  return (
    <div class="space-y-3" data-testid={`${props.testid}-brakes`}>
      <div class="space-y-1.5">
        <div class="flex flex-wrap items-baseline justify-between gap-x-3">
          <label class="text-[var(--sy-text)] font-medium" for={`${props.testid}-not-reversible-timeout`}>
            Not-reversible questions wait for you
          </label>
          <span
            class="font-mono-ide fs-11.5 font-medium text-[var(--sy-text)]"
            data-testid={`${props.testid}-not-reversible-timeout-label`}
          >
            {stop().value === 'unlimited' ? 'Never answered for you' : `Answered after ${stop().label}`}
          </span>
        </div>
        <p class="m-0 fs-11 text-[var(--sy-text-muted)]">
          A question whose answer cannot be undone stops for you; after this long without an answer,
          autopilot handles it like a routine one.
        </p>
        <input
          id={`${props.testid}-not-reversible-timeout`}
          type="range"
          min={0}
          max={NOT_REVERSIBLE_TIMEOUT_STOPS.length - 1}
          step={1}
          class="block w-full accent-[var(--sy-blue)] cursor-pointer"
          data-testid={`${props.testid}-not-reversible-timeout`}
          aria-valuetext={stop().label}
          value={index()}
          onInput={(ev) => pickStop(ev.currentTarget.value)}
        />
        <div
          class="grid fs-10.5 font-mono-ide text-[var(--sy-text-muted)]"
          style={{ 'grid-template-columns': `repeat(${NOT_REVERSIBLE_TIMEOUT_STOPS.length}, minmax(0, 1fr))` }}
          aria-hidden="true"
        >
          <For each={NOT_REVERSIBLE_TIMEOUT_STOPS}>
            {(s, i) => (
              <span
                class={[
                  'truncate',
                  {
                    'text-left': i() === 0,
                    'text-right': i() === NOT_REVERSIBLE_TIMEOUT_STOPS.length - 1,
                    'text-center': i() > 0 && i() < NOT_REVERSIBLE_TIMEOUT_STOPS.length - 1,
                    'text-[var(--sy-text)] font-medium': i() === index(),
                  },
                ]}
                data-testid={`${props.testid}-not-reversible-stop-${s.value}`}
              >
                {s.label}
              </span>
            )}
          </For>
        </div>
      </div>

      <div class="space-y-1.5">
        <label class="flex flex-wrap items-center gap-2">
          <span class="text-[var(--sy-text)] font-medium">Check in after</span>
          <input
            type="number"
            inputmode="numeric"
            min={AUTOPILOT_LOOP_CAP_MIN}
            max={AUTOPILOT_LOOP_CAP_MAX}
            step={1}
            class="sy-field sy-field-sm w-20 font-mono-ide"
            data-testid={`${props.testid}-loop-cap`}
            aria-label="Automatic answers in a row before autopilot checks in"
            value={props.loopCap}
            onChange={(ev) => pickLoopCap(ev.currentTarget)}
          />
          <span class="text-[var(--sy-text-secondary)]">
            automatic answers in a row (default {AUTOPILOT_LOOP_CAP_DEFAULT})
          </span>
        </label>
        <p class="m-0 fs-11 text-[var(--sy-text-muted)]">
          After this many answers in one session without a word from you, the next question stops for you.
        </p>
      </div>
    </div>
  );
}
