/**
 * Groups transcript items into turns: the prompt, the agent's work (narration, tool calls,
 * thinking, plans, notes) and its answer, closed by the turn's end. Pure; no Angular.
 */
import { cleanProse } from './agent-text';
import { AssistantItem, ElicitationItem, SyreNoteItem, TranscriptItem, TurnEndItem, UserItem } from './chat-transcript';
import { durationMsBetween, formatTurnDuration } from '../../shared/activity-time';
import { formatDuration } from '../../shared/duration';

/** Items a finished turn can fold into its one-line work summary. */
const FOLDABLE = new Set<TranscriptItem['type']>(['tool', 'thought', 'plan', 'assistant', 'notice']);

export interface TurnBlock {
  /** Unique per block and stable across re-renders: the turn id, else the first item's key (see groupTurns). */
  key: string;
  turnId: string;
  prompt?: UserItem;
  /** Leading hub pulses/notes that initiated or accompanied this turn's prompt. */
  notes: SyreNoteItem[];
  /** Everything between the prompt and the answer, in order. */
  work: TranscriptItem[];
  /** The turn's trailing assistant message (live while streaming, or final once done). */
  answer?: AssistantItem;
  /** Items after the answer (an error, a note), shown after it. */
  after: TranscriptItem[];
  end?: TurnEndItem;
  /** The turn finished (it has a turn end, or a later turn started). */
  done: boolean;
  /** True once a trailing assistant answer has started streaming (or completed). */
  answerStarted: boolean;
  toolCount: number;
  /** Work items that fold into the summary (the rest, such as errors, always show). */
  foldable: number;
  startedAt: string;
  endedAt: string;
  /** Worker monotonic duration (or fallback wall-clock span) in ms. */
  durationMs?: number;
  /** Time spent waiting on user elicitations during this turn in ms. */
  waitDurationMs?: number;
  /** A finished turn with an answer and a long run of work folds by default. */
  foldByDefault: boolean;
}

/** Folded by default when a finished turn's work has at least this many tool calls… */
export const FOLD_MIN_TOOLS = 2;
/** …or this many foldable items. */
export const FOLD_MIN_ITEMS = 4;

/**
 * Splits items into turns. A turn starts at a prompt (the user's, or the note of a turn
 * Syre started), or after the previous turn ended; a change of turn id also starts one, so
 * a page that begins mid-turn still groups.
 */
export function groupTurns(items: TranscriptItem[]): TurnBlock[] {
  const raw: TranscriptItem[][] = [];
  let cur: TranscriptItem[] | null = null;
  let ended = false;
  for (const it of items) {
    const last = cur?.[cur.length - 1];
    const newTurn =
      !cur ||
      it.type === 'user' ||
      (it.type === 'syre_note' && !!it.startsTurn) ||
      (ended && it.type !== 'turn_end') ||
      (!!it.turnId && !!last?.turnId && it.turnId !== last.turnId && it.type !== 'turn_end');
    if (newTurn) {
      cur = [];
      raw.push(cur);
      ended = false;
    }
    cur!.push(it);
    if (it.type === 'turn_end') ended = true;
  }
  // Prompts can share a turn id (observed sessions, engines that reuse one id), so a key
  // already taken gets the first item's key (unique per item) appended; the first block
  // with that turn id keeps the plain key, so ordinary sessions keep stable keys.
  const seen = new Set<string>();
  return raw.map((group, n) => {
    const block = toBlock(group, n < raw.length - 1);
    if (seen.has(block.key)) block.key = `${block.key}:${group[0].key}`;
    seen.add(block.key);
    return block;
  });
}

function toBlock(group: TranscriptItem[], followed: boolean): TurnBlock {
  const prompt = group[0].type === 'user' ? (group[0] as UserItem) : undefined;
  const ends = group.filter((i): i is TurnEndItem => i.type === 'turn_end');
  const end = ends[ends.length - 1];
  const rest = group.filter((i) => i !== prompt && i.type !== 'turn_end');
  // Leading Syre notes/pulses (either starting a Syre-initiated turn or attached right
  // after a user prompt) render as top-of-turn dividers rather than inside tool work.
  const notes: SyreNoteItem[] = [];
  let bodyStart = 0;
  while (bodyStart < rest.length && rest[bodyStart].type === 'syre_note') {
    notes.push(rest[bodyStart] as SyreNoteItem);
    bodyStart++;
  }
  const body = bodyStart > 0 ? rest.slice(bodyStart) : rest;
  const done = !!end || followed;
  let answerIdx = -1;
  // Extract a trailing assistant message even while the turn is still running so the
  // activity bar above it settles the instant answer tokens begin streaming instead of
  // snapping at turn_end. If a tool or thought follows later, that message moves into work.
  for (let k = body.length - 1; k >= 0; k--) {
    const t = body[k].type;
    if (t === 'assistant') {
      answerIdx = k;
      break;
    }
    if (t === 'tool' || t === 'thought') break; // the turn is currently on work, not on an answer
  }
  const answer = answerIdx >= 0 ? (body[answerIdx] as AssistantItem) : undefined;
  const work = answerIdx >= 0 ? body.slice(0, answerIdx) : body;
  const after = answerIdx >= 0 ? body.slice(answerIdx + 1) : [];
  const toolCount = work.filter((i) => i.type === 'tool').length;
  const foldable = work.filter((i) => FOLDABLE.has(i.type)).length;
  const first = group[0];
  const turnId = group.find((i) => i.turnId)?.turnId ?? '';
  const clean = !end || end.stopReason === 'end_turn';
  const startedAt = first.at;
  const lastItem = end ?? group[group.length - 1];
  const endedAt =
    'endedAt' in lastItem && typeof lastItem.endedAt === 'string' && lastItem.endedAt
      ? lastItem.endedAt
      : lastItem.at;
  const durationMs = end?.durationMs ?? durationMsBetween(startedAt, endedAt);
  let waitDurationMs = end?.waitDurationMs;
  if (waitDurationMs === undefined) {
    let summed = 0;
    for (const it of group) {
      if (it.type === 'elicitation') {
        const el = it as ElicitationItem;
        const ms = el.durationMs ?? durationMsBetween(el.at, el.endedAt);
        if (ms !== undefined && ms > 0) summed += ms;
      }
    }
    if (summed > 0) waitDurationMs = summed;
  }
  return {
    key: `turn:${turnId || first.key}`,
    turnId,
    prompt,
    notes,
    work,
    answer,
    after,
    end,
    done,
    answerStarted: !!answer,
    toolCount,
    foldable,
    startedAt,
    endedAt,
    durationMs,
    waitDurationMs,
    foldByDefault: done && !!answer && clean && (toolCount >= FOLD_MIN_TOOLS || foldable >= FOLD_MIN_ITEMS),
  };
}

/** Whether a work item folds into the summary line. */
export function isFoldable(i: TranscriptItem): boolean {
  return FOLDABLE.has(i.type);
}

/** The markdown a turn's Copy puts on the clipboard: its assistant messages, tools left out. */
export function turnMarkdown(t: TurnBlock): string {
  const msgs = [...t.work, ...(t.answer ? [t.answer] : []), ...t.after].filter((i): i is AssistantItem => i.type === 'assistant');
  return msgs
    .map((m) => cleanProse(m.text))
    .filter(Boolean)
    .join('\n\n');
}

/** "4 tool calls · 2m 5s": what a folded turn did. */
export function workSummary(t: TurnBlock): string {
  const parts: string[] = [];
  if (t.toolCount) parts.push(`${t.toolCount} tool ${t.toolCount === 1 ? 'call' : 'calls'}`);
  const steps = t.foldable - t.toolCount;
  if (steps > 0 && !t.toolCount) parts.push(`${steps} ${steps === 1 ? 'step' : 'steps'}`);
  const d = turnDuration(t);
  if (d) parts.push(d);
  return parts.join(' · ');
}

/** Formats a turn's duration, splitting working vs. waiting time when elicitations occurred. */
export function turnDuration(t: TurnBlock): string {
  const ms = t.durationMs ?? durationMsBetween(t.startedAt, t.endedAt);
  return formatTurnDuration(ms, t.waitDurationMs);
}

/** A short duration between two times ("" when unknown or under a second). */
export function duration(from: string, to: string): string {
  return formatDuration(durationMsBetween(from, to));
}
