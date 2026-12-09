import { flush } from 'solid-js';
import { describe, expect, it } from 'vitest';
import { BusyKeys } from './busy-keys';

describe('BusyKeys', () => {
  it('marks keys busy and clears each on its own', () => {
    const b = new BusyKeys();
    b.add('a');
    b.add('b');
    b.remove('a');
    flush();
    expect(b.has('a')).toBe(false);
    expect(b.has('b')).toBe(true);
  });
});
