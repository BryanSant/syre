import { render } from '@solidjs/testing-library';
import { flush } from 'solid-js';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { createCopied } from './copied';

describe('createCopied', () => {
  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  it('marks the copied key for a moment, a newer copy taking over', async () => {
    vi.useFakeTimers();
    const writeText = vi.fn(async () => undefined);
    vi.stubGlobal('navigator', { clipboard: { writeText } });
    let c!: ReturnType<typeof createCopied<string>>;
    const { unmount } = render(() => {
      c = createCopied<string>(1000);
      return <span>{c.copied()}</span>;
    });

    expect(await c.copy('a', 'alpha')).toBe(true);
    flush();
    expect(c.copied()).toBe('a');
    expect(writeText).toHaveBeenCalledWith('alpha');
    vi.advanceTimersByTime(600);
    await c.copy('b', 'beta');
    flush();
    expect(c.copied()).toBe('b');
    vi.advanceTimersByTime(600);
    flush();
    expect(c.copied()).toBe('b'); // a's timer did not clear b
    vi.advanceTimersByTime(500);
    flush();
    expect(c.copied()).toBeNull();
    unmount();
  });

  it('marks nothing when the clipboard refuses', async () => {
    vi.stubGlobal('navigator', { clipboard: { writeText: vi.fn(async () => Promise.reject(new Error('denied'))) } });
    let c!: ReturnType<typeof createCopied>;
    const { unmount } = render(() => {
      c = createCopied();
      return null;
    });
    expect(await c.copy(true, 'x')).toBe(false);
    flush();
    expect(c.copied()).toBeNull();
    unmount();
  });
});
