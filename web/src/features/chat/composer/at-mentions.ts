import { FSEntry, Worker } from '../../../core/models/syre.models';

export interface AtMentionToken {
  /** Index of '@' in the draft string. */
  start: number;
  /** Caret index (end of token). */
  end: number;
  /** Raw text after '@'. */
  token: string;
}

export type ParsedAtMention =
  | { kind: 'remote-path'; host: string; worker: Worker | null; path: string }
  | { kind: 'local-path'; path: string }
  | { kind: 'general'; query: string };

export interface AtMentionOption {
  id: string;
  kind: 'machine' | 'dir' | 'file';
  label: string;
  detail: string;
  /** Text to replace the entire @token (including leading '@'). */
  insertText: string;
  /** Keep the menu open after insertion (e.g. machine: or directory/). */
  keepOpen: boolean;
  /** True for offline machines (shown muted, still insertable). */
  offline?: boolean;
}

/** Extracts an active @mention token ending at caret, or null if caret is not in one. */
export function atMentionAtCursor(draft: string, caret: number): AtMentionToken | null {
  if (caret <= 0 || caret > draft.length) return null;
  let i = caret - 1;
  while (i >= 0 && !/\s/.test(draft[i])) {
    i--;
  }
  const start = i + 1;
  if (start >= caret || draft[start] !== '@') return null;
  return { start, end: caret, token: draft.slice(start + 1, caret) };
}

/** Converts a Windows path (C:\Users\Bryan\...) to SCP/SSH-style (/c/Users/Bryan/...). */
export function toScpPath(rawPath: string): string {
  const normalized = rawPath.replace(/\\/g, '/');
  const win = /^([A-Za-z]):(\/.*)?$/.exec(normalized);
  if (win) {
    return `/${win[1].toLowerCase()}${win[2] || '/'}`;
  }
  return normalized;
}

function sshHostName(sshTarget: string | undefined): string {
  if (!sshTarget) return '';
  const noUser = sshTarget.includes('@') ? sshTarget.slice(sshTarget.indexOf('@') + 1) : sshTarget;
  return noUser.split(':')[0].trim().toLowerCase();
}

/** Matches a host name against known fleet machines (name, id, or ssh_target host). */
export function findWorkerByHost(workers: readonly Worker[], host: string): Worker | null {
  const q = host.trim().toLowerCase();
  if (!q) return null;
  return (
    workers.find((w) => w.name.toLowerCase() === q) ??
    workers.find((w) => sshHostName(w.ssh_target) === q) ??
    workers.find((w) => w.id.toLowerCase() === q) ??
    null
  );
}

/** Filters fleet machines for @<query>, ranking online machines and prefix matches first. */
export function filterMentionWorkers(workers: readonly Worker[], query: string): Worker[] {
  const q = query.trim().toLowerCase();
  const matches = workers.filter((w) => {
    if (!q) return true;
    return (
      w.name.toLowerCase().includes(q) ||
      sshHostName(w.ssh_target).includes(q) ||
      w.id.toLowerCase().includes(q)
    );
  });
  return matches.sort((a, b) => {
    const ao = a.status === 'online' ? 0 : 1;
    const bo = b.status === 'online' ? 0 : 1;
    if (ao !== bo) return ao - bo;
    if (q) {
      const ap = a.name.toLowerCase().startsWith(q) ? 0 : 1;
      const bp = b.name.toLowerCase().startsWith(q) ? 0 : 1;
      if (ap !== bp) return ap - bp;
    }
    return a.name.localeCompare(b.name);
  });
}

/** Parses the text after '@' into remote host:path, local path, or general query. */
export function parseAtMention(token: string, workers: readonly Worker[]): ParsedAtMention {
  const colon = token.indexOf(':');
  // Treat <host>:<path> as remote SCP-style when host is >= 2 chars (not a Windows drive like C:\).
  if (colon >= 2 && !token.slice(0, colon).includes('/') && !token.slice(0, colon).includes('\\')) {
    const host = token.slice(0, colon);
    const path = token.slice(colon + 1);
    return { kind: 'remote-path', host, worker: findWorkerByHost(workers, host), path };
  }
  if (
    token.startsWith('/') ||
    token.startsWith('~/') ||
    token === '~' ||
    token.startsWith('./') ||
    token.startsWith('../') ||
    token.includes('/') ||
    token.includes('\\')
  ) {
    return { kind: 'local-path', path: token };
  }
  return { kind: 'general', query: token };
}

/** Builds the /api/fs/list parameters for a parsed @mention, or null when no FS fetch applies. */
export function buildRemoteFSQuery(
  parsed: ParsedAtMention,
  defaultWorkerId: string,
  cwd: string,
): { workerId: string; path: string; prefix?: string } | null {
  if (parsed.kind === 'remote-path') {
    if (!parsed.worker || parsed.worker.status !== 'online') return null;
    return { workerId: parsed.worker.id, path: parsed.path || '~' };
  }
  if (!defaultWorkerId) return null;
  if (parsed.kind === 'local-path') {
    const p = parsed.path;
    if (p === '~' || p.startsWith('~/') || p.startsWith('/') || /^[A-Za-z]:[\\/]/.test(p)) {
      return { workerId: defaultWorkerId, path: p };
    }
    const base = (cwd || '~').replace(/[\\/]+$/, '');
    const rel = p.startsWith('./') ? p.slice(2) : p;
    return { workerId: defaultWorkerId, path: `${base}/${rel}` };
  }
  return {
    workerId: defaultWorkerId,
    path: cwd || '~',
    prefix: parsed.query || undefined,
  };
}

/** Returns the directory prefix the user typed (ending with '/'), or '' if none. */
function typedDirPrefix(path: string): string {
  const norm = path.replace(/\\/g, '/');
  const slash = norm.lastIndexOf('/');
  if (slash < 0) return '';
  return norm.slice(0, slash + 1);
}

/** Formats an FS entry into an AtMentionOption with SCP/SSH-style paths. */
export function formatFSEntryOption(entry: FSEntry, parsed: ParsedAtMention): AtMentionOption {
  const suffix = entry.is_dir ? '/' : ' ';
  const scp = toScpPath(entry.path);
  let insertText: string;

  if (parsed.kind === 'remote-path') {
    const dirPref = typedDirPrefix(parsed.path);
    const displayPath = dirPref ? `${dirPref}${entry.name}` : parsed.path === '' ? `~/${entry.name}` : scp;
    insertText = `@${parsed.host}:${displayPath}${suffix}`;
  } else if (parsed.kind === 'local-path') {
    const dirPref = typedDirPrefix(parsed.path);
    const displayPath = dirPref ? `${dirPref}${entry.name}` : scp;
    insertText = `@${displayPath}${suffix}`;
  } else {
    insertText = `@${entry.name}${suffix}`;
  }

  return {
    id: `fs:${entry.path}`,
    kind: entry.is_dir ? 'dir' : 'file',
    label: entry.is_dir ? `${entry.name}/` : entry.name,
    detail: scp,
    insertText,
    keepOpen: entry.is_dir,
  };
}

/** Formats a fleet machine into an AtMentionOption (inserts @<name>: to browse its files). */
export function formatWorkerOption(w: Worker): AtMentionOption {
  const online = w.status === 'online';
  return {
    id: `machine:${w.id}`,
    kind: 'machine',
    label: `@${w.name}:`,
    detail: online ? `${w.os || 'machine'} · browse remote files` : 'offline',
    insertText: `@${w.name}:`,
    keepOpen: true,
    offline: !online,
  };
}

/** Replaces the active @mention token in draft and returns the updated draft and caret position. */
export function applyMentionReplacement(
  draft: string,
  token: AtMentionToken,
  insertText: string,
): { draft: string; caret: number } {
  const next = draft.slice(0, token.start) + insertText + draft.slice(token.end);
  return { draft: next, caret: token.start + insertText.length };
}
