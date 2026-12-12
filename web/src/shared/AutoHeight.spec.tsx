import { render } from '@solidjs/testing-library';
import { flush } from 'solid-js';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AUTO_HEIGHT_MS, AutoHeight } from './AutoHeight';

class FakeResizeObserver {
  static last: FakeResizeObserver | null = null;
  constructor(readonly callback: ResizeObserverCallback) {
    FakeResizeObserver.last = this;
  }
  observe() {}
  unobserve() {}
  disconnect() {}
  fire() {
    this.callback([], this as unknown as ResizeObserver);
  }
}

function setContentHeight(el: HTMLElement, height: number) {
  el.getBoundingClientRect = () => ({ height }) as DOMRect;
}

describe('AutoHeight', () => {
  beforeEach(() => {
    vi.stubGlobal('ResizeObserver', FakeResizeObserver);
  });
  afterEach(() => {
    vi.unstubAllGlobals();
    vi.useRealTimers();
    FakeResizeObserver.last = null;
  });

  function mount() {
    const view = render(() => (
      <AutoHeight>
        <p>content</p>
      </AutoHeight>
    ));
    flush();
    const outer = view.container.querySelector<HTMLElement>('[data-auto-height]')!;
    const inner = outer.firstElementChild as HTMLElement;
    return { view, outer, inner, ro: FakeResizeObserver.last! };
  }

  it('opens at its size, then glides and clips only while a change animates', () => {
    vi.useFakeTimers();
    const { view, outer, inner, ro } = mount();
    expect(ro).not.toBeNull();

    setContentHeight(inner, 120);
    ro.fire();
    expect(outer.style.height).toBe('120px');
    expect(outer.style.transition).toBe('none');
    expect(outer.style.overflow).toBe('');

    setContentHeight(inner, 200);
    ro.fire();
    expect(outer.style.height).toBe('200px');
    expect(outer.style.transition).toContain(`height ${AUTO_HEIGHT_MS}ms`);
    expect(outer.style.overflow).toBe('hidden');

    // The end of the height transition unclips the box (focus rings show again).
    const end = new Event('transitionend') as TransitionEvent;
    Object.defineProperty(end, 'propertyName', { value: 'height' });
    outer.dispatchEvent(end);
    expect(outer.style.overflow).toBe('');

    // Without a transitionend (a hidden tab) a timer unclips it.
    setContentHeight(inner, 90);
    ro.fire();
    expect(outer.style.overflow).toBe('hidden');
    vi.advanceTimersByTime(AUTO_HEIGHT_MS + 100);
    expect(outer.style.overflow).toBe('');
    view.unmount();
  });

  it('follows at once under reduced motion', () => {
    vi.stubGlobal('matchMedia', (q: string) => ({ matches: q.includes('reduce') }) as MediaQueryList);
    const { view, outer, inner, ro } = mount();
    setContentHeight(inner, 100);
    ro.fire();
    setContentHeight(inner, 300);
    ro.fire();
    expect(outer.style.height).toBe('300px');
    expect(outer.style.transition).toBe('none');
    expect(outer.style.overflow).toBe('');
    view.unmount();
  });
});
