import { describe, expect, it, vi } from 'vitest';
import { loadOnce } from './document-renderers';

describe('loadOnce', () => {
  it('keeps a loaded renderer but tries a failed load again', async () => {
    const load = vi
      .fn<() => Promise<string>>()
      .mockRejectedValueOnce(new Error('offline'))
      .mockResolvedValue('mermaid');
    const get = loadOnce(load);
    await expect(get()).rejects.toThrow('offline');
    await expect(get()).resolves.toBe('mermaid');
    await expect(get()).resolves.toBe('mermaid');
    expect(load).toHaveBeenCalledTimes(2);
  });
});
