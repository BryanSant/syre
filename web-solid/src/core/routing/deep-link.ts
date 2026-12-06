/**
 * Deep links the tray and `syre open --path` ask for (SYR-4X3J3). A sign-in link carries
 * one as ?next=, and the app opens it once signed in. Only these paths are honoured, so a
 * link cannot send the app anywhere surprising.
 */
export function deepLink(raw: string | null | undefined): string | null {
  if (!raw) return null;
  if (raw === '/updates' || raw === '/settings') return raw;
  if (/^\/fleet\/[A-Za-z0-9-]{1,40}$/.test(raw)) return raw;
  return null;
}

/** The deep link in a URL's query (?next=), or null. */
export function deepLinkFromSearch(search: string): string | null {
  try {
    return deepLink(new URLSearchParams(search).get('next'));
  } catch {
    return null;
  }
}
