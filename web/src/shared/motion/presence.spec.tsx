import { render } from '@solidjs/testing-library';
import { createSignal, flush } from 'solid-js';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import styles from '../../styles.css?raw';
import { Collapse } from './Collapse';
import { exitFallbackMs } from './motion';
import { PresenceList } from './PresenceList';

interface Row {
  id: string;
  label: string;
}

const FRAME = 16;
/** Two frames: what afterPaint (and arming after the first paint) waits for. */
const PAINT = FRAME * 2 + 1;

function tick(ms: number) {
  vi.advanceTimersByTime(ms);
  flush();
}

function transitionEnd(el: Element, propertyName: string) {
  const ev = new Event('transitionend', { bubbles: true });
  Object.defineProperty(ev, 'propertyName', { value: propertyName });
  el.dispatchEvent(ev);
  flush();
}

function reduceMotion() {
  vi.stubGlobal('matchMedia', (q: string) => ({
    matches: q.includes('reduce'),
    addEventListener() {},
    removeEventListener() {},
  }));
}

/** The selector of the styles.css rule that gives a row its share of the list's gap. */
function gapSelector(): string {
  const m = /([^{}]+)\{\s*margin-block-start:\s*var\(--sy-presence-gap\);?\s*\}/.exec(styles);
  if (!m) throw new Error('styles.css has no rule setting margin-block-start: var(--sy-presence-gap)');
  return m[1]!.replace(/\/\*[\s\S]*?\*\//g, '').trim();
}

const rowsOf = (...ids: string[]): Row[] => ids.map((id) => ({ id, label: id.toUpperCase() }));

beforeEach(() => {
  vi.useFakeTimers();
  // A browser: Element.animate exists, so the animated path runs.
  Object.defineProperty(HTMLElement.prototype, 'animate', {
    configurable: true,
    value: vi.fn(() => ({ cancel: vi.fn(), onfinish: null, oncancel: null })),
  });
  vi.stubGlobal('requestAnimationFrame', (cb: FrameRequestCallback) => setTimeout(() => cb(0), FRAME) as unknown as number);
  vi.stubGlobal('cancelAnimationFrame', (id: number) => clearTimeout(id));
});

afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  delete (HTMLElement.prototype as { animate?: unknown }).animate;
});

describe('PresenceList', () => {
  function mount(initial: Row[], opts: { reset?: () => unknown; gap?: number } = {}) {
    const [rows, setRows] = createSignal<Row[]>(initial);
    const view = render(() => (
      <ul>
        <PresenceList each={rows()} keyOf={(r) => r.id} itemTestId="row" reset={opts.reset} gap={opts.gap}>
          {(r, i) => (
            <button type="button" data-testid={`btn-${r().id}`} data-index={i()}>
              {r().label}
            </button>
          )}
        </PresenceList>
      </ul>
    ));
    const item = (id: string) =>
      [...view.container.querySelectorAll<HTMLElement>('li.sy-presence-item')].find((li) => li.textContent === id.toUpperCase());
    const states = () =>
      [...view.container.querySelectorAll<HTMLElement>('li.sy-presence-item')].map(
        (li) => `${li.textContent}:${li.dataset['presence']}`,
      );
    return { ...view, rows, setRows, item, states };
  }

  it('shows the first rows at once, and a row added later grows in after one paint', () => {
    const { setRows, states, unmount } = mount(rowsOf('a'));
    expect(states()).toEqual(['A:present']);
    tick(PAINT);

    setRows(rowsOf('a', 'b'));
    flush();
    expect(states()).toEqual(['A:present', 'B:entering']);
    tick(PAINT);
    expect(states()).toEqual(['A:present', 'B:present']);
    unmount();
  });

  it('keeps a leaving row in its place, inert, hidden and without test ids, until its fade ends', () => {
    const { container, setRows, item, states, unmount } = mount(rowsOf('a', 'b', 'c'));
    tick(PAINT);
    const b = item('b')!;

    setRows(rowsOf('a', 'c'));
    flush();
    expect(states()).toEqual(['A:present', 'B:leaving', 'C:present']);
    expect(b.getAttribute('aria-hidden')).toBe('true');
    expect(b.inert).toBe(true);
    expect(b.hasAttribute('data-testid')).toBe(false);
    expect(container.querySelector('[data-testid="btn-b"]')).toBeNull();
    expect(container.querySelectorAll('[data-testid="row"]')).toHaveLength(2);

    // A child's transition, or the height's, doesn't end the exit; the row's fade does.
    transitionEnd(b.firstElementChild!, 'opacity');
    transitionEnd(b, 'grid-template-rows');
    expect(item('b')).toBe(b);
    transitionEnd(b, 'opacity');
    expect(states()).toEqual(['A:present', 'C:present']);
    expect(b.isConnected).toBe(false);
    unmount();
  });

  it('removes a leaving row after the fallback when transitionend never comes', () => {
    const { setRows, states, unmount } = mount(rowsOf('a', 'b'));
    tick(PAINT);
    setRows(rowsOf('a'));
    flush();
    tick(exitFallbackMs() - 1);
    expect(states()).toEqual(['A:present', 'B:leaving']);
    tick(1);
    expect(states()).toEqual(['A:present']);
    unmount();
  });

  it('grows a leaving row back from where it was when its key returns, on the same node', () => {
    const { container, setRows, item, states, unmount } = mount(rowsOf('a', 'b'));
    tick(PAINT);
    const b = item('b')!;

    setRows(rowsOf('a'));
    flush();
    tick(80);
    setRows(rowsOf('a', 'b'));
    flush();
    expect(states()).toEqual(['A:present', 'B:present']);
    expect(item('b')).toBe(b);
    expect(b.inert).toBe(false);
    expect(b.hasAttribute('aria-hidden')).toBe(false);
    expect(b.dataset['testid']).toBe('row');
    expect(container.querySelector('[data-testid="btn-b"]')).not.toBeNull();

    // The old exit's fallback must not take it away.
    tick(exitFallbackMs() * 2);
    expect(states()).toEqual(['A:present', 'B:present']);
    unmount();
  });

  it('shrinks a row removed mid-grow from where it got to, and drops one that never started', () => {
    const { setRows, states, unmount } = mount(rowsOf('a'));
    tick(PAINT);

    // Added and removed before it was painted shut: nothing to shrink.
    setRows(rowsOf('a', 'b'));
    flush();
    setRows(rowsOf('a'));
    flush();
    expect(states()).toEqual(['A:present']);
    // Its pending paint must not bring it back as present later.
    tick(PAINT);
    expect(states()).toEqual(['A:present']);

    // Added, removed and added again within one frame: it still waits a full paint shut.
    setRows(rowsOf('a', 'b'));
    flush();
    tick(FRAME);
    setRows(rowsOf('a'));
    flush();
    setRows(rowsOf('a', 'b'));
    flush();
    tick(FRAME + 1);
    expect(states()).toEqual(['A:present', 'B:entering']);
    tick(PAINT);
    expect(states()).toEqual(['A:present', 'B:present']);
    setRows(rowsOf('a'));
    flush();
    tick(exitFallbackMs());

    // Painted and growing, then removed: it leaves.
    setRows(rowsOf('a', 'c'));
    flush();
    tick(PAINT);
    expect(states()).toEqual(['A:present', 'C:present']);
    setRows(rowsOf('a'));
    flush();
    expect(states()).toEqual(['A:present', 'C:leaving']);
    tick(exitFallbackMs());
    expect(states()).toEqual(['A:present']);
    unmount();
  });

  it('changes nothing on an update with the same keys: same nodes, same states, new content', () => {
    const { setRows, item, states, unmount } = mount(rowsOf('a'));
    tick(PAINT);
    const a = item('a')!;
    setRows(rowsOf('a', 'b'));
    flush();
    const b = item('b')!;

    // A poll lands mid-grow with new objects for the same keys.
    tick(FRAME);
    setRows([
      { id: 'a', label: 'A' },
      { id: 'b', label: 'B' },
    ]);
    flush();
    expect(states()).toEqual(['A:present', 'B:entering']);
    // It grows on the first schedule, not one restarted by the poll.
    tick(FRAME + 1);
    expect(states()).toEqual(['A:present', 'B:present']);

    setRows([
      { id: 'a', label: 'A' },
      { id: 'b', label: 'B' },
    ]);
    flush();
    expect(item('a')).toBe(a);
    expect(item('b')).toBe(b);
    expect(states()).toEqual(['A:present', 'B:present']);
    unmount();
  });

  it('keeps keyboard focus on a row that stays while others come, go and reorder', () => {
    const { container, setRows, unmount } = mount(rowsOf('a', 'b', 'c'));
    tick(PAINT);
    const btn = container.querySelector<HTMLButtonElement>('[data-testid="btn-b"]')!;
    btn.focus();
    expect(document.activeElement).toBe(btn);

    setRows(rowsOf('z', 'b', 'c'));
    flush();
    expect(document.activeElement).toBe(btn);
    // Moving a node blurs what is focused in it: some of these orders must move B's row.
    for (const order of [['c', 'b'], ['b', 'c'], ['c', 'd', 'b'], ['b', 'd', 'c'], ['d', 'c', 'b']]) {
      setRows(rowsOf(...order));
      flush();
      expect(document.activeElement, order.join()).toBe(btn);
    }
    tick(exitFallbackMs());
    expect(document.activeElement).toBe(btn);
    unmount();
  });

  it('numbers rows among those not leaving', () => {
    const { container, setRows, unmount } = mount(rowsOf('a', 'b', 'c'));
    tick(PAINT);
    setRows(rowsOf('b', 'c'));
    flush();
    const index = (id: string) => container.querySelector<HTMLElement>(`[data-testid="row"] [data-testid="btn-${id}"]`)?.dataset['index'];
    expect(index('b')).toBe('0');
    expect(index('c')).toBe('1');
    unmount();
  });

  it('shows the new rows at once when reset changes', () => {
    const [view, setView] = createSignal('mine');
    const { setRows, states, unmount } = mount(rowsOf('a', 'b'), { reset: view });
    tick(PAINT);
    setView('all');
    setRows(rowsOf('c'));
    flush();
    expect(states()).toEqual(['C:present']);
    unmount();
  });

  it('is instant under reduced motion', () => {
    reduceMotion();
    const { setRows, states, unmount } = mount(rowsOf('a', 'b'));
    tick(PAINT);
    setRows(rowsOf('a', 'c'));
    flush();
    expect(states()).toEqual(['A:present', 'C:present']);
    unmount();
  });

  it('spaces a row from the one before only while both are present, so no gap drops when a row goes', () => {
    const spaced = gapSelector();
    const { setRows, item, unmount } = mount(rowsOf('a', 'b', 'c'), { gap: 1.5 });
    const gaps = (...ids: string[]) => ids.map((id) => item(id)!.matches(spaced));
    tick(PAINT);
    expect(gaps('a', 'b', 'c')).toEqual([false, true, true]);
    expect(item('a')!.style.getPropertyValue('--sy-presence-gap')).toBe('calc(var(--spacing) * 1.5)');

    // The last row leaves: its gap shrinks with it, and the row before has none to lose.
    setRows(rowsOf('a', 'b'));
    flush();
    expect(gaps('a', 'b', 'c')).toEqual([false, true, false]);
    tick(exitFallbackMs());
    expect(gaps('a', 'b')).toEqual([false, true]);

    // The first row leaves: the row after it gives up its gap as it shrinks.
    setRows(rowsOf('b'));
    flush();
    expect(gaps('a', 'b')).toEqual([false, false]);
    tick(exitFallbackMs());
    expect(gaps('b')).toEqual([false]);

    // An entering row gains its gap as it grows.
    setRows(rowsOf('b', 'd'));
    flush();
    expect(gaps('b', 'd')).toEqual([false, false]);
    tick(PAINT);
    expect(gaps('b', 'd')).toEqual([false, true]);
    unmount();
  });

  it('sets a zero gap on rows of a list without one, so they never inherit one from outside', () => {
    const { item, unmount } = mount(rowsOf('a'));
    expect(item('a')!.style.getPropertyValue('--sy-presence-gap')).toBe('0px');
    unmount();
  });

  it('leaves no timer behind when unmounted mid-exit', () => {
    const { setRows, unmount } = mount(rowsOf('a', 'b'));
    tick(PAINT);
    setRows(rowsOf('a', 'c'));
    flush();
    unmount();
    expect(vi.getTimerCount()).toBe(0);
  });
});

describe('Collapse', () => {
  function mount(initial: boolean) {
    const [open, setOpen] = createSignal(initial);
    const [label, setLabel] = createSignal('Hello');
    const view = render(() => (
      <Collapse when={open() && label()} class="shrink-0">
        {(text) => <div data-testid="panel">{text()}</div>}
      </Collapse>
    ));
    const region = () => view.container.querySelector<HTMLElement>('.sy-presence-item');
    const state = () => region()?.dataset['presence'] ?? 'gone';
    return { ...view, setOpen, setLabel, region, state };
  }

  it('is open at once on first paint, with its class on the region', () => {
    const { region, state, unmount } = mount(true);
    expect(state()).toBe('present');
    expect(region()!.classList.contains('shrink-0')).toBe(true);
    unmount();
  });

  it('opens and shuts at once before the first paint', () => {
    const { setOpen, state, unmount } = mount(false);
    setOpen(true);
    flush();
    expect(state()).toBe('present');
    setOpen(false);
    flush();
    expect(state()).toBe('gone');
    unmount();
  });

  it('grows open after one paint, and is not in the DOM once shut', () => {
    const { container, setOpen, region, state, unmount } = mount(false);
    tick(PAINT);
    expect(state()).toBe('gone');

    setOpen(true);
    flush();
    expect(state()).toBe('entering');
    tick(PAINT);
    expect(state()).toBe('present');

    setOpen(false);
    flush();
    const el = region()!;
    expect(state()).toBe('leaving');
    expect(el.inert).toBe(true);
    expect(el.getAttribute('aria-hidden')).toBe('true');
    expect(container.querySelector('[data-testid="panel"]')).toBeNull();
    transitionEnd(el, 'opacity');
    expect(state()).toBe('gone');
    unmount();
  });

  it('shuts after the fallback when transitionend never comes', () => {
    const { setOpen, state, unmount } = mount(true);
    tick(PAINT);
    setOpen(false);
    flush();
    tick(exitFallbackMs());
    expect(state()).toBe('gone');
    unmount();
  });

  it('reverses from where it is when reopened while shutting, keeping its content', () => {
    const { container, setOpen, region, state, unmount } = mount(true);
    tick(PAINT);
    const el = region()!;
    const panel = container.querySelector('[data-testid="panel"]');

    setOpen(false);
    flush();
    tick(100);
    setOpen(true);
    flush();
    expect(state()).toBe('present');
    expect(region()).toBe(el);
    expect(el.inert).toBe(false);
    expect(container.querySelector('[data-testid="panel"]')).toBe(panel);
    tick(exitFallbackMs() * 2);
    expect(state()).toBe('present');
    unmount();
  });

  it('goes at once when shut before it started to grow', () => {
    const { setOpen, state, unmount } = mount(false);
    tick(PAINT);
    setOpen(true);
    flush();
    setOpen(false);
    flush();
    expect(state()).toBe('gone');
    tick(PAINT);
    expect(state()).toBe('gone');
    unmount();
  });

  it('does not restart when what it reads changes but open does not', () => {
    const { setOpen, setLabel, region, state, unmount } = mount(false);
    tick(PAINT);
    setOpen(true);
    flush();
    const el = region()!;
    tick(FRAME);
    setLabel('Hello again');
    flush();
    tick(FRAME + 1);
    expect(state()).toBe('present');
    setLabel('And again');
    flush();
    expect(region()).toBe(el);
    expect(el.textContent).toBe('And again');
    unmount();
  });

  it('takes plain children too', () => {
    const [open, setOpen] = createSignal(true);
    const view = render(() => (
      <Collapse when={open()}>
        <p>Plain</p>
      </Collapse>
    ));
    expect(view.container.textContent).toBe('Plain');
    setOpen(false);
    flush();
    expect(view.container.textContent).toBe('');
    view.unmount();
  });

  it('shuts showing the value it was open with, not an emptied box', () => {
    const { setLabel, region, state, unmount } = mount(true);
    tick(PAINT);
    setLabel('');
    flush();
    expect(state()).toBe('leaving');
    expect(region()!.textContent).toBe('Hello');
    tick(exitFallbackMs());
    expect(state()).toBe('gone');
    unmount();
  });

  it('shuts once, with its rows, when the list it shows empties: the rows do not shrink out inside it first', () => {
    const [rows, setRows] = createSignal<Row[]>(rowsOf('a', 'b'));
    const view = render(() => (
      <Collapse when={rows().length > 0 && rows()}>
        {(shown) => (
          <ul>
            <PresenceList each={shown()} keyOf={(r) => r.id}>
              {(r) => <span>{r().label}</span>}
            </PresenceList>
          </ul>
        )}
      </Collapse>
    ));
    const region = () => view.container.querySelector<HTMLElement>('div.sy-presence-item');
    const rowStates = () =>
      [...view.container.querySelectorAll<HTMLElement>('li.sy-presence-item')].map(
        (li) => `${li.textContent}:${li.dataset['presence']}`,
      );
    tick(PAINT);

    // One row goes while others stay: it shrinks out inside the open region.
    setRows(rowsOf('a'));
    flush();
    expect(region()!.dataset['presence']).toBe('present');
    expect(rowStates()).toEqual(['A:present', 'B:leaving']);
    tick(exitFallbackMs());
    expect(rowStates()).toEqual(['A:present']);

    // The last row goes: the region shuts around it, and the row stays as it was.
    setRows([]);
    flush();
    expect(region()!.dataset['presence']).toBe('leaving');
    expect(rowStates()).toEqual(['A:present']);
    tick(exitFallbackMs());
    expect(region()).toBeNull();
    view.unmount();
  });

  it('is instant under reduced motion', () => {
    reduceMotion();
    const { setOpen, state, unmount } = mount(true);
    tick(PAINT);
    setOpen(false);
    flush();
    expect(state()).toBe('gone');
    setOpen(true);
    flush();
    expect(state()).toBe('present');
    unmount();
  });
});
