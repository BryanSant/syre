import { describe, expect, it } from 'vitest';
import { isSidSegment, parseSid, resolveSidRoute, routeSid, sidUrl } from './sid-links';

describe('sid-links (Solid router framework-agnostic)', () => {
  it('parses one-letter and two-letter prefixes case-insensitively', () => {
    expect(parseSid('t7qk3m')).toEqual({ prefix: 't', suffix: '7qk3m' });
    expect(parseSid('I7QK3M')).toEqual({ prefix: 'i', suffix: '7qk3m' });
    expect(parseSid('rv7qk3m')).toEqual({ prefix: 'rv', suffix: '7qk3m' });
    // A review comment (ids.ReviewComment), not a repo whose suffix starts with c.
    expect(parseSid('rc7qk3m')).toEqual({ prefix: 'rc', suffix: '7qk3m' });
    expect(parseSid('observe')).toEqual({ prefix: 'o', suffix: 'bserve' });
    expect(parseSid('not-a-sid')).toBeNull();
  });

  it('never treats app top-level paths as short IDs', () => {
    for (const appPath of ['work', 'plan', 'ship', 'fleet', 'subscriptions', 'observe', 'inbox', 'updates', 'settings']) {
      expect(isSidSegment(appPath)).toBe(false);
    }
    expect(isSidSegment('t7qk3m')).toBe(true);
    expect(isSidSegment('i7qk3m-auth-retry')).toBe(true);
  });

  it('resolves desktop and phone routes cleanly', () => {
    expect(resolveSidRoute('t7qk3m', { phone: false })).toBe('/work/t7qk3m');
    expect(resolveSidRoute('t7qk3m', { phone: true })).toBe('/inbox/t7qk3m');
    expect(resolveSidRoute('I7QK3M-auth-retry', { phone: false })).toBe('/plan/i7qk3m');
    expect(resolveSidRoute('m7qk3m')).toBe('/fleet/m7qk3m');
    expect(resolveSidRoute('nc7qk3m', { phone: true })).toBe('/inbox/ship');
  });

  it('normalizes routeSid and builds sidUrl', () => {
    expect(routeSid('I7QK3M-foo')).toBe('i7qk3m');
    expect(sidUrl('t7qk3m', 'https://syre.local/')).toBe('https://syre.local/t7qk3m');
  });
});
