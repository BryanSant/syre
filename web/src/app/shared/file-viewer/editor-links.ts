/**
 * Open in editor from a browser that is not on the hub's machine (SYR-6AWRA): the hub
 * would start the editor on its own screen, so this browser asks its own OS to open the
 * editor through the editor's URL scheme instead (the browser confirms first). What
 * this device opens with, which fleet machine it is, and what its ~/.ssh/config calls
 * each machine are this device's own, kept in localStorage.
 */

export interface LinkEditor {
  id: string;
  name: string;
  /** vscode: vscode://file/… and vscode://vscode-remote/ssh-remote+host/…; zed: zed://file, zed://ssh. */
  family: 'vscode' | 'zed' | 'download';
  scheme: string;
}

/** The editors a browser can open through a URL, plus downloading the file. */
export const LINK_EDITORS: readonly LinkEditor[] = [
  { id: 'vscode', name: 'Visual Studio Code', family: 'vscode', scheme: 'vscode' },
  { id: 'cursor', name: 'Cursor', family: 'vscode', scheme: 'cursor' },
  { id: 'windsurf', name: 'Windsurf', family: 'vscode', scheme: 'windsurf' },
  { id: 'zed', name: 'Zed', family: 'zed', scheme: 'zed' },
  { id: 'download', name: 'Download the file', family: 'download', scheme: '' },
];

export interface DeviceEditor {
  /** A LINK_EDITORS id; '' = not chosen (the button explains where to choose). */
  app: string;
  /** The fleet machine this device is (its files open as local files); '' = none. */
  machineId: string;
  /** SSH host per machine id as this device's ssh knows it ('' or missing = the hub's). */
  hosts: Record<string, string>;
}

const KEY = 'syre.editor.device';

export function loadDeviceEditor(storage: Pick<Storage, 'getItem'> | null = safeStorage()): DeviceEditor {
  const empty: DeviceEditor = { app: '', machineId: '', hosts: {} };
  try {
    const raw = storage?.getItem(KEY);
    if (!raw) return empty;
    const v = JSON.parse(raw) as Partial<DeviceEditor>;
    const hosts: Record<string, string> = {};
    if (v.hosts && typeof v.hosts === 'object') {
      for (const [k, h] of Object.entries(v.hosts)) if (typeof h === 'string' && validHost(h)) hosts[k] = h;
    }
    return {
      app: typeof v.app === 'string' && LINK_EDITORS.some((e) => e.id === v.app) ? v.app : '',
      machineId: typeof v.machineId === 'string' ? v.machineId : '',
      hosts,
    };
  } catch {
    return empty;
  }
}

export function saveDeviceEditor(d: DeviceEditor, storage: Pick<Storage, 'setItem'> | null = safeStorage()): void {
  try {
    storage?.setItem(KEY, JSON.stringify(d));
  } catch {
    /* private mode: the choice lasts this page */
  }
}

function safeStorage(): Storage | null {
  try {
    return typeof localStorage === 'undefined' ? null : localStorage;
  } catch {
    return null;
  }
}

/** An ssh destination ([user@]host or an ssh_config alias) safe inside a URL. */
export function validHost(h: string): boolean {
  return /^[A-Za-z0-9_][A-Za-z0-9._-]*(@[A-Za-z0-9_][A-Za-z0-9._-]*)?$/.test(h) && h.length <= 255;
}

/** path on a machine running os as a URL path: /a/b%20c, or /C:/x for a Windows drive. */
export function urlPath(path: string, os: string): string {
  let p = os === 'windows' ? path.replaceAll('\\', '/') : path;
  if (!p.startsWith('/')) p = '/' + p;
  return p
    .split('/')
    .map((seg, i) => (i === 1 && os === 'windows' && /^[A-Za-z]:$/.test(seg) ? seg : encodeURIComponent(seg)))
    .join('/');
}

export function isAbsolutePath(path: string, os: string): boolean {
  return os === 'windows' ? /^[A-Za-z]:[\\/]/.test(path) || path.startsWith('\\\\') : path.startsWith('/');
}

export interface LinkTarget {
  path: string;
  line: number;
  /** The OS of the machine that holds the file. */
  os: string;
  /** The file is on this device. */
  local: boolean;
  /** The machine's SSH host, for a file elsewhere. */
  host: string;
}

/** The URL that opens target in editor, or null when the editor can't (or the host is unusable). */
export function editorLink(editorId: string, t: LinkTarget): string | null {
  const e = LINK_EDITORS.find((x) => x.id === editorId);
  if (!e || e.family === 'download' || !isAbsolutePath(t.path, t.os)) return null;
  const line = Math.max(1, Math.floor(t.line) || 1);
  const p = urlPath(t.path, t.os);
  if (!t.local && !validHost(t.host)) return null;
  if (e.family === 'vscode') {
    // A column marks the URL as a file (not a folder) for remote URLs too.
    return t.local
      ? `${e.scheme}://file${p}:${line}:1`
      : `${e.scheme}://vscode-remote/ssh-remote+${t.host}${p}:${line}:1`;
  }
  return t.local ? `zed://file${p}:${line}` : `zed://ssh/${t.host}${p}`;
}
