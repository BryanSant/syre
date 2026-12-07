/**
 * What a file viewer shows for a tool call (SYR-YKPXR, SYR-QXT2B): the file as the agent
 * wrote or read it, or the change an edit made, from the call's own input, the hub's full
 * input and the worker's before/after snapshots, whichever is best. Pure; no Angular.
 */
import type { ShownToolCall } from '../../core/models/agent-chat.models';
import type {
  ToolCallDetail,
  ToolFileSnapshot,
  TranscriptSource,
} from '../../core/models/file-view.models';
import { DiffLine, FileDiff, parseInput, toolView } from '../../features/chat/transcript/tool-view';

/** The tool call fields a viewer needs (kept with a docked tab). */
export type ViewerCall = Pick<
  ShownToolCall,
  'id' | 'name' | 'kind' | 'title' | 'status' | 'input' | 'output' | 'paths' | 'has_detail'
>;

/** What to open: a path, how, and the call it came from (none for a link in agent text). */
export interface FileViewRequest {
  /** The session the file belongs to (null in the dev gallery or for a hub-saved session). */
  source: TranscriptSource | null;
  /** The path as the agent gave it (absolute, or relative to the session's cwd). */
  path: string;
  mode: 'file' | 'diff';
  call?: ViewerCall;
  /** 1-based line to reveal. */
  line?: number;
  /** Saved session filename on the hub (~/.syre/sessions/<savedSession>) (SYR-3HRV2). */
  savedSession?: string;
}

/** One side-by-side-able change. whole: the full file before and after; else fragments. */
export interface DiffContent {
  original: string;
  modified: string;
  whole: boolean;
  created: boolean;
}

/** A file's text with where it came from. */
export interface FileContent {
  text: string;
  origin: 'written' | 'read' | 'edited';
  /** The text is cut short (the card's input cap, a read's output cap, a size limit). */
  truncated: boolean;
  /** First line number of text in the file (a read of a range). */
  firstLine: number;
}

/** The marker the worker's ccTruncate leaves on a cut string. */
const CUT = '…';
/** The worker's caps on a card's input and output (claudeInputMax/claudeOutputMax). */
const INPUT_CAP = 2000;
const OUTPUT_CAP = 4000;

export function looksCut(s: string | undefined, cap: number): boolean {
  return !!s && s.length >= cap - 8 && s.endsWith(CUT);
}

export function isEditCall(call: ViewerCall | undefined): boolean {
  if (!call) return false;
  return toolView(call as ShownToolCall).shape === 'edit';
}

export function isWriteCall(call: ViewerCall | undefined): boolean {
  return !!call && /^(write|create|write_file|write_to_file)$/i.test(call.name || '');
}

export function isReadCall(call: ViewerCall | undefined): boolean {
  return !!call && toolView(call as ShownToolCall).shape === 'read';
}

/** The call with its input replaced by the hub's full input, when there is one. */
export function fullCall(call: ViewerCall, detail: ToolCallDetail | null): ViewerCall {
  return detail?.input ? { ...call, input: detail.input } : call;
}

/** Whether the input the viewer has is cut short. */
export function inputTruncated(call: ViewerCall, detail: ToolCallDetail | null): boolean {
  if (detail?.input) return !!detail.input_truncated;
  return looksCut(call.input, INPUT_CAP);
}

/** Paths equal, or one the other's tail (a relative path from the agent). */
export function samePath(a: string, b: string): boolean {
  if (!a || !b) return false;
  const na = a.replace(/\\/g, '/');
  const nb = b.replace(/\\/g, '/');
  if (na === nb) return true;
  const [long, short] = na.length >= nb.length ? [na, nb] : [nb, na];
  return long.endsWith('/' + short.replace(/^\.\//, ''));
}

/** The snapshot for path (or the only one). */
export function snapshotFor(detail: ToolCallDetail | null, path: string): ToolFileSnapshot | null {
  const files = detail?.files ?? [];
  return (
    files.find((f) => samePath(f.path, path)) ?? (files.length === 1 && !path ? files[0] : null)
  );
}

/** The diffs an edit call shows, from its (full) input. */
export function editDiffs(call: ViewerCall): FileDiff[] {
  const v = toolView(call as ShownToolCall);
  return v.shape === 'edit' ? v.files : [];
}

/** Every file a call touched, in order, for the viewer's file list. */
export function filesOf(call: ViewerCall | undefined, detail: ToolCallDetail | null): string[] {
  if (!call) return [];
  const out: string[] = [];
  const add = (p: string) => {
    if (p && !out.some((q) => samePath(q, p))) out.push(p);
  };
  for (const f of detail?.files ?? []) add(f.path);
  for (const d of editDiffs(fullCall(call, detail))) add(d.path.split(' → ').pop() || d.path);
  return out;
}

/** The fragment texts of a line diff: unchanged and removed lines, unchanged and added. */
export function fragments(lines: DiffLine[]): { original: string; modified: string } {
  const o: string[] = [];
  const m: string[] = [];
  for (const l of lines) {
    if (l.op === '@') {
      // A gap between hunks; nothing before the first.
      if (o.length || m.length) {
        o.push('⋯');
        m.push('⋯');
      }
    } else {
      if (l.op !== '+') o.push(l.text);
      if (l.op !== '-') m.push(l.text);
    }
  }
  return { original: o.join('\n'), modified: m.join('\n') };
}

/**
 * The change for path: the whole file before and after when the worker snapshotted both,
 * else the fragments the edit's input carries. null when there is no change to show
 * (a Write with no earlier version is a file, not a diff).
 */
export function diffContent(
  call: ViewerCall,
  detail: ToolCallDetail | null,
  path: string,
): DiffContent | null {
  const snap = snapshotFor(detail, path);
  if (snap && snap.has_before && snap.has_after && !snap.binary) {
    return {
      original: snap.before ?? '',
      modified: snap.after ?? '',
      whole: true,
      created: !!snap.created,
    };
  }
  if (isWriteCall(call)) return null;
  const diffs = editDiffs(fullCall(call, detail));
  const d =
    diffs.find((x) => samePath(x.path.split(' → ').pop() || x.path, path)) ??
    (diffs.length === 1 ? diffs[0] : null);
  if (!d) return null;
  return { ...fragments(d.lines), whole: false, created: !!d.created };
}

/** The read's first line (Claude's offset, 1-based), 1 when it read from the start. */
function readOffset(call: ViewerCall): number {
  const input = parseInput(call.input ?? '');
  const off = input?.['offset'] ?? input?.['start_line'] ?? input?.['StartLine'];
  const n = typeof off === 'number' ? off : typeof off === 'string' ? parseInt(off, 10) : NaN;
  return Number.isFinite(n) && n > 1 ? n : 1;
}

/**
 * The file as the call left it: after a Write or an edit (the snapshot, else a Write's
 * content), or the part a Read returned. null when the call doesn't carry the file.
 */
export function recordedFile(
  call: ViewerCall,
  detail: ToolCallDetail | null,
  path: string,
): FileContent | null {
  const snap = snapshotFor(detail, path);
  if (snap?.has_after && !snap.binary) {
    return {
      text: snap.after ?? '',
      origin: isWriteCall(call) ? 'written' : 'edited',
      truncated: false,
      firstLine: 1,
    };
  }
  if (isWriteCall(call)) {
    const full = fullCall(call, detail);
    const input = parseInput(full.input ?? '');
    const content = input
      ? ['content', 'file_text', 'contents', 'CodeContent']
          .map((k) => input[k])
          .find((v) => typeof v === 'string')
      : undefined;
    if (typeof content === 'string')
      return {
        text: content,
        origin: 'written',
        truncated: inputTruncated(call, detail),
        firstLine: 1,
      };
    return null;
  }
  const v = toolView(call as ShownToolCall);
  if (v.shape === 'read' && v.output) {
    return {
      text: v.output,
      origin: 'read',
      truncated: looksCut(call.output, OUTPUT_CAP),
      firstLine: readOffset(call),
    };
  }
  return null;
}

/** The snapshot says the file is binary, or a side was too large to keep. */
export function snapshotNote(detail: ToolCallDetail | null, path: string): string {
  const snap = snapshotFor(detail, path);
  if (snap?.binary) return 'This is a binary file; it is not shown.';
  if (snap?.truncated)
    return 'The file was too large to keep in full; this shows what the edit itself changed.';
  return '';
}

/** A stable key for a request (a docked tab's id), from what identifies the view. */
export function requestKey(r: FileViewRequest): string {
  const s = [
    r.source?.scope ?? '',
    r.source?.id ?? '',
    r.call?.id ?? '',
    r.savedSession ?? '',
    r.path,
    r.mode,
  ].join('\u0000');
  let h = 0x811c9dc5;
  for (let i = 0; i < s.length; i++) {
    h ^= s.charCodeAt(i);
    h = Math.imul(h, 0x01000193);
  }
  return (h >>> 0).toString(36);
}

/** The viewer's call, trimmed to what it needs (a docked tab keeps it across reloads). */
export function viewerCall(call: ShownToolCall): ViewerCall {
  const { id, name, kind, title, status, input, output, paths, has_detail } = call;
  return { id, name, kind, title, status, input, output, paths, has_detail };
}
