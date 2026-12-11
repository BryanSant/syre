/**
 * Pure reducer that turns the AgentChatEvent stream into transcript items and a status.
 * No Angular here: the store keeps one TranscriptState per chat in a signal.
 */
import {
  AGENT_EVENT,
  AgentChatError,
  AgentChatEvent,
  AgentElicitation,
  AgentImage,
  AgentLink,
  AgentPlanItem,
  AgentRateLimit,
  AgentTokenUsage,
  AgentToolCall,
  ApprovalMode,
  BoardPulse,
  ChatStatus,
  MachineSwitch,
  ShownToolCall,
  StopReason,
} from '../models/agent-chat.models';
import { cleanProse, splitWrappers, stripTerminal } from './agent-text';

export interface UserItem {
  type: 'user';
  key: string;
  turnId: string;
  text: string;
  files: string[];
  images?: AgentImage[];
  at: string;
  /** Sent by this browser and not yet echoed by the hub. */
  pending?: boolean;
  /** Stored event seqs that produced this item (for find-in-chat highlight). */
  seqs?: number[];
}
export interface AssistantItem {
  type: 'assistant';
  key: string;
  turnId: string;
  messageId: string;
  text: string;
  images?: AgentImage[];
  streaming: boolean;
  at: string;
  endedAt?: string;
  seqs?: number[];
}
export interface ThoughtItem {
  type: 'thought';
  key: string;
  turnId: string;
  text: string;
  streaming: boolean;
  at: string;
  endedAt?: string;
}
export interface ToolItem {
  type: 'tool';
  key: string;
  turnId: string;
  call: ShownToolCall;
  /** Sub-agent tool calls nested under this call (parent_tool_call_id === call.id). */
  children?: ToolItem[];
  at: string;
  endedAt?: string;
  durationMs?: number;
  seqs?: number[];
}
export interface PlanItem {
  type: 'plan';
  key: string;
  turnId: string;
  items: AgentPlanItem[];
  at: string;
}
export type ElicitationState = 'pending' | 'answering' | 'resolved' | 'expired';
export interface ElicitationItem {
  type: 'elicitation';
  key: string;
  turnId: string;
  elicitation: AgentElicitation;
  state: ElicitationState;
  /** What the user chose / typed (label), once answered. */
  answer?: string;
  at: string;
  endedAt?: string;
  durationMs?: number;
}
export interface ErrorItem {
  type: 'error';
  key: string;
  turnId: string;
  error: AgentChatError;
  /** The user dismissed it (e.g. "Keep waiting" on a timeout). */
  dismissed?: boolean;
  at: string;
}
export interface TurnEndItem {
  type: 'turn_end';
  key: string;
  turnId: string;
  stopReason: StopReason;
  usage?: AgentTokenUsage;
  /** The turn's last assistant message ends with a question. */
  repliedWithQuestion: boolean;
  at: string;
  durationMs?: number;
  waitDurationMs?: number;
}

/** A muted line: something about the chat that isn't the agent's words or a failure. */
export interface NoticeItem {
  type: 'notice';
  key: string;
  turnId: string;
  text: string;
  at: string;
  seqs?: number[];
  /** A machine switch's detail: shown as a divider. */
  switched?: MachineSwitch;
}

/** A hub-injected fleet note or board pulse (collapsed by default in the transcript). */
export interface SyreNoteItem {
  type: 'syre_note';
  key: string;
  turnId: string;
  text: string;
  pulse?: BoardPulse;
  /** The note began a turn Syre started (no user prompt): a turn boundary, as a prompt is. */
  startsTurn?: boolean;
  at: string;
  seqs?: number[];
}

export type TranscriptItem =
  | NoticeItem
  | SyreNoteItem
  | UserItem
  | AssistantItem
  | ThoughtItem
  | ToolItem
  | PlanItem
  | ElicitationItem
  | ErrorItem
  | TurnEndItem;

export interface TranscriptState {
  chatId: string;
  items: TranscriptItem[];
  /** Highest seq applied (0 = nothing from the hub yet). */
  lastSeq: number;
  status: ChatStatus;
  /** Latest running tool title while working. */
  subtitle: string;
  currentTurnId: string;
  model?: string;
  effort?: string;
  approvalMode?: ApprovalMode;
  agentSessionId?: string;
  rateLimit?: AgentRateLimit;
  /** usage that arrived before its turn_end, by turn. */
  pendingUsage: Record<string, AgentTokenUsage>;
}

export function emptyTranscript(chatId: string, status: ChatStatus = 'idle'): TranscriptState {
  return { chatId, items: [], lastSeq: 0, status, subtitle: '', currentTurnId: '', pendingUsage: {} };
}

/** Every ChatStatus, checked against the union so a new status cannot be missed here. */
const CHAT_STATUSES = {
  starting: true,
  ready: true,
  idle: true,
  working: true,
  awaiting_decision: true,
  done: true,
  dormant: true,
  failed: true,
  canceled: true,
  suspended: true,
  released: true,
} as const satisfies Record<ChatStatus, true>;

export function isChatStatus(s: string | undefined): s is ChatStatus {
  return !!s && Object.hasOwn(CHAT_STATUSES, s);
}

/** Applies every event in order. */
export function applyEvents(state: TranscriptState, events: AgentChatEvent[]): TranscriptState {
  return events.reduce(applyEvent, state);
}

/**
 * Applies one event. Events with seq <= lastSeq are duplicates (replays after reconnect)
 * and are ignored; seq 0 marks local/synthetic events, which always apply.
 */
export function applyEvent(state: TranscriptState, ev: AgentChatEvent): TranscriptState {
  if (ev.seq > 0 && ev.seq <= state.lastSeq) return state;
  const s: TranscriptState = { ...state, lastSeq: ev.seq > 0 ? ev.seq : state.lastSeq };
  const turnId = ev.turn_id || s.currentTurnId || '';
  const at = ev.at || new Date().toISOString();

  switch (ev.kind) {
    case AGENT_EVENT.userMessage: {
      // Wrappers the agent CLI wrote around its own notes are not the user's words: a
      // task notification becomes a notice, the rest is dropped.
      const clean = splitWrappers(stripTerminal(ev.text ?? ''));
      const text = clean.text;
      const files = ev.attachments ? [...ev.attachments] : [];
      const images = ev.images?.length ? [...ev.images] : undefined;
      const notices: TranscriptItem[] = clean.notices.map((text, n) => ({
        type: 'notice',
        key: `notice:${ev.seq || s.items.length}:${n}`,
        turnId,
        text,
        at,
      }));
      if (!text && !files.length && !images?.length) {
        return notices.length ? { ...s, items: [...s.items, ...notices] } : s;
      }
      // Replace the optimistic copy: matched by turn id, or (if the hub assigned its own
      // turn id) by being the oldest pending prompt with the same text.
      let items = s.items.filter((i) => !(i.type === 'user' && i.pending && i.turnId === turnId));
      if (items.length === s.items.length) {
        const idx = items.findIndex((i) => i.type === 'user' && i.pending && i.text.trim() === text.trim());
        if (idx >= 0) items = items.filter((_, n) => n !== idx);
      }
      // Several prompts can carry one turn id; later ones add their seq so keys stay unique.
      let key = turnId ? `u:${turnId}` : `u:${ev.seq || items.length}`;
      if (items.some((i) => i.key === key)) key = `${key}:${ev.seq || items.length}`;
      items.push(...notices, {
        type: 'user',
        key,
        turnId,
        text,
        files,
        images,
        at,
        seqs: ev.seq > 0 ? [ev.seq] : undefined,
      });
      return { ...s, items, currentTurnId: turnId, status: 'working', subtitle: '' };
    }

    case AGENT_EVENT.sessionReady: {
      const hasPending = s.items.some((i) => i.type === 'user' && i.pending);
      return {
        ...s,
        agentSessionId: ev.agent_session_id || s.agentSessionId,
        model: ev.model || s.model,
        effort: ev.effort || s.effort,
        approvalMode: ev.approval_mode || s.approvalMode,
        status: s.status === 'starting' ? (hasPending ? 'working' : 'idle') : s.status,
      };
    }

    case AGENT_EVENT.status: {
      if (!isChatStatus(ev.status)) return s;
      const next = { ...s, status: ev.status };
      if (ev.status !== 'working') next.subtitle = '';
      return next;
    }

    case AGENT_EVENT.messageDelta:
    case AGENT_EVENT.thoughtDelta: {
      if (ev.parent_tool_call_id) return s;
      s.items = [...s.items];
      foldDelta(s, ev, turnId, at, COPY);
      return s;
    }

    case AGENT_EVENT.message: {
      // A sub-agent's message is not shown in the transcript; its seq goes on the card of
      // the call it ran under, so a find hit in it lands there.
      if (ev.parent_tool_call_id) return { ...s, items: seqOnAncestor(s.items, ev.parent_tool_call_id, ev.seq) };
      const items = closeThoughts(s.items, turnId, at);
      const idx = findAssistant(items, turnId, ev.message_id, true);
      if (idx >= 0) {
        const cur = items[idx] as AssistantItem;
        items[idx] = {
          ...cur,
          text: ev.text ?? '',
          images: mergeImages(cur.images, ev.images),
          streaming: false,
          endedAt: ev.ended_at || at || cur.endedAt,
          seqs: withSeq(cur.seqs, ev.seq),
        };
      } else {
        const mid = ev.message_id || `msg:${turnId}:${items.length}`;
        items.push({
          type: 'assistant',
          key: `a:${mid}`,
          turnId,
          messageId: mid,
          text: ev.text ?? '',
          images: mergeImages(undefined, ev.images),
          streaming: false,
          at,
          endedAt: ev.ended_at,
          seqs: withSeq(undefined, ev.seq),
        });
      }
      return { ...s, items };
    }

    case AGENT_EVENT.toolCall: {
      const call = ev.tool_call;
      if (!call?.id) return s;
      const parentId = ev.parent_tool_call_id || '';
      const applyRunning = (items: TranscriptItem[], merged: ShownToolCall): TranscriptState => {
        const running = merged.status === 'running' || merged.status === 'pending';
        const next = { ...s, items };
        if (running) {
          next.subtitle = merged.title || merged.name;
          if (next.status !== 'awaiting_decision') next.status = 'working';
        } else {
          // Tool finished: keep the latest still-running tool's label, or clear subtitle.
          let active = '';
          for (let i = items.length - 1; i >= 0; i--) {
            const it = items[i];
            if (it.type === 'tool' && (it.call.status === 'running' || it.call.status === 'pending')) {
              active = it.call.title || it.call.name;
              break;
            }
          }
          next.subtitle = active;
        }
        return next;
      };
      if (parentId) {
        const nested = upsertNestedTool(s.items, parentId, call, turnId, at);
        if (nested) return applyRunning(seqOnAncestor(nested.items, call.id, ev.seq), nested.merged);
      }
      const existing = updateExistingNestedTool(s.items, call, at);
      if (existing) return applyRunning(seqOnAncestor(existing.items, call.id, ev.seq), existing.merged);

      const items = closeThoughts(s.items, turnId, at);
      const idx = items.findIndex((i) => i.type === 'tool' && i.call.id === call.id);
      let merged: ShownToolCall;
      if (idx >= 0) {
        const cur = items[idx] as ToolItem;
        merged = mergeToolCall(cur.call, call);
        const terminal = merged.status === 'completed' || merged.status === 'failed';
        items[idx] = {
          ...cur,
          at: merged.started_at || cur.at,
          endedAt: merged.ended_at || (terminal ? at : cur.endedAt),
          durationMs: merged.duration_ms ?? cur.durationMs,
          call: merged,
          seqs: withSeq(cur.seqs, ev.seq),
        };
      } else {
        merged = { ...call, status: call.status || 'pending' };
        const terminal = merged.status === 'completed' || merged.status === 'failed';
        items.push({
          type: 'tool',
          key: `tc:${call.id}`,
          turnId,
          call: merged,
          at: merged.started_at || at,
          endedAt: merged.ended_at || (terminal ? at : undefined),
          durationMs: merged.duration_ms,
          seqs: withSeq(undefined, ev.seq),
        });
      }
      return applyRunning(items, merged);
    }

    case AGENT_EVENT.plan: {
      const items = [...s.items];
      const idx = items.findIndex((i) => i.type === 'plan' && i.turnId === turnId);
      const plan = ev.plan ?? [];
      if (idx >= 0) items[idx] = { ...(items[idx] as PlanItem), items: plan };
      else items.push({ type: 'plan', key: `plan:${turnId}:${ev.seq}`, turnId, items: plan, at });
      return { ...s, items };
    }

    case AGENT_EVENT.elicitation: {
      const e = ev.elicitation;
      if (!e?.id) return s;
      const items = closeThoughts(s.items, turnId, at);
      const idx = items.findIndex((i) => i.type === 'elicitation' && i.elicitation.id === e.id);
      const item: ElicitationItem = { type: 'elicitation', key: `el:${e.id}`, turnId, elicitation: e, state: 'pending', at };
      if (idx >= 0) items[idx] = item;
      else items.push(item);
      return { ...s, items, status: 'awaiting_decision' };
    }

    case AGENT_EVENT.elicitationResolved: {
      const id = ev.elicitation?.id;
      if (!id) return s;
      const items = s.items.map((i) =>
        i.type === 'elicitation' && i.elicitation.id === id
          ? {
              ...i,
              state: 'resolved' as const,
              endedAt: at || i.endedAt,
              durationMs: ev.duration_ms ?? i.durationMs,
            }
          : i,
      );
      const stillPending = items.some((i) => i.type === 'elicitation' && (i.state === 'pending' || i.state === 'answering'));
      const status: ChatStatus = s.status === 'awaiting_decision' && !stillPending ? 'working' : s.status;
      return { ...s, items, status };
    }

    case AGENT_EVENT.usage: {
      if (!ev.usage) return s;
      const items = [...s.items];
      const idx = findLastIndex(items, (i) => i.type === 'turn_end' && i.turnId === turnId);
      if (idx >= 0) {
        items[idx] = { ...(items[idx] as TurnEndItem), usage: ev.usage };
        return { ...s, items };
      }
      return { ...s, pendingUsage: { ...s.pendingUsage, [turnId]: ev.usage } };
    }

    case AGENT_EVENT.rateLimit:
      return ev.rate_limit ? { ...s, rateLimit: ev.rate_limit } : s;

    case AGENT_EVENT.turnEnd: {
      const stop: StopReason = ev.stop_reason || 'end_turn';
      const items = finishTurn(s.items, turnId, at);
      const lastAssistant = findLastIndex(items, (i) => i.type === 'assistant' && i.turnId === turnId);
      const text = lastAssistant >= 0 ? (items[lastAssistant] as AssistantItem).text : '';
      const { [turnId]: usage, ...restUsage } = s.pendingUsage;
      items.push({
        type: 'turn_end',
        key: `end:${turnId}:${ev.seq}`,
        turnId,
        stopReason: stop,
        usage,
        repliedWithQuestion: stop === 'end_turn' && endsWithQuestion(text),
        at,
        durationMs: ev.duration_ms,
        waitDurationMs: ev.wait_duration_ms,
      });
      let status: ChatStatus = 'done';
      if (stop === 'canceled') status = 'canceled';
      else if (stop === 'error' || s.status === 'failed') status = 'failed';
      return { ...s, items, status, subtitle: '', pendingUsage: restUsage };
    }

    case AGENT_EVENT.syreNote: {
      const text = stripTerminal(ev.text ?? '').trim();
      // Fork/migration replay preambles carry raw conversation history for the model;
      // the ForkOrigin banner already explains where the chat came from.
      if (!ev.pulse && (!text || text.startsWith('<syre-session-history'))) return s;
      const item: SyreNoteItem = {
        type: 'syre_note',
        key: `syre:${ev.seq || s.items.length}`,
        turnId,
        text,
        pulse: ev.pulse,
        startsTurn: ev.starts_turn || undefined,
        at,
        seqs: ev.seq > 0 ? [ev.seq] : undefined,
      };
      const next = { ...s, items: [...s.items, item] };
      // A turn Syre started begins here, as a user's turn begins at its prompt.
      return ev.starts_turn ? { ...next, currentTurnId: turnId, status: 'working', subtitle: '' } : next;
    }

    case AGENT_EVENT.notice:
      return ev.text ? { ...s, items: [...s.items, { type: 'notice', key: `notice:${ev.seq || s.items.length}`, turnId, text: ev.text, at }] } : s;

    case AGENT_EVENT.machineSwitched:
      return ev.text || ev.switch
        ? { ...s, items: [...s.items, { type: 'notice', key: `notice:${ev.seq || s.items.length}`, turnId, text: ev.text ?? '', at, switched: ev.switch }] }
        : s;

    case AGENT_EVENT.error: {
      if (!ev.error) return s;
      const err = ev.error;
      // A watchdog timeout leaves the engine running: the turn may still finish.
      const terminal = err.kind !== 'timeout';
      const items = terminal ? finishTurn(s.items, turnId, at) : [...s.items];
      items.push({ type: 'error', key: `err:${turnId}:${ev.seq || items.length}`, turnId, error: err, at });
      return terminal ? { ...s, items, status: 'failed', subtitle: '' } : { ...s, items };
    }

    default:
      return s;
  }
}

/**
 * How foldDelta writes an item: COPY replaces it with a copy first (the pure reducer, whose
 * input must not change); IN_PLACE writes the item itself (a store draft, so only that
 * item's fields notify).
 */
interface ItemWriter {
  edit<T extends TranscriptItem>(items: TranscriptItem[], n: number): T;
  inPlace: boolean;
}
const COPY: ItemWriter = {
  edit: <T extends TranscriptItem>(items: TranscriptItem[], n: number) => (items[n] = { ...items[n] }) as T,
  inPlace: false,
};
const IN_PLACE: ItemWriter = {
  edit: <T extends TranscriptItem>(items: TranscriptItem[], n: number) => items[n] as T,
  inPlace: true,
};

/**
 * Applies a top-level streaming delta (`message_delta`, `thought_delta`) to a transcript in a
 * store draft, mutating only the items it touches; false when the event is anything else
 * (the caller then runs applyEvent). The result is what applyEvent gives.
 */
export function applyDeltaInPlace(s: TranscriptState, ev: AgentChatEvent): boolean {
  if (ev.parent_tool_call_id) return false;
  if (ev.kind !== AGENT_EVENT.messageDelta && ev.kind !== AGENT_EVENT.thoughtDelta) return false;
  if (ev.seq > 0 && ev.seq <= s.lastSeq) return true;
  if (ev.seq > 0) s.lastSeq = ev.seq;
  foldDelta(s, ev, ev.turn_id || s.currentTurnId || '', ev.at || new Date().toISOString(), IN_PLACE);
  return true;
}

/** The one implementation of the delta cases: writes s and its items through w. */
function foldDelta(s: TranscriptState, ev: AgentChatEvent, turnId: string, at: string, w: ItemWriter): void {
  const items = s.items;
  if (ev.kind === AGENT_EVENT.messageDelta) {
    for (let n = 0; n < items.length; n++) {
      const it = items[n];
      if (it.type === 'thought' && it.streaming && it.turnId === turnId) {
        const t = w.edit<ThoughtItem>(items, n);
        t.streaming = false;
        if (!t.endedAt) t.endedAt = at;
      }
    }
    const idx = findAssistant(items, turnId, ev.message_id);
    if (idx >= 0) {
      const cur = w.edit<AssistantItem>(items, idx);
      if (ev.text) cur.text += ev.text;
      if (ev.images?.length) cur.images = mergeImages(cur.images, ev.images);
      if (!cur.streaming) cur.streaming = true;
      cur.endedAt = ev.ended_at || at;
      appendSeq(cur, ev.seq, w.inPlace);
    } else {
      const mid = ev.message_id || `live:${turnId}:${items.length}`;
      items.push({
        type: 'assistant',
        key: `a:${mid}`,
        turnId,
        messageId: mid,
        text: ev.text ?? '',
        images: mergeImages(undefined, ev.images),
        streaming: true,
        at,
        endedAt: ev.ended_at,
        seqs: withSeq(undefined, ev.seq),
      });
    }
  } else {
    const n = items.length - 1;
    const last = items[n] as TranscriptItem | undefined;
    if (last && last.type === 'thought' && last.streaming && last.turnId === turnId) {
      const t = w.edit<ThoughtItem>(items, n);
      if (ev.text) t.text += ev.text;
      t.endedAt = ev.ended_at || at;
    } else {
      items.push({
        type: 'thought',
        key: `th:${turnId}:${ev.seq || items.length}`,
        turnId,
        text: ev.text ?? '',
        streaming: true,
        at,
        endedAt: ev.ended_at,
      });
    }
  }
  if (turnId && s.currentTurnId !== turnId) s.currentTurnId = turnId;
  if (s.subtitle !== '') s.subtitle = '';
  if (s.status !== 'awaiting_decision' && s.status !== 'working') s.status = 'working';
}

/** Adds a seq to an item's seqs: pushed in place in a draft, a new array otherwise. */
function appendSeq(item: AssistantItem, seq: number, inPlace: boolean): void {
  if (seq <= 0) return;
  if (inPlace && item.seqs) item.seqs.push(seq);
  else item.seqs = withSeq(item.seqs, seq);
}

/**
 * Rebuilds a transcript's items from its resident events after the window moved (a page
 * loaded or was evicted), keeping the header (status, model, lastSeq…) as it is. Local
 * marks (an answer being sent, a dismissed error) carry over, and so do pending prompts
 * when the window follows the tail.
 */
export function refoldItems(state: TranscriptState, events: AgentChatEvent[], atTail: boolean): TranscriptState {
  const folded = applyEvents(emptyTranscript(state.chatId, state.status), events).items;
  const prev = new Map(state.items.map((i) => [i.key, i]));
  const items = folded.map((i) => {
    const old = prev.get(i.key);
    if (i.type === 'elicitation' && old?.type === 'elicitation' && old.state === 'answering' && i.state === 'pending') {
      return { ...i, state: old.state, answer: old.answer };
    }
    if (i.type === 'error' && old?.type === 'error' && old.dismissed) return { ...i, dismissed: true };
    return i;
  });
  if (atTail) {
    items.push(...unresolvedPendingUsers(state.items, items, state.lastSeq));
  }
  return { ...state, items };
}

/**
 * Returns pending optimistic user prompts from `prevItems` that have not yet been echoed
 * in `foldedItems` (matching by turnId, or by text for newly-arrived events past prevLastSeq).
 */
export function unresolvedPendingUsers(
  prevItems: TranscriptItem[],
  foldedItems: TranscriptItem[],
  prevLastSeq = 0,
): UserItem[] {
  const pending = prevItems.filter((i): i is UserItem => i.type === 'user' && !!i.pending);
  if (!pending.length) return [];
  const echoedUsers = foldedItems.filter((i): i is UserItem => i.type === 'user' && !i.pending);
  const echoedTurnIds = new Set(echoedUsers.map((i) => i.turnId).filter(Boolean));
  const usedNewEchoes = new Set<string>();
  return pending.filter((p) => {
    if (p.turnId && echoedTurnIds.has(p.turnId)) return false;
    if (prevLastSeq > 0) {
      const match = echoedUsers.find(
        (u) => !usedNewEchoes.has(u.key) && (u.seqs?.[0] ?? 0) > prevLastSeq && u.text.trim() === p.text.trim(),
      );
      if (match) {
        usedNewEchoes.add(match.key);
        return false;
      }
    }
    return true;
  });
}

/** A conversation as plain text (Copy): prompts and replies, with tool calls and notices as one-liners. */
export function transcriptText(items: TranscriptItem[]): string {
  const out: string[] = [];
  for (const i of items) {
    switch (i.type) {
      case 'user':
        out.push(`You:\n${i.text}${i.files.length ? `\n[files: ${i.files.join(', ')}]` : ''}`);
        break;
      case 'assistant': {
        const text = cleanProse(i.text);
        if (text) out.push(`Agent:\n${text}`);
        break;
      }
      case 'tool':
        out.push(`[tool] ${i.call.title || i.call.name || 'tool'}`);
        break;
      case 'notice':
        out.push(`[note] ${i.text}`);
        break;
      case 'syre_note': {
        const firstLine = i.text.split(/\r?\n/).find((l) => l.trim())?.trim() || '';
        out.push(i.pulse ? `[pulse] ${firstLine || 'Syre pulse'}` : `[syre] ${firstLine}`);
        break;
      }
      case 'error':
        out.push(`[error] ${i.error.message || i.error.kind}`);
        break;
    }
  }
  return out.join('\n\n') + (out.length ? '\n' : '');
}

/** Optimistically records the user's message before the hub echoes it. */
export function addPendingUser(state: TranscriptState, turnId: string, text: string, files: string[] = []): TranscriptState {
  const item: UserItem = { type: 'user', key: `u:${turnId}`, turnId, text, files, at: new Date().toISOString(), pending: true };
  return { ...state, items: [...state.items, item], currentTurnId: turnId, status: 'working', subtitle: '' };
}

/** Rolls back a pending user message whose frame could not be sent. */
export function removePendingUser(state: TranscriptState, turnId: string): TranscriptState {
  return { ...state, items: state.items.filter((i) => !(i.type === 'user' && i.pending && i.turnId === turnId)) };
}

/** Marks an elicitation as being answered (until elicitation_resolved arrives). */
export function markAnswering(state: TranscriptState, elicitationId: string, answer: string): TranscriptState {
  const items = state.items.map((i) =>
    i.type === 'elicitation' && i.elicitation.id === elicitationId ? { ...i, state: 'answering' as const, answer } : i,
  );
  return { ...state, items };
}

/** Undo markAnswering when the respond frame could not be sent. */
export function unmarkAnswering(state: TranscriptState, elicitationId: string): TranscriptState {
  const items = state.items.map((i) =>
    i.type === 'elicitation' && i.elicitation.id === elicitationId && i.state === 'answering'
      ? { ...i, state: 'pending' as const, answer: undefined }
      : i,
  );
  return { ...state, items };
}

export function dismissError(state: TranscriptState, key: string): TranscriptState {
  return { ...state, items: state.items.map((i) => (i.type === 'error' && i.key === key ? { ...i, dismissed: true } : i)) };
}

/** Pending elicitations (bottom-of-transcript cards). */
export function pendingElicitations(state: TranscriptState): ElicitationItem[] {
  return state.items.filter((i): i is ElicitationItem => i.type === 'elicitation' && (i.state === 'pending' || i.state === 'answering'));
}

export function endsWithQuestion(text: string): boolean {
  const t = text
    .trim()
    .replace(/[*_`)\]"'”’]+$/, '')
    .trim();
  return t.endsWith('?');
}

// --- helpers ---------------------------------------------------------------------------

function withSeq(cur: number[] | undefined, seq: number): number[] | undefined {
  if (seq <= 0) return cur;
  return cur ? [...cur, seq] : [seq];
}

function findAssistant(items: TranscriptItem[], turnId: string, messageId?: string, includeDone = false): number {
  if (messageId) return findLastIndex(items, (i) => i.type === 'assistant' && i.messageId === messageId);
  // No id: the turn's still-streaming message (or, for a final message, any live one).
  return findLastIndex(
    items,
    (i) => i.type === 'assistant' && i.turnId === turnId && (i.streaming || (includeDone && i.messageId.startsWith('live:'))),
  );
}

function closeThoughts(items: TranscriptItem[], turnId: string, at?: string): TranscriptItem[] {
  return items.map((i) =>
    i.type === 'thought' && i.streaming && i.turnId === turnId
      ? { ...i, streaming: false, endedAt: i.endedAt || at }
      : i,
  );
}

function finishTurn(items: TranscriptItem[], turnId: string, at?: string): TranscriptItem[] {
  return items.map((i) => {
    if ((i.type === 'assistant' || i.type === 'thought') && i.streaming) {
      return { ...i, streaming: false, endedAt: i.endedAt || at };
    }
    if (i.type === 'tool') return finishToolItem(i, turnId, at);
    // A Syre question stays open after the agent's turn ends (the answer is delivered
    // as a note); the hub resolves its card when it is answered or cancelled.
    if (i.type === 'elicitation' && (i.state === 'pending' || i.state === 'answering') && i.turnId === turnId && !i.elicitation.question_id) {
      return { ...i, state: 'expired' as const, endedAt: i.endedAt || at };
    }
    return i;
  });
}

function finishToolItem(item: ToolItem, turnId: string, at?: string): ToolItem {
  const cancelSelf = item.turnId === turnId && (item.call.status === 'running' || item.call.status === 'pending');
  const nextChildren = item.children?.map((c) => finishToolItem(c, turnId, at));
  const childrenChanged = nextChildren ? nextChildren.some((c, n) => c !== item.children![n]) : false;
  if (!cancelSelf && !childrenChanged) return item;
  return {
    ...item,
    ...(cancelSelf ? { call: { ...item.call, status: 'canceled' }, endedAt: item.endedAt || at } : {}),
    ...(childrenChanged ? { children: nextChildren } : {}),
  };
}

/**
 * Adds seq to the top-level tool item whose subtree holds the call toolId (the card a
 * sub-agent's events are shown under), so find-in-chat can land on it.
 */
function seqOnAncestor(items: TranscriptItem[], toolId: string, seq: number): TranscriptItem[] {
  if (seq <= 0) return items;
  const holds = (t: ToolItem): boolean => t.call.id === toolId || !!t.children?.some(holds);
  const n = items.findIndex((i) => i.type === 'tool' && holds(i));
  if (n < 0) return items;
  const top = items[n] as ToolItem;
  if (top.seqs?.includes(seq)) return items;
  const next = [...items];
  next[n] = { ...top, seqs: withSeq(top.seqs, seq) };
  return next;
}

/** Inserts or updates a sub-agent tool call under its parent tool item (recursively). */
function upsertNestedTool(
  items: TranscriptItem[],
  parentId: string,
  call: AgentToolCall,
  turnId: string,
  at: string,
): { items: TranscriptItem[]; merged: ShownToolCall } | null {
  for (let n = 0; n < items.length; n++) {
    const it = items[n];
    if (it.type !== 'tool') continue;
    if (it.call.id === parentId) {
      const children = [...(it.children ?? [])];
      const ci = children.findIndex((c) => c.call.id === call.id);
      let merged: ShownToolCall;
      if (ci >= 0) {
        merged = mergeToolCall(children[ci].call, call);
        const terminal = merged.status === 'completed' || merged.status === 'failed';
        children[ci] = {
          ...children[ci],
          at: merged.started_at || children[ci].at,
          endedAt: merged.ended_at || (terminal ? at : children[ci].endedAt),
          durationMs: merged.duration_ms ?? children[ci].durationMs,
          call: merged,
        };
      } else {
        merged = { ...call, status: call.status || 'pending' };
        const terminal = merged.status === 'completed' || merged.status === 'failed';
        children.push({
          type: 'tool',
          key: `tc:${call.id}`,
          turnId,
          call: merged,
          at: merged.started_at || at,
          endedAt: merged.ended_at || (terminal ? at : undefined),
          durationMs: merged.duration_ms,
        });
      }
      const next = [...items];
      next[n] = { ...it, children };
      return { items: next, merged };
    }
    if (it.children?.length) {
      const sub = upsertNestedTool(it.children, parentId, call, turnId, at);
      if (sub) {
        const next = [...items];
        next[n] = { ...it, children: sub.items as ToolItem[] };
        return { items: next, merged: sub.merged };
      }
    }
  }
  return null;
}

/** Updates a tool call that is already nested under a parent (e.g. an update without parent_tool_call_id). */
function updateExistingNestedTool(
  items: TranscriptItem[],
  call: AgentToolCall,
  at: string,
  inChild = false,
): { items: TranscriptItem[]; merged: ShownToolCall } | null {
  for (let n = 0; n < items.length; n++) {
    const it = items[n];
    if (it.type !== 'tool') continue;
    if (inChild && it.call.id === call.id) {
      const merged = mergeToolCall(it.call, call);
      const terminal = merged.status === 'completed' || merged.status === 'failed';
      const next = [...items];
      next[n] = {
        ...it,
        at: merged.started_at || it.at,
        endedAt: merged.ended_at || (terminal ? at : it.endedAt),
        durationMs: merged.duration_ms ?? it.durationMs,
        call: merged,
      };
      return { items: next, merged };
    }
    if (it.children?.length) {
      const sub = updateExistingNestedTool(it.children, call, at, true);
      if (sub) {
        const next = [...items];
        next[n] = { ...it, children: sub.items as ToolItem[] };
        return { items: next, merged: sub.merged };
      }
    }
  }
  return null;
}

function mergeToolCall(cur: ShownToolCall, upd: AgentToolCall): ShownToolCall {
  return {
    ...cur,
    // Keep the call's real name when a later result carries no name or the generic "tool" fallback (SYR-CR4RZ).
    name: upd.name && (upd.name !== 'tool' || !cur.name) ? upd.name : cur.name,
    kind: upd.kind || cur.kind,
    title: upd.title || cur.title,
    status: upd.status || cur.status,
    input: upd.input || cur.input,
    output: upd.output || cur.output,
    exit_code: upd.exit_code ?? cur.exit_code,
    paths: upd.paths?.length ? upd.paths : cur.paths,
    images: mergeImages(cur.images, upd.images),
    links: mergeLinks(cur.links, upd.links),
    started_at: upd.started_at || cur.started_at,
    ended_at: upd.ended_at || cur.ended_at,
    duration_ms: upd.duration_ms ?? cur.duration_ms,
    // Detail (full input, snapshots) may arrive with any of the call's events (SYR-3K9GB).
    has_detail: upd.has_detail || cur.has_detail,
  };
}

function mergeImages(cur?: AgentImage[], next?: AgentImage[]): AgentImage[] | undefined {
  if (!cur?.length) return next?.length ? [...next] : undefined;
  if (!next?.length) return cur;
  const out = [...cur];
  for (const img of next) {
    const dup = out.some(
      (x) => (img.id && x.id === img.id) || (img.path && x.path === img.path),
    );
    if (!dup) out.push(img);
  }
  return out;
}

function linkKey(link: AgentLink): string {
  return link.id || link.url || link.path || '';
}

function mergeLinks(cur?: AgentLink[], next?: AgentLink[]): AgentLink[] | undefined {
  if (!next?.length) return cur;
  const out = [...(cur ?? [])];
  for (const link of next) {
    if (!link.url && !link.path) continue;
    const key = linkKey(link);
    const idx = out.findIndex(
      (x) =>
        linkKey(x) === key ||
        (!!link.url && x.url === link.url) ||
        (!!link.path && x.path === link.path),
    );
    if (idx >= 0) {
      out[idx] = {
        ...out[idx],
        ...link,
        url: link.url || out[idx].url,
        path: link.path || out[idx].path,
        title: link.title || out[idx].title,
        kind: link.kind || out[idx].kind,
        id: link.id || out[idx].id,
      };
    } else {
      out.push({ ...link });
    }
  }
  return out;
}

/**
 * Collects unique remote links and local artifact files from a transcript's tool calls,
 * deduplicated by resource id / url / path while keeping the richest title seen.
 */
export function collectSessionLinks(items: readonly TranscriptItem[]): AgentLink[] {
  let out: AgentLink[] | undefined;
  for (const item of items) {
    if (item.type !== 'tool') continue;
    out = mergeLinks(out, item.call.links);
    for (const child of item.children ?? []) out = mergeLinks(out, child.call.links);
  }
  return out ?? [];
}

function findLastIndex<T>(arr: T[], pred: (v: T) => boolean): number {
  for (let i = arr.length - 1; i >= 0; i--) if (pred(arr[i])) return i;
  return -1;
}

export const ATTACHMENT_MARKER = '\n\n[Attached files on host]\n';

/**
 * Splits the "[Attached files on host]" trailer off an API-key orchestrator user message
 * (chat-view appends it when sending; agent chats carry attachments in the event).
 */
export function splitAttachments(content: string): { text: string; files: string[] } {
  const idx = content.indexOf(ATTACHMENT_MARKER);
  if (idx === -1) return { text: content, files: [] };
  const files = content
    .slice(idx + ATTACHMENT_MARKER.length)
    .split('\n')
    .map((l) => l.replace(/^-\s*/, '').trim())
    .filter(Boolean);
  return { text: content.slice(0, idx).trim(), files };
}
