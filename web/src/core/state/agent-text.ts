/**
 * Normalises text an agent (or its CLI) wrote before it is rendered: terminal escapes and
 * stray control characters go, line endings become \n, and the XML wrappers agent CLIs
 * put around their own notes are taken out of the prose. Pure; no Angular.
 */

/** CSI (colours, cursor moves), OSC (titles, hyperlinks) and the other ESC sequences. */
const ANSI = /\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)?|[PX^_][^\x1b]*(?:\x1b\\)?|[@-Z\\-_])/g;
/** C0 controls other than tab and newline, and DEL. */
const CONTROL = /[\x00-\x08\x0b\x0c\x0e-\x1f\x7f]/g;

/** Text with terminal escapes and control characters removed and line endings as \n. */
export function stripTerminal(s: string): string {
  if (!s) return '';
  return s.replace(/\r\n?/g, '\n').replace(ANSI, '').replace(CONTROL, '');
}

/**
 * Wrappers an agent CLI writes for the model, never for a reader: Claude's system
 * reminders, slash-command echoes and compaction lists; Codex's environment and
 * instruction blocks.
 */
export const HIDDEN_WRAPPERS = [
  'system-reminder',
  'command-name',
  'command-message',
  'command-args',
  'command-contents',
  'local-command-stdout',
  'local-command-stderr',
  'local-command-caveat',
  'tools-used-before-summary',
  'environment_context',
  'user_instructions',
  'turn_aborted',
] as const;

/** The preamble Claude may put before a task notification. */
const SYSTEM_NOTIFICATION = /^[ \t]*\[SYSTEM NOTIFICATION - NOT USER INPUT\][^\n]*\n?/gm;

const FENCE = /^ {0,3}(`{3,}|~{3,})[^\n]*\n[\s\S]*?(?:^ {0,3}\1[ \t]*$|(?![\s\S]))/gm;

export interface CleanText {
  /** The prose, wrappers removed. */
  text: string;
  /** One line per <task-notification> found: the CLI's summary of a finished job. */
  notices: string[];
}

/**
 * Takes agent wrappers out of text. A wrapper counts only when it opens a line outside a
 * code fence and is closed later, so a tag quoted in prose or code stays as written.
 * Hidden wrappers are dropped; a <task-notification> becomes a notice line.
 */
export function splitWrappers(src: string): CleanText {
  const notices: string[] = [];
  if (!src.includes('<') && !src.includes('[SYSTEM')) return { text: trimBlankEdges(src), notices };
  const out: string[] = [];
  let last = 0;
  for (const m of src.matchAll(FENCE)) {
    out.push(cleanSegment(src.slice(last, m.index), notices), m[0]);
    last = m.index + m[0].length;
  }
  out.push(cleanSegment(src.slice(last), notices));
  return { text: trimBlankEdges(out.join('').replace(/\n{3,}/g, '\n\n')), notices };
}

/** Prose ready for the markdown view: terminal escapes gone, wrappers out, notifications as a line. */
export function cleanProse(src: string): string {
  const { text, notices } = splitWrappers(stripTerminal(src));
  return notices.length ? [text, ...notices.map((n) => `_${n}_`)].filter(Boolean).join('\n\n') : text;
}

const WRAPPER = new RegExp(
  `^[ \\t]*<(${[...HIDDEN_WRAPPERS, 'task-notification'].join('|')})(?:\\s[^>]*)?>([\\s\\S]*?)</\\1>[ \\t]*\\n?`,
  'gm',
);

function cleanSegment(seg: string, notices: string[]): string {
  if (!seg.includes('<')) return seg.includes('[SYSTEM') ? seg.replace(SYSTEM_NOTIFICATION, '') : seg;
  const hasNotification = seg.includes('<task-notification');
  let s = seg.replace(WRAPPER, (_m, tag: string, body: string) => {
    if (tag === 'task-notification') notices.push(notificationLine(body));
    return '';
  });
  if (hasNotification) s = s.replace(SYSTEM_NOTIFICATION, '');
  return s;
}

/** The summary of one <task-notification>, or "Background task <status>". */
export function notificationLine(body: string): string {
  const summary = innerTag(body, 'summary');
  if (summary) return summary;
  const status = innerTag(body, 'status');
  return status ? `Background task ${status}` : 'Background task finished';
}

function innerTag(s: string, name: string): string {
  const m = s.match(new RegExp(`<${name}>([\\s\\S]*?)</${name}>`));
  return m ? decodeXml(m[1].trim()) : '';
}

function decodeXml(s: string): string {
  return s
    .replace(/&lt;/g, '<')
    .replace(/&gt;/g, '>')
    .replace(/&quot;/g, '"')
    .replace(/&#39;|&apos;/g, "'")
    .replace(/&amp;/g, '&');
}

/** Drops blank lines (and spaces) before the first line with text, and trailing whitespace. */
function trimBlankEdges(s: string): string {
  return s.replace(/^(?:[ \t]*\n)+/, '').replace(/\s+$/, '');
}
