import { For } from 'solid-js';
import { ActivitySpinner } from './ActivitySpinner';
import { Popover } from './Popover';
import { SPINNER_LABEL_COLORS, type SpinnerMachine, type SpinnerState } from './spinner-logic';

const SAMPLE: SpinnerMachine = { name: 'desk', load: 0.35, cause: 'cpu' };
const LOADS = [0.1, 0.5, 0.7, 0.95] as const;
const STATES: ReadonlyArray<{ state: SpinnerState; word: string; coarse?: boolean }> = [
  { state: 'thinking', word: 'thinking' },
  { state: 'working', word: 'working (a tool runs)' },
  { state: 'speaking', word: 'outputting' },
  { state: 'asking', word: 'asks you' },
  { state: 'held', word: 'held / suspended' },
  { state: 'you', word: 'you have control' },
  { state: 'queued', word: 'queued' },
  { state: 'idle', word: 'idle (open, between turns)' },
  { state: 'done', word: 'done' },
  { state: 'error', word: 'error' },
  { state: 'working', word: 'observed (coarse)', coarse: true },
];

/** "What the spinners mean": a small popover legend of the ring states and the load fill. */
export function SpinnerLegend() {
  return (
    <Popover
      label="What the spinners mean"
      role="dialog"
      placement="bottom-end"
      closeOnSelect={false}
      panelClass="w-[320px] p-3 !rounded-[var(--sy-radius-lg)]"
      trigger="what the spinners mean"
      triggerClass="sy-focusable rounded-sm fs-11.5 text-[var(--sy-blue)] hover:opacity-80 hover:underline cursor-pointer"
      triggerTestId="spinner-legend"
    >
      <p class="m-0 mb-2.5 fs-12 leading-snug text-[var(--sy-text-secondary)]">
        The fill shows load (light blue → amber → red): host load on machine avatars, and each
        session’s own CPU and memory share on pipeline rows. The ring is what the agent is doing.
      </p>
      <ul class="m-0 p-0 list-none grid grid-cols-2 gap-x-3 gap-y-2">
        <For each={STATES}>
          {(s) => (
            <li class="flex items-center gap-2 fs-12">
              <ActivitySpinner
                state={s.state}
                machines={s.state === 'queued' ? [] : [SAMPLE]}
                coarse={!!s.coarse}
                size={24}
                label={s.word}
              />
              <span style={{ color: SPINNER_LABEL_COLORS[s.state] }}>{s.word}</span>
            </li>
          )}
        </For>
      </ul>
      <div class="mt-3 flex items-center gap-2 fs-11.5 text-[var(--sy-text-secondary)]">
        <For each={LOADS}>
          {(h) => (
            <ActivitySpinner
              state="working"
              machines={[{ name: 'machine', load: h, cause: 'cpu' }]}
              size={22}
            />
          )}
        </For>
        <span>light → heavy</span>
      </div>
    </Popover>
  );
}

export default SpinnerLegend;
