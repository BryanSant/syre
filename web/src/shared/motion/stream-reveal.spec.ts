import { describe, expect, it } from 'vitest';
import { nextStreamLength } from './stream-reveal';

describe('nextStreamLength', () => {
  it('returns target immediately when already caught up', () => {
    expect(nextStreamLength('hello', 5)).toBe(5);
    expect(nextStreamLength('hello', 10)).toBe(5);
  });

  it('advances smoothly in small word-aligned steps for short bursts', () => {
    const text = 'Hello world from Syre';
    const step1 = nextStreamLength(text, 0);
    expect(step1).toBeGreaterThan(0);
    expect(step1).toBeLessThan(text.length);
    // Snaps to space boundary after "Hello "
    expect(text.slice(0, step1)).toBe('Hello ');
  });

  it('scales step size up for large bursts so lag stays bounded', () => {
    const burst = 'a'.repeat(350);
    const step = nextStreamLength(burst, 0);
    expect(step).toBeGreaterThanOrEqual(50);
    expect(step).toBeLessThan(burst.length);
  });

  it('never splits a surrogate pair', () => {
    const text = '😀'.repeat(200);
    for (let at = 0; at < text.length; ) {
      at = nextStreamLength(text, at);
      expect(at % 2).toBe(0);
    }
  });
});
