import { $PROXY, createMemo, createStore, reconcile, snapshot, type Accessor } from 'solid-js';
import type { ChatScopeView, MachineTarget } from '../../shared/machines/machine-target';
import {
  AGENT_EVENT,
  type AgentChatCreateRequest,
  type AgentChatEvent,
  type AgentImage,
  type ChatStatus,
} from '../models/agent-chat.models';
import type { ChatSession } from '../models/syre.models';
import type { ApiClientService } from '../services/api-client.service';
import type { ChatEventSearchResult, ChatEventsQuery } from '../services/chat-protocol';
import type { ChatControlFrame, ChatTransportService } from '../services/chat-transport.service';
import {
  type AssistantItem,
  type TranscriptItem,
  type TranscriptState,
  type UserItem,
  addPendingUser,
  applyEvent,
  applyEvents,
  dismissError,
  emptyTranscript,
  isChatStatus,
  markAnswering,
  refoldItems,
  removePendingUser,
  unmarkAnswering,
  unresolvedPendingUsers,
} from './chat-transcript';
import {
  CHAT_CHUNK,
  CHAT_HOT_EVENTS,
  CHAT_MAX_RESIDENT,
  type ChatEventsPage,
  type ChatWindow,
  appendLive,
  appendPage,
  emptyWindow,
  firstSeq,
  lastSeq,
  prependPage,
  seekOffset,
  trimWindow,
  windowFromPage,
  windowTotal,
} from './chat-window';
import { CHAT_NOT_CONNECTED_ERROR, OrchestratorStore, isAgentChat, writableSignal } from './orchestrator.store';

let turnCounter = 0;
export function newTurnId(): string {
  turnCounter++;
  const rand = Math.random().toString(36).slice(2, 8);
  return `t-${Date.now().toString(36)}-${turnCounter}-${rand}`;
}

export { isAgentChat };

/** Events replayed by one catch-up; a longer gap reloads the tail instead. */
const CATCH_UP_LIMIT = 1000;

/** A chat transcript's paging counts: events paged out above and below, and what is resident. */
export interface ChatPaging {
  before: number;
  after: number;
  resident: number;
  /** The fetch in flight, if any. */
  loading: 'older' | 'newer' | 'seek' | null;
}

const NO_PAGING: ChatPaging = { before: 0, after: 0, resident: 0, loading: null };

/** What a transcript view uses to page its chat's history in and out. */
export interface TranscriptPager {
  readonly state: Accessor<ChatPaging>;
  loadOlder(): Promise<void>;
  loadNewer(): Promise<void>;
  /** Replaces the window with the events around this position in the whole history. */
  seek(index: number): Promise<void>;
  jumpToEnd(): Promise<void>;
  /** The viewport's position in the loaded window, 0 (top) to 1 (bottom). */
  setFocus(fraction: number): void;
  /** Searches the whole stored conversation on the hub (SYR-FHWRV). */
  search(query: string, includeTools?: boolean): Promise<ChatEventSearchResult>;
}

/**
 * Mutates a draft TranscriptState in place for high-frequency streaming delta events
 * (`message_delta`, `thought_delta`), touching only the active leaf item so neither the
 * parent map nor sibling chats/items re-evaluate.
 */
function applyDeltaToDraft(cur: TranscriptState, ev: AgentChatEvent): boolean {
  if (ev.parent_tool_call_id) return false;
  if (ev.kind !== AGENT_EVENT.messageDelta && ev.kind !== AGENT_EVENT.thoughtDelta) return false;
  if (ev.seq > 0 && ev.seq <= cur.lastSeq) return true;
  if (ev.seq > 0) cur.lastSeq = ev.seq;

  const turnId = ev.turn_id || cur.currentTurnId || '';
  const at = ev.at || new Date().toISOString();

  if (ev.kind === AGENT_EVENT.messageDelta) {
    for (let i = 0; i < cur.items.length; i++) {
      const it = cur.items[i];
      if (it.type === 'thought' && it.streaming && it.turnId === turnId) {
        it.streaming = false;
      }
    }

    let idx = -1;
    if (ev.message_id) {
      for (let i = cur.items.length - 1; i >= 0; i--) {
        const it = cur.items[i];
        if (it.type === 'assistant' && it.messageId === ev.message_id) {
          idx = i;
          break;
        }
      }
    } else {
      for (let i = cur.items.length - 1; i >= 0; i--) {
        const it = cur.items[i];
        if (it.type === 'assistant' && it.turnId === turnId && it.streaming) {
          idx = i;
          break;
        }
      }
    }

    if (idx >= 0) {
      const target = cur.items[idx] as AssistantItem;
      if (ev.text) target.text += ev.text;
      if (ev.images?.length) appendUniqueImages(target, ev.images);
      if (!target.streaming) target.streaming = true;
      if (ev.seq > 0) {
        if (target.seqs) target.seqs.push(ev.seq);
        else target.seqs = [ev.seq];
      }
    } else {
      const mid = ev.message_id || `live:${turnId}:${cur.items.length}`;
      const item: AssistantItem = {
        type: 'assistant',
        key: `a:${mid}`,
        turnId,
        messageId: mid,
        text: ev.text ?? '',
        images: ev.images?.length ? [...ev.images] : undefined,
        streaming: true,
        at,
        seqs: ev.seq > 0 ? [ev.seq] : undefined,
      };
      cur.items.push(item);
    }

    if (turnId && cur.currentTurnId !== turnId) cur.currentTurnId = turnId;
    if (cur.subtitle !== '') cur.subtitle = '';
    if (cur.status !== 'awaiting_decision' && cur.status !== 'working') cur.status = 'working';
    return true;
  }

  // AGENT_EVENT.thoughtDelta
  const last = cur.items[cur.items.length - 1] as TranscriptItem | undefined;
  if (last && last.type === 'thought' && last.streaming && last.turnId === turnId) {
    if (ev.text) last.text += ev.text;
  } else {
    cur.items.push({
      type: 'thought',
      key: `th:${turnId}:${ev.seq || cur.items.length}`,
      turnId,
      text: ev.text ?? '',
      streaming: true,
      at,
    });
  }
  if (turnId && cur.currentTurnId !== turnId) cur.currentTurnId = turnId;
  if (cur.subtitle !== '') cur.subtitle = '';
  if (cur.status !== 'awaiting_decision' && cur.status !== 'working') cur.status = 'working';
  return true;
}

function appendUniqueImages(target: AssistantItem, next: AgentImage[]): void {
  if (!target.images) {
    target.images = [...next];
    return;
  }
  for (const img of next) {
    const dup = target.images.some(
      (x) => (img.id && x.id === img.id) || (img.path && x.path === img.path),
    );
    if (!dup) target.images.push(img);
  }
}

/** Writes the fields of a reduced TranscriptState onto a draft store entry without replacing the parent map. */
function syncTranscriptDraft(target: TranscriptState, next: TranscriptState, keepItems = false): void {
  if (target.lastSeq !== next.lastSeq) target.lastSeq = next.lastSeq;
  if (target.status !== next.status) target.status = next.status;
  if (target.subtitle !== next.subtitle) target.subtitle = next.subtitle;
  if (target.currentTurnId !== next.currentTurnId) target.currentTurnId = next.currentTurnId;
  if (target.model !== next.model) target.model = next.model;
  if (target.effort !== next.effort) target.effort = next.effort;
  if (target.approvalMode !== next.approvalMode) target.approvalMode = next.approvalMode;
  if (target.agentSessionId !== next.agentSessionId) target.agentSessionId = next.agentSessionId;
  if (target.rateLimit !== next.rateLimit) target.rateLimit = next.rateLimit;
  target.pendingUsage = next.pendingUsage;
  if (!keepItems) {
    if ($PROXY in target.items) {
      reconcile(next.items, 'key')(target.items);
    } else {
      target.items = next.items;
    }
  }
}

/**
 * Agent chat state: one TranscriptState per chat, fed by `agent.chat.event` frames and
 * REST catch-up (after_seq). Backed by Solid 2.0 draft-first `createStore` so `message_delta`
 * token updates mutate the active streaming item in place without cloning the parent map or
 * re-evaluating sibling chats. Only a window of each chat's events is resident (at most
 * CHAT_MAX_RESIDENT); older and newer history pages in and out as the view scrolls.
 * Writes go through ChatTransportService.
 */
export class AgentChatStore {
  private readonly transcriptsStore: Record<string, TranscriptState>;
  private readonly setTranscriptsStore: (fn: (draft: Record<string, TranscriptState>) => void) => void;

  /** Reactive map of transcripts keyed by chat ID (reads track at per-chat/per-field granularity). */
  readonly transcripts: Accessor<Record<string, TranscriptState>>;

  /** Lightweight status + subtitle map per chat; only notifies when status or subtitle changes. */
  readonly chatSummaries: Accessor<Record<string, { status: ChatStatus; subtitle: string }>>;

  readonly error = writableSignal('');

  /** Orchestrator chats' machines (where work may go), by chat ID (SYR-FJA2T). */
  private readonly scopesStore: Record<string, ChatScopeView>;
  private readonly setScopesStore: (fn: (draft: Record<string, ChatScopeView>) => void) => void;
  readonly scopes: Accessor<Record<string, ChatScopeView>>;

  private readonly loading = new Map<string, Promise<void>>();

  /** Paging counts per chat, for the scroll surface (the events themselves are in windows). */
  private readonly pagingStore: Record<string, ChatPaging>;
  private readonly setPagingStore: (fn: (draft: Record<string, ChatPaging>) => void) => void;
  readonly paging: Accessor<Record<string, ChatPaging>>;

  /** Each chat's resident events (SYR-HXACJ); not a signal, the transcript is. */
  private readonly windows = new Map<string, ChatWindow>();
  /** Synchronous highest applied seq per chat (avoids pre-flush stale reads during rapid bursts). */
  private readonly lastSeqByChat = new Map<string, number>();
  /** Where each chat's viewport is, as a position in the whole history. */
  private readonly focus = new Map<string, number>();
  /** Chats with a page fetch in flight. */
  private readonly busy = new Set<string>();
  /** Bumped by a seek or jump, so pages fetched for the old position are dropped. */
  private readonly gen = new Map<string, number>();
  /** In-flight jumpToEnd promises so concurrent callers share one tail fetch. */
  private readonly tailLoading = new Map<string, Promise<void>>();
  private readonly pagers = new Map<string, TranscriptPager>();

  constructor(
    private readonly api: ApiClientService,
    private readonly transport: ChatTransportService,
    private readonly orch: OrchestratorStore,
  ) {
    const [tStore, setTStore] = createStore<Record<string, TranscriptState>>({});
    this.transcriptsStore = tStore;
    this.setTranscriptsStore = setTStore;
    this.transcripts = () => this.transcriptsStore;

    const [sStore, setSStore] = createStore<Record<string, ChatScopeView>>({});
    this.scopesStore = sStore;
    this.setScopesStore = setSStore;
    this.scopes = () => this.scopesStore;

    const [pStore, setPStore] = createStore<Record<string, ChatPaging>>({});
    this.pagingStore = pStore;
    this.setPagingStore = setPStore;
    this.paging = () => this.pagingStore;

    this.chatSummaries = createMemo<Record<string, { status: ChatStatus; subtitle: string }>>(
      () => {
        const out: Record<string, { status: ChatStatus; subtitle: string }> = {};
        for (const id of Object.keys(this.transcriptsStore)) {
          const t = this.transcriptsStore[id];
          if (t) out[id] = { status: t.status, subtitle: t.subtitle };
        }
        return out;
      },
      {
        equals: (a, b) => {
          const keysA = Object.keys(a);
          const keysB = Object.keys(b);
          if (keysA.length !== keysB.length) return false;
          for (const k of keysA) {
            const av = a[k];
            const bv = b[k];
            if (!bv || av.status !== bv.status || av.subtitle !== bv.subtitle) return false;
          }
          return true;
        },
      },
    );
  }

  transcript(chatId: string): TranscriptState {
    return this.transcriptsStore[chatId] ?? emptyTranscript(chatId, this.sessionStatus(chatId));
  }

  /** Status for the header pill and chat list items. */
  statusOf(chatId: string): ChatStatus {
    const t = this.transcriptsStore[chatId];
    return t ? t.status : this.sessionStatus(chatId);
  }

  private sessionStatus(chatId: string): ChatStatus {
    const s = this.orch.sessions().find((x) => x.id === chatId)?.status;
    return isChatStatus(s) ? s : 'idle';
  }

  private ensureDraft(draft: Record<string, TranscriptState>, chatId: string): TranscriptState {
    if (!draft[chatId]) {
      draft[chatId] = emptyTranscript(chatId, this.sessionStatus(chatId));
    }
    return draft[chatId];
  }

  private update(chatId: string, fn: (s: TranscriptState) => TranscriptState): void {
    this.setTranscriptsStore((draft) => {
      const cur = this.ensureDraft(draft, chatId);
      const next = fn(snapshot(cur));
      syncTranscriptDraft(cur, next);
      if (next.lastSeq > (this.lastSeqByChat.get(chatId) ?? 0)) {
        this.lastSeqByChat.set(chatId, next.lastSeq);
      }
    });
  }

  /** Loads a chat's newest events (the first time) or what was missed since (later). */
  async open(chatId: string): Promise<void> {
    return this.catchUp(chatId);
  }

  /**
   * Fetches events after the last applied seq (reconnect / gap recovery). A chat with no
   * window yet loads its tail; a gap too long to replay reloads the tail.
   */
  catchUp(chatId: string): Promise<void> {
    const inflight = this.loading.get(chatId);
    if (inflight) return inflight;
    const p = (async () => {
      try {
        if (!this.windows.has(chatId)) {
          await this.loadTail(chatId);
          return;
        }
        const after = this.lastSeqByChat.get(chatId) ?? this.transcriptsStore[chatId]?.lastSeq ?? 0;
        const page = await this.api.pageAgentChatEvents(chatId, { after, limit: CATCH_UP_LIMIT });
        if (page.events.length >= CATCH_UP_LIMIT) {
          await this.loadTail(chatId);
          return;
        }
        for (const ev of [...page.events].sort((a, b) => a.seq - b.seq)) this.applyLive(chatId, ev);
        const w = this.windows.get(chatId);
        if (w && w.after > 0) {
          this.setWindow(chatId, { ...w, after: Math.max(1, page.history.total - w.before - w.events.length) });
        }
      } catch (err) {
        this.error.set(err instanceof Error ? err.message : 'Failed to load the conversation');
        // Keep an (empty) transcript so the view renders.
        this.update(chatId, (s) => s);
      } finally {
        this.loading.delete(chatId);
      }
    })();
    this.loading.set(chatId, p);
    return p;
  }

  /** One `agent.chat.event` frame (the payload is the event). */
  onEvent(ev: AgentChatEvent): void {
    const curLastSeq = this.lastSeqByChat.get(ev.chat_id) ?? this.transcriptsStore[ev.chat_id]?.lastSeq ?? 0;
    if (curLastSeq > 0 && ev.seq > curLastSeq + 1) {
      // Missed events (e.g. dropped while switching): fetch the gap, which includes this one.
      void this.catchUp(ev.chat_id);
      return;
    }
    this.applyLive(ev.chat_id, ev);
    if (ev.kind === 'status' && isChatStatus(ev.status)) {
      this.orch.sessions.update((list) => list.map((x) => (x.id === ev.chat_id ? { ...x, status: ev.status } : x)));
    }
  }

  // --- scrollback paging (SYR-HXACJ) ---------------------------------------------------

  /** Paging state of a chat's transcript, for its scroll surface. */
  pagingOf(chatId: string): ChatPaging {
    return this.pagingStore[chatId] ?? NO_PAGING;
  }

  /** The pager a transcript view drives (one per chat, so inputs stay stable). */
  pager(chatId: string): TranscriptPager {
    let p = this.pagers.get(chatId);
    if (!p) {
      p = {
        state: () => this.pagingOf(chatId),
        loadOlder: () => this.loadOlder(chatId),
        loadNewer: () => this.loadNewer(chatId),
        seek: (index) => this.seek(chatId, index),
        jumpToEnd: () => this.jumpToEnd(chatId),
        setFocus: (f) => this.setFocus(chatId, f),
        search: (query, includeTools) => this.search(chatId, query, includeTools),
      };
      this.pagers.set(chatId, p);
    }
    return p;
  }

  /** Records where the viewport is in the loaded window (0 = top, 1 = bottom). */
  setFocus(chatId: string, fraction: number): void {
    const w = this.windows.get(chatId);
    if (!w) return;
    // At the very bottom of the live tail the focus follows new events down.
    this.focus.set(chatId, fraction >= 1 && w.after === 0 ? Infinity : w.before + fraction * w.events.length);
  }

  /** Fetches the page above the window, unless one is loading or it starts at the beginning. */
  async loadOlder(chatId: string): Promise<void> {
    const w = this.windows.get(chatId);
    if (!w || w.before <= 0 || this.busy.has(chatId)) return;
    await this.fetchInto(chatId, 'older', { before: firstSeq(w), limit: CHAT_CHUNK }, (cur, page) =>
      firstSeq(cur) === firstSeq(w) ? prependPage(cur, page) : null,
    );
  }

  /** Fetches the page below the window, unless one is loading or it follows the tail. */
  async loadNewer(chatId: string): Promise<void> {
    const w = this.windows.get(chatId);
    if (!w || w.after <= 0 || this.busy.has(chatId)) return;
    await this.fetchInto(chatId, 'newer', { after: lastSeq(w), limit: CHAT_CHUNK }, (cur, page) =>
      lastSeq(cur) === lastSeq(w) ? appendPage(cur, page) : null,
    );
  }

  /** Replaces the window with the events around position index (a thumb drag or jump). */
  async seek(chatId: string, index: number): Promise<void> {
    const w = this.windows.get(chatId);
    if (!w) return;
    const offset = seekOffset(index, windowTotal(w));
    this.focus.set(chatId, index);
    if (offset === w.before && w.events.length >= Math.min(CHAT_HOT_EVENTS, windowTotal(w))) return;
    this.gen.set(chatId, (this.gen.get(chatId) ?? 0) + 1);
    this.busy.delete(chatId);
    this.tailLoading.delete(chatId);
    await this.fetchInto(chatId, 'seek', { offset, limit: CHAT_HOT_EVENTS }, (_cur, page) => windowFromPage(page));
  }

  /** Brings the window back to the live tail (Jump to latest). */
  async jumpToEnd(chatId: string): Promise<void> {
    const w = this.windows.get(chatId);
    if (!w || w.after === 0) return;
    const inflight = this.tailLoading.get(chatId);
    if (inflight) return inflight;
    const gen = (this.gen.get(chatId) ?? 0) + 1;
    this.gen.set(chatId, gen);
    this.busy.delete(chatId);
    const p = (async () => {
      try {
        await this.loadTail(chatId);
      } catch (err) {
        this.error.set(err instanceof Error ? err.message : 'Failed to load the conversation');
      } finally {
        if ((this.gen.get(chatId) ?? 0) === gen) this.tailLoading.delete(chatId);
      }
    })();
    this.tailLoading.set(chatId, p);
    return p;
  }

  /** Searches the whole stored conversation on the hub, in seq order (oldest first). */
  async search(chatId: string, query: string, includeTools = false): Promise<ChatEventSearchResult> {
    const q = query.trim();
    if (!q) return { matches: [], total: 0 };
    return this.api.searchAgentChatEvents(chatId, q, includeTools);
  }

  /** Loads the newest events as the window, keeping live events that raced the fetch. */
  private async loadTail(chatId: string): Promise<void> {
    const gen = this.gen.get(chatId) ?? 0;
    this.setLoading(chatId, 'seek');
    try {
      const page = await this.api.pageAgentChatEvents(chatId, { before: 0, limit: CHAT_HOT_EVENTS });
      if ((this.gen.get(chatId) ?? 0) !== gen) return;
      let w = this.withLiveTail(chatId, this.windows.get(chatId), windowFromPage(page));
      // If live WS events arrived while detached and raced this tail fetch, pull them so we truly land at after === 0.
      if (w.after > 0 && lastSeq(w) > 0) {
        const extra = await this.api.pageAgentChatEvents(chatId, { after: lastSeq(w), limit: CATCH_UP_LIMIT });
        if ((this.gen.get(chatId) ?? 0) !== gen) return;
        this.focus.set(chatId, Infinity);
        w = this.trim(chatId, this.withLiveTail(chatId, this.windows.get(chatId), appendPage(w, extra)));
      }
      const first = !(this.lastSeqByChat.get(chatId) ?? this.transcriptsStore[chatId]?.lastSeq);
      this.focus.set(chatId, Infinity);
      this.setWindow(chatId, w);
      this.update(chatId, (s) => {
        if (!first) return { ...refoldItems(s, w.events, w.after === 0), lastSeq: Math.max(s.lastSeq, lastSeq(w)) };
        // First load: the header (status, model…) comes from the newest events too.
        const folded = applyEvents(emptyTranscript(chatId, s.status), w.events);
        return { ...folded, items: [...folded.items, ...unresolvedPendingUsers(s.items, folded.items)] };
      });
    } finally {
      this.setLoading(chatId, null);
    }
  }

  /** Fetches one page, merges it into the current window (merge returns null if stale), trims and refolds. */
  private async fetchInto(
    chatId: string,
    kind: 'older' | 'newer' | 'seek',
    q: ChatEventsQuery,
    merge: (cur: ChatWindow, page: ChatEventsPage) => ChatWindow | null,
  ): Promise<void> {
    const gen = this.gen.get(chatId) ?? 0;
    this.busy.add(chatId);
    this.setLoading(chatId, kind);
    try {
      const page = await this.api.pageAgentChatEvents(chatId, q);
      const cur = this.windows.get(chatId);
      if (!cur || (this.gen.get(chatId) ?? 0) !== gen) return;
      const merged = merge(cur, page);
      if (!merged) return;
      const keep = kind === 'older' ? 'top' : kind === 'newer' ? 'bottom' : undefined;
      const next = this.trim(chatId, this.withLiveTail(chatId, cur, merged), keep);
      this.setWindow(chatId, next);
      this.update(chatId, (s) => refoldItems(s, next.events, next.after === 0));
    } catch (err) {
      this.error.set(err instanceof Error ? err.message : 'Failed to load the conversation');
    } finally {
      if ((this.gen.get(chatId) ?? 0) === gen) {
        this.busy.delete(chatId);
        this.setLoading(chatId, null);
      }
    }
  }

  /**
   * A window that reaches the stored end follows the live tail. Live events that arrived
   * after the hub answered are added from the old window; if some are still missing, the
   * window stays detached so the next page fetches them.
   */
  private withLiveTail(chatId: string, prev: ChatWindow | undefined, w: ChatWindow): ChatWindow {
    if (w.after > 0) return w;
    let out = w;
    for (const ev of prev?.events ?? []) if (ev.seq > lastSeq(out)) out = appendLive(out, ev);
    const knownLast = this.lastSeqByChat.get(chatId) ?? this.transcriptsStore[chatId]?.lastSeq ?? 0;
    const missing = knownLast - lastSeq(out);
    return missing > 0 && out.events.length ? { ...out, after: missing } : out;
  }

  /** Applies a live event: to the window and items when it follows the tail, else to the header only. */
  private applyLive(chatId: string, ev: AgentChatEvent): void {
    const curLastSeq = this.lastSeqByChat.get(chatId) ?? this.transcriptsStore[chatId]?.lastSeq ?? 0;
    if (ev.seq > 0 && ev.seq <= curLastSeq) return;
    if (ev.seq > 0) this.lastSeqByChat.set(chatId, ev.seq);

    const w = this.windows.get(chatId);
    if (!w || w.after === 0) {
      let trimmedWindow: ChatWindow | null = null;
      if (w && ev.seq > 0) {
        let nw = appendLive(w, ev);
        if (nw.events.length > CHAT_MAX_RESIDENT) {
          nw = this.trim(chatId, nw, 'bottom');
          trimmedWindow = nw;
        }
        this.setWindow(chatId, nw);
      }

      this.setTranscriptsStore((draft) => {
        const cur = this.ensureDraft(draft, chatId);
        // Fast path: mutate streaming delta leaf in place when no window eviction refold is needed.
        if (!trimmedWindow && applyDeltaToDraft(cur, ev)) return;
        let next = applyEvent(snapshot(cur), ev);
        if (trimmedWindow) {
          next = refoldItems(next, trimmedWindow.events, trimmedWindow.after === 0);
        }
        syncTranscriptDraft(cur, next);
      });
      return;
    }

    // Detached (the user is reading older history): keep the status current; the event
    // is paged in with the rest when the window comes back down.
    this.setTranscriptsStore((draft) => {
      const cur = this.ensureDraft(draft, chatId);
      const next = applyEvent(snapshot(cur), ev);
      syncTranscriptDraft(cur, next, true);
    });
    if (ev.seq > 0) this.setWindow(chatId, { ...w, after: w.after + 1 });
  }

  private trim(chatId: string, w: ChatWindow, keep?: 'top' | 'bottom'): ChatWindow {
    const at = Math.min(this.focus.get(chatId) ?? Infinity, windowTotal(w));
    const fraction = w.events.length ? (at - w.before) / w.events.length : 1;
    return trimWindow(w, fraction, undefined, undefined, keep);
  }

  private setWindow(chatId: string, w: ChatWindow): void {
    this.windows.set(chatId, w);
    this.setPagingStore((draft) => {
      const existing = draft[chatId];
      if (existing) {
        existing.before = w.before;
        existing.after = w.after;
        existing.resident = w.events.length;
      } else {
        draft[chatId] = { ...NO_PAGING, before: w.before, after: w.after, resident: w.events.length };
      }
    });
  }

  private setLoading(chatId: string, loading: ChatPaging['loading']): void {
    this.setPagingStore((draft) => {
      const existing = draft[chatId];
      if (existing) {
        existing.loading = loading;
      } else {
        draft[chatId] = { ...NO_PAGING, loading };
      }
    });
  }

  /**
   * A chat session pushed by the hub (create, settings, title or status change). Chats that
   * aren't open receive no agent.chat.event frames, so their cached transcript status is
   * refreshed from the session; the open chat's status comes from its own event stream.
   */
  onSessionUpsert(session: ChatSession): void {
    this.orch.upsertSession(session);
    if (session.id === this.orch.activeSessionId() || !isChatStatus(session.status)) return;
    const nextStatus = session.status;
    this.setTranscriptsStore((draft) => {
      const t = draft[session.id];
      if (t && t.status !== nextStatus) {
        t.status = nextStatus;
      }
    });
  }

  /** A chat deleted elsewhere: remove it from the list and drop its transcript. */
  async onSessionDeleted(chatId: string): Promise<void> {
    this.windows.delete(chatId);
    this.lastSeqByChat.delete(chatId);
    this.pagers.delete(chatId);
    this.focus.delete(chatId);
    this.tailLoading.delete(chatId);
    this.setTranscriptsStore((draft) => {
      if (chatId in draft) delete draft[chatId];
    });
    this.setPagingStore((draft) => {
      if (chatId in draft) delete draft[chatId];
    });
    await this.orch.removeSession(chatId);
  }

  async onReconnected(): Promise<void> {
    const id = this.orch.activeSessionId();
    if (id && this.transcriptsStore[id]) await this.catchUp(id);
  }

  /**
   * Sends a user turn. Returns false (draft kept, error shown) when the socket is not open.
   */
  send(chat: ChatSession, text: string, attachments: string[] = []): boolean {
    if (!this.transport.isOpen) {
      this.error.set(CHAT_NOT_CONNECTED_ERROR);
      return false;
    }
    const turnId = newTurnId();
    this.error.set('');
    this.update(chat.id, (s) => addPendingUser(s, turnId, text, attachments));
    const ok = this.transport.send({
      session_id: chat.id,
      turn_id: turnId,
      content: text,
      attachments: attachments.length ? attachments : undefined,
    });
    if (!ok) {
      this.update(chat.id, (s) => removePendingUser(s, turnId));
      this.error.set(CHAT_NOT_CONNECTED_ERROR);
      return false;
    }
    const w = this.windows.get(chat.id);
    if (w && w.after > 0) {
      void this.jumpToEnd(chat.id);
    }
    return true;
  }

  /** Re-sends the last user message of a chat (Retry on retryable errors). */
  retry(chat: ChatSession): boolean {
    const last = [...this.transcript(chat.id).items].reverse().find((i): i is UserItem => i.type === 'user');
    if (!last) return false;
    return this.send(chat, last.text, last.files);
  }

  respond(chatId: string, elicitationId: string, answer: { optionId?: string; text?: string; label: string }): boolean {
    this.update(chatId, (s) => markAnswering(s, elicitationId, answer.label));
    const ok = this.transport.respond({
      session_id: chatId,
      elicitation_id: elicitationId,
      option_id: answer.optionId,
      text: answer.text,
    });
    if (!ok) {
      this.update(chatId, (s) => unmarkAnswering(s, elicitationId));
      this.error.set(CHAT_NOT_CONNECTED_ERROR);
    }
    return ok;
  }

  cancel(chatId: string): boolean {
    return this.transport.control({ session_id: chatId, cancel: true });
  }

  /** Closes the chat's engine process on the worker and detaches it from Work Queue (history stays resumable). */
  close(chatId: string): boolean {
    if (!chatId) return false;
    const ok = this.transport.close(chatId);
    if (ok) {
      this.orch.sessions.update((list) =>
        list.map((x) => (x.id === chatId && x.status !== 'released' ? { ...x, status: 'dormant' } : x)),
      );
    }
    return ok;
  }

  /** Live model / effort / approval change; also persisted on the session. */
  control(chatId: string, changes: Omit<ChatControlFrame, 'session_id' | 'cancel'>): boolean {
    const clean = Object.fromEntries(Object.entries(changes).filter(([, v]) => v)) as typeof changes;
    if (Object.keys(clean).length === 0) return true;
    this.orch.sessions.update((list) =>
      list.map((x) => (x.id === chatId ? { ...x, ...clean } : x)),
    );
    return this.transport.control({ session_id: chatId, ...clean });
  }

  /** Switches the chat to another account (persisted; applies from the next turn). */
  async switchAccount(chatId: string, accountId: string): Promise<void> {
    try {
      const updated = await this.api.patchAgentChat(chatId, { account_id: accountId });
      this.orch.sessions.update((list) => list.map((x) => (x.id === chatId ? { ...x, ...updated, account_id: accountId } : x)));
    } catch (err) {
      this.error.set(err instanceof Error ? err.message : 'Could not switch account');
    }
  }

  dismissError(chatId: string, key: string): void {
    this.update(chatId, (s) => dismissError(s, key));
  }

  applyScope(v: ChatScopeView): void {
    this.setScopesStore((draft) => {
      draft[v.chat_id] = v;
    });
  }

  /** Loads an Orchestrator chat's machines once (later changes arrive over the socket). */
  async loadScope(chatId: string): Promise<void> {
    if (!chatId || this.scopesStore[chatId]) return;
    try {
      this.applyScope(await this.api.getChatScope(chatId));
    } catch {
      // Unknown or not reachable: the chip shows All machines.
    }
  }

  async setScope(chatId: string, scope: MachineTarget): Promise<void> {
    this.applyScope(await this.api.setChatScope(chatId, scope));
  }

  /** Creates an agent chat, adds it to the session list and optionally selects it as the active orchestrator session. */
  async create(req: AgentChatCreateRequest, opts?: { select?: boolean }): Promise<ChatSession> {
    const created = await this.api.createAgentChat(req);
    const session: ChatSession = { ...req, ...created };
    this.orch.sessions.update((s) => [session, ...s.filter((x) => x.id !== session.id)]);
    this.lastSeqByChat.set(session.id, 0);
    const initialStatus: ChatStatus = session.status === 'ready' ? 'ready' : 'idle';
    this.setTranscriptsStore((draft) => {
      draft[session.id] = emptyTranscript(session.id, initialStatus);
    });
    this.setWindow(session.id, emptyWindow());
    if (opts?.select ?? true) {
      await this.orch.selectSession(session.id);
    }
    return session;
  }
}
