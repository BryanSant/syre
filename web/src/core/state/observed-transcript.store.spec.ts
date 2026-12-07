import { createRoot, flush } from 'solid-js';
import { describe, expect, it, vi } from 'vitest';
import { AGENT_EVENT } from '../models/agent-chat.models';
import type { ApiClientService } from '../services/api-client.service';
import { ObservedTranscriptStore } from './observed-transcript.store';

describe('ObservedTranscriptStore', () => {
  it('clears transcript, usage, and truncated state on reset push (/clear)', async () => {
    const api = {
      getObservedTranscript: vi.fn().mockResolvedValue({
        external_id: 'agy-1',
        available: true,
        truncated: true,
        events: [
          { seq: 1, kind: AGENT_EVENT.userMessage, message_id: 'm1', text: 'Fix flicker', at: '2026-12-07T18:20:00Z' },
          { seq: 2, kind: AGENT_EVENT.message, message_id: 'm2', text: 'Working on it', at: '2026-12-07T18:20:05Z' },
          {
            seq: 3,
            kind: AGENT_EVENT.usage,
            message_id: 'm2',
            usage: { input_tokens: 100, output_tokens: 50 },
            at: '2026-12-07T18:20:05Z',
          },
        ],
      }),
    } as unknown as ApiClientService;

    const { store, dispose } = createRoot((disposeRoot) => ({
      store: new ObservedTranscriptStore(api),
      dispose: disposeRoot,
    }));
    try {
      await store.load('task-1');
      flush();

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
});
