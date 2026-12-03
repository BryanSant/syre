import { Injectable, inject, signal } from '@angular/core';
import { AGENT_EVENT, AgentChatEvent, AgentTokenUsage } from '../models/agent-chat.models';
import { ApiClientService } from '../services/api-client.service';
import { SessionTokenTotals } from '../../shared/token-format';
import { TranscriptState, applyEvents, emptyTranscript } from './chat-transcript';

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

/**
 * Transcripts of observed sessions (SYR-XHAHC): fetched when a tab opens, folded with the
 * same reducer as managed chats, extended by the live events the hub relays. Read-only:
 * these sessions are steered from their own terminal, or through the session strip.
 */
@Injectable({ providedIn: 'root' })
export class ObservedTranscriptStore {
  private readonly api = inject(ApiClientService);
  readonly views = signal<Record<string, ObservedView>>({});

  async load(taskId: string): Promise<void> {
    const prev = this.views()[taskId];
    if (!prev) this.patch(taskId, { loading: true, available: false, reason: '', truncated: false, transcript: emptyTranscript(taskId), usageByKey: {}, tokens: null });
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
      if (!prev?.available) {
        this.patch(taskId, { loading: false, available: false, reason: err instanceof Error ? err.message : 'The transcript could not be loaded', truncated: false, transcript: emptyTranscript(taskId), usageByKey: {}, tokens: null });
      }
    }
  }

  /** Applies a live push to the tab showing it (ignored when no tab loaded it). */
  onEvents(p: ObservedEventsPush): void {
    if (!p?.task_id || !p.events?.length) return;
    const v = this.views()[p.task_id];
    if (!v?.available) return;
    const { usageByKey, tokens } = foldObservedUsage(v.usageByKey, p.events, v.truncated, v.transcript.lastSeq);
    this.patch(p.task_id, { ...v, transcript: applyEvents(v.transcript, p.events), usageByKey, tokens });
  }

  forget(taskId: string): void {
    const next = { ...this.views() };
    delete next[taskId];
    this.views.set(next);
  }

  private patch(taskId: string, v: ObservedView): void {
    this.views.set({ ...this.views(), [taskId]: v });
  }
}
