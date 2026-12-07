import { render } from '@solidjs/testing-library';
import { createSignal, flush } from 'solid-js';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { Collapse } from './Collapse';
import { PresenceList } from './PresenceList';

interface Row {
  id: string;
  label: string;
}

describe('Collapse & PresenceList', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    Object.defineProperty(HTMLElement.prototype, 'animate', {
      configurable: true,
      value: vi.fn(() => ({ cancel: vi.fn(), onfinish: null, oncancel: null })),
    });
    vi.stubGlobal('requestAnimationFrame', (cb: FrameRequestCallback) =>
      setTimeout(() => cb(0), 16) as unknown as number,
    );
    vi.stubGlobal('cancelAnimationFrame', (id: number) => clearTimeout(id));
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
    delete (HTMLElement.prototype as { animate?: unknown }).animate;
  });

  it('Collapse opens smoothly, disarms while closing, and unmounts after exit', () => {
    const [open, setOpen] = createSignal(false);
    const { container, unmount } = render(() => (
      <Collapse open={open()}>
        <div data-testid="panel">Hello</div>
      </Collapse>
    ));
    expect(container.querySelector('[data-testid="panel"]')).toBeNull();

    setOpen(true);
    flush();
    const wrap = container.querySelector<HTMLElement>('.sy-collapse')!;
    expect(wrap).not.toBeNull();
    expect(wrap.dataset['open']).toBe('false');

    vi.advanceTimersByTime(40);
    flush();
    expect(wrap.dataset['open']).toBe('true');
    expect(container.querySelector('[data-testid="panel"]')).not.toBeNull();

    setOpen(false);
    flush();
    expect(wrap.dataset['open']).toBe('false');
    expect(wrap.getAttribute('aria-hidden')).toBe('true');
    expect(wrap.inert).toBe(true);
    expect(container.querySelector('[data-testid="panel"]')).toBeNull();

    vi.advanceTimersByTime(320);
    flush();
    expect(container.querySelector('.sy-collapse')).toBeNull();
    unmount();
  });

  it('Collapse reverses cleanly if reopened mid-exit and restores test ids', () => {
    const [open, setOpen] = createSignal(true);
    const { container, unmount } = render(() => (
      <Collapse open={open()}>
        <div data-testid="panel">Hello</div>
      </Collapse>
    ));
    const wrap = container.querySelector<HTMLElement>('.sy-collapse')!;
    expect(wrap.dataset['open']).toBe('true');

    setOpen(false);
    flush();
    expect(wrap.dataset['open']).toBe('false');
    expect(container.querySelector('[data-testid="panel"]')).toBeNull();

    vi.advanceTimersByTime(100);
    setOpen(true);
    flush();
    expect(wrap.dataset['open']).toBe('true');
    expect(wrap.getAttribute('aria-hidden')).toBeNull();
    expect(wrap.inert).toBe(false);
    expect(container.querySelector('[data-testid="panel"]')).not.toBeNull();

    vi.advanceTimersByTime(350);
    flush();
    expect(container.querySelector('[data-testid="panel"]')).not.toBeNull();
    unmount();
  });

  it('PresenceList animates new rows in, disarms leaving rows, and handles rapid churn smoothly', () => {
    const [rows, setRows] = createSignal<Row[]>([{ id: 'a', label: 'A' }]);
    const { container, unmount } = render(() => (
      <ul>
        <PresenceList each={rows()} keyOf={(r) => r.id} itemTestId="row">
          {(r) => <span data-testid="cell">{r().label}</span>}
        </PresenceList>
      </ul>
    ));

    // Initial paint is immediately present.
    expect(container.querySelectorAll('li[data-presence="present"]')).toHaveLength(1);
    // Arm after 2 frames.
    vi.advanceTimersByTime(40);

    // Add row B: starts entering, then promotes to present.
    setRows([
      { id: 'a', label: 'A' },
      { id: 'b', label: 'B' },
    ]);
    flush();
    const items = container.querySelectorAll<HTMLElement>('li.sy-presence-item');
    expect(items).toHaveLength(2);
    expect(items[1].dataset['presence']).toBe('entering');

    // Remove row B mid-enter (rapid churn): transitions to leaving & disarms immediately.
    setRows([{ id: 'a', label: 'A' }]);
    flush();
    expect(items[1].dataset['presence']).toBe('leaving');
    expect(items[1].getAttribute('aria-hidden')).toBe('true');
    expect(items[1].inert).toBe(true);
    expect(container.querySelectorAll('[data-testid="row"]')).toHaveLength(1);
    expect(container.querySelectorAll('[data-testid="cell"]')).toHaveLength(1);

    // Re-add row B mid-exit: resurrects seamlessly in place and restores test id.
    vi.advanceTimersByTime(80);
    setRows([
      { id: 'a', label: 'A' },
      { id: 'b', label: 'B' },
    ]);
    flush();
    expect(items[1].dataset['presence']).toBe('present');
    expect(items[1].inert).toBe(false);
    expect(container.querySelectorAll('[data-testid="row"]')).toHaveLength(2);
    expect(container.querySelectorAll('[data-testid="cell"]')).toHaveLength(2);

    // Remove row B again and let exit complete.
    setRows([{ id: 'a', label: 'A' }]);
    flush();
    vi.advanceTimersByTime(320);
    flush();
    expect(container.querySelectorAll('li.sy-presence-item')).toHaveLength(1);
    unmount();
  });

  it('unmounts synchronously when reduced motion is preferred', () => {
    vi.stubGlobal('matchMedia', (q: string) => ({
      matches: q.includes('reduce'),
      addEventListener() {},
      removeEventListener() {},
    }));
    const [rows, setRows] = createSignal<Row[]>([
      { id: 'a', label: 'A' },
      { id: 'b', label: 'B' },
    ]);
    const { container, unmount } = render(() => (
      <ul>
        <PresenceList each={rows()} keyOf={(r) => r.id}>
          {(r) => <span>{r().label}</span>}
        </PresenceList>
      </ul>
    ));
    vi.advanceTimersByTime(40);
    setRows([{ id: 'a', label: 'A' }]);
    flush();
    expect(container.querySelectorAll('li.sy-presence-item')).toHaveLength(1);
    unmount();
  });
});
