import { createRoot, flush } from 'solid-js';
import { describe, expect, it, vi } from 'vitest';
import { AGENT_EVENT, type AgentChatEvent } from '../models/agent-chat.models';
import type { ApiClientService } from '../services/api-client.service';
import { ObservedTranscriptStore, type ObservedTranscriptResponse } from './observed-transcript.store';

const OLD_EVENTS: AgentChatEvent[] = [
  { seq: 1, kind: AGENT_EVENT.userMessage, message_id: 'm1', text: 'Fix flicker', at: '2026-12-07T18:20:00Z' },
  { seq: 2, kind: AGENT_EVENT.message, message_id: 'm2', text: 'Working on it', at: '2026-12-07T18:20:05Z' },
  {
    seq: 3,
    kind: AGENT_EVENT.usage,
    message_id: 'm2',
    usage: { input_tokens: 100, output_tokens: 50 },
    at: '2026-12-07T18:20:05Z',
  },
] as AgentChatEvent[];

/** A store whose task-1 tab loaded the old conversation (cut, with usage). */
async function loaded(): Promise<{ store: ObservedTranscriptStore; dispose: () => void }> {
  const res: ObservedTranscriptResponse = { external_id: 'agy-1', available: true, truncated: true, events: OLD_EVENTS };
  const api = { getObservedTranscript: vi.fn().mockResolvedValue(res) } as unknown as ApiClientService;
  const { store, dispose } = createRoot((disposeRoot) => ({
    store: new ObservedTranscriptStore(api),
    dispose: disposeRoot,
  }));
  await store.load('task-1');
  flush();
  return { store, dispose };
}

const texts = (store: ObservedTranscriptStore): string => JSON.stringify(store.views()['task-1']?.transcript.items);

describe('ObservedTranscriptStore', () => {
  it('clears transcript, usage, and truncated state on reset push (/clear)', async () => {
    const { store, dispose } = await loaded();
    try {
      const before = store.views()['task-1'];
      expect(before?.available).toBe(true);
      expect(before?.truncated).toBe(true);
      expect(before?.transcript.items.length).toBeGreaterThan(0);
      expect(before?.tokens).not.toBeNull();

      store.onEvents({ external_id: 'agy-1', task_id: 'task-1', reset: true, events: [] });
      flush();

      const after = store.views()['task-1'];
      expect(after?.available).toBe(true);
      expect(after?.truncated).toBe(false);
      expect(after?.transcript.items).toHaveLength(0);
      expect(after?.transcript.lastSeq).toBe(0);
      expect(after?.tokens).toBeNull();
    } finally {
      dispose();
    }
  });

  it('keeps the events a reset brings, numbered from 1, and appends the next ones', async () => {
    const { store, dispose } = await loaded();
    try {
      store.onEvents({
        external_id: 'agy-1',
        task_id: 'task-1',
        reset: true,
        events: [
          { seq: 1, kind: AGENT_EVENT.userMessage, message_id: 'n1', text: 'Start over', at: '2026-12-07T18:30:00Z' },
          {
            seq: 2,
            kind: AGENT_EVENT.usage,
            message_id: 'n2',
            usage: { input_tokens: 7, output_tokens: 3 },
            at: '2026-12-07T18:30:01Z',
          },
        ] as AgentChatEvent[],
      });
      flush();
      let v = store.views()['task-1'];
      expect(texts(store)).toContain('Start over');
      expect(texts(store)).not.toContain('Fix flicker');
      expect(texts(store)).not.toContain('Working on it');
      expect(v?.transcript.lastSeq).toBe(2);
      expect(v?.tokens).toMatchObject({ input: 7, output: 3, truncated: false });

      // The next push of the new conversation: a duplicate seq is dropped, the rest applied.
      store.onEvents({
        external_id: 'agy-1',
        task_id: 'task-1',
        events: [
          { seq: 1, kind: AGENT_EVENT.userMessage, message_id: 'dup', text: 'Duplicate', at: '2026-12-07T18:30:00Z' },
          { seq: 3, kind: AGENT_EVENT.message, message_id: 'n3', text: 'Looking again', at: '2026-12-07T18:30:02Z' },
        ] as AgentChatEvent[],
      });
      flush();
      v = store.views()['task-1'];
      expect(texts(store)).toContain('Looking again');
      expect(texts(store)).not.toContain('Duplicate');
      expect(v?.transcript.lastSeq).toBe(3);
    } finally {
      dispose();
    }
  });

  it('ignores a reset for a tab that never loaded', async () => {
    const { store, dispose } = await loaded();
    try {
      store.onEvents({ external_id: 'agy-2', task_id: 'task-2', reset: true, events: [] });
      store.onEvents({ external_id: 'agy-1', reset: true, events: [] });
      flush();
      expect(store.views()['task-2']).toBeUndefined();
      expect(texts(store)).toContain('Fix flicker');
    } finally {
      dispose();
    }
  });
});
