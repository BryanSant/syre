/**
 * The one check for a link the app did not write itself: an agent's question reference, a
 * forge's or hub's URL, a sign-in URL an agent CLI printed. Only http(s) URLs pass; a
 * `javascript:`, `data:` or `vbscript:` URL (which would run in the hub's origin with the
 * session cookie when clicked) is dropped. A relative path resolves against the page, so
 * the app's own links ("/plan/SYR-1") pass too.
 *
 * Use it for every dynamic `href` and `window.open`: Solid binds attributes as they are
 * (Angular's [href] sanitized them).
 */
export function safeHttpUrl(raw: string | null | undefined): string | undefined {
  const s = (raw ?? '').trim();
  if (!s) return undefined;
  try {
    const base = typeof location === 'undefined' ? 'http://localhost/' : location.href;
    const u = new URL(s, base);
    return u.protocol === 'https:' || u.protocol === 'http:' ? s : undefined;
  } catch {
    return undefined;
  }
}

/** Opens an http(s) URL in a new tab; anything else is ignored. */
export function openSafeUrl(raw: string | null | undefined): void {
  const url = safeHttpUrl(raw);
  if (url) window.open(url, '_blank', 'noopener,noreferrer');
}
