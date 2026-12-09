import { describe, expect, it } from 'vitest';
import { shortDigest, shortSha } from './digest';

describe('shortSha and shortDigest', () => {
  it('cut every commit and digest to the same length', () => {
    expect(shortSha('4f2a9c1d8e7b6a5f4e3d')).toBe('4f2a9c1d8e7b');
    expect(shortSha(undefined)).toBe('');
    expect(shortDigest('sha256:0123456789abcdef0123')).toBe('sha256:0123456789ab');
    expect(shortDigest('0123456789abcdef')).toBe('0123456789ab');
    expect(shortDigest(undefined)).toBe('');
  });
});
