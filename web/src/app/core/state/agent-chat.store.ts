import type { ChatScopeView, MachineTarget } from '../../shared/machines/machine-target';
import { Injectable, Signal, computed, inject, signal } from '@angular/core';
import { AgentChatCreateRequest, AgentChatEvent, ChatStatus } from '../models/agent-chat.models';
import { ChatSession } from '../models/syre.models';
import { ApiClientService } from '../services/api-client.service';
import { ChatEventSearchResult, ChatEventsQuery } from '../services/chat-protocol';
import { ChatControlFrame, ChatTransportService } from '../services/chat-transport.service';
import {
  TranscriptState,
  UserItem,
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
  ChatEventsPage,
  ChatWindow,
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
import { CHAT_NOT_CONNECTED_ERROR, OrchestratorStore, isAgentChat } from './orchestrator.store';

let turnCounter = 0;
export function newTurnId(): string {
  turnCounter++;
  const rand = Math.random().toString(36).slice(2, 8);
  return `t-${Date.now().toString(36)}-${turnCounter}-${rand}`;
}

export { isAgentChat };

/** Events replayed by one catch-up; a longer gap reloads the tail instead. */
const CATCH_UP_LIMIT = 1000;
/** Page size when Copy streams the whole history. */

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
  readonly state: Signal<ChatPaging>;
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
 * Agent chat state: one TranscriptState per chat, fed by `agent.chat.event` frames and
 * REST catch-up (after_seq). Only a window of each chat's events is resident (at most
 * CHAT_MAX_RESIDENT); older and newer history pages in and out as the view scrolls.
 * Writes go through ChatTransportService.
 */
@Injectable({ providedIn: 'root' })
export class AgentChatStore {
  private readonly api = inject(ApiClientService);
  private readonly transport = inject(ChatTransportService);
  private readonly orch = inject(OrchestratorStore);

  readonly transcripts = signal<Record<string, TranscriptState>>({});
  /** Lightweight status + subtitle map per chat; only notifies when status or subtitle changes. */
  readonly chatSummaries = computed<Record<string, { status: ChatStatus; subtitle: string }>>(
    () => {
      const out: Record<string, { status: ChatStatus; subtitle: string }> = {};
      for (const [id, t] of Object.entries(this.transcripts())) {
        out[id] = { status: t.status, subtitle: t.subtitle };
      }
      return out;
    },
    {
      equal: (a, b) => {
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
  readonly error = signal('');
  /** Orchestrator chats' machines (where work may go), by chat ID (SYR-FJA2T). */
  readonly scopes = signal<Record<string, ChatScopeView>>({});
  private readonly loading = new Map<string, Promise<void>>();
  /** Paging counts per chat, for the scroll surface (the events themselves are in windows). */
  readonly paging = signal<Record<string, ChatPaging>>({});
  /** Each chat's resident events (SYR-HXACJ); not a signal, the transcript is. */
  private readonly windows = new Map<string, ChatWindow>();
  /** Where each chat's viewport is, as a position in the whole history. */
  private readonly focus = new Map<string, number>();
  /** Chats with a page fetch in flight. */
  private readonly busy = new Set<string>();
  /** Bumped by a seek or jump, so pages fetched for the old position are dropped. */
  private readonly gen = new Map<string, number>();
  /** In-flight jumpToEnd promises so concurrent callers share one tail fetch. */
  private readonly tailLoading = new Map<string, Promise<void>>();
  private readonly pagers = new Map<string, TranscriptPager>();

  transcript(chatId: string): TranscriptState {
    return this.transcripts()[chatId] ?? emptyTranscript(chatId, this.sessionStatus(chatId));
  }

  /** Status for the header pill and chat list items. */
  statusOf(chatId: string): ChatStatus {
    const t = this.transcripts()[chatId];
    return t ? t.status : this.sessionStatus(chatId);
  }

  private sessionStatus(chatId: string): ChatStatus {
    const s = this.orch.sessions().find((x) => x.id === chatId)?.status;
    return isChatStatus(s) ? s : 'idle';
  }

  private update(chatId: string, fn: (s: TranscriptState) => TranscriptState): void {
    this.transcripts.update((m) => ({ ...m, [chatId]: fn(m[chatId] ?? emptyTranscript(chatId, this.sessionStatus(chatId))) }));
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
        const after = this.transcripts()[chatId]?.lastSeq ?? 0;
        const page = await this.api.pageAgentChatEvents(chatId, { after, limit: CATCH_UP_LIMIT });
        if (page.events.length >= CATCH_UP_LIMIT) {
          await this.loadTail(chatId);
          return;
        }
        for (const ev of [...page.events].sort((a, b) => a.seq - b.seq)) this.applyLive(chatId, ev);
        const w = this.windows.get(chatId);
        if (w && w.after > 0) this.setWindow(chatId, { ...w, after: Math.max(1, page.history.total - w.before - w.events.length) });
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
    const cur = this.transcripts()[ev.chat_id];
    if (cur && cur.lastSeq > 0 && ev.seq > cur.lastSeq + 1) {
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
    return this.paging()[chatId] ?? NO_PAGING;
  }

  /** The pager a transcript view drives (one per chat, so inputs stay stable). */
  pager(chatId: string): TranscriptPager {
    let p = this.pagers.get(chatId);
    if (!p) {
      p = {
        state: computed(() => this.pagingOf(chatId)),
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
      const first = !this.transcripts()[chatId]?.lastSeq;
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
    const missing = (this.transcripts()[chatId]?.lastSeq ?? 0) - lastSeq(out);
    return missing > 0 && out.events.length ? { ...out, after: missing } : out;
  }

  /** Applies a live event: to the window and items when it follows the tail, else to the header only. */
  private applyLive(chatId: string, ev: AgentChatEvent): void {
    const w = this.windows.get(chatId);
    const s = this.transcripts()[chatId] ?? emptyTranscript(chatId, this.sessionStatus(chatId));
    if (ev.seq > 0 && ev.seq <= s.lastSeq) return;
    if (!w || w.after === 0) {
      let next = applyEvent(s, ev);
      if (w && ev.seq > 0) {
        let nw = appendLive(w, ev);
        if (nw.events.length > CHAT_MAX_RESIDENT) {
          nw = this.trim(chatId, nw, 'bottom');
          next = refoldItems(next, nw.events, nw.after === 0);
        }
        this.setWindow(chatId, nw);
      }
      this.transcripts.update((m) => ({ ...m, [chatId]: next }));
      return;
    }
    // Detached (the user is reading older history): keep the status current; the event
    // is paged in with the rest when the window comes back down.
    const next = applyEvent(s, ev);
    this.transcripts.update((m) => ({ ...m, [chatId]: { ...next, items: s.items } }));
    if (ev.seq > 0) this.setWindow(chatId, { ...w, after: w.after + 1 });
  }

  private trim(chatId: string, w: ChatWindow, keep?: 'top' | 'bottom'): ChatWindow {
    const at = Math.min(this.focus.get(chatId) ?? Infinity, windowTotal(w));
    const fraction = w.events.length ? (at - w.before) / w.events.length : 1;
    return trimWindow(w, fraction, undefined, undefined, keep);
  }

  private setWindow(chatId: string, w: ChatWindow): void {
    this.windows.set(chatId, w);
    this.paging.update((m) => ({ ...m, [chatId]: { ...(m[chatId] ?? NO_PAGING), before: w.before, after: w.after, resident: w.events.length } }));
  }

  private setLoading(chatId: string, loading: ChatPaging['loading']): void {
    this.paging.update((m) => ({ ...m, [chatId]: { ...(m[chatId] ?? NO_PAGING), loading } }));
  }

  /**
   * A chat session pushed by the hub (create, settings, title or status change). Chats that
   * aren't open receive no agent.chat.event frames, so their cached transcript status is
   * refreshed from the session; the open chat's status comes from its own event stream.
   */
  onSessionUpsert(session: ChatSession): void {
    this.orch.upsertSession(session);
    const t = this.transcripts()[session.id];
    if (t && session.id !== this.orch.activeSessionId() && isChatStatus(session.status) && t.status !== session.status) {
      this.transcripts.update((m) => ({ ...m, [session.id]: { ...t, status: session.status as ChatStatus } }));
    }
  }

  /** A chat deleted elsewhere: remove it from the list and drop its transcript. */
  async onSessionDeleted(chatId: string): Promise<void> {
    this.windows.delete(chatId);
    this.pagers.delete(chatId);
    this.focus.delete(chatId);
    this.tailLoading.delete(chatId);
    if (this.transcripts()[chatId]) {
      this.transcripts.update((m) => {
        const next = { ...m };
        delete next[chatId];
        return next;
      });
    }
    await this.orch.removeSession(chatId);
  }

  async onReconnected(): Promise<void> {
    const id = this.orch.activeSessionId();
    if (id && this.transcripts()[id]) await this.catchUp(id);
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
    this.scopes.update((m) => ({ ...m, [v.chat_id]: v }));
  }

  /** Loads an Orchestrator chat's machines once (later changes arrive over the socket). */
  async loadScope(chatId: string): Promise<void> {
    if (!chatId || this.scopes()[chatId]) return;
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
    const initialStatus: ChatStatus = session.status === 'ready' ? 'ready' : 'idle';
    this.transcripts.update((m) => ({ ...m, [session.id]: emptyTranscript(session.id, initialStatus) }));
    this.setWindow(session.id, emptyWindow());
    if (opts?.select ?? true) {
      await this.orch.selectSession(session.id);
    }
    return session;
  }
}
