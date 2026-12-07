import { $PROXY, createStore, reconcile, snapshot, type Accessor } from 'solid-js';
import { AGENT_EVENT, type AgentChatEvent, type AgentTokenUsage } from '../models/agent-chat.models';
import type { ApiClientService } from '../services/api-client.service';
import type { SessionTokenTotals } from '../../shared/token-format';
import { type TranscriptState, applyEvents, emptyTranscript } from './chat-transcript';

/** GET /api/tasks/{id}/transcript: an observed session's transcript, read on its machine. */
export interface ObservedTranscriptResponse {
  external_id: string;
  available: boolean;
  reason?: string;
  truncated?: boolean;
  events?: AgentChatEvent[] | null;
}

/** A live push: an observed session's new events (observed.events). */
export interface ObservedEventsPush {
  external_id: string;
  task_id?: string;
  events: AgentChatEvent[];
}

export interface ObservedView {
  loading: boolean;
  available: boolean;
  reason: string;
  truncated: boolean;
  transcript: TranscriptState;
  /** Latest usage per message_id (or seq when absent), preventing Claude multi-block overcounting. */
  usageByKey: Record<string, AgentTokenUsage>;
  tokens: SessionTokenTotals | null;
}

/**
 * Folds observed EventUsage events into deduplicated per-message records and cumulative totals.
 * Claude transcripts emit one usage record per content block with the same message_id (latest wins);
 * other parsers emit one per unique message_id (or without message_id, keyed by seq).
 */
export function foldObservedUsage(
  prev: Record<string, AgentTokenUsage>,
  events: readonly AgentChatEvent[],
  truncated: boolean,
  afterSeq = 0,
): { usageByKey: Record<string, AgentTokenUsage>; tokens: SessionTokenTotals | null } {
  let next = prev;
  let seqIdx = 0;
  for (const ev of events) {
    if (ev.seq > 0 && ev.seq <= afterSeq) continue;
    if (ev.kind !== AGENT_EVENT.usage || !ev.usage) continue;
    const key = ev.message_id || (ev.seq > 0 ? `seq:${ev.seq}` : `idx:${Object.keys(next).length}:${seqIdx++}`);
    if (next === prev) next = { ...prev };
    next[key] = ev.usage;
  }
  let input = 0;
  let output = 0;
  let cacheRead = 0;
  let cacheCreate = 0;
  for (const u of Object.values(next)) {
    input += u.input_tokens ?? 0;
    output += u.output_tokens ?? 0;
    cacheRead += u.cache_read_tokens ?? 0;
    cacheCreate += u.cache_create_tokens ?? 0;
  }
  const tokens: SessionTokenTotals | null =
    input > 0 || output > 0 || cacheRead > 0 || cacheCreate > 0
      ? { input, output, cacheRead, cacheCreate, truncated }
      : null;
  return { usageByKey: next, tokens };
}

/** How often an open tab renews the machine's watch (the hub renews every 2 min). */
export const OBSERVED_RENEW_MS = 110_000;

function syncTranscriptInPlace(target: TranscriptState, next: TranscriptState): void {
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
  if ($PROXY in target.items) {
    reconcile(next.items, 'key')(target.items);
  } else {
    target.items = next.items;
  }
}

/**
 * Transcripts of observed sessions (SYR-XHAHC): fetched when a tab opens, folded with the
 * same reducer as managed chats, extended by the live events the hub relays. Backed by a
 * Solid 2.0 draft-first `createStore` so live updates mutate only the targeted task entry.
 * Read-only: these sessions are steered from their own terminal, or through the session strip.
 */
export class ObservedTranscriptStore {
  private readonly viewsStore: Record<string, ObservedView>;
  private readonly setViewsStore: (fn: (draft: Record<string, ObservedView>) => void) => void;
  readonly views: Accessor<Record<string, ObservedView>>;

  constructor(private readonly api: ApiClientService) {
    const [store, setStore] = createStore<Record<string, ObservedView>>({});
    this.viewsStore = store;
    this.setViewsStore = setStore;
    this.views = () => this.viewsStore;
  }

  async load(taskId: string): Promise<void> {
    const prevAvailable = !!this.viewsStore[taskId]?.available;
    if (!this.viewsStore[taskId]) {
      this.patch(taskId, {
        loading: true,
        available: false,
        reason: '',
        truncated: false,
        transcript: emptyTranscript(taskId),
        usageByKey: {},
        tokens: null,
      });
    }
    try {
      const res = await this.api.getObservedTranscript(taskId);
      const base = emptyTranscript(taskId);
      const events = res.events ?? [];
      const truncated = !!res.truncated;
      const { usageByKey, tokens } = foldObservedUsage({}, events, truncated);
      this.patch(taskId, {
        loading: false,
        available: res.available,
        reason: res.reason ?? '',
        truncated,
        transcript: applyEvents(base, events),
        usageByKey,
        tokens,
      });
    } catch (err) {
      if (!prevAvailable) {
        this.patch(taskId, {
          loading: false,
          available: false,
          reason: err instanceof Error ? err.message : 'The transcript could not be loaded',
          truncated: false,
          transcript: emptyTranscript(taskId),
          usageByKey: {},
          tokens: null,
        });
      }
    }
  }

  /** Applies a live push to the tab showing it (ignored when no tab loaded it). */
  onEvents(p: ObservedEventsPush): void {
    if (!p?.task_id || !p.events?.length) return;
    const taskId = p.task_id;
    this.setViewsStore((draft) => {
      const v = draft[taskId];
      if (!v?.available) return;
      const plainTranscript = snapshot(v.transcript);
      const plainUsage = snapshot(v.usageByKey);
      const { usageByKey, tokens } = foldObservedUsage(plainUsage, p.events, v.truncated, plainTranscript.lastSeq);
      const nextTranscript = applyEvents(plainTranscript, p.events);
      syncTranscriptInPlace(v.transcript, nextTranscript);
      v.usageByKey = usageByKey;
      v.tokens = tokens;
    });
  }

  forget(taskId: string): void {
    this.setViewsStore((draft) => {
      if (taskId in draft) delete draft[taskId];
    });
  }

  private patch(taskId: string, next: ObservedView): void {
    this.setViewsStore((draft) => {
      const cur = draft[taskId];
      if (!cur) {
        draft[taskId] = next;
        return;
      }
      cur.loading = next.loading;
      cur.available = next.available;
      cur.reason = next.reason;
      cur.truncated = next.truncated;
      syncTranscriptInPlace(cur.transcript, next.transcript);
      cur.usageByKey = next.usageByKey;
      cur.tokens = next.tokens;
    });
  }
}
