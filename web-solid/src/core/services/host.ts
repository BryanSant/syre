export interface SyreHostInfo {
  platform: 'macos' | 'windows' | 'linux';
  bridge: 'webkit' | 'webview2';
  version: string;
  titleBar?: { style: 'overlay'; insetLeft?: number; insetRight?: number; controls?: 'windows' };
  spellCheckMenu?: boolean;
}

interface HostWindow {
  __syreHost?: SyreHostInfo;
}

/** Returns desktop WebView bridge metadata, or null when running in a browser / PWA. */
export function hostInfo(
  w: HostWindow | null = typeof window === 'undefined' ? null : (window as unknown as HostWindow),
): SyreHostInfo | null {
  const h = w?.__syreHost;
  if (!h || typeof h !== 'object') return null;
  if (h.bridge !== 'webkit' && h.bridge !== 'webview2') return null;
  return h;
}
