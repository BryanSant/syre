import { describe, expect, it } from 'vitest';
import { authTypeLabel, expiryText } from './subscription.models';

describe('subscription models', () => {
  it("names how a subscription signs in, and nothing for the agent's own sign-in", () => {
    expect(authTypeLabel('oauth_bundle')).toBe('');
    expect(authTypeLabel('long_lived_token')).toBe('Long-lived token');
    expect(authTypeLabel('api_key')).toBe('API key');
  });

  it('says when a sign-in that nothing refreshes ends', () => {
    const now = new Date(2026, 11, 9, 12);
    const inDays = (n: number) => new Date(now.getTime() + n * 86_400_000).toISOString();
    // A refreshed sign-in's expiry is its access token's: not something to show.
    expect(expiryText({ refresh_supported: true, expires_at: inDays(0.2) }, now)).toBe('');
    expect(expiryText({ refresh_supported: false }, now)).toBe('');
    expect(expiryText({ refresh_supported: false, expires_at: inDays(300) }, now)).toMatch(/^Expires .*2027$/);
    expect(expiryText({ refresh_supported: false, expires_at: inDays(12), expires_soon: true }, now)).toBe('Expires in 12 days');
    expect(expiryText({ refresh_supported: false, expires_at: inDays(1), expires_soon: true }, now)).toBe('Expires tomorrow');
    expect(expiryText({ refresh_supported: false, expires_at: inDays(-3), expires_soon: true }, now)).toBe('Expired');
  });
});
