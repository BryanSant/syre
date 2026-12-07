import { afterEach, describe, expect, it, vi } from 'vitest';
import { openSafeUrl, safeHttpUrl } from './safe-url';

afterEach(() => vi.restoreAllMocks());

describe('safeHttpUrl', () => {
  it('keeps http(s) URLs and the app’s own paths', () => {
    expect(safeHttpUrl('https://github.com/acme/api/pull/7')).toBe('https://github.com/acme/api/pull/7');
    expect(safeHttpUrl('http://hub.example:8420/git/F/api.git')).toBe('http://hub.example:8420/git/F/api.git');
    expect(safeHttpUrl('/plan/SYR-1')).toBe('/plan/SYR-1');
    expect(safeHttpUrl('  https://x.dev  ')).toBe('https://x.dev');
  });

  it('drops script and other schemes, and nothing', () => {
    for (const bad of [
      'javascript:alert(document.cookie)',
      ' JavaScript:alert(1)',
      'java\tscript:alert(1)',
      'data:text/html,<script>alert(1)</script>',
      'vbscript:msgbox(1)',
      'file:///etc/passwd',
      '',
      null,
      undefined,
    ]) {
      expect(safeHttpUrl(bad)).toBeUndefined();
    }
  });

  it('opens only safe URLs', () => {
    const open = vi.spyOn(window, 'open').mockReturnValue(null);
    openSafeUrl('javascript:alert(1)');
    expect(open).not.toHaveBeenCalled();
    openSafeUrl('https://claude.ai/oauth');
    expect(open).toHaveBeenCalledWith('https://claude.ai/oauth', '_blank', 'noopener,noreferrer');
  });
});
