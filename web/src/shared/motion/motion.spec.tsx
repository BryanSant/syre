import { render } from '@solidjs/testing-library';
import { For, createSignal, flush } from 'solid-js';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import styles from '../../styles.css?raw';
import { DURATION_MS, EASE_IN_OUT, EASE_OUT, REDUCED_DURATION_MS, createFlip, exitFallbackMs, motionMs } from './motion';

interface Row {
  id: string;
  text: string;
}

/** Rows stack 20px apart in their order on the page; a detached row has no box. */
function layoutRect(this: HTMLElement): DOMRect {
  if (!this.isConnected) return new DOMRect(0, 0, 0, 0);
  const row = this.closest<HTMLElement>('[data-flip-id]');
  if (!row || row !== this) return new DOMRect(0, 0, 200, 400);
  const index = [...row.parentElement!.children].filter((c) => c.hasAttribute('data-flip-id')).indexOf(row);
  return new DOMRect(0, index * 20, 200, 20);
}

const frame = () => new Promise<void>((r) => setTimeout(r, 0));

describe('createFlip', () => {
  let animate: ReturnType<typeof vi.fn>;
  let rects: ReturnType<typeof vi.fn>;

  beforeEach(() => {
    animate = vi.fn(() => ({ cancel: vi.fn(), onfinish: null, oncancel: null }) as unknown as Animation);
    rects = vi.fn(layoutRect);
    Object.defineProperty(HTMLElement.prototype, 'animate', { configurable: true, value: animate });
    vi.spyOn(HTMLElement.prototype, 'getBoundingClientRect').mockImplementation(rects as never);
    vi.stubGlobal('requestAnimationFrame', (cb: FrameRequestCallback) => setTimeout(() => cb(0), 0) as unknown as number);
    vi.stubGlobal('cancelAnimationFrame', (id: number) => clearTimeout(id));
  });

  afterEach(() => {
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
    delete (HTMLElement.prototype as { animate?: unknown }).animate;
  });

  function mount(initial: Row[]) {
    const [rows, setRows] = createSignal<Row[]>(initial);
    let host: HTMLUListElement | undefined;
    const view = render(() => {
      createFlip({ host: () => host, keys: () => rows().map((r) => r.id) });
      return (
        <ul ref={(el) => (host = el)}>
          <For each={rows()} keyed={(r) => r.id}>
            {(r) => <li data-flip-id={r().id}>{r().text}</li>}
          </For>
        </ul>
      );
    });
    return { ...view, rows, setRows };
  }

  it('animates nothing on first paint, and measures nothing when only content changes', async () => {
    const { setRows, unmount } = mount([
      { id: 'a', text: 'A' },
      { id: 'b', text: 'B' },
    ]);
    await frame();
    await frame();
    expect(animate).not.toHaveBeenCalled();
    rects.mockClear();
    setRows([
      { id: 'a', text: 'A, streaming more' },
      { id: 'b', text: 'B' },
    ]);
    flush();
    expect(rects).not.toHaveBeenCalled();
    expect(animate).not.toHaveBeenCalled();
    unmount();
  });

  it('glides reordered rows from where they were and fades a new row in', async () => {
    const { setRows, container, unmount } = mount([
      { id: 'a', text: 'A' },
      { id: 'b', text: 'B' },
    ]);
    await frame();
    await frame();
    setRows([
      { id: 'c', text: 'C' },
      { id: 'b', text: 'B' },
      { id: 'a', text: 'A' },
    ]);
    flush();
    const calls = animate.mock.calls.map(([frames], i) => ({
      el: animate.mock.contexts[i] as HTMLElement,
      frames: frames as Keyframe[],
    }));
    const byRow = (id: string) => calls.find((c) => c.el.dataset['flipId'] === id)?.frames;
    // a was at 0 and is now at 40; b was at 20 and is still at 20.
    expect(byRow('a')?.[0]).toEqual({ transform: 'translate3d(0px, -40px, 0)' });
    expect(byRow('b')).toBeUndefined();
    expect(byRow('c')?.[0]).toMatchObject({ opacity: 0 });
    expect(container.querySelectorAll('li')).toHaveLength(3);
    unmount();
  });

  it('fades a row that left out where it was, out of reach', async () => {
    const { setRows, container, unmount } = mount([
      { id: 'a', text: 'A' },
      { id: 'b', text: 'B' },
    ]);
    await frame();
    await frame();
    setRows([{ id: 'b', text: 'B' }]);
    flush();
    const ghost = container.querySelector<HTMLElement>('li[data-leaving]');
    expect(ghost).not.toBeNull();
    expect(ghost!.textContent).toBe('A');
    expect(ghost!.getAttribute('aria-hidden')).toBe('true');
    expect(ghost!.hasAttribute('data-flip-id')).toBe(false);
    expect(ghost!.style.position).toBe('absolute');
    unmount();
  });

  it('does nothing when the user prefers reduced motion', async () => {
    vi.stubGlobal('matchMedia', (q: string) => ({ matches: q.includes('reduce'), addEventListener() {}, removeEventListener() {} }));
    const { setRows, unmount } = mount([
      { id: 'a', text: 'A' },
      { id: 'b', text: 'B' },
    ]);
    await frame();
    await frame();
    setRows([
      { id: 'b', text: 'B' },
      { id: 'a', text: 'A' },
    ]);
    flush();
    expect(animate).not.toHaveBeenCalled();
    unmount();
  });

  it('removes a leaving row even when its fade never finishes', async () => {
    const { setRows, container, unmount } = mount([
      { id: 'a', text: 'A' },
      { id: 'b', text: 'B' },
    ]);
    await frame();
    await frame();
    setRows([{ id: 'b', text: 'B' }]);
    flush();
    expect(container.querySelector('li[data-leaving]')).not.toBeNull();
    // The mocked animation never calls onfinish.
    await new Promise((r) => setTimeout(r, exitFallbackMs() + 20));
    expect(container.querySelector('li[data-leaving]')).toBeNull();
    unmount();
  });
});

/** The custom properties a rule block of styles.css sets, by name. */
function tokens(block: string): Map<string, string> {
  return new Map([...block.matchAll(/(--sy-(?:dur|ease)-[a-z-]+):\s*([^;]+);/g)].map((m) => [m[1], m[2].trim()]));
}

describe('motion tokens', () => {
  const rootBlock = styles.slice(styles.indexOf(':root {'), styles.indexOf('}', styles.indexOf('--sy-dur-exit')));
  const reducedAt = styles.indexOf('@media (prefers-reduced-motion: reduce)');
  const reducedBlock = styles.slice(reducedAt, styles.indexOf('}', reducedAt));

  it('match the CSS tokens in styles.css', () => {
    const css = tokens(rootBlock);
    for (const [name, ms] of Object.entries(DURATION_MS)) {
      expect(css.get(`--sy-dur-${name}`), name).toBe(`${ms}ms`);
    }
    expect(css.get('--sy-ease-out')).toBe(EASE_OUT);
    expect(css.get('--sy-ease-in-out')).toBe(EASE_IN_OUT);
  });

  it('match the reduced-motion tokens, and motionMs follows the media query', () => {
    const css = tokens(reducedBlock);
    for (const [name, ms] of Object.entries(REDUCED_DURATION_MS)) {
      expect(css.get(`--sy-dur-${name}`), name).toBe(`${ms}ms`);
    }
    expect(motionMs('base')).toBe(DURATION_MS.base);
    vi.stubGlobal('matchMedia', (q: string) => ({ matches: q.includes('reduce'), addEventListener() {}, removeEventListener() {} }));
    expect(motionMs('base')).toBe(0);
    expect(motionMs('exit')).toBe(REDUCED_DURATION_MS.exit);
    vi.unstubAllGlobals();
  });
});
