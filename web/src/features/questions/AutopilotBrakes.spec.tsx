import { fireEvent, render, screen } from '@solidjs/testing-library';
import { createSignal, flush } from 'solid-js';
import { describe, expect, it, vi } from 'vitest';
import {
  NOT_REVERSIBLE_TIMEOUT_STOPS,
  type NotReversibleTimeout,
} from '../../core/models/question.models';
import { AutopilotBrakes, parseLoopCap } from './AutopilotBrakes';

function mount(initial: { timeout?: NotReversibleTimeout; loopCap?: number } = {}) {
  const [timeout, setTimeout] = createSignal<NotReversibleTimeout>(initial.timeout ?? 'unlimited');
  const [loopCap, setLoopCap] = createSignal(initial.loopCap ?? 5);
  const onTimeout = vi.fn((v: NotReversibleTimeout) => void setTimeout(v));
  const onLoopCap = vi.fn((n: number) => void setLoopCap(n));
  const view = render(() => (
    <AutopilotBrakes testid="t" timeout={timeout()} loopCap={loopCap()} onTimeout={onTimeout} onLoopCap={onLoopCap} />
  ));
  return { onTimeout, onLoopCap, done: () => view.unmount() };
}

const slider = () => screen.getByTestId<HTMLInputElement>('t-not-reversible-timeout');
const label = () => screen.getByTestId('t-not-reversible-timeout-label');
const cap = () => screen.getByTestId<HTMLInputElement>('t-loop-cap');

describe('AutopilotBrakes (not-reversible timeout slider)', () => {
  it('has exactly the seven values the hub takes, Never first, each labelled', () => {
    const t = mount();

    expect(NOT_REVERSIBLE_TIMEOUT_STOPS.map((s) => s.value)).toEqual(['unlimited', '1h', '30m', '15m', '10m', '5m', '1m']);
    expect(slider()).toHaveAttribute('min', '0');
    expect(slider()).toHaveAttribute('max', '6');
    expect(slider()).toHaveAttribute('step', '1');
    expect(NOT_REVERSIBLE_TIMEOUT_STOPS.map((s) => screen.getByTestId(`t-not-reversible-stop-${s.value}`).textContent)).toEqual([
      'Never',
      '1h',
      '30m',
      '15m',
      '10m',
      '5m',
      '1m',
    ]);
    // Unlimited is the default, at the slider's first stop.
    expect(slider()).toHaveValue('0');
    expect(slider()).toHaveAttribute('aria-valuetext', 'Never');
    expect(label()).toHaveTextContent('Never answered for you');

    t.done();
  });

  it('each stop saves its value and says what it does', async () => {
    const t = mount();

    for (const [i, stop] of NOT_REVERSIBLE_TIMEOUT_STOPS.entries()) {
      if (i === 0) continue;
      await fireEvent.input(slider(), { target: { value: String(i) } });
      flush();
      expect(t.onTimeout).toHaveBeenLastCalledWith(stop.value);
      expect(slider()).toHaveAttribute('aria-valuetext', stop.label);
      expect(label()).toHaveTextContent(`Answered after ${stop.label}`);
    }
    await fireEvent.input(slider(), { target: { value: '0' } });
    flush();
    expect(t.onTimeout).toHaveBeenLastCalledWith('unlimited');
    expect(label()).toHaveTextContent('Never answered for you');
    expect(t.onTimeout).toHaveBeenCalledTimes(7);

    t.done();
  });

  it('shows the saved value, and one plain sentence for each brake', () => {
    const t = mount({ timeout: '15m', loopCap: 12 });

    expect(slider()).toHaveValue('3');
    expect(label()).toHaveTextContent('Answered after 15m');
    expect(cap()).toHaveValue(12);
    const text = screen.getByTestId('t-brakes').textContent ?? '';
    expect(text).toContain('A question whose answer cannot be undone stops for you; after this long without an answer, autopilot handles it like a routine one.');
    expect(text).toContain('After this many answers in one session without a word from you, the next question stops for you.');

    t.done();
  });
});

describe('AutopilotBrakes (loop cap)', () => {
  it('takes whole numbers from 1 to 50 and nothing else', () => {
    expect(parseLoopCap('1')).toBe(1);
    expect(parseLoopCap(' 50 ')).toBe(50);
    expect(parseLoopCap('5')).toBe(5);
    for (const bad of ['0', '51', '-3', '2.5', '', 'many']) expect(parseLoopCap(bad)).toBeNull();
  });

  it('saves a count in range, and puts the saved one back for one that is not', async () => {
    const t = mount();

    expect(cap()).toHaveValue(5);
    expect(cap()).toHaveAttribute('min', '1');
    expect(cap()).toHaveAttribute('max', '50');
    await fireEvent.change(cap(), { target: { value: '9' } });
    flush();
    expect(t.onLoopCap).toHaveBeenLastCalledWith(9);
    expect(cap()).toHaveValue(9);

    await fireEvent.change(cap(), { target: { value: '80' } });
    flush();
    expect(t.onLoopCap).toHaveBeenCalledTimes(1);
    expect(cap()).toHaveValue(9);

    t.done();
  });
});
