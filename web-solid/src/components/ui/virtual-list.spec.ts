import { createRoot, createSignal, flush } from 'solid-js';
import { describe, expect, it } from 'vitest';
import { createVirtualizer } from './virtual-list';

describe('createVirtualizer (Solid 2.0 + @tanstack/virtual-core)', () => {
  it('computes total size and reacts to count changes without Solid 1.x adapters', () => {
    const container = document.createElement('div');
    Object.defineProperty(container, 'clientHeight', { value: 400 });
    const [count, setCount] = createSignal(50);

    const { v, dispose } = createRoot((d) => {
      const handle = createVirtualizer(() => ({
        count: count(),
        getScrollElement: () => container,
        estimateSize: () => 40,
      }));
      return { v: handle, dispose: d };
    });

    flush();
    expect(v.totalSize()).toBe(2000);

    setCount(100);
    flush();
    expect(v.totalSize()).toBe(4000);

    dispose();
  });
});
