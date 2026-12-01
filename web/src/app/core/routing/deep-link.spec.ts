import { describe, expect, it } from 'vitest';
import { deepLink, deepLinkFromSearch } from './deep-link';

describe('deepLink', () => {
  it('honours only the tray deep links', () => {
    expect(deepLink('/updates')).toBe('/updates');
    expect(deepLink('/settings')).toBe('/settings');
    expect(deepLink('/fleet/m-7QK3M')).toBe('/fleet/m-7QK3M');
    expect(deepLink('//evil.example')).toBeNull();
    expect(deepLink('/fleet/../x')).toBeNull();
    expect(deepLink('https://x')).toBeNull();
    expect(deepLinkFromSearch('?next=%2Fupdates')).toBe('/updates');
    expect(deepLinkFromSearch('?next=%2Fwork')).toBeNull();
  });
});
