import { $PROXY, reconcile } from 'solid-js';
import type { TranscriptState } from './chat-transcript';

/**
 * Writes a reduced TranscriptState onto a transcript held in a draft-first store, field by
 * field, so only what changed notifies: the items are reconciled by key (an unchanged item
 * keeps its DOM, a streaming one updates in place), never replaced. keepItems leaves the
 * items alone (the header of a transcript whose items page in separately).
 */
export function syncTranscriptDraft(target: TranscriptState, next: TranscriptState, keepItems = false): void {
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
  if (keepItems) return;
  if ($PROXY in target.items) {
    reconcile(next.items, 'key')(target.items);
  } else {
    target.items = next.items;
  }
}
